// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"math"
	"strings"
)

// CastValue converts a child Value's result to a target Type.
// Go handles the trivial conversions our existing corpus needs:
// int ↔ string (via strconv-free formatting), bool ↔
// int (false=0, true=1). Unknown conversions return nil (UNKNOWN) —
// extend the Evaluate switch when a corpus query needs a new pair.
type CastValue struct {
	Child  Value
	Target Type
}

// NewCastValue constructs a CastValue.
func NewCastValue(child Value, target Type) *CastValue {
	return &CastValue{Child: child, Target: target}
}

func (c *CastValue) Children() []Value { return []Value{c.Child} }
func (c *CastValue) Name() string      { return "cast" }

// Type is the target, NULL only when the operand can be (Java's CastValue);
// an untyped operand's type says nothing, so its cast stays nullable.
func (c *CastValue) Type() Type {
	if c.Target == nil {
		return UnknownType
	}
	st := c.Child.Type()
	nullable := st == nil || st.Code() == TypeCodeUnknown || st.Code() == TypeCodeNull || st.IsNullable()
	return WithNullability(c.Target, nullable)
}

// trimJavaWhitespace strips leading/trailing characters the way Java's
// String.trim() does — ONLY code points <= U+0020 — not the full Unicode
// whitespace set strings.TrimSpace removes. Numeric CAST(string AS
// INT/LONG/DOUBLE) delegates to Integer/Long/Double.parseXxx(s.trim()) in Java
// (CastValue.java:187,195,211), so e.g. CAST(NBSP+"5" AS INT) must THROW (NBSP,
// U+00A0, is not stripped) rather than yield 5 as strings.TrimSpace would.
func trimJavaWhitespace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// javaMathRound mirrors Math.round(double): nearest integer, ties toward
// positive infinity, with saturation at signed-64 bounds. The integer result
// must not travel through float64: Long.MAX_VALUE would round up to 2^63.
func javaMathRound(a float64) int64 {
	// Integer bit-ops on the IEEE-754 representation, exactly as Java does —
	// floor(a+0.5) can't be patched up in float (the correcting subtraction
	// rounds too).
	const (
		significandWidth = 53
		expBias          = 1023
		expBitMask       = int64(0x7FF0000000000000)
		signifBitMask    = int64(0x000FFFFFFFFFFFFF)
	)
	longBits := int64(math.Float64bits(a))
	biasedExp := (longBits & expBitMask) >> (significandWidth - 1)
	shift := (significandWidth - 2 + expBias) - biasedExp
	if (shift & -64) == 0 { // 0 <= shift < 64
		r := (longBits & signifBitMask) | (signifBitMask + 1)
		if longBits < 0 {
			r = -r
		}
		return ((r >> uint(shift)) + 1) >> 1
	}
	// Java's fallback is a saturating floating-to-long conversion. The upper
	// comparison is inclusive: float64(MaxInt64) is exactly 2^63.
	if a >= 0x1p63 {
		return math.MaxInt64
	}
	if a <= -0x1p63 {
		return math.MinInt64
	}
	if math.IsNaN(a) {
		return 0
	}
	return int64(a)
}

func javaMathRoundFloat(a float32) int64 {
	// Widening binary32 to binary64 is exact, so nearest-integer rounding is
	// unchanged. Math.round(float) saturates to int, not long.
	rounded := javaMathRound(float64(a))
	return min(max(rounded, math.MinInt32), math.MaxInt32)
}

func castFloatingToInteger(v float64, source, target TypeCode) (any, error) {
	if source == TypeCodeFloat {
		v = float64(float32(v))
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast NaN or Infinite to %v", target)}
	}
	if source == TypeCodeFloat {
		// Java FLOAT_TO_LONG boxes Math.round(float)'s int as Integer, which
		// cannot populate a LONG result record (RFC-256). Preserve the numeric
		// operation while using the declared SQL target's canonical Go carrier.
		return javaMathRoundFloat(float32(v)), nil
	}
	rounded := javaMathRound(v)
	if target == TypeCodeInt {
		return int64(int32(rounded)), nil
	}
	return rounded, nil
}

// CastEvaluated applies CAST to a value whose declared SQL source type is known.
// A float64 carrier alone cannot distinguish FLOAT from DOUBLE. This shares the
// scalar/array conversion used by CastValue without constructing a child Value.
func CastEvaluated(v any, source, target Type) (any, error) {
	return (&CastValue{Target: target}).castEvaluated(v, source)
}

func (c *CastValue) Evaluate(evalCtx any) (any, error) {
	v, err := c.Child.Evaluate(evalCtx)
	if err != nil {
		return nil, err
	}
	return c.castEvaluated(v, c.Child.Type())
}

// castEvaluated applies the cast to an already-evaluated runtime value. The
// array arm re-enters it per element with the declared source element type: an
// element is ALREADY the evaluated value, so it needs neither a throwaway Value
// node nor an eval context, but its Go carrier alone cannot distinguish
// FLOAT/DOUBLE or INT/LONG.
func (c *CastValue) castEvaluated(v any, source Type) (any, error) {
	if source != nil && source.Code() != TypeCodeUnknown && c.Target != nil && !CastTypesDefined(source, c.Target) {
		return nil, &InvalidCastError{Message: fmt.Sprintf("No cast defined from %v to %v", source.Code(), c.Target.Code())}
	}
	if v == nil {
		return nil, nil
	}
	if c.Target == nil {
		return nil, nil
	}
	sourceCode := TypeCodeUnknown
	if source != nil {
		sourceCode = source.Code()
	}
	// Each target arm converts or raises; a value it does not convert falls to
	// castNotConverted, which the per-target helpers also use.
	switch target := c.Target.Code(); target {
	case TypeCodeVector:
		return castToVector(c.Target, v, source, sourceCode)
	case TypeCodeEnum:
		return castToEnum(c.Target, v, sourceCode)
	case TypeCodeArray:
		return castToArray(c.Target, v, source)
	case TypeCodeInt:
		return castToInt(v, sourceCode)
	case TypeCodeLong:
		return castToLong(v, sourceCode)
	case TypeCodeBoolean:
		return castToBoolean(v, sourceCode)
	case TypeCodeString:
		return castToString(v, sourceCode)
	case TypeCodeDate:
		return castToDate(v, sourceCode)
	case TypeCodeTimestamp:
		return castToTimestamp(v, sourceCode)
	case TypeCodeFloat:
		return castToFloat(v, sourceCode)
	case TypeCodeDouble:
		return castToDouble(v, sourceCode)
	case TypeCodeUuid:
		return castToUUID(v)
	case TypeCodeBytes:
		return castToBytes(v)
	case TypeCodeRecord:
		return castToRecord(c.Target, v, source, sourceCode)
	default:
		return castNotConverted(v, sourceCode, target)
	}
}

// castNotConverted is the tail every non-converting arm reaches. Every arm
// converts or raises, as each of Java's cast operators does. An operand none of
// them converts is a cast error, never a NULL: a CAST takes its operand's
// nullability (Type), so a NULL from a non-NULL operand would break its NOT NULL
// type.
func castNotConverted(v any, sourceCode, target TypeCode) (any, error) {
	if sourceCode != TypeCodeUnknown {
		return nil, &InvalidCastError{Message: fmt.Sprintf("No cast defined from %v to %v", sourceCode, target)}
	}
	return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast %T to %v", v, target)}
}
