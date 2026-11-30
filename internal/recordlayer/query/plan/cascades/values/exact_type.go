// Portions derived from FoundationDB Record Layer (Type.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"encoding/binary"
	"errors"
	"hash/fnv"
	"sync/atomic"
)

// ExactTypeHandle is an immutable read view of a checked type snapshot.
//
// Type returns the SHARED thawed graph and callers must treat it as READ-ONLY;
// CanonicalBytes still returns a defensive copy, because those bytes ARE the
// identity a QOV and every memo boundary compare on, and handing out the slice
// would let a caller move an interning key.
//
// The asymmetry is deliberate and is the whole shape of RFC-234: the ordinary
// Type graph is a DERIVATION of the identity and nothing in production writes to
// one, so it can be shared; the canonical bytes are the identity itself.
type ExactTypeHandle interface {
	Type() Type
	CanonicalBytes() []byte
	RelationInner() (ExactTypeHandle, bool)

	// Code and IsNullable answer the two questions a caller most often wants
	// from a handle, WITHOUT thawing it. Both were previously reachable only as
	// `handle.Type().Code()`, which builds an entire Type graph — recursively,
	// for a record — and discards it to read one field. thaw was the largest
	// single allocator in the planner, and this was one of the routes into it.
	//
	// They are on the INTERFACE rather than beside it as free functions because
	// a handle that cannot state its own code is not a type identity, and
	// because the interface is sealed by isExactTypeHandleView: no
	// implementation outside this package can exist, so widening it breaks
	// nobody.
	Code() TypeCode
	IsNullable() bool

	isExactTypeHandleView()
}

type exactField struct {
	name    string
	ordinal int
	typ     *exactType
}

type exactType struct {
	code       TypeCode
	precision  int
	dimensions int
	nullable   bool
	anyRecord  bool
	name       string
	fields     []exactField
	element    *exactType
	enumValues []EnumValue
	// enumStorageName is EnumType.StorageName; provenance, not identity.
	enumStorageName string
	canonical       []byte
	hash            uint64
	// internHashValue buckets this node in the intern table. It is NOT the
	// canonical hash above: the intern probe has to be computable BEFORE the
	// node exists, so it folds the source shape plus the children's intern
	// hashes rather than a canonical encoding nothing has built yet. It also
	// folds the record/enum NAME, which canonical identity excludes.
	internHashValue uint64

	// protoShape memoizes "can this protobuf descriptor read the shape I
	// captured" — see protoRecordShapeCompatible, which is the answer being
	// cached and is a pure function of (descriptor identity, this handle).
	//
	// IT IS A MEMO, NOT STATE, and the distinction is what keeps this off the
	// immutability contract in the type doc above: every field below the line
	// is fixed at construction, and this one holds a derivation of them that
	// cannot come out differently. Clearing it would cost time and change
	// nothing.
	//
	// A SINGLE ENTRY IS THE RIGHT SIZE because of who asks. The reader is
	// readProtoOrdinal, once per column read per ROW, and every row of one scan
	// presents the same descriptor — so a one-entry cache is at ~100% after the
	// first row, while the walk it replaces is O(fields) per column and
	// therefore O(fields²) per row. That is what it cost: on the 1M-row stress
	// suite the widest scan ran 1.97× master, and every query in that suite
	// regressed in proportion to the rows it touched while the point lookups
	// got faster.
	//
	// Lock-free rather than mutex-guarded because a stale read is harmless: two
	// goroutines racing on different descriptors recompute and overwrite, and
	// each stores a verdict that is correct for the descriptor it names. The
	// pointer is swapped whole, so a reader never sees a descriptor paired with
	// another descriptor's answer.
	protoShape atomic.Pointer[protoShapeVerdict]

	// ordinalDomain memoizes this node's OrdinalDomain token, and it is a memo
	// for the same reason protoShape is: the token is a pure function of the
	// node's column NAMES, every field the derivation reads is fixed at
	// construction, and the node is interned so one answer serves every value
	// that flows the type.
	//
	// The derivation is not free — it upper-cases every name into a
	// length-prefixed signature — and every baked field resolution asks for it,
	// so it ran once per RESOLUTION rather than once per type: 2,239 allocations
	// per plan on a 200-plan IN-list sweep, all of them re-deriving the same
	// handful of strings.
	ordinalDomain atomic.Pointer[OrdinalDomain]

	// thawCache holds the thawed ordinary Type graph for SHARED readers.
	//
	// thaw() builds a fresh graph on every call, and that is the right default
	// for the public handle: ExactTypeHandle.Type promises a graph no caller can
	// use to mutate the identity a QOV or memo boundary holds. But the row path
	// does not want a private graph — it wants to ANSWER A QUESTION about the
	// type (does this row's shape equal the carrier's, is this scalar nullable),
	// and it asked once per row. On a 20k-row scan that was ~4M allocations
	// spent rebuilding a graph that is a pure function of an immutable handle.
	//
	// Shared readers go through thawShared and must treat the result as
	// READ-ONLY; the fresh-graph promise stays intact for Type().
	thawCache atomic.Pointer[thawedExactType]
}

// thawedExactType boxes a thawed graph so it can be published atomically.
type thawedExactType struct{ typ Type }

// thawShared returns the thawed graph WITHOUT copying it. Callers must not
// mutate the result — see exactType.thawCache for the split between this and
// the defensive Type().
func (e *exactType) thawShared() Type {
	if e == nil {
		return nil
	}
	if cached := e.thawCache.Load(); cached != nil {
		return cached.typ
	}
	thawed := e.thaw()
	e.thawCache.Store(&thawedExactType{typ: thawed})
	return thawed
}

func (*exactType) isExactTypeHandleView() {}

// Code reports the snapshotted type's TypeCode. A nil handle answers
// TypeCodeUnknown, which is the code the type system already uses for "no
// resolved type" — a nil handle states no type, so it has no other honest
// answer, and returning it keeps the accessor total where Type().Code() was not.
func (e *exactType) Code() TypeCode {
	if e == nil {
		return TypeCodeUnknown
	}
	return e.code
}

// IsNullable reports whether the snapshotted type's TOP level admits NULL.
// Nested nullability lives on the children, exactly as it does on the thawed
// graph. A nil handle answers false: absence of a type is not a nullable type.
func (e *exactType) IsNullable() bool {
	if e == nil {
		return false
	}
	return e.nullable
}

// Type returns the SHARED thawed graph, read-only — see the ExactTypeHandle
// interface doc for the contract and QOV.Type for the measurement that motivated
// dropping the defensive copy.
//
// The graph is cached on THIS handle, and handles are interned, so a caller that
// writes to the result corrupts every value flowing that shape rather than its
// own copy. Anything that needs to modify the graph must build one:
// thaw() is the private, unshared form and physicalFlowedRecordType is the one
// caller that legitimately uses it.
func (e *exactType) Type() Type {
	if e == nil {
		return nil
	}
	return e.thawShared()
}

func (e *exactType) CanonicalBytes() []byte {
	if e == nil {
		return nil
	}
	return append([]byte(nil), e.canonical...)
}

func (e *exactType) RelationInner() (ExactTypeHandle, bool) {
	if e == nil || e.code != TypeCodeRelation || e.element == nil {
		return nil, false
	}
	return e.element, true
}

func (e *exactType) thaw() Type {
	switch e.code {
	case TypeCodeVector:
		return NewVectorType(e.nullable, e.precision, e.dimensions)
	case TypeCodeRecord:
		if e.anyRecord {
			return anyRecordType{nullable: e.nullable}
		}
		fields := make([]Field, len(e.fields))
		for i, field := range e.fields {
			fields[i] = Field{
				Name:      field.name,
				Ordinal:   field.ordinal,
				FieldType: field.typ.thaw(),
			}
		}
		// Do not route through NewRecordType: exact snapshots intentionally
		// admit duplicate names because ordinal access remains unambiguous.
		return &RecordType{RecordName: e.name, Nullable: e.nullable, Fields: fields}
	case TypeCodeArray:
		return &ArrayType{Nullable: e.nullable, ElementType: e.element.thaw()}
	case TypeCodeEnum:
		return &EnumType{
			EnumName:    e.name,
			Nullable:    e.nullable,
			Values:      append([]EnumValue(nil), e.enumValues...),
			StorageName: e.enumStorageName,
		}
	case TypeCodeRelation:
		return &RelationType{InnerType: e.element.thaw()}
	default:
		return &PrimitiveType{TypeCode: e.code, Nullable: e.nullable}
	}
}

// SnapshotExactType checks and freezes an ordinary Type graph.
func SnapshotExactType(typ Type) (ExactTypeHandle, error) {
	exact, err := snapshotExactType(typ, nil)
	if err != nil {
		return nil, prefixExactPath(err, "type")
	}
	return exact, nil
}

// ExactRelationOf snapshots object and wraps it in exactly one RELATION layer.
func ExactRelationOf(object Type) (ExactTypeHandle, error) {
	handle, err := SnapshotExactType(object)
	if err != nil {
		return nil, err
	}
	inner := handle.(*exactType)
	return internedRelationExactType(inner), nil
}

// ExactTypeForValue returns the exact handle describing value's type, taking the
// one value already carries rather than deriving it again.
//
// It exists because the derivation is not cheap and the round trip was pure
// waste. Type() builds a fresh ordinary graph on every call — deliberately, so no
// caller can mutate the identity a QOV and every memo boundary depend on — and a
// caller that immediately re-snapshots that graph walks it all the way back to the
// interned node it started from. Measured over a 200-plan IN-list sweep, that
// round trip was the largest single planner allocator on this branch.
//
// Interning is what makes the shortcut exactly equivalent rather than merely
// equivalent-looking: the long way round returns the same OBJECT, so this is the
// same handle by identity and not just by content.
//
// That rests on every path building an exact node routing through the intern
// table, which is not self-evident and was not true — the record-constructor type
// and the nullability-widened copy each built one directly. TestEveryExactNodeIsInterned
// is the check, because the failure is silent: an un-interned node is a correct
// TYPE and answers nothing wrongly, it merely compares unequal to an identical
// interned one wherever children are compared by pointer.
func ExactTypeForValue(value Value) (ExactTypeHandle, error) {
	if exact, ok := exactTypeOfValue(value); ok {
		return exact, nil
	}
	return SnapshotExactType(value.Type())
}

// ExactRelationOfHandle is ExactRelationOf for a caller that already holds the
// object handle: it wraps it in exactly one RELATION layer without thawing.
func ExactRelationOfHandle(object ExactTypeHandle) (ExactTypeHandle, error) {
	inner, ok := AsExactTypeHandle(object)
	if !ok {
		return nil, resolutionError(TypeMalformedCode, "type", "relation inner is not a values-owned exact type")
	}
	return internedRelationExactType(inner.(*exactType)), nil
}

// AsExactTypeHandle exact-recognizes the package-owned immutable handle. An
// embedded interface or a nil embedded view is not admitted.
func AsExactTypeHandle(value any) (ExactTypeHandle, bool) {
	exact, ok := value.(*exactType)
	if !ok || exact == nil {
		return nil, false
	}
	return exact, true
}

// prefixExactPath prepends one path segment to a resolution error as the
// snapshot recursion unwinds.
//
// The path is built HERE, on the error branch, instead of being threaded down
// as a string the recursion concatenates at every node. Every node used to pay
// `path+".field["+uitoa(i)+"]"` — three allocations per record field, per
// snapshot — to describe a location that is read only when something fails, and
// almost nothing fails. Measured on the stats planner sweep, snapshotExactType
// was 14.7% of samples and runtime.concatstring4 was 16.2% of that, feeding a
// GC that was 44% of the run.
//
// Unwinding produces the identical string: the leaf raises with an empty path,
// each frame prepends its own segment, and SnapshotExactType prepends "type".
func prefixExactPath(err error, segment string) error {
	var resolution *ResolutionError
	if !errors.As(err, &resolution) {
		return err
	}
	return &ResolutionError{
		ErrorCode: resolution.ErrorCode,
		Path:      segment + resolution.Path,
		Detail:    resolution.Detail,
	}
}

// exactPrimitiveCodes is the admitted primitive set — the same list
// snapshotExactType checks a *PrimitiveType against, kept beside the table it
// builds so the two cannot drift.
var exactPrimitiveCodes = [...]TypeCode{
	TypeCodeNull, TypeCodeBoolean, TypeCodeInt, TypeCodeLong,
	TypeCodeFloat, TypeCodeDouble, TypeCodeString, TypeCodeBytes,
	TypeCodeVersion, TypeCodeUuid, TypeCodeDate, TypeCodeTimestamp,
}

// sharedPrimitiveExactTypes holds the ENTIRE population of exact primitive
// types — (admitted code × nullable), two dozen values — built once at init.
//
// An exact type is content-addressed and immutable by construction, so two
// snapshots of the same primitive were always the same value; they were just
// two objects. That mattered because primitives are where the volume is: a
// record's snapshot recurses once per field, so a twelve-column row is one
// record node and eleven primitive leaves. Measured over the pure-planner
// sweep, snapshotExactType ran 243.8 MILLION times and produced 170 distinct
// canonical types, allocating 52.65GB — 22% of everything the planner
// allocated — to rebuild the same handful of leaves.
//
// Sharing is safe precisely because nothing mutates an exact type after
// finishCanonical: the only post-construction write is thawCache, which is
// atomic and holds a value derived from the same immutable state. Sharing that
// cache across every user of a primitive is a second win, not a hazard.
//
// The table is COMPLETE, so a miss is a caller that got past the admitted-code
// check with a code the table does not know — a contradiction, and it fails
// closed by falling back to a fresh node rather than returning nil.
var sharedPrimitiveExactTypes = func() map[TypeCode][2]*exactType {
	table := make(map[TypeCode][2]*exactType, len(exactPrimitiveCodes))
	for _, code := range exactPrimitiveCodes {
		var pair [2]*exactType
		for _, nullable := range [2]bool{false, true} {
			probe := exactProbe{code: code, nullable: nullable}
			exact := &exactType{code: code, nullable: nullable}
			exact.internHashValue = probe.internHash()
			exact.finishCanonical()
			pair[boolIndex(nullable)] = exact
		}
		table[code] = pair
	}
	return table
}()

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}

func sharedPrimitiveExactType(code TypeCode, nullable bool) *exactType {
	if pair, known := sharedPrimitiveExactTypes[code]; known {
		return pair[boolIndex(nullable)]
	}
	probe := exactProbe{code: code, nullable: nullable}
	exact := &exactType{code: code, nullable: nullable}
	exact.internHashValue = probe.internHash()
	exact.finishCanonical()
	return exact
}

// internedRelationExactType is the RELATION wrapper as its own entry point,
// because ExactRelationOf builds one from an already-snapshotted inner handle
// rather than from a *RelationType.
func internedRelationExactType(inner *exactType) *exactType {
	probe := exactProbe{code: TypeCodeRelation, element: inner}
	return internedExactType(&probe, func() *exactType {
		return &exactType{code: TypeCodeRelation, element: inner}
	})
}

func (e *exactType) finishCanonical() {
	encoded := make([]byte, 0, 32)
	encoded = binary.AppendUvarint(encoded, uint64(e.code))
	if e.nullable {
		encoded = append(encoded, 1)
	} else {
		encoded = append(encoded, 0)
	}
	// TypeCodeRecord alone cannot distinguish Java's erased AnyRecord from
	// the concrete zero-field unit record. Keep that concrete-kind bit in the
	// immutable identity so equality and hashing cannot collapse the two.
	if e.anyRecord {
		encoded = append(encoded, 1)
	} else {
		encoded = append(encoded, 0)
	}
	// The record/enum NAME is deliberately absent from the identity: it is
	// provenance, not shape, and Java's Type.Record/Type.Enum equals+hashCode
	// exclude it too. Keeping it here would make the exact channel's identity
	// STRICTER than the Type equality it exists to make checkable, so one row
	// reached by two routes would carry two "exact" identities.
	encoded = binary.AppendUvarint(encoded, uint64(len(e.fields)))
	for _, field := range e.fields {
		encoded = appendCanonicalString(encoded, field.name)
		encoded = binary.AppendVarint(encoded, int64(field.ordinal))
		encoded = appendCanonicalBytes(encoded, field.typ.canonical)
	}
	if e.element == nil {
		encoded = append(encoded, 0)
	} else {
		encoded = append(encoded, 1)
		encoded = appendCanonicalBytes(encoded, e.element.canonical)
	}
	encoded = binary.AppendUvarint(encoded, uint64(len(e.enumValues)))
	for _, value := range e.enumValues {
		encoded = appendCanonicalString(encoded, value.Name)
		encoded = binary.AppendVarint(encoded, int64(value.Number))
	}
	if e.code == TypeCodeVector {
		encoded = binary.AppendVarint(encoded, int64(e.precision))
		encoded = binary.AppendVarint(encoded, int64(e.dimensions))
	}
	e.canonical = encoded
	h := fnv.New64a()
	_, _ = h.Write(encoded)
	e.hash = h.Sum64()
}

func appendCanonicalString(dst []byte, value string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}

func appendCanonicalBytes(dst, value []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}
