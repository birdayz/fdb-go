// Portions derived from FoundationDB Record Layer (Quantifier.java,
// QueryPlan.java, RecordQueryPlan.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package plans

import (
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// QuantifierOverPlan wraps a child plan in the Quantifier a parent plan
// stores it as — the Go spelling of Java's `Quantifier.physical(
// call.memoizePlan(childPlan))`.
//
// StageCanonical, not StagePlanned: the stage records how far the PLANNER has
// processed a reference and is a separate decision from which member set the
// expression belongs in (see FinalOfAtStage). A plan's child belongs in the
// FINAL set — it is a plan — but stamping StagePlanned here would change what
// ExploreGroupTask does with the reference.
//
// Returns the zero Quantifier for a nil child so a leaf-shaped construction
// does not fabricate an empty reference.
func QuantifierOverPlan(child RecordQueryPlan) expressions.Quantifier {
	if child == nil {
		return expressions.Quantifier{}
	}
	return expressions.NewPhysicalQuantifier(
		expressions.FinalOfAtStage(child, expressions.StageCanonical))
}

// QuantifiersOverPlans is QuantifierOverPlan across an N-ary plan's child
// list — the Go spelling of Java's
// `children.stream().map(c -> Quantifier.physical(call.memoizePlan(c)))`.
//
// ORDER IS LOAD-BEARING and preserved exactly. Several of the plans that use
// this report ChildrenAsSet — Union, Intersection, MergeSortUnion — but that
// flag is about when two EXPRESSIONS are equivalent, not about whether this
// plan may reshuffle its own legs: Comparator indexes its reference plan by
// position, Selector picks by position, and every Explain renders legs in
// order. Index i in must stay index i out.
//
// A nil child yields the zero Quantifier, matching QuantifierOverPlan, so a
// list containing one round-trips back to a nil at the same position rather
// than shrinking the arity.
func QuantifiersOverPlans(children []RecordQueryPlan) []expressions.Quantifier {
	qs := make([]expressions.Quantifier, len(children))
	for i, child := range children {
		qs[i] = QuantifierOverPlan(child)
	}
	return qs
}

// plansFromQuantifiers is planFromQuantifier across a child-quantifier list,
// the read side of QuantifiersOverPlans and positionally its exact inverse.
//
// Builds a fresh slice on every call rather than caching one: the quantifiers
// are the single storage location for the parent->child edges now, and a
// cached plan slice would reintroduce the second location this step exists to
// delete. The cost is a small allocation per GetChildren; the benefit is that
// the two can never disagree.
//
// Always non-nil for a non-nil argument length, so a 0-leg set operation still
// hands back the empty-not-nil slice its callers saw when the legs were stored
// raw.
func plansFromQuantifiers(qs []expressions.Quantifier) []RecordQueryPlan {
	children := make([]RecordQueryPlan, len(qs))
	for i, q := range qs {
		children[i] = planFromQuantifier(q)
	}
	return children
}

// planFromQuantifier dereferences a child quantifier to THE plan it ranges
// over. Ports Java's Quantifier.Physical.getRangesOverPlan():
//
//	(RecordQueryPlan) Iterables.getOnlyElement(
//	        getRangesOver().getFinalExpressions())
//
// Java makes that dereference total by pruning a group to one final. Go keeps
// multiple finals when distinct physical properties require them and makes
// the dereference total with a stamped OPTIMIZE winner instead. A detached
// final singleton is the exact-selection fallback, and an exploratory member
// is consulted only for an in-progress group that has not finalized yet.
// RFC-224's TestExtractionIsUnambiguous verifies the selected Reference path
// after the task stack drains; it deliberately does not assert Java's
// singleton-final mechanism.
//
// Two accommodations Java does not need, both temporary:
//   - a member may still be a physical WRAPPER rather than a plan while the
//     wrapper layer is being retired, so a member exposing
//     GetRecordQueryPlan() is unwrapped. Matched structurally because the
//     wrapper interface lives in the cascades package, which this package
//     cannot import.
//   - the exploratory set is consulted when the final set is empty, for
//     references built mid-planning before finalization.
//
// Both go away with the wrappers.
func planFromQuantifier(q expressions.Quantifier) RecordQueryPlan {
	ref := q.GetRangesOver()
	if ref == nil {
		return nil
	}
	// A stamped OPTIMIZE winner IS the answer for a group pruned to its
	// cost-cheapest member for its requested ordering: the deferred-winner case
	// where a plan (a set operation) ranges over a SHARED multi-member leg group
	// whose per-ordering winner is chosen at optimization, not at yield. For a
	// singleton group the winner is that one member, so consulting it here is
	// behavior-preserving; for a multi-member group it returns the cost winner
	// instead of tripping the getOnlyElement singleton guard below. This is what
	// lets a deferred-winner set-op carry each leg as ONE live quantifier over
	// the real group rather than a separate snapshot — the RFC-184 W2 goal.
	// The physical sort resolves through this same path: it re-sorts its input, so
	// it needs the cheapest-valid member for ANY ordering — not a per-ordering
	// winner — and ref.Winner() is exactly that, the OPTIMIZE-chosen
	// overall-cheapest member (ordering-specific selection lives elsewhere, in
	// getWinnerForOrdering). Before the wrapper collapse the sort resolved this
	// itself via findBestPhysicalPlan; the collapsed plan routes through Winner()
	// here and reaches the same member.
	if w := ref.Winner(); w != nil {
		if p := planOfMember(w); p != nil {
			return p
		}
	}
	if p := onlyPlanFromFinalMembers(ref.FinalMembers()); p != nil {
		return p
	}
	return firstPlanFromMembers(ref.Members())
}

// planTypeFromQuantifier resolves a child quantifier to ANY member's plan for
// TYPE queries (GetResultType) — distinct from planFromQuantifier's IDENTITY
// resolution. A pass-through / column-aligned plan (set operation) flows its
// inner's row SHAPE, and every alternative in a group shares that shape, so the
// first member answers. Identity needs the single winner; type does not. This
// lets a deferred-winner plan report its result type DURING planning — before
// OPTIMIZE stamps the winner on its still-multi-member leg group — without
// tripping the singleton invariant that identity resolution enforces.
func planTypeFromQuantifier(q expressions.Quantifier) RecordQueryPlan {
	ref := q.GetRangesOver()
	if ref == nil {
		return nil
	}
	if p := firstPlanFromMembers(ref.FinalMembers()); p != nil {
		return p
	}
	return firstPlanFromMembers(ref.Members())
}

// selectedPlanFromQuantifier returns a concrete physical selection, never an
// arbitrary exploratory alternative. A stored winner is authoritative; a
// final singleton is the pinned-plan shape. In-progress exploratory groups
// return nil even when they happen to contain one member, since that group may
// still grow before optimization.
func selectedPlanFromQuantifier(q expressions.Quantifier) RecordQueryPlan {
	ref := q.GetRangesOver()
	if ref == nil {
		return nil
	}
	if winner := ref.Winner(); winner != nil {
		return planOfMember(winner)
	}
	// A singleton in the FINAL lane is a concrete selection only when the
	// reference is detached (FinalOf/FinalOfAtStage): those references have no
	// exploratory members. A live memo group keeps its logical/canonical
	// members while implementation rules add finals. Seeing the first final in
	// that mixed group does not select it -- more access paths can still arrive
	// later in the same exploration round. Treating it as selected freezes every
	// pass-through parent to that first plan's exact layout (normally Scan), so
	// subsequently generated IndexScan/FlatMap alternatives are incompatible at
	// extraction even when they are cheaper.
	if len(ref.Members()) != 0 {
		return nil
	}
	// Multiple physical finals before optimization are alternatives, not a
	// selected child. Constructor-time result/layout derivation may inspect one
	// for its common type, but must not panic or pretend one is the winner; the
	// extracted/relinked parent will receive the actual selected singleton.
	var selected RecordQueryPlan
	for _, member := range ref.FinalMembers() {
		plan := planOfMember(member)
		if plan == nil || plan == selected {
			continue
		}
		if selected != nil {
			return nil
		}
		selected = plan
	}
	return selected
}

// selectedInputOrdinalLayout returns the exact physical layout of a concrete
// selected child. Live memo edges have no selected member yet, and legacy
// dynamic-record children cannot state an ordinal layout; both deliberately
// return ok=false so construction can remain exploratory until extraction
// relinks the parent over a concrete singleton.
func selectedInputOrdinalLayout(q expressions.Quantifier) (layout values.OrdinalLayout, ok bool, err error) {
	child := selectedPlanFromQuantifier(q)
	if child == nil {
		return nil, false, nil
	}
	layout, err = child.ProvidedOutputLayout()
	if err == nil {
		return layout, true, nil
	}
	var unavailable *OrdinalLayoutUnavailableError
	if errors.As(err, &unavailable) && unavailable.Code == OrdinalLayoutDynamicCarrier {
		return nil, false, nil
	}
	return nil, false, err
}

// reanchorCurrentValueForInput normalizes an executable Value program onto the
// selected child's exact carrier handle. Reserved-current roots move to that
// exact handle, and source-relative fields supplied by the child's layout map
// to their carrier ordinals.
// CurrentCorrelation names a physical row phase, not a globally interchangeable
// alias: a materializing child (for example InMemorySort) publishes a fresh
// current handle even when its row type is unchanged. Retaining the upstream
// handle would therefore make the program unbindable at runtime.
//
// Non-current roots absent from the layout are intentionally preserved. They
// can name a declared physical edge or an outer binding and are validated by
// the operator-specific admission path.
func reanchorCurrentValueForInput(
	value values.Value,
	inputQ expressions.Quantifier,
) (values.Value, error) {
	if value == nil {
		return nil, nil
	}
	layout, selected, err := selectedInputOrdinalLayout(inputQ)
	if err != nil {
		return nil, err
	}
	if !selected {
		return value, nil
	}
	target := layout.Carrier()
	if target == nil {
		return nil, fmt.Errorf("selected input layout has no carrier")
	}
	edge, err := inputQ.RequireFlowedObjectValue()
	if err != nil {
		return nil, err
	}
	// A parent's physical edge denotes the selected child's OUTPUT phase. Map
	// that declaration before consulting materializer lineage: a sort's lineage
	// accepts values rooted in its INPUT phase, while an edge-rooted value is
	// already expressed at the sort output boundary.
	normalized, err := values.TranslateDeclaredEdgeRoot(value, edge, target)
	if err != nil {
		return nil, err
	}
	selectedChild := selectedPlanFromQuantifier(inputQ)
	// A materializer owns the complete input-to-output lineage. Give it the
	// source-relative program before the generic producer matcher runs: in a
	// chained FlatMap, a buried S.NAME must first cross the outer positional
	// merge's exact S window. Matching it directly against the upper flattened
	// RC sees only one top-level NAME (R.NAME) and would incorrectly select that
	// unrelated slot by the generic unique-name fallback.
	if materializer, ok := descendantValueMaterializer(selectedChild); ok {
		return reanchorThroughMaterializer(materializer, normalized)
	}
	producer := selectedChild.GetResultValue()
	if retained, ok := descendantRetainedResultProducer(selectedChild); ok {
		producer = retained
	}
	// The producer may be a layout-preserving DESCENDANT's result program, not
	// selectedChild's own, so the owned set is derived from the producer itself
	// rather than from selectedChild's quantifiers — those are the wrong legs
	// the moment the walk descends. Anything else arriving here is an outer
	// binding or a declared edge the operator-specific admission path validates,
	// and this producer has no evidence for it; the ownership set is what keeps
	// a same-named slot from answering on its behalf.
	normalized, err = values.ReanchorOwnedValueThroughProducer(
		normalized, producer, target, producerOwnedCorrelations(producer))
	if err != nil {
		return nil, err
	}
	normalized, err = values.ReanchorValueForLayout(normalized, target, layout)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

// inputValueMaterializer exposes the plan-time lineage needed to cross an
// operator that intentionally drops its child's source windows. Its runtime
// output remains current-only; this method is solely a checked rewrite from a
// pre-bound input program to the materialized output carrier.
type inputValueMaterializer interface {
	reanchorInputValueToOutput(values.Value) (values.Value, error)
}

// reanchorThroughMaterializer crosses materializer lineage. A partially
// reanchored program mixes current-row reads with source-relative fields, and
// a materializer decides lineage per program: the current part would claim the
// whole value and strand the rest. Each source-relative field crosses on its
// own first.
func reanchorThroughMaterializer(materializer inputValueMaterializer, value values.Value) (values.Value, error) {
	correlations := values.GetCorrelatedToOfValue(value)
	if _, current := correlations[values.CurrentCorrelation()]; current && len(correlations) > 1 {
		split, err := mapSourceRelativeFields(value, materializer.reanchorInputValueToOutput)
		if err != nil {
			return nil, err
		}
		value = split
	}
	return materializer.reanchorInputValueToOutput(value)
}

// mapSourceRelativeFields applies fn to every field read rooted at a
// non-current quantifier, rebuilding parents with checked reconstruction.
func mapSourceRelativeFields(
	value values.Value,
	fn func(values.Value) (values.Value, error),
) (values.Value, error) {
	if field, ok := values.AsFieldValue(value); ok {
		if root, isQOV := values.AsQuantifiedObjectValue(field.ChildValue()); isQOV &&
			root.Correlation() != values.CurrentCorrelation() {
			return fn(value)
		}
		return value, nil
	}
	children := value.Children()
	var rebuilt []values.Value
	for i, child := range children {
		mapped, err := mapSourceRelativeFields(child, fn)
		if err != nil {
			return nil, err
		}
		if mapped != child && rebuilt == nil {
			rebuilt = make([]values.Value, len(children))
			copy(rebuilt, children[:i])
		}
		if rebuilt != nil {
			rebuilt[i] = mapped
		}
	}
	if rebuilt == nil {
		return value, nil
	}
	return values.WithChildrenChecked(value, rebuilt)
}

func childValueMaterializer(plan RecordQueryPlan) (inputValueMaterializer, bool) {
	materializer, ok := plan.(inputValueMaterializer)
	return materializer, ok
}

// descendantValueMaterializer walks only exact row-preserving unary edges. A
// wrapper such as LIMIT keeps its child's precise provided-layout handle, so a
// projection above LIMIT still needs the lineage authority of a materializing
// sort below it. The walk stops as soon as a wrapper changes the layout or row
// type; source-window provenance must never leak through a reshaping operator.
func descendantValueMaterializer(plan RecordQueryPlan) (inputValueMaterializer, bool) {
	for plan != nil {
		if materializer, ok := childValueMaterializer(plan); ok {
			return materializer, true
		}
		quantifiers := plan.GetQuantifiers()
		if len(quantifiers) != 1 {
			return nil, false
		}
		inner := selectedPlanFromQuantifier(quantifiers[0])
		if inner == nil {
			return nil, false
		}
		outerLayout, outerErr := plan.ProvidedOutputLayout()
		innerLayout, innerErr := inner.ProvidedOutputLayout()
		if outerErr != nil || innerErr != nil ||
			outerLayout.Carrier() != innerLayout.Carrier() ||
			!outerLayout.RawEqual(innerLayout) {
			return nil, false
		}
		plan = inner
	}
	return nil, false
}

// descendantRetainedResultProducer finds the positional result program hidden
// by exact pass-through unary wrappers. PredicatesFilter, LIMIT, and similar
// nodes preserve their child's exact layout carrier but publish that carrier as
// their own bare result Value. A parent projection still needs the underlying
// NLJ/other RC to prove that logical A.ID is output ordinal 0; the wrapper's bare
// current QOV contains no source-lineage information.
//
// The walk uses the same exact row/layout identity gate as materializer lookup.
// It cannot cross a reshaping or freshly materializing operator, so source
// windows never leak across a producer boundary.
func descendantRetainedResultProducer(plan RecordQueryPlan) (values.Value, bool) {
	for plan != nil {
		if result := plan.GetResultValue(); result != nil {
			if _, ok := result.(*values.RecordConstructorValue); ok {
				return result, true
			}
		}
		quantifiers := plan.GetQuantifiers()
		if len(quantifiers) != 1 {
			return nil, false
		}
		inner := selectedPlanFromQuantifier(quantifiers[0])
		if inner == nil {
			return nil, false
		}
		outerLayout, outerErr := plan.ProvidedOutputLayout()
		innerLayout, innerErr := inner.ProvidedOutputLayout()
		if outerErr != nil || innerErr != nil ||
			outerLayout.Carrier() != innerLayout.Carrier() ||
			!outerLayout.RawEqual(innerLayout) {
			return nil, false
		}
		plan = inner
	}
	return nil, false
}

// onlyPlanFromFinalMembers is Java's `Iterables.getOnlyElement` half of
// getRangesOverPlan: a FINALIZED group has exactly one answer, and a
// quantifier dereferencing it that finds two has no basis for picking. Java
// throws there; so do we.
//
// The guard cannot fire today, and the reason is provenance, not luck: every
// reference a plan's quantifier ranges over is minted by QuantifierOverPlan,
// which builds a FRESH FinalOfAtStage singleton per child. A plan therefore
// never points at a shared memo group, so its final set holds exactly the one
// member that was put there. The guard goes live the moment that changes —
// i.e. the moment plan quantifiers point at shared references — which is
// precisely when silently taking the first member would start choosing an
// arbitrary plan out of a set of real alternatives.
//
// Counted by DISTINCT plan, not by member: while the wrapper layer is being
// retired a group's final set can legitimately hold both a wrapper and the
// plan it wraps — two members, one answer, no ambiguity.
func onlyPlanFromFinalMembers(members []expressions.RelationalExpression) RecordQueryPlan {
	var found RecordQueryPlan
	for _, m := range members {
		p := planOfMember(m)
		if p == nil || p == found {
			continue
		}
		if found != nil {
			panic(fmt.Sprintf(
				"plan-invariant: quantifier ranges over a reference with %d plan-typed final members (%T and %T) — a plan's child reference must be a singleton",
				len(members), found, p))
		}
		found = p
	}
	return found
}

// firstPlanFromMembers serves the EXPLORATORY fallback, where a multi-member
// set is the normal, expected state: the group holds every alternative
// explored so far and has not been pruned to a winner. No getOnlyElement
// contract applies, so the first plan-typed member answers.
func firstPlanFromMembers(members []expressions.RelationalExpression) RecordQueryPlan {
	for _, m := range members {
		if p := planOfMember(m); p != nil {
			return p
		}
	}
	return nil
}

// planOfMember returns the plan a member IS, or the plan it wraps, or nil.
func planOfMember(m expressions.RelationalExpression) RecordQueryPlan {
	if p, ok := m.(RecordQueryPlan); ok {
		return p
	}
	if w, ok := m.(interface{ GetRecordQueryPlan() RecordQueryPlan }); ok {
		return w.GetRecordQueryPlan()
	}
	return nil
}

// planEqualsAsExpression is the shared body of every plan's
// EqualsWithoutChildren(RelationalExpression, *AliasMap).
//
// The alias map is unused while plans hold no quantifiers: alias-aware
// comparison exists to equate two expressions whose children are bound to
// differently-named quantifiers, and a plan currently has none. Step 2 makes
// it meaningful.
//
// Not a method on PlanExprBase because it needs the concrete receiver to
// reach its EqualsPlanWithoutChildren; each plan type spells a one-line
// override that calls this.
func planEqualsAsExpression(self RecordQueryPlan, other expressions.RelationalExpression) bool {
	op, ok := other.(RecordQueryPlan)
	return ok && self.EqualsPlanWithoutChildren(op)
}

// scanComparisonCorrelations returns the correlations a scan-shaped plan
// reaches through its comparison operands. Ported from the cascades package's
// helper of the same name, which the scan and index-scan physical wrappers used
// for GetCorrelatedToWithoutChildren; the wrappers are retired in a later step.
func scanComparisonCorrelations(comps []*predicates.ComparisonRange) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	collect := func(c *predicates.Comparison) {
		if c == nil || c.Operand == nil {
			return
		}
		for a := range values.GetCorrelatedToOfValue(c.Operand) {
			out[a] = struct{}{}
		}
	}
	for _, cr := range comps {
		if cr == nil || cr.IsEmpty() {
			continue
		}
		if cr.IsEquality() {
			collect(cr.GetEqualityComparison())
		} else if cr.IsInequality() {
			for _, c := range cr.GetInequalityComparisons() {
				collect(c)
			}
		}
	}
	return out
}
