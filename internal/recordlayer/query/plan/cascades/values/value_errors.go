// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// ArithmeticComplexOperandError is Java's SemanticException
// ARGUMENT_TO_ARITHMETIC_OPERATOR_IS_OF_COMPLEX_TYPE, raised by
// ArithmeticValue.encapsulate (ArithmeticValue.java:215-220) for an operand
// whose type is not primitive (ENUM, RECORD, UUID, ARRAY).
type ArithmeticComplexOperandError struct{}

func (*ArithmeticComplexOperandError) Error() string {
	return "The argument to an arithmetic operator expecting an argument of a primitive type, is invoked with an argument of a complex type, e.g. an array or a record."
}

// ArithmeticLaneMismatchError is Java's VerifyException from
// ArithmeticValue.encapsulate (ArithmeticValue.java:226-229): no physical
// operator takes the two operand types.
type ArithmeticLaneMismatchError struct{}

func (*ArithmeticLaneMismatchError) Error() string {
	return "unable to encapsulate arithmetic operation due to type mismatch(es)"
}

// ArithmeticDivisionByZeroError is returned by ArithmeticValue.Evaluate
// when division or modulo by zero is attempted. Callers (the executor)
// convert this to the appropriate SQL error.
type ArithmeticDivisionByZeroError struct{}

func (*ArithmeticDivisionByZeroError) Error() string {
	return "division by zero"
}

// ArithmeticOverflowError is returned by ArithmeticValue.Evaluate
// when integer arithmetic overflows. Callers (the executor) convert
// this to SQLSTATE 22003 NUMERIC_VALUE_OUT_OF_RANGE. Long marks an
// overflow in a LONG lane, whose message is Java's Math.*Exact(long)
// "long overflow"; an INT lane's is "integer overflow".
type ArithmeticOverflowError struct {
	Long bool
}

func (e *ArithmeticOverflowError) Error() string {
	if e.Long {
		return "long overflow"
	}
	return "integer overflow"
}

// ScalarTypeMismatchError is a GREATEST/LEAST argument or field assignment of the wrong
// type (Java's SemanticException INCOMPATIBLE_TYPE); SQL reports it as 22000.
type ScalarTypeMismatchError struct {
	Message string
}

func (e *ScalarTypeMismatchError) Error() string {
	return e.Message
}

// InvalidCastError is returned by CastValue.Evaluate when a cast
// is out of range or structurally invalid (NaN→INT, overflow, etc.).
// The executor converts this to SQLSTATE 22F3H INVALID_CAST.
type InvalidCastError struct {
	Message string
}

// Error is Java's SemanticException text for INVALID_CAST: the code's own
// message, "Invalid cast operation", then the detail
// (SemanticException.java:89), which is the message the target reports.
func (e *InvalidCastError) Error() string {
	return "Invalid cast operation " + e.Message
}

// InvalidUUIDValueError mirrors SemanticException.INVALID_UUID_VALUE: a string
// read as a UUID (STRING_TO_UUID, by CAST or by promotion into a UUID slot) is
// not one. Java's relational layer leaves the code in INTERNAL_ERROR (XX000,
// ExceptionUtil.translateErrorCode's default arm) with this message; it is not
// an INVALID_CAST, even from a CAST.
type InvalidUUIDValueError struct {
	Value string
}

func (e *InvalidUUIDValueError) Error() string {
	return "Invalid UUID value for the UUID type " + e.Value
}

// InvalidEnumValueError mirrors SemanticException.INVALID_ENUM_VALUE: the
// string comparand is not a declared member of the target enum.
type InvalidEnumValueError struct {
	Value string
}

func (e *InvalidEnumValueError) Error() string {
	return "Invalid enum value for the enum type " + e.Value
}

// InvalidArgumentError is returned by a scalar function when an argument
// is outside the function's mathematical domain — currently SQRT of a
// negative number. The executor converts this to SQLSTATE 22023
// INVALID_PARAMETER_VALUE. Distinct from ScalarTypeMismatchError (wrong
// argument *type*); this is a wrong argument *value* of the right type.
type InvalidArgumentError struct {
	Message string
}

func (e *InvalidArgumentError) Error() string {
	return e.Message
}

// AggregateEvalError is returned by AggregateValue.Evaluate when an
// aggregate node is reached on the per-row scalar evaluation path —
// e.g. an aggregate used in WHERE (`WHERE COUNT(*) > 0`). Java rejects
// this shape at plan time ("unable to eval an aggregation function with
// eval()"); Go's planner does not yet (TODO: plan-time rejection of
// aggregate-in-scalar-context), so the misuse reaches row eval. It is
// genuinely reachable from user query data, so it must return an error
// rather than panic (RFC-087 residual-panic audit, gate #1). The
// executor maps this to SQLSTATE 42803 (grouping error).
type AggregateEvalError struct {
	Message string
}

func (e *AggregateEvalError) Error() string {
	return e.Message
}
