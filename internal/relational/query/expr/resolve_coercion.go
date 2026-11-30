// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// promoteStringComparandToUuid types a STRING comparand compared against a UUID
// operand as UUID, mirroring Java (where the comparand is a java.util.UUID, not
// a String). A UUID column has no native proto/SQL primitive — `uuid_col =
// '<uuid>'` arrives with the column typed UUID and the literal typed STRING.
// Without this promotion the comparand evaluates to a Go string: an index-scan
// range packs a 0x02 string tuple element that never matches the 0x30 UUID
// entry, and the residual/filter path (predicates.cmpAny) has no string↔[16]byte
// arm so it returns UNKNOWN. Wrapping the STRING operand in a PromoteValue
// toward the UUID type makes it parse to a neutral [16]byte at eval time
// (PromoteValue.Evaluate's STRING_TO_UUID arm), which the executor's scan packer
// then seeks as a tuple.UUID and cmpAny compares as [16]byte==[16]byte.
//
// This is comparand TYPING (a semantic property of the value), deliberately NOT
// gated on the SARG operator whitelist the numeric widenConstAgainstDoubleColumn
// sibling uses: for numerics cmpAny widens int↔float at compare time so a
// non-SARG operator (e.g. IS DISTINCT FROM) still compares correctly unpromoted,
// but cmpAny cannot compensate for string-vs-[16]byte, so EVERY comparison
// operator that reaches here (=, <>, <, <=, >, >=, IS [NOT] DISTINCT FROM) must
// type its comparand or return wrong rows. LIKE/STARTS_WITH/IN take separate
// resolvers, so only genuine equality/ordering/distinct-from ops arrive.
//
// A col-vs-col UUID join (both sides already UUID) is left untouched — its
// comparand already evaluates to [16]byte, so no string coercion is needed and
// none is inserted (this is the INL-join-key case a positional mask got wrong).
func promoteStringComparandToUuid(_ predicates.ComparisonType, left, right values.Value) (values.Value, values.Value) {
	lt, rt := left.Type(), right.Type()
	if lt == nil || rt == nil {
		return left, right
	}
	if values.IsUuid(lt) && promotableToUuid(rt) {
		return left, values.NewPromoteValue(right, lt)
	}
	if values.IsUuid(rt) && promotableToUuid(lt) {
		return values.NewPromoteValue(left, rt), right
	}
	return left, right
}

// promotableToUuid reports whether a comparand of type t, compared against a
// UUID operand, should be typed UUID. STRING is the literal case
// (`uuid_col = '<uuid>'`); UNKNOWN covers a bound parameter (`uuid_col = ?`,
// ParameterValue.Typ stays UnknownType until inference — which never types it
// UUID) reached via the exported planner path (the sqldriver substitutes `?`
// as text, so it lands as a STRING there, but PlanRecordQueryWithMetadata +
// ParameterValue bindings do not). Wrapping either in PromoteValue(UUID) is
// safe: PromoteValue.Evaluate parses a bound string to [16]byte and passes a
// non-string (already-[16]byte, or a genuinely mismatched value) through
// unchanged, so a non-string parameter degrades to the same UNKNOWN compare it
// gave before — never a wrong-typed tuple probe.
func promotableToUuid(t values.Type) bool {
	switch t.Code() {
	case values.TypeCodeString, values.TypeCodeUnknown:
		return true
	default:
		return false
	}
}

// widenConstAgainstDoubleColumn fixes a cross-type index-SARG hole: when one
// operand of an ordered/equality comparison is a compile-time CONSTANT NARROWER
// than DOUBLE (an INT/LONG integer, or a binary32 FLOAT) and the other is a
// non-constant DOUBLE-typed value (typically an indexed column), it widens the
// constant to a DOUBLE constant (e.g. `5` → `5.0`). Without this the constant is
// packed into the index range under its own tuple type code — int, or 0x20
// single-float — which never interleaves with the column's 0x21 tuple-double
// entries: an equality probe misses every row and an inequality range
// degenerates to all-or-nothing. Coercing the constant to the column's type
// makes the SARG pack it under the right tuple type while leaving the (indexed)
// column operand untouched, so its index is still matched.
//
// The FLOAT arm widens the ALREADY-ROUNDED binary32 value rather than the
// original literal: `d = CAST(0.1 AS FLOAT)` must compare d against the binary32
// value of 0.1 promoted back to binary64, which is NOT binary64 0.1. Rounding
// happens in CastValue; this only re-declares the type so the value packs under
// the column's wire code.
//
// Deliberately NARROW — only a constant vs a DOUBLE non-constant. INT↔LONG share
// tuple encoding (no fix needed; wrapping would needlessly do work), and the
// col-vs-col cases go through promoteColumnColumnNumeric. The residual
// (non-index) path already coerces via cmpAny, so this only changes the value's
// declared type, never the matched rows for non-index cases.
func widenConstAgainstDoubleColumn(op predicates.ComparisonType, left, right values.Value) (values.Value, values.Value) {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
		predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq,
		predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
	default:
		return left, right
	}
	lc, rc := values.IsConstantValue(left), values.IsConstantValue(right)
	if lc == rc { // need exactly one constant operand
		return left, right
	}
	constV, colV := left, right
	if rc {
		constV, colV = right, left
	}
	ct, colt := constV.Type(), colV.Type()
	if ct == nil || colt == nil {
		return left, right
	}
	narrowerThanDouble := ct.Code() == values.TypeCodeInt || ct.Code() == values.TypeCodeLong ||
		ct.Code() == values.TypeCodeFloat
	if !narrowerThanDouble || colt.Code() != values.TypeCodeDouble {
		return left, right
	}
	cv, ok := values.EvaluateConstant(constV)
	if !ok {
		return left, right
	}
	var f float64
	switch n := cv.(type) {
	case int64:
		f = float64(n)
	case int32:
		f = float64(n)
	case int:
		f = float64(n)
	case float64:
		// A FLOAT-typed constant already carries binary32 precision (CastValue's
		// FLOAT arm rounded it); widening to binary64 is exact and lossless.
		f = n
	case float32:
		f = float64(n)
	default:
		return left, right
	}
	// Typ: colt (the COLUMN's actual DOUBLE type) is load-bearing — do NOT change it
	// to a generic float/double type var. The SARG packing path keys on the declared
	// column type to choose the FDB tuple type code; using anything but the column's
	// own type descriptor would encode the value with a different wire type and
	// silently miss every index entry (the bug this function fixes).
	coerced := &values.ConstantValue{Value: f, Typ: colt}
	if lc {
		return coerced, right
	}
	return left, coerced
}

// narrowFloatConstAgainstInt is widenConstAgainstDoubleColumn's INVERSE:
// a DOUBLE/FLOAT compile-time CONSTANT compared against a non-constant
// INT/LONG-typed value (an integer column) packs as a tuple-double
// against int-encoded index/PK entries — a different tuple type code,
// so an equality probe silently missed every row (`bigint_col = 1.0`
// returned empty where Java compares 1 = 1.0 true) and range bounds
// ordered by type code, not value. An INTEGRAL constant narrows to the
// column's integer type (same value, correct tuple code); a
// NON-integral bound rewrites to the equivalent integer predicate:
//
//	col >  1.5  ≡  col >= 2      col <  1.5  ≡  col <= 1
//	col >= 1.5  ≡  col >= 2      col <= 1.5  ≡  col <= 1
//
// Equality/inequality against a non-integral constant stays as-is:
// `=` matches nothing (value-correct on any path) and `<>` is served
// by the residual comparison, which widens numerics itself.
func narrowFloatConstAgainstInt(op predicates.ComparisonType, left, right values.Value) (predicates.ComparisonType, values.Value, values.Value) {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
		predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq,
		predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
	default:
		return op, left, right
	}
	lc, rc := values.IsConstantValue(left), values.IsConstantValue(right)
	if lc == rc {
		return op, left, right
	}
	constV, colV := left, right
	if rc {
		constV, colV = right, left
	}
	ct, colt := constV.Type(), colV.Type()
	if ct == nil || colt == nil {
		return op, left, right
	}
	isFloatConst := ct.Code() == values.TypeCodeDouble || ct.Code() == values.TypeCodeFloat
	isIntCol := colt.Code() == values.TypeCodeInt || colt.Code() == values.TypeCodeLong
	if !isFloatConst || !isIntCol {
		return op, left, right
	}
	cv, ok := values.EvaluateConstant(constV)
	if !ok {
		return op, left, right
	}
	f, fok := cv.(float64)
	if !fok {
		return op, left, right
	}
	if math.IsNaN(f) {
		return op, left, right
	}
	// A bound BEYOND the int64 range: the raw double would pack with the
	// wrong tuple type code (ordering by type, not value — the bug this
	// helper fixes), so clamp the ORDERED ops to the always-true/false
	// integer form instead: every int64 is > -1e19, none is > 1e19.
	// Equality leaves as-is (a probe that misses everything IS the
	// correct empty result); inequality reaches the residual comparison,
	// which widens numerics itself.
	if math.IsInf(f, 0) || f < math.MinInt64 || f >= math.MaxInt64 {
		return clampOutOfRangeFloatBound(op, left, right, lc, f, colt)
	}
	integral := f == math.Trunc(f)
	var n int64
	if integral {
		n = int64(f)
	} else {
		var rewritten bool
		op, n, rewritten = rewriteNonIntegralFloatBound(op, lc, f)
		if !rewritten {
			return op, left, right
		}
	}
	// Typ: colt (the COLUMN's integer type) is load-bearing for the SARG
	// packing path, exactly as in widenConstAgainstDoubleColumn.
	coerced := &values.ConstantValue{Value: n, Typ: colt}
	if lc {
		return op, coerced, right
	}
	return op, left, coerced
}

// clampOutOfRangeFloatBound rewrites a bound beyond the int64 range: the
// ORDERED ops clamp to the always-true/false integer form, equality leaves
// as-is.
func clampOutOfRangeFloatBound(op predicates.ComparisonType, left, right values.Value, lc bool, f float64, colt values.Type) (predicates.ComparisonType, values.Value, values.Value) {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals:
		return op, left, right
	}
	below := f < 0 // out of range on the NEGATIVE side
	clamp := int64(math.MaxInt64)
	if below {
		clamp = math.MinInt64
	}
	colRelOp := op
	if lc {
		colRelOp = mirrorOp(op)
	}
	// col > +huge / col >= +huge → false ≡ col > MaxInt64;
	// col < +huge / col <= +huge → true ≡ col <= MaxInt64;
	// col > -huge / col >= -huge → true ≡ col >= MinInt64;
	// col < -huge / col <= -huge → false ≡ col < MinInt64.
	switch colRelOp {
	case predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
		if below {
			colRelOp = predicates.ComparisonGreaterThanEq
		} else {
			colRelOp = predicates.ComparisonGreaterThan
		}
	case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq:
		if below {
			colRelOp = predicates.ComparisonLessThan
		} else {
			colRelOp = predicates.ComparisonLessThanOrEq
		}
	}
	if lc {
		op = mirrorOp(colRelOp)
	} else {
		op = colRelOp
	}
	coerced := &values.ConstantValue{Value: clamp, Typ: colt}
	if lc {
		return op, coerced, right
	}
	return op, left, coerced
}

// rewriteNonIntegralFloatBound rewrites a non-integral float bound to the
// tightest integer predicate; ok=false leaves the comparison as-is.
func rewriteNonIntegralFloatBound(op predicates.ComparisonType, lc bool, f float64) (predicates.ComparisonType, int64, bool) {
	var n int64
	// Rewrite the bound to the tightest integer predicate. The op
	// direction is relative to the COLUMN side: when the constant is
	// on the LEFT (`1.5 < col`), the column-relative op is mirrored.
	colRelOp := op
	if lc {
		colRelOp = mirrorOp(op)
	}
	switch colRelOp {
	case predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
		n = int64(math.Ceil(f))
		colRelOp = predicates.ComparisonGreaterThanEq
	case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq:
		n = int64(math.Floor(f))
		colRelOp = predicates.ComparisonLessThanOrEq
	default:
		// Equality family with a non-integral constant: leave as-is.
		return op, 0, false
	}
	if lc {
		op = mirrorOp(colRelOp)
	} else {
		op = colRelOp
	}
	return op, n, true
}

// constAsFloat64 widens a plan-time-evaluated numeric literal (whatever
// concrete Go type EvaluateConstant handed back) to float64, the common
// working precision for the exactness/ceil/floor arithmetic below.
func constAsFloat64(cv any) (float64, bool) {
	switch n := cv.(type) {
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case int:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	}
	return 0, false
}

// narrowConstAgainstFloatColumn fixes the cross-WIDTH sibling of
// widenConstAgainstDoubleColumn/narrowFloatConstAgainstInt: an INT/LONG/DOUBLE
// compile-time CONSTANT compared against a non-constant FLOAT (32-bit)
// value (an indexed FLOAT column) packs the wrong FDB tuple type code
// (0x21 double, or a bare int code) against the column's 0x20 single-float
// index entries — an equality probe misses every row and an inequality
// range degenerates to all-or-nothing, exactly like the int-vs-DOUBLE bug,
// just one width narrower. `f = 1.5` / `f > 1.0` against an indexed FLOAT
// column returned ZERO rows for every comparison before this: FLOAT was
// the only numeric column type NO widen/narrow rule covered at all.
//
// Unlike widenConstAgainstDoubleColumn, this function checks exactness. The
// two are asymmetric for a REASON, and the asymmetry is easy to misread as an
// oversight:
//
//   - int→double is NOT always exact — float64 has a 53-bit mantissa, so any
//     |n| > 2^53 rounds. But widening anyway is CORRECT: SQL converts an exact
//     numeric to approximate when comparing the two, so `double_col = 2^53+1`
//     legitimately matches a stored 2^53. Postgres agrees. Adding an exactness
//     check there would DECLINE a conversion the standard mandates and turn
//     correct rows into missing ones.
//   - float64→float32 is different: the FLOAT column's index entries are packed
//     under a different tuple type code, so a non-exact narrowing does not just
//     lose precision, it probes a key that cannot exist. That is why this
//     function checks exactness explicitly (round-trip float64(float32(f)) == f)
//     rather than assuming it:
//   - exact: retype the bare constant to float32 with the column's own
//     Type (same pattern as the two sibling helpers — a bare re-typed
//     ConstantValue, not a PromoteValue, because the SARG range-builder
//     packs ConstantValue.Evaluate() directly).
//   - non-exact equality/inequality (=, <>): left UNPROMOTED. This is
//     value-correct on every path: a float32-tuple index entry can never
//     byte-match a differently-type-coded double/int constant, so the SARG
//     probe returns empty — which coincides with the true answer, since no
//     float32 can equal a value it cannot exactly represent.
//   - non-exact ordered bound (<, <=, >, >=): rewritten to the TIGHTEST
//     float32 predicate via float32Ceil/float32Floor (this function's
//     analogue of narrowFloatConstAgainstInt's math.Ceil/math.Floor),
//     exactly mirroring that helper's op-rewrite table: GT/GE round up to
//     the ceiling and become GE; LT/LE round down to the floor and become
//     LE; sides mirrored when the constant is on the left.
//   - NaN: left unpromoted (every comparison with NaN is false/unknown in
//     SQL, and the mismatched tuple type code makes the SARG naturally
//     empty — the same fortunate coincidence as the non-exact EQ case).
func narrowConstAgainstFloatColumn(op predicates.ComparisonType, left, right values.Value) (predicates.ComparisonType, values.Value, values.Value) {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
		predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq,
		predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
	default:
		return op, left, right
	}
	lc, rc := values.IsConstantValue(left), values.IsConstantValue(right)
	if lc == rc {
		return op, left, right
	}
	constV, colV := left, right
	if rc {
		constV, colV = right, left
	}
	ct, colt := constV.Type(), colV.Type()
	if ct == nil || colt == nil || colt.Code() != values.TypeCodeFloat {
		return op, left, right
	}
	switch ct.Code() {
	case values.TypeCodeInt, values.TypeCodeLong, values.TypeCodeDouble:
	default:
		return op, left, right
	}
	cv, ok := values.EvaluateConstant(constV)
	if !ok {
		return op, left, right
	}
	f, ok := constAsFloat64(cv)
	if !ok {
		return op, left, right
	}
	if math.IsNaN(f) {
		return op, left, right
	}
	if f32 := float32(f); float64(f32) == f {
		// Exact — same value, correct tuple code (colt, not a generic
		// float type descriptor — same load-bearing reason as the sibling
		// helpers' Typ comment).
		coerced := &values.ConstantValue{Value: f32, Typ: colt}
		if lc {
			return op, coerced, right
		}
		return op, left, coerced
	}
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals:
		return op, left, right
	}
	colRelOp := op
	if lc {
		colRelOp = mirrorOp(op)
	}
	var bound float32
	switch colRelOp {
	case predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
		bound = float32Ceil(f)
		colRelOp = predicates.ComparisonGreaterThanEq
	case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq:
		bound = float32Floor(f)
		colRelOp = predicates.ComparisonLessThanOrEq
	}
	if lc {
		op = mirrorOp(colRelOp)
	} else {
		op = colRelOp
	}
	coerced := &values.ConstantValue{Value: bound, Typ: colt}
	if lc {
		return op, coerced, right
	}
	return op, left, coerced
}

// isNumericTypeCode reports whether c is one of the four primitive
// numeric type codes the promotion lattice orders (INT < LONG < FLOAT <
// DOUBLE, matching Java's Type.maximumType). Used to gate
// promoteColumnColumnNumeric to genuinely numeric pairs.
func isNumericTypeCode(c values.TypeCode) bool {
	switch c {
	case values.TypeCodeInt, values.TypeCodeLong, values.TypeCodeFloat, values.TypeCodeDouble:
		return true
	}
	return false
}

// sharesIntegerWireEncoding reports whether both codes are INT and/or LONG —
// the only two numeric codes that funnel to the SAME FDB tuple encoding.
// pkg/fdbgo/fdb/tuple's encodeInt takes any Go integer width as int64 and
// packs purely by magnitude, so an INT column and a LONG column holding the
// same value produce IDENTICAL wire bytes. FLOAT and DOUBLE do not share
// this property — they use distinct tuple type codes (0x20 vs 0x21, see
// encodeFloat/encodeDouble) — so this deliberately does not generalize to
// "any two numeric codes". Used by promoteColumnColumnNumeric to skip a
// promotion wrapper that would change nothing about the bytes.
func sharesIntegerWireEncoding(a, b values.TypeCode) bool {
	isIntFamily := func(c values.TypeCode) bool {
		return c == values.TypeCodeInt || c == values.TypeCodeLong
	}
	return isIntFamily(a) && isIntFamily(b)
}

// promoteColumnColumnNumeric follows Java RelOpValue's common numeric type,
// including constant comparisons. INT/LONG share the same tuple encoding.
func promoteColumnColumnNumeric(left, right values.Value) (values.Value, values.Value) {
	lt, rt := left.Type(), right.Type()
	if lt == nil || rt == nil || lt.Code() == rt.Code() {
		return left, right
	}
	if !isNumericTypeCode(lt.Code()) || !isNumericTypeCode(rt.Code()) {
		return left, right
	}
	if sharesIntegerWireEncoding(lt.Code(), rt.Code()) {
		return left, right
	}
	common := values.MaximumType(lt, rt)
	if common == nil {
		return left, right
	}
	if lt.Code() != common.Code() {
		left = values.NewPromoteValue(left, common)
	}
	if rt.Code() != common.Code() {
		right = values.NewPromoteValue(right, common)
	}
	return left, right
}
