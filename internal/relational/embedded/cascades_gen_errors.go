// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"errors"

	"fdb.dev/internal/recordlayer/query/executor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// errStatementTimeout is the cause stamped on the internal RFC-106a §4 statement-timeout
// context (Execute's context.WithTimeoutCause). It lets translateExecErrorCtx map ONLY
// that timeout to 54F01, leaving a caller's own context deadline to propagate.
var errStatementTimeout = errors.New("statement timeout")

// translateExecErrorCtx is translateExecError plus statement-timeout awareness. ctx is
// the statement-scoped context (Execute's, possibly WithTimeoutCause-wrapped). A deadline
// error is mapped to 54F01 ONLY when it came from the INTERNAL statement timeout
// (context.Cause(ctx) == errStatementTimeout); a caller-supplied QueryContext/ExecContext
// deadline falls through to translateExecError, which returns it unchanged so that
// errors.Is(err, context.DeadlineExceeded) keeps working and a client cancellation is not
// misreported as a Go-local statement timeout (RFC-106a, PR #291).
func translateExecErrorCtx(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(ctx), errStatementTimeout) {
		return api.NewError(api.ErrCodeExecutionLimitReached, "statement timeout")
	}
	return translateExecError(err)
}

func translateExecError(err error) error {
	if err == nil {
		return nil
	}
	if translated := translateExecLimitError(err); translated != nil {
		return translated
	}
	if translated := translateExecValueError(err); translated != nil {
		return translated
	}
	// Java's RecordCoreException from checkValidRange: XXXXX, its message once.
	var rangeErr *values.RangeBoundsError
	if errors.As(err, &rangeErr) {
		return api.WrapStatedError(api.ErrCodeUnknown, rangeErr.Message, err)
	}
	// FDB tail: page ≥ 2 errors reach the application through THIS function,
	// not through the QueryContext/ExecContext translateFDBError wrap (which
	// only sees the eagerly-fetched first page). An in-transaction page fetch
	// has no DB.Run retry loop to absorb FDB codes, so 1020/1007/1025/1021
	// would otherwise escape raw (RFC-198 criterion 9). translateFDBError is
	// idempotent on *api.Error, so double translation is harmless.
	return translateFDBError(err)
}

// translateExecLimitError maps the executor's type-mismatch, resource-limit and
// unsupported-shape errors; nil when err is none of them. Its arms run before
// translateExecValueError's.
func translateExecLimitError(err error) error {
	var typeMismatch *predicates.TypeMismatchError
	if errors.As(err, &typeMismatch) {
		return api.NewError(api.ErrCodeDatatypeMismatch,
			"The operands of a comparison operator are not compatible.")
	}
	var depthExceeded *executor.RecursiveCTEDepthExceededError
	if errors.As(err, &depthExceeded) {
		return api.NewError(api.ErrCodeExecutionLimitReached, depthExceeded.Error())
	}
	// Eager-buffer caps (RFC-106a): in-memory materialization and sort
	// buffers throw Go error structs that, like the recursive-CTE depth
	// cap above, are per-statement resource limits — surface them as
	// 54F01 (ErrCodeExecutionLimitReached) rather than letting them fall
	// through as a generic internal error.
	var matLimit *executor.MaterializationLimitExceededError
	if errors.As(err, &matLimit) {
		return api.NewError(api.ErrCodeExecutionLimitReached, matLimit.Error())
	}
	var sortLimit *executor.SortBufferExceededError
	if errors.As(err, &sortLimit) {
		return api.NewError(api.ErrCodeExecutionLimitReached, sortLimit.Error())
	}
	// Statement-wide memory byte budget (RFC-130): the accounted in-memory
	// buffers (CollectAllBounded, sort/distinct/NLJ-hash/temp-table/DML-echo)
	// charge a shared per-statement counter; a breach is a per-statement
	// resource limit in the same family — surface it as 54F01.
	var memLimit *recordlayer.MemoryLimitExceededError
	if errors.As(err, &memLimit) {
		return api.NewError(api.ErrCodeExecutionLimitReached, memLimit.Error())
	}
	// Leaf-cursor scan limit hit with FailOnScanLimitReached set
	// (RFC-106a parity): Java throws ScanLimitReachedException (54F01).
	// WrapError (not NewError) so *recordlayer.ScanLimitReachedError survives as
	// the api.Error's Cause — errors.As can then distinguish an ACTUAL scan/
	// byte/time limit hit from the unrelated liveness-tripwire 54F01
	// (pageContinuationState's caller, "query cannot progress...") that also
	// carries this same SQLSTATE but is a plain api.NewError with no Cause.
	// The rendered message is unchanged in substance — scanLimit.Error() is
	// still fully present, now as the Cause suffix instead of the sole Message.
	var scanLimit *recordlayer.ScanLimitReachedError
	if errors.As(err, &scanLimit) {
		return api.WrapError(api.ErrCodeExecutionLimitReached, "leaf cursor scan limit exceeded", scanLimit)
	}
	var aggTypeMismatch *executor.AggregateTypeMismatchError
	if errors.As(err, &aggTypeMismatch) {
		return api.NewError(api.ErrCodeUnsupportedOperation, aggTypeMismatch.Error())
	}
	// A cursor shape with no continuation support yet (RFC-180 WS-A
	// follow-ups) declines resume typed — 0A000, not an internal error.
	var unsupCont *executor.UnsupportedContinuationError
	if errors.As(err, &unsupCont) {
		return api.NewError(api.ErrCodeUnsupportedOperation, unsupCont.Error())
	}
	// Sparse/filtered indexes are incomplete by definition. Planning excludes
	// them until predicate implication is implemented; the executor repeats the
	// invariant for hand-built or stale plans and this arm makes the decline a
	// stable, user-facing unsupported-query error rather than a generic failure.
	var filteredIndexPlan *executor.FilteredIndexPlanError
	if errors.As(err, &filteredIndexPlan) {
		return api.NewError(api.ErrCodeUnsupportedQuery, filteredIndexPlan.Error())
	}
	return nil
}

// translateExecValueError maps the value layer's and executor's value, cast,
// arithmetic and execution errors; nil when err is none of them.
func translateExecValueError(err error) error {
	var rangeOverflow *executor.NumericRangeOverflowError
	if errors.As(err, &rangeOverflow) {
		return api.NewError(api.ErrCodeNumericValueOutOfRange, rangeOverflow.Error())
	}
	var sumOverflow *executor.SumOverflowError
	if errors.As(err, &sumOverflow) {
		return api.NewError(api.ErrCodeNumericValueOutOfRange, sumOverflow.Error())
	}
	var nullElem *values.NullArrayElementError
	if errors.As(err, &nullElem) {
		return api.NewError(api.ErrCodeUnsupportedOperation, nullElem.Error())
	}
	var likeErr *values.LikeError
	if errors.As(err, &likeErr) {
		return api.NewError(likeErrorCode(likeErr.Kind), likeErr.Error())
	}
	var divZero *values.ArithmeticDivisionByZeroError
	if errors.As(err, &divZero) {
		return api.NewError(api.ErrCodeDivisionByZero, "/ by zero")
	}
	var overflow *values.ArithmeticOverflowError
	if errors.As(err, &overflow) {
		return api.NewError(api.ErrCodeNumericValueOutOfRange, overflow.Error())
	}
	var scalarMismatch *values.ScalarTypeMismatchError
	if errors.As(err, &scalarMismatch) {
		return api.NewError(api.ErrCodeCannotConvertType, scalarMismatch.Error())
	}
	var castErr *values.InvalidCastError
	if errors.As(err, &castErr) {
		return api.NewError(api.ErrCodeInvalidCast, castErr.Error())
	}
	// Java fails the same write with an unmapped VerifyException or
	// IllegalArgumentException, both XXXXX.
	var slotErr *values.SlotAssignmentError
	if errors.As(err, &slotErr) {
		return api.NewError(api.ErrCodeUnknown, slotErr.Error())
	}
	// Java's SemanticException message, once; the typed error stays the cause.
	var enumErr *values.InvalidEnumValueError
	if errors.As(err, &enumErr) {
		return api.WrapStatedError(api.ErrCodeInternalError, enumErr.Error(), err)
	}
	var uuidErr *values.InvalidUUIDValueError
	if errors.As(err, &uuidErr) {
		return api.WrapStatedError(api.ErrCodeInternalError, uuidErr.Error(), err)
	}
	var invalidArg *values.InvalidArgumentError
	if errors.As(err, &invalidArg) {
		return api.NewError(api.ErrCodeInvalidParameter, invalidArg.Error())
	}
	var aggEval *values.AggregateEvalError
	if errors.As(err, &aggEval) {
		return api.NewError(api.ErrCodeGroupingError, aggEval.Error())
	}
	var execErr *executor.ExecutionError
	if errors.As(err, &execErr) {
		return api.NewError(executionErrorCode(execErr.Kind), execErr.Message)
	}
	return nil
}

// executionErrorCode is an executor failure kind's SQLSTATE.
func executionErrorCode(kind executor.ExecutionErrorKind) api.ErrorCode {
	switch kind {
	case executor.ExecNotNullViolation:
		return api.ErrCodeNotNullViolation
	case executor.ExecCardinalityViolation:
		return api.ErrCodeCardinalityViolation
	case executor.ExecSubqueryColumnCount:
		return api.ErrCodeSyntaxError
	}
	return api.ErrCodeInternalError
}

// likeErrorCode is ExceptionUtil's mapping of the LIKE semantic errors
// (ExceptionUtil.java:95-102).
func likeErrorCode(kind values.LikeErrorKind) api.ErrorCode {
	switch kind {
	case values.LikeEscapeNotSingleChar:
		return api.ErrCodeInvalidEscapeCharacter
	case values.LikeEscapeConflict:
		return api.ErrCodeEscapeCharacterConflict
	case values.LikeInvalidEscapeSequence:
		return api.ErrCodeInvalidEscapeSequence
	}
	return api.ErrCodeInvalidArgumentForFunction
}
