// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"sort"
	"sync"

	"fdb.dev/pkg/recordlayer/vectorindex"

	"fdb.dev/internal/recordlayer/query/executor"
	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/recordlayer"
)

// buildCascadesPlanContext builds the plan context for one planning run. cfg
// carries the option-driven PlannerConfiguration (see plannerOptions); pass
// cascades.DefaultPlannerConfiguration() where no options apply. It is a
// parameter rather than a constant read inside the context so that
// PLAN_RIGHT_DEEP reaches PartitionSelectRule, which consults the
// configuration through PlanContext and has no other route to it.
//
// A nil md still yields a metadataPlanContext (every accessor handles nil
// md): an EmptyPlanContext would silently discard cfg.
func buildCascadesPlanContext(
	md *recordlayer.RecordMetaData,
	cfg cascades.PlannerConfiguration,
) cascades.PlanContext {
	return &metadataPlanContext{md: md, cfg: cfg}
}

type metadataPlanContext struct {
	md  *recordlayer.RecordMetaData
	cfg cascades.PlannerConfiguration
	// The readable-index view lives on cfg (cascades.PlannerConfiguration).
	// Its zero value is UNRESTRICTED, which is what offline and unit planning
	// get; live SQL planning resolves it from the store's index states before
	// the plan-cache key is built, so a non-readable index never reaches
	// buildMatchCandidates.
	candidatesOnce sync.Once
	candidates     []cascades.MatchCandidate
}

func (c *metadataPlanContext) GetPlannerConfiguration() cascades.PlannerConfiguration {
	return c.cfg
}

// GetMatchCandidates returns stable candidate identities for the lifetime of
// the plan context. Partial matches are keyed by MatchCandidate identity on
// memo References; rebuilding pointer-backed candidates on every call makes a
// leaf match invisible to the parent MatchIntermediateRule. That used to be
// masked by direct index rules, but Java-shaped fanout matching necessarily
// climbs several candidate graph levels and therefore requires one identity.
func (c *metadataPlanContext) GetMatchCandidates() []cascades.MatchCandidate {
	c.candidatesOnce.Do(func() {
		c.candidates = c.buildMatchCandidates()
	})
	return append([]cascades.MatchCandidate(nil), c.candidates...)
}

func (c *metadataPlanContext) buildMatchCandidates() []cascades.MatchCandidate {
	if c.md == nil {
		return nil
	}

	candidates := c.primaryScanCandidates()

	// Register secondary index candidates. Iterate in a deterministic
	// (name-sorted) order: GetAllIndexes returns a Go map, and ranging it directly
	// made the match-candidate order — and thus equal-cost tie resolution — depend
	// on Go's randomised map iteration, producing 2-3 distinct plans for one query
	// (RFC-164 NONDETERMINISM / see RFC-167). Java keeps indexes in a stable order; sorting by
	// index name restores that. (The partialMatchMap insertion-order fix in
	// reference.go is downstream of this; both are needed.)
	allIndexes := c.md.GetAllIndexes()
	indexNames := make([]string, 0, len(allIndexes))
	for name := range allIndexes {
		indexNames = append(indexNames, name)
	}
	sort.Strings(indexNames)
	defs := make([]cascades.IndexDef, 0, len(allIndexes))
	for _, name := range indexNames {
		cand, def := c.indexCandidate(allIndexes[name])
		if cand != nil {
			candidates = append(candidates, cand)
		}
		if def != nil {
			defs = append(defs, def)
		}
	}
	if len(defs) > 0 {
		ctx := cascades.NewPlanContextFromIndexDefs(defs)
		candidates = append(candidates, ctx.GetMatchCandidates()...)
	}

	return candidates
}

// primaryScanCandidates registers a PrimaryScanMatchCandidate for each record
// type's PK, in name order.
func (c *metadataPlanContext) primaryScanCandidates() []cascades.MatchCandidate {
	var candidates []cascades.MatchCandidate

	// Register PrimaryScanMatchCandidates for each record type's PK.
	// Mirrors Java's RecordStoreScope which creates a PrimaryScanMatchCandidate
	// from the common primary key.
	// Deterministic (name-sorted) iteration: RecordTypes() is a Go map; ranging it
	// directly left both the availableRecordTypes list handed to every primary-scan
	// candidate AND the candidate order dependent on Go's randomised map order — the
	// same nondeterminism class as the index map below (RFC-164 NONDETERMINISM / see
	// RFC-167). Moot for single-table queries; this hardens the multi-table path.
	allTypes := c.md.RecordTypes()
	allTypeNames := make([]string, 0, len(allTypes))
	for name := range allTypes {
		allTypeNames = append(allTypeNames, name)
	}
	sort.Strings(allTypeNames)
	for _, name := range allTypeNames {
		rt := allTypes[name]
		if rt.PrimaryKey == nil {
			continue
		}
		pkCols, keyTypes := primaryCandidateKeyComponents(rt)
		if len(pkCols) == 0 {
			continue
		}
		// Layout names, as the index candidates take them (layoutNames): decoded,
		// never folded -- a quoted lowercase key column is named "id", and folding
		// it matches no field.
		aliases := make([]values.CorrelationIdentifier, len(pkCols))
		for i := range pkCols {
			aliases[i] = values.UniqueCorrelationIdentifier()
		}
		// Flow the descriptor-shaped positional type, like the index
		// candidates: a layout-less leg disqualifies itself from plans
		// that bind comparison keys at plan time (the pk-merge
		// intersection), and the primary scan serves exactly one type.
		flowed := values.Type(values.UnknownType)
		if rt.Descriptor != nil {
			// Metadata-aware layout: version-storing stores extend every row
			// with the trailing __ROW_VERSION pseudo-slot (Java's
			// RecordMetaData.getPlannerType, RecordMetaData.java:732-739).
			flowed = executor.PositionalTypeForRecordLayout(rt.Descriptor, c.md.IsStoreRecordVersions())
		}
		// rt.Name is the STORED protobuf name, and that is correct here: it is
		// what Java's PrimaryScanMatchCandidate carries, it is injective by
		// construction, and it flows into physical plans and the continuation
		// salt. The query's FullUnorderedScanExpression carries the same stored
		// name (cascadesTranslator.storageName, RFC-238 §7c), and
		// FullUnorderedScanExpression.EqualsWithoutChildren compares the two
		// lists as strings.
		primaryCandidate := cascades.NewPrimaryScanMatchCandidate(
			nil,
			aliases,
			allTypeNames,
			[]string{rt.Name},
			pkCols,
			rt.PrimaryKeyHasRecordTypePrefix(),
			flowed,
		)
		primaryCandidate.WithKeyComponentTypes(keyTypes)
		if rt.PrimaryKey != nil && rt.Descriptor != nil {
			primaryCandidate.WithCommonPrimaryKey(translatePrimaryKeyToValues(rt.PrimaryKey, recordlayer.ToUserIdentifier, flowed))
		}
		candidates = append(candidates, primaryCandidate)
	}
	return candidates
}

// indexCandidate classifies one index: a dedicated match candidate, a value-scan
// definition to be expanded with the others, or neither (both nil).
func (c *metadataPlanContext) indexCandidate(idx *recordlayer.Index) (cascades.MatchCandidate, cascades.IndexDef) {
	if idx.RootExpression == nil {
		return nil, nil
	}
	// An index the store cannot READ must not become a match candidate.
	// This is Java's MetaDataPlanContext.forRootReference filter
	// (MetaDataPlanContext.java:194-199,
	// `indexList.removeIf(index -> !allowedIndexes.contains(index.getName()))`),
	// applied at the same place: on the index list, BEFORE any candidate is
	// created, so no downstream rule has to remember to ask.
	//
	// Without it a WRITE_ONLY or DISABLED index is planned into a scan that
	// then fails at execution with IndexNotReadableError — a query that
	// errors where a correct, slower plan was available. Java has never had
	// that hole; Go's PlannerConfiguration simply carried no readable-index
	// view until now (planner_options.go recorded the gap).
	if !c.cfg.ReadableIndexes.Allows(idx.Name) {
		return nil, nil
	}
	// Sparseness is asked here too, ahead of the candidate boundary, and it
	// must be the SAME question that boundary answers: an index whose stored
	// predicate provably rejects nothing holds an entry for every record, so
	// its aggregates cover the whole table and the family suppression below
	// has nothing to protect against.
	//
	// Ask recordlayer.Index rather than reading the predicate proto here.
	// The two agree today on everything this path can see, and the reason is
	// worth stating because it is the only thing making them agree: an index
	// can carry a predicate as a serialized proto OR as a programmatic Go
	// closure, but SetPredicateProto publishes BOTH representations at once
	// (index.go), so metadata loaded from a store never presents a
	// closure-only predicate. Deriving sparseness from the proto alone was
	// therefore correct by a property of the loader, not by anything stated
	// here.
	//
	// It is not a property worth depending on. A closure-only predicate is
	// assignable through the record-layer Go API, and reading such an index
	// as DENSE would hand it an aggregate candidate that ignores the filter
	// — an aggregate over the rows the index happens to contain, reported as
	// the aggregate over the group. That is a wrong answer, not a missed
	// optimization, and it is one field assignment away. HasFilteringPredicate
	// covers both representations and treats a proved tautology as
	// non-filtering; a closure is opaque and cannot be proved tautological,
	// so it fails closed.
	sparse := idx.HasFilteringPredicate()
	if idx.Type == recordlayer.IndexTypeText {
		return c.textIndexCandidate(idx, sparse), nil
	}
	if !sparse {
		// A SPARSE aggregate/vector index must not become a candidate that
		// ignores its predicate: the maintained aggregates cover only the
		// predicate-matching records, so serving a whole-table aggregate
		// from them returns wrong values. The aggregate/vector candidate
		// builders carry no predicate arm yet, so a sparse index of those
		// families gets NO candidate and the query falls back to the
		// base-scan aggregate — correct, if slower. The value-index path
		// below DOES thread the predicate (IndexDefWithPredicate), where
		// the expansion attaches it to the candidate graph
		// (ValueIndexExpansionVisitor.java:138-162).
		if aggCand := tryAggregateIndexCandidate(idx, c.md); aggCand != nil {
			// Unlike Java, this aggregate-first path omits PermutedMinMax BY_VALUE.
			return aggCand, nil
		}
		if vecCand := tryVectorIndexCandidate(idx, c.md); vecCand != nil {
			return vecCand, nil
		}
	} else if idx.GetPredicateProto().GetRowNumberWindowPredicate() != nil {
		// A sliding-window vector index answers K-NN over the base table from
		// its window: Java plans it with the window as TRUE
		// (RowNumberWindowPredicate.toPredicate), which is the index's intent
		// (sliding-window-semantic-search.yamsql). Only the vector candidate
		// takes it; a value scan would read a top-N index as the table.
		if vecCand := tryVectorIndexCandidate(idx, c.md); vecCand != nil {
			return vecCand, nil
		}
	}
	// Java-compatible VALUE-layout eligibility; custom and atomic types fail closed.
	if !recordlayer.IsValueScanCandidateIndexType(idx.Type) {
		return nil, nil
	}
	if sparse && idx.Type != recordlayer.IndexTypeValue && idx.Type != recordlayer.IndexTypeVersion {
		// A sparse non-value index (e.g. a filtered PERMUTED_MIN/MAX)
		// must not degrade into a value-scan candidate either — no
		// candidate at all is the safe failure mode.
		return nil, nil
	}
	return nil, &metadataIndexDef{idx: idx, md: c.md}
}

// textIndexCandidate builds the text-index match candidate for a dense,
// directly-keyed text index, or nil.
func (c *metadataPlanContext) textIndexCandidate(idx *recordlayer.Index, sparse bool) cascades.MatchCandidate {
	if layout, err := recordlayer.DescribeTextIndex(idx); !sparse && err == nil && !layout.TokenizedPrimaryKey {
		columns, direct := textIndexScalarColumns(idx.RootExpression.ToKeyExpression())
		if !direct {
			return nil
		}
		def := &metadataIndexDef{idx: idx, md: c.md}
		return &cascades.TextIndexMatchCandidate{Name: idx.Name, Columns: columns, RecordTypes: def.IndexRecordTypes(), GroupingCount: layout.TextPosition, TokenizerName: layout.Tokenizer.Name(), TokenizerVersion: layout.TokenizerVersion, TokenizerMaxVersion: layout.Tokenizer.MaxVersion(), OmitPositions: idx.GetBooleanOption(recordlayer.IndexOptionTextOmitPositions, false), CreatesDuplicates: idx.RootExpressionCreatesDuplicates(), RowType: def.IndexRowType(), KeyTypes: def.IndexKeyComponentTypes()}
	}
	return nil
}

// GetCommonPrimaryKeyValues is the record type's primary key translated as an
// index over the type translates it (IndexCommonPrimaryKeyValues), over the
// same row layout, so scan and index plans report one primary-key property.
func (c *metadataPlanContext) GetCommonPrimaryKeyValues(recordType string) []values.Value {
	if c.md == nil {
		return nil
	}
	rt := c.md.GetRecordType(recordType)
	if rt == nil || rt.PrimaryKey == nil || rt.Descriptor == nil {
		return nil
	}
	return translatePrimaryKeyToValues(rt.PrimaryKey, recordlayer.ToUserIdentifier,
		executor.PositionalTypeForRecordLayout(rt.Descriptor, c.md.IsStoreRecordVersions()))
}

func (c *metadataPlanContext) GetPrimaryKeyColumns(recordType string) []string {
	if c.md == nil {
		return nil
	}
	rt := c.md.GetRecordType(recordType)
	columns, _, ok := coveredPrimaryKeyColumns(rt)
	if !ok {
		return nil
	}
	return columns
}

// tryAggregateIndexCandidate checks if the index is an aggregate type
// (SUM, COUNT, MIN, MAX) and returns an AggregateIndexMatchCandidate,
// or nil if the index is not an aggregate type.
func tryAggregateIndexCandidate(idx *recordlayer.Index, md *recordlayer.RecordMetaData) *cascades.AggregateIndexMatchCandidate {
	aggFunc, ok := aggregateFuncForIndex(idx)
	if !ok {
		return nil
	}

	gke, ok := idx.RootExpression.(*recordlayer.GroupingKeyExpression)
	if !ok {
		return nil
	}

	groupingCount := gke.GetGroupingCount()
	groupedCount := gke.GetGroupedCount()
	groupPaths, groupedPaths, ok := describeAggregateIndexPaths(gke, groupingCount, groupedCount)
	if !ok {
		return nil
	}

	// An ungrouped index is one group, the whole table, and serves the
	// ungrouped aggregate as Java's does (aggregate-empty-table.yamsql plans
	// `select sum(col1) from T2` as `AISCAN(T2_I5 <,> BY_GROUP ...)`). The rule
	// extends it to a NULL row when the index holds no entry (Java's ON EMPTY
	// NULL); a table whose rows were all deleted reads the stored 0, as in Java.
	permutedSize, ok := aggregatePermutedSize(idx, groupingCount)
	if !ok {
		return nil
	}

	// VERBATIM: these names arrive from the index's key expression, which
	// carries the DESCRIPTOR's spelling, and they are looked up EXACTLY
	// downstream. Folding them here is a silent decline, not an error — an
	// aggregate index declared `AS SELECT SUM("Amount") FROM sales GROUP BY
	// "Region"` was never chosen, because the query row declares `Region` and
	// this offered `REGION`. Right rows, full scan plus an in-memory sort,
	// nothing red.
	//
	// Name the exact consumer, because the obvious candidate is the wrong one:
	// it is NOT AccessorNamePathMatchesNames (values/accessor_name_path.go),
	// which folds the candidate and therefore matched fine. It is
	// rule_aggregate_data_access.go's LookupFieldUnique on the aggregate
	// operand, which bottoms out in RecordType.fieldNameScan's `f.Name == name`
	// (values/type_record.go) — a byte comparison with no fold anywhere near it.
	groupCols := make([]string, groupingCount)
	for i, path := range groupPaths {
		groupCols[i] = path[len(path)-1]
	}
	var aggColumn string
	var aggPath []string
	if groupedCount > 0 {
		aggPath = groupedPaths[0]
		aggColumn = aggPath[len(aggPath)-1]
	}

	rts := md.RecordTypesForIndex(idx)
	rtNames := make([]string, len(rts))
	for i, rt := range rts {
		rtNames[i] = rt.Name
	}

	allTypes := physicalKeyComponentTypes(gke, rts)
	groupTypes := alignPhysicalTypes(allTypes, groupingCount)

	if aggFunc == expressions.AggBitmapConstructAgg {
		return bitmapAggregateCandidate(idx, md, rtNames, groupCols, groupPaths, groupTypes, aggColumn, aggPath, groupedCount)
	}

	return cascades.NewAggregateIndexMatchCandidate(
		idx.Name,
		rtNames,
		groupCols,
		aggFunc,
		aggColumn,
		// The declared layout the grouping-column NAMES resolve against. Without
		// it the plan over this index advertises group order for every column
		// type, including a DOUBLE whose key order is not its value order.
		singleRecordTypeRowType(md, idx),
		groupTypes,
		groupingCount-permutedSize,
	).WithColumnPaths(groupPaths, aggPath).
		WithPermutedOrdering(idx.Type == recordlayer.IndexTypePermutedMax || idx.Type == recordlayer.IndexTypePermutedMin)
}

// aggregateFuncForIndex maps an aggregate index type to the aggregate function
// its candidate serves; ok is false for any other index type.
func aggregateFuncForIndex(idx *recordlayer.Index) (expressions.AggregateFunction, bool) {
	var aggFunc expressions.AggregateFunction
	// The deprecated bare "max_ever"/"min_ever" types are maintained as _LONG
	// (CanonicalType) but are no candidate: Java's aggregate map holds only the
	// suffixed types (AggregateIndexExpansionVisitor.supportsAggregateIndexType).
	if idx.Type == recordlayer.IndexTypeMaxEver || idx.Type == recordlayer.IndexTypeMinEver {
		return aggFunc, false
	}
	switch idx.CanonicalType() {
	case recordlayer.IndexTypeBitmapValue:
		aggFunc = expressions.AggBitmapConstructAgg
	case recordlayer.IndexTypeSum:
		aggFunc = expressions.AggSum
	case recordlayer.IndexTypeCount, recordlayer.IndexTypeCountNotNull:
		aggFunc = expressions.AggCount
	case recordlayer.IndexTypePermutedMax:
		// Plain SQL MAX(col) resolves to a PERMUTED_MAX index (Java's
		// NumericAggregationValue.Max.getIndexTypeName()), which tracks the true
		// current maximum under deletes/updates. A plain MAX/MIN never reaches a
		// monotone _EVER index, which would answer stale extrema: those carry
		// their own aggregates below, which a MIN/MAX does not equal.
		aggFunc = expressions.AggMax
	case recordlayer.IndexTypePermutedMin:
		aggFunc = expressions.AggMin
	case recordlayer.IndexTypeMaxEverLong, recordlayer.IndexTypeMaxEverTuple:
		// max_ever(col) / min_ever(col), the index-only aggregates Java's
		// AggregateIndexExpansionVisitor maps these types to
		// (IndexOnlyAggregateValue.MaxEverFn / MinEverFn,
		// AggregateIndexExpansionVisitor.java:369-380).
		aggFunc = expressions.AggMaxEver
	case recordlayer.IndexTypeMinEverLong, recordlayer.IndexTypeMinEverTuple:
		aggFunc = expressions.AggMinEver
	default:
		return aggFunc, false
	}
	return aggFunc, true
}

// describeAggregateIndexPaths returns the grouping and grouped column paths of
// an aggregate index key, decoded to layout names; ok is false when the key
// is not one the candidate can serve.
func describeAggregateIndexPaths(gke *recordlayer.GroupingKeyExpression, groupingCount, groupedCount int) ([][]string, [][]string, bool) {
	// The candidate identifies each column by the full field path it reads,
	// the FieldValue the expansion visitor builds for it. A key the visitor
	// would expand into any other Value (a function, a version, a fan-out)
	// declines: MAX(add(v, 1)) must not match MAX(v). More than one grouped
	// column is Java's UnsupportedOperationException (constructGroupBy).
	groupPaths, groupedPaths, err := cascades.DescribeAggregateIndexKey(
		gke.ToKeyExpression().GetGrouping().GetWholeKey(), groupingCount)
	if err != nil || len(groupPaths) != groupingCount || len(groupedPaths) != groupedCount || groupedCount > 1 {
		return nil, nil, false
	}
	// The described paths are stored; the candidate resolves them against the
	// row layout, so they are decoded segment by segment (layoutNames).
	for i, path := range groupPaths {
		groupPaths[i] = layoutNames(path)
	}
	for i, path := range groupedPaths {
		groupedPaths[i] = layoutNames(path)
	}
	return groupPaths, groupedPaths, true
}

// aggregatePermutedSize reads a permuted min/max index's permuted-size option;
// ok is false when the option is out of range.
func aggregatePermutedSize(idx *recordlayer.Index, groupingCount int) (int, bool) {
	permutedSize := 0
	if idx.Type == recordlayer.IndexTypePermutedMax || idx.Type == recordlayer.IndexTypePermutedMin {
		// Absent is 0 and present is Integer.parseInt, as Java's
		// AggregateIndexMatchCandidate.getPermutedCount reads it.
		if _, ok := idx.Options[recordlayer.IndexOptionPermutedSize]; ok {
			parsed, err := recordlayer.PermutedSizeOption(idx)
			if err != nil || parsed < 0 || parsed > groupingCount {
				return 0, false
			}
			permutedSize = parsed
		}
	}
	return permutedSize, true
}

// bitmapAggregateCandidate builds the BITMAP_VALUE aggregate candidate, or nil
// when the index is not eligible.
func bitmapAggregateCandidate(idx *recordlayer.Index, md *recordlayer.RecordMetaData, rtNames, groupCols []string, groupPaths [][]string, groupTypes []values.Type, aggColumn string, aggPath []string, groupedCount int) *cascades.AggregateIndexMatchCandidate {
	// BitmapAggregateIndexExpansionVisitor adds the bucket offset as an
	// implicit final grouping coordinate; the metadata stores the raw field.
	size, err := recordlayer.BitmapValueEntrySizeOption(idx)
	if err != nil || groupedCount != 1 || aggColumn == "" || idx.HasFilteringPredicate() {
		return nil
	}
	row, ok := singleRecordTypeRowType(md, idx).(*values.RecordType)
	if !ok {
		return nil
	}
	field, ok := values.LookupFieldPathUnique(row, aggPath)
	if !ok {
		return nil
	}
	bucketName := "__bitmap_bucket"
	for _, name := range groupCols {
		if name == bucketName {
			return nil
		}
	}
	groupCols = append(groupCols, bucketName)
	groupPaths = append(groupPaths, []string{bucketName})
	groupTypes = append(groupTypes, field.FieldType)
	return cascades.NewAggregateIndexMatchCandidate(idx.Name, rtNames, groupCols, expressions.AggBitmapConstructAgg, aggColumn,
		row, groupTypes, len(groupCols)).WithColumnPaths(groupPaths, aggPath).WithBitmapEntrySize(size)
}

// tryVectorIndexCandidate builds a VectorIndexScanMatchCandidate for a vector
// index (HNSW or SPFresh — the two share the logical match shape and the
// BY_DISTANCE physical contract; RFC-094 §10), or nil if the index is not a
// vector index. columnNames are all index columns (partition prefix + the
// vector column); partitionCount is the KeyWithValue split point; the metric
// comes from the method's own option namespace.
func tryVectorIndexCandidate(idx *recordlayer.Index, md *recordlayer.RecordMetaData) *cascades.VectorIndexScanMatchCandidate {
	if (idx.Type != recordlayer.IndexTypeVector && idx.Type != recordlayer.IndexTypeVectorSPFresh) || idx.RootExpression == nil {
		return nil
	}
	cols := layoutNames(idx.RootExpression.FieldNames())
	if len(cols) == 0 {
		return nil
	}
	partitionCount := 0
	if kwv, ok := idx.RootExpression.(*recordlayer.KeyWithValueExpression); ok {
		partitionCount = kwv.SplitPoint()
	}
	if idx.Type == recordlayer.IndexTypeVectorSPFresh && partitionCount > 0 {
		// The SPFresh maintainer rejects prefixed (grouped) scans; a
		// partitioned candidate would plan queries the executor cannot run.
		// The DDL already rejects PARTITION BY USING SPFRESH — this guards
		// directly-constructed metadata.
		return nil
	}
	parsed, err := vectorindex.VectorIndexMetric(idx)
	if err != nil {
		// A metric the maintainer refuses (corrupt or newer-version metadata):
		// no candidate, so the QUALIFY distance predicate stays
		// uncompensatable and the query fails to plan rather than returning
		// wrong-metric results. Java's expansion throws there; the index's
		// writes fail in both engines.
		return nil
	}
	metric := vectorDistanceOperator(parsed)

	rts := md.RecordTypesForIndex(idx)
	rtNames := make([]string, len(rts))
	for i, rt := range rts {
		rtNames[i] = rt.Name
	}
	// Layout names, as for the primary-scan candidate (layoutNames).
	var pkCols []string
	if pk, _, safe := commonCoveredPrimaryKeyColumns(rts); safe {
		pkCols = pk
	}

	partitionTypes := alignPhysicalTypes(
		physicalKeyComponentTypes(idx.RootExpression, rts),
		partitionCount,
	)

	baseRowType := singleRecordTypeRowType(md, idx)
	if values.IsUnresolved(baseRowType) {
		return nil
	}
	engine, err := vectorindex.VectorEngineOf(idx)
	if err != nil {
		return nil
	}
	return cascades.NewVectorIndexScanMatchCandidate(
		idx.Name, rtNames, cols, partitionCount, metric,
		baseRowType, idx.IsUnique(), pkCols,
	).WithPartitionKeyComponentTypes(partitionTypes).WithIndexEngine(engine.String())
}

// vectorDistanceOperator is the distance placeholder's operator for the metric
// the index is maintained with (vectorindex.VectorIndexMetric).
func vectorDistanceOperator(m vectorindex.VectorMetric) values.DistanceOperator {
	switch m {
	case vectorindex.VectorMetricEuclideanSquare:
		return values.DistanceEuclideanSquare
	case vectorindex.VectorMetricCosine:
		return values.DistanceCosine
	case vectorindex.VectorMetricInnerProduct:
		return values.DistanceDotProduct
	default:
		return values.DistanceEuclidean
	}
}
