// Portions derived from FoundationDB Record Layer (Type.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"bytes"
)

// snapshotExactType walks typ into its immutable exact form.
//
// active is the ANCESTOR chain, carried as a slice rather than a map with a
// deferred delete. A type graph is shallow, so a linear scan over a handful of
// entries beats hashing, and passing `append(active, identity)` BY VALUE gives
// the delete for free: a sibling's recursion sees the caller's length, so each
// branch observes exactly its own ancestors. The map form cost a `mapassign`
// plus a `mapdelete` plus a `defer` at every node — 23.8% and 6.6% of this
// function respectively — and allocated a fresh map per top-level call.
func snapshotExactType(typ Type, active []any) (*exactType, error) {
	const path = ""
	if typ == nil {
		return nil, resolutionError(TypeNil, path, "type is nil")
	}

	identity, err := exactTypeIdentity(typ)
	if err != nil {
		return nil, err
	}
	for _, ancestor := range active {
		if ancestor == identity {
			return nil, resolutionError(TypeCycle, path, "type graph contains a cycle")
		}
	}
	active = append(active, identity)

	switch typed := typ.(type) {
	case anyRecordType:
		probe := exactProbe{code: TypeCodeRecord, nullable: typed.nullable, anyRecord: true}
		return internedExactType(&probe, func() *exactType {
			return &exactType{code: TypeCodeRecord, nullable: typed.nullable, anyRecord: true}
		}), nil
	case *PrimitiveType:
		switch typed.TypeCode {
		case TypeCodeUnknown, TypeCodeAny, TypeCodeNone:
			return nil, resolutionError(TypeUnresolved, path, "placeholder type is not exact")
		case TypeCodeNull, TypeCodeBoolean, TypeCodeInt, TypeCodeLong,
			TypeCodeFloat, TypeCodeDouble, TypeCodeString, TypeCodeBytes,
			TypeCodeVersion, TypeCodeUuid, TypeCodeDate, TypeCodeTimestamp:
			// Admitted below.
		default:
			return nil, resolutionError(TypeMalformedCode, path, "primitive carries a structured or unknown code")
		}
		return sharedPrimitiveExactType(typed.TypeCode, typed.Nullable), nil
	case *RecordType:
		return snapshotExactRecordType(typed, active)
	case *VectorType:
		probe := exactProbe{code: TypeCodeVector, nullable: typed.Nullable, precision: typed.Precision, dimensions: typed.Dimensions}
		return internedExactType(&probe, func() *exactType {
			return &exactType{code: TypeCodeVector, nullable: typed.Nullable, precision: typed.Precision, dimensions: typed.Dimensions}
		}), nil
	case *ArrayType:
		if typed.ElementType == nil {
			return nil, resolutionError(TypeErased, path, "array element type is erased")
		}
		element, err := snapshotExactType(typed.ElementType, active)
		if err != nil {
			return nil, prefixExactPath(err, ".element")
		}
		probe := exactProbe{code: TypeCodeArray, nullable: typed.Nullable, element: element}
		return internedExactType(&probe, func() *exactType {
			return &exactType{code: TypeCodeArray, nullable: typed.Nullable, element: element}
		}), nil
	case *EnumType:
		return snapshotExactEnumType(typed)
	case *RelationType:
		if typed.InnerType == nil {
			return nil, resolutionError(TypeErased, path, "relation inner type is erased")
		}
		inner, err := snapshotExactType(typed.InnerType, active)
		if err != nil {
			return nil, prefixExactPath(err, ".inner")
		}
		return internedRelationExactType(inner), nil
	}
	return nil, resolutionError(TypeMalformedCode, path, "unsupported concrete Type implementation")
}

func exactTypeIdentity(typ Type) (any, error) {
	const path = ""
	switch typed := typ.(type) {
	case anyRecordType:
		return typed, nil
	case *PrimitiveType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "primitive type is typed nil")
		}
		return typed, nil
	case *RecordType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "record type is typed nil")
		}
		return typed, nil
	case *VectorType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "vector type is typed nil")
		}
		return typed, nil
	case *ArrayType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "array type is typed nil")
		}
		return typed, nil
	case *EnumType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "enum type is typed nil")
		}
		return typed, nil
	case *RelationType:
		if typed == nil {
			return nil, resolutionError(TypeTypedNil, path, "relation type is typed nil")
		}
		return typed, nil
	default:
		return nil, resolutionError(TypeMalformedCode, path, "unsupported concrete Type implementation")
	}
}

func snapshotExactRecordType(typed *RecordType, active []any) (*exactType, error) {
	const path = ""
	// The child handles are collected into a small stack array before the
	// probe runs. They are all this arm needs to identify the record, and
	// they are 8 bytes each against the 32 an exactField costs — which
	// matters because the whole point of probing first is that the common
	// call allocates NOTHING.
	var childBuf [16]*exactType
	children := childBuf[:0]
	if len(typed.Fields) > cap(children) {
		children = make([]*exactType, 0, len(typed.Fields))
	}
	for i, field := range typed.Fields {
		if field.Ordinal != i {
			return nil, resolutionError(TypeMalformedOrdinal, path, "record field ordinal does not equal its position")
		}
		fieldType, err := snapshotExactType(field.FieldType, active)
		if err != nil {
			return nil, prefixExactPath(err, ".field["+uitoa(uint64(i))+"]")
		}
		children = append(children, fieldType)
	}
	probe := exactProbe{
		code:      TypeCodeRecord,
		nullable:  typed.Nullable,
		name:      typed.RecordName,
		srcFields: typed.Fields,
		children:  children,
	}
	return internedExactType(&probe, func() *exactType {
		fields := make([]exactField, len(typed.Fields))
		for i, field := range typed.Fields {
			fields[i] = exactField{name: field.Name, ordinal: i, typ: children[i]}
		}
		return &exactType{
			code:     TypeCodeRecord,
			nullable: typed.Nullable,
			name:     typed.RecordName,
			fields:   fields,
		}
	}), nil
}

func snapshotExactEnumType(typed *EnumType) (*exactType, error) {
	const path = ""
	// The duplicate checks run on EVERY call, not only on a miss: they are
	// admission, and an invalid enum must be refused whether or not an equal
	// valid one has been interned before it.
	seenNames := make(map[string]struct{}, len(typed.Values))
	seenNumbers := make(map[int32]struct{}, len(typed.Values))
	for _, value := range typed.Values {
		if _, duplicate := seenNames[value.Name]; duplicate {
			return nil, resolutionError(TypeMalformedCode, path, "duplicate enum value name")
		}
		if _, duplicate := seenNumbers[value.Number]; duplicate {
			return nil, resolutionError(TypeMalformedCode, path, "duplicate enum value number")
		}
		seenNames[value.Name] = struct{}{}
		seenNumbers[value.Number] = struct{}{}
	}
	probe := exactProbe{
		code:            TypeCodeEnum,
		nullable:        typed.Nullable,
		name:            typed.EnumName,
		enumValues:      typed.Values,
		enumStorageName: typed.StorageName,
	}
	return internedExactType(&probe, func() *exactType {
		return &exactType{
			code:            TypeCodeEnum,
			nullable:        typed.Nullable,
			name:            typed.EnumName,
			enumValues:      append([]EnumValue(nil), typed.Values...),
			enumStorageName: typed.StorageName,
		}
	}), nil
}

func exactTypesEqual(left, right *exactType) bool {
	if left == nil || right == nil {
		return left == right
	}
	// One handle compared against itself is the DOMINANT case on the row path,
	// not a lucky one: isAdmittedFieldValue runs this on every Evaluate, and a
	// baked reference's rootType and its owner's flowed type are the same
	// captured snapshot. Equal pointers are equal values whether or not the two
	// are the same allocation, so this only ever skips work.
	if left == right {
		return true
	}
	if left.hash != right.hash {
		return false
	}
	return bytes.Equal(left.canonical, right.canonical)
}

// exactRowShapesAgree is the exact-handle twin of QuantifiedRowShapesAgree —
// same rule, same reason (see that doc): equality of the bound row's SHAPE, with
// the top-level nullable bit excluded because it states that the row may be
// ABSENT, which every binder carries structurally instead. Nested nullability is
// compared byte-for-byte with the children's canonical forms, so only the one
// outermost bit is ever ignored, and only at a lookup.
func exactRowShapesAgree(left, right *exactType) bool {
	if left == nil || right == nil {
		return left == right
	}
	if left.nullable == right.nullable {
		return exactTypesEqual(left, right)
	}
	if left.code != right.code || left.anyRecord != right.anyRecord {
		return false
	}
	if len(left.fields) != len(right.fields) || len(left.enumValues) != len(right.enumValues) {
		return false
	}
	for i := range left.fields {
		if left.fields[i].name != right.fields[i].name ||
			left.fields[i].ordinal != right.fields[i].ordinal ||
			!exactTypesEqual(left.fields[i].typ, right.fields[i].typ) {
			return false
		}
	}
	for i := range left.enumValues {
		if !left.enumValues[i].Equals(right.enumValues[i]) {
			return false
		}
	}
	return exactTypesEqual(left.element, right.element)
}

// describeExactType renders a compact, comparable shape for a diagnostic:
// `RECORD(LID:LONG,VAL:LONG?)`, `ARRAY<INT>`, `LONG?`. A trailing `?` marks
// nullable.
//
// It exists because a type-conflict error that names neither the correlation nor
// how the two types differ makes every occurrence a fresh investigation — and
// these conflicts arrive in clusters, where the ONE thing worth knowing first is
// whether the disagreement is arity, nullability, or field naming.
//
// Every attribute exact equality compares is rendered, and only the ones that
// can differ are ever spelled out: a field ORDINAL as `#n` when it is not the
// field's own position. Rendering less than equality compares makes two
// provably-unequal types print identically, which reads as "the diagnostic is
// wrong" and sends the next reader down the wrong path — it already cost one
// investigation a full lap.
//
// The record/enum NAME is rendered too — as `RECORD@Name(…)` — even though
// equality does NOT compare it. It is the provenance of the shape, and when a
// conflict IS elsewhere it is usually the fastest way to see which two routes
// produced the two sides.
func describeExactType(e *exactType) string {
	if e == nil {
		return "<nil>"
	}
	out := e.code.String()
	switch {
	case e.anyRecord:
		out = "RECORD(*)"
	case e.code == TypeCodeRecord:
		if e.name != "" {
			out += "@" + e.name
		}
		out += "("
		for i, field := range e.fields {
			if i > 0 {
				out += ","
			}
			out += field.name
			if field.ordinal != i {
				out += "#" + uitoa(uint64(field.ordinal))
			}
			out += ":" + describeExactType(field.typ)
		}
		out += ")"
	case e.code == TypeCodeVector:
		out += "(" + uitoa(uint64(e.precision)) + "," + uitoa(uint64(e.dimensions)) + ")"
	case e.code == TypeCodeEnum:
		if e.name != "" {
			out += "@" + e.name
		}
	case e.code == TypeCodeArray || e.code == TypeCodeRelation:
		out += "<" + describeExactType(e.element) + ">"
	}
	if e.nullable {
		out += "?"
	}
	return out
}

// exactTypeConflict is the shared rendering for the "two exact types were
// expected to be the same one" family. Every arm reports WHICH correlation and
// BOTH shapes, in that order, so the reader can tell a nullability-only
// disagreement from a different row.
func exactTypeConflict(path, what string, correlation CorrelationIdentifier, have, want *exactType) error {
	return resolutionError(CorrelationTypeConflict, path+"["+correlation.Name()+"]",
		what+": bound "+describeExactType(have)+" but read as "+describeExactType(want))
}

// QuantifiedRowShapesAgree reports whether two exact QOV flowed types denote the
// SAME BOUND ROW. It is the one comparison every runtime QOV *lookup* uses, and
// it deliberately excludes the top-level nullable bit.
//
// That bit is not part of a row's shape: on a quantifier it declares that the
// quantifier's row may be ABSENT, and absence is carried structurally by the
// binding itself — a nil row, or a positive explicit-absence proof — never by
// the row's type. Evaluating FieldValue(qov, i) against a present row is
// bit-identical whichever way the bit is set, and against an absent one both
// yield NULL, so the bit can decide nothing at a lookup.
//
// One alias therefore legitimately carries two QOVs differing only there. That
// pairing is Java's, not a Go accident: an outer join's OUTPUT columns are
// pulled up through Quantifier.pullUpResultColumnsWithNullability(true), which
// mints QuantifiedObjectValue.of(alias, rowType.withNullability(true)), while
// the same alias's ON/WHERE predicates keep reading getFlowedObjectValue() —
// the leg's own, non-nullable row. Java binds both by alias alone; Go's exact
// channel keeps the strictly stronger check on everything that IS shape.
//
// Field names, ordinals, arity, record names and every NESTED nullability still
// have to match exactly, so a foreign owner spelled with the same alias is
// still refused. Type DERIVATION sites (layout window construction, the
// null-supplying proofs, metadata nullability) must keep comparing with Equals:
// there the bit is the whole point.
func QuantifiedRowShapesAgree(left, right Type) bool {
	if left == nil || right == nil {
		return false
	}
	if left.IsNullable() == right.IsNullable() {
		return left.Equals(right)
	}
	return typeShapesAgreeBelowTheTop(left, right)
}

// typeShapesAgreeBelowTheTop answers "equal apart from the top-level nullable
// bit" WITHOUT rebuilding either side, and it is the arm QuantifiedRowShapesAgree
// takes when the two bits differ.
//
// The obvious way to say that is left.Equals(WithNullability(right, …)), and it
// was how this read. It is wrong twice.
//
// It PANICS on three type classes, and the panic is not a contract check.
// WithNullability refuses to flip RELATION (never nullable), NONE (never
// nullable) and ANY (always nullable), because for those a flip is a programming
// error — a correct and deliberate guard, in a function that is being asked to
// BUILD a type. Reached through this comparison it fires on half the input class
// and only by accident: with a RELATION on the right the panic needs the LEFT
// side to be nullable, and a non-nullable left answers false for the identical
// input. A guard that crashes on one caller and answers on another is not
// guarding anything, and both those callers are asking a question, not
// requesting a type. The reachable shape is real, not theoretical: this runs on
// an arbitrary Value's Type() at two rule sites, against a quantifier's flowed
// row that an outer join legitimately widens to nullable.
//
// It also ALLOCATES. WithNullability on a RecordType builds a whole new
// RecordType — on a planner-hot comparison path, to produce one bool.
//
// The relation this computes is the SAME one, established by construction rather
// than by claim. Every Equals implementation type-asserts other to its own
// concrete type and then compares Nullable plus a payload, and WithNullability
// preserves the concrete type while setting Nullable to exactly the value the
// left side carries. So the Nullable comparison inside that Equals passes by
// construction and can decide nothing, leaving precisely "same concrete type,
// and payload-equal" — which is what the switch below computes directly. The
// per-pair agreement is pinned in exact_type_equality_differential_test.go
// against the old expression, including its panics.
//
// The default arm answers false for a Type implementation from outside this
// package, and that IS a behaviour change rather than the same answer. The
// reason first written here — "the contract requires comparing Nullable, the
// bits differ, so the old expression returned false too" — is wrong: the bits
// differ between left and the ORIGINAL right, while Equals sees the NORMALISED
// right, whose bit already equals left's. A contract-abiding foreign left with a
// matching payload therefore answered true before and answers false now.
//
// It is unreachable: the seven Equals implementations under pkg/ are all in
// type.go, type_record.go, type_structured.go, and type_vector.go; the
// interface is satisfied nowhere else, and adding an eighth is what would arm
// this. It is taken deliberately rather than papered over, because the
// alternative — dispatching an unknown left back through Equals with a rebuilt
// operand — restores in full the two defects this function exists to remove, and
// restores them for the one input class that does not exist.
func typeShapesAgreeBelowTheTop(left, right Type) bool {
	switch l := left.(type) {
	case anyRecordType:
		_, ok := right.(anyRecordType)
		return ok
	case *PrimitiveType:
		r, ok := right.(*PrimitiveType)
		return ok && l.TypeCode == r.TypeCode
	case *RecordType:
		r, ok := right.(*RecordType)
		if !ok || len(l.Fields) != len(r.Fields) {
			return false
		}
		for i := range l.Fields {
			if !l.Fields[i].Equals(r.Fields[i]) {
				return false
			}
		}
		// RecordName is deliberately not compared, because RecordType.Equals
		// does not compare it either — provenance, not shape, matching Java.
		return true
	case *VectorType:
		r, ok := right.(*VectorType)
		return ok && l.Precision == r.Precision && l.Dimensions == r.Dimensions
	case *ArrayType:
		r, ok := right.(*ArrayType)
		if !ok {
			return false
		}
		if l.ElementType == nil || r.ElementType == nil {
			return l.ElementType == r.ElementType
		}
		return l.ElementType.Equals(r.ElementType)
	case *EnumType:
		r, ok := right.(*EnumType)
		if !ok || len(l.Values) != len(r.Values) {
			return false
		}
		for i := range l.Values {
			if !l.Values[i].Equals(r.Values[i]) {
				return false
			}
		}
		return true
	case *RelationType:
		// Unreachable from QuantifiedRowShapesAgree: RelationType.IsNullable is a
		// constant false, so a relation on the LEFT can only reach the equal-bits
		// arm above. Spelled out anyway, because this function states a relation
		// over Types and a hole in it becomes a wrong answer the moment anything
		// else calls it — and because a `default` swallowing RELATION would read
		// as deliberate.
		r, ok := right.(*RelationType)
		if !ok || l.IsErased() != r.IsErased() {
			return false
		}
		return l.IsErased() || l.InnerType.Equals(r.InnerType)
	}
	return false
}

// DescribeType renders a Type as a compact, comparable shape for a diagnostic:
// `RECORD(LID:LONG,VAL:LONG?)`, `ARRAY<INT>`, `LONG?`. A trailing `?` marks
// nullable. It is the public twin of the rendering the exact-type conflicts use,
// for callers outside this package that hold a Type rather than a handle.
func DescribeType(typ Type) string {
	handle, err := SnapshotExactType(typ)
	if err != nil {
		if typ == nil {
			return "<nil>"
		}
		return typ.Code().String() + "(inexact)"
	}
	return describeExactType(handle.(*exactType))
}
