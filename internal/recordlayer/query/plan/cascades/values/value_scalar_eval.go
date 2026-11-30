// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// scalarFunctionEvaluator evaluates one catalogued scalar operator. name is
// the spelling the caller used (aliases share an operator), which the
// GREATEST/LEAST and date-part errors report.
type scalarFunctionEvaluator func(name string, args []any) (any, error)

// scalarFunctionEvaluators is the evaluator dispatch table, indexed by
// scalarFunctionOperator. It is a fixed array built from a literal: a lookup is
// one bounds check and one indirect call, with no hashing and no allocation.
// The statement-clock operators have no entry; evalScalarFunctionCtx answers
// them before this table is reached.
var scalarFunctionEvaluators = [scalarFunctionStatementTimestamp + 1]scalarFunctionEvaluator{
	scalarFunctionUpper:       evalScalarUpper,
	scalarFunctionLower:       evalScalarLower,
	scalarFunctionLength:      evalScalarLength,
	scalarFunctionOctetLength: evalScalarOctetLength,
	scalarFunctionAbs:         evalScalarAbs,
	scalarFunctionFloor:       evalScalarFloor,
	scalarFunctionCeil:        evalScalarCeil,
	scalarFunctionRound:       evalScalarRound,
	scalarFunctionPi:          evalScalarPi,
	scalarFunctionSqrt:        evalScalarSqrt,
	scalarFunctionPower:       evalScalarPower,
	scalarFunctionCoalesce:    evalScalarCoalesce,
	scalarFunctionNullIf:      evalScalarNullIf,
	scalarFunctionTrim:        evalScalarTrim,
	scalarFunctionLTrim:       evalScalarLTrim,
	scalarFunctionRTrim:       evalScalarRTrim,
	scalarFunctionConcat:      evalScalarConcat,
	scalarFunctionConcatWS:    evalScalarConcatWS,
	scalarFunctionSubstring:   evalScalarSubstring,
	scalarFunctionReplace:     evalScalarReplace,
	scalarFunctionSign:        evalScalarSign,
	scalarFunctionMod:         evalScalarMod,
	scalarFunctionIfNull:      evalScalarIfNull,
	scalarFunctionIf:          evalScalarIf,
	scalarFunctionGreatest:    evalScalarGreatest,
	scalarFunctionLeast:       evalScalarLeast,
	scalarFunctionExp:         evalScalarExp,
	scalarFunctionLn:          evalScalarLn,
	scalarFunctionLog:         evalScalarLog,
	scalarFunctionReverse:     evalScalarReverse,
	scalarFunctionPosition:    evalScalarPosition,
	scalarFunctionLeft:        evalScalarLeft,
	scalarFunctionRight:       evalScalarRight,
	scalarFunctionDatePart:    evalScalarDatePart,
}

// evalScalarFunction dispatches catalogued scalar operators, including the
// internal IF/NULLIF forms that are deliberately excluded from Cascades SQL
// admission. NULL argument propagates to NULL result (SQL standard), returned
// as (nil, nil). Genuine decline edges — unknown function, wrong arity, a
// non-coercible arg type, or an out-of-domain math input that SQL degrades to
// NULL — also return (nil, nil): the value becomes SQL NULL rather than
// erroring. The data-dependent error edges return a typed error so the
// executor maps it to a SQLSTATE:
//
//   - ABS(MinInt64)             → *ArithmeticOverflowError       (22003)
//   - integral MOD(x, 0)        → *ArithmeticDivisionByZeroError (22012)
//   - SQRT(negative)            → *InvalidArgumentError          (22023)
//   - GREATEST/LEAST mixed type → *ScalarTypeMismatchError       (22000)
//
// (nil, nil) is SQL NULL; (nil, err) is a runtime error — the two are now
// unambiguous, which is the whole point of the error channel.
func evalScalarFunction(name string, args []any) (any, error) {
	definition, ok := scalarFunctionDefinitionFor(name)
	if !ok || int(definition.operator) >= len(scalarFunctionEvaluators) {
		return nil, nil
	}
	evaluate := scalarFunctionEvaluators[definition.operator]
	if evaluate == nil {
		// CURRENT_TIMESTAMP / CURRENT_DATE / CURRENT_TIME / LOCALTIME
		// live in evalScalarFunctionCtx — they need the evalCtx's
		// StatementClock; a single authority so the strict path can
		// never fork the timestamp semantics.
		return nil, nil
	}
	return evaluate(name, args)
}
