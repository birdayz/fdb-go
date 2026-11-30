// Portions derived from FoundationDB Record Layer (GroupByExpression.java,
// AggregateDataAccessRule.java, LogicalOperator.java, MatchCandidate.java,
// and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// aggregateFilterPredicate is one conjunct of the GroupBy's inner filter with
// the alias of the quantifier that filter reads — the aggregation INPUT. A
// field the predicate reads is a grouping column only when it is rooted at
// that alias: a same-named field rooted anywhere else is an OUTER parameter
// of a correlated query, which the residual must carry unchanged, never
// rewrite onto the aggregate row (that would turn `o.region = c.region` into
// `group.region = group.region` and pass every group).
type aggregateFilterPredicate struct {
	pred  predicates.QueryPredicate
	input values.CorrelationIdentifier
}

// extractInnerFilterPredicates returns the predicates of the inner
// Reference's Filter members, each with the alias of the filter's inner
// quantifier. The one list partitionAggregatePredicates reads, so no second
// reader can disagree on what a filter holds. Returns nil if no filter
// predicates are found.
//
// The Reference holds EQUIVALENT members, and several of them are filters:
// the base-row filter over the scan and, once index matching has run, a
// compensation filter over each index scan re-applying the conjuncts that
// scan did not bind (`Filter([a > 0], IndexScan(IDX_A, [= 1]))` beside
// `Filter([a = 1, a > 0], Scan)`). Their predicate sets are subsets of one
// conjunction, so the union over members is that conjunction — read once
// per distinct predicate. Without the dedup every compensation member
// contributed its copy, the per-column fold made each copy a residual, and
// `a = 1 AND a > 0 GROUP BY a` carried four residuals above the aggregate
// scan and lost on cost to a full scan. A filter's list is already its
// conjunction (the constructor lifts every top-level AND).
func extractInnerFilterPredicates(ref *expressions.Reference) []aggregateFilterPredicate {
	var result []aggregateFilterPredicate
	for _, m := range ref.Members() {
		f, ok := m.(*expressions.LogicalFilterExpression)
		if !ok {
			continue
		}
		input := f.GetInner().GetAlias()
		for _, p := range f.GetPredicates() {
			dup := false
			for _, existing := range result {
				if existing.input == input && predicates.StructurallyEqual(existing.pred, p) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			result = append(result, aggregateFilterPredicate{pred: p, input: input})
		}
	}
	return result
}

// aggregateFlowedColumnName returns the column name under which the
// aggregate-index executor (aggregateIndexCursor.OnNext) flows an
// aggregate value into the row. COUNT(*) (empty aggColumn) flows under
// "FUNC(*)"; a column aggregate flows under "FUNC(col)". The
// multi-aggregate intersection result value references these names so the
// pick-up resolves against the row the child stream produces. Keep this in
// sync with the executor's aggregateIndexCursor.
func aggregateFlowedColumnName(aggFunc, aggColumn string) string {
	if aggColumn == "" {
		return aggFunc + "(*)"
	}
	return aggFunc + "(" + aggColumn + ")"
}

// aggregateIndexOutputType is the exact row schema emitted by one aggregate
// index cursor: grouping keys in logical order followed by the aggregate
// result. Optional candidates whose metadata cannot prove every field type are
// declined instead of minting UnknownType into an executable QOV.
func aggregateIndexOutputType(cand *AggregateIndexMatchCandidate) (*values.RecordType, bool) {
	if cand == nil {
		return nil, false
	}
	groupTypes := cand.GetKeyComponentTypes()
	if len(groupTypes) != len(cand.groupCols) {
		return nil, false
	}
	fields := make([]values.Field, 0, len(groupTypes)+1)
	for i, groupType := range groupTypes {
		if _, err := values.SnapshotExactType(groupType); err != nil {
			return nil, false
		}
		fields = append(fields, values.Field{
			Name: cand.groupCols[i], FieldType: groupType, Ordinal: i,
		})
	}

	aggregateType, ok := aggregateIndexResultType(cand)
	if !ok {
		return nil, false
	}
	fields = append(fields, values.Field{
		Name:      aggregateFlowedColumnName(cand.aggFunction.String(), cand.aggColumn),
		FieldType: aggregateType,
		Ordinal:   len(fields),
	})
	result := &values.RecordType{Fields: fields}
	exact, err := values.SnapshotExactType(result)
	if err != nil {
		return nil, false
	}
	resolved, ok := exact.Type().(*values.RecordType)
	return resolved, ok
}

func aggregateIndexResultType(cand *AggregateIndexMatchCandidate) (values.Type, bool) {
	switch cand.aggFunction {
	case expressions.AggBitmapConstructAgg:
		return values.NullableBytes, true
	case expressions.AggCount:
		return values.NullableLong, true
	case expressions.AggAvg:
		return values.NullableDouble, aggregateIndexOperandIsNumeric(cand)
	case expressions.AggSum, expressions.AggMin, expressions.AggMax:
		operand, ok := aggregateIndexOperandType(cand)
		if !ok {
			return nil, false
		}
		if _, ok := values.JavaAggregateResultCode(cand.aggFunction.String(), operand.Code()); !ok {
			return nil, false
		}
		result := values.WithNullability(operand, true)
		if _, err := values.SnapshotExactType(result); err != nil {
			return nil, false
		}
		return result, true
	case expressions.AggMinEver, expressions.AggMaxEver:
		// The index-only aggregates keep their operand's type, nullable
		// (IndexOnlyAggregateValue; the GroupBy row types them the same way).
		operand, ok := aggregateIndexOperandType(cand)
		if !ok {
			return nil, false
		}
		result := values.WithNullability(operand, true)
		if _, err := values.SnapshotExactType(result); err != nil {
			return nil, false
		}
		return result, true
	default:
		return nil, false
	}
}

func aggregateIndexOperandIsNumeric(cand *AggregateIndexMatchCandidate) bool {
	operand, ok := aggregateIndexOperandType(cand)
	if !ok {
		return false
	}
	_, ok = values.JavaAggregateResultCode(cand.aggFunction.String(), operand.Code())
	return ok
}

func aggregateIndexOperandType(cand *AggregateIndexMatchCandidate) (values.Type, bool) {
	field, ok := values.LookupFieldPathUnique(cand.GetBaseRowType(), cand.aggPath)
	if !ok || field.FieldType == nil {
		return nil, false
	}
	exact, err := values.SnapshotExactType(field.FieldType)
	if err != nil {
		return nil, false
	}
	return exact.Type(), true
}

func aggregateRowQOV(rowType values.Type) (values.QuantifiedObjectValue, bool) {
	qov, err := values.NewQuantifiedObjectValue(values.UniqueCorrelationIdentifier(), rowType)
	return qov, err == nil
}

// aggregateMergedRowQOV describes the actual flat carrier consumed by the
// multi-intersection result program. Its field order is the executor's child
// order, and each child contributes its complete exact aggregate row.
func aggregateMergedRowQOV(children []plans.RecordQueryPlan) (values.QuantifiedObjectValue, bool) {
	fields := make([]values.Field, 0)
	for _, child := range children {
		if child == nil {
			return nil, false
		}
		row, ok := child.GetResultType().(*values.RecordType)
		if !ok {
			return nil, false
		}
		for _, field := range row.Fields {
			if _, err := values.SnapshotExactType(field.FieldType); err != nil {
				return nil, false
			}
			fields = append(fields, values.Field{
				Name: field.Name, FieldType: field.FieldType, Ordinal: len(fields),
			})
		}
	}
	merged := &values.RecordType{Fields: fields}
	if _, err := values.SnapshotExactType(merged); err != nil {
		return nil, false
	}
	return aggregateRowQOV(merged)
}

// tryMultiAggregateIntersection attempts to satisfy a multi-aggregate
// GroupBy by intersecting aggregate index scans. For each aggregate in
// the GroupBy we find an AggregateIndexMatchCandidate that:
//   - covers exactly that aggregate (function + column)
//   - shares identical grouping columns with all other candidates
//   - has overlapping record types with the scan
//
// When all aggregates are covered, we build a
// RecordQueryMultiIntersectionOnValuesPlan whose comparison key is the
// grouping columns and whose result value is a record of (grouping
// columns from first child, aggregate from each child).
//
// Mirrors Java's createIntersectionAndCompensation() /
// computeCommonAndPickUpValues() / computeIntersectionResultValue().
func tryMultiAggregateIntersection(
	call *ExpressionRuleCall,
	gb *expressions.GroupByExpression,
	candidates []MatchCandidate,
	scanTypes []string,
	innerFilterPreds []aggregateFilterPredicate,
) {
	aggs := gb.GetAggregates()
	if len(aggs) < 2 {
		return
	}

	// Collect aggregate-index candidates that are relevant (record
	// types overlap with the scan).
	aggCands := collectOverlappingAggregateCandidates(candidates, scanTypes)
	if len(aggCands) < len(aggs) {
		return
	}

	// For each aggregate in the GroupBy, find the first candidate that
	// matches it. Each candidate is used at most once.
	matched, ok := matchAggregatesToCandidates(gb, aggs, aggCands)
	if !ok {
		return // aggregate not covered — can't intersect
	}

	// Verify all candidates share the same grouping columns (Java's
	// commonGroupingKeyValuesMaybe). We already know each candidate
	// matched the GroupBy's grouping keys in MatchesSingleAggregateOf,
	// so they're all equal by transitivity. But let's be explicit.
	groupCols := matched[0].groupCols
	if !groupingPathsAgree(matched) {
		return
	}

	// The same partition as the single-aggregate path, over the first leg's
	// candidate (every leg shares its grouping columns): scan bounds for the
	// legs, residuals above the merge, or a decline.
	partition, ok := partitionAggregatePredicates(matched[0], innerFilterPreds)
	if !ok {
		return
	}

	x := &multiAggIntersection{
		call:      call,
		gb:        gb,
		aggs:      aggs,
		matched:   matched,
		groupCols: groupCols,
		partition: partition,
	}
	for _, reverse := range []bool{false, true} {
		merge := x.build(reverse)
		if merge == nil {
			return
		}
		filtered, ok := partition.applyResiduals(merge)
		if !ok {
			return
		}
		logicalPlan, err := answerUngroupedOnEmpty(filtered, gb)
		if err != nil {
			call.Fail(err)
			return
		}
		call.Yield(logicalPlan)
		if reverse || !reverseServesARequest(merge, call.GetRequestedOrderings()) {
			return
		}
	}
}

// collectOverlappingAggregateCandidates collects the aggregate-index
// candidates whose record types overlap with the scan.
func collectOverlappingAggregateCandidates(
	candidates []MatchCandidate,
	scanTypes []string,
) []*AggregateIndexMatchCandidate {
	var aggCands []*AggregateIndexMatchCandidate
	for _, cand := range candidates {
		ac, ok := cand.(*AggregateIndexMatchCandidate)
		if !ok {
			continue
		}
		if !recordTypesOverlap(scanTypes, ac.GetRecordTypes()) {
			continue
		}
		aggCands = append(aggCands, ac)
	}
	return aggCands
}

// matchAggregatesToCandidates picks, for each aggregate in the GroupBy, the
// first unused candidate that matches it; ok is false when one is uncovered.
func matchAggregatesToCandidates(
	gb *expressions.GroupByExpression,
	aggs []expressions.AggregateSpec,
	aggCands []*AggregateIndexMatchCandidate,
) (matched []*AggregateIndexMatchCandidate, ok bool) {
	used := make([]bool, len(aggCands))
	matched = make([]*AggregateIndexMatchCandidate, len(aggs))
	for i := range aggs {
		for j, ac := range aggCands {
			if used[j] {
				continue
			}
			if ac.MatchesSingleAggregateOf(gb, i) {
				matched[i] = ac
				used[j] = true
				break
			}
		}
		if matched[i] == nil {
			return nil, false
		}
	}
	return matched, true
}

// groupingPathsAgree reports whether every matched candidate has the same
// grouping paths as the first.
func groupingPathsAgree(matched []*AggregateIndexMatchCandidate) bool {
	for _, mc := range matched[1:] {
		if !slices.EqualFunc(mc.groupPaths, matched[0].groupPaths, func(x, y []string) bool {
			return slices.EqualFunc(x, y, eqFold)
		}) {
			return false
		}
	}
	return true
}

// multiAggIntersection is the state shared by the legs of one multi-aggregate
// intersection build.
type multiAggIntersection struct {
	call      *ExpressionRuleCall
	gb        *expressions.GroupByExpression
	aggs      []expressions.AggregateSpec
	matched   []*AggregateIndexMatchCandidate
	groupCols []string
	partition *aggregatePredicatePartition
}

// build builds the multi-intersection of the matched legs.
// The legs and the merge run in one direction; see reverseServesARequest.
func (x *multiAggIntersection) build(reverse bool) *plans.RecordQueryMultiIntersectionOnValuesPlan {
	childPlans := x.buildLegPlans(reverse)
	if childPlans == nil {
		return nil
	}
	comparisonKey, ok := x.comparisonKey(childPlans)
	if !ok {
		return nil
	}
	resultValue, ok := x.mergedResultValue(childPlans)
	if !ok {
		return nil
	}

	// Memoize each leg and hand the plan real quantifiers. Passing nil left
	// a two-leg intersection with NO edges in the memo at all: both children
	// executed while the optimizer could see neither, so nothing costed the
	// legs and nothing could rewrite through them (6 unreachable edges,
	// RFC-183 §14, ReasonNoQuantifier).
	//
	// MemoizeFinalExpression, not MemoizeExpression: a fresh singleton per leg.
	// The legs here differ (SUM vs COUNT over different indexes) so interning
	// would not collapse them today, but this is the construction that DID
	// collapse the recursive-DFS legs, and the cost of being explicit is zero.
	childQuants := make([]expressions.Quantifier, len(childPlans))
	for i, cp := range childPlans {
		childQuants[i] = expressions.NewPhysicalQuantifier(
			x.call.MemoizeFinalExpression(&scanPlanExpression{plan: cp}))
	}

	// The multi-intersection carries its stream edges directly (RFC-184 W2).
	merge, err := plans.NewRecordQueryMultiIntersectionOnValuesPlanFromQuantifiers(
		childQuants, comparisonKey, resultValue,
	)
	if err != nil {
		x.call.Fail(err)
		return nil
	}
	return merge.WithReverse(reverse)
}

// buildLegPlans builds one aggregate-index scan plan per matched candidate; it
// returns nil when any leg cannot be built.
func (x *multiAggIntersection) buildLegPlans(reverse bool) []plans.RecordQueryPlan {
	// Build child aggregate-index scan plans. Each child MUST be a
	// RecordQueryAggregateIndexPlan (not a bare RecordQueryIndexPlan): an
	// aggregate index stores the running aggregate IN the index entry
	// (key=group cols, value=aggregate) and points at no base record, so a
	// plain index scan would try to fetch a non-existent record and emit
	// zero rows. The aggregate-index executor instead flows a row of
	// {groupCol: value, "FUNC(col)": aggregate} — the same shape the
	// single-aggregate path produces — which the comparison key and the
	// merge step below depend on.
	childPlans := make([]plans.RecordQueryPlan, len(x.matched))
	for i, mc := range x.matched {
		prefix := rekeyScanPrefix(x.partition.scanPrefix, x.matched[0], mc)
		if !candidateBindingRangesEligible(mc, prefix) {
			return nil
		}
		sp := mc.ToScanPlan(x.call.Context, prefix, reverse)
		idxPlan := extractIndexPlan(sp)
		if idxPlan == nil {
			return nil
		}
		// Multi-intersection is a merge, not a hash match: every child must
		// physically stream in the complete logical grouping-key order. A
		// permuted grouping layout is not contiguous, and an unbound raw
		// FLOAT/DOUBLE (or Unknown) coordinate has tuple NaN regions that are
		// not congruent with the query comparator. Decline the optimization;
		// the ordinary streaming aggregate remains correct.
		if mc.GetPhysicalGroupingPrefixCount() != len(x.groupCols) ||
			properties.PhysicalOrderingPrefixLength(
				idxPlan.GetScanComparisons(), idxPlan.GetKeyComponentTypes(), len(x.groupCols),
			) != len(x.groupCols) {
			return nil
		}
		var recordTypeName string
		if rts := mc.GetRecordTypes(); len(rts) > 0 {
			recordTypeName = rts[0]
		}
		resultType, ok := aggregateIndexOutputType(mc)
		if !ok {
			return nil
		}
		aggPlan, err := plans.NewRecordQueryAggregateIndexPlan(
			idxPlan, recordTypeName, resultType, mc.aggFunction.String(),
		)
		if err != nil {
			x.call.Fail(err)
			return nil
		}
		childPlans[i] = aggPlan.WithGroupColumns(mc.groupCols, mc.aggColumn).
			WithCandidateGroupingCount(len(mc.groupCols)).
			WithEntryReader(mc.indexEntryToRecordValue(resultType)).
			WithColumnPaths(mc.groupPaths, mc.aggPath).
			WithGroupColumnLayout(mc.GetBaseRowType())
	}
	return childPlans
}

// comparisonKey is the grouping-column FieldValues the legs are merged on.
func (x *multiAggIntersection) comparisonKey(childPlans []plans.RecordQueryPlan) ([]values.Value, bool) {
	// Comparison key = grouping column FieldValues. The aggregate-index
	// cursor flows each grouping column under its (uppercased) metadata
	// name, so the comparison key matches identical group values across the
	// per-aggregate streams. With a WHERE-equality prefix (cat='books')
	// each stream emits exactly that one group; the keys still match.
	// Each child row's layout is [groupCols..., FUNC(col)] (the
	// aggregateIndexCursor's posType), so a grouping-column comparison key IS
	// slot i — baked at plan time, read positionally per child row.
	comparisonRoot, ok := aggregateRowQOV(childPlans[0].GetResultType())
	if !ok {
		return nil, false
	}
	comparisonKey := make([]values.Value, len(x.groupCols))
	for i := range x.groupCols {
		resolved, resolveErr := values.ResolveFieldOrdinals(comparisonRoot, []int{i})
		if resolveErr != nil {
			x.call.Fail(resolveErr)
			return nil, false
		}
		comparisonKey[i] = resolved
	}
	return comparisonKey, true
}

// mergedResultValue is the record the merge publishes: the grouping columns
// and each leg's aggregate.
func (x *multiAggIntersection) mergedResultValue(childPlans []plans.RecordQueryPlan) (*values.RecordConstructorValue, bool) {
	// Result value = Record(groupCol0, ..., agg0, agg1, ...) under the
	// GroupBy's column names, so the merge publishes the GroupBy's row.
	// Grouping columns are identical across all streams; each aggregate is
	// picked up from its respective stream. Mirrors Java's
	// computeIntersectionResultValue().
	// The merge cursor evaluates the result value against the CONCATENATION
	// of the matched child rows, each child spanning len(groupCols)+1 slots
	// ([groupCols..., FUNC(col)]). Child i's aggregate sits at its span's last
	// slot. Baked, both read positionally.
	childWidth := len(x.groupCols) + 1
	mergedRoot, ok := aggregateMergedRowQOV(childPlans)
	if !ok {
		return nil, false
	}
	outputNames := x.gb.OutputColumnNames()
	if len(outputNames) != len(x.groupCols)+len(x.aggs) {
		return nil, false
	}
	fields := make([]values.RecordConstructorField, 0, len(x.groupCols)+len(x.aggs))
	for i := range x.groupCols {
		groupValue, resolveErr := values.ResolveFieldOrdinals(mergedRoot, []int{i})
		if resolveErr != nil {
			x.call.Fail(resolveErr)
			return nil, false
		}
		fields = append(fields, values.RecordConstructorField{
			Name:  outputNames[i],
			Value: groupValue,
		})
	}
	for i := range x.aggs {
		pickUp, resolveErr := values.ResolveFieldOrdinals(
			mergedRoot, []int{i*childWidth + len(x.groupCols)})
		if resolveErr != nil {
			x.call.Fail(resolveErr)
			return nil, false
		}
		fields = append(fields, values.RecordConstructorField{
			Name:  outputNames[len(x.groupCols)+i],
			Value: pickUp,
		})
	}
	// The GroupBy's native row is positional: a repeated aggregate keeps its name.
	resultValue := values.NewRawRecordConstructorValue(fields...)
	return resultValue, true
}

var _ ExpressionRule = (*AggregateDataAccessRule)(nil)
