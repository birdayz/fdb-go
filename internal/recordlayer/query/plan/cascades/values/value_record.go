// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// --- RecordConstructorValue ----------------------------------------

// RecordConstructorField pairs a field name with the Value that
// computes its contents. Named so the output has a struct shape
// downstream consumers (projections, aggregations) can address by
// name.
type RecordConstructorField struct {
	Name  string
	Value Value
}

// RecordConstructorValue constructs a record (struct) from named
// children. Used by the analyzer for SELECT projection output
// (`SELECT a, b+1 AS c` → Record{a: a, c: b+1}) and anywhere a
// tuple-of-values is needed (ORDER BY key groups, aggregate keys).
//
// Mirrors Java's `RecordConstructorValue`.
type RecordConstructorValue struct {
	Fields []RecordConstructorField

	// desc is the message descriptor STAMPED at plan time, from the single
	// per-plan type repository (FinalizePlan). Java reads the equivalent off
	// the EvaluationContext instead (RecordConstructorValue.java:113-114); Go
	// has no uniform context to read it from — Evaluate was measured
	// receiving four unrelated concrete types, the most frequent being a bare
	// positional row with no binding surface at all — so the descriptor rides
	// on the value. RFC-204 §4.5.1 records the decision and
	// TestFrontierContextIsNotAUniformCarrier pins the premise, so that this
	// reverts to Java's shape if the contexts are ever unified.
	//
	// Written once, on the plan-cache MISS path before PlanCache.Put, and
	// never afterwards: the cache hands the SAME plan pointer to every later
	// execution and each page rebuilds its cursors from it concurrently, so a
	// later write would be a data race.
	desc protoreflect.MessageDescriptor

	// typeName is the DECLARED type name of a named struct literal
	// (`STRUCT GEO (1 AS lat, 2 AS lon)`); empty for the anonymous case.
	// Java models this as a separate factory —
	// RecordConstructorValue.ofColumnsAndName (RecordConstructorValue.java
	// :485-487) builds the value as `computeResultType(columns,
	// false).withName(name)` — so the name belongs to the resulting Record
	// TYPE, not to the value. Go computes the type on demand in Type(), so
	// the name is carried here and applied there.
	//
	// This is the USER name. Java's Type.Record.withName also derives the
	// storage name via ProtoUtils.toProtoBufCompliantName (Type.java
	// :2221-2223); Go's RecordType has no storage-name field, and the escape
	// is deterministic, so the wire spelling is recomputed where needed
	// rather than stored as a second copy that could drift.
	typeName string
}

// SetTypeName records the declared name of a named struct literal. Plan-time
// only, for the same reason SetMessageDescriptor is.
func (r *RecordConstructorValue) SetTypeName(name string) {
	r.typeName = name
}

// TypeName returns the declared name of a named struct literal, or "" when the
// record is anonymous.
func (r *RecordConstructorValue) TypeName() string {
	return r.typeName
}

// SetMessageDescriptor stamps the plan-time descriptor. Plan-time only — see
// the field comment for why a later write races.
func (r *RecordConstructorValue) SetMessageDescriptor(md protoreflect.MessageDescriptor) {
	r.desc = md
}

// MessageDescriptor returns the stamped descriptor, or nil if this constructor
// was never walked by FinalizePlan.
func (r *RecordConstructorValue) MessageDescriptor() protoreflect.MessageDescriptor {
	return r.desc
}

// DedupFieldNames is THE rule that keeps a name-addressed record type
// name-addressable when a projection repeats an output name: a later
// occurrence takes a numeric suffix (`A`, `A_2`, `A_3`). It is a property of the
// TYPE, never of the SQL: Java has no such suffix — Type.Record keeps repeated
// field names and every read is bound by ordinal — so nothing user-visible may
// carry it. The result-set label of `SELECT a, a FROM T` is [A A].
//
// Exported so that every layout that must equal a projection's runtime row
// (the ordinal seed's leg type, derived from the logical projection) applies
// the same rule instead of restating the names verbatim: a leg type that said
// [G G] over a row the projection emits as [G G_2] is a different ordinal
// domain, and the baked positional read of the second slot then declined and
// fell back to a by-name read that answered the FIRST G.
func DedupFieldNames(names []string) []string {
	// Every AUTHORED name is reserved before a suffix is minted, and a minted
	// name is reserved once minted, so the result never holds one name twice:
	// [X X X_2] is [X X_3 X_2], never [X X_2 X_2]. Counting occurrences alone
	// collided with an authored `X_2`, and a derived outer's ordinal type then
	// held a genuinely repeated name the lateral unnest over it could not
	// address.
	reserved := make(map[string]struct{}, len(names))
	for _, name := range names {
		reserved[name] = struct{}{}
	}
	seen := make(map[string]int, len(names))
	out := make([]string, len(names))
	for i, name := range names {
		count := seen[name]
		seen[name] = count + 1
		if count == 0 {
			out[i] = name
			continue
		}
		for k := count + 1; ; k++ {
			candidate := fmt.Sprintf("%s_%d", name, k)
			if _, taken := reserved[candidate]; taken {
				continue
			}
			reserved[candidate] = struct{}{}
			out[i] = candidate
			break
		}
	}
	return out
}

// NewRecordConstructorValue constructs a RecordConstructorValue. Duplicate
// field names are deduplicated by DedupFieldNames so the record type stays
// name-addressable; see there for why the suffix is internal.
func NewRecordConstructorValue(fields ...RecordConstructorField) *RecordConstructorValue {
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.Name
	}
	names = DedupFieldNames(names)
	out := make([]RecordConstructorField, len(fields))
	for i, f := range fields {
		out[i] = RecordConstructorField{Name: names[i], Value: f.Value}
	}
	return &RecordConstructorValue{Fields: out}
}

// NewRawRecordConstructorValue constructs a machinery-owned positional
// RecordConstructorValue keeping every field name VERBATIM — duplicate names
// allowed. It exists for ordinal-join seeds and private aggregate output rows:
// a join's ordinal RC concatenates the legs' columns, each field a
// BAKED FieldValue over its leg's QOV, and duplicate names across legs
// (`SELECT * FROM a JOIN b` with same-named columns) MUST survive verbatim —
// positional access is by ordinal, so duplicates are unambiguous, and the
// duplicate-name identity pins are unconstructible without them.
//
// NEVER use this for a user-facing projection RC: NewRecordConstructorValue (above)
// appends _2/_3 suffixes, which is correct there (SQL projection column
// naming) — a raw duplicate is not addressable by name at all: the plan-time
// lookup declines on the ambiguity, so a projection built this way would lose the
// columns rather than name them, the exact conflation ordinal identity exists to avoid.
func NewRawRecordConstructorValue(fields ...RecordConstructorField) *RecordConstructorValue {
	out := make([]RecordConstructorField, len(fields))
	copy(out, fields)
	return &RecordConstructorValue{Fields: out}
}

// ErrWholeRowProjection is returned by ProjectionResultValue when the
// projection list is a single bare RECORD-typed QuantifiedObjectValue — a
// "one-slot whole-row projection". A scalar QOV is an ordinary scalar slot
// (not a wrapped row) and is admitted.
//
// THIS IS A DERIVATION REFUSING TO SYNTHESISE A ROW. It is NOT a constructor
// guard and the shape is NOT unbuildable — say so here, in the file that owns
// the error, because earlier text in three files claimed the opposite and this
// is where a reader looks first.
//
// A query block's result and the physical projection plan both derive their row
// here, so this refusal is what stops either claiming a row it cannot name.
//
// WHY THE SHAPE CANNOT ANSWER. The executor emits one positional slot PER
// PROJECTION, so this projection produces a 1-slot row WRAPPING its inner's row,
// and the wrapper has no name for its single field. Java never has the shape at
// all — GraphExpansion expands SELECT * into per-field columns, and Go's
// SELECT * builds no projection node either.
//
// WHAT IS STILL OWED, and is RFC-226 §4.4(c)'s follow-on rather than something
// this error delivers: the two rules that yield an inner's N-field row into the
// projection's OWN memo reference make two differently-shaped plans co-members
// of one equivalence class. Refusing the derivation does not stop that; only
// deleting the rules does. Do not read this guard as having closed it.
var ErrWholeRowProjection = errors.New(
	"projection list is a single bare QuantifiedObjectValue (one-slot whole-row projection): " +
		"the executor emits one slot per projection, so this wraps the inner row instead of " +
		"passing it through; project the inner's columns per-field instead")

// projectionWrapsItsInputRow reports the one shape ErrWholeRowProjection names:
// a lone projected value that is a MACHINERY row, so the emitted one-slot row
// wraps it and has no name for its single field.
//
// The discriminator is the correlation's KIND, not the value's type. A
// record-typed bare QOV over a NAMED correlation is a column of that source —
// `SELECT x FROM t, t.items AS x` projects the whole struct element, and x is
// its name — while a `_current` carrier or a machinery-minted `q$N` names a
// row the SQL never gave a name to, which is the wrap with nothing to call its
// field.
//
// Deciding it on the TYPE instead split one shape in half: the same SQL planned
// for a scalar element and was refused for a STRUCT one, because only the
// struct made the projected QOV record-typed. The type never was the question.
func projectionWrapsItsInputRow(projections []Value) bool {
	if len(projections) != 1 {
		return false
	}
	qov, bare := projections[0].(*quantifiedObjectValue)
	if !bare || qov == nil || qov.flowed == nil || qov.flowed.code != TypeCodeRecord {
		return false
	}
	return qov.correlation.kind == correlationKindCurrent ||
		qov.correlation.kind == correlationKindUnique
}

// ProjectionResultValue builds the row a projection PRODUCES, as a record
// constructor over its projected values and output aliases. It is the single
// authority for that derivation, shared by the logical projection expression
// and its physical twin so the two cannot drift.
//
// Slot names come from OutputColumnName — the same authority the executor uses
// to name the emitted positional row — so the type a projection STATES matches
// the row it EMITS. A slot that still resolves to no name takes Java's
// ordinal spelling, "_"+i (Type.java normalizeFields).
//
// Duplicate names go through NewRecordConstructorValue's _2/_3 dedup, never the
// raw constructor: a raw duplicate under name-keyed lookup resolves to the
// first match, the exact conflation ordinal identity exists to prevent.
func ProjectionResultValue(projections []Value, aliases []string) (*RecordConstructorValue, error) {
	return ProjectionResultValueForOutputSchema(projections, aliases, nil)
}

// ProjectionOutputSchemaIdentityOverrides returns only the externally frozen
// portion of a projection schema: each slot whose authoritative output name
// differs from the name the Value program and aliases naturally derive. The
// resulting sparse vector is suitable for memo identity.
//
// This distinction is load-bearing. Internal Value names can contain
// alpha-renamable correlation identifiers (a scalar-subquery QOV is the
// canonical example), so folding every derived result field name into a hash
// breaks alias invariance. Conversely, an SQL boundary may deliberately freeze
// a different positional key (`S.ID` over a Value naturally named `ID`); that
// difference is executable schema and must keep the projections apart. nil is
// returned when no frozen name adds information beyond the natural schema.
func ProjectionOutputSchemaIdentityOverrides(
	projections []Value,
	aliases []string,
	outputNames []string,
) ([]string, error) {
	if outputNames == nil {
		return nil, nil
	}
	natural, err := ProjectionResultValue(projections, aliases)
	if err != nil {
		return nil, err
	}
	frozen, err := ProjectionResultValueForOutputSchema(projections, aliases, outputNames)
	if err != nil {
		return nil, err
	}
	if len(natural.Fields) != len(frozen.Fields) {
		return nil, fmt.Errorf("projection natural schema has %d slots, frozen schema has %d", len(natural.Fields), len(frozen.Fields))
	}
	overrides := make([]string, len(frozen.Fields))
	anyOverride := false
	for i := range frozen.Fields {
		if natural.Fields[i].Name == frozen.Fields[i].Name {
			continue
		}
		overrides[i] = frozen.Fields[i].Name
		anyOverride = true
	}
	if !anyOverride {
		return nil, nil
	}
	return overrides, nil
}

// ProjectionResultValueForOutputSchema builds the exact row a projection
// produces while optionally preserving a schema that was already established
// by the logical SQL boundary. A nil outputNames derives names from the Value
// program and aliases exactly like ProjectionResultValue. A non-nil slice is
// authoritative: alpha-rebasing a Value onto a physical child must not rename
// the SQL column it computes.
//
// A one-slot whole-record QOV is still rejected even with an explicit name:
// the executor emits one slot per projection, so naming that slot does not make
// it equivalent to the inner record's N top-level fields.
func ProjectionResultValueForOutputSchema(
	projections []Value,
	aliases []string,
	outputNames []string,
) (*RecordConstructorValue, error) {
	if outputNames != nil {
		if len(outputNames) != len(projections) {
			return nil, fmt.Errorf("projection output schema has %d names for %d slots", len(outputNames), len(projections))
		}
		if projectionWrapsItsInputRow(projections) {
			return nil, ErrWholeRowProjection
		}
		fields := make([]RecordConstructorField, len(projections))
		for i := range projections {
			if outputNames[i] == "" {
				return nil, fmt.Errorf("projection output schema slot %d has an empty name", i)
			}
			fields[i] = RecordConstructorField{Name: outputNames[i], Value: projections[i]}
		}
		return NewRecordConstructorValue(fields...), nil
	}

	if projectionWrapsItsInputRow(projections) {
		return nil, ErrWholeRowProjection
	}
	fields := make([]RecordConstructorField, len(projections))
	for i, v := range projections {
		alias := ""
		if i < len(aliases) {
			alias = aliases[i]
		}
		name := OutputColumnName(v, alias)
		if name == "" {
			name = OrdinalFieldName(i)
		}
		fields[i] = RecordConstructorField{Name: name, Value: v}
	}
	return NewRecordConstructorValue(fields...), nil
}

// Children returns each field's Value as a flat list, in field
// declaration order. Lets WalkValue traverse the whole tree.
func (r *RecordConstructorValue) Children() []Value {
	out := make([]Value, len(r.Fields))
	for i, f := range r.Fields {
		out[i] = f.Value
	}
	return out
}

// Type synthesises a RecordType from the constructor's fields. The
// outer record is anonymous + nullable (we can't prove an inferred
// record is NOT NULL).
func (r *RecordConstructorValue) Type() Type {
	fields := make([]Field, len(r.Fields))
	for i, f := range r.Fields {
		var ft Type = UnknownType
		if f.Value != nil {
			ft = f.Value.Type()
		}
		// Java normalizes names centrally, in Type.Record.fromFields ->
		// normalizeFields (Type.java:2617-2682), not at each caller: "no field
		// is unnamed" is an invariant of the record TYPE. An unnamed field
		// would otherwise reach the name-keyed readers as "", and
		// computeFieldNameToOrdinal's analogue has no entry to return.
		name := f.Name
		if name == "" {
			name = OrdinalFieldName(i)
		}
		fields[i] = Field{
			Name:      name,
			FieldType: ft,
			Ordinal:   i,
		}
	}
	// Measured here rather than reasoned about at the call sites: this is the
	// GENERIC derivation path, and whether it ever derives a DOTTED `LEG.COL`
	// row decides whether it is a second producer of the row a leg-table
	// population would target. The live member-agreement guard adopts a
	// populated leg table over an empty one, so a second UNPOPULATED producer is
	// harmless; a second producer that states DIFFERENT boundaries is the
	// plan-level conflict.
	if h := Census(); h != nil {
		h.DottedRowTypeDerivation(fields)
	}
	// A named struct literal carries its declared name into the result type,
	// exactly as Java's ofColumnsAndName resolves the type through
	// Type.Record.withName (RecordConstructorValue.java:485-487).
	// A successful record constructor always produces a record object. Its
	// fields may independently be nullable, but the container itself is not.
	// This is Java's computeResultType(columns, false) contract; nullable record
	// results require an explicit nullable owner/boundary rather than an
	// accidental default on every RC.
	return &RecordType{RecordName: r.typeName, Nullable: false, Fields: fields}
}

// Name returns the debug-print kind.
func (*RecordConstructorValue) Name() string { return "record" }

// Evaluate produces the constructed record.
//
// STAMPED (the plan path): a dynamicpb message of the baked descriptor, which
// is what Java always produces (RecordConstructorValue.eval builds a
// DynamicMessage from the per-plan TypeRepository). This is the only form that
// can reach the driver as an api.Struct, because a bare map carries no
// declared field ORDER and no type identity.
//
// UNSTAMPED: the name-keyed map. It is the representation for constructors
// that never went through a plan walk at all — constant folding evaluates a
// constructor at build time (before any plan exists to walk), and unit tests
// hand-build constructors directly; neither has a repository to bake against,
// and neither reaches the driver.
//
// A constructor IN a plan is usually stamped, but NOT always. FinalizePlan's
// doc owns the enumeration of when it is not: a type with no message form; a
// record or field name protoname cannot escape; and a row whose descriptor
// cannot VALIDATE for a reason other than a declared-name clash. None of the
// three fails the query.
//
// An unstamped constructor does not imply this branch runs for it. The plan
// paths that emit a row — executeMap, the record-constructor arm of the
// flat-map cursor, evaluateOrdinalJoinRow — build a dense PositionalRow field
// by field, and the result set reads those slots by ORDINAL, so an unstamped
// row still delivers every field. The duplicate-name join regression in
// queryfixtures.DuplicateNameJoinQuery pins both ID slots under FDB. Failed
// registration now rolls back, so unrelated computed constructors keep their
// descriptors while the invalid ordinal row remains raw.
func (r *RecordConstructorValue) Evaluate(evalCtx any) (any, error) {
	if r.desc != nil {
		return buildRecordMessage(r.desc, r.Fields, evalCtx)
	}
	out := make(map[string]any, len(r.Fields))
	for _, f := range r.Fields {
		fv, err := f.Value.Evaluate(evalCtx)
		if err != nil {
			return nil, err
		}
		out[f.Name] = fv
	}
	return out, nil
}
