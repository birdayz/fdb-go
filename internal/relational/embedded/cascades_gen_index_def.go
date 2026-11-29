// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/unicode15"

	"fdb.dev/internal/recordlayer/query/executor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
)

type metadataIndexDef struct {
	idx *recordlayer.Index
	md  *recordlayer.RecordMetaData
}

// recordTypes returns the metadata association when the index is registered.
// A Java-authored Index can also be supplied directly while its RecordMetaData
// contains exactly one record type (the deserialization/candidate-construction
// boundary exercised by RFC-202). In that unambiguous case the sole record
// type is the index's carrier; declining merely because the Go metadata map
// has not registered the detached Index would make a valid persisted covering
// index unreadable. Multi-type metadata still fails closed.
func (d *metadataIndexDef) recordTypes() []*recordlayer.RecordType {
	if d == nil || d.idx == nil || d.md == nil {
		return nil
	}
	if associated := d.md.RecordTypesForIndex(d.idx); len(associated) > 0 {
		return associated
	}
	all := d.md.RecordTypes()
	if len(all) != 1 {
		return nil
	}
	for _, recordType := range all {
		return []*recordlayer.RecordType{recordType}
	}
	return nil
}

func (d *metadataIndexDef) IndexName() string { return d.idx.Name }

// IndexColumnNames returns one name per physical key column. A nesting parent
// is a path segment, not a tuple component: recordlayer.KeyExpression.FieldNames
// intentionally includes that parent for metadata introspection, while
// Cascades' sargable alias list must stay parallel to ColumnSize. Walking the
// proto topology preserves Then order and drops nesting parents.
func (d *metadataIndexDef) IndexColumnNames() []string {
	if root := d.idx.RootExpression.ToKeyExpression(); root != nil {
		if names, ok := indexKeyColumnNames(root); ok &&
			len(names) == d.idx.RootExpression.ColumnSize() {
			return layoutNames(names)
		}
	}
	// The fallback must respect the covering split too: FieldNames delegates
	// through a KeyWithValue root into the FULL inner key, so an unguarded
	// fallback re-arms the wrong-column-set defect (RFC-202 D10(a)) for
	// exactly the roots the structured walk declined. ColumnSize() IS the
	// split point for a KeyWithValueExpression; nested leaves make the name
	// count exceed the column count, in which case truncation would be a
	// guess — return the untruncated list and let the candidate's
	// column check decline it (NewPlanContextFromIndexDefs refuses
	// nested-leaf roots outright before that).
	names := layoutNames(d.idx.RootExpression.FieldNames())
	if kwv, ok := d.idx.RootExpression.(*recordlayer.KeyWithValueExpression); ok {
		inner := kwv.InnerKey()
		if len(names) == inner.ColumnSize() && kwv.SplitPoint() <= len(names) {
			return names[:kwv.SplitPoint()]
		}
	}
	return names
}

// layoutNames maps metadata field names -- a key expression's, which carry the
// DESCRIPTOR's stored spelling (`c__1` for the column "c$1") -- to the names the
// planner's row layouts carry. values.FieldNameForProtoField decodes every
// descriptor name, and every name a candidate offers is resolved against such a
// layout, so it must be decoded by the same rule: Java's ScalarTranslationVisitor
// and KeyExpressionExpansionVisitor read ProtoUtils.toUserIdentifier(getFieldName())
// for the same reason. A spelling that is not escaped passes unchanged, and no
// case is folded. Key expressions stay stored; cascades re-encodes a name it
// spells back into one.
func layoutNames(stored []string) []string {
	if stored == nil {
		return nil
	}
	out := make([]string, len(stored))
	for i, name := range stored {
		out[i] = recordlayer.ToUserIdentifier(name)
	}
	return out
}

// IndexValueColumnNames returns the covering-only (FDB VALUE part) column
// names of a KeyWithValue root — inner columns past the split point — and nil
// for every other root. Implements cascades.IndexDefWithValueColumns: these
// columns are available to covering translation but are never sargable and
// never order the scan (the entry key ends at the split point + primary key).
// Java models the same split as the expansion's valueValues list
// (ValueIndexExpansionVisitor.java:109-121).
func (d *metadataIndexDef) IndexValueColumnNames() []string {
	kwv, ok := d.idx.RootExpression.(*recordlayer.KeyWithValueExpression)
	if !ok {
		return nil
	}
	root := d.idx.RootExpression.ToKeyExpression()
	if root == nil || root.KeyWithValue == nil {
		return nil
	}
	names, okNames := indexKeyColumnNames(root.KeyWithValue.GetInnerKey())
	if !okNames || kwv.SplitPoint() > len(names) {
		return nil
	}
	return layoutNames(names[kwv.SplitPoint():])
}

func (d *metadataIndexDef) IndexIsUnique() bool { return d.idx.IsUnique() }

// IndexPredicateProto exposes the sparse-index predicate to the candidate
// builder (cascades.IndexDefWithPredicate): the expansion attaches it to the
// candidate graph so a query never matches the filtered index as if it were
// full (ValueIndexExpansionVisitor.java:138-162). Nil for a full index.
//
// Handed over RAW: normalization and the tautology classification belong to the
// candidate boundary (ValueIndexScanMatchCandidate.WithPredicateProto), which
// every producer of a candidate goes through — this adapter is only one of
// them, and normalizing here would leave the direct WithPredicateProto callers
// classified differently.
func (d *metadataIndexDef) IndexPredicateProto() *metadatapb.Predicate {
	return d.idx.GetPredicateProto()
}

// IndexHasOpaqueFilter reports the case IndexPredicateProto structurally cannot:
// the index FILTERS, but through a Go closure with no serialized form, so there
// is no proto to hand over and nothing the matcher could account for.
//
// Both answers come from the same index and they disagree exactly here — proto
// nil, filter present. Sparseness is the FACT (HasFilteringPredicate, which the
// candidate loop above already consults for the aggregate/vector families);
// predicateProto is one REPRESENTATION of it. Reading the second as the first
// makes a closure-filtered index look complete, which is a wrong-rows failure:
// its UNIQUE declaration would license a DISTINCT elision covering records it
// never held, and a scan over it would stand in for a base table it does not
// cover.
func (d *metadataIndexDef) IndexHasOpaqueFilter() bool {
	return d.idx.HasFilteringPredicate() && d.idx.GetPredicateProto() == nil
}

// IndexKeyComponentTypes derives one authoritative physical tuple type per
// index-key component across every record type served by the index.
func (d *metadataIndexDef) IndexKeyComponentTypes() []values.Type {
	return physicalKeyComponentTypes(d.idx.RootExpression, d.recordTypes())
}

// IndexPrimaryKeyComponentTypes derives authoritative carriers aligned with
// IndexPrimaryKeyColumns. The index entry appends the trimmed PK after its own
// key; these types prevent raw FLOAT/DOUBLE NaN ordering from being advertised
// through that suffix.
func (d *metadataIndexDef) IndexPrimaryKeyComponentTypes() []values.Type {
	pkCols := d.IndexPrimaryKeyColumns()
	if len(pkCols) == 0 {
		return nil
	}
	unknown := unknownPhysicalTypes(len(pkCols))
	rts := d.recordTypes()
	if len(rts) == 0 {
		return unknown
	}
	leadingRecordTypeKey := false
	for _, rt := range rts {
		flatColumns, hasRecordTypeKey, ok := coveredPrimaryKeyColumns(rt)
		if !ok || len(flatColumns) != len(pkCols) {
			return unknown
		}
		if rt == rts[0] {
			leadingRecordTypeKey = hasRecordTypeKey
		} else if hasRecordTypeKey != leadingRecordTypeKey {
			return unknown
		}
		for i := range flatColumns {
			if !unicode15.EqualFold(flatColumns[i], pkCols[i]) {
				return unknown
			}
		}
	}
	// A leading RecordTypeKey is physically appended before the visible PK
	// fields. It is harmless for one type-specific index because it is constant
	// throughout that stream. In a shared index it partitions the stream by
	// type before the visible fields, so those fields are not globally ordered.
	if leadingRecordTypeKey && len(rts) != 1 {
		return unknown
	}
	// The planner trims the visible PK name list against visible index names.
	// Require that selection to match Index.TrimPrimaryKey's physical position
	// map exactly; otherwise an untrimmed hidden/function coordinate could be
	// skipped and a later field falsely advertised as ordered.
	positions := d.idx.PrimaryKeyComponentPositions()
	physicalOffset := 0
	if leadingRecordTypeKey {
		physicalOffset = 1
	}
	physicalSize := physicalOffset + len(pkCols)
	if positions != nil && len(positions) != physicalSize {
		return unknown
	}
	if positions != nil {
		indexSize := d.idx.RootExpression.ColumnSize()
		for _, position := range positions {
			if position >= indexSize {
				return unknown
			}
		}
	}
	actualSuffix := make([]string, 0, len(pkCols))
	for i, column := range pkCols {
		if positions == nil || positions[physicalOffset+i] < 0 {
			actualSuffix = append(actualSuffix, column)
		}
	}
	// THIS CROSS-CHECK NOW DECLINES A SHAPE IT USED TO ACCEPT. `actualSuffix` is
	// derived from the physical positions and `nameTrimmed` from the column
	// names; for a multi-type or universal index positions are always nil --
	// Java assigns them only to single-type indexes -- so `actualSuffix` is the
	// FULL primary key. WHEN THE INDEX KEY OVERLAPS THAT PRIMARY KEY,
	// `nameTrimmed` drops the shared columns, the two lengths disagree, and this
	// returns `unknown`. Without an overlap they agree and nothing changes; the
	// affected shape is the overlap case alone.
	//
	// The cost is not purely a lost optimization: `unknown` is `unknownPhysicalTypes`, i.e.
	// `values.UnknownType` per column, and `values.TypeTerminatesOrderingClaim`
	// answers FALSE for a type it cannot identify -- so a consumer that walks
	// these types to decide where an ordering claim ends (rowdiff/ordering.go)
	// does not stop at them. Returning `unknown` therefore widens a claim rather
	// than narrowing it, for a FLOAT or DOUBLE primary-key column that a known
	// type would have terminated on.
	//
	// That direction is the predicate's DOCUMENTED trade, not a defect
	// introduced here: it is deliberately positive ("prove it is a float")
	// because the alternative deletes sort elimination everywhere a layout is
	// absent, including where the column is provably an integer. What this
	// change does is route one more shape into that trade. Narrowing it means
	// teaching this function that the trim is name-based for these indexes,
	// which is a separate change with its own plan-shape review.
	nameTrimmed := plans.TrimmedPKSuffix(indexTrimmableKeyColumnNames(d.idx.RootExpression.ToKeyExpression()), pkCols)
	if len(actualSuffix) != len(nameTrimmed) {
		return unknown
	}
	for i := range actualSuffix {
		if !unicode15.EqualFold(actualSuffix[i], nameTrimmed[i]) {
			return unknown
		}
	}
	physicalTypes := physicalKeyComponentTypes(rts[0].PrimaryKey, rts)
	if len(physicalTypes) != physicalSize {
		return unknown
	}
	return append([]values.Type(nil), physicalTypes[physicalOffset:]...)
}

// IndexCreatesDuplicates reports whether the index's root key expression fans
// out (Java index.getRootExpression().createsDuplicates()) — satisfies
// cascades.IndexDefWithCreatesDuplicates so the DistinctRecordsProperty is
// correct for fan-out indexes (RFC-188 M4).
func (d *metadataIndexDef) IndexCreatesDuplicates() bool { return d.idx.CreatesDuplicates() }

// IndexRootKeyExpression exposes a caller-owned KeyExpression AST to the
// Cascades adapter. The candidate clones it again on attachment, so neither
// metadata nor a caller can mutate an already-built match candidate.
func (d *metadataIndexDef) IndexRootKeyExpression() *metadatapb.KeyExpression {
	root := d.idx.RootExpression.ToKeyExpression()
	if root == nil {
		return nil
	}
	return proto.Clone(root).(*metadatapb.KeyExpression)
}

// IndexColumnFunctions returns the per-column function tags parallel to
// IndexColumnNames: "" for a plain field, cascades.FunctionKindCardinality for
// a CARDINALITY()-keyed column. Returns nil when every column is a plain field
// (the common case, avoiding an allocation). This is the recordlayer→cascades
// half of the KeyExpression→Value bridge: it tells the match candidate which
// column's Value is CardinalityValue(FieldValue(col)) rather than a bare field,
// so a CARDINALITY() predicate/sort binds to the index (Java: the candidate
// carries CardinalityFunctionKeyExpression.toValue()).
func (d *metadataIndexDef) IndexColumnFunctions() []string {
	cols := indexColumnFunctionTags(d.idx.RootExpression)
	for _, fn := range cols {
		if fn != "" {
			return cols
		}
	}
	return nil
}

// IndexRowType flows the descriptor-shaped positional type for
// single-record-type indexes — the SAME layout the runtime rows carry
// (executor.PositionalTypeForDescriptor is the single authority), so
// plan-time ordinal baking (the intersection's comparison keys) matches
// the runtime slots by construction. Multi-type indexes flow Unknown:
// their rows have no single layout.
func (d *metadataIndexDef) IndexRowType() values.Type {
	rts := d.recordTypes()
	if len(rts) != 1 || rts[0].Descriptor == nil {
		return values.UnknownType
	}
	return executor.PositionalTypeForRecordLayout(rts[0].Descriptor, d.md.IsStoreRecordVersions())
}

// singleRecordTypeRowType is that derivation as a free function, so the
// aggregate-index candidate can carry the same layout without minting a second
// mapping from descriptor to declared type. There is exactly one such mapping
// in the engine (executor.PositionalTypeForDescriptor, which
// PositionalTypeForRecordLayout wraps, over values.FieldTypeForProtoField) and
// the ordering-claim predicate is only as trustworthy as that staying true.
func singleRecordTypeRowType(md *recordlayer.RecordMetaData, idx *recordlayer.Index) values.Type {
	rts := md.RecordTypesForIndex(idx)
	if len(rts) != 1 || rts[0].Descriptor == nil {
		return values.UnknownType
	}
	return executor.PositionalTypeForRecordLayout(rts[0].Descriptor, md.IsStoreRecordVersions())
}

// IndexRecordTypeRowTypes flows ONE descriptor-shaped positional type per
// record type the index serves — what covering-column resolution needs when
// IndexRowType has degraded to Unknown (RFC-197 item 1). Same single authority
// (executor.PositionalTypeForDescriptor), applied per type instead of only to
// the single-type case; a type without a descriptor contributes nothing.
func (d *metadataIndexDef) IndexRecordTypeRowTypes() []values.Type {
	rts := d.recordTypes()
	out := make([]values.Type, 0, len(rts))
	for _, rt := range rts {
		if rt.Descriptor == nil {
			continue
		}
		out = append(out, executor.PositionalTypeForRecordLayout(rt.Descriptor, d.md.IsStoreRecordVersions()))
	}
	return out
}

func (d *metadataIndexDef) IndexRecordTypes() []string {
	rts := d.recordTypes()
	names := make([]string, len(rts))
	for i, rt := range rts {
		names[i] = rt.Name
	}
	return names
}

func (d *metadataIndexDef) IndexPrimaryKeyColumns() []string {
	rts := d.recordTypes()
	// Coverage reconstructs visible fields from the tail of IndexEntry.PrimaryKey.
	// Expose names only for an exactly coordinate-aligned tail: flat scalar
	// fields, optionally preceded by the one RecordTypeKey coordinate that the
	// relational schema builder adds. FieldNames alone is not sufficient:
	// nested/function keys add logical names, while literal/version coordinates
	// add no name and can shift the tail heuristic onto the wrong value.
	pkCols, _, ok := commonCoveredPrimaryKeyColumns(rts)
	if !ok {
		return nil
	}
	return pkCols
}

// IndexPrimaryKeyEntryOrdinals is, per IndexPrimaryKeyColumns column, its KEY
// tuple position in an entry of this single-type index: past the index's own
// columns, counting only the primary-key components the index key does not
// already hold (Index.trimPrimaryKey), or -1 for one it does. Java's value
// expansion visitor reads the trimmed primary key from exactly these positions.
func (d *metadataIndexDef) IndexPrimaryKeyEntryOrdinals() []int {
	rts := d.recordTypes()
	if len(rts) != 1 || d.idx.RootExpression == nil {
		return nil
	}
	columns, leadingRecordTypeKey, ok := coveredPrimaryKeyColumns(rts[0])
	if !ok {
		return nil
	}
	components := len(columns)
	if leadingRecordTypeKey {
		components++
	}
	positions := d.idx.PrimaryKeyComponentPositions()
	if positions != nil && len(positions) != components {
		return nil
	}
	ordinals := make([]int, 0, len(columns))
	next := d.idx.RootExpression.ColumnSize()
	for j := 0; j < components; j++ {
		ordinal := -1
		if positions == nil || positions[j] < 0 {
			ordinal = next
			next++
		}
		if j == 0 && leadingRecordTypeKey {
			continue
		}
		ordinals = append(ordinals, ordinal)
	}
	return ordinals
}

// IndexCommonPrimaryKeyValues returns the index's common primary key translated
// to structure-encoding Values (RFC-189 B3) — for PrimaryKeyProperty. Only
// non-nil when EVERY record type the index covers has a STRUCTURALLY IDENTICAL
// primary key (translated equal); a multi-type index whose types' PKs differ, or
// any un-translatable PK (fan-out/version/function), yields nil so the property
// abstains (no DistinctUnion dedup). The translation encodes the record-type-key
// prefix, so two legs over different record types with the same PK STRUCTURE
// dedup on a key that includes the type discriminator — never dropping rows.
func (d *metadataIndexDef) IndexCommonPrimaryKeyValues() []values.Value {
	rts := d.recordTypes()
	// A multi-type index has no single flowed object type. Keep its raw key
	// expressions as metadata, but do not manufacture unresolved FieldValues;
	// the structural PK property conservatively abstains until a concrete
	// per-type alternative supplies one exact row layout.
	if len(rts) != 1 || rts[0].PrimaryKey == nil {
		return nil
	}
	return translatePrimaryKeyToValues(
		rts[0].PrimaryKey,
		recordlayer.ToUserIdentifier,
		d.IndexRowType(),
	)
}
