// Portions derived from FoundationDB Record Layer (
// RelationalExpressionWithChildren.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// SortElisionSelector is the optional extension of BestMemberSelector a
// selector implements to enable extraction-time sort elimination.
type SortElisionSelector interface {
	// OrderedChildWinner returns a physical member of childRef whose
	// ordering satisfies the requested ordering, stated in childRef's own
	// current-row space, or nil (sort must stay).
	OrderedChildWinner(requested *properties.RequestedOrdering, childRef *expressions.Reference) expressions.RelationalExpression
	// OrderingSourceRef reports whether expr merely PRESERVES its
	// input's order, returning the child group the ordering flows from.
	// Extraction pins that group when eliding a sort (see
	// rebuildOrderedSpine).
	OrderingSourceRef(expr expressions.RelationalExpression) (*expressions.Reference, bool)
}

// sortWinnerFromChild asks the selector for a child member that already
// provides the sort's ordering. If one exists, returns the member rebuilt
// with its ordering spine PINNED (sort eliminated). If not — or the
// selector doesn't implement SortElisionSelector, or the spine cannot be
// pinned — returns nil and the sort stays.
func sortWinnerFromChild(
	ctx context.Context,
	sortExpr *expressions.LogicalSortExpression,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	elider, ok := sel.(SortElisionSelector)
	if !ok {
		return nil, nil
	}
	childRef := sortExpr.GetInner().GetRangesOver()
	if childRef == nil {
		return nil, nil
	}
	requested := sortExpressionToRequestedOrdering(sortExpr)
	if requested.IsPreserve() {
		return nil, nil
	}
	winner := elider.OrderedChildWinner(requested, childRef)
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if winner == nil || !isPhysicalPlan(winner) {
		return nil, nil
	}
	rebuilt, err := rebuildOrderedSpine(ctx, winner, requested, elider, sel, stats, visited, map[*expressions.Reference]bool{})
	if err != nil {
		if cancelErr := plannerContextErr(ctx); cancelErr != nil {
			return nil, cancelErr
		}
		// Sort elision is optional. Preserve the historical fallback for a
		// non-cancellation rebuild failure: keep the explicit sort.
		return nil, nil
	}
	if rebuilt == nil {
		return nil, nil
	}
	return rebuilt, nil
}

// rebuildOrderedSpine rebuilds a sort-elision winner with its ordering
// spine pinned. An order-PRESERVING wrapper (OrderingSourceRef) derives
// its ordering from a child group that may hold BOTH the satisfying
// ordered member and a cheaper unordered one; the generic rebuild
// (rebuildExpressionFromSelectorVisited) resolves every group to its
// overall winner, which would relink the wrapper to the unordered member
// AFTER the sort above it was already discarded — silently unordered
// output. So along the spine the child group is resolved via
// OrderedChildWinner and recursively pinned into a fresh singleton
// Reference; the first self-providing node (an ordered scan) ends the
// spine and its own children extract generically. Any level that cannot
// be pinned (no satisfying member, or a cyclic reference revisits a
// pinned group) returns nil — the caller keeps the sort, which is always
// order-correct.
func rebuildOrderedSpine(
	ctx context.Context,
	e expressions.RelationalExpression,
	requested *properties.RequestedOrdering,
	elider SortElisionSelector,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
	pinned map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	requirements, err := ordinalInputRequirementsOf(e)
	if err != nil {
		return nil, err
	}
	srcRef, delegates := elider.OrderingSourceRef(e)
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	freshChildren := make([]expressions.Quantifier, 0, len(e.GetQuantifiers()))
	for i, q := range e.GetQuantifiers() {
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		var requirement plans.OrdinalLayoutRequirement
		if len(requirements) != 0 {
			requirement = requirements[i]
		}
		childRef := q.GetRangesOver()
		if delegates && childRef == srcRef && srcRef != nil {
			if pinned[srcRef] {
				return nil, nil // cycle on the spine — decline elision
			}
			pinned[srcRef] = true
			// The request crosses a reshaping wrapper by its result value
			// (requestedOrderingBelow); a level it cannot cross declines the
			// elision, and the sort stays.
			below, ok := requestedOrderingBelow(e, requested)
			if !ok {
				return nil, nil
			}
			om := elider.OrderedChildWinner(below, srcRef)
			if err := plannerContextErr(ctx); err != nil {
				return nil, err
			}
			if om == nil || !isPhysicalPlan(om) {
				return nil, nil // spine broken — decline elision
			}
			compatible, compatibilityErr := memberSatisfiesOrdinalRequirement(om, requirement)
			if compatibilityErr != nil || !compatible {
				return nil, nil // incompatible spine — keep the explicit sort
			}
			inner, err := rebuildOrderedSpine(ctx, om, below, elider, sel, stats, visited, pinned)
			if err != nil {
				return nil, err
			}
			if inner == nil {
				return nil, nil
			}
			freshChildren = append(freshChildren, expressions.RebuildQuantifier(q, freshExtractedReference(inner)))
			continue
		}
		inner, err := extractBestPlanFromSelectorVisitedForRequirement(
			ctx, childRef, requirement, sel, stats, visited)
		if err != nil {
			return nil, err
		}
		var freshRef *expressions.Reference
		if inner == nil {
			freshRef = &expressions.Reference{}
		} else {
			freshRef = freshExtractedReference(inner)
		}
		freshChildren = append(freshChildren, expressions.RebuildQuantifier(q, freshRef))
	}
	rebuilt, err := rebuildWithFreshChildren(e, freshChildren)
	if cancelErr := plannerContextErr(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil || rebuilt == nil {
		return rebuilt, err
	}
	// A pin that did not reach the EXECUTABLE plan is not a pin — the same
	// verification pinOrderedSpine applies at rule time: WithChildren may
	// keep its ORIGINAL concrete plan when the pinned inner is not
	// leaf-replaceable, leaving the quantifier pointing at the pinned
	// member while GetRecordQueryPlan() still executes the OLD child. On a
	// delegating spine node, verify the rebuilt wrapper's concrete plan
	// embeds the pinned child's plan; decline the elision otherwise (the
	// sort stays — always order-correct).
	if delegates && srcRef != nil {
		rp, ok1 := rebuilt.(physicalPlanHolder)
		// Verify against the SPINE quantifier's pinned plan specifically —
		// current delegators are single-quantifier, but taking "the last
		// quantifier with a plan" would verify the wrong child the moment a
		// multi-quantifier delegator appears. The spine child was rebuilt
		// at the same position as the original srcRef quantifier.
		var pinnedChildPlan plans.RecordQueryPlan
		origQs := e.GetQuantifiers()
		newQs := rebuilt.GetQuantifiers()
		for i, q := range origQs {
			if q.GetRangesOver() != srcRef || i >= len(newQs) {
				continue
			}
			if inner := newQs[i].GetRangesOver().Get(); inner != nil {
				if ip, ok := inner.(physicalPlanHolder); ok {
					pinnedChildPlan = ip.GetRecordQueryPlan()
				}
			}
			break
		}
		if !ok1 || pinnedChildPlan == nil || !planEmbedsDirectChild(rp.GetRecordQueryPlan(), pinnedChildPlan) {
			return nil, nil
		}
	}
	return rebuilt, nil
}

// planEmbedsDirectChild reports whether child is among plan's immediate
// concrete children (pointer identity — WithChildren embeds the exact plan
// object it relinked to). The properties-side twin of the cascades
// package's planHasDirectChild.
func planEmbedsDirectChild(plan, child plans.RecordQueryPlan) bool {
	if plan == nil || child == nil {
		return false
	}
	for _, c := range plan.GetChildren() {
		if c == child {
			return true
		}
	}
	return false
}

// rebuildExpressionFromSelectorVisited is the same switch-based
// rebuilder as rebuildExpression but recurses through
// extractBestPlanFromSelectorVisited to consult the selector at
// every Reference, with cycle detection.
func rebuildExpressionFromSelectorVisited(
	ctx context.Context,
	e expressions.RelationalExpression,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
	visited map[*expressions.Reference]bool,
) (expressions.RelationalExpression, error) {
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if e == nil {
		return nil, nil
	}
	requirements, err := ordinalInputRequirementsOf(e)
	if err != nil {
		return nil, err
	}
	freshChildren := make([]expressions.Quantifier, 0, len(e.GetQuantifiers()))
	for i, q := range e.GetQuantifiers() {
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		var requirement plans.OrdinalLayoutRequirement
		if len(requirements) != 0 {
			requirement = requirements[i]
		}
		inner, err := extractBestPlanFromSelectorVisitedForRequirement(
			ctx, q.GetRangesOver(), requirement, sel, stats, visited)
		if err != nil {
			return nil, fmt.Errorf("ordinal input %d of %T: %w", i, e, err)
		}
		var freshRef *expressions.Reference
		if inner == nil {
			freshRef = &expressions.Reference{}
		} else {
			freshRef = freshExtractedReference(inner)
		}
		freshChildren = append(freshChildren, expressions.RebuildQuantifier(q, freshRef))
	}
	rebuilt, err := rebuildWithFreshChildren(e, freshChildren)
	if cancelErr := plannerContextErr(ctx); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		return nil, err
	}
	if err := checkInUnionChildOrdering(rebuilt); err != nil {
		return nil, err
	}
	return rebuilt, nil
}

// rebuildExpressionVisited returns a fresh RelationalExpression of the
// same concrete type as `e`, with each Quantifier's Reference replaced
// by a singleton Reference holding the recursively-extracted best plan
// of the original Reference under `stats`. The visited map provides
// cycle detection.
func rebuildExpressionVisited(e expressions.RelationalExpression, stats properties.StatisticsProvider, visited map[*expressions.Reference]bool) (expressions.RelationalExpression, error) {
	if e == nil {
		return nil, nil
	}
	requirements, err := ordinalInputRequirementsOf(e)
	if err != nil {
		return nil, err
	}
	// Recurse into each Quantifier first — collect fresh
	// Quantifiers for the new expression's children.
	freshChildren := make([]expressions.Quantifier, 0, len(e.GetQuantifiers()))
	for i, q := range e.GetQuantifiers() {
		var requirement plans.OrdinalLayoutRequirement
		if len(requirements) != 0 {
			requirement = requirements[i]
		}
		inner, err := extractBestPlanWithVisitedForRequirement(
			q.GetRangesOver(), requirement, stats, visited)
		if err != nil {
			return nil, fmt.Errorf("ordinal input %d of %T: %w", i, e, err)
		}
		var freshRef *expressions.Reference
		if inner == nil {
			// Empty / nil inner Reference — shouldn't happen for a
			// valid plan, but defensive: keep the Quantifier shape
			// with an empty Reference. Caller can detect via
			// ref.Members().
			freshRef = &expressions.Reference{}
		} else {
			freshRef = freshExtractedReference(inner)
		}
		freshChildren = append(freshChildren, expressions.RebuildQuantifier(q, freshRef))
	}
	rebuilt, err := rebuildWithFreshChildren(e, freshChildren)
	if err != nil {
		return nil, err
	}
	if err := checkInUnionChildOrdering(rebuilt); err != nil {
		return nil, err
	}
	return rebuilt, nil
}

// PlanRebuildError marks a failure to rebuild an expression with fresh child
// quantifiers during plan extraction — an arity mismatch between an expression
// and the children the memo produced for it. Like a yield-invariant violation
// it is memo corruption, never a statement about the user's query.
//
// It exists so a caller can identify the FAMILY without parsing the message,
// which the SQL layer withholds because it names Go types.
type PlanRebuildError struct{ Cause error }

// Error returns the underlying rebuild message unchanged.
func (e *PlanRebuildError) Error() string { return e.Cause.Error() }

// Unwrap returns the underlying rebuild error.
func (e *PlanRebuildError) Unwrap() error { return e.Cause }

// rebuildWithFreshChildren is the switch-on-type rebuilder shared
// by rebuildExpression and rebuildExpressionFromSelector.
func rebuildWithFreshChildren(e expressions.RelationalExpression, freshChildren []expressions.Quantifier) (rebuilt expressions.RelationalExpression, err error) {
	// One deferred tag covers every arity failure in this function AND every
	// error returned by a WithChildren implementer through the default arm —
	// the family is "the rebuild failed", regardless of which of the 30-odd
	// expression and plan types reported it.
	defer func() {
		if err != nil {
			err = &PlanRebuildError{Cause: err}
		}
	}()
	switch ex := e.(type) {

	case *expressions.FullUnorderedScanExpression:
		// Leaf — no children, return a fresh scan with the same
		// record-type set + flowed Type.
		return expressions.NewFullUnorderedScanExpression(
			ex.GetRecordTypes(), ex.GetFlowedType(),
		)

	case *expressions.LogicalFilterExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("LogicalFilterExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewLogicalFilterExpression(
			ex.GetPredicates(), freshChildren[0],
		)

	case *expressions.LogicalSortExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("LogicalSortExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewLogicalSortExpression(
			ex.GetSortKeys(), freshChildren[0],
		)

	case *expressions.LogicalDistinctExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("LogicalDistinctExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewLogicalDistinctExpression(freshChildren[0])

	case *expressions.LogicalTypeFilterExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("LogicalTypeFilterExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewLogicalTypeFilterExpression(
			ex.GetRecordTypes(), freshChildren[0],
		)

	case *expressions.LogicalUnionExpression:
		return expressions.NewLogicalUnionExpression(freshChildren)

	case *expressions.LogicalIntersectionExpression:
		return expressions.NewLogicalIntersectionExpression(
			freshChildren, ex.GetComparisonKeyValues(),
		)

	case *expressions.SelectExpression:
		return expressions.NewSelectExpressionWithJoinType(
			ex.GetResultValue(), freshChildren, ex.GetPredicates(),
			ex.GetSourceAliases(), ex.GetJoinType(),
		)

	case *expressions.InsertExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("InsertExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewInsertExpression(
			freshChildren[0], ex.GetTargetRecordType(), ex.GetTargetType(),
		)

	case *expressions.UpdateExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("UpdateExpression: expected 1 child, got %d", len(freshChildren))
		}
		rebuilt, err := expressions.NewUpdateExpression(
			freshChildren[0], ex.GetTargetRecordType(), ex.GetTargetType(), ex.GetTransforms(),
		)
		if err != nil {
			return nil, err
		}
		return rebuilt.WithTargetAlias(ex.GetTargetAlias()), nil

	case *expressions.DeleteExpression:
		if len(freshChildren) != 1 {
			return nil, fmt.Errorf("DeleteExpression: expected 1 child, got %d", len(freshChildren))
		}
		return expressions.NewDeleteExpression(
			freshChildren[0], ex.GetTargetRecordType(),
		)

	default:
		// Unknown concrete type — try the optional WithChildren
		// interface; if implemented, use it to rebuild with fresh
		// child Quantifiers (preserves the strict singleton
		// invariant). Otherwise fall back to opaque-passthrough,
		// which keeps the pipeline running but loses the singleton
		// guarantee for that subtree.
		if rebuilder, ok := e.(WithChildren); ok {
			// Normalize HERE, not at each caller: an error return carries no
			// expression. Every concrete WithChildren implementer in
			// internal/recordlayer/query/plan/plans happens to return nil alongside
			// its own errors, but that is a convention the type system does
			// not enforce — this is the single point every implementer's
			// result flows through, so establishing the invariant here means
			// callers throughout the extraction path (rebuildExpressionVisited,
			// rebuildExpressionFromSelectorVisited, rebuildOrderedSpine, and
			// everything that forwards their results) inherit it for free
			// instead of each re-deriving it or trusting the convention holds.
			built, buildErr := rebuilder.WithChildren(freshChildren)
			if buildErr != nil {
				return nil, buildErr
			}
			return built, nil
		}
		return e, nil
	}
}

// WithChildren is the optional interface a RelationalExpression
// implements to support generic plan extraction. ExtractBestPlan's
// default arm calls WithChildren(freshChildren) to construct a
// fresh expression of the same concrete type with the supplied
// quantifiers.
//
// The concrete RelationalExpression types do NOT implement
// WithChildren — their constructors take operator-specific args
// (predicates, sort keys, etc.) that the generic rebuilder doesn't
// have. Instead, ExtractBestPlan has explicit switch arms for those
// types. The interface exists for OPAQUE wrappers (e.g. cascades-
// internal physical-plan adapters) that want to participate in
// extraction without forcing a switch-arm extension.
//
// Mirrors Java's `RelationalExpressionWithChildren.withNewChildren`
// for that wrapper subset.
type WithChildren interface {
	// WithChildren returns a fresh expression of the same concrete
	// type, using the supplied quantifiers in place of the originals.
	// Returns an error if the quantifier count or shape doesn't match
	// what the type expects.
	WithChildren(qs []expressions.Quantifier) (expressions.RelationalExpression, error)
}

type physicalPlanHolder interface {
	GetRecordQueryPlan() plans.RecordQueryPlan
}

// freshExtractedReference preserves the member-set meaning of an extracted
// child. A physical plan is a selected FINAL answer, which is load-bearing for
// PlanExprBase to retain its exact input requirement during reconstruction; a
// still-logical expression remains an exploratory singleton as before.
func freshExtractedReference(inner expressions.RelationalExpression) *expressions.Reference {
	if isPhysicalPlan(inner) {
		return expressions.FinalOf(inner)
	}
	return expressions.InitialOf(inner)
}

// ordinalInputRequirementsOf returns a physical parent's complete positional
// input-requirement vector. An empty vector means the parent has not retained a
// layout-dependent input contract. A non-empty partial vector is malformed:
// callers must never guess which edge an omitted requirement belongs to.
func ordinalInputRequirementsOf(e expressions.RelationalExpression) ([]plans.OrdinalLayoutRequirement, error) {
	// scanPlanExpression deliberately models a complete composite data-access
	// plan as one opaque memo leaf. Its concrete plan may have children and
	// ordinal requirements, but there are no memo quantifiers for extraction to
	// relink; applying those requirements here invents positional memo edges and
	// rejects the valid 1-concrete-child/0-memo-child shape. The wrapped subtree
	// is already frozen and rebuilt by the adapter's zero-arity WithChildren.
	if _, opaque := e.(*scanPlanExpression); opaque {
		return nil, nil
	}
	holder, ok := e.(physicalPlanHolder)
	if !ok {
		return nil, nil
	}
	parent := holder.GetRecordQueryPlan()
	if parent == nil {
		return nil, nil
	}
	propertiesView, err := parent.OrdinalPhysicalProperties()
	if err != nil {
		var unavailable *plans.OrdinalLayoutUnavailableError
		if errors.As(err, &unavailable) && unavailable.Code == plans.OrdinalLayoutDynamicCarrier {
			return nil, nil
		}
		return nil, fmt.Errorf("%T ordinal physical properties: %w", parent, err)
	}
	exact, ok := plans.AsOrdinalPhysicalProperties(propertiesView)
	if !ok {
		return nil, fmt.Errorf("%T returned a foreign ordinal physical-property view", parent)
	}
	requirements := exact.RequiredInputLayouts()
	if len(requirements) == 0 {
		return nil, nil
	}
	if got, want := len(requirements), len(e.GetQuantifiers()); got != want {
		return nil, fmt.Errorf(
			"%T ordinal input requirements: got %d for %d quantifiers",
			parent, got, want)
	}
	return requirements, nil
}

// memberSatisfiesOrdinalRequirement checks only the candidate's stated
// provided layout. Dynamic carriers are not compatible with a concrete
// requirement; malformed constructed plans fail selection loudly.
func memberSatisfiesOrdinalRequirement(
	m expressions.RelationalExpression,
	requirement plans.OrdinalLayoutRequirement,
) (bool, error) {
	if requirement == nil {
		return true, nil
	}
	holder, ok := m.(physicalPlanHolder)
	if !ok {
		return false, nil
	}
	candidate := holder.GetRecordQueryPlan()
	if candidate == nil {
		return false, nil
	}
	layout, err := candidate.ProvidedOutputLayout()
	if err != nil {
		var unavailable *plans.OrdinalLayoutUnavailableError
		if errors.As(err, &unavailable) && unavailable.Code == plans.OrdinalLayoutDynamicCarrier {
			return false, nil
		}
		return false, fmt.Errorf("%T provided output layout: %w", candidate, err)
	}
	return requirement.SatisfiedBy(layout)
}

// bestOrdinalCompatiblePhysicalMember filters before comparing cost. This is
// the central safety property: an incompatible candidate never participates in
// the less fold and therefore cannot win merely by being cheaper.
func bestOrdinalCompatiblePhysicalMember(
	ref *expressions.Reference,
	requirement plans.OrdinalLayoutRequirement,
	less func(a, b expressions.RelationalExpression) bool,
) (expressions.RelationalExpression, error) {
	if ref == nil || requirement == nil {
		return nil, nil
	}
	return bestOrdinalCompatiblePhysicalMemberAmong(ref.AllMembers(), requirement, less)
}

// bestOrdinalCompatiblePhysicalMemberAmong is the property-keyed cost fold
// shared by optimizer retention and extraction. The caller chooses the member
// domain: OptimizeGroup passes FinalMembers because only finals may survive a
// physical prune, while extraction passes AllMembers for its historical
// physical fallback. Compatibility is always tested before cost.
func bestOrdinalCompatiblePhysicalMemberAmong(
	members []expressions.RelationalExpression,
	requirement plans.OrdinalLayoutRequirement,
	less func(a, b expressions.RelationalExpression) bool,
) (expressions.RelationalExpression, error) {
	if requirement == nil {
		return nil, nil
	}
	if less == nil {
		less = tieBrokenLess(properties.CostLess)
	}
	var best expressions.RelationalExpression
	for _, member := range members {
		compatible, err := memberSatisfiesOrdinalRequirement(member, requirement)
		if err != nil {
			return nil, err
		}
		if !compatible {
			continue
		}
		if best == nil || less(member, best) {
			best = member
		}
	}
	return best, nil
}

// selectedOrdinalCompatiblePhysicalMember preserves an already-stamped choice
// only when it is compatible. Otherwise it falls back to a cost comparison
// over the compatible subset retained in the Reference.
func selectedOrdinalCompatiblePhysicalMember(
	ctx context.Context,
	ref *expressions.Reference,
	requirement plans.OrdinalLayoutRequirement,
	sel BestMemberSelector,
	stats properties.StatisticsProvider,
) (expressions.RelationalExpression, error) {
	if err := plannerContextErr(ctx); err != nil {
		return nil, err
	}
	if ref == nil || requirement == nil {
		return nil, nil
	}
	if winner := ref.Winner(); winner != nil {
		compatible, err := memberSatisfiesOrdinalRequirement(winner, requirement)
		if err != nil {
			return nil, err
		}
		if compatible {
			return winner, nil
		}
	}
	if sel != nil && sel.HasBestMember(ref) {
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		selected := sel.BestMember(ref)
		if err := plannerContextErr(ctx); err != nil {
			return nil, err
		}
		compatible, err := memberSatisfiesOrdinalRequirement(selected, requirement)
		if err != nil {
			return nil, err
		}
		if compatible {
			return selected, nil
		}
	}
	less := costLessFor(sel, stats)
	if _, total := sel.(TieBrokenCostSelector); !total {
		less = tieBrokenLess(less)
	}
	return bestOrdinalCompatiblePhysicalMember(ref, requirement, less)
}

func isPhysicalPlan(e expressions.RelationalExpression) bool {
	if e == nil {
		return false
	}
	_, ok := e.(physicalPlanHolder)
	return ok
}
