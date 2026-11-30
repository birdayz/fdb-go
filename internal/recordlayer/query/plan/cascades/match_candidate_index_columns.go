// Portions derived from FoundationDB Record Layer (
// ValueIndexScanMatchCandidate.java, ValueIndexExpansionVisitor.java,
// OrderFunctionKeyExpression.java, TupleOrdering.java, and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// indexEntryToLogicalRecord is the candidate's logical record, or nil when an
// entry cannot be read into one.
func (c *ValueIndexScanMatchCandidate) indexEntryToLogicalRecord() *indexEntryToLogicalRecord {
	c.logicalRecordOnce.Do(func() { c.logicalRecord = c.computeIndexEntryToLogicalRecord() })
	return c.logicalRecord
}

// computeIndexEntryToLogicalRecord is
// ScanWithFetchMatchCandidate.computeIndexEntryToLogicalRecord over the entry's
// KEY (index columns, then the trimmed primary key) and VALUE columns. Java
// also refuses a builder missing a proto-required field or covering a repeated
// one; Go rows carry no required-ness, and no array is ever extracted.
func (c *ValueIndexScanMatchCandidate) computeIndexEntryToLogicalRecord() *indexEntryToLogicalRecord {
	expansion := c.indexExpansion()
	if expansion == nil || len(c.recordTypes) != 1 {
		return nil
	}
	baseType, ok := c.flowedType.(*values.RecordType)
	if !ok {
		return nil
	}
	alias := expansion.base.Correlation()
	covered := &values.IndexEntryRecordReader{}
	var logical []values.FieldValue
	add := func(v values.Value, source values.TupleSource, ordinal int) bool {
		field, reader, ok := values.ExtractFromIndexEntry(v, alias, source, []int{ordinal})
		if !ok {
			return true
		}
		if !covered.CoverField(field, reader) {
			return false
		}
		logical = append(logical, field)
		return true
	}
	for i, keyValue := range expansion.keyValues {
		if !add(keyValue, values.TupleSourceKey, i) {
			return nil
		}
	}
	for j, column := range c.pkColumnNames {
		if j >= len(c.pkEntryOrdinals) || c.pkEntryOrdinals[j] < 0 {
			continue
		}
		field, err := resolveKeyFieldPath(expansion.base, []string{column})
		if err != nil {
			return nil
		}
		if !add(field, values.TupleSourceKey, c.pkEntryOrdinals[j]) {
			return nil
		}
	}
	for i, valueValue := range expansion.valueValues {
		if !add(valueValue, values.TupleSourceValue, i) {
			return nil
		}
	}
	return &indexEntryToLogicalRecord{reader: covered.ToRecordValue(baseType), logicalFields: logical}
}

// ColumnValue returns the match Value for the i-th index key column over the
// given base (the QuantifiedObjectValue of the index's record source). For a
// plain field this is FieldValue(base, col); for a CARDINALITY()-keyed column
// it is CardinalityValue(FieldValue(base, col)). This is the single source of
// truth the predicate-placeholder expansion AND the ordered-index-scan sort
// matching both consult, so a CARDINALITY() query value binds to the index by
// Value-tree equality (Java: the match candidate carries the column's Value).
func (c *ValueIndexScanMatchCandidate) ColumnValue(i int, base values.Value) values.Value {
	described := c.indexColumns()
	if described == nil || i < 0 || i >= len(described.keyColumns) {
		return nil
	}
	column := described.keyColumns[i]
	if len(column.path) == 0 {
		return nil
	}
	if base == nil {
		layout := c.orderingKeyLayout()
		if layout == nil {
			return nil
		}
		var err error
		base, err = values.NewQuantifiedObjectValue(values.UniqueCorrelationIdentifier(), layout)
		if err != nil {
			return nil
		}
	}
	qov, ok := values.AsQuantifiedObjectValue(base)
	if !ok {
		return nil
	}
	fv := resolveUpperFieldPath(qov, layoutFieldPath(column.path))
	if fv == nil {
		return nil
	}
	if column.function != "" {
		if column.function == FunctionKindCardinality {
			return values.NewCardinalityValue(fv)
		}
		if dir, isOrder := OrderFunctionDirection(column.function); isOrder {
			// The column's stored bytes are the TupleOrdering encoding, so the
			// candidate-side Value is ToOrderedBytesValue(field, direction)
			// (OrderFunctionKeyExpression.toValue). A query comparison on the
			// BARE field does not structurally equal this Value, so it never
			// binds the placeholder — the order-wrapped column is not sargable
			// through the flat bridge, exactly Java's placeholder behaviour
			// absent a comparand-conversion simplification.
			return values.NewToOrderedBytesValue(fv, dir)
		}
	}
	return fv
}

// duplicateProducingColumns returns, per index key column, Java's
// normalizedKeyExpression.createsDuplicates(): whether the expansion registered
// it below a FAN_OUT. If metadata says the index duplicates but no expansion
// classifies its columns, every position is conservatively marked.
func (c *ValueIndexScanMatchCandidate) duplicateProducingColumns() []bool {
	result := make([]bool, len(c.columnNames))
	if described := c.indexColumns(); described != nil &&
		len(described.keyDuplicates) == len(result) {
		hasDuplicate := false
		for _, duplicate := range described.keyDuplicates {
			hasDuplicate = hasDuplicate || duplicate
		}
		if hasDuplicate || !c.createsDuplicates {
			return append(result[:0], described.keyDuplicates...)
		}
	}
	if c.CreatesDuplicates() {
		for i := range result {
			result[i] = true
		}
	}
	return result
}

// effectiveRootKeyExpression is the stored root, or the root the flat column
// metadata spells when the candidate carries none.
func (c *ValueIndexScanMatchCandidate) effectiveRootKeyExpression() *metadatapb.KeyExpression {
	if c.rootKeyExpression != nil {
		return c.rootKeyExpression
	}
	return flatColumnsRootKeyExpression(c.columnNames, c.columnFunctions)
}

// indexColumns is the candidate's admission: its key expression's columns, as
// the expansion visitor registers them, when the metadata names exactly those
// columns; nil when the index is not a candidate.
//
// Without FAN_OUT structure only an affirmative createsDuplicates=false signal
// admits the candidate: UNKNOWN metadata may hide a fan-out index, and a known
// duplicate-producing index without a FAN_OUT AST has no Explode with which to
// repair cardinality.
func (c *ValueIndexScanMatchCandidate) indexColumns() *valueIndexExpansion {
	if c == nil {
		return nil
	}
	c.columnsOnce.Do(func() {
		fanOut := keyExpressionContainsFanOut(c.rootKeyExpression)
		if !fanOut && (!c.createsDuplicatesKnown || c.createsDuplicates) {
			return
		}
		described, err := describeValueIndexRoot(c, c.effectiveRootKeyExpression())
		if err != nil || !c.columnsDescribe(described) {
			return
		}
		if fanOut {
			for _, function := range c.columnFunctions {
				if function != "" {
					return
				}
			}
		}
		// With a base type, the index is a candidate only if it expands: a
		// function key's Value depends on its arguments' types.
		if _, typed := candidateBaseType(c); typed {
			expansion, err := expandValueIndexRoot(c, c.effectiveRootKeyExpression(), c.predicateProto)
			if err != nil {
				return
			}
			c.expansion = expansion
			// Structural values resolve nested/exploded elements, unlike flat names.
			if !c.keyComponentTypesExplicit && c.rootKeyExpression != nil {
				for i, key := range expansion.keyValues {
					if key != nil {
						c.keyComponentTypes[i] = key.Type()
					}
				}
			}
		}
		c.columns = described
	})
	return c.columns
}

// indexExpansion is the candidate graph of an admitted candidate, or nil when
// it has none (no exact base type).
func (c *ValueIndexScanMatchCandidate) indexExpansion() *valueIndexExpansion {
	if c.indexColumns() == nil {
		return nil
	}
	return c.expansion
}

// columnsDescribe reports whether the flat column metadata names exactly the
// columns the expansion registered, so the name-keyed surfaces and the
// candidate graph speak of the same entry.
func (c *ValueIndexScanMatchCandidate) columnsDescribe(expansion *valueIndexExpansion) bool {
	if len(expansion.keyColumns) != len(c.columnNames) ||
		len(expansion.valueColumns) != len(c.valueColumnNames) {
		return false
	}
	for i, column := range expansion.keyColumns {
		function := ""
		if i < len(c.columnFunctions) {
			function = c.columnFunctions[i]
		}
		// The expansion registers the key expression's stored names; the
		// candidate holds layout names (layoutFieldPath).
		if !unicode15.EqualFold(protoname.ToUserIdentifier(column.name), c.columnNames[i]) || column.function != function {
			return false
		}
	}
	for i, column := range expansion.valueColumns {
		if column.function != "" || !unicode15.EqualFold(protoname.ToUserIdentifier(column.name), c.valueColumnNames[i]) {
			return false
		}
	}
	return true
}

// ComputeBoundParameterPrefixMap walks the sargable aliases in order
// and collects the longest prefix that satisfies index scan
// discipline:
//   - N equality-bound parameters (any number, including 0)
//   - followed by at most ONE inequality-bound parameter
//   - stops at the first unbound (empty) parameter or after the
//     first inequality
//
// Mirrors Java's default `MatchCandidate.computeBoundParameterPrefixMap`.
func (c *ValueIndexScanMatchCandidate) ComputeBoundParameterPrefixMap(
	bindings map[values.CorrelationIdentifier]*predicates.ComparisonRange,
) map[values.CorrelationIdentifier]*predicates.ComparisonRange {
	if !c.canProduceScanPlan() {
		return nil
	}
	prefix := make(map[values.CorrelationIdentifier]*predicates.ComparisonRange)
	for i, alias := range c.sargableAliases {
		cr, ok := bindings[alias]
		if !ok || cr == nil || cr.IsEmpty() {
			return prefix
		}
		// A shared index can report Unknown because its record types encode this
		// position with different tuple widths. Never guess from the RHS: leave
		// this and every following predicate as residual compensation.
		if !candidatePhysicalKeyTypeKnown(c.keyComponentTypes, i) {
			return prefix
		}
		if candidateRangeHasUnsupportedPhysicalStartsWith(cr, c.keyComponentTypes, i) {
			// PREFIX_STRING endpoints implement logical STARTS_WITH only for
			// an authoritative STRING key. Reconciliation will preserve this
			// comparison as a residual filter.
			return prefix
		}
		// A raw NaN endpoint is incomplete for ordered predicates: logical
		// comparison canonicalizes every payload, while FDB tuple order
		// preserves distinct NaN regions. Keep those as compensation. A NaN
		// EQUALITY binds as the terminal component: the executor reads both
		// NaN key blocks, every NaN the per-row `=` matches, and the
		// components after it stay residual (RFC-257 WS-E 5.3).
		if candidateRangeHasKnownConstantNaN(cr, c.keyComponentTypes, i) {
			if cr.GetRangeType() == predicates.ComparisonRangeEquality {
				prefix[alias] = cr
			}
			return prefix
		}
		switch cr.GetRangeType() {
		case predicates.ComparisonRangeEquality:
			prefix[alias] = cr
		case predicates.ComparisonRangeInequality:
			prefix[alias] = cr
			return prefix
		default:
			return prefix
		}
	}
	return prefix
}

// ToScanPlan converts the matched prefix into a physical plan. The
// plan is wrapped in a FetchFromPartialRecordPlan with a
// TranslateValueFunction that can translate FieldValues referencing
// covered index columns. This enables push-through rules (C-6) to
// push filters/maps below the fetch when they reference covered
// columns.
//
// Matches Java's ScanWithFetchMatchCandidate architecture where every
// index scan is wrapped in a Fetch that carries the translation
// function.
func (c *ValueIndexScanMatchCandidate) ToScanPlan(
	ctx PlanContext,
	prefixMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	reverse bool,
) plans.RecordQueryPlan {
	if !c.canProduceScanPlan() {
		return nil
	}
	comps := make([]*predicates.ComparisonRange, len(c.sargableAliases))
	for i, alias := range c.sargableAliases {
		if cr, ok := prefixMap[alias]; ok {
			comps[i] = cr
		} else {
			comps[i] = predicates.EmptyComparisonRange()
		}
	}
	indexPlan, err := plans.NewRecordQueryIndexPlan(
		c.indexName,
		comps,
		c.recordTypes,
		c.flowedType,
		reverse,
	)
	if err != nil {
		return nil
	}
	// ValueIndexScanMatchCandidate.java:241,268: both the bare and the covering
	// inner BY_VALUE scan carry the configured method.
	indexPlan = stampIndexMetadata(c, indexPlan).
		WithIndexFetchMethod(ctx.GetPlannerConfiguration().IndexFetchMethod)

	// ValueIndexScanMatchCandidate.toEquivalentPlan: a fetch over an entry read
	// into the logical record, or the bare index plan when it cannot be.
	logicalRecord := c.indexEntryToLogicalRecord()
	if logicalRecord == nil {
		return indexPlan
	}
	fetch, err := plans.NewRecordQueryFetchFromPartialRecordPlan(
		indexPlan.WithEntryReader(logicalRecord.reader),
		c.buildTranslateValueFunction(),
		c.flowedType,
		plans.FetchIndexRecordsPrimaryKey,
	)
	if err != nil {
		return nil
	}
	return fetch
}

// metadataSufficientForPlanning is the single admission authority for a value
// candidate's scan, coverage, ordering, and PK-suffix surfaces: the index's
// columns are the ones the metadata names (indexColumns).
func (c *ValueIndexScanMatchCandidate) metadataSufficientForPlanning() bool {
	return c.indexColumns() != nil
}

// canProduceScanPlan additionally proves that a structural fan-out root was
// successfully expanded, keeping the planning/coverage/ordering methods
// fail-closed for a fan-out candidate with no candidate graph.
func (c *ValueIndexScanMatchCandidate) canProduceScanPlan() bool {
	if !c.metadataSufficientForPlanning() {
		return false
	}
	// An index filtered by a Go closure holds entries only for the records the
	// closure admits, and no query can be proved to imply an opaque filter, so
	// a scan of it never answers for the base table: not as a full scan, a
	// range, an equality probe or an ordered read. A stored (proto) predicate
	// is different: the candidate graph carries it and the matcher compensates
	// for it.
	if c.opaqueFilter {
		return false
	}
	if keyExpressionContainsFanOut(c.rootKeyExpression) {
		return c.GetTraversal() != nil
	}
	return true
}

// plainFieldColumnsForShortcut returns the candidate key only when it is
// semantically a sequence of bare top-level scalar fields. A handful of
// direct rules predate traversal matching and compare column names; they must
// not mistake CARDINALITY(TAGS), ADDR.CITY, or another expression key for a
// plain TAGS/CITY index merely because the metadata leaf name is the same.
//
// With no root AST, an explicit createsDuplicates=false signal plus empty
// columnFunctions is the legacy caller's authority that the supplied columns
// are flat scalar fields. Production metadata supplies the root as well.
func (c *ValueIndexScanMatchCandidate) plainFieldColumnsForShortcut() ([]string, bool) {
	if !c.canProduceScanPlan() {
		return nil, false
	}
	for _, function := range c.columnFunctions {
		if function != "" {
			return nil, false
		}
	}
	if c.rootKeyExpression != nil {
		rootNames, ok := keyExpressionTopLevelScalarFieldNames(
			c.rootKeyExpression,
		)
		if !ok || len(rootNames) != len(c.columnNames) {
			return nil, false
		}
		for i, rootName := range rootNames {
			if !unicode15.EqualFold(protoname.ToUserIdentifier(rootName), c.columnNames[i]) {
				return nil, false
			}
		}
	}
	return c.columnNames, true
}

// PushValueThroughFetch attempts to translate a value from the
// full-record domain to the index-entry domain. Returns the
// translated value and true on success; nil and false otherwise.
// Implements ScanWithFetchMatchCandidate.
func (c *ValueIndexScanMatchCandidate) PushValueThroughFetch(
	value values.Value,
	sourceAlias values.CorrelationIdentifier,
	targetAlias values.CorrelationIdentifier,
) (values.Value, bool) {
	if !c.canProduceScanPlan() {
		return nil, false
	}
	fn := c.buildTranslateValueFunction()
	return fn(value, sourceAlias, targetAlias)
}

// buildTranslateValueFunction is the Fetch's pushValueThroughFetch
// (ScanWithFetchMatchCandidate.pushValueThroughFetch over the logical record's
// fields): a field of the source is pushed when the logical record covers its
// exact path, a value not of the source passes unchanged, anything else stays
// above the fetch.
func (c *ValueIndexScanMatchCandidate) buildTranslateValueFunction() plans.TranslateValueFunction {
	logicalRecord := c.indexEntryToLogicalRecord()
	if !c.canProduceScanPlan() || logicalRecord == nil {
		return func(values.Value, values.CorrelationIdentifier, values.CorrelationIdentifier) (values.Value, bool) {
			return nil, false
		}
	}
	covered := make(map[string]struct{}, len(logicalRecord.logicalFields))
	for _, field := range logicalRecord.logicalFields {
		covered[ordinalPathKey(field.Path().Ordinals())] = struct{}{}
	}
	rowType := c.flowedType
	domain := values.OrdinalDomainOfType(rowType)
	return func(value values.Value, sourceAlias, targetAlias values.CorrelationIdentifier) (values.Value, bool) {
		if field, isField := values.AsFieldValue(value); isField {
			root, isSource := values.AsQuantifiedObjectValue(field.ChildValue())
			if !isSource || root.Correlation() != sourceAlias {
				return nil, false
			}
			// The path's ordinals must index the candidate's own layout.
			if field.Path().RootDomain() != domain {
				return nil, false
			}
			ordinals := field.Path().Ordinals()
			if _, ok := covered[ordinalPathKey(ordinals)]; !ok {
				return nil, false
			}
			target, err := values.NewQuantifiedObjectValue(targetAlias, rowType)
			if err != nil {
				return nil, false
			}
			translated, err := values.ResolveFieldOrdinals(target, ordinals)
			if err != nil {
				return nil, false
			}
			return translated, true
		}
		if object, isObject := values.AsQuantifiedObjectValue(value); isObject {
			if object.Correlation() == sourceAlias {
				// A partial index row cannot satisfy a whole-object read.
				return nil, false
			}
			return value, true
		}
		switch value.(type) {
		case *values.ConstantValue, *values.ConstantObjectValue:
			return value, true
		default:
			return nil, false
		}
	}
}
