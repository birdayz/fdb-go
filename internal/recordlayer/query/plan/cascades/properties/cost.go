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

// Tunable constants. Calibrated to give plausible orderings for the
// default rule sets (DefaultExpressionRules + the PLANNING-phase
// rules); not measured against real workloads.
const (
	// LeafScanCardinality is the cardinality estimate for a
	// FullUnorderedScan. Without table statistics the planner can't
	// know the row count; a fixed large constant keeps per-plan
	// comparison picking the plan with fewer / cheaper post-scan
	// operators.
	LeafScanCardinality = 1e6

	// FilterSelectivity is the fraction of rows a Filter retains by
	// default. 0.5 is a common heuristic when no per-predicate
	// selectivity is known.
	FilterSelectivity = 0.5

	// RangeSelectivity is the fraction of rows a range predicate
	// (col > X, col < Y, BETWEEN) retains. 0.33 assumes roughly
	// one-third of the value domain is selected.
	RangeSelectivity = 0.33

	// EqualityBoundSelectivity is the fraction of rows an EQUALITY index-scan
	// bound (col = X) retains. A point match selects far fewer rows than a range,
	// so this MUST be < RangeSelectivity — otherwise the cost model treats an
	// equality probe as less selective than a range probe and picks the wrong
	// index (RFC-164 COST-SELECTIVITY). It is deliberately distinct from
	// FilterSelectivity (0.5, the generic residual-Filter heuristic): a residual
	// filter of unknown form may keep half the rows, but an indexed equality bound
	// is a point lookup. The invariant EqualityBoundSelectivity < RangeSelectivity
	// is pinned by TestCostSelectivity_EqualityBeatsRange.
	EqualityBoundSelectivity = 0.1

	// DistinctSelectivity is the fraction of rows Distinct retains
	// (i.e. the assumed unique rate). 0.7 means 30% of input rows are
	// duplicates of an earlier row.
	DistinctSelectivity = 0.7

	// TypeFilterSelectivity is the fraction of rows a TypeFilter
	// retains. 0.5 is a rough "two type universes" assumption.
	TypeFilterSelectivity = 0.5

	// Per-operator CPU constants. CPU is in row-equivalent units so
	// cardinality and CPU share a scale (Total = Cardinality + CPU).
	FilterCPU       = 0.1
	ProjectionCPU   = 0.05
	SortCPU         = 0.15 // multiplied by N * log2(N) for Nlog(N) sort
	DistinctCPU     = 1.5
	TypeFilterCPU   = 0.05
	UnionCPU        = 0.1
	IntersectionCPU = 1.0
	SelectCPU       = 0.5
	WriteCPU        = 1.0
	// FetchCPU is the cost of ONE ISOLATED random single-key round trip: a
	// Get, or a GetRange bound to exactly one row when that call is NOT
	// amortized across a shared streaming iterator returning many rows.
	// Two executor paths verified to have this exact shape:
	//   - RecordQueryFetchFromPartialRecordPlan: split_helper.go's
	//     loadWithSplit reads one record-prefix range per index
	//     entry (the common unsplit-record case), called once per resolved
	//     entry with NO batching across entries (flat_map_cursor.go's own
	//     comment: "Go simplification: no async pipelining").
	//   - A full-PK or full-unique-index EQUALITY point-probe reached as an
	//     ISOLATED probe (a FlatMap's per-outer-row inner, or a standalone
	//     `WHERE pk = ?`): key_value_cursor.go's initIterator issues its OWN
	//     tx.GetRange bound to that one row, and flatMapCursor.OnNext opens a
	//     FRESH inner cursor per outer row via ExecutePlan with no
	//     cross-row pipelining (same file/comment as above) — so this
	//     GetRange is exactly as isolated, unbatched, and unamortized as the
	//     Fetch's Get. Charging the AMORTIZED sequential-scan rate (ScanCPU,
	//     below) for it was pricing the same physical round trip two
	//     different ways depending on which plan node issued it.
	FetchCPU = 1.5
	// PhysicalRangeSeekCost is the fixed setup charged for each additional
	// physical range opened by one logical equality leaf. The first range is
	// already represented by the leaf's existing fetch/scan work; plural range
	// sets add this unit for every subsequent seek. It deliberately matches the
	// isolated-round-trip rate rather than the amortized per-row ScanCPU rate.
	PhysicalRangeSeekCost = FetchCPU
	// StreamingAggCPU is cheaper than DistinctCPU (no hash table, pre-sorted input).
	StreamingAggCPU = 1.2
	// ScanCPU is the AMORTIZED per-row cost of a genuine multi-row streaming
	// range read (a full table/index scan, or any bound that leaves more
	// than one row un-eliminated): the single tx.GetRange call's
	// round-trip cost is spread over however many rows the SAME call
	// streams back, so each row's marginal cost is small. This is NOT the
	// rate for an isolated single-row probe — see FetchCPU. Kept < FilterCPU
	// so a bare scan is never costed as a filtered scan.
	ScanCPU = 0.05

	// IterationOverhead is the fixed per-outer-row cost a dependent (FlatMap)
	// join pays to RE-EXECUTE its inner once per outer row: open the inner
	// cursor, initialize the range read, and bind the correlation. A 200-row
	// driver pays 10x the per-iteration overhead of a 20-row driver, so this term
	// expresses the genuine "drive the nested loop from the SMALLER side"
	// preference among two full-scan drivers — the case where Java's
	// CardinalitiesProperty (Go's criterion #2) ABSTAINS because both roots are
	// unbounded/unknown. It is a Go-only STATS read-side extension (RFC-041/042),
	// NOT a Java port: it lives only inside the Go-only compareJoinOrdering cost
	// path (flatMapCost), never in criterion #2. Sized as a TIE-BREAKER — small
	// enough never to flip a clear cardinality/total-cost winner, large enough to
	// tip a genuinely-close join-order tie toward fewer inner re-executions.
	// 0.1 == FilterCPU: one extra row-equivalent of setup per iteration.
	IterationOverhead = 0.1

	// MaxFiniteHeuristic is the saturation ceiling for planner-only arithmetic.
	// It is intentionally far below MaxFloat64 so adding two saturated Cost
	// axes remains finite and the total-cost preorder never sees NaN or Inf.
	MaxFiniteHeuristic = float64(math.MaxInt64)
)

// Cost is a Go-native heuristic cost: a cardinality estimate plus a
// CPU estimate. Lower is cheaper.
//
// Both axes are in "logical row" units so Total = Cardinality + CPU
// is well-formed. The heuristic does NOT model wall-clock time and
// does NOT match Java's cost model bit-for-bit — per RFC-024 we're
// free to pick a Go-native shape.
type Cost struct {
	// Cardinality is the estimated number of rows this expression
	// emits when executed.
	Cardinality float64

	// CPU is the estimated row-equivalent CPU work to produce those
	// rows, summed over the sub-tree (children's CPU is rolled up
	// into parents).
	CPU float64
}

// SaturatingHeuristicAdd adds non-negative planner heuristics without
// producing NaN or infinity. Invalid or overflowing inputs conservatively
// saturate to MaxFiniteHeuristic.
func SaturatingHeuristicAdd(a, b float64) float64 {
	if math.IsNaN(a) || math.IsNaN(b) || math.IsInf(a, 0) || math.IsInf(b, 0) || a < 0 || b < 0 {
		return MaxFiniteHeuristic
	}
	if a >= MaxFiniteHeuristic || b >= MaxFiniteHeuristic-a {
		return MaxFiniteHeuristic
	}
	return a + b
}

// SaturatingHeuristicMultiply multiplies non-negative planner heuristics
// without producing NaN or infinity.
func SaturatingHeuristicMultiply(a, b float64) float64 {
	if math.IsNaN(a) || math.IsNaN(b) || math.IsInf(a, 0) || math.IsInf(b, 0) || a < 0 || b < 0 {
		return MaxFiniteHeuristic
	}
	if a == 0 || b == 0 {
		return 0
	}
	if a >= MaxFiniteHeuristic || b >= MaxFiniteHeuristic/a {
		return MaxFiniteHeuristic
	}
	return a * b
}

// Total returns the comparator-friendly total cost as
// Cardinality + CPU.
func (c Cost) Total() float64 { return c.Cardinality + c.CPU }

// Less reports whether c is strictly cheaper than other under the
// current cost model. Tie-break on cardinality alone (smaller wins on
// equal Total) so a deterministic ordering exists for fuzz-pinned
// cost monotonicity.
func (c Cost) Less(other Cost) bool {
	ct := c.Total()
	ot := other.Total()
	if ct != ot {
		return ct < ot
	}
	return c.Cardinality < other.Cardinality
}

// StatisticsProvider is the planner's hook for table-level cardinality
// statistics. Returns the estimated row count for a given record type
// name. Implementations:
//
//   - DefaultStatistics — every record type returns LeafScanCardinality.
//     Used when no real stats are available.
//   - Catalog-backed (future) — reads `COUNT` index counters from the
//     RecordMetaData for the queried record store.
//   - Test stubs — return programmable per-name values to drive
//     calibration tests.
//
// Implementations must be safe for concurrent calls (the planner may
// query the same provider from multiple goroutines).
type StatisticsProvider interface {
	// RecordTypeCardinality returns the estimated row count for
	// `recordTypeName`. Returns LeafScanCardinality if the record
	// type is unknown — implementations should NOT return zero or
	// negative values.
	RecordTypeCardinality(recordTypeName string) float64
}

// DefaultStatistics returns LeafScanCardinality for every record type.
// Use this as a baseline when no real statistics are available.
type DefaultStatistics struct{}

// RecordTypeCardinality always returns LeafScanCardinality.
func (DefaultStatistics) RecordTypeCardinality(_ string) float64 {
	return LeafScanCardinality
}

// FixedStatistics returns a fixed cardinality for every record type.
// Useful in tests that want a non-default scan cost.
type FixedStatistics struct {
	Cardinality float64
}

// RecordTypeCardinality returns the configured fixed value.
func (s FixedStatistics) RecordTypeCardinality(_ string) float64 {
	return s.Cardinality
}

// MapStatistics returns per-record-type cardinalities from a map,
// falling back to a default for unknown names.
//
// Fallback semantics: zero or negative means "use LeafScanCardinality
// (the package default)"; any positive value is used as-is. A
// caller who wants 0 as the actual fallback should use FixedStatistics{0}
// instead — MapStatistics treats 0 as "no fallback configured" to
// avoid silent zero-cardinality bugs (a zero scan cardinality would
// make every plan score zero and break cost-driven extraction).
type MapStatistics struct {
	// PerType maps record-type name → estimated cardinality.
	PerType map[string]float64
	// Fallback returned for names not present in PerType. ≤ 0
	// means "no fallback configured" — the package default
	// (LeafScanCardinality) is substituted.
	Fallback float64
}

// RecordTypeCardinality returns PerType[name] if present and > 0,
// otherwise Fallback when > 0, otherwise LeafScanCardinality.
// Zero counts are clamped to 1 to avoid zero-cost plans that break
// cost-driven plan selection.
func (s MapStatistics) RecordTypeCardinality(name string) float64 {
	if c, ok := s.PerType[name]; ok {
		if c > 0 {
			return c
		}
		return 1
	}
	if s.Fallback > 0 {
		return s.Fallback
	}
	return LeafScanCardinality
}

// EstimateCost walks the expression tree rooted at e and returns the
// aggregated Cost estimate using DefaultStatistics. Equivalent to
// EstimateCostWith(e, DefaultStatistics{}).
//
// Sub-Reference recursion picks the first member's cost (see package
// doc for rationale).
//
// Returns the zero Cost on nil input.
//
// Cost is rolled UP from children: a parent's CPU includes each
// child's CPU plus the parent's own work. Cardinality is the parent
// operator's own emit count (NOT a sum of children unless the operator
// produces a union of child rows).
func EstimateCost(e expressions.RelationalExpression) Cost {
	return EstimateCostWith(e, DefaultStatistics{})
}

// EstimateCostWith is EstimateCost driven by the provided
// StatisticsProvider. Scan operators query the provider for
// per-record-type cardinality; all other operators use the default
// per-operator constants.
//
// Sub-Reference recursion picks the FIRST exploratory member's cost, falling
// back to the first final member only for a finals-only Reference (see package
// doc). This is the cost used by GetBest / winner extraction / stage
// advancement; keeping it exploratory-first preserves the established
// winner-selection behaviour. BestMemberCostWith remains available to callers
// that explicitly need a fully recursive best-member walk.
//
// Pass nil to use DefaultStatistics.
func EstimateCostWith(e expressions.RelationalExpression, stats StatisticsProvider) Cost {
	if stats == nil {
		stats = DefaultStatistics{}
	}
	// The COST memo stays nil here (established behaviour), but the BOUNDS memo
	// is allocated unconditionally: bounds recurse over ALL members of every
	// child Reference, and this entry point runs twice per winner comparison, so
	// an unmemoised all-members recursion would expand the memo DAG
	// combinatorially on the planner's hottest path.
	return estimateCostMemoised(e, nil, newBoundsWalk(), stats)
}

// estimateCostMemoised is the workhorse: with `memo == nil` it
// behaves exactly like EstimateCost (no caching); with a non-nil
// memo it caches Reference-keyed costs to avoid re-walking shared
// sub-trees. BestRefCost passes a memo so multiple members sharing
// inner Reference children pay the recursion once.
//
// `stats` drives leaf-scan cardinality lookup; nil falls back to
// DefaultStatistics.
// `bounds` carries the per-Reference PROVEN-interval memo. It is threaded
// BESIDE the cost memo, never inside it: costs resolve a child Reference to its
// first member while bounds weaken across all of them, so the two answers are
// keyed the same way but derived differently and must not share a cache entry.
func estimateCostMemoised(
	e expressions.RelationalExpression,
	memo map[*expressions.Reference]Cost,
	bounds *boundsWalk,
	stats StatisticsProvider,
) Cost {
	if e == nil {
		return Cost{}
	}
	if stats == nil {
		stats = DefaultStatistics{}
	}
	if bounds == nil {
		bounds = newBoundsWalk()
	}
	qs := e.GetQuantifiers()
	childCosts := make([]Cost, len(qs))
	childBounds := make([]Cardinalities, len(qs))
	for i, q := range qs {
		ref := q.GetRangesOver()
		childCosts[i] = firstMemberCostMemoised(ref, memo, bounds, stats)
		childBounds[i] = bounds.refBounds(ref)
	}
	return localCost(e, childCosts, childBounds, stats)
}

// firstMemberCostMemoised keeps its name and its COST-ONLY job. The bounds walk
// travels beside it as a parameter and is never consulted here — a child's cost
// comes from members[0], a child's bounds from all members, and conflating the
// two is what would turn member insertion order into a cost difference.
func firstMemberCostMemoised(
	ref *expressions.Reference,
	memo map[*expressions.Reference]Cost,
	bounds *boundsWalk,
	stats StatisticsProvider,
) Cost {
	if ref == nil {
		return Cost{Cardinality: LeafScanCardinality}
	}
	if memo != nil {
		if c, ok := memo[ref]; ok {
			return c
		}
	}
	member := ref.Get()
	if member == nil {
		c := Cost{Cardinality: LeafScanCardinality}
		if memo != nil {
			memo[ref] = c
		}
		return c
	}
	c := estimateCostMemoised(member, memo, bounds, stats)
	if memo != nil {
		memo[ref] = c
	}
	return c
}

// BestRefCost returns the cheapest member's cost in `ref` using
// DefaultStatistics. See BestRefCostWith for the stats-bound variant.
//
// Returns the zero Cost if `ref` is nil or empty.
func BestRefCost(ref *expressions.Reference) Cost {
	return BestRefCostWith(ref, DefaultStatistics{})
}

// BestRefCostWith returns the cheapest member's cost in `ref` under
// the given StatisticsProvider. All exploratory and final members of the TOP
// Reference are ranked by best; their children recurse via first-member (see
// EstimateCostWith). This helper backs BestRefCardinality and cost-sanity
// checks; production Reference.GetBest callers use CostLessWith directly.
//
// Memoisation: builds a per-call `map[*Reference]Cost` so child
// References shared across multiple members are walked only once.
//
// Pass nil for stats to use DefaultStatistics.
func BestRefCostWith(ref *expressions.Reference, stats StatisticsProvider) Cost {
	if ref == nil {
		return Cost{}
	}
	members := ref.AllMembers()
	if len(members) == 0 {
		return Cost{}
	}
	if stats == nil {
		stats = DefaultStatistics{}
	}
	memo := make(map[*expressions.Reference]Cost)
	bounds := newBoundsWalk()
	best := estimateCostMemoised(members[0], memo, bounds, stats)
	for _, m := range members[1:] {
		c := estimateCostMemoised(m, memo, bounds, stats)
		if c.Less(best) {
			best = c
		}
	}
	return best
}

// BestMemberCostWith costs expression e with FULLY RECURSIVE best-member
// sub-products: every child Reference (transitively) is costed at its
// cheapest exploratory or final member, not its first. This is Cascades'
// "combined cost with inputs" (§3.1). It is kept separate from
// EstimateCostWith so winner extraction and stage advancement retain their
// established exploratory-first behaviour; current join ordering uses its
// concrete-plan cost walk instead.
//
// Per-call memoisation keeps a shared (e.g. union-find-merged)
// sub-product to one walk: O(N+K) not O(N*K). The visited recursion-
// stack guard is defensive — the child-Reference DAG is acyclic
// (memo_merge.go reachable/mergeable forbids cycle-creating merges).
//
// Pass nil to use DefaultStatistics.
func BestMemberCostWith(e expressions.RelationalExpression, stats StatisticsProvider) Cost {
	return newCostWalk(stats).exprCost(e)
}

// CostHinter is the optional interface a RelationalExpression
// implements to override the cost model's default-arm
// pessimistic estimate. Used by opaque wrappers (e.g. cascades-
// internal physical-plan adapters) to declare a more accurate cost
// — typically equal to or lower than the corresponding logical
// operator's cost so cost-driven extraction prefers the physical
// plan.
type CostHinter interface {
	// HintCost returns this expression's cost given its children's
	// rolled-up costs and the active statistics provider.
	// Implementations should aggregate sumCPU = sum(child.CPU) +
	// own-CPU and compute cardinality based on the operator's
	// selectivity / row-shape contract. Use stats for table-level
	// cardinality when available (scan/index wrappers); most
	// operators ignore stats and derive cardinality from children.
	HintCost(childCosts []Cost, stats StatisticsProvider) Cost
}

// CostLess returns a comparator function `less(a, b RelationalExpression) bool`
// driven by EstimateCost with DefaultStatistics. Suitable as the
// Reference.GetBest argument.
//
// Stable across calls (no internal state). The closure captures
// nothing — exposed as a function so future callers can swap in a
// different cost model without changing the GetBest signature.
func CostLess(a, b expressions.RelationalExpression) bool {
	return EstimateCost(a).Less(EstimateCost(b))
}

// CostLessWith returns a comparator function bound to the given
// StatisticsProvider. Use this when extracting plans against a
// known table-stats environment — Reference.GetBest receives a
// pure function, so the stats are baked into the closure.
//
// Pass nil for stats to use DefaultStatistics (equivalent to
// CostLess).
func CostLessWith(stats StatisticsProvider) func(a, b expressions.RelationalExpression) bool {
	if stats == nil {
		stats = DefaultStatistics{}
	}
	return func(a, b expressions.RelationalExpression) bool {
		return EstimateCostWith(a, stats).Less(EstimateCostWith(b, stats))
	}
}
