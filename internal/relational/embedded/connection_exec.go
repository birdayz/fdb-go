// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"database/sql/driver"
	"errors"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/exceptionutil"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// ExecContext executes SQL (DDL/DML/transaction) and returns the row-
// count result. Routes through cascadesGenerator in exec mode, which
// dispatches DML/DDL/transaction through execStatement and returns a
// Plan whose Execute aggregates RowsAffected across a multi-statement
// batch.
func (c *EmbeddedConnection) ExecContext(ctx context.Context, sql string, args []driver.NamedValue) (_ driver.Result, err error) {
	defer c.recoverInto(&err)
	defer func() { c.endTxOnEndedContext(ctx, err) }()
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	defer c.beginStatement()()

	defer c.releaseStatementParams()
	gen := newCascadesGenerator(c)
	gen.args = args
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return nil, translateFDBError(err)
	}
	// A result set belongs on Query: Java's executeUpdate refuses it with
	// EXECUTE_UPDATE_RETURNED_RESULT_SET (after running the statement; Go
	// refuses before, see DIVERGENCES.md "DML statement-layer routing").
	if !plan.IsUpdate() {
		return nil, api.NewErrorf(api.ErrCodeExecuteUpdateReturnedResultSet,
			"query '%s' returns a result set, use JDBC executeQuery method instead", sql)
	}
	result, err := plan.Execute(ctx)
	if err != nil {
		return nil, translateFDBError(err)
	}
	return driver.RowsAffected(result.RowsAffected), nil
}

// QueryContext handles read-only queries (SELECT / SHOW). Routes
// through the query.Generator seam. Rejects multi-statement batches
// and non-row-returning Plans — behaviour matches the pre-seam
// QueryContext.
func (c *EmbeddedConnection) QueryContext(ctx context.Context, sql string, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() {
		// A panic after the rows were made (the metadata observer) returns
		// no rows: database/sql would never close them.
		if err != nil && rows != nil {
			_ = rows.Close()
			rows = nil
		}
	}()
	defer c.recoverInto(&err)
	defer func() { c.endTxOnEndedContext(ctx, err) }()
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	defer c.beginStatement()()
	defer c.releaseStatementParams()
	if cerr := c.ensureCatalogInit(ctx); cerr != nil {
		return nil, cerr
	}
	endRead := c.beginStatementRead()
	// The shared read commits only on the success path below (planning writes
	// and post-commit hooks a page did not commit); an error or a panic
	// cancels it.
	statementOK := false
	defer func() { endRead(statementOK) }()
	gen := newCascadesGenerator(c)
	gen.args = args
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return nil, translateFDBError(err)
	}
	// QueryContext expects a Rows-returning plan. A multi-statement
	// batch (MultiPlan) is always an update plan under today's
	// semantics; reject with the same message the pre-seam code used.
	if _, isMulti := plan.(*query.MultiPlan); isMulti {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation, "multi-statement queries are not supported")
	}
	// QueryContext returns rows; a DML (update) plan returns an affected-row
	// count, so it belongs on Exec, not Query. This is statement-layer
	// method routing (the analog of JDBC executeQuery rejecting an update
	// plan), not a Cascades limitation — DML plans plan and execute fine via
	// ExecContext. We reject before executing (no surprise mutation), a
	// deliberate divergence from Java's execute-then-throw (see DIVERGENCES).
	if plan.IsUpdate() {
		return nil, api.NewErrorf(api.ErrCodeNoResultSet,
			"query '%s' does not return result set, use JDBC executeUpdate method instead", sql)
	}
	result, err := plan.Execute(ctx)
	if err != nil {
		return nil, translateFDBError(err)
	}
	rows = rowsOrEmpty(result.Rows)
	if observe := api.ResultSetMetaDataObserver(ctx); observe != nil {
		if withMeta, ok := rows.(interface{ metaData() api.ResultSetMetaData }); ok {
			observe(withMeta.metaData())
		}
	}
	statementOK = true
	return rows, nil
}

// PlanExplain runs the SQL through the Cascades planner and returns
// the physical plan's Explain string without executing the query.
// Useful for testing plan structure (e.g. verifying sort elimination).
func (c *EmbeddedConnection) PlanExplain(ctx context.Context, sql string) (_ string, err error) {
	defer c.recoverInto(&err)
	if err := c.ensureCatalogInit(ctx); err != nil {
		return "", err
	}
	gen := newCascadesGenerator(c)
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return "", err
	}
	return plan.Explain(), nil
}

// execStatement routes a single parsed statement to the right handler.
func (c *EmbeddedConnection) execStatement(ctx context.Context, stmt antlrgen.IStatementContext) (int64, error) {
	if ddl := stmt.DdlStatement(); ddl != nil {
		create := ddl.CreateStatement()
		drop := ddl.DropStatement()
		var n int64
		var err error
		switch {
		case create != nil:
			n, err = c.execCreate(ctx, create)
		case drop != nil:
			n, err = c.execDrop(ctx, drop)
		case ddl.CreateTempFunction() != nil:
			n, err = c.execCreateTempFunction(ctx, ddl.CreateTempFunction().(*antlrgen.CreateTempFunctionContext))
		case ddl.DropTempFunction() != nil:
			n, err = c.execDropTempFunction(ctx, ddl.DropTempFunction().(*antlrgen.DropTempFunctionContext))
		default:
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "unsupported DDL statement")
		}
		// DDL changes schema metadata — invalidate cached query plans so
		// subsequent queries are re-planned against the new schema. A
		// temporary function changes none: plans that read one are keyed by
		// the transaction's functions (planCacheComponent).
		if err == nil && ddl.CreateTempFunction() == nil && ddl.DropTempFunction() == nil {
			c.invalidatePlanCache()
		}
		return n, err
	}
	// DML (INSERT/UPDATE/DELETE) no longer routes here — it executes through
	// the Cascades path (planDML). execStatement now handles only DDL and
	// transaction statements.
	if txn := stmt.TransactionStatement(); txn != nil {
		return c.execTransactionStatement(txn)
	}
	return 0, api.NewError(api.ErrCodeUnsupportedOperation, "unsupported statement type; supported: DDL, INSERT, UPDATE, DELETE")
}

// execTransactionStatement handles SQL COMMIT, ROLLBACK, and START TRANSACTION.
// These mirror what database/sql sends when applications use explicit transactions
// via the driver rather than BeginTx directly.
func (c *EmbeddedConnection) execTransactionStatement(txn antlrgen.ITransactionStatementContext) (int64, error) {
	switch {
	case txn.CommitStatement() != nil:
		if c.activeTx == nil {
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "COMMIT: no active transaction")
		}
		if err := c.activeTx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	case txn.RollbackStatement() != nil:
		if c.activeTx == nil {
			return 0, nil // ROLLBACK outside transaction is a no-op
		}
		return 0, c.activeTx.Rollback()
	case txn.StartTransaction() != nil:
		if c.activeTx != nil {
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "nested transactions are not supported")
		}
		// The transaction outlives this statement, so it takes no statement context.
		if _, err := c.beginTransaction(context.Background()); err != nil {
			return 0, err
		}
		return 0, nil
	default:
		return 0, api.NewErrorf(api.ErrCodeUnsupportedOperation, "unsupported transaction statement: %s", txn.GetText())
	}
}

// releaseStatementParams drops the statement's parameter bindings.
func (c *EmbeddedConnection) releaseStatementParams() {
	for _, release := range c.releaseParams {
		release()
	}
	c.releaseParams = nil
}

// translateFDBError maps known FDB wire errors to SQLSTATE error codes.
// Mirrors Java's ExceptionUtil.translateException for FDB-specific errors.
func translateFDBError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return err
	}
	// Java's recordCoreToRelationalException (ExceptionUtil.java:58-80) in its
	// order: a deserialization failure and a uniqueness violation before a
	// MetaDataException, which it tests on the exception thrown and not on its
	// causes (IsMetaDataException), so a MetaDataError that only caused
	// another error is not a 42000.
	//
	// The deserialization and already-exists arms match anywhere in the chain,
	// where Java tests the exception and its direct cause only (:68-70), so
	// the two differ when such an exception sits two or more exception layers
	// down (a RecordCoreError whose Cause wraps one, say). A chain depth
	// cannot express Java's rule: fmt.Errorf("...: %w") context links are not
	// exceptions, and a MetaDataError's first unwrap is its superclass
	// (errors.go), not its cause. Porting it exactly needs each Java-shaped
	// error's cause read as Java's getCause() reads it.
	var deserErr *recordlayer.RecordDeserializationError
	if errors.As(err, &deserErr) {
		return api.WrapError(api.ErrCodeDeserializationFailure, deserErr.Error(), err)
	}
	// A NULL for a field that cannot hold it, found as a row is transformed:
	// Java's SemanticException NULL_ASSIGNMENT (MessageHelpers.coerceObject),
	// XX000 with its message (measured).
	var nullAssignment *values.NullAssignmentError
	if errors.As(err, &nullAssignment) {
		return api.WrapError(api.ErrCodeInternalError,
			"A null value cannot be assigned to a variable that is of a non-nullable type.", err)
	}
	// Go-only: a save refusing a string that is not valid UTF-8, such as an
	// UPDATE of a row an older Go writer stored with one.
	var invalidUTF8 *recordlayer.InvalidUTF8StringError
	if errors.As(err, &invalidUTF8) {
		return api.WrapError(api.ErrCodeCharacterNotInRepertoire, invalidUTF8.Error(), err)
	}
	var existsErr *recordlayer.RecordAlreadyExistsError
	if errors.As(err, &existsErr) {
		return api.WrapError(api.ErrCodeUniqueConstraintViolation, existsErr.Error(), err)
	}
	// Secondary UNIQUE index violation (distinct from a duplicate primary
	// key) must also surface SQLSTATE 23505 — the deleted naive path mapped
	// this; the Cascades executor returns the raw record-layer error.
	var uniqErr *recordlayer.RecordIndexUniquenessViolationError
	if errors.As(err, &uniqErr) {
		return api.WrapErrorf(err, api.ErrCodeUniqueConstraintViolation,
			"unique index %q violated: value %v already exists", uniqErr.IndexName, uniqErr.IndexKey)
	}
	if recordlayer.IsMetaDataException(err) {
		return api.WrapError(api.ErrCodeSyntaxOrAccessViolation, recordlayer.OutermostJavaError(err).Error(), err)
	}
	// Execution-time "no record at this key" — most commonly UPDATE of a PK
	// column, whose save targets the new (nonexistent) key. This is Java's
	// exact path and code: Java has no plan-time PK guard; the in-place save
	// throws RecordDoesNotExistException, which ExceptionUtil does NOT map,
	// so it surfaces as ErrorCode.UNKNOWN. (The deleted Go naive path's
	// plan-time ErrCodeUnsupportedOperation reject was a Go-only divergence —
	// do not reintroduce it.)
	var notExistErr *recordlayer.RecordDoesNotExistError
	if errors.As(err, &notExistErr) {
		return api.WrapError(api.ErrCodeUnknown, "record does not exist", err)
	}
	if _, ok := exceptionutil.FDBErrorCode(err); ok {
		return exceptionutil.TranslateFDBError(err)
	}
	// ExceptionUtil's default: a RecordCoreException no arm above claims is
	// ErrorCode.UNKNOWN, and so is a non-RecordCore Java exception
	// (Query.InvalidExpressionException is an IllegalStateException).
	var recordCore recordlayer.RecordCoreException
	if errors.As(err, &recordCore) {
		return api.WrapError(api.ErrCodeUnknown, recordCore.Error(), err)
	}
	var invalidExpression *recordlayer.QueryInvalidExpressionError
	if errors.As(err, &invalidExpression) {
		return api.WrapError(api.ErrCodeUnknown, invalidExpression.Error(), err)
	}
	// No string fallback: every in-tree producer wraps FDB errors with %w,
	// so the typed errors.As lanes above are exhaustive (RFC-180 F-4). A
	// wrap that severs the chain is a bug at the wrap site — fix it there,
	// never by matching rendered text here.
	return err
}
