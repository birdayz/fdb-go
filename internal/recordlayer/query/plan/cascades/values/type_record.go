// Portions derived from FoundationDB Record Layer (Type.java, RecordType.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import "strconv"

// --- RecordType ----------------------------------------------------

// Field is one field of a RecordType. Mirrors Java's Record.Field —
// name + type + ordinal. The Ordinal carries the declared position
// for stable ordering across maps; two Fields with the same Name
// but different Ordinals are NOT equal.
type Field struct {
	// Name is the field's identifier. Empty string is legal and
	// represents an anonymous field — `RECORD<INT, STRING>` produces
	// fields with Name="" but distinct Ordinals.
	Name string
	// FieldType is the field's type. Never nil — anonymous /
	// untyped fields use UnknownType.
	FieldType Type
	// Ordinal is the field's position in the record (0-based). It is the
	// Java *ordinal* (Type.Record.computeFieldNameToOrdinal = list position),
	// NOT the protobuf fieldIndex/tag. NewRecordType normalizes Ordinal to the
	// slice position, so Fields[i].Ordinal == i; ordinal resolution reads the
	// slice position directly (RecordType.FieldIndexUnique) for soundness even on
	// a raw RecordType. Anonymous fields share Name="" but have distinct Ordinals.
	Ordinal int
	// Index is the protobuf field number of a descriptor-derived field, 0
	// when there is none (Java's fieldIndexOptional). Provenance only.
	Index int32
	// StorageName is the protobuf field name when Name does not imply it;
	// empty means DerivedStorageName(Name) (Java's Field.of). Provenance only.
	StorageName string
}

// Equals reports whether two Fields are structurally equal: same
// Name + Ordinal + FieldType.Equals.
func (f Field) Equals(other Field) bool {
	if f.Name != other.Name || f.Ordinal != other.Ordinal {
		return false
	}
	if f.FieldType == nil || other.FieldType == nil {
		return f.FieldType == other.FieldType
	}
	return f.FieldType.Equals(other.FieldType)
}

// RecordType is the Type impl for struct-shaped data. Mirrors Java's
// Record nested type. Two RecordType instances are Equal iff their
// Nullable flags match AND their Fields slice is element-wise equal
// (same length, each Field equals at the same index). The record's own name
// is provenance; field names remain part of Field equality.
//
// Anonymous records (no name) are common — `RECORD<INT, STRING>`
// produces a RecordType with Name="" and the corresponding Fields.
// Named records carry a schema-level table or struct name.
type RecordType struct {
	// RecordName is the optional record name. Empty string means
	// anonymous — frequently the case for projection result rows
	// that haven't been bound to a named struct.
	RecordName string
	// StorageName is the record's protobuf message name where it differs
	// from RecordName (Java's Type.Record storageName).
	StorageName string
	// Nullable reports whether the record allows NULL — i.e. a
	// nullable column whose type is this RecordType. Anonymous
	// records typically default to nullable since plan-time
	// inference can't always prove non-nullness.
	Nullable bool
	// Fields are the record's fields in declared order. Empty slice
	// means a record with no fields (legal — `RECORD<>` is the unit
	// type). Never nil.
	Fields []Field
	// Legs marks the buried-leg boundaries of a CLUSTERED box leg's flat
	// ordinal concat: the translator's ordinalLegType walks
	// the box's legs and records each buried source's binding + starting
	// slot, so the ONE layout authority (OrdinalSeedLegWindows) can emit
	// additive per-buried-leg sub-windows — a projection read qualified by a
	// buried alias resolves positionally exactly like a top-level leg's
	// (Java's rewire-by-ordinal: a buried source is just another
	// quantifier's window). Empty for every non-clustered leg type; carries
	// NO identity semantics — layout metadata only.
	//
	// Memo identity ignores it. The memo keys a record type on
	// values.SemanticHashCode, values.SemanticEqualsUnderAliasMap and
	// values.EqualsWithoutChildren (plus String(), which is not identity but is
	// what EXPLAIN goldens diff on), pinned by
	// executor.TestLegColumnOwner_TheLegTableReachesNoMemoIdentity; the two memo
	// sites that dispatch into Equals are pinned by
	// expressions.TestMemoExpressionIdentity_IgnoresTheLegTable.
	Legs []RecordTypeLeg
}

// LegKind says HOW a leg occupies the carrying type: as a flat RUN of columns,
// or as a single slot holding the leg's whole row.
//
// It is an EXPLICIT discriminator with an INVALID zero value, and both halves of
// that are decided rather than incidental.
//
// EXPLICIT, because the alternative is inference and every candidate inference
// is wrong on a legitimate shape. `len(Typ.Fields) == 1`, "the field type is a
// record", `Width == 1` — a one-column flat leg whose single column is a struct
// satisfies all three and is not nested. An inference that is silently wrong is
// silently wrong about WHICH COLUMN a read addresses, which is the wrong-offset
// wrong-rows failure this layout authority was consolidated into one place to
// prevent.
//
// INVALID at zero, because Go's zero value would otherwise mean LegKindFlatRun —
// the same inference one level down, made by the language instead of by a
// reader, and made for a producer that never thought about the question. The
// precedent is on this file's own constructor: deleting `Alias:` from two
// producers left the whole suite green, because the zero CorrelationIdentifier
// is a legal value nobody checks. A kind that could be omitted reproduces that
// failure one field over.
//
// Every reader DECLINES or fails LOUD on LegKindUnset. A leg reaching a consumer
// without a stated kind is a producer bug and must surface as one.
type LegKind int

const (
	// LegKindUnset is the INVALID zero. See the type doc.
	LegKindUnset LegKind = iota

	// LegKindFlatRun: the leg occupies the consecutive slot range
	// [Start, Start+Width) of the carrying type, one slot per leg column. Every
	// leg boundary that existed before nested windows is this kind.
	LegKindFlatRun

	// LegKindNested: the leg occupies the SINGLE slot at Start, and that slot
	// holds the leg's whole row.
	//
	// This is Java's shape, not a Go extension. PartitionSelectRule collapses the
	// lower quantifiers into `RecordConstructorValue.ofColumns(… Column::unnamedOf)`
	// — one unnamed column per quantifier, each holding that quantifier's whole
	// record Message — and a reference to a collapsed sibling becomes
	// `FieldValue.ofOrdinalNumber(QOV(newUpper), index)`, a one-step ordinal walk
	// that returns the leg's whole Message because the field is of message type.
	// Nesting is free there; here it needs saying out loud.
	LegKindNested
)

func (k LegKind) String() string {
	switch k {
	case LegKindFlatRun:
		return "flatRun"
	case LegKindNested:
		return "nested"
	}
	return "UNSET"
}

// RecordTypeLeg is one buried source's boundary within a clustered box leg's
// flat ordinal concat (see RecordType.Legs).
type RecordTypeLeg struct {
	// Kind preserves the row layout across planner seed windows and runtime binders.
	Kind LegKind

	// Alias identifies the quantifier whose row occupies this leg.
	// Compare it through SameLeg; reconstructing it from Name loses identity.
	Alias CorrelationIdentifier

	// Name is the text label used by dotted-column binding and diagnostics.
	// Correlation-based lookups must compare Alias with SameLeg instead.
	Name string

	Start int // its first slot within the carrying type
	// Width counts slots in the carrying type: columns for a flat run,
	// or one slot holding the whole row for a nested leg.
	Width int
}

// NewRecordTypeLeg requires explicit kind and correlation identity so callers
// cannot omit them as they could in a struct literal.
func NewRecordTypeLeg(kind LegKind, alias CorrelationIdentifier, name string, start, width int) RecordTypeLeg {
	return RecordTypeLeg{Kind: kind, Alias: alias, Name: name, Start: start, Width: width}
}

// NewRecordType constructs a RecordType. The Fields slice is
// defensively copied; callers' modifications to their input slice
// won't affect the constructed type.
//
// Panics on duplicate field names within Fields (anonymous fields
// with Name="" are exempt — they're disambiguated by Ordinal). Java
// errors at the same point with SemanticException; Go
// panics so callers get an immediate stack trace.
func NewRecordType(name string, nullable bool, fields []Field) *RecordType {
	seenNames := make(map[string]struct{}, len(fields))
	out := make([]Field, len(fields))
	for i, f := range fields {
		if f.Name != "" {
			if _, dup := seenNames[f.Name]; dup {
				panic("NewRecordType: duplicate field name " + f.Name)
			}
			seenNames[f.Name] = struct{}{}
		}
		// A record's fields are positionally indexed — Field.Ordinal is
		// the field's slice position, matching Java's Record (ordinal == index) and
		// keeping GetField(ordinal) consistent with the declared Ordinal. Every
		// construction site sets Ordinal to the slice position; we
		// normalise here so the ordinal-resolution substrate (FieldValue.resolveOrdinal)
		// is SOUND by construction — ordinal access can never read a different field
		// than name access. A caller that passed a divergent Ordinal is corrected, not
		// silently trusted.
		f.Ordinal = i
		out[i] = f
	}
	return &RecordType{
		RecordName: name,
		Nullable:   nullable,
		Fields:     out,
	}
}

// Code implements Type — always TypeCodeRecord.
func (*RecordType) Code() TypeCode { return TypeCodeRecord }

// IsNullable implements Type.
func (r *RecordType) IsNullable() bool { return r.Nullable }

// Equals implements Type. Structural — nullable + element-wise field equality.
//
// RecordName is deliberately NOT compared, matching Java's
// Type.Record.equals/computeHashCode, which hash and compare
// (typeCode, isNullable, fields) and never the name. A record type's name is
// PROVENANCE — which descriptor or alias the shape was derived from — not
// identity: the same row reached by two routes legitimately carries two names
// (a leg typed from its table descriptor vs the same leg re-derived through a
// projection), and Java lets those compare equal because nothing downstream
// reads rows by record name.
//
// Making the name identity is not a stricter version of the same check, it is a
// DIFFERENT one, and it fails in the direction that rejects correct plans: an
// exact QOV minted from the descriptor and the one minted from the derived row
// then denote "different" types for one alias and the binder refuses a lookup
// it must serve.
func (r *RecordType) Equals(other Type) bool {
	if other == nil {
		return false
	}
	or, ok := other.(*RecordType)
	if !ok {
		return false
	}
	if r.Nullable != or.Nullable {
		return false
	}
	if len(r.Fields) != len(or.Fields) {
		return false
	}
	for i := range r.Fields {
		if !r.Fields[i].Equals(or.Fields[i]) {
			return false
		}
	}
	return true
}

// String implements Type. Renders as
// `[name] RECORD<f1 INT, f2 STRING NULL> [NOT NULL | NULL]`.
func (r *RecordType) String() string {
	var b []byte
	if r.RecordName != "" {
		b = append(b, r.RecordName...)
		b = append(b, ' ')
	}
	b = append(b, "RECORD<"...)
	for i, f := range r.Fields {
		if i > 0 {
			b = append(b, ',', ' ')
		}
		if f.Name != "" {
			b = append(b, f.Name...)
			b = append(b, ' ')
		}
		if f.FieldType == nil {
			b = append(b, "?"...)
		} else {
			b = append(b, f.FieldType.String()...)
		}
	}
	b = append(b, '>')
	if r.Nullable {
		b = append(b, " NULL"...)
	} else {
		b = append(b, " NOT NULL"...)
	}
	return string(b)
}

// DELETED: LookupField. A first-match scan by name. See FieldIndex's removal
// note below — same defect, same reason.

// FieldIndexUnique returns the SLICE POSITION of the field named `name`, and
// only when the name matches EXACTLY ONE field. Absent and DUPLICATED both
// report false.
//
// The slice position is the field's sound ordinal — mirroring Java's ordinal,
// which Type.Record.computeFieldNameToOrdinal builds as the field's LIST
// POSITION (IntStream.range + identity), not the protobuf fieldIndex. Unlike
// reading a stored Field.Ordinal, position is correct even for a raw RecordType
// that was built without NewRecordType's normalization. Empty name never
// matches (anonymous fields aren't addressable by name).
//
// It replaced a first-match `FieldIndex`, which was deleted rather than kept
// beside it. A record type may legitimately carry repeated names — a leg-concat
// of two sources merges `A.K` and `B.K` into one row, and the raw
// &RecordType{...} literals on the join path exist precisely because
// NewRecordType refuses to build that shape — so a first match is
// indistinguishable from a correct answer, and the caller has no way to tell
// them apart afterwards. Disambiguating needs leg identity the type alone does
// not carry. Keeping both forms would have left the first-match one as a copy
// target for the next site; every caller that survives the removal either
// carries an ordinal or declines.
func (r *RecordType) FieldIndexUnique(name string) (int, bool) {
	idx, hits := r.fieldNameScan(name)
	if hits != 1 {
		return 0, false
	}
	return idx, true
}

// FieldNameHits reports HOW MANY fields declare `name` — 0 absent, 1
// unambiguous, >1 duplicated. Empty name never matches, exactly as
// FieldIndexUnique.
//
// It exists because FieldIndexUnique's single `found` flag folds two facts a
// caller may have to treat DIFFERENTLY. Absent is routinely benign: a canonical
// column missing from one layout keys as NULL, a leg column the source row does
// not carry stays unbound. Duplicated is never benign — the value exists, twice,
// and answering NULL for it is a silent wrong answer rather than a missing one.
// A caller whose absent branch means "there is nothing to read" MUST NOT reach
// that branch for a name the row declares twice, and this is how it tells.
//
// Callers that would do the same thing either way keep using FieldIndexUnique;
// this is not a first-match escape hatch, and it returns no ordinal for the
// duplicated case precisely so it cannot become one.
func (r *RecordType) FieldNameHits(name string) int {
	_, hits := r.fieldNameScan(name)
	return hits
}

// fieldNameScan is the one scan both name lookups read, so the ordinal and the
// hit count can never disagree about what matched.
func (r *RecordType) fieldNameScan(name string) (idx, hits int) {
	if name == "" {
		return 0, 0
	}
	for i, f := range r.Fields {
		if f.Name == name {
			hits++
			idx = i
		}
	}
	return idx, hits
}

// LookupFieldUnique is FieldIndexUnique returning the field rather than its
// position. Same contract: exactly one match, or false.
func (r *RecordType) LookupFieldUnique(name string) (Field, bool) {
	idx, ok := r.FieldIndexUnique(name)
	if !ok {
		return Field{}, false
	}
	return r.Fields[idx], true
}

// LookupFieldPathUnique resolves a field path from row, each step by
// LookupFieldUnique; false for an empty path or a step that is not exactly one
// field of a record.
func LookupFieldPathUnique(row Type, path []string) (Field, bool) {
	var field Field
	for i, name := range path {
		record, ok := row.(*RecordType)
		if !ok {
			return Field{}, false
		}
		if field, ok = record.LookupFieldUnique(name); !ok {
			return Field{}, false
		}
		if i < len(path)-1 {
			row = field.FieldType
		}
	}
	return field, len(path) > 0
}

// GetField returns the field at the given ordinal plus a found flag.
// Negative or out-of-range ordinals return (Field{}, false).
func (r *RecordType) GetField(ordinal int) (Field, bool) {
	if ordinal < 0 || ordinal >= len(r.Fields) {
		return Field{}, false
	}
	return r.Fields[ordinal], true
}

// OrdinalFieldName is the display name for an anonymous record
// field addressed by ordinal position. Java's planner names anonymous
// explode-with-ordinality fields `_0` (element) and `_1` (ordinal) — see
// the `q1._0` / `q1._1` access in the EXPLAIN output. The positional row
// type carries these names for the WITH-ORDINALITY element/ordinal slots;
// an ordinal-addressed FieldValue
// (Java's `FieldValue.ofOrdinalNumber`) reads the slot by ordinal.
func OrdinalFieldName(ordinal int) string {
	return "_" + strconv.Itoa(ordinal)
}

// IsOrdinalFieldName reports whether name is a planner-internal
// ordinal-addressed field key (`_0`, `_1`, …) — OrdinalFieldName's inverse,
// digits-only (OrdinalFieldName never emits signs, so `_-1`/`_+0` are NOT
// ordinal keys). User columns cannot take this form (a parsed identifier's
// leading `_` is legal, but the positional-merge and Explode-ordinality
// producers are the only writers of these keys in a merged row).
func IsOrdinalFieldName(name string) bool {
	if len(name) < 2 || name[0] != '_' {
		return false
	}
	for i := 1; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// ExplodeOrdinalityResultType builds the result type of a WITH-ORDINALITY
// Explode: an anonymous 2-field record (element, INT NOT NULL ordinal).
// Mirrors Java's `ExplodeExpression.explodeResultType(elementType, true)`.
func ExplodeOrdinalityResultType(elementType Type) Type {
	return ExplodeOrdinalityResultTypeNamed(elementType, OrdinalFieldName(0), OrdinalFieldName(1))
}

// ExplodeOrdinalityResultTypeNamed is ExplodeOrdinalityResultType with its two
// slots named: a SQL `AS e AT o` unnest names them after its aliases, so the
// quantifier over the Explode flows exactly the row its references read.
func ExplodeOrdinalityResultTypeNamed(elementType Type, elementName, ordinalName string) Type {
	if elementType == nil {
		elementType = UnknownType
	}
	// Explode emits a present row for every array element. The collection may
	// be nullable/empty, but that controls whether any rows exist; it does not
	// make an emitted element/ordinal row null-supplying. Keeping the record
	// non-null also preserves AT's authored INT NOT NULL contract through exact
	// FieldValue result-type derivation.
	return NewRecordType("", false, []Field{
		{Name: elementName, FieldType: elementType, Ordinal: 0},
		{Name: ordinalName, FieldType: NotNullInt, Ordinal: 1},
	})
}
