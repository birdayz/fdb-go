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
	"strconv"
)

// evaluateOperands shares the arithmetic operator implementation with scalar
// function spellings. Child types still select the static lanes; absent children
// select the runtime lanes for operands already promoted by the scalar catalog.
func (a *ArithmeticValue) evaluateOperands(l, r any) (any, error) {
	if l == nil || r == nil {
		return nil, nil
	}
	if a.Op.isBitOrBitmap() {
		return a.evalBitLane(l, r)
	}
	// STATIC-TYPE lane dispatch (Java ArithmeticValue's per-TypeCode
	// physical operators, keyed on the operands' STATIC types like
	// ADD_II/ADD_FF — never on the widened runtime representation):
	//   both INT            → int lane: exact int32 bounds (Math.addExact(int,int));
	//   max FLOAT (no DOUBLE) → float lane: float32 computation (ADD_FF/IF/LF —
	//                          overflow to ±Inf at the float32 boundary where
	//                          the double lane would return a finite value);
	//   otherwise            → the existing LONG/DOUBLE lanes below.
	// Operands with UNKNOWN static types keep the runtime-typed fallback —
	// the dispatch grows more precise as the resolver types more values
	// (WS-N Phase D).
	lc, rc := arithOperandCode(a.Left), arithOperandCode(a.Right)
	if a.Op == OpAdd && (lc == TypeCodeString || rc == TypeCodeString) {
		if out, handled := a.evalStringConcat(l, r, lc, rc); handled {
			return out, nil
		}
	}
	if lc == TypeCodeDouble || rc == TypeCodeDouble {
		otherOK := func(code TypeCode) bool {
			return code == TypeCodeDouble || code == TypeCodeFloat ||
				code == TypeCodeInt || code == TypeCodeLong
		}
		if otherOK(lc) && otherOK(rc) {
			// Java chooses its arithmetic physical operator from the static
			// TypeCodes. A common-typed CASE/COALESCE or a PromoteValue can
			// therefore declare DOUBLE while its selected Go carrier is still
			// int64; force the DOUBLE lane from the type, not the carrier.
			if out := a.evalFloat(l, r); out != nil {
				return out, nil
			}
		}
	}
	if lc == TypeCodeFloat || rc == TypeCodeFloat {
		otherOK := func(c TypeCode) bool {
			return c == TypeCodeFloat || c == TypeCodeInt || c == TypeCodeLong
		}
		if otherOK(lc) && otherOK(rc) {
			if out := a.evalFloat32(l, r); out != nil {
				return out, nil
			}
		}
	}
	if lc == TypeCodeInt && rc == TypeCodeInt {
		if out, handled, err := a.evalInt32(l, r); handled {
			return out, err
		}
	}
	// Float promotion: if either operand is float64 AND the other is numeric, use float arithmetic.
	_, lf := l.(float64)
	_, rf := r.(float64)
	if lf || rf {
		_, _, lNum := ToFloat64(l)
		_, _, rNum := ToFloat64(r)
		if lNum && rNum {
			return a.evalFloat(l, r), nil
		}
		return nil, &ScalarTypeMismatchError{
			Message: fmt.Sprintf("arithmetic type mismatch: %T %s %T", l, a.Op.Symbol(), r),
		}
	}
	li, lok := toInt64ForArith(l)
	ri, rok := toInt64ForArith(r)
	if !lok || !rok {
		return nil, &ScalarTypeMismatchError{
			Message: fmt.Sprintf("arithmetic type mismatch: %T %s %T", l, a.Op.Symbol(), r),
		}
	}
	switch a.Op {
	case OpAdd:
		out, ok := addInt64Checked(li, ri)
		if !ok {
			return nil, &ArithmeticOverflowError{Long: true}
		}
		return out, nil
	case OpSub:
		out, ok := subInt64Checked(li, ri)
		if !ok {
			return nil, &ArithmeticOverflowError{Long: true}
		}
		return out, nil
	case OpMul:
		out, ok := mulInt64Checked(li, ri)
		if !ok {
			return nil, &ArithmeticOverflowError{Long: true}
		}
		return out, nil
	case OpDiv:
		if ri == 0 {
			return nil, &ArithmeticDivisionByZeroError{}
		}
		if li == math.MinInt64 && ri == -1 {
			// Java DIV_LL is UNCHECKED `(long)l / (long)r` — the JVM wraps
			// MinLong / -1 back to MinLong with no exception (unlike
			// ADD/SUB/MUL, which use Math.*Exact). Go's `/` would panic on
			// exactly this pair, so the wrap is explicit. Parity, not taste.
			return int64(math.MinInt64), nil
		}
		return li / ri, nil
	case OpMod:
		if ri == 0 {
			return nil, &ArithmeticDivisionByZeroError{}
		}
		if li == math.MinInt64 && ri == -1 {
			return int64(0), nil
		}
		return li % ri, nil
	}
	return nil, nil
}

func (a *ArithmeticValue) evalFloat(l, r any) any {
	lf, _, lok := ToFloat64(l)
	rf, _, rok := ToFloat64(r)
	if !lok || !rok {
		return nil
	}
	switch a.Op {
	case OpAdd:
		return lf + rf
	case OpSub:
		return lf - rf
	case OpMul:
		return lf * rf
	case OpDiv:
		// IEEE-754 floating division: x/0.0 -> ±Inf, 0.0/0.0 -> NaN.
		// Java (and SQL for approximate-numeric types) returns these
		// rather than raising; only INTEGER division by zero errors.
		return lf / rf
	case OpMod:
		return math.Mod(lf, rf)
	}
	return nil
}

// evalFloat32 is the FLOAT lane (Java ADD_FF/IF/LF …): computation in
// float32, so overflow saturates to ±Inf at the float32 boundary and
// low-bit rounding matches Java's per-operation float math. Returns the
// float32 result widened to the row-domain float64 carrier; nil when an
// operand isn't numeric (caller falls through to the generic lanes).
func (a *ArithmeticValue) evalFloat32(l, r any) any {
	lf, lok := toFloat32Operand(l)
	rf, rok := toFloat32Operand(r)
	if !lok || !rok {
		return nil
	}
	var out float32
	switch a.Op {
	case OpAdd:
		out = lf + rf
	case OpSub:
		out = lf - rf
	case OpMul:
		out = lf * rf
	case OpDiv:
		out = lf / rf
	case OpMod:
		out = float32(math.Mod(float64(lf), float64(rf)))
	default:
		return nil
	}
	return float64(out)
}

// evalStringConcat is Java's ADD string family
// (ArithmeticValue.java ADD_IS/LS/FS/DS/SI/SL/SF/SD/SS): `+` with a
// STRING operand CONCATENATES, rendering the numeric side exactly as
// Java's string coercion would (Integer/Long decimal, Float/Double via
// their toString — ".0" on whole values, upper-case E exponents,
// Infinity/-Infinity/NaN spellings). handled=false when the other
// operand's static code is outside the Java table (the caller's
// generic arms then error as before).
func (a *ArithmeticValue) evalStringConcat(l, r any, lc, rc TypeCode) (any, bool) {
	render := func(v any, code TypeCode) (string, bool) {
		switch code {
		case TypeCodeString:
			s, ok := v.(string)
			return s, ok
		case TypeCodeInt, TypeCodeLong:
			iv, ok := toInt64ForArith(v)
			if !ok {
				return "", false
			}
			return strconv.FormatInt(iv, 10), true
		case TypeCodeFloat:
			f64, _, ok := ToFloat64(v)
			if !ok {
				return "", false
			}
			return javaFloatString(float64(float32(f64)), 32), true
		case TypeCodeDouble:
			f64, _, ok := ToFloat64(v)
			if !ok {
				return "", false
			}
			return javaFloatString(f64, 64), true
		default:
			return "", false
		}
	}
	ls, lok := render(l, lc)
	rs, rok := render(r, rc)
	if !lok || !rok {
		return nil, false
	}
	return ls + rs, true
}

// javaFloatString renders a float exactly the way Java's
// Float.toString / Double.toString does (the Java SE contract):
//   - 1e-3 ≤ |v| < 1e7 (and zero) render in DECIMAL form, whole values
//     completed with ".0" (2e6 → "2000000.0", 0.001 → "0.001");
//   - everything else renders in "computerized scientific notation":
//     one digit before the point, ".0"-completed mantissa, upper-case E,
//     no plus sign, no zero-padded exponent (1e7 → "1.0E7",
//     1e-4 → "1.0E-4");
//   - the special values spell Infinity/-Infinity/NaN.
//
// The DIGITS come from the Schubfach engine (schubfach.go) — the JDK
// 19+ algorithm — not Go's shortest-decimal strconv: the two agree on
// normal values but diverge on subnormals (Double.MIN_VALUE: Java
// "4.9E-324", Go "5e-324"). The layout is forced here because Go's 'g'
// format picks its own form boundary and zero-pads exponents.
func javaFloatString(f float64, bits int) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	neg := math.Signbit(f)
	var digits uint64
	var e int
	if bits == 32 {
		digits, e = javaFloatDigits(float32(math.Abs(f)))
	} else {
		digits, e = javaDoubleDigits(math.Abs(f))
	}
	return javaRenderDigits(neg, digits, e)
}

// JavaDoubleToString is Java's Double.toString(double).
func JavaDoubleToString(f float64) string { return javaFloatString(f, 64) }

// toFloat32Operand converts a FLOAT-lane operand to float32. Integer
// operands convert DIRECTLY int64→float32 (Java's ADD_LF does `(float)l`
// in one rounding step; routing through float64 first would double-round
// longs above 2^53 near float32 ties).
func toFloat32Operand(v any) (float32, bool) {
	if li, ok := toInt64ForArith(v); ok {
		return float32(li), true
	}
	f64, _, ok := ToFloat64(v)
	if !ok {
		return 0, false
	}
	return float32(f64), true
}

// evalBitLane is the bit and bitmap physical operators (ArithmeticValue.java:
// 500-522): the II lane in int32 (Java's (int) operands, multiplyExact and
// subtractExact over int), the others in int64. An INT lane whose runtime
// operands lie outside int32 (a static type the value did not honour) runs
// in int64, as evalInt32 does, rather than emulate a truncation no valid
// execution produces. Without a lane (an operand's type unknown) the int32
// lane is taken when the operands' static types are both INT.
func (a *ArithmeticValue) evalBitLane(l, r any) (any, error) {
	li, lok := toInt64ForArith(l)
	ri, rok := toInt64ForArith(r)
	if !lok || !rok {
		return nil, &ScalarTypeMismatchError{
			Message: fmt.Sprintf("arithmetic type mismatch: %T %s %T", l, a.Op.Symbol(), r),
		}
	}
	intLane := arithOperandCode(a.Left) == TypeCodeInt && arithOperandCode(a.Right) == TypeCodeInt
	if a.lane != nil {
		intLane = a.lane.Left == TypeCodeInt && a.lane.Right == TypeCodeInt
	}
	if intLane && (li > math.MaxInt32 || li < math.MinInt32 || ri > math.MaxInt32 || ri < math.MinInt32) {
		intLane = false
	}
	// fits reports whether v is in the lane's width: int32 on the II lane.
	fits := func(v int64) bool { return !intLane || (v >= math.MinInt32 && v <= math.MaxInt32) }
	floorDiv := func() (int64, error) {
		if ri == 0 {
			return 0, &ArithmeticDivisionByZeroError{}
		}
		return floorDivInt64(li, ri), nil
	}
	// multiplyExact(floorDiv(l, r), r) in the lane's width.
	bucketOffset := func() (int64, error) {
		q, err := floorDiv()
		if err != nil {
			return 0, err
		}
		prod, ok := mulInt64Checked(q, ri)
		if !ok || !fits(prod) {
			return 0, &ArithmeticOverflowError{Long: !intLane}
		}
		return prod, nil
	}
	switch a.Op {
	case OpBitOr:
		return li | ri, nil
	case OpBitAnd:
		return li & ri, nil
	case OpBitXor:
		return li ^ ri, nil
	case OpBitmapBucketNumber:
		return floorDiv()
	case OpBitmapBucketOffset:
		return bucketOffset()
	case OpBitmapBitPosition:
		prod, err := bucketOffset()
		if err != nil {
			return nil, err
		}
		diff, ok := subInt64Checked(li, prod)
		if !ok || !fits(diff) {
			return nil, &ArithmeticOverflowError{Long: !intLane}
		}
		return diff, nil
	}
	return nil, fmt.Errorf("arithmetic operator %d is not a bit or bitmap operator", a.Op)
}

// evalInt32 is the INT lane (Java ADD_II/SUB_II/MUL_II via
// Math.*Exact(int,int)): both operands statically INT, arithmetic bounds
// checked at the int32 boundary — `int_col + int_col` crossing 2^31 errors
// with the overflow class where the LONG lane would silently return the
// wide value. DIV_II/MOD_II mirror the long lane's zero/MinInt semantics at
// 32 bits (Java (int) division wraps MinInt/-1). handled=false when an
// operand isn't an admitted integer (caller falls through).
func (a *ArithmeticValue) evalInt32(l, r any) (out any, handled bool, err error) {
	li, lok := toInt64ForArith(l)
	ri, rok := toInt64ForArith(r)
	if !lok || !rok {
		return nil, false, nil
	}
	// Inputs outside the int32 range mean the STATIC type lied about the
	// runtime value (an INT column cannot hold them; Java's (int) cast
	// would silently truncate, which is unreachable there because typing
	// guarantees the range). Fall through to the LONG lane rather than
	// emulate a truncation no valid execution produces.
	if li > math.MaxInt32 || li < math.MinInt32 || ri > math.MaxInt32 || ri < math.MinInt32 {
		return nil, false, nil
	}
	switch a.Op {
	case OpAdd, OpSub, OpMul:
		var out int64
		switch a.Op {
		case OpAdd:
			out = li + ri
		case OpSub:
			out = li - ri
		case OpMul:
			out = li * ri
		}
		if out > math.MaxInt32 || out < math.MinInt32 {
			return nil, true, &ArithmeticOverflowError{}
		}
		return out, true, nil
	case OpDiv:
		if ri == 0 {
			return nil, true, &ArithmeticDivisionByZeroError{}
		}
		if li == math.MinInt32 && ri == -1 {
			// Java DIV_II is `(int)l / (int)r` — wraps to MinInt.
			return int64(math.MinInt32), true, nil
		}
		return li / ri, true, nil
	case OpMod:
		if ri == 0 {
			return nil, true, &ArithmeticDivisionByZeroError{}
		}
		return li % ri, true, nil
	}
	return nil, false, nil
}

func toInt64ForArith(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case int16:
		return int64(n), true
	case int8:
		return int64(n), true
	case uint64:
		// The tuple layer decodes positive integers above math.MaxInt64 as
		// uint64; the LOSSLESS half joins integer arithmetic (the
		// comparators already admit the whole domain — CompareExactInts).
		// Values above MaxInt64 stay declined: int64 arithmetic cannot
		// represent them and Java's equivalent is BigInteger territory.
		if n <= math.MaxInt64 {
			return int64(n), true
		}
	case uint:
		if uint64(n) <= math.MaxInt64 {
			return int64(n), true
		}
	}
	return 0, false
}

// addInt64Checked / subInt64Checked / mulInt64Checked are Java's
// Math.addExact / subtractExact / multiplyExact.
//
// Add/Sub overflow: signed-overflow detection via the standard
// "different sign" check (well-defined under int64 wrap semantics).
// Mul: defer to math/bits to avoid the full multiword arithmetic
// inline.
func addInt64Checked(a, b int64) (int64, bool) {
	r := a + b
	if (a > 0 && b > 0 && r < a) || (a < 0 && b < 0 && r > a) {
		return 0, false
	}
	return r, true
}

func subInt64Checked(a, b int64) (int64, bool) {
	r := a - b
	if (b > 0 && r > a) || (b < 0 && r < a) {
		return 0, false
	}
	return r, true
}

func mulInt64Checked(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	r := a * b
	// Reverse-divide to detect overflow. The MinInt64 * -1 case is
	// the one a/b == 1 wouldn't catch — handle explicitly.
	if a == math.MinInt64 && b == -1 || b == math.MinInt64 && a == -1 {
		return 0, false
	}
	if r/b != a {
		return 0, false
	}
	return r, true
}
