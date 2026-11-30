// Portions derived from FoundationDB Record Layer (
// RelationalExpressionWithChildren.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ExtractBestPlan walks the Reference DAG rooted at `ref` and returns
// a fresh RelationalExpression tree where every reachable Reference
// is a singleton holding the cost-cheapest member chosen under
// DefaultStatistics. Children are extracted recursively.
//
// Use case: callers holding an explored Reference (rule-generated
// alternatives attached) who want to materialise a single best plan
// for execution / display / serialisation. Without this, the
// extracted "plan" is the Reference DAG with multiple alternative
// members still attached; downstream consumers have no easy way to
// lock in one shape.
//
// Behaviour:
//   - Returns nil if `ref` is nil or empty.
//   - The returned expression is structurally fresh — its
//     Quantifiers range over freshly-allocated single-member
//     Reference objects. Pointer identity with the input tree's
//     References is NOT preserved.
//   - Cycle-safe: a visited set guards against infinite recursion
//     through cyclic Reference DAGs (e.g. recursive CTE expression
//     trees where the RecursiveUnion's quantifiers could form
//     back-edges through the Memo).
//   - Switch-on-concrete-type for constructor dispatch — each
//     concrete RelationalExpression type has an arm. Adding a new
//     type requires extending this switch.
//
// Returns an error if any reachable expression is of a type
// unknown to this extractor — surfacing the missing arm rather
// than silently dropping or panicking.
//
// See ExtractBestPlanWith for the stats-bound variant.
func ExtractBestPlan(ref *expressions.Reference) (expressions.RelationalExpression, error) {
	return ExtractBestPlanWith(ref, properties.DefaultStatistics{})
}

// ExtractBestPlanWith is ExtractBestPlan driven by a specific
// StatisticsProvider. Stats flow into per-Reference best-member
// selection so different table cardinalities can flip which
// alternative wins.
//
// Pass nil for stats to use DefaultStatistics (equivalent to
// ExtractBestPlan).
func ExtractBestPlanWith(ref *expressions.Reference, stats properties.StatisticsProvider) (expressions.RelationalExpression, error) {
	if ref == nil || len(ref.AllMembers()) == 0 {
		return nil, nil
	}
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	return extractBestPlanWithVisited(ref, stats, make(map[*expressions.Reference]bool))
}

// extractBestPlanWithVisited is the cycle-guarded inner loop for
// ExtractBestPlanWith. The visited map prevents infinite recursion
// when the Reference DAG contains back-edges (e.g. recursive CTE
// expression trees).
func extractBestPlanWithVisited(ref *expressions.Reference, stats properties.StatisticsProvider, visited map[*expressions.Reference]bool) (expressions.RelationalExpression, error) {
	return extractBestPlanWithVisitedForRequirement(ref, nil, stats, visited)
}

// extractBestPlanWithVisitedForRequirement is the parent-aware form of
// extractBestPlanWithVisited. A physical parent may have finalized a Value
// program against one exact child layout; in that case candidate filtering
// happens before cost comparison, so a cheaper incompatible member cannot be
// relinked under that already-finalized parent.
func extractBestPlanWithVisitedForRequirement(
	ref *expressions.Reference,
	requirement plans.OrdinalLayoutRequirement,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	if ref == nil || len(ref.AllMembers()) == 0 {
		return nil, nil
	}
	if visited[ref] {
		return nil, nil
	}
	// Stack-scoped, not permanent: mark the ref while its subtree is on the
	// recursion stack (so a back-edge — recursive-CTE cycle — still short-
	// circuits above), then unmark on the way up. A permanent mark also
	// de-dups a SHARED sub-DAG, returning nil the second time the same ref is
	// reached as a legitimately-separate child (e.g. two UNION legs both
	// scanning t1) — which drops that child. Extraction produces a TREE from a
	// memoized DAG; each reference must re-extract. Mirrors extractTieBreakHash.
	visited[ref] = true
	defer delete(visited, ref)
	less := tieBrokenLess(properties.CostLessWith(stats))
	var best expressions.RelationalExpression
	var err error
	if requirement == nil {
		best = ref.GetBest(less)
	} else {
		best, err = bestOrdinalCompatiblePhysicalMember(ref, requirement, less)
		if err != nil {
			return nil, err
		}
		if best == nil {
			return nil, fmt.Errorf("ordinal input layout: no compatible physical member remains")
		}
	}
	if best == nil {
		return nil, nil
	}
	return rebuildExpressionVisited(best, stats, visited)
}

// tieBrokenLess wraps a cost comparator into a TOTAL order for the
// selector-less extraction path (ExtractBestPlan / ExtractBestPlanWith).
// GetBest iterates the members slice, so a merely cost-partial comparator
// lets the winner depend on member INSERTION order — the same
// nondeterminism class the planner's selector path closes with its
// plan-hash tie-break (PlanningCostModel criterion #17, costLessFor).
// This package cannot reach the planner's physical plan hash (layering),
// so ties resolve by extractTieBreakHash — structural, expressions-only,
// and member-order invariant.
func tieBrokenLess(less func(a, b expressions.RelationalExpression) bool) func(a, b expressions.RelationalExpression) bool {
	return func(a, b expressions.RelationalExpression) bool {
		// The recursive-CTE operator choice (RecursiveDfsJoin's charge-once vs
		// RecursiveLevelUnion's double-charge) is a STRUCTURAL memory-safety
		// precedence, not a cost margin — DFS must be preferred BEFORE cost is
		// consulted, so the preference survives cost-model changes (a
		// cardinality-proportional cost margin washes out once low-cardinality
		// point-lookup recursion legs are costed correctly). This mirrors the
		// OPTIMIZE path (planningCostModelCompareWith consults compareRecursiveCTE
		// first). Inert for every non-recursive pair — compareRecursiveCTE
		// returns 0 unless both sides are recursive-CTE physical plans, which
		// co-occur in exactly one memo group.
		if c := compareRecursiveCTE(a, b); c != 0 {
			return c < 0
		}
		if less(a, b) {
			return true
		}
		if less(b, a) {
			return false
		}
		ha := extractTieBreakHash(a, map[*expressions.Reference]bool{})
		hb := extractTieBreakHash(b, map[*expressions.Reference]bool{})
		if ha != hb {
			return ha < hb
		}
		// HashCodeWithoutChildren can be DELIBERATELY coarser than
		// structural equality (the scan hash is names-only so wildcard
		// matching buckets typed and untyped scans together) — two
		// structurally distinct members can hash equal. Fall back to the
		// flowed RESULT TYPE's stable SQL rendering, which carries
		// exactly the content such hashes omit. Members equal on hash
		// AND type rendering expose identical equality-visible content —
		// the memo would have merged genuinely equal ones.
		return extractTieBreakTypeKey(a) < extractTieBreakTypeKey(b)
	}
}

// extractTieBreakTypeKey renders an expression's flowed result type as
// the deterministic secondary tie-break key. NOT the result value's
// explain rendering — GetResultValue can mint per-call unique
// correlation identifiers, which would poison determinism.
func extractTieBreakTypeKey(e expressions.RelationalExpression) string {
	rv := e.GetResultValue()
	if rv == nil {
		return ""
	}
	if t := rv.Type(); t != nil {
		return t.String()
	}
	return ""
}

// extractTieBreakHash is a deterministic structural hash over the
// expression DAG: the node's schema-neutral tie-break hash folded
// ORDER-SENSITIVELY over each quantifier's reference hash (quantifier order is
// structural), where a reference hashes as the COMMUTATIVE (XOR) fold of its
// members — so the value never depends on member insertion order. Memo identity
// remains schema-aware. Back-edges (recursive CTE references) are skipped via
// the visited guard.
func extractTieBreakHash(e expressions.RelationalExpression, visited map[*expressions.Reference]bool) uint64 {
	if e == nil {
		return 0
	}
	h := tieBreakNodeHash(e)
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil || visited[ref] {
			continue
		}
		visited[ref] = true
		var rh uint64
		for _, m := range ref.AllMembers() {
			rh ^= extractTieBreakHash(m, visited)
		}
		delete(visited, ref)
		h = h*0x100000001b3 ^ (rh*0x517cc1b727220a95 + 0x6c62272e07bb0142)
	}
	return h
}

// BestMemberSelector is the optional interface a planner implements
// to expose its OPTIMIZE-chosen best member per Reference.
// ExtractBestPlanFromSelector consults the selector first; falls
// back to cost-comparator selection when the selector reports no
// stored choice.
//
// Used by the cascades.Planner via ExtractBestPlanFromSelector to
// avoid recomputing CostLess for every Reference (planner's
// OPTIMIZE phase already did the work).
type BestMemberSelector interface {
	// BestMember returns the chosen best member for `ref`, or nil
	// if the selector has no stored choice.
	BestMember(ref *expressions.Reference) expressions.RelationalExpression
	// HasBestMember reports whether the selector has a stored
	// choice for `ref` (distinguishes "no choice" from "chose nil").
	HasBestMember(ref *expressions.Reference) bool
}

// ExtractBestPlanFromSelector returns a fresh executable tree where every
// Reference's physical member comes from `sel` if available; otherwise it
// cost-selects from physical members only. A selector-named LogicalSort is the
// one exception: it is accepted only when sort elision immediately resolves it
// to a physical ordered child.
//
// Use this when the caller has a pre-populated selector (e.g. the
// cascades.Planner after PlanWithContext). It avoids repeating the OPTIMIZE
// work that already happened during planning.
//
// Pass nil sel to use the physical-only cost fallback. Use
// ExtractBestPlanWith when intentionally extracting a still-logical DAG.
func ExtractBestPlanFromSelector(ref *expressions.Reference, sel BestMemberSelector, stats properties.StatisticsProvider) (expressions.RelationalExpression, error) {
	return ExtractBestPlanFromSelectorContext(context.Background(), ref, sel, stats)
}

// ExtractBestPlanFromSelectorContext is the cancelable form of
// ExtractBestPlanFromSelector. It polls ctx throughout recursive extraction
// so a canceled planning run does not continue rebuilding a large plan DAG.
func ExtractBestPlanFromSelectorContext(
	ctx context.Context,
	ref *expressions.Reference,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
) (expressions.RelationalExpression, error) {
	if ctx == nil {
		return nil, ErrPlannerNilContext
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if ref == nil || len(ref.AllMembers()) == 0 {
		return nil, nil
	}
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	return extractBestPlanFromSelectorVisited(ctx, ref, sel, stats, make(map[*expressions.Reference]bool))
}

// extractBestPlanFromSelectorVisited is the cycle-guarded inner loop
// for ExtractBestPlanFromSelector. The visited map prevents infinite
// recursion when the Reference DAG contains back-edges (e.g.
// recursive CTE expression trees where RecursiveUnion quantifiers
// form cycles through the Memo).
func extractBestPlanFromSelectorVisited(
	ctx context.Context,
	ref *expressions.Reference,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	return extractBestPlanFromSelectorVisitedForRequirement(
		ctx, ref, nil, sel, stats, visited)
}

// extractBestPlanFromSelectorVisitedForRequirement is selector extraction with
// one parent-owned physical input requirement. A stamped global winner remains
// authoritative only when it satisfies that requirement; otherwise the
// cheapest compatible retained member is selected instead.
func extractBestPlanFromSelectorVisitedForRequirement(
	ctx context.Context,
	ref *expressions.Reference,
	requirement plans.OrdinalLayoutRequirement,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if ref == nil || len(ref.AllMembers()) == 0 {
		return nil, nil
	}
	if visited[ref] {
		return nil, nil
	}
	// Stack-scoped, not permanent — see extractBestPlanWithVisited: the mark
	// guards a recursion-stack back-edge (recursive-CTE cycle), but must be
	// lifted on the way up so a SHARED sub-DAG reached as two separate children
	// re-extracts instead of dropping to nil.
	visited[ref] = true
	defer delete(visited, ref)

	if requirement != nil {
		best, err := selectedOrdinalCompatiblePhysicalMember(ctx, ref, requirement, sel, stats)
		if err != nil {
			return nil, err
		}
		if best == nil {
			return nil, fmt.Errorf("ordinal input layout: no compatible physical member remains")
		}
		return rebuildExpressionFromSelectorVisited(ctx, best, sel, stats, visited)
	}

	// OPTIMIZE-winner path: if the Reference has a physical winner
	// stamped, use it directly. Non-physical winners fall through to the
	// selector probe and then the physical-only member fallback below.
	w := ref.Winner()
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if w != nil && isPhysicalPlan(w) {
		return rebuildExpressionFromSelectorVisited(ctx, w, sel, stats, visited)
	}

	var best expressions.RelationalExpression
	if sel != nil {
		hasBest := sel.HasBestMember(ref)
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		if hasBest {
			best = sel.BestMember(ref)
			if err := plannerContextErr(ctx); err != nil {
				return nil, err
			}
		}
	}
	// A selector may deliberately name a logical Sort as its elision probe.
	// That is not the physical fallback: accept it only when it immediately
	// resolves to a physical ordered child. A failed probe falls through to
	// the same physical-only selection as any other non-physical selector
	// result.
	if sortExpr, ok := best.(*expressions.LogicalSortExpression); ok {
		childWinner, err := sortWinnerFromChild(ctx, sortExpr, sel, stats, visited)
		if err != nil {
			return nil, err
		}
		if childWinner != nil {
			return childWinner, nil
		}
	}
	if !isPhysicalPlan(best) {
		// A selector miss must still resolve to an executable answer. Costing
		// logical and physical alternatives together can select a cheaper
		// logical expression that extraction then rebuilds as if it were a
		// plan, while RFC-224's selected-path verifier correctly reports no
		// physical answer. Filter before comparing so both seams use the same
		// physical-only fallback contract.
		best = findBestValidPhysicalExpr(ref, physicalFallbackLess(sel, stats))
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
	}
	if best == nil {
		return nil, nil
	}

	return rebuildExpressionFromSelectorVisited(ctx, best, sel, stats, visited)
}

// TieBrokenCostSelector is the optional extension of BestMemberSelector a
// selector implements to supply a TOTAL-ORDER cost comparator for the
// extraction fallbacks. The scalar CostLessWith is not total (Cost ties are
// routine), and GetBest resolves ties by member insertion order — which
// shifts across plannings. The planner supplies its hash-tie-broken
// comparator through this seam; without it the fallbacks keep the raw
// comparator (test-only paths).
type TieBrokenCostSelector interface {
	TieBrokenCostLess(stats properties.StatisticsProvider) func(a, b expressions.RelationalExpression) bool
}

func costLessFor(sel BestMemberSelector, stats properties.StatisticsProvider) func(a, b expressions.RelationalExpression) bool {
	if tb, ok := sel.(TieBrokenCostSelector); ok {
		if less := tb.TieBrokenCostLess(stats); less != nil {
			return less
		}
	}
	return properties.CostLessWith(stats)
}

// physicalFallbackLess returns a total comparator for physical-member
// fallback selection. A Planner supplies its own tie-broken comparator; the
// selector-less/test seam receives extraction's structural tie break so a
// cost tie cannot make selection depend on member insertion order.
func physicalFallbackLess(
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
) func(a, b expressions.RelationalExpression) bool {
	less := costLessFor(sel, stats)
	if _, total := sel.(TieBrokenCostSelector); !total {
		less = tieBrokenLess(less)
	}
	return less
}
