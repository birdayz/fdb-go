// Portions derived from FoundationDB Record Layer (
// MaterializedViewIndexGenerator.java, DdlVisitor.java,
// FieldValueTrieNode.java, LiteralValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package ddl holds the materialized-view index generator — the Go port of
// Java's MaterializedViewIndexGenerator (RFC-202). It is the single producer
// of index metadata from `CREATE INDEX … AS SELECT` (and, via the ON-source
// front end, `CREATE INDEX … ON t(cols)`) declarations: it consumes the
// logical plan the ordinary query front end built for the index's SELECT and
// emits the index's root key expression, type, and options.
//
// Java reference (tag 4.12.11.0):
// fdb-relational-core/.../recordlayer/query/ddl/MaterializedViewIndexGenerator.java
package ddl

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	querycore "fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// GeneratedIndex is the generator's output: everything the metadata builder
// needs to materialise the index. Mirrors the RecordLayerIndex.Builder state
// Java's generator fills in (name/table/type/unique are the caller's; the
// generator owns root expression, index type and options).
type GeneratedIndex struct {
	// TableName is the record type the index is over — Java's
	// getRecordTypeName() (MaterializedViewIndexGenerator.java:791-801).
	TableName string
	// Root is the index's root key expression.
	Root recordlayer.KeyExpression
	// IndexType is a recordlayer.IndexType* constant ("" never happens; the
	// value arm emits VALUE or VERSION, the aggregate arm its own type).
	IndexType string
	// Options carries generator-owned options (PERMUTED_SIZE for permuted
	// min/max). May be nil.
	Options map[string]string
	// Predicate is the sparse-index predicate proto for a WHERE-carrying
	// definition (getTopLevelPredicate → IndexPredicate.fromQueryPredicate,
	// MaterializedViewIndexGenerator.java:169-172). Nil for a full index.
	Predicate *metadatapb.Predicate
}

// Options carries the caller-side switches Java threads into
// MaterializedViewIndexGenerator.from (DdlVisitor.java:214-216).
type Options struct {
	// UseLegacyExtremumEver is Java's useLegacyBasedExtremumEver: `WITH
	// ATTRIBUTES LEGACY_EXTREMUM_EVER` selects the LONG-based extremum
	// maintainer (MIN_EVER_LONG / MAX_EVER_LONG) instead of the tuple-based
	// one (MaterializedViewIndexGenerator.java:449-465).
	UseLegacyExtremumEver bool
}

// Generate is the entry point: op is the logical plan of the index's SELECT
// as produced by the catalog-aware plan visitor (and its post-passes), md the
// metadata the SELECT was planned against.
//
// Ports MaterializedViewIndexGenerator.generate (Java 4.14.2.0,
// MaterializedViewIndexGenerator.java:95-117): the query is translated into
// the graph Go's query path plans (Java plans the index query into its
// RelationalExpression graph, DdlVisitor.java:266), the graph's top is checked
// as DdlVisitor.java:274 checks it, IndexSpec is collected over it with the
// quantifiers resolved by QuantifierValues, checked for validity, and turned
// into the key expression, the index type and options, and the predicate.
func Generate(op logical.LogicalOperator, md *recordlayer.RecordMetaData, opts Options) (*GeneratedIndex, error) {
	// The md == nil text fallback of the plan visitor produces a plan with no
	// resolved values; an index generated from it would come from unresolved
	// names. Assert loudly (RFC-202 D4).
	if md == nil {
		return nil, api.NewError(api.ErrCodeInternalError,
			"index generator invoked without metadata — the catalog-less plan fallback must be unreachable here")
	}
	ref, _, err := querycore.TranslateIndexDefinitionToCascades(op, md)
	if err != nil {
		return nil, err
	}
	if ref == nil {
		return nil, unsupported("Unsupported index definition, the query does not translate")
	}
	root, err := member(ref)
	if err != nil {
		return nil, err
	}
	qv := newQuantifierValues()
	c := &specCollector{qv: qv}
	rootScope := &scope{expr: root}

	// The root's result is the projection (a star projects the whole row).
	resultRow, err := qv.row(root, rootScope)
	if err != nil {
		return nil, err
	}
	result, err := qv.deconstruct(resultRow)
	if err != nil {
		return nil, err
	}
	if err := rejectSubquerySorts(root); err != nil {
		return nil, err
	}
	if err := checkTop(root); err != nil {
		return nil, err
	}

	spec, err := c.visit(root, rootScope)
	if err != nil {
		return nil, err
	}
	if spec.projection, err = c.projectionOf(result, spec.groupBy); err != nil {
		return nil, err
	}
	if err := c.checkValidity(spec); err != nil {
		return nil, err
	}

	// Every rendered field name comes from the scanned record type's
	// DESCRIPTOR, by accessor ordinal — the storage name Java's
	// ResolvedAccessor carries. spec.recordType is the stored record-type name
	// the translator's scan carries (RFC-238 §7c); a miss leaves res.root nil
	// and the index would be built from folded display names.
	res := storageNames{}
	if rt := md.GetRecordType(spec.recordType); rt != nil {
		res.root = rt.Descriptor
	}
	var gi *GeneratedIndex
	if aggregateOf(spec.projection) != nil {
		gi, err = generateAggregate(c, spec, opts, res)
	} else {
		gi, err = generateValue(c, spec, res)
	}
	if err != nil {
		return nil, err
	}
	// The predicate is serialized after the key expression is built, as the
	// target orders it (generate(), :101-104).
	if gi.Predicate, err = generatePredicate(spec, res); err != nil {
		return nil, err
	}
	return gi, nil
}

// topSort is the definition's own sort: the root, or the sort under the
// Select that drops an ORDER BY key the list does not project, so that shape is
// refused by checkTop rather than as a subquery's ORDER BY.
func topSort(root expressions.RelationalExpression) *expressions.LogicalSortExpression {
	if sort, ok := root.(*expressions.LogicalSortExpression); ok {
		return sort
	}
	if isBlockOverInput(root) {
		if producer, err := member(root.GetQuantifiers()[0].GetRangesOver()); err == nil {
			if sort, ok := producer.(*expressions.LogicalSortExpression); ok {
				return sort
			}
		}
	}
	return nil
}

// isBlockOverInput reports whether e is the definition's SELECT list as the
// translator states it: a Select carrying the projected row over the block's
// input, with no predicates of its own.
func isBlockOverInput(e expressions.RelationalExpression) bool {
	sel, ok := e.(*expressions.SelectExpression)
	return ok && len(sel.GetQuantifiers()) == 1 && len(sel.GetPredicates()) == 0 &&
		sel.GetQuantifiers()[0].Kind() == expressions.QuantifierForEach
}

// rejectSubquerySorts is the target's front-end refusal of an ORDER BY below
// the top level (QueryVisitor.java:948-949, ExpressionVisitor.java:205-206,
// !isTopLevel()), which runs while the definition is planned, before any check
// on the plan — in a derived table and in an EXISTS subquery alike. ORDER BY in
// a subquery is an approved Go extension for QUERIES (RFC-082); an index
// definition is not a query, so the extension does not reach it.
func rejectSubquerySorts(root expressions.RelationalExpression) error {
	top := topSort(root)
	var walk func(e expressions.RelationalExpression) error
	walk = func(e expressions.RelationalExpression) error {
		if sort, ok := e.(*expressions.LogicalSortExpression); ok && sort != top {
			return unsupported("order by is not supported in subquery")
		}
		for _, q := range e.GetQuantifiers() {
			producer, err := member(q.GetRangesOver())
			if err != nil {
				return err
			}
			if err := walk(producer); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

// checkTop is DdlVisitor.java:274's assertion, made before IndexSpec runs as
// the target makes it: the definition's top is the sort generateSelect states
// over its select. An ORDER BY key the SELECT list does not project puts one
// more select above that sort, which is the target's INVALID_COLUMN_REFERENCE.
func checkTop(root expressions.RelationalExpression) error {
	if _, ok := root.(*expressions.LogicalSortExpression); ok {
		return nil
	}
	return api.NewError(api.ErrCodeInvalidColumnReference,
		"Cannot create index and order by an expression that is not present in the projection list")
}

// storageNames resolves a resolved-accessor path step to the DESCRIPTOR's
// field name — the STORAGE name Java's ResolvedAccessor carries, so the
// generated key expression's field() names always match the descriptor. Go's
// semantic accessors present the FOLDED display name, which corrupts a
// quoted-DDL column ("col1" → COL1) if rendered into metadata. The accessor's
// ORDINAL indexes the declared column order, which IS descriptor field order.
type storageNames struct {
	root protoreflect.MessageDescriptor
}

// fieldName returns the storage name of path[depth], descending nested
// message descriptors along path[0:depth] — through a nullable array's wrapper
// message to its element, as the key expression is written over the logical
// type and wrapped afterwards (NullableArrayUtils.wrapArray). Falls back to
// the accessor's own (folded) name when the ordinal lies outside the
// descriptor — the __ROW_VERSION pseudo-slot sits one past the descriptor's
// fields and its name is identical in both namespaces.
func (s storageNames) fieldName(path []fieldAccessor, depth int) string {
	desc := s.root
	for i := 0; i < depth && desc != nil; i++ {
		if path[i].ordinal < 0 || path[i].ordinal >= desc.Fields().Len() {
			desc = nil
			break
		}
		desc = elementMessage(desc.Fields().Get(path[i].ordinal).Message())
	}
	if desc == nil || path[depth].ordinal < 0 || path[depth].ordinal >= desc.Fields().Len() {
		return path[depth].name
	}
	return string(desc.Fields().Get(path[depth].ordinal).Name())
}

// elementMessage is md itself, or the element message of a nullable array's
// wrapper (`message M { repeated E values = 1; }`, Java's
// NullableArrayTypeUtils).
func elementMessage(md protoreflect.MessageDescriptor) protoreflect.MessageDescriptor {
	if md == nil || md.Fields().Len() != 1 {
		return md
	}
	fd := md.Fields().Get(0)
	if fd.Cardinality() != protoreflect.Repeated || fd.IsMap() || string(fd.Name()) != "values" {
		return md
	}
	if inner := fd.Message(); inner != nil {
		return inner
	}
	return md
}

// reorderValues puts the ORDER BY values first, in ORDER BY order, then the
// remaining projection values in projection order (MaterializedViewIndex-
// Generator.reorderValues: `keyValues.contains(value)`, Java equality).
func reorderValues(qv *quantifierValues, vals, orderBy []values.Value) ([]values.Value, error) {
	if len(vals) < len(orderBy) {
		return nil, api.NewError(api.ErrCodeInternalError,
			"index generator: more ORDER BY values than projected values")
	}
	if len(orderBy) == 0 {
		return vals, nil
	}
	out := append(make([]values.Value, 0, len(vals)), orderBy...)
	for _, v := range vals {
		inOrderBy := false
		for _, ov := range orderBy {
			if qv.equalValues(ov, v) {
				inOrderBy = true
				break
			}
		}
		if !inOrderBy {
			out = append(out, v)
		}
	}
	return out, nil
}

// generateValue is the value/version arm (generate(), :108-110 with
// translateToKeyExpression and splitKeyFromValue): the ORDER BY columns lead
// the key, the rest of the projection follows as the index's value when there
// is an ORDER BY, and a version column makes it a VERSION index.
func generateValue(c *specCollector, spec *indexSpec, res storageNames) (*GeneratedIndex, error) {
	fieldValues := fieldValuesOf(spec.projection)
	var orderBy []values.Value
	var orderingFns map[values.Value]string
	if spec.orderBy != nil {
		orderBy, orderingFns = spec.orderBy.values, spec.orderBy.functions
	}
	reordered, err := reorderValues(c.qv, fieldValues, orderBy)
	if err != nil {
		return nil, err
	}
	expr, err := generateKeyExpression(reordered, orderingFns, res)
	if err != nil {
		return nil, err
	}
	// Split point: the ORDER BY length; no split without an ORDER BY (both
	// DDL forms keep emptyKeyAllowed false, the vector index being the only
	// caller that flips it).
	root := expr
	if len(orderBy) > 0 && len(orderBy) < len(fieldValues) {
		root = recordlayer.KeyWithValue(expr, len(orderBy))
	}
	indexType := recordlayer.IndexTypeValue
	for _, v := range fieldValues {
		if isVersionColumn(v) {
			indexType = recordlayer.IndexTypeVersion
		}
	}
	return &GeneratedIndex{TableName: spec.recordType, Root: root, IndexType: indexType}, nil
}

// generateKeyExpression is the expression builder
// (MaterializedViewIndexGenerator.java:497-524): a run of consecutive
// FieldValues is compressed into one trie (shared prefixes become one
// nesting), every other value becomes its own component, and the components
// are concatenated.
func generateKeyExpression(vals []values.Value, orderingFns map[values.Value]string, res storageNames) (recordlayer.KeyExpression, error) {
	if len(vals) == 0 {
		return recordlayer.EmptyKey(), nil
	}
	if len(vals) == 1 {
		return leafKeyExpression(vals[0], orderingFns, res)
	}
	var trieNodes []*fieldTrieNode
	var components []recordlayer.KeyExpression
	i := 0
	for i < len(vals) {
		_, isField := vals[i].(*pathColumn)
		if !isField {
			expr, err := leafKeyExpression(vals[i], orderingFns, res)
			if err != nil {
				return nil, err
			}
			components = append(components, expr)
			i++
			continue
		}
		node, next, err := computeTrieForValues(vals, i, res)
		if err != nil {
			return nil, err
		}
		if err := node.validateNoOverlaps(trieNodes); err != nil {
			return nil, err
		}
		trieNodes = append(trieNodes, node)
		expr, err := trieKeyExpression(node, orderingFns, res, nil)
		if err != nil {
			return nil, err
		}
		components = append(components, expr)
		i = next
	}
	if len(components) == 1 {
		return components[0], nil
	}
	return recordlayer.Concat(components...), nil
}
