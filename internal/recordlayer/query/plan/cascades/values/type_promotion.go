// Portions derived from FoundationDB Record Layer (Type.java, CastValue.java, PromoteValue.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// --- Promotion lattice --------------------------------------------

// promotionEdge is a (from-code, to-code) pair representing a
// single allowed implicit promotion. Used as a map key.
type promotionEdge struct {
	from TypeCode
	to   TypeCode
}

// promotionMap mirrors Java's PromoteValue.PROMOTION_MAP — the
// hardcoded set of TypeCode → TypeCode promotions the planner
// considers loss-free / safe. Used for arithmetic operand
// homogenisation (INT + LONG → LONG + LONG → LONG) and assignment
// compatibility (`INSERT INTO T(LongCol) VALUES (intLiteral)`).
//
// The set:
//   - Numeric widening: INT → LONG / FLOAT / DOUBLE; LONG → FLOAT /
//     DOUBLE; FLOAT → DOUBLE.
//   - NULL is assignable to any nullable type (NULL → INT / LONG /
//     FLOAT / DOUBLE / BOOLEAN / STRING / BYTES / ARRAY / RECORD /
//     ENUM / VECTOR / VERSION).
//   - NONE → ARRAY (the untyped empty literal `[]` adopts the
//     target array's element type).
//   - STRING → ENUM (lookup by name) and STRING → UUID (parse).
//
// Identity (T → T) is NOT in the map — IsPromotable handles that
// trivially before consulting the map.
var promotionMap = map[promotionEdge]struct{}{
	{TypeCodeInt, TypeCodeLong}:         {},
	{TypeCodeInt, TypeCodeFloat}:        {},
	{TypeCodeInt, TypeCodeDouble}:       {},
	{TypeCodeLong, TypeCodeFloat}:       {},
	{TypeCodeLong, TypeCodeDouble}:      {},
	{TypeCodeFloat, TypeCodeDouble}:     {},
	{TypeCodeNull, TypeCodeInt}:         {},
	{TypeCodeNull, TypeCodeLong}:        {},
	{TypeCodeNull, TypeCodeFloat}:       {},
	{TypeCodeNull, TypeCodeDouble}:      {},
	{TypeCodeNull, TypeCodeBoolean}:     {},
	{TypeCodeNull, TypeCodeString}:      {},
	{TypeCodeNull, TypeCodeBytes}:       {},
	{TypeCodeNull, TypeCodeVector}:      {},
	{TypeCodeNull, TypeCodeArray}:       {},
	{TypeCodeNull, TypeCodeRecord}:      {},
	{TypeCodeNull, TypeCodeEnum}:        {},
	{TypeCodeNull, TypeCodeVersion}:     {},
	{TypeCodeNone, TypeCodeArray}:       {},
	{TypeCodeString, TypeCodeEnum}:      {},
	{TypeCodeString, TypeCodeUuid}:      {},
	{TypeCodeNull, TypeCodeDate}:        {},
	{TypeCodeNull, TypeCodeTimestamp}:   {},
	{TypeCodeDate, TypeCodeTimestamp}:   {},
	{TypeCodeDate, TypeCodeString}:      {},
	{TypeCodeTimestamp, TypeCodeString}: {},
}

// castPairs mirrors Java CastValue.java's castOperatorMap — the pairs
// an explicit CAST may take (looser than the implicit promotionMap:
// casts include narrowing and parsing). Identity is handled by the
// caller; NULL casts to everything. The DATE/TIMESTAMP rows are the
// Go temporal extension's arms (STRING-backed), not Java pairs.
var castPairs = map[promotionEdge]struct{}{
	{TypeCodeInt, TypeCodeLong}:       {},
	{TypeCodeInt, TypeCodeFloat}:      {},
	{TypeCodeInt, TypeCodeDouble}:     {},
	{TypeCodeInt, TypeCodeString}:     {},
	{TypeCodeInt, TypeCodeBoolean}:    {},
	{TypeCodeLong, TypeCodeInt}:       {},
	{TypeCodeLong, TypeCodeFloat}:     {},
	{TypeCodeLong, TypeCodeDouble}:    {},
	{TypeCodeLong, TypeCodeString}:    {},
	{TypeCodeFloat, TypeCodeInt}:      {},
	{TypeCodeFloat, TypeCodeLong}:     {},
	{TypeCodeFloat, TypeCodeDouble}:   {},
	{TypeCodeFloat, TypeCodeString}:   {},
	{TypeCodeDouble, TypeCodeInt}:     {},
	{TypeCodeDouble, TypeCodeLong}:    {},
	{TypeCodeDouble, TypeCodeFloat}:   {},
	{TypeCodeDouble, TypeCodeString}:  {},
	{TypeCodeBoolean, TypeCodeInt}:    {},
	{TypeCodeBoolean, TypeCodeString}: {},
	{TypeCodeString, TypeCodeInt}:     {},
	{TypeCodeString, TypeCodeLong}:    {},
	{TypeCodeString, TypeCodeFloat}:   {},
	{TypeCodeString, TypeCodeDouble}:  {},
	{TypeCodeString, TypeCodeBoolean}: {},
	{TypeCodeString, TypeCodeEnum}:    {},
	{TypeCodeString, TypeCodeUuid}:    {},
	// ARRAY_TO_VECTOR folds into the ARRAY identity here (no VECTOR code).
	{TypeCodeArray, TypeCodeArray}:      {},
	{TypeCodeString, TypeCodeDate}:      {},
	{TypeCodeString, TypeCodeTimestamp}: {},
	{TypeCodeDate, TypeCodeString}:      {},
	{TypeCodeTimestamp, TypeCodeString}: {},
	{TypeCodeDate, TypeCodeTimestamp}:   {},
	{TypeCodeTimestamp, TypeCodeDate}:   {},
	// GO EXTENSIONS beyond Java's castOperatorMap (DIVERGENCES.md;
	// runtime arms verified): UUID→STRING renders the canonical 36-char
	// form ([16]byte arm of the STRING target); ENUM→STRING renders the
	// stored numeric carrier in decimal. STRING↔BYTES is NOT
	// admitted in EITHER direction — no runtime arm (an admitted pair
	// with no arm is a runtime cast error), and Java has no row.
	{TypeCodeUuid, TypeCodeString}: {},
	{TypeCodeEnum, TypeCodeString}: {},
}

// JavaAggregateResultCode is THE Java aggregate result-type table at the
// TypeCode level (NumericAggregationValue / CountValue, tag 4.12.11.0):
// COUNT and COUNT(*) return LONG regardless of operand; AVG returns
// DOUBLE for every numeric operand; SUM/MIN/MAX return the OPERAND's
// code — and Java defines those operators ONLY over INT/LONG/FLOAT/
// DOUBLE (SUM_I/L/F/D, MIN_*, MAX_*), so any other operand code has no
// row (ok=false). Consumers document their own nullability choice at
// the call site.
func JavaAggregateResultCode(fn string, operandCode TypeCode) (TypeCode, bool) {
	switch fn {
	case "COUNT":
		return TypeCodeLong, true
	case "AVG":
		return TypeCodeDouble, true
	case "SUM", "MIN", "MAX":
		switch operandCode {
		case TypeCodeInt, TypeCodeLong, TypeCodeFloat, TypeCodeDouble:
			return operandCode, true
		}
	}
	return TypeCodeUnknown, false
}

// CastPairDefined reports whether an explicit CAST from `from` to `to`
// has a defined operator (Java CastValue's construction-time gate —
// "No cast defined from X to Y" otherwise). Identity always casts;
// NULL casts to anything.
func CastPairDefined(from, to TypeCode) bool {
	if from == TypeCodeArray && to == TypeCodeVector {
		return true
	}
	if from == to || from == TypeCodeNull || from == TypeCodeNone {
		return true
	}
	_, ok := castPairs[promotionEdge{from, to}]
	return ok
}

// CastTypesDefined supplements the operator table with structural type checks.
// VECTOR has no conversion operator: only an identical shape can flow through
// unchanged. ARRAY casts must admit their element conversion recursively.
func CastTypesDefined(from, to Type) bool {
	if from == nil || to == nil {
		return false
	}
	if from.Code() == TypeCodeVector && to.Code() == TypeCodeVector {
		f, fok := from.(*VectorType)
		t, tok := to.(*VectorType)
		return fok && tok && f.Precision == t.Precision && f.Dimensions == t.Dimensions
	}
	if f, ok := from.(*ArrayType); ok {
		if t, ok := to.(*ArrayType); ok && f.ElementType != nil && t.ElementType != nil {
			return CastTypesDefined(f.ElementType, t.ElementType)
		}
	}
	return CastPairDefined(from.Code(), to.Code())
}

// IsPromotable reports whether `from` can be implicitly promoted
// to `to` without an explicit CAST. Returns true when:
//   - from.Code() == to.Code() (identity, same type code).
//   - The (from.Code, to.Code) pair is in the promotionMap.
//
// Mirrors Java's `PromoteValue.isPromotable`. Nullability is NOT
// part of the promotion check — a NOT NULL value can always be
// stored in a nullable slot of the same code, and a nullable value
// being stored in a NOT NULL slot is rejected at the caller (NOT
// NULL constraint), not by promotion.
//
// Arrays / records / enums / vectors with structural inner types
// need element-by-element checks done by the caller (Java's
// isPromotionNeeded recurses for these); IsPromotable only handles
// the top-level code pair.
func IsPromotable(from, to Type) bool {
	if from == nil || to == nil {
		return false
	}
	if from.Code() == to.Code() {
		return true
	}
	_, ok := promotionMap[promotionEdge{from.Code(), to.Code()}]
	return ok
}

// IsPromotionNeeded is PromoteValue.isPromotionNeeded: whether a value of
// type from must be promoted to be used as type to. Nullability is not part
// of it; a record needs promotion when a field's type, name or position
// differs. ok is false where Java raises INCOMPATIBLE_TYPE (records of
// different arity, a primitive against a structure).
func IsPromotionNeeded(from, to Type) (needed, ok bool) {
	if IsAny(to) {
		return false, true
	}
	if IsNull(from) || IsNone(from) {
		return true, true
	}
	if IsArray(from) && IsArray(to) {
		fa, fromOK := from.(*ArrayType)
		ta, toOK := to.(*ArrayType)
		if !fromOK || !toOK || fa.ElementType == nil || ta.ElementType == nil {
			return false, false
		}
		return IsPromotionNeeded(fa.ElementType, ta.ElementType)
	}
	if IsRecord(from) && IsRecord(to) {
		fr, fromOK := from.(*RecordType)
		tr, toOK := to.(*RecordType)
		if !fromOK || !toOK || len(fr.Fields) != len(tr.Fields) {
			return false, false
		}
		ff, tf := fr.Fields, tr.Fields
		for i := range ff {
			fieldNeeded, fieldOK := IsPromotionNeeded(ff[i].FieldType, tf[i].FieldType)
			if !fieldOK {
				return false, false
			}
			if fieldNeeded || ff[i].Name != tf[i].Name || ff[i].Ordinal != tf[i].Ordinal {
				needed = true
			}
		}
		return needed, true
	}
	if from.Code() == TypeCodeVector && to.Code() == TypeCodeVector {
		return false, from.IsNullable() == to.IsNullable()
	}
	scalar := func(t Type) bool { return t.Code().IsPrimitive() || IsEnum(t) || IsUuid(t) }
	if !scalar(from) || !scalar(to) {
		return false, false
	}
	return from.Code() != to.Code(), true
}

// MaximumType returns the smallest Type both `t1` and `t2` can be
// promoted to without explicit CAST, or nil if no such type exists.
// Used during arithmetic / comparison planning to homogenise
// operand types: `INT + LONG` plans as `LONG + LONG → LONG`,
// `FLOAT + DOUBLE` plans as `DOUBLE + DOUBLE → DOUBLE`, etc.
//
// Nullability rule: result is nullable iff EITHER input is nullable.
//
// NULL handling: if one side is the NULL literal type and the other
// is promotable, the result is the other side made nullable. Both
// NULL → NULL.
//
// NONE handling: NONE is the type of the untyped empty array `[]`;
// it identity-promotes to any ARRAY type without changing
// nullability (Java Type.java:596-602 — the maximum of NONE and a
// promotable other side is simply the other side).
//
// ARRAY × ARRAY and RECORD × RECORD recurse structurally into their
// element / field types; ENUM and RELATION have their own arms below.
//
// Mirrors Java's `Type.maximumType(t1, t2)`.
func MaximumType(t1, t2 Type) Type {
	if t1 == nil || t2 == nil {
		return nil
	}
	c1, c2 := t1.Code(), t2.Code()
	resultNullable := t1.IsNullable() || t2.IsNullable()

	// NULL handling.
	if c1 == TypeCodeNull && c2 == TypeCodeNull {
		return NullType
	}
	if c1 == TypeCodeNull && IsPromotable(t1, t2) {
		return WithNullability(t2, true)
	}
	if c2 == TypeCodeNull && IsPromotable(t2, t1) {
		return WithNullability(t1, true)
	}

	// NONE (Java Type.maximumType, Type.java:596-602): the untyped empty
	// array `[]` identity-promotes to any ARRAY type, so the maximum is
	// simply the other side. Java needs dedicated arms; Go's promotion
	// lattice below reaches the identical result through the
	// {NONE → ARRAY} promotionMap edge (NONE is non-nullable, so the
	// nullability OR is a no-op) — TestMaximumType pins the NONE cases.

	// Identity — same code → result is the more permissive nullability.
	if c1 == c2 {
		// ARRAY × ARRAY: recurse into element type. Erased element on
		// either side blocks the operation (caller is asking for a
		// concrete result type that one side can't provide).
		if c1 == TypeCodeArray {
			return maximumArrayType(t1, t2, resultNullable)
		}
		// RECORD × RECORD: recurse field-by-field. Field count must
		// match (Java rejects field-count mismatch); each field's type
		// is recursively maxed; field names are resolved t1-wins-when-
		// equal-or-t2-anonymous, else anonymised.
		if c1 == TypeCodeRecord {
			return maximumRecordType(t1, t2, resultNullable)
		}
		// ENUM × ENUM: structurally equal value lists → one with the
		// adjusted nullability; different values → nil.
		if c1 == TypeCodeEnum {
			return maximumEnumType(t1, t2, resultNullable)
		}
		// RELATION × RELATION: recurse on the inner row type. Both
		// erased on either side blocks the operation. RelationType is
		// always non-nullable so result nullability isn't a knob.
		if c1 == TypeCodeRelation {
			return maximumRelationType(t1, t2)
		}
		return WithNullability(t1, resultNullable)
	}

	// Promotion lattice: try each direction.
	if IsPromotable(t1, t2) {
		return WithNullability(t2, resultNullable)
	}
	if IsPromotable(t2, t1) {
		return WithNullability(t1, resultNullable)
	}

	return nil
}

func maximumArrayType(t1, t2 Type, resultNullable bool) Type {
	a1 := t1.(*ArrayType)
	a2 := t2.(*ArrayType)
	if a1.IsErased() || a2.IsErased() {
		return nil
	}
	elemMax := MaximumType(a1.ElementType, a2.ElementType)
	if elemMax == nil {
		return nil
	}
	return &ArrayType{Nullable: resultNullable, ElementType: elemMax}
}

func maximumRecordType(t1, t2 Type, resultNullable bool) Type {
	any1, erased1 := t1.(anyRecordType)
	any2, erased2 := t2.(anyRecordType)
	if erased1 || erased2 {
		// Two erased records have a well-defined common erased shape.
		// Mixing erased and concrete layouts does not manufacture field
		// information in either direction.
		if erased1 && erased2 {
			return anyRecordType{nullable: any1.nullable || any2.nullable}
		}
		return nil
	}
	r1, ok1 := t1.(*RecordType)
	r2, ok2 := t2.(*RecordType)
	if !ok1 || !ok2 {
		return nil
	}
	if len(r1.Fields) != len(r2.Fields) {
		return nil
	}
	out := make([]Field, len(r1.Fields))
	for i := range r1.Fields {
		f1, f2 := r1.Fields[i], r2.Fields[i]
		ft := MaximumType(f1.FieldType, f2.FieldType)
		if ft == nil {
			return nil
		}
		name := ""
		switch {
		case f1.Name == "":
			name = f2.Name
		case f2.Name == "" || f1.Name == f2.Name:
			name = f1.Name
		}
		out[i] = Field{Name: name, FieldType: ft, Ordinal: i}
	}
	// Result record name: use t1's when both agree or t2 is
	// anonymous; use t2's when t1 is anonymous; anonymise on
	// disagreement (per Java's Record.fromFields shape — the
	// merged record loses its origin identity unless both
	// inputs agree).
	resultRecordName := ""
	switch {
	case r1.RecordName == "":
		resultRecordName = r2.RecordName
	case r2.RecordName == "" || r1.RecordName == r2.RecordName:
		resultRecordName = r1.RecordName
	}
	return &RecordType{
		RecordName: resultRecordName,
		Nullable:   resultNullable,
		Fields:     out,
	}
}

func maximumEnumType(t1, t2 Type, resultNullable bool) Type {
	e1 := t1.(*EnumType)
	e2 := t2.(*EnumType)
	if len(e1.Values) != len(e2.Values) {
		return nil
	}
	for i := range e1.Values {
		if !e1.Values[i].Equals(e2.Values[i]) {
			return nil
		}
	}
	// EnumName resolution uses Java's withNullability(t1)
	// shape — keep t1's name. Distinct nominal names with identical
	// ordered declarations have the same planner type in Java.
	return &EnumType{EnumName: e1.EnumName, Nullable: resultNullable, Values: e1.Values, StorageName: e1.StorageName}
}

func maximumRelationType(t1, t2 Type) Type {
	r1 := t1.(*RelationType)
	r2 := t2.(*RelationType)
	if r1.IsErased() || r2.IsErased() {
		return nil
	}
	innerMax := MaximumType(r1.InnerType, r2.InnerType)
	if innerMax == nil {
		return nil
	}
	return &RelationType{InnerType: innerMax}
}

// MaximumTypeOfMany folds MaximumType across all `types`. Returns
// nil if any pair is incompatible, or if the slice is empty. Useful
// for IN-list analysis (`x IN (1, 2L, 3.0)` needs the lifted type
// for x to compare against), CASE expressions (every WHEN's result
// must be promotable to a common type), and UNION column-type
// reconciliation.
//
// Mirrors Java's `Type.maximumType(Iterable<Type>)`.
func MaximumTypeOfMany(types ...Type) Type {
	if len(types) == 0 {
		return nil
	}
	result := types[0]
	for i := 1; i < len(types); i++ {
		result = MaximumType(result, types[i])
		if result == nil {
			return nil
		}
	}
	return result
}
