// Portions derived from FoundationDB Record Layer (CardinalitiesProperty.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package properties is Cascades' per-RelationalExpression
// derived-property machinery — the "decision support" the planner uses
// to pick a single best plan from an equivalence class of equivalent
// expressions.
//
// Cost model (this file): per RFC-024 the Go cost model is Go-native
// (NOT hash-identical to Java) — the goal is "pick a sensible cheaper
// plan among the rule-generated alternatives", not "match Java's
// plan-cache key bit-for-bit". Cost covers cardinality + a
// per-operator CPU heuristic; the package's other files derive the
// remaining per-expression properties (ordering, cardinalities,
// comparisons, record types, plan-partition properties, …), each
// modeled on its counterpart in Java's `properties/` package.
//
// Design choices captured:
//
//   - Cost is computed on demand by walking the expression tree, NOT
//     attached to expressions. Java caches cost on the equivalence
//     class; Go re-computes per call, with per-call memoisation on the
//     walks that revisit shared sub-References (estimateCostMemoised /
//     BestRefCostWith / BestMemberCostWith).
//
//   - Sub-Reference recursion in EstimateCostWith picks the FIRST
//     exploratory member's cost, not the cheapest, and falls back to
//     the first final member only for a finals-only pinned Reference.
//     Two reasons: (a) recursion
//     through the cheapest is well-defined for a DAG but exponential
//     without memoisation; (b) exploration rules only ADD members —
//     Reference.Insert appends, the original input expression stays at
//     index 0 — so this costs the unoptimised sub-tree consistently
//     across siblings, which is what "compare members at THIS
//     Reference" wants. Caveat: index 0 is stable under rule yields
//     but NOT under RFC-037 cross-group memo merges, which re-point
//     the canonical member list — see FuzzCostSanity for the
//     consequence (first-member cost of an unchanged parent can shift
//     after a merge). The planner's winner stamping + selector-driven
//     extraction (ExtractBestPlanFromSelector) is the production path
//     that avoids re-costing; when child costing moves to winner-based
//     (BestMemberCostWith), the best-cost monotonicity pin comes back
//     (RFC-175 §2 A2).
//
//   - Tunable constants are package-level. Calibration target: a
//     Filter under a Sort should beat a Sort under a Filter
//     (push-Filter-through-Sort = cheaper);
//     Union of cheap children should beat Intersection (the latter
//     scans every child end-to-end).
package properties

import (
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
)

// costWalk carries the per-call memo + recursion-stack guard for the
// best-member cost walk. The memo is per-call (never persisted), so it
// cannot outlive a union-find merge that mutates a survivor's member
// set — there is no cross-call staleness to invalidate.
type costWalk struct {
	memo    map[*expressions.Reference]Cost
	visited map[*expressions.Reference]bool
	bounds  *boundsWalk
	stats   StatisticsProvider
}

func newCostWalk(stats StatisticsProvider) *costWalk {
	if stats == nil {
		stats = DefaultStatistics{}
	}
	return &costWalk{
		memo:    make(map[*expressions.Reference]Cost),
		visited: make(map[*expressions.Reference]bool),
		bounds:  newBoundsWalk(),
		stats:   stats,
	}
}

// exprCost costs a specific expression, recursing into each child
// Reference at its best member (refCost). A shared sub-product reached
// through multiple parents within one walk is costed once (memo hit on
// refCost), so the walk is O(N+K), not O(N*K).
func (w *costWalk) exprCost(e expressions.RelationalExpression) Cost {
	if e == nil {
		return Cost{}
	}
	qs := e.GetQuantifiers()
	childCosts := make([]Cost, len(qs))
	childBounds := make([]Cardinalities, len(qs))
	for i, q := range qs {
		ref := q.GetRangesOver()
		childCosts[i] = w.refCost(ref)
		childBounds[i] = w.bounds.refBounds(ref)
	}
	return localCost(e, childCosts, childBounds, w.stats)
}

// refCost returns the cost of ref's BEST member, memoised. Defensive
// cycle break returns the "unknown sub-tree" cost without memoising
// (a partial result must not be cached as final).
func (w *costWalk) refCost(ref *expressions.Reference) Cost {
	if ref == nil {
		return Cost{Cardinality: LeafScanCardinality}
	}
	if c, ok := w.memo[ref]; ok {
		return c
	}
	if w.visited[ref] {
		return Cost{Cardinality: LeafScanCardinality}
	}
	members := ref.AllMembers()
	if len(members) == 0 {
		c := Cost{Cardinality: LeafScanCardinality}
		w.memo[ref] = c
		return c
	}
	w.visited[ref] = true
	best := w.exprCost(members[0])
	for _, m := range members[1:] {
		if c := w.exprCost(m); c.Less(best) {
			best = c
		}
	}
	delete(w.visited, ref)
	w.memo[ref] = best
	return best
}

// localCost computes the cost of expression e given precomputed child
// costs. Switch-on-type rather than virtual dispatch — keeps the cost
// formulas in one place where a calibration shift can adjust them all
// together. Adding a new RelationalExpression concrete type requires
// adding a switch arm here; the default branch falls back to a
// pessimistic estimate so unknown operators don't crash the planner.
//
// `stats` drives the leaf-scan cardinality. For unioned record types
// the cardinality is summed (Union semantics); single-type scans
// query directly. Empty record-type list (a "scan everything") falls
// back to LeafScanCardinality — caller's responsibility to attach
// metadata for that case.
// The returned Cost's Cardinality is CLAMPED into the interval the property
// layer proves for e (RFC-195). The clamp sits HERE, at the dispatch, so it
// applies to the logical switch arms below and to the physical CostHinter
// default arm ALIKE — symmetry is not a nicety, it is what preserves
// localCost's contract that a physical wrapper hints a cost equivalent to or
// lower than its logical operator. Clamping only the physical side would floor
// a physical Distinct over an exactly-one-row child to 1 while
// LogicalDistinctExpression kept 0.7, inverting cost-driven extraction on
// exactly the shapes this clamp exists to fix.
func localCost(e expressions.RelationalExpression, child []Cost, childBounds []Cardinalities, stats StatisticsProvider) Cost {
	bounds := provenCardinalities(e, childBounds)
	// An operator whose CPU derives from its own OUTPUT cardinality must see the
	// clamped value BEFORE computing that term, or the emitted Cost carries CPU
	// computed from a cardinality it no longer reports. CostWithinBounds is the
	// shared dispatch that decides which of the two paths applies.
	return CostWithinBounds(e, child, bounds, stats, func() Cost {
		return localCostUnclamped(e, child, stats)
	})
}

// localCostUnclamped is the raw per-operator formula table. Callers want
// localCost; this is split out only so the clamp has exactly one application
// point rather than one per switch arm.
func localCostUnclamped(e expressions.RelationalExpression, child []Cost, stats StatisticsProvider) Cost {
	sumCPU := 0.0
	for _, c := range child {
		sumCPU += c.CPU
	}

	switch ex := e.(type) {

	case *expressions.FullUnorderedScanExpression:
		return localCostFullUnorderedScan(ex, stats)

	case *expressions.LogicalFilterExpression:
		return localCostFilter(ex, child, sumCPU)

	case *expressions.LogicalSortExpression:
		if len(child) == 0 {
			return Cost{}
		}
		in := child[0].Cardinality
		// N log N sort work plus child's own CPU. Empty-key Sort still
		// costs N (the operator visits every row), but with log2(1)=0
		// would otherwise drop to zero — clamp the log term to 1 so
		// the sort isn't free for tiny inputs.
		logN := math.Max(1, math.Log2(math.Max(2, in)))
		return Cost{Cardinality: in, CPU: sumCPU + in*SortCPU*logN}

	case *expressions.LogicalDistinctExpression:
		if len(child) == 0 {
			return Cost{}
		}
		in := child[0].Cardinality
		return Cost{
			Cardinality: in * DistinctSelectivity,
			CPU:         sumCPU + in*DistinctCPU,
		}

	case *expressions.LogicalTypeFilterExpression:
		if len(child) == 0 {
			return Cost{}
		}
		in := child[0].Cardinality
		return Cost{
			Cardinality: in * TypeFilterSelectivity,
			CPU:         sumCPU + in*TypeFilterCPU,
		}

	case *expressions.LogicalUnionExpression:
		// Union concatenates children — output cardinality is the sum;
		// CPU is each child's CPU plus a small per-output-row penalty
		// for the merge work.
		sumCard := 0.0
		for _, c := range child {
			sumCard += c.Cardinality
		}
		return Cost{Cardinality: sumCard, CPU: sumCPU + sumCard*UnionCPU}

	case *expressions.LogicalIntersectionExpression:
		return localCostIntersection(child, sumCPU)

	case *expressions.SelectExpression:
		return localCostSelect(ex, child, sumCPU)

	case *expressions.GroupByExpression:
		if len(child) == 0 {
			return Cost{}
		}
		in := child[0].Cardinality
		// GroupBy output cardinality is estimated as DistinctSelectivity
		// of the input (same heuristic as Distinct — we don't know the
		// actual group count). CPU: scan all input rows + per-row
		// aggregate computation.
		return Cost{
			Cardinality: in * DistinctSelectivity,
			CPU:         sumCPU + in*DistinctCPU,
		}

	case *expressions.InsertExpression, *expressions.UpdateExpression, *expressions.DeleteExpression:
		if len(child) == 0 {
			return Cost{}
		}
		in := child[0].Cardinality
		// DML emits the same number of rows it consumed (one effect
		// per input row); CPU dominated by the per-row write.
		return Cost{Cardinality: in, CPU: sumCPU + in*WriteCPU}

	default:
		return localCostDefault(e, child, sumCPU, stats)
	}
}

// localCostFullUnorderedScan is the scan arm of localCostUnclamped.
func localCostFullUnorderedScan(ex *expressions.FullUnorderedScanExpression, stats StatisticsProvider) Cost {
	// A scan over multiple record types emits the SUM of their
	// per-type cardinalities. An EMPTY list means "every type", and asks
	// the provider for the whole store — see the branch below.
	// CPU = card·ScanCPU: reading N rows costs ~N (sequential I/O).
	// This is load-bearing for join ordering (RFC-041): a scan that
	// reported CPU=0 made the nested-loop join cost order-symmetric
	// (cost(A⋈B)==cost(B⋈A)), so the cost model could not pick the
	// drive-from-smaller order. With a per-row scan cost, NLJ's
	// "read outer once" term (outerCard·ScanCPU rolled up via the
	// outer child's CPU) makes driving from the smaller side cheaper.
	types := ex.GetRecordTypes()
	if len(types) == 0 {
		// An EMPTY type list means "scan every type in the store"
		// (full_unordered_scan.go), so the honest cardinality is the whole
		// store — and that is exactly what the EMPTY record type name asks
		// a provider for. Answering with the LeafScanCardinality constant
		// instead is not merely imprecise once real statistics exist, it
		// INVERTS — though not in the direction the first version of this
		// comment claimed. One provider prices the whole plan, so a universal
		// scan and a typed sibling always come from the same map and the
		// store total is >= any member. The reachable failure is a store
		// LARGER than LeafScanCardinality: the constant then makes a scan of
		// EVERY type look cheaper than a scan of ONE of them, which is not
		// imprecise but impossible, and the planner acts on it.
		//
		// Byte-identical under DefaultStatistics and under MapStatistics
		// with the default fallback, both of which answer an unknown name
		// with LeafScanCardinality. Only a provider that actually knows the
		// store's size behaves differently, which is the point.
		all := stats.RecordTypeCardinality("")
		return Cost{Cardinality: all, CPU: all * ScanCPU}
	}
	total := 0.0
	for _, name := range types {
		total += stats.RecordTypeCardinality(name)
	}
	return Cost{Cardinality: total, CPU: total * ScanCPU}
}

// localCostIntersection is the intersection arm of localCostUnclamped.
func localCostIntersection(child []Cost, sumCPU float64) Cost {
	if len(child) == 0 {
		return Cost{}
	}
	// Intersection output cardinality is bounded by the smallest
	// child (every output row must be present in every input).
	// Work is roughly proportional to scanning every child end-to-
	// end (sumCard) — even the pruning cases require touching
	// each input row at least once.
	minCard := child[0].Cardinality
	sumCard := child[0].Cardinality
	for _, c := range child[1:] {
		if c.Cardinality < minCard {
			minCard = c.Cardinality
		}
		sumCard += c.Cardinality
	}
	return Cost{Cardinality: minCard, CPU: sumCPU + sumCard*IntersectionCPU}
}

// localCostFilter is the filter arm of localCostUnclamped.
func localCostFilter(ex *expressions.LogicalFilterExpression, child []Cost, sumCPU float64) Cost {
	if len(child) == 0 {
		return Cost{}
	}
	in := child[0].Cardinality
	// One unit of selectivity per predicate (capped at the
	// per-Filter floor). Two ANDed predicates cut more than one;
	// the per-predicate exponent matches Java's heuristic.
	numPreds := len(ex.GetPredicates())
	if numPreds == 0 {
		numPreds = 1
	}
	sel := math.Pow(FilterSelectivity, float64(numPreds))
	return Cost{
		Cardinality: in * sel,
		CPU:         sumCPU + in*FilterCPU*float64(numPreds),
	}
}

// localCostSelect is the select arm of localCostUnclamped.
func localCostSelect(ex *expressions.SelectExpression, child []Cost, sumCPU float64) Cost {
	if len(child) == 0 {
		return Cost{}
	}
	// Cross-product of children (FROM-list semantic), then filter
	// selectivity per WHERE predicate. SELECT is the only operator
	// in this cost table with > 1 child whose cardinality
	// multiplies.
	product := 1.0
	for _, c := range child {
		product *= c.Cardinality
	}
	numPreds := len(ex.GetPredicates())
	sel := 1.0
	if numPreds > 0 {
		sel = math.Pow(FilterSelectivity, float64(numPreds))
	}
	out := product * sel
	return Cost{Cardinality: out, CPU: sumCPU + product*SelectCPU}
}

// localCostDefault is the default arm of localCostUnclamped.
func localCostDefault(e expressions.RelationalExpression, child []Cost, sumCPU float64, stats StatisticsProvider) Cost {
	// Optional CostHinter override — opaque wrappers (e.g.
	// physical-plan adapters) can supply their own cost via
	// HintCost(child) without forcing properties.localCost to
	// know about every concrete type. Wrappers around physical
	// plans should hint a cost equivalent to or lower than the
	// corresponding logical operator so cost-driven extraction
	// prefers the physical plan.
	if hinter, ok := e.(CostHinter); ok {
		return hinter.HintCost(child, stats)
	}
	// Unknown operator — pessimistic. Drives the planner toward
	// known-cost shapes when alternatives exist. Safe because the
	// default doesn't underestimate any concrete operator.
	in := LeafScanCardinality
	if len(child) > 0 {
		in = child[0].Cardinality
	}
	return Cost{Cardinality: in, CPU: sumCPU + in}
}
