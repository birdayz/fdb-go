// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"log/slog"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

type expressionCounts struct {
	scanCount                int
	indexScanCount           int
	coveringIndexCount       int
	fetchCount               int
	typeFilterCount          int
	inJoinCount              int
	inUnionCount             int
	flatMapCount             int
	nestedLoopJoinCount      int
	mapCount                 int
	predicatesFilterCount    int
	unmatchedFieldCount      int
	inMemorySortCount        int
	nljPredicateCount        int
	numDefaultOnEmpty        int
	maxDataAccessCardinality float64 // -1 means unknown (no PROVABLY-bounded data access)
	// unboundedDataAccess is set when ANY data access lacks a PROVABLE max-cardinality bound
	// (a range/partial/full scan, a non-unique or partially-bound index, an aggregate/vector
	// access). Mirrors Java's CardinalitiesProperty, where such an access is unknown and the
	// max-of-maxes is therefore unknown — so criterion #2 abstains rather than ranking by a
	// FilterSelectivity ESTIMATE (RFC-069).
	unboundedDataAccess bool
}

// findExpressionsByType computes the operator counts / provable cardinality /
// unmatched-field-count that the cost-model criteria consume.
//
// For a PHYSICAL expression it walks the CONCRETE RecordQueryPlan tree the
// wrapper carries (GetRecordQueryPlan) — Java's PlanningCostModel evaluates all
// properties over the concrete candidate plan, and the wrapper's plan is fully
// formed at construction (built from already-extracted child plans). This avoids
// the "phantom child" divergence where descending the memo References via the
// cheapest member counts a plan the extracted tree never executes (RFC-069).
//
// For a LOGICAL expression (no concrete plan yet) it retains the memo-descent
// walk: there is no extracted plan to read, so the phantom concept does not
// apply, and the best-physical-child descent is the established behaviour for
// ranking not-yet-implemented alternatives.
func findExpressionsByType(e expressions.RelationalExpression, stats properties.StatisticsProvider, ctx PlanContext) expressionCounts {
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			return concretePlanCounts(plan, ctx)
		}
	}
	counts := expressionCounts{maxDataAccessCardinality: -1}
	visited := make(map[*expressions.Reference]bool)
	walkExpressionTree(e, &counts, stats, ctx, visited)
	// Java's max-of-max-cardinalities is unknown if ANY data access is unbounded.
	if counts.unboundedDataAccess {
		counts.maxDataAccessCardinality = -1
	}
	return counts
}

// bestPhysicalChild picks the cost-best physical member from ref.
// Uses scalar EstimateCost to rank, matching Java's evaluateAtRef
// which expects exactly one member per Reference at cost-model time.
func bestPhysicalChild(ref *expressions.Reference, stats properties.StatisticsProvider) expressions.RelationalExpression {
	// The scalar cost comparator is NOT a total order (Cost ties are routine
	// under default stats) and GetBest resolves ties by member insertion
	// order — which shifts across plannings (memo merges, alias
	// renumbering), flipping the picked child and with it every parent
	// criteria comparison run-to-run. Wrap with the deterministic
	// plan-hash tie-break so the minimum is unique (Java
	// PlanningCostModel.compare's final planHash arm; Java additionally
	// avoids most ties via prune-to-1, which Go lacks mid-phase).
	best := ref.GetBest(lessWithHashTieBreak(properties.CostLessWith(stats)))
	if best != nil {
		if _, ok := best.(physicalPlanExpression); ok {
			return best
		}
	}
	return firstPhysicalChild(ref)
}

func walkExpressionTree(e expressions.RelationalExpression, counts *expressionCounts, stats properties.StatisticsProvider, ctx PlanContext, visited map[*expressions.Reference]bool) {
	if e == nil {
		return
	}
	if plan, ok := e.(plans.RecordQueryPlan); ok {
		countLogicalPlanNode(plan, counts, ctx)
	}
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if visited[ref] {
			continue
		}
		visited[ref] = true
		if child := bestPhysicalChild(ref, stats); child != nil {
			walkExpressionTree(child, counts, stats, ctx, visited)
		}
	}
}

// countLogicalPlanNode applies the logical memo-descent policy for a physical
// member selected beneath a logical root. Classification is shared with the
// concrete walk so a future type cannot silently fall through, while the
// contribution formulas remain deliberately separate: replacing them with the
// concrete policy would activate context metadata, point-probe folding, and
// multi-intersection folding on a path where those criteria historically did
// not apply, changing winners merely because diagnostics were enabled.
func countLogicalPlanNode(plan plans.RecordQueryPlan, counts *expressionCounts, ctx PlanContext) {
	classification, known := classifyConcretePlan(plan)
	if !known {
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticCounts,
			plan,
			"counted as operator-neutral in the logical memo walk; classify its cost-model counts",
		)
		return
	}

	switch classification.count {
	case concreteCountNeutral:
		// Deliberately contributes no logical structural count.
	case concreteCountScan:
		scan := plan.(*plans.RecordQueryScanPlan)
		counts.scanCount++
		if card, bounded := scanPlanProvableMaxCard(scan, ctx); bounded {
			if card > counts.maxDataAccessCardinality {
				counts.maxDataAccessCardinality = card
			}
		} else {
			counts.unboundedDataAccess = true
		}
		counts.unmatchedFieldCount += unmatchedFieldsForScan(scan, ctx)
	case concreteCountIndex, concreteCountCoveringIndex:
		// The covering wrapper contributes its INNER's range facts (max
		// cardinality, unmatched columns) — same physical read — but under the
		// covering count class. Reaching the inner here is reading a FIELD, not
		// descending a child: child traversal still never sees it.
		var index *plans.RecordQueryIndexPlan
		if cov, ok := plan.(*plans.RecordQueryCoveringIndexPlan); ok {
			index = cov.GetIndexPlan()
		} else {
			index = plan.(*plans.RecordQueryIndexPlan)
		}
		if classification.count == concreteCountCoveringIndex {
			counts.coveringIndexCount++
		} else {
			counts.indexScanCount++
		}
		if card, bounded := indexProvableMaxCard(index); bounded {
			if card > counts.maxDataAccessCardinality {
				counts.maxDataAccessCardinality = card
			}
		} else {
			counts.unboundedDataAccess = true
		}
		totalCols := len(index.GetColumnNames())
		boundCols := 0
		for _, comparison := range index.GetScanComparisons() {
			if !comparison.IsEmpty() {
				boundCols++
			}
		}
		counts.unmatchedFieldCount += totalCols - boundCols
	case concreteCountAggregateIndex:
		counts.coveringIndexCount++
		counts.unboundedDataAccess = true
	case concreteCountMultiIntersection:
		// Historical logical policy: contribute only through the aggregate
		// children. Concrete candidates fold those legs into one access.
	case concreteCountVectorIndex:
		counts.indexScanCount++
		counts.unboundedDataAccess = true
	case concreteCountTextIndex:
		// Historical logical policy: text access is count-neutral here.
		// Concrete candidates count it as an unbounded index access.
	case concreteCountTypeFilter:
		counts.typeFilterCount += len(plan.(*plans.RecordQueryTypeFilterPlan).GetRecordTypes())
	case concreteCountPredicatesFilter:
		counts.predicatesFilterCount++
	case concreteCountMap:
		counts.mapCount++
	case concreteCountInJoin:
		counts.inJoinCount++
	case concreteCountInUnion:
		counts.inUnionCount++
	case concreteCountFlatMap:
		counts.flatMapCount++
	case concreteCountNestedLoopJoin:
		join := plan.(*plans.RecordQueryNestedLoopJoinPlan)
		counts.nestedLoopJoinCount++
		counts.nljPredicateCount += len(join.GetPredicates())
	case concreteCountFetch:
		counts.fetchCount++
	case concreteCountInMemorySort:
		counts.inMemorySortCount++
	case concreteCountDefaultOnEmpty:
		counts.numDefaultOnEmpty++
	default:
		// A newly-added count kind without a logical policy is a classifier
		// bug, not an intentionally neutral type.
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticCounts,
			plan,
			"classified count kind has no logical memo-walk policy",
		)
	}
}

func firstPhysicalChild(ref *expressions.Reference) expressions.RelationalExpression {
	for _, m := range ref.AllMembers() {
		if _, ok := m.(physicalPlanExpression); ok {
			return m
		}
	}
	return nil
}

// ===== Concrete-plan property walk (Java PlanningCostModel alignment, RFC-069) =====
//
// Java's PlanningCostModel evaluates every cost property (FindExpressionVisitor
// operator counts, CardinalitiesProperty, UnmatchedFieldsCountProperty) over the
// CONCRETE candidate plan tree. The functions below port that: they walk a
// RecordQueryPlan's GetChildren() recursively with a type switch, instead of
// descending the logical memo References (whose shared multi-member groups let the
// best/first-member descent land on a "phantom" child the extracted plan never
// runs). The wrapper carries the fully-formed plan, so this exactly mirrors Java
// comparing two concrete candidates.

// concretePlanCounts computes operator counts, provable max-cardinality and the
// unmatched-index-field count for a concrete plan tree. ctx resolves index column
// names / uniqueness (by index name) and primary-key column counts; pass nil to
// resolve conservatively (indexes treated as non-unique, PK size 0).
func concretePlanCounts(p plans.RecordQueryPlan, ctx PlanContext) expressionCounts {
	counts := expressionCounts{maxDataAccessCardinality: -1}
	walkConcretePlan(p, &counts, ctx)
	// Java's max-of-max-cardinalities is unknown if ANY data access is unbounded.
	if counts.unboundedDataAccess {
		counts.maxDataAccessCardinality = -1
	}
	return counts
}

func walkConcretePlan(p plans.RecordQueryPlan, counts *expressionCounts, ctx PlanContext) {
	if p == nil {
		return
	}
	if countConcreteNode(p, counts, ctx) {
		return // Node already accounted for the intentionally folded child access.
	}
	for _, c := range p.GetChildren() {
		walkConcretePlan(c, counts, ctx)
	}
}

type concreteCountKind uint8

const (
	concreteCountNeutral concreteCountKind = iota
	concreteCountScan
	concreteCountIndex
	// concreteCountCoveringIndex is its OWN class rather than a flag read off
	// concreteCountIndex: coveringness is now a plan TYPE, so the census keys
	// on the type and the inner index plan is unreachable from here (it is a
	// field, not a child). That is what keeps indexScanCount at 0 for a
	// fetchless covering scan, which isSingularIndexScanWithFetch reads.
	concreteCountCoveringIndex
	concreteCountAggregateIndex
	concreteCountMultiIntersection
	concreteCountVectorIndex
	concreteCountTextIndex
	concreteCountTypeFilter
	concreteCountPredicatesFilter
	concreteCountMap
	concreteCountInJoin
	concreteCountInUnion
	concreteCountFlatMap
	concreteCountNestedLoopJoin
	concreteCountFetch
	concreteCountInMemorySort
	concreteCountDefaultOnEmpty
)

type concreteResidualKind uint8

const (
	concreteResidualNeutral concreteResidualKind = iota
	concreteResidualPredicateCNF
)

type concretePlanClassification struct {
	count    concreteCountKind
	residual concreteResidualKind
}

// classifyConcretePlan is the single exhaustive cost-model taxonomy for all
// concrete plan types. A known zero contribution is explicit, while ok=false
// means a future plan type reached a walk without taking a position.
func classifyConcretePlan(p plans.RecordQueryPlan) (classification concretePlanClassification, ok bool) {
	switch p.(type) {
	case *plans.RecordQueryScanPlan:
		return concretePlanClassification{count: concreteCountScan}, true
	case *plans.RecordQueryIndexPlan:
		return concretePlanClassification{count: concreteCountIndex}, true
	case *plans.RecordQueryCoveringIndexPlan:
		return concretePlanClassification{count: concreteCountCoveringIndex}, true
	case *plans.RecordQueryAggregateIndexPlan:
		return concretePlanClassification{count: concreteCountAggregateIndex}, true
	case *plans.RecordQueryMultiIntersectionOnValuesPlan:
		return concretePlanClassification{count: concreteCountMultiIntersection}, true
	case *plans.RecordQueryVectorIndexPlan:
		return concretePlanClassification{count: concreteCountVectorIndex}, true
	case *plans.RecordQueryTextIndexPlan:
		return concretePlanClassification{count: concreteCountTextIndex}, true
	case *plans.RecordQueryTypeFilterPlan:
		return concretePlanClassification{count: concreteCountTypeFilter}, true
	case *plans.RecordQueryPredicatesFilterPlan:
		return concretePlanClassification{
			count:    concreteCountPredicatesFilter,
			residual: concreteResidualPredicateCNF,
		}, true
	case *plans.RecordQueryMapPlan:
		return concretePlanClassification{count: concreteCountMap}, true
	case *plans.RecordQueryInJoinPlan:
		return concretePlanClassification{count: concreteCountInJoin}, true
	case *plans.RecordQueryInUnionPlan:
		return concretePlanClassification{count: concreteCountInUnion}, true
	case *plans.RecordQueryFlatMapPlan:
		return concretePlanClassification{count: concreteCountFlatMap}, true
	case *plans.RecordQueryNestedLoopJoinPlan:
		return concretePlanClassification{
			count:    concreteCountNestedLoopJoin,
			residual: concreteResidualPredicateCNF,
		}, true
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		return concretePlanClassification{count: concreteCountFetch}, true
	case *plans.RecordQueryInMemorySortPlan:
		return concretePlanClassification{count: concreteCountInMemorySort}, true
	case *plans.RecordQueryDefaultOnEmptyPlan:
		return concretePlanClassification{count: concreteCountDefaultOnEmpty}, true
	case *plans.RecordQueryFilterPlan:
		return concretePlanClassification{residual: concreteResidualPredicateCNF}, true
	case *plans.RecordQueryComparatorPlan,
		*plans.RecordQueryDeletePlan,
		*plans.RecordQueryDistinctPlan,
		*plans.RecordQueryExplodePlan,
		*plans.RecordQueryFirstOrDefaultPlan,
		*plans.RecordQueryInsertPlan,
		*plans.RecordQueryIntersectionPlan,
		*plans.RecordQueryLimitPlan,
		*plans.RecordQueryLoadByKeysPlan,
		*plans.RecordQueryMergeSortUnionPlan,
		*plans.RecordQueryRecursiveDfsJoinPlan,
		*plans.RecordQueryRecursiveLevelUnionPlan,
		*plans.RecordQueryScoreForRankPlan,
		*plans.RecordQuerySelectorPlan,
		*plans.RecordQueryStreamingAggregationPlan,
		*plans.RecordQueryTableFunctionPlan,
		*plans.RecordQueryTempTableInsertPlan,
		*plans.RecordQueryTempTableScanPlan,
		*plans.RecordQueryUnionPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan,
		*plans.RecordQueryUnorderedUnionPlan,
		*plans.RecordQueryUpdatePlan,
		*plans.RecordQueryValuesPlan:
		return concretePlanClassification{}, true
	default:
		return concretePlanClassification{}, false
	}
}

// countConcreteNode adds plan node p's OWN operator contribution to counts (no
// recursion) and returns skipChildren=true when the caller must NOT descend into p's
// children — either a full-PK point probe, which already accounts for its scan, or a
// multi-intersection, whose aggregate legs are deliberately folded into one logical
// access. Split out of walkConcretePlan so a node's own contribution is expressible
// independently of the descent.
func countConcreteNode(p plans.RecordQueryPlan, counts *expressionCounts, ctx PlanContext) (skipChildren bool) {
	classification, known := classifyConcretePlan(p)
	if !known {
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticCounts,
			p,
			"counted as operator-neutral; classify its cost-model counts",
		)
		return false
	}
	return countClassifiedConcreteNode(p, classification, counts, ctx)
}

func countClassifiedConcreteNode(
	p plans.RecordQueryPlan,
	classification concretePlanClassification,
	counts *expressionCounts,
	ctx PlanContext,
) (skipChildren bool) {
	switch classification.count {
	case concreteCountNeutral:
		// Deliberately contributes no structural count.
	case concreteCountScan:
		pl := p.(*plans.RecordQueryScanPlan)
		counts.scanCount++
		if card, known := scanPlanProvableMaxCard(pl, ctx); known {
			if card > counts.maxDataAccessCardinality {
				counts.maxDataAccessCardinality = card
			}
		} else {
			counts.unboundedDataAccess = true
		}
		counts.unmatchedFieldCount += unmatchedFieldsForScan(pl, ctx)
	case concreteCountIndex, concreteCountCoveringIndex:
		countConcreteIndexAccess(p, classification, counts, ctx)
	case concreteCountAggregateIndex:
		counts.coveringIndexCount++
		// Aggregate access groups rows — no provable ≤1 bound (Java: unknown).
		counts.unboundedDataAccess = true
	case concreteCountMultiIntersection:
		// A multi-aggregate intersection's children are aggregate-index scans
		// baked into this plan. Count it as ONE logical grouped data access — read
		// the pre-aggregated groups, comparable to a single aggregate-index scan,
		// NOT N independent accesses. Counting it as N made criterion #3 (fewer
		// data accesses) prefer a single full Scan (count 1) over the intersection
		// (count N) even though the scan reads the whole table + sorts; counting
		// it as 1 ties the scan on count, then it wins on the scan-vs-covering-
		// index criterion exactly like the single-aggregate path. Skip the child
		// walk so the per-child scans aren't also counted.
		counts.coveringIndexCount++
		counts.unboundedDataAccess = true
		validateSkippedConcreteCountSubtrees(p.GetChildren(), ctx)
		return true
	case concreteCountVectorIndex:
		counts.indexScanCount++
		// Top-K vector scan — no provable ≤1 bound (Java: unknown).
		counts.unboundedDataAccess = true
	case concreteCountTextIndex:
		counts.indexScanCount++
		counts.unboundedDataAccess = true
	case concreteCountTypeFilter:
		pl := p.(*plans.RecordQueryTypeFilterPlan)
		counts.typeFilterCount += len(pl.GetRecordTypes())
	case concreteCountPredicatesFilter:
		pl := p.(*plans.RecordQueryPredicatesFilterPlan)
		counts.predicatesFilterCount++
		// A PredicatesFilter whose equality conjuncts cover the FULL primary key of
		// the inner full Scan is a point probe — it accesses at most one record, so
		// its data access is provably bounded at 1 (Java's CardinalitiesProperty
		// bounds the equivalent SARG'd scan; Go represents an IN-join / PK-equality
		// probe as a residual filter over a full scan rather than a SARG'd scan, so
		// without this the access reads as unbounded). Count the scan but DO NOT let
		// it mark the access unbounded: bound it here and skip the child walk's scan
		// arm. Missing this made criterion #2 (provable max cardinality) tie an
		// IN-join PK probe with a semantically-broken Scan∩aggregate-index
		// intersection, and criterion #3 (fewer residuals) then picked the broken
		// intersection — a DELETE/SELECT WHERE pk IN (...) returning 0 rows.
		if scan, ok := pl.GetInner().(*plans.RecordQueryScanPlan); ok &&
			predicatesFilterIsFullPKPointProbe(pl, scan, ctx) {
			counts.scanCount++
			if 1 > counts.maxDataAccessCardinality {
				counts.maxDataAccessCardinality = 1
			}
			validateSkippedConcreteCountSubtrees(p.GetChildren(), ctx)
			return true // already accounted for the scan; do not recurse (would mark unbounded)
		}
	case concreteCountMap:
		// A Map is one of Java's simple per-tuple operations (countSimpleOps).
		counts.mapCount++
	case concreteCountInJoin:
		counts.inJoinCount++
	case concreteCountInUnion:
		counts.inUnionCount++
	case concreteCountFlatMap:
		counts.flatMapCount++
	case concreteCountNestedLoopJoin:
		pl := p.(*plans.RecordQueryNestedLoopJoinPlan)
		counts.nestedLoopJoinCount++
		counts.nljPredicateCount += len(pl.GetPredicates())
	case concreteCountFetch:
		counts.fetchCount++
	case concreteCountInMemorySort:
		counts.inMemorySortCount++
	case concreteCountDefaultOnEmpty:
		counts.numDefaultOnEmpty++
	default:
		warnUnclassifiedPlanType(
			ctx,
			costModelDiagnosticCounts,
			p,
			"classified count kind has no concrete count policy",
		)
	}
	return false
}

func countConcreteIndexAccess(
	p plans.RecordQueryPlan,
	classification concretePlanClassification,
	counts *expressionCounts,
	ctx PlanContext,
) {
	// See the logical census copy above: the covering wrapper contributes
	// its inner's range facts under the covering count class, by reading a
	// field rather than by descending into a child.
	var pl *plans.RecordQueryIndexPlan
	if cov, ok := p.(*plans.RecordQueryCoveringIndexPlan); ok {
		pl = cov.GetIndexPlan()
	} else {
		pl = p.(*plans.RecordQueryIndexPlan)
	}
	cols, unique := indexMetadata(pl, ctx)
	if classification.count == concreteCountCoveringIndex {
		counts.coveringIndexCount++
	} else {
		counts.indexScanCount++
	}
	if card, known := indexPlanProvableMaxCard(pl, cols, unique); known {
		if card > counts.maxDataAccessCardinality {
			counts.maxDataAccessCardinality = card
		}
	} else {
		counts.unboundedDataAccess = true
	}
	counts.unmatchedFieldCount += unmatchedFieldsForIndex(pl, cols)
}

// validateSkippedConcreteCountSubtrees preserves the unclassified-type detector
// beneath operators whose children are intentionally folded into the parent's
// count. It is diagnostics-only and cannot mutate the comparison's counts.
func validateSkippedConcreteCountSubtrees(children []plans.RecordQueryPlan, ctx PlanContext) {
	diagnostics := costModelDiagnosticsFrom(ctx)
	if diagnostics == nil ||
		diagnostics.logger == nil ||
		!diagnostics.logger.Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	var validate func(plans.RecordQueryPlan)
	validate = func(plan plans.RecordQueryPlan) {
		if plan == nil {
			return
		}
		if _, known := classifyConcretePlan(plan); !known {
			warnUnclassifiedPlanType(
				ctx,
				costModelDiagnosticCounts,
				plan,
				"hidden beneath a folded count subtree; classify its cost-model counts",
			)
		}
		for _, child := range plan.GetChildren() {
			validate(child)
		}
	}
	for _, child := range children {
		validate(child)
	}
}
