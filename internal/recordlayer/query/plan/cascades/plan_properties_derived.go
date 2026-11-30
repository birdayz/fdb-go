// Portions derived from FoundationDB Record Layer (
// DistinctRecordsProperty.java, PrimaryKeyProperty.java,
// StoredRecordProperty.java, RecordQueryUnionOnValuesPlan.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

func computeWrapperOrdering(w physicalPlanExpression) properties.Ordering {
	if rich, isJoin := computeJoinRichOrdering(w); isJoin {
		return rich.PlainOrdering()
	}
	if hinter, ok := w.(properties.OrderingHinter); ok {
		return hinter.HintOrdering()
	}
	return properties.Ordering{}
}

func computeWrapperRichOrdering(w physicalPlanExpression) *properties.RichOrdering {
	if rich, isJoin := computeJoinRichOrdering(w); isJoin {
		return rich
	}
	if rh, ok := w.(properties.RichOrderingHinter); ok {
		return rh.HintRichOrdering()
	}
	o := computeWrapperOrdering(w)
	if !o.IsKnown || len(o.Keys) == 0 {
		return properties.EmptyOrdering()
	}
	bm := make(map[values.Value][]properties.OrderingBinding, len(o.Keys))
	for i, k := range o.Keys {
		// Map (descending, nulls-first) -> the matching ProvidedSortOrder,
		// including the counterflow variants. NullsFirstAt defaults to the
		// natural placement, so natural-order producers (index scans, which
		// leave NullsFirst empty) yield plain ASCENDING/DESCENDING unchanged;
		// only a counterflow in-memory sort yields a counterflow value, which
		// keeps a parent sort from eliding against it incorrectly.
		desc := o.DescendingAt(i)
		nullsFirst := o.NullsFirstAt(i)
		var dir properties.ProvidedSortOrder
		switch {
		case !desc && nullsFirst:
			dir = properties.ProvidedSortOrderAscending // ASC_NULLS_FIRST
		case !desc && !nullsFirst:
			dir = properties.ProvidedSortOrderAscendingNullsLast // ASC_NULLS_LAST (counterflow)
		case desc && !nullsFirst:
			dir = properties.ProvidedSortOrderDescending // DESC_NULLS_LAST
		default: // desc && nullsFirst
			dir = properties.ProvidedSortOrderDescendingNullsFirst // DESC_NULLS_FIRST (counterflow)
		}
		bm[k] = []properties.OrderingBinding{properties.SortedBinding(dir)}
	}
	return properties.NewRichOrdering(bm, o.Keys, properties.NotDistinct())
}

// computeJoinRichOrdering ports Java OrderingProperty.visitFlatMapPlan for
// Go's correlated FlatMap implementation. An ordered claim is made only
// when both child edges are exact final singletons. That qualification is
// essential in Go: a normal join ranges over shared memo groups and extraction
// is free to relink those edges to their cheaper winners. The ordering-aware
// NLJ variants freeze both selected children in private final references before
// they reach this property.
//
// Java's cases are:
//   - outer max cardinality == 1: the result follows the inner;
//   - otherwise, a non-distinct outer determines the whole result ordering;
//   - a distinct outer permits the inner ordering to be appended.
func computeJoinRichOrdering(w physicalPlanExpression) (*properties.RichOrdering, bool) {
	if w == nil {
		return nil, false
	}
	plan := w.GetRecordQueryPlan()
	if plan == nil {
		return nil, false
	}

	var flatMap *plans.RecordQueryFlatMapPlan
	switch p := plan.(type) {
	case *plans.RecordQueryFlatMapPlan:
		flatMap = p
	default:
		return nil, false
	}
	result := flatMap.GetResultValue()

	quantifiers := plan.GetQuantifiers()
	if len(quantifiers) != 2 || result == nil {
		return properties.EmptyOrdering(), true
	}
	// Quantifier aliases identify memo edges; FlatMap result programs and the
	// runtime binder use the plan's declared leg aliases. Extraction commonly
	// rebuilds an edge as a fresh q$ identifier while retaining a logical T/I
	// binding in the result Value. Pulling ordering through that Value with the
	// edge alias silently produces an empty ordering.
	outerAlias := flatMap.GetOuterAlias()
	innerAlias := flatMap.GetInnerAlias()
	outerExpr, ok := exactFinalPhysicalMember(quantifiers[0].GetRangesOver())
	if !ok {
		return properties.EmptyOrdering(), true
	}
	innerExpr, ok := exactFinalPhysicalMember(quantifiers[1].GetRangesOver())
	if !ok {
		return properties.EmptyOrdering(), true
	}

	outerOrdering := computeWrapperRichOrdering(outerExpr)
	innerOrdering := computeWrapperRichOrdering(innerExpr)
	if outerOrdering == nil || innerOrdering == nil {
		return properties.EmptyOrdering(), true
	}
	localAliases := map[values.CorrelationIdentifier]struct{}{outerAlias: {}, innerAlias: {}}
	outerOrdering, err := pullChildOrderingThroughResult(
		outerOrdering, outerExpr,
		flatMapOrderingResultForChild(flatMap, outerAlias, true), outerAlias,
		localAliases,
	)
	if err != nil {
		return properties.EmptyOrdering(), true
	}
	innerOrdering, err = pullChildOrderingThroughResult(
		innerOrdering, innerExpr, result, innerAlias, localAliases,
	)
	if err != nil {
		return properties.EmptyOrdering(), true
	}
	if outerOrdering == nil || innerOrdering == nil {
		return properties.EmptyOrdering(), true
	}

	outerCardinalities := computeCardinalities(outerExpr, outerExpr.GetRecordQueryPlan())
	outerMax := outerCardinalities.GetMaxCardinality()
	if !outerMax.IsUnknown() && outerMax.Value() == 1 {
		return innerOrdering, true
	}
	if !outerOrdering.IsDistinct() {
		return outerOrdering, true
	}
	return properties.ConcatOrderings(outerOrdering, innerOrdering), true
}

// pullChildOrderingThroughResult crosses both physical row boundaries involved
// in a join-ordering proof. A selected child publishes ordering keys on its
// exact provided-layout carrier, while the FlatMap result program names that
// row through the plan's logical runtime binding alias. Pulling directly from
// `_current` through a T-rooted result Value drops every key; using the memo
// edge q$ alias instead also misses because it is not a runtime binding.
func pullChildOrderingThroughResult(
	ordering *properties.RichOrdering,
	child physicalPlanExpression,
	resultValue values.Value,
	resultAlias values.CorrelationIdentifier,
	localAliases map[values.CorrelationIdentifier]struct{},
) (*properties.RichOrdering, error) {
	if ordering == nil || child == nil || child.GetRecordQueryPlan() == nil {
		return nil, nil
	}
	layout, err := child.GetRecordQueryPlan().ProvidedOutputLayout()
	if err != nil || layout == nil || layout.Carrier() == nil {
		return ordering.PullUpThroughValue(resultValue, resultAlias, localAliases)
	}
	bound, err := ordering.PullUpThroughValue(layout.Carrier(), resultAlias, localAliases)
	if err != nil || bound == nil {
		return bound, err
	}
	// A QOV result is already the child's whole row expressed under the
	// FlatMap's runtime binding alias. The first pull has reached exactly that
	// space; pushing it through the same passthrough again would require the
	// bound T-rooted key to match the original `_current` QOV and drop it.
	if resultQOV, ok := values.AsQuantifiedObjectValue(resultValue); ok &&
		resultQOV.Correlation() == resultAlias {
		return bound, nil
	}
	return bound.PullUpThroughValue(resultValue, resultAlias, localAliases)
}

// flatMapOrderingResultForChild returns the semantic result-value lens used to
// translate an individual child's ordering. Resolved FieldValues always retain
// their exact QOV root, so the old ordering-only qualification of childless
// FieldValues is neither necessary nor representable. The inherit flag still
// controls whether callers may use the result as the outer ordering lens.
func flatMapOrderingResultForChild(
	flatMap *plans.RecordQueryFlatMapPlan,
	childAlias values.CorrelationIdentifier,
	outer bool,
) values.Value {
	if flatMap == nil {
		return nil
	}
	result := flatMap.GetResultValue()
	if !outer || !flatMap.InheritOuterRecordProperties() {
		return result
	}
	return result
}

// exactFinalPhysicalMember resolves the private-reference shape used by an
// ordering-aware join leg. A shared or exploratory group is deliberately
// rejected even when it currently has one apparent winner: it can still grow
// or be relinked, invalidating a sort-elision proof made against that member.
func exactFinalPhysicalMember(ref *expressions.Reference) (physicalPlanExpression, bool) {
	if ref == nil || len(ref.Members()) != 0 {
		return nil, false
	}
	finals := ref.FinalMembers()
	if len(finals) != 1 {
		return nil, false
	}
	ph, ok := finals[0].(physicalPlanExpression)
	return ph, ok && ph.GetRecordQueryPlan() != nil
}

// computeCardinalities computes the Cardinalities property for a physical plan
// wrapper. Matches Java's CardinalitiesVisitor per-plan-type logic for all plan
// types Go supports.
//
// Since RFC-195 this is a THIN ADAPTER: the per-operator derivation lives on the
// plans themselves (plans.CardinalityProver), and all that remains here is
// resolving each child edge to an interval — which is genuinely this layer's
// job, since only cascades knows about References, property maps and winners.
// The signature is kept for the property-map consumers.
//
// The derivation moved because it lived at the TOP of the layering
// (expressions <- properties <- plans <- cascades) while switching exclusively
// on `plans.*` types, which put it out of reach of the `properties` cost walk
// that the memo's winner selection actually ranks with. That unreachability is
// why the cost model could contradict it six ways.
func computeCardinalities(w physicalPlanExpression, plan plans.RecordQueryPlan) properties.Cardinalities {
	prover, ok := plan.(properties.CardinalityProver)
	if !ok {
		return properties.UnknownCardinalities()
	}
	return prover.ProvenCardinalities(cardinalityChildrenForPlan(w, plan))
}

// cardinalityChildrenForPlan resolves plan's child edges to intervals,
// preserving the per-arm resolver choice the derivation had before it moved to
// the plans layer.
//
// Transparent (1:1) wrappers and the InUnion use the OrInner resolver: the
// data-access path exposes a composite EITHER as a wrapper with a single
// SNAPSHOT-quantifier child whose Reference carries no populated property map,
// OR as an adapter reporting no child quantifier at all, and in both forms a
// plain Reference read reports unknown so a point lookup never receives its
// proven AtMostOne. Every other operator reads its children straight off the
// wrapper's quantifiers.
func cardinalityChildrenForPlan(w physicalPlanExpression, plan plans.RecordQueryPlan) []properties.Cardinalities {
	// A LEAF proves its bound from its own shape alone and never consults a
	// child, so it must stay answerable with no wrapper at all — callers wanting
	// a plan-local proof legitimately pass a nil one, and the per-arm switch
	// this adapter replaced never touched the wrapper on those arms. Resolving
	// edges unconditionally would make a leaf's proof depend on a wrapper it
	// does not use.
	if w == nil {
		return nil
	}
	if usesOrInnerChildResolver(plan) {
		return []properties.Cardinalities{cardinalitiesFromChildRefOrInner(w, plan)}
	}
	return cardinalitiesFromChildRefs(w)
}

// usesOrInnerChildResolver reports whether plan's child edge must be resolved
// through the OrInner fallback rather than straight off the wrapper's
// quantifiers.
//
// Split out as a named predicate so a test can ENUMERATE this taxonomy instead
// of re-typing it. A second hand-maintained list of plan types is exactly the
// drift channel RFC-195 exists to close, one level down: a transparent wrapper
// added later would silently take the plain resolver and lose its child's
// proven bound wherever the data-access path exposes the composite without a
// populated property map.
func usesOrInnerChildResolver(plan plans.RecordQueryPlan) bool {
	switch plan.(type) {
	case *plans.RecordQueryTypeFilterPlan,
		*plans.RecordQueryMapPlan,
		*plans.RecordQueryTempTableInsertPlan,
		*plans.RecordQueryFetchFromPartialRecordPlan,
		*plans.RecordQueryInUnionPlan:
		return true
	}
	return false
}

// cardinalitiesFromChildRefOrInner is cardinalitiesFromChildRef for a transparent
// (1:1) wrapper, with a fallback to the concrete embedded child. The data-access
// path exposes a composite (e.g. TypeFilter(Scan) over a full-PK-equality point
// scan) EITHER as a wrapper with a single SNAPSHOT-quantifier child whose
// Reference carries no populated property map, OR as a scanPlanExpression adapter
// that reports NO child quantifier at all — in both forms cardinalitiesForRef
// reports unknown and a point lookup never receives its proven AtMostOne (the
// booked M3-followup).
//
// Two hazards shape the fallback:
//   - A POPULATED property map that weakens to unknown is a LEGITIMATE unknown,
//     not a missing property (a group with both bounded and unbounded final
//     members correctly weakens to the least-constraining bound). Never
//     second-guess it — trust the ref when its property map is populated.
//   - The concrete child is reached through planFromQuantifier, which PANICS on a
//     reference with ≥2 DISTINCT plan-typed final members and no winner. Resolve
//     the child edge only when it is unambiguous (childPlanIfUnambiguous).
//
// Under those guards computing the embedded child is exact for a 1:1 wrapper and
// can only TIGHTEN the bound (the M3 guard's safe direction).
func cardinalitiesFromChildRefOrInner(w physicalPlanExpression, plan plans.RecordQueryPlan) properties.Cardinalities {
	// Resolve the child edge off the PLAN, not the physical wrapper: a
	// scanPlanExpression adapter exposes NO wrapper quantifier while the wrapped
	// plan has a live child, so w.GetQuantifiers() would miss both the child's
	// populated property map and its concrete plan.
	qs := plan.GetQuantifiers()
	if len(qs) != 1 {
		return properties.UnknownCardinalities()
	}
	childRef := qs[0].GetRangesOver()
	if childRef == nil {
		return properties.UnknownCardinalities()
	}
	if pm := GetRefPlanPropertiesMap(childRef); pm != nil && len(pm.All()) > 0 {
		// Populated — trust the (possibly weakened) group cardinality as-is. A
		// mixed bounded/unbounded group legitimately weakens to unknown and must
		// not be second-guessed by following one member's bound.
		return cardinalitiesForRef(childRef)
	}
	// No populated property map (a snapshot quantifier, or the scanPlanExpression
	// adapter). Recover the bound from the single concrete child, resolved
	// unambiguously.
	if childPlan, ok := childPlanIfUnambiguous(childRef); ok {
		if ph, ok := childPlan.(physicalPlanExpression); ok {
			return computeCardinalities(ph, childPlan)
		}
	}
	return properties.UnknownCardinalities()
}

// childPlanIfUnambiguous returns the single concrete plan a child reference
// resolves to, and true, only when that resolution is UNAMBIGUOUS. It follows
// planFromQuantifier's resolution ORDER — a group winner first; else exactly one
// distinct plan-typed FINAL member (≥2 there is the onlyPlanFromFinalMembers
// panic case → ambiguous); else, with NO plan among the final members, a lone
// distinct plan-typed general member (the InitialOf(plan) exploratory shape
// MemoizeExpression can leave during planning) — but is deliberately STRICTER
// than planFromQuantifier at the last step: where firstPlanFromMembers would pick
// an arbitrary first among ≥2 competing general members, this declines (ok=false),
// because following an arbitrary member's cardinality would be unsound and
// UnknownCardinalities is the M3 guard's safe direction. It therefore resolves
// the same plan whenever it resolves, and never resolves a shape planFromQuantifier
// panics on.
func childPlanIfUnambiguous(ref *expressions.Reference) (plans.RecordQueryPlan, bool) {
	if ref == nil {
		return nil, false
	}
	// A group winner is what planFromQuantifier returns first — unambiguous.
	if wn := ref.Winner(); wn != nil {
		if ph, ok := wn.(physicalPlanExpression); ok {
			if p := ph.GetRecordQueryPlan(); p != nil {
				return p, true
			}
		}
	}
	// Final members: exactly one distinct plan resolves; ≥2 is the panic case.
	if p, n := distinctPlanMember(ref.FinalMembers()); n == 1 {
		return p, true
	} else if n >= 2 {
		return nil, false
	}
	// No plan among final members — resolve a lone exploratory member.
	if p, n := distinctPlanMember(ref.Members()); n == 1 {
		return p, true
	}
	return nil, false
}

// distinctPlanMember returns the sole distinct plan-typed member and a count
// capped at 2 (0 = none, 1 = exactly one, 2 = two or more distinct plans). The
// distinct dedup by pointer identity mirrors onlyPlanFromFinalMembers.
func distinctPlanMember(members []expressions.RelationalExpression) (plans.RecordQueryPlan, int) {
	var only plans.RecordQueryPlan
	n := 0
	for _, m := range members {
		ph, ok := m.(physicalPlanExpression)
		if !ok {
			continue
		}
		p := ph.GetRecordQueryPlan()
		if p == nil || p == only {
			continue
		}
		if only != nil {
			return only, 2 // ≥2 distinct plans
		}
		only = p
		n = 1
	}
	return only, n
}

// cardinalitiesFromChildRefs returns Cardinalities for each child
// Reference. For multi-child wrappers (union, intersection, join).
func cardinalitiesFromChildRefs(w physicalPlanExpression) []properties.Cardinalities {
	qs := w.GetQuantifiers()
	result := make([]properties.Cardinalities, len(qs))
	for i, q := range qs {
		result[i] = cardinalitiesForRef(q.GetRangesOver())
	}
	return result
}

// cardinalitiesForRef returns the Cardinalities from a Reference's
// plan properties. If the Reference has plan properties, it returns
// the weakened (least constraining) cardinality across all members.
// Falls back to UnknownCardinalities if no properties are available.
func cardinalitiesForRef(ref *expressions.Reference) properties.Cardinalities {
	pm := GetRefPlanPropertiesMap(ref)
	if pm == nil {
		return properties.UnknownCardinalities()
	}
	all := pm.All()
	if len(all) == 0 {
		return properties.UnknownCardinalities()
	}
	items := make([]properties.Cardinalities, 0, len(all))
	for _, props := range all {
		items = append(items, props.GetCardinalities())
	}
	// Weaken across all members — take the least constraining bounds.
	return properties.WeakenCardinalities(items)
}
