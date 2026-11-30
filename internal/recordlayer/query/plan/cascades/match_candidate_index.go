// Portions derived from FoundationDB Record Layer (
// ValueIndexScanMatchCandidate.java, ValueIndexExpansionVisitor.java,
// OrderFunctionKeyExpression.java, TupleOrdering.java, and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"sync"

	"fdb.dev/internal/recordlayer/indexpredicate"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
)

// ValueIndexScanMatchCandidate represents a secondary index as a
// match candidate. Each index key column has a corresponding sargable
// alias; predicate matching binds comparisons to these aliases to
// determine which prefix of the index key can be used for a scan.
//
// Ports the consumed surface of Java's `ValueIndexScanMatchCandidate`:
// the candidate expression Traversal (built lazily), key-column names +
// sargable aliases, per-column function bridges (CARDINALITY), and
// duplicate-creation tracking. Java additionally materializes
// index-value Values and ordering alias lists on the candidate;
// Go derives ordering from the column list at match-adjustment time
// (matched_ordering_part.go) instead.
type ValueIndexScanMatchCandidate struct {
	indexName       string
	recordTypes     []string
	columnNames     []string
	pkColumnNames   []string
	sargableAliases []values.CorrelationIdentifier
	flowedType      values.Type
	unique          bool
	// keyComponentTypes is aligned with columnNames and comes from the
	// descriptor plus expanded key expression, not from query comparands.
	keyComponentTypes         []values.Type
	keyComponentTypesExplicit bool
	// primaryKeyComponentTypes is aligned with pkColumnNames and controls
	// whether the appended index-entry PK suffix is a sound ordering source.
	primaryKeyComponentTypes []values.Type

	// recordTypeRowTypes are the per-record-type row layouts the index serves,
	// one per entry of recordTypes — the descriptor-shaped positional types
	// covering-column resolution needs (RFC-197 item 1). flowedType is the
	// SINGLE-type answer and degrades to UnknownType for a multi-type index,
	// which has no one layout; this slice keeps each type's layout separately
	// so a covering push can still be proven per type. Empty when the def
	// supplies none, in which case flowedType is the only layout known.
	recordTypeRowTypes []values.Type

	// columnFunctions is parallel to columnNames: columnFunctions[i] names
	// the function wrapping the i-th key column's field, or "" if the column
	// is a plain field. The only non-empty entry today is
	// FunctionKindCardinality ("cardinality"), the bridge for a CARDINALITY()
	// index — the candidate's i-th column Value is then
	// CardinalityValue(FieldValue(col)) instead of a bare FieldValue. This is
	// the Go analog of Java's index match candidate carrying the column's
	// Value (CardinalityFunctionKeyExpression.toValue() on the candidate side),
	// so predicate and sort matching compare the SAME Value the query side
	// builds. When nil, every column is a plain field (the common case).
	columnFunctions []string

	// createsDuplicates is true when the index's root expression can
	// produce multiple entries per record (fan-out / repeated-field
	// indexes). Ports Java's index.getRootExpression().createsDuplicates().
	// When the optional signal is missing or stale, a structured FAN_OUT root
	// remains authoritative through CreatesDuplicates.
	// predicateProto is the stored sparse-index predicate
	// (RecordMetaDataProto.Index.predicate) when the index is filtered;
	// nil for a full index. See WithPredicateProto.
	predicateProto *metadatapb.Predicate

	// opaqueFilter records that this index filters records through a predicate
	// with no proto representation (Go's Index.SetPredicate closure). Sparseness
	// and its serialized form are different questions; this carries the FACT so
	// consumers stop inferring it from the representation. See WithOpaqueFilter.
	opaqueFilter bool

	createsDuplicates bool
	// createsDuplicatesKnown reports whether the fan-out status was supplied
	// by the IndexDef. When false (no signal), the DistinctRecords property
	// abstains (distinct=false) rather than assuming non-fan-out — otherwise a
	// fan-out index whose def omits the signal would over-report distinct and
	// let an enclosing DISTINCT be wrongly elided. Mirrors Java's
	// empty-match-candidate default in DistinctRecordsProperty.
	createsDuplicatesKnown bool

	// commonPrimaryKeyValues is the index's common primary key translated to
	// structure-encoding Values (RFC-189 B3), threaded from the IndexDef and
	// stamped onto the RecordQueryIndexPlan for PrimaryKeyProperty. Populated
	// regardless of fan-out (index entries always carry the PK); nil when the
	// def supplies no structural PK (the property then abstains).
	commonPrimaryKeyValues []values.Value

	// valueColumnNames are the covering-only columns of a KeyWithValue root —
	// the inner key's columns past the split point, stored in the FDB VALUE.
	// They are never sargable and never order the scan (the physical entry key
	// is key columns + primary key); their sole role is covering translation.
	// Java's candidate carries them as indexValueValues, populated by the
	// expansion's valueValues list (ValueIndexExpansionVisitor.java:109-121).
	// Nil for a non-covering root.
	valueColumnNames []string

	// rootKeyExpression is the record-layer key-expression AST when metadata
	// exposes it. Fan-out expansion needs the tree topology (Then/Nesting and
	// the exact FAN_OUT node); the historical flat columnNames slice cannot
	// distinguish a scalar field from a repeated field or preserve a shared
	// fan-out parent. It is always stored as a defensive clone.
	rootKeyExpression *metadatapb.KeyExpression

	columnsOnce sync.Once
	columns     *valueIndexExpansion
	expansion   *valueIndexExpansion

	// pkEntryOrdinals is IndexDefWithPrimaryKeyEntryOrdinals, aligned with
	// pkColumnNames; nil when the def does not state it.
	pkEntryOrdinals []int

	logicalRecordOnce sync.Once
	logicalRecord     *indexEntryToLogicalRecord
}

// indexEntryToLogicalRecord is ScanWithFetchMatchCandidate's
// IndexEntryToLogicalRecord: the reader that builds the queried record from an
// entry, and the record's fields it covers.
type indexEntryToLogicalRecord struct {
	reader        *values.RecordConstructorValue
	logicalFields []values.FieldValue
}

// WithRecordTypeRowTypes attaches the per-record-type row layouts to a freshly
// constructed candidate (RFC-197 item 1). Call before the translate function is
// built. A nil/empty slice leaves the candidate with flowedType as its only
// layout — the single-record-type case, and fail-closed for a multi-type index.
func (c *ValueIndexScanMatchCandidate) WithRecordTypeRowTypes(rowTypes []values.Type) *ValueIndexScanMatchCandidate {
	c.recordTypeRowTypes = append([]values.Type(nil), rowTypes...)
	return c
}

// WithKeyComponentTypes attaches authoritative physical index-key types to a
// freshly constructed candidate.
func (c *ValueIndexScanMatchCandidate) WithKeyComponentTypes(types []values.Type) *ValueIndexScanMatchCandidate {
	c.keyComponentTypes = normalizePhysicalKeyTypes(types, len(c.columnNames))
	c.keyComponentTypesExplicit = true
	return c
}

// GetKeyComponentTypes returns physical types aligned with index columns.
func (c *ValueIndexScanMatchCandidate) GetKeyComponentTypes() []values.Type {
	if !c.keyComponentTypesExplicit && c.rootKeyExpression != nil {
		c.indexColumns()
	}
	return append([]values.Type(nil), c.keyComponentTypes...)
}

// WithPrimaryKeyComponentTypes attaches authoritative physical types aligned
// with GetPKColumnNames to a freshly constructed candidate.
func (c *ValueIndexScanMatchCandidate) WithPrimaryKeyComponentTypes(types []values.Type) *ValueIndexScanMatchCandidate {
	c.primaryKeyComponentTypes = normalizePhysicalKeyTypes(types, len(c.pkColumnNames))
	return c
}

// WithPrimaryKeyEntryOrdinals attaches the entry KEY positions of the primary
// key columns to a freshly constructed candidate.
func (c *ValueIndexScanMatchCandidate) WithPrimaryKeyEntryOrdinals(ordinals []int) *ValueIndexScanMatchCandidate {
	if len(ordinals) == len(c.pkColumnNames) {
		c.pkEntryOrdinals = append([]int(nil), ordinals...)
	}
	return c
}

// GetPrimaryKeyComponentTypes returns types aligned with pkColumnNames.
func (c *ValueIndexScanMatchCandidate) GetPrimaryKeyComponentTypes() []values.Type {
	return append([]values.Type(nil), c.primaryKeyComponentTypes...)
}

// WithValueColumns attaches the covering-only (FDB VALUE part) column names of
// a KeyWithValue-rooted index to a freshly constructed candidate. Names are
// upper-cased for the SQL-convention case-insensitive covering match, exactly
// like columnNames. Nil/empty clears the value part.
func (c *ValueIndexScanMatchCandidate) WithValueColumns(names []string) *ValueIndexScanMatchCandidate {
	if len(names) == 0 {
		c.valueColumnNames = nil
		return c
	}
	upper := make([]string, len(names))
	for i, n := range names {
		upper[i] = unicode15.ToUpperString(n)
	}
	c.valueColumnNames = upper
	return c
}

// GetValueColumnNames returns the covering-only (FDB VALUE part) column names,
// or nil for a non-covering root.
func (c *ValueIndexScanMatchCandidate) GetValueColumnNames() []string {
	return c.valueColumnNames
}

// WithCommonPrimaryKey sets the index's structural common primary key on the
// (freshly constructed) candidate and returns it (RFC-189 B3).
func (c *ValueIndexScanMatchCandidate) WithCommonPrimaryKey(pk []values.Value) *ValueIndexScanMatchCandidate {
	c.commonPrimaryKeyValues = pk
	return c
}

// WithRootKeyExpression attaches a caller-owned copy of the record-layer key
// expression to a freshly constructed candidate. A nil root clears the
// optional structure. Call this before GetTraversal; traversal construction is
// deliberately stable under sync.Once.
func (c *ValueIndexScanMatchCandidate) WithRootKeyExpression(root *metadatapb.KeyExpression) *ValueIndexScanMatchCandidate {
	if root == nil {
		c.rootKeyExpression = nil
		if !c.keyComponentTypesExplicit {
			c.keyComponentTypes = physicalTypesFromFlatRow(c.flowedType, c.columnNames, c.columnFunctions)
		}
		return c
	}
	c.rootKeyExpression = proto.Clone(root).(*metadatapb.KeyExpression)
	if !c.keyComponentTypesExplicit {
		c.keyComponentTypes = normalizePhysicalKeyTypes(nil, len(c.columnNames))
	}
	return c
}

// WithPredicateProto marks the candidate as a SPARSE (filtered) index by
// attaching the stored index predicate (RecordMetaDataProto.Index.predicate).
// The expansion converts it into a candidate-side QueryPredicate
// (ValueIndexExpansionVisitor.java:138-162), so a query matches the candidate
// only when the matcher can account for the predicate — never as if the index
// held every record.
//
// This is where a predicate ENTERS the candidate machinery, and therefore where
// a predicate that provably filters NOTHING is resolved to no predicate at all.
// Sparseness is read back as `predicateProto != nil` in four separate places —
// the fan-out expansion arm, AbstractDataAccessRule's root-match restriction,
// candidatePreservesBaseRecordCardinality, and the flat expansion — and only
// the last converts the predicate before deciding. Classifying here is what
// keeps the other three from treating a COMPLETE index as filtered, which for
// the fan-out arm meant `WHERE TRUE` produced no candidate at all. Java gets
// the same effect structurally: the planner only ever sees an index predicate
// through IndexPredicate.toPredicate, whose folding constructors have already
// collapsed a tautology to the constant (IndexPredicate.java:344-345).
//
// Only a PROVED tautology is dropped; anything unprovable stays sparse.
func (c *ValueIndexScanMatchCandidate) WithPredicateProto(pred *metadatapb.Predicate) *ValueIndexScanMatchCandidate {
	if pred == nil {
		c.predicateProto = nil
		return c
	}
	normalized := indexpredicate.Normalize(pred)
	if indexpredicate.ConstantArmIsTrue(normalized) {
		c.predicateProto = nil
		return c
	}
	c.predicateProto = normalized
	return c
}

// WithOpaqueFilter marks the candidate as filtering records through a predicate
// that has NO proto representation, so nothing can be attached to the candidate
// graph and no matcher can account for it.
//
// It is deliberately a SEPARATE flag from predicateProto rather than a synthetic
// predicate. A synthesized stand-in would have to be some concrete proto, and
// every such proto is either provably tautological (which normalizes away, back
// to "complete") or claims a filter shape the index does not actually have,
// which the matcher would then try to compensate. The honest statement is "a
// filter exists and its content is unknowable", and that is a different fact
// from any predicate.
//
// The only sound reading of an unknowable filter is the pessimistic one, so this
// flag is one-way: it can be set, never cleared, and unlike WithPredicateProto
// there is no tautology escape — a Go closure cannot be proved to reject
// nothing.
func (c *ValueIndexScanMatchCandidate) WithOpaqueFilter() *ValueIndexScanMatchCandidate {
	c.opaqueFilter = true
	return c
}

// HasOpaqueFilter reports whether this candidate filters records through a
// predicate the planner cannot inspect. Such an index is never COMPLETE: it
// cannot stand in for the base table, and its UNIQUE declaration constrains only
// the records its filter admitted.
func (c *ValueIndexScanMatchCandidate) HasOpaqueFilter() bool {
	return c != nil && c.opaqueFilter
}

// GetPredicateProto returns a defensive copy of the sparse-index predicate, or
// nil for a full index.
func (c *ValueIndexScanMatchCandidate) GetPredicateProto() *metadatapb.Predicate {
	if c.predicateProto == nil {
		return nil
	}
	return proto.Clone(c.predicateProto).(*metadatapb.Predicate)
}

// GetRootKeyExpression returns a defensive copy of the record-layer
// key-expression AST, or nil when the candidate was built from flat metadata.
func (c *ValueIndexScanMatchCandidate) GetRootKeyExpression() *metadatapb.KeyExpression {
	if c.rootKeyExpression == nil {
		return nil
	}
	return proto.Clone(c.rootKeyExpression).(*metadatapb.KeyExpression)
}

// GetCommonPrimaryKeyValues returns the index's structural common primary key
// (RFC-189 B3), or nil when the def supplied none.
func (c *ValueIndexScanMatchCandidate) GetCommonPrimaryKeyValues() []values.Value {
	return c.commonPrimaryKeyValues
}

// NewValueIndexScanMatchCandidate constructs a match candidate for a
// secondary index. columnNames and sargableAliases must be parallel
// slices in index key column order (left-to-right): columnNames[i] is
// the field name for the i-th key column, sargableAliases[i] is the
// correlation identifier used for predicate binding. This compatibility
// constructor has no duplicate/cardinality metadata, so the candidate
// deliberately remains UNKNOWN and cannot plan until a root key expression
// with FAN_OUT structure is attached. Metadata-backed scalar callers should
// use NewValueIndexScanMatchCandidateWithFunctions with an explicit false
// createsDuplicatesSignal.
func NewValueIndexScanMatchCandidate(
	indexName string,
	recordTypes []string,
	columnNames []string,
	sargableAliases []values.CorrelationIdentifier,
	flowedType values.Type,
	unique bool,
	pkColumnNames []string,
) *ValueIndexScanMatchCandidate {
	return NewValueIndexScanMatchCandidateWithFunctions(
		indexName, recordTypes, columnNames, nil, sargableAliases,
		flowedType, unique, pkColumnNames, nil,
	)
}

// NewValueIndexScanMatchCandidateWithFunctions is NewValueIndexScanMatchCandidate
// plus a parallel columnFunctions slice (see the struct field). Pass nil
// columnFunctions for an all-plain-field index. A non-empty columnFunctions[i]
// (FunctionKindCardinality) makes the i-th column's match Value
// CardinalityValue(FieldValue(col)) so a CARDINALITY() predicate/sort binds.
func NewValueIndexScanMatchCandidateWithFunctions(
	indexName string,
	recordTypes []string,
	columnNames []string,
	columnFunctions []string,
	sargableAliases []values.CorrelationIdentifier,
	flowedType values.Type,
	unique bool,
	pkColumnNames []string,
	createsDuplicatesSignal *bool,
) *ValueIndexScanMatchCandidate {
	aliases := make([]values.CorrelationIdentifier, len(sargableAliases))
	copy(aliases, sargableAliases)
	types := make([]string, len(recordTypes))
	copy(types, recordTypes)
	cols := make([]string, len(columnNames))
	copy(cols, columnNames)
	pkCols := make([]string, len(pkColumnNames))
	copy(pkCols, pkColumnNames)
	var fns []string
	if columnFunctions != nil {
		fns = make([]string, len(columnFunctions))
		copy(fns, columnFunctions)
	}
	return &ValueIndexScanMatchCandidate{
		indexName:         indexName,
		recordTypes:       types,
		columnNames:       cols,
		columnFunctions:   fns,
		pkColumnNames:     pkCols,
		sargableAliases:   aliases,
		flowedType:        flowedType,
		unique:            unique,
		keyComponentTypes: physicalTypesFromFlatRow(flowedType, cols, fns),
		// A flat row type proves the carrier of a visible field, but it does
		// not prove that the field is the next physical PK coordinate. The PK
		// can contain an unrepresented RecordTypeKey, literal, version, nested,
		// or function component before it. Only the metadata adapter can prove
		// that topology, through WithPrimaryKeyComponentTypes.
		primaryKeyComponentTypes: normalizePhysicalKeyTypes(nil, len(pkCols)),
		createsDuplicates:        createsDuplicatesSignal != nil && *createsDuplicatesSignal,
		createsDuplicatesKnown:   createsDuplicatesSignal != nil,
	}
}

// CandidateName returns the index name.
func (c *ValueIndexScanMatchCandidate) CandidateName() string { return c.indexName }

// GetTraversal returns the Traversal of this candidate's expression
// tree, built lazily on first access by the key-expression expansion and stable
// once computed (sync.Once). Ports Java's
// ValueIndexScanMatchCandidate.getTraversal().
func (c *ValueIndexScanMatchCandidate) GetTraversal() *Traversal {
	if expansion := c.indexExpansion(); expansion != nil {
		return expansion.traversal
	}
	return nil
}

// GetColumnNames returns the ordered column-name list (one per index
// key column, parallel to GetSargableAliases).
func (c *ValueIndexScanMatchCandidate) GetColumnNames() []string { return c.columnNames }

// GetPKColumnNames returns the primary-key column names of the record
// type the index ranges over, in PK order. Consumers append the
// trimPrimaryKey'd remainder after the index key columns to model the
// FULL entry key (Java: ValueIndexExpansionVisitor.fullKey) — index
// entries are (index key, primary key), so the scan's sort order and
// its matched ordering parts extend into the PK suffix. The PK is NOT
// part of the sargable surface (see unmatchedFieldsForIndex in
// planning_cost_model.go): unlike Java, Go's candidate never folds the
// PK into sargableAliases, and that invariant must hold.
func (c *ValueIndexScanMatchCandidate) GetPKColumnNames() []string {
	if !c.canProduceScanPlan() {
		return nil
	}
	return c.pkColumnNames
}

// GetSargableAliases returns the ordered parameter list (one per
// index key column).
func (c *ValueIndexScanMatchCandidate) GetSargableAliases() []values.CorrelationIdentifier {
	return c.sargableAliases
}

// GetRecordTypes returns which record types this index covers.
func (c *ValueIndexScanMatchCandidate) GetRecordTypes() []string { return c.recordTypes }

// IsUnique reports whether the index enforces uniqueness.
func (c *ValueIndexScanMatchCandidate) IsUnique() bool { return c.unique }

// GetBaseType returns the base record type for this candidate.
// Implements ValueIndexLikeMatchCandidate.
func (c *ValueIndexScanMatchCandidate) GetBaseType() values.Type { return c.flowedType }

// GetColumnSize returns the number of key columns in the index.
// Implements ValueIndexLikeMatchCandidate.
func (c *ValueIndexScanMatchCandidate) GetColumnSize() int { return len(c.columnNames) }

// CreatesDuplicates reports whether the index may produce duplicate entries
// per record. A structured FAN_OUT root is authoritative even when an optional
// external signal is missing or incorrectly false. UNKNOWN is represented by
// the conservative true value because this bool-shaped compatibility contract
// has no abstain state; DistinctRecordsSignal retains the tri-state form.
// Implements ValueIndexLikeMatchCandidate.
func (c *ValueIndexScanMatchCandidate) CreatesDuplicates() bool {
	return keyExpressionContainsFanOut(c.rootKeyExpression) ||
		!c.createsDuplicatesKnown ||
		c.createsDuplicates
}

// DistinctRecordsSignal returns the fan-out signal for the DistinctRecords
// property. A structured FAN_OUT root establishes true even when the optional
// IndexDef signal is missing or stale. Without structural evidence, a missing
// signal remains nil (unknown, so the property safely abstains).
func (c *ValueIndexScanMatchCandidate) DistinctRecordsSignal() *bool {
	if keyExpressionContainsFanOut(c.rootKeyExpression) {
		v := true
		return &v
	}
	if !c.createsDuplicatesKnown {
		return nil
	}
	v := c.createsDuplicates
	return &v
}

// HasAndOrderedByRecordTypeKey reports whether the index key starts
// with the record type key. For standard value indexes this is false;
// only indexes explicitly prefixed by recordType() return true.
// Implements ValueIndexLikeMatchCandidate.
func (c *ValueIndexScanMatchCandidate) HasAndOrderedByRecordTypeKey() bool { return false }

// GetSargableAliasesRequiredForBinding returns the set of sargable
// aliases that must be bound for the candidate to be valid. For
// standard value indexes, no aliases are required (the default).
// Implements ValueIndexLikeMatchCandidate.
func (c *ValueIndexScanMatchCandidate) GetSargableAliasesRequiredForBinding() []values.CorrelationIdentifier {
	return nil
}

var (
	_ MatchCandidate        = (*ValueIndexScanMatchCandidate)(nil)
	_ OrderingPartsComputer = (*ValueIndexScanMatchCandidate)(nil)
)

// Interface compliance also checked in match_candidate_interfaces.go.
