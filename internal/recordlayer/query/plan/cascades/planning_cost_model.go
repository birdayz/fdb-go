// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
)

// PlanningCostModelLess is the Java-aligned multi-criteria plan comparator,
// with the documented Go-specific criteria called out below.
//
// Returns true if a is strictly preferred over b. The comparison uses
// these ordered tie-breaking criteria. Parenthetical numbers are the stable
// Java-aligned labels used by focused tests and design docs; Go extensions do
// not renumber those labels:
//
//   - Physical plan beats non-physical (#1)
//   - Max cardinality of all data accesses, lower wins (#2)
//   - Fewer normalized residual predicates (#3)
//   - Fewer data access operators: scan + index + covering (#4)
//   - Recursive CTE tie-breaker: DFS beats level-based (#5)
//   - Join-order cost (#15, broadened and hoisted in Go)
//   - IN-plan penalty when IN-values are not SARGs (#6)
//   - Primary scan vs index-scan-with-fetch preference (#7)
//   - In-memory sort count, fewer wins (Go sort-elimination analogue)
//   - Type filter count, fewer wins (#8)
//   - Type filter depth, deeper wins (#9)
//   - Index fetch metrics, fewer non-covering scans/fetches win (#10)
//   - Distinct depth, deeper wins (#11)
//   - Unmatched primary-scan/index key field count, fewer wins (#12)
//   - IN-join source count, more wins (#13)
//   - MAP + PredicatesFilter count, fewer wins (#14)
//   - Nested-loop-join predicate count, more wins (Go extension)
//   - ON EMPTY NULL operation count, fewer wins (#16)
//   - Scalar cost fallback (Go statistics extension)
//   - Plan hash deterministic tie-break (#17)
func PlanningCostModelLess(a, b expressions.RelationalExpression) bool {
	cmp := planningCostModelCompareWith(a, b, nil, nil)
	return cmp < 0
}

// NewPlanningCostModelLess returns a stats-aware cost model comparator
// with no PlanContext (index metadata for cardinality/unmatched-field
// criteria is resolved conservatively). Prefer NewPlanningCostModelLessWithContext.
func NewPlanningCostModelLess(stats properties.StatisticsProvider) func(a, b expressions.RelationalExpression) bool {
	return NewPlanningCostModelLessWithContext(stats, nil)
}

// NewPlanningCostModelLessWithContext returns a stats-aware cost model
// comparator. The returned function uses real record counts (via stats)
// for cardinality estimation and resolves index/primary-key metadata via
// ctx so the criterion-#2 (provable max cardinality) and criterion-#12
// (unmatched primary-scan/index key fields) properties are computed faithfully from the
// CONCRETE plan tree (RFC-069). Pass nil stats for default
// (LeafScanCardinality); pass nil ctx to resolve index metadata
// conservatively (treat indexes as non-unique).
func NewPlanningCostModelLessWithContext(stats properties.StatisticsProvider, ctx PlanContext) func(a, b expressions.RelationalExpression) bool {
	return func(a, b expressions.RelationalExpression) bool {
		return planningCostModelCompareWith(a, b, stats, ctx) < 0
	}
}

// RewritingCostModelLess is the cost model for the REWRITING phase, Java's
// RewritingCostModel.compare():
//  0. Fewer outer joins (a LEFT OUTER select RewriteOuterJoinRule could have
//     rewritten), so its canonical form survives the prune and the merge and
//     push-down rules see it
//  1. Fewer SelectExpressions
//  2. Fewer TableFunctionExpressions
//  3. Fewer normalized residual predicate conjuncts (CNF full-size)
//  4. More predicates at deeper levels (push predicates down)
//  5. Semantic hash tiebreak
//
// Every tier derives through each child group's one final, as Java's do
// (rewriting_cost_model.go). This package-level form compares trees outside a
// planning run, so it also reads a client-built InitialOf child (no final, one
// member); the planner's comparator does not.
func RewritingCostModelLess(a, b expressions.RelationalExpression) bool {
	return (&rewritingComparator{clientTrees: true}).compare(a, b) < 0
}

// comparePredicateCountByLevel ports Java's PredicateCountByLevelProperty.compare.
// Java iterates the FIRST map's SortedMap entries reading getOrDefault(level, 0)
// on the second, but Java's producer is DENSE — every level 0..highest has an
// entry (0 for a non-predicate node) — so iterating a's entries covers all
// levels. Go's producer (rewritingComparator.predCountByLevel) is SPARSE, so the
// faithful and ANTISYMMETRIC form is a single ascending pass over the UNION of
// levels (0..max): absent==0==getOrDefault makes the per-level counts equal
// Java's, and the union stays antisymmetric on the sparse maps Go passes — a
// first-map-only pass would return the same sign in both orientations for e.g.
// {2:1} vs {1:1}, making the REWRITING survivor insertion-order dependent.
// The residual divergence from Java is the highest-level TIEBREAK: because Go's
// map is sparse, maxLevelA/maxLevelB are the highest PREDICATE levels, not
// Java's tree-depth getHighestLevel (dense). Only bites on a full per-level tie;
// closing it (dense producer) flips REWRITING survivors — booked as Finding
// 6-followup.
func comparePredicateCountByLevel(a, b map[int]int) int {
	maxLevelA, maxLevelB := -1, -1
	for k := range a {
		if k > maxLevelA {
			maxLevelA = k
		}
	}
	for k := range b {
		if k > maxLevelB {
			maxLevelB = k
		}
	}
	maxLevel := maxLevelA
	if maxLevelB > maxLevel {
		maxLevel = maxLevelB
	}
	for level := 0; level <= maxLevel; level++ {
		if a[level] != b[level] { // absent == 0 == getOrDefault(level, 0)
			return intCompare(a[level], b[level])
		}
	}
	return intCompare(maxLevelA, maxLevelB)
}

func isSelectExpression(e expressions.RelationalExpression) bool {
	_, ok := e.(*expressions.SelectExpression)
	return ok
}

func isTableFunctionExpression(e expressions.RelationalExpression) bool {
	_, ok := e.(*expressions.TableFunctionExpression)
	return ok
}

func planningCostModelCompareWith(a, b expressions.RelationalExpression, stats properties.StatisticsProvider, ctx PlanContext) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return 1
	}
	if b == nil {
		return -1
	}

	aIsPhysical := isPhysical(a)
	bIsPhysical := isPhysical(b)
	if aIsPhysical && !bIsPhysical {
		return -1
	}
	if !aIsPhysical && bIsPhysical {
		return 1
	}

	opsA := findExpressionsByType(a, stats, ctx)
	opsB := findExpressionsByType(b, stats, ctx)

	if cmp := compareDataAccessMaxCardinality(a, b, opsA, opsB); cmp != 0 {
		return cmp
	}

	residualA := countResidualPredicatesWithContext(a, ctx)
	residualB := countResidualPredicatesWithContext(b, ctx)
	if residualA != residualB {
		return intCompare(residualA, residualB)
	}

	dataAccessA := opsA.scanCount + opsA.indexScanCount + opsA.coveringIndexCount
	dataAccessB := opsB.scanCount + opsB.indexScanCount + opsB.coveringIndexCount
	if dataAccessA != dataAccessB {
		return intCompare(dataAccessA, dataAccessB)
	}

	// Join-order decision (recursive concrete-plan cost). For two join plans with the
	// SAME data-access count, the principled discriminator is the join's TOTAL cost over
	// its concrete tree — it captures driving from the smaller side and index-probing vs
	// re-scanning the larger table. This is Go's substitute for Java's CardinalitiesProperty
	// (which discriminates join orders EARLY, at the cardinality level), so it runs here —
	// before the structural fetch/unmatched/map tie-breakers (#7–#14). A "fewer index scans"
	// fetch heuristic must NOT override a large total-cost difference between join orders
	// (the RFC-069 multiway regression: an index-probe order lost to a full-scan order on
	// fetch count despite being far cheaper). It self-gates to join-wrapper pairs; non-join
	// comparisons fall straight through (RFC-069).
	// Recursive-CTE DECOMPOSITION choice (DFS join vs level union) runs
	// BEFORE join-order costing: the two candidates are different
	// algorithms over different subtrees, not two orders of one join —
	// outside compareJoinOrdering's jurisdiction. Pre-RFC-186 §2D the
	// concrete walk priced both recursive roots transparently (equal) and
	// abstained here by accident; the HintCost dispatch made it
	// discriminate across the decompositions' non-comparable children and
	// steal the choice from this comparison (the RecursiveCTE plan-shape
	// pin caught the flip). Jurisdiction, not ordering luck, now encodes
	// the precedence.
	if cmp := compareRecursiveCTE(a, b); cmp != 0 {
		return cmp
	}

	if cmp := compareJoinOrdering(a, b, stats, ctx); cmp != 0 {
		return cmp
	}

	if cmp := compareInPlan(a, b, opsA, opsB); cmp != 0 {
		return cmp
	}

	if ctx != nil {
		if cmp := compareVectorIndexEnginePreference(a, b, ctx.GetPlannerConfiguration().VectorIndexEnginePreference); cmp != 0 {
			return cmp
		}
	}

	if cmp := comparePrimaryScanVsIndexScan(a, b, opsA, opsB, indexScanPreferenceOf(ctx)); cmp != 0 {
		return cmp
	}

	// Reject a redundant in-memory sort HERE — before every sort-blind
	// structural rung below (typeFilterCount/Depth, fetch metrics,
	// distinctDepth, unmatchedFieldCount, inJoinCount, mapFilter). Go's
	// RecordQueryInMemorySortPlan is a read-side extension Java has no cost
	// rung for at all: Java eliminates a redundant sort STRUCTURALLY
	// (RemoveSortRule), before its PlanningCostModel ever runs, so a
	// "Sort(X)" candidate never competes against a sort-free "X" sibling in
	// Java's memo in the first place. Promoting this rung to fire as soon as
	// cardinality/residuals/data-access-count/join-ordering/IN-plan/
	// primary-vs-index all TIE is the cost-time analog of that structural
	// elimination: once two candidates have done provably the same amount of
	// "real" work, the one carrying an extra full materializing sort is
	// strictly worse, full stop — no structural rung below should ever get a
	// chance to prefer the sorted candidate on some unrelated axis. This is a
	// pure lexicographic REORDER (the rung's own comparison is unchanged,
	// only its position moves earlier), so it cannot introduce a
	// transitivity violation: an ordinal comparator built by lexicographic
	// composition of total-preorder criteria is transitive regardless of
	// criterion order.
	if opsA.inMemorySortCount != opsB.inMemorySortCount {
		return intCompare(opsA.inMemorySortCount, opsB.inMemorySortCount)
	}

	if cmp := comparePostSortStructuralRungs(a, b, opsA, opsB); cmp != 0 {
		return cmp
	}

	return compareScalarAndHashFallback(a, b, stats)
}

func compareDataAccessMaxCardinality(a, b expressions.RelationalExpression, opsA, opsB expressionCounts) int {
	// Criterion #2: max cardinality of all data accesses — lower wins.
	// Unknown (-1) loses to known.
	//
	// OUTER GUARD (Java PlanningCostModel: the whole-plan max-cardinality gate
	// around the data-access-cardinality criterion): only consult the
	// data-access maxima when the PROVEN WHOLE-PLAN max cardinality of at least
	// one side is known. When both whole-plan maxima are unknown but a data
	// access is provably bounded (e.g. an InUnion/Explode over point lookups,
	// where the bounded access sits under an unbounded multiplier), Java
	// abstains here rather than ranking on the data-access maximum — the
	// bounded access does not bound the plan's output. Go used to skip this
	// gate and rank anyway.
	if wholePlanMaxCardinalityKnown(a) || wholePlanMaxCardinalityKnown(b) {
		cardA := opsA.maxDataAccessCardinality
		cardB := opsB.maxDataAccessCardinality
		if cardA >= 0 || cardB >= 0 {
			if cardA < 0 {
				return 1 // a unknown, b known — b wins
			}
			if cardB < 0 {
				return -1 // a known, b unknown — a wins
			}
			if cardA != cardB {
				if cardA < cardB {
					return -1
				}
				return 1
			}
		}
	}
	return 0
}

func comparePostSortStructuralRungs(a, b expressions.RelationalExpression, opsA, opsB expressionCounts) int {
	if opsA.typeFilterCount != opsB.typeFilterCount {
		return intCompare(opsA.typeFilterCount, opsB.typeFilterCount)
	}

	// Structural depth tiebreaks (typeFilterDepth/fetchDepth/distinctDepth) are
	// SORT-INVARIANT (RFC-190 190.2): concretePlanDepth treats an in-memory sort
	// as transparent, so a redundant InMemorySort no longer inflates a
	// descendant's measured depth relative to a sort-elided sibling — the two
	// plans' depths are measured from the SAME effective root regardless of
	// which one happens to carry a sort. That, plus the promoted
	// inMemorySortCount rung above (which now guarantees every rung from here
	// down only ever compares candidates with an EQUAL sort count), was the
	// fix for the non-transitive 3-cycle a per-rung sort gate used to paper
	// over (a gated rung decided a sort-free pair outright but was skipped
	// whenever one side carried a sort, handing the decision to a later
	// ungated rung — two different rungs governing "the same slot" for
	// different pairs of the same plans). These three depth rungs, the
	// fetch/unmatchedFieldCount rungs, and the map/filter node-count rung
	// below are therefore all UNGATED.
	typeFilterDepthA := javaExpressionDepth(costExprDepth(a, matchTypeFilter))
	typeFilterDepthB := javaExpressionDepth(costExprDepth(b, matchTypeFilter))
	if typeFilterDepthA != typeFilterDepthB {
		return intCompare(typeFilterDepthB, typeFilterDepthA)
	}

	if opsA.indexScanCount+opsA.coveringIndexCount > 0 &&
		opsB.indexScanCount+opsB.coveringIndexCount > 0 {
		fetchA := opsA.indexScanCount + opsA.fetchCount
		fetchB := opsB.indexScanCount + opsB.fetchCount
		if fetchA != fetchB {
			return intCompare(fetchA, fetchB)
		}
		// Depth rung — sort-invariant, ungated (see the type-filter-depth
		// comment above); the fetch-COUNT rungs are also ungated.
		fetchDepthA := javaExpressionDepth(costExprDepth(a, matchFetch))
		fetchDepthB := javaExpressionDepth(costExprDepth(b, matchFetch))
		if fetchDepthA != fetchDepthB {
			return intCompare(fetchDepthA, fetchDepthB)
		}
		if opsA.fetchCount != opsB.fetchCount {
			return intCompare(opsA.fetchCount, opsB.fetchCount)
		}
	}

	// Depth rung — sort-invariant, ungated (see the type-filter-depth comment
	// above).
	distinctDepthA := javaExpressionDepth(costExprDepth(a, matchDistinct))
	distinctDepthB := javaExpressionDepth(costExprDepth(b, matchDistinct))
	if distinctDepthA != distinctDepthB {
		return intCompare(distinctDepthB, distinctDepthA)
	}

	// A sort adds no unmatched index fields, so this count is already
	// sort-invariant across an elided/sorted pair — ungated.
	if opsA.unmatchedFieldCount != opsB.unmatchedFieldCount {
		return intCompare(opsA.unmatchedFieldCount, opsB.unmatchedFieldCount)
	}

	if opsA.inJoinCount != opsB.inJoinCount {
		return intCompare(opsB.inJoinCount, opsA.inJoinCount)
	}

	// Structural node-count tiebreak (RFC-190 190.2: ungated, matching Java's
	// unconditional countSimpleOps). Any concern about a sort-elided sibling
	// carrying a pushdown-SPLIT residual (one filter node → two) winning
	// against a sorted-but-unsplit plan is moot here: by this point
	// opsA.inMemorySortCount == opsB.inMemorySortCount is GUARANTEED (the
	// promoted inMemorySortCount rung above already returned if they
	// differed), so this rung only ever compares two candidates with the
	// SAME sort count — the split-vs-sort interaction the old gate worried
	// about cannot arise here anymore.
	mapFilterA := opsA.mapCount + opsA.predicatesFilterCount
	mapFilterB := opsB.mapCount + opsB.predicatesFilterCount
	if mapFilterA != mapFilterB {
		return intCompare(mapFilterA, mapFilterB)
	}

	if opsA.nljPredicateCount != opsB.nljPredicateCount {
		return intCompare(opsB.nljPredicateCount, opsA.nljPredicateCount)
	}

	// Fall back to the scalar cost model when all multi-criteria tie.
	// This avoids the hash tiebreak picking semantically broken plans
	// (see D-4 wiring investigation). The scalar model's per-operator
	// cost formulas discriminate between plans that look identical to
	// the ordinal criteria.
	//
	// The redundant-in-memory-sort rejection that used to sit HERE (just
	// before this scalar fallback) is now promoted — see the
	// inMemorySortCount rung right after comparePrimaryScanVsIndexScan,
	// above — so it runs before the sort-blind structural rungs instead of
	// after them (RFC-190 190.2).

	// Fewer ON EMPTY NULL operations wins (Java PlanningCostModel: the last
	// ordinal rung before the planHash tiebreak). This is a structural count
	// criterion, so it sits with the other ordinal rungs — before Go's
	// statistics scalar-cost extension and the final hash tiebreak.
	if opsA.numDefaultOnEmpty != opsB.numDefaultOnEmpty {
		return intCompare(opsA.numDefaultOnEmpty, opsB.numDefaultOnEmpty)
	}
	return 0
}

func compareScalarAndHashFallback(a, b expressions.RelationalExpression, stats properties.StatisticsProvider) int {
	// Statistics-driven scalar cost — a Go EXTENSION in the tiebreak
	// slot. Java's PlanningCostModel is purely heuristic (ordinal rungs
	// ending in a planHash tiebreak; no statistics rung exists), so this
	// discriminator sits before the hash tiebreak rather than mirroring
	// a Java rung. NOT a prune-to-1 workaround: retiring it (WS-P stage
	// (d) probe) regressed genuine selectivity decisions (equality-index
	// preference, vector outer-limit folding).
	costA := properties.EstimateCostWith(a, stats)
	costB := properties.EstimateCostWith(b, stats)
	if costA.Less(costB) {
		return -1
	}
	if costB.Less(costA) {
		return 1
	}

	hashA := costExprHash(a)
	hashB := costExprHash(b)
	if hashA != hashB {
		if hashA < hashB {
			return -1
		}
		return 1
	}

	return 0
}

func isPhysical(e expressions.RelationalExpression) bool {
	_, ok := e.(physicalPlanExpression)
	return ok
}

// wholePlanMaxCardinalityKnown reports whether the PROVEN whole-plan max
// cardinality of e is known — Java's cardinalities().evaluate(e).getMaxCardinality()
// gate. Computed from e's children's plan properties (computeCardinalities);
// falls back to unknown (guard fails → abstain) when e is not a physical plan
// or its children's properties are unavailable, which is the conservative
// direction (matches Java abstaining when the whole-plan bound is unknown).
func wholePlanMaxCardinalityKnown(e expressions.RelationalExpression) bool {
	ph, ok := e.(physicalPlanExpression)
	if !ok {
		return false
	}
	plan := ph.GetRecordQueryPlan()
	if plan == nil {
		return false
	}
	return !computeCardinalities(ph, plan).GetMaxCardinality().IsUnknown()
}

func intCompare(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
