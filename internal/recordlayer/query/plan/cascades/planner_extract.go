// Portions derived from FoundationDB Record Layer (CascadesRuleCall.java,
// CascadesPlanner.java, RecordQueryPlanComplexityException.java,
// ImplementFilterRule.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
)

type plannerPlanExtractor func(
	context.Context,
	*expressions.Reference,
	BestMemberSelector,
	properties.StatisticsProvider,
) (expressions.RelationalExpression, error)

// BestMember returns the OPTIMIZE-chosen best member for `ref`,
// or nil if the Reference wasn't optimized.
func (p *Planner) BestMember(ref *expressions.Reference) expressions.RelationalExpression {
	if ref == nil {
		return nil
	}
	return ref.Winner()
}

// HasBestMember reports whether a winner exists for `ref`.
func (p *Planner) HasBestMember(ref *expressions.Reference) bool {
	if ref == nil {
		return false
	}
	return ref.HasWinner()
}

// OrderedChildWinner returns the cheapest physical member of childRef whose
// derived rich ordering satisfies the requested ordering, stated in
// childRef's own current-row space, or nil when none does (the sort must
// then be materialised). Implements the sort-elision hook of
// ExtractBestPlanFromSelector: satisfaction runs on the full
// Value + four-state sort-order representation (RichOrdering.Satisfies), so
// an ASC_NULLS_LAST sort is never elided against a natural-order ASC scan.
func (p *Planner) OrderedChildWinner(requested *properties.RequestedOrdering, childRef *expressions.Reference) expressions.RelationalExpression {
	if requested == nil || requested.IsPreserve() {
		return nil
	}
	return bestSatisfyingMember(childRef, requested, p.costModel)
}

// OrderedChildWinnerForSort is OrderedChildWinner asked for a sort
// expression's keys as spelled; a delegating member on the way down restates
// them through its result value (requestedOrderingBelow).
func (p *Planner) OrderedChildWinnerForSort(sortExpr *expressions.LogicalSortExpression, childRef *expressions.Reference) expressions.RelationalExpression {
	return p.OrderedChildWinner(sortExpressionToRequestedOrdering(sortExpr), childRef)
}

// OrderingSourceRef reports whether expr is an order-PRESERVING wrapper
// (orderingDelegator) and returns the child group its ordering flows
// from. Implements the second half of the sort-elision seam: extraction
// must pin that group to a satisfying member when it elides a sort —
// rebuilding through the group's overall winner could relink the spine
// to a cheaper UNORDERED member after the sort is already gone.
func (p *Planner) OrderingSourceRef(expr expressions.RelationalExpression) (*expressions.Reference, bool) {
	d, ok := expr.(orderingDelegator)
	if !ok {
		return nil, false
	}
	return d.OrderingSourceRef(), true
}

// TieBrokenCostLess supplies extraction's fallback GetBest with a
// TOTAL-ORDER comparator (TieBrokenCostSelector): the scalar
// cost comparator ties routinely and GetBest would otherwise resolve by
// member insertion order, flipping picks across plannings.
func (p *Planner) TieBrokenCostLess(stats properties.StatisticsProvider) func(a, b expressions.RelationalExpression) bool {
	base := lessWithHashTieBreak(properties.CostLessWith(stats))
	return func(a, b expressions.RelationalExpression) bool {
		// Structural recursive-CTE precedence before cost (see tieBrokenLess in
		// plan_extraction.go): DFS's charge-once beats LevelUnion's double-charge
		// as a memory-safety invariant, not a cost margin. Inert for every
		// non-recursive pair (compareRecursiveCTE returns 0).
		if c := compareRecursiveCTE(a, b); c != 0 {
			return c < 0
		}
		return base(a, b)
	}
}

// extractValidatedPlan runs optional post-drain ambiguity verification,
// extracts the cheapest physical plan, and applies the index-only residual
// backstop checks.
func (p *Planner) extractValidatedPlan(ctx context.Context, rootRef *expressions.Reference) (expressions.RelationalExpression, error) {
	// After the task stack drains, extraction must have one physical answer
	// at every Reference it dereferences. Go obtains that answer from the
	// stamped winner or a cheapest compatible physical fallback; it does not
	// require Java's singleton-final mechanism because OptimizeGroup legally
	// retains one member per required physical property.
	//
	// RFC-224 verifies that selected path, including positional ordinal-layout
	// requirements and coherence of every retained multi-final alternative.
	if p.verifyExtractionUnambiguous {
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		p.extractionVerification = VerifyExtractionIsUnambiguous(rootRef, p, p.stats)
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	extractor := p.extractPlan
	if extractor == nil {
		extractor = ExtractBestPlanFromSelectorContext
	}
	plan, err := extractor(ctx, rootRef, p, p.stats)
	if err != nil {
		// Return an explicit nil, not the extracted plan value: on error there is
		// no valid plan to hand back, and forwarding the callee's value would make
		// correctness depend on the unenforced convention (every WithChildren
		// implementer in plans/*.go happens to return nil alongside its own
		// errors) rather than on this signature's own contract.
		return nil, err
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	// Catch-all backstop: reject any PHYSICAL plan that carries an index-only
	// predicate as a residual filter (a vector K-NN DistanceRank that no index
	// serves — e.g. a metric-mismatched distance, which can reach a physical filter
	// via ImplementSimpleSelectRule / the NLJ residual builder, NOT just the gated
	// ImplementFilterRule). Surfaces the clean UnplannableIndexOnlyResidualError
	// instead of an execution-time panic in Comparison.EvalAgainst.
	if perr := validateNoIndexOnlyResidual(plan); perr != nil {
		return nil, perr
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	// When the Java !isIndexOnly() ImplementFilterRule gate instead left the best
	// plan NON-physical (or, after RFC-224's physical-only extraction, NIL
	// because no producer realized the index-only LogicalFilter), the physical
	// walk above sees nothing — surface the same clean error from the logical
	// side rather than letting the caller report the internal type / generic
	// "no plan found".
	if plan == nil || !isPhysical(plan) {
		if bad := findIndexOnlyLogicalResidual(rootRef); bad != nil {
			return nil, &UnplannableIndexOnlyResidualError{Predicate: bad.Explain()}
		}
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	return plan, nil
}
