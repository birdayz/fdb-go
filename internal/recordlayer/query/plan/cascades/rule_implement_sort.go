// Portions derived from FoundationDB Record Layer (RemoveSortRule.java,
// ImplementationCascadesRule.java),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ImplementSortRule removes a logical LogicalSortExpression when the
// inner plan already satisfies the requested ordering. This is Java's
// RemoveSortRule pattern: sort is a constraint, not a physical operator.
//
// During PLANNING's top-down pass, the sort expression's requested
// ordering is pushed as a constraint to the inner reference (via
// GetRequestedOrderings). During the bottom-up pass, this rule checks
// if the inner partition's ordering satisfies the request, and if so,
// yields the inner plans directly (removing the sort).
//
// Ports Java's RemoveSortRule (ImplementationCascadesRule).
type ImplementSortRule struct {
	matcher matching.BindingMatcher
}

func NewImplementSortRule() *ImplementSortRule {
	return &ImplementSortRule{
		matcher: NewExpressionMatcher[*expressions.LogicalSortExpression]("implement_sort"),
	}
}

func (r *ImplementSortRule) Matcher() matching.BindingMatcher { return r.matcher }

func (r *ImplementSortRule) OnMatch(call *ImplementationRuleCall) {
	s := call.Bindings.Get(r.matcher).(*expressions.LogicalSortExpression)

	requestedOrdering := sortExpressionToRequestedOrdering(s)

	innerRef := s.GetInner().GetRangesOver()
	if innerRef == nil {
		return
	}
	sortInput, err := s.GetInner().RequireFlowedObjectValue()
	if err != nil {
		call.Fail(err)
		return
	}

	// Top-down: push ordering constraint to inner reference so
	// downstream rules (index scans) can satisfy it. The constraint crosses into
	// the inner reference's own current-row space, exactly as the dedicated
	// push rule does. The satisfaction checks below read the same rebased
	// request: a member's ordering describes its own output row, and Java's
	// RemoveSortRule states the sort's ordering over Quantifier.current() for
	// the same comparison.
	pushedOrdering, err := requestedOrderingAtInnerCurrent(requestedOrdering, s.GetInner())
	if err != nil {
		call.Fail(err)
		return
	}
	call.PushConstraint(innerRef, []*properties.RequestedOrdering{pushedOrdering.Sortable()})

	if requestedOrdering.IsPreserve() {
		for _, m := range innerRef.AllMembers() {
			if _, ok := m.(physicalPlanExpression); !ok {
				continue
			}
			call.YieldFinalExpression(m)
		}
		return
	}

	requestedParts := pushedOrdering.GetParts()
	preserveDistinctReq := properties.NewRequestedOrdering(
		requestedParts,
		properties.DistinctnessPreserveDistinctness,
		requestedOrdering.IsExhaustive(),
	)
	// The FlatMap recovery translates from the sort's declared input edge
	// itself, so it takes the request as the sort spells it.
	sortSpaceReq := properties.NewRequestedOrdering(
		requestedOrdering.GetParts(),
		properties.DistinctnessPreserveDistinctness,
		requestedOrdering.IsExhaustive(),
	)

	partitions := ToPlanPartitions(innerRef)
	for _, partition := range partitions {
		// Ordering is validated per expression, not once from the partition's
		// representative. Most producers are partitioned by their plain
		// Ordering, but a frozen FlatMap/NLJ carries a richer order derived
		// from its exact two child plans. Treating the first join as
		// representative of every otherwise-identical join in the bucket could
		// drop a sort over an unordered sibling.
		for _, expr := range partition.GetExpressions() {
			if !implementSortPartitionMember(
				call, partition, expr, preserveDistinctReq, sortSpaceReq, sortInput,
			) {
				return
			}
		}
	}
}

func implementSortPartitionMember(
	call *ImplementationRuleCall,
	partition *PlanPartition,
	expr expressions.RelationalExpression,
	preserveDistinctReq *properties.RequestedOrdering,
	sortSpaceReq *properties.RequestedOrdering,
	sortInput values.QuantifiedObjectValue,
) bool {
	ph, ok := expr.(physicalPlanExpression)
	if !ok {
		return true
	}
	// Satisfaction resolves through the SOURCE group for an
	// order-preserving wrapper (memberSatisfiesOrdering, see
	// orderingDelegator): a projection or map on that spine restates
	// the request through its result value on the way down, so
	// `ORDER BY u.h` over `(SELECT id AS h FROM t) u` reaches the scan
	// as ID. The wrapper's own derived ordering inherits the source's
	// keys untranslated, and judging the request against those matched
	// a renamed slot on its output name — never — and matched a SWAPPED
	// name on the coincidence: `ORDER BY u.id` over `(SELECT v AS id,
	// id AS v FROM t) u` met the scan's primary key ID by spelling,
	// dropped the sort, and answered rows in ID order for a sort on V.
	//
	// The equality-bound and distinct-coverage bookkeeping below still
	// reads `ordering` — this member's derived ordering, in its SOURCE's
	// space — against request parts in the sort's space. Across a
	// renaming wrapper the two do not meet, and the arms are then
	// CONSERVATIVE: a key they fail to pair leaves the yield unmarked
	// as strictly sorted or falls through to the plain pinned yield,
	// and neither elides anything the walk did not admit. Java reads
	// one pulled-up ordering for all four consumers; the two spaces
	// here are inert today because indexScanUnderOrderPreservingWrappers
	// never descends through a projection.
	ordering := computeWrapperRichOrdering(ph)
	if ordering == nil || !memberSatisfiesOrdering(ph, preserveDistinctReq) {
		// A FlatMap's Java ordering cases depend on the concrete pair
		// of child plans. Its initial implementation is built before
		// child data-access re-exploration has produced requested-order
		// index alternatives, so form the exact-child variants here,
		// at the bottom-up sort boundary where both child groups are
		// complete. Each candidate is verified through the same rich
		// property before the enforcer is removed.
		candidates, err := orderedFlatMapCandidatesAtSort(
			call, expr, sortSpaceReq, sortInput)
		if err != nil {
			call.Fail(err)
			return false
		}
		for _, candidate := range candidates {
			call.YieldFinalExpression(candidate)
		}
		return true
	}

	requestedParts := preserveDistinctReq.GetParts()
	eqBoundValues, equalityBoundUnsorted := countUnsortedEqualityBoundValues(ordering, requestedParts)

	// Java RemoveSortRule lines 112-125: when the partition is
	// distinct and all ordering values are covered by sort keys
	// or equality-bound keys, yield a strictlySorted copy.
	if partition.IsDistinct() && expressionStorageOrderingIsComplete(expr) &&
		allSortOrderingKeysCovered(ordering, requestedParts, eqBoundValues) {
		if pinned := pinOrderedSpine(expr, preserveDistinctReq, call.CostModel()); pinned != nil {
			strict, err := makeStrictlySorted(pinned)
			if err != nil {
				call.Fail(err)
				return false
			}
			call.YieldFinalExpression(strict)
		}
		return true
	}

	// Java RemoveSortRule lines 127-141: check this plan for
	// unique-index coverage → strictlySorted.
	//
	// Every yield here DROPS the sort on the strength of expr's claimed
	// ordering — an order-preserving wrapper must therefore have its
	// delegation spine pinned (pinOrderedSpine): otherwise extraction's
	// generic rebuild can relink its child group to a cheaper UNORDERED
	// sibling after the sort is gone. Unpinnable expressions are simply
	// not yielded — the in-memory sort alternative still competes.
	numKeys := len(requestedParts) + equalityBoundUnsorted
	pinned := pinOrderedSpine(expr, preserveDistinctReq, call.CostModel())
	if pinned == nil {
		return true
	}
	if strictlyOrderedIfUnique(pinned, numKeys) {
		strict, err := makeStrictlySorted(pinned)
		if err != nil {
			call.Fail(err)
			return false
		}
		call.YieldFinalExpression(strict)
	} else {
		call.YieldFinalExpression(pinned)
	}
	return true
}

func countUnsortedEqualityBoundValues(
	ordering *properties.RichOrdering,
	requestedParts []properties.RequestedOrderingPart,
) ([]values.Value, int) {
	eqBound := ordering.GetEqualityBoundValues()
	eqBoundValues := make([]values.Value, 0, len(eqBound))
	for value := range eqBound {
		eqBoundValues = append(eqBoundValues, value)
	}
	equalityBoundUnsorted := len(eqBound)
	seenEqBound := make([]bool, len(eqBoundValues))
	for _, part := range requestedParts {
		for i, value := range eqBoundValues {
			if !seenEqBound[i] && sortCoverageValuesEqual(part.Value, value) {
				seenEqBound[i] = true
				equalityBoundUnsorted--
				break
			}
		}
	}
	return eqBoundValues, equalityBoundUnsorted
}

func allSortOrderingKeysCovered(
	ordering *properties.RichOrdering,
	requestedParts []properties.RequestedOrderingPart,
	eqBoundValues []values.Value,
) bool {
	for _, v := range ordering.GetOrderingKeys() {
		inSort := false
		for _, part := range requestedParts {
			if sortCoverageValuesEqual(part.Value, v) {
				inSort = true
				break
			}
		}
		// inEq can be true for mixed-binding keys (one fixed +
		// one sorted) — GetOrderingKeys excludes all-fixed but
		// GetEqualityBoundValues includes any-fixed.
		inEq := false
		for _, value := range eqBoundValues {
			if sortCoverageValuesEqual(value, v) {
				inEq = true
				break
			}
		}
		if !inSort && !inEq {
			return false
		}
	}
	return true
}

// sortCoverageValuesEqual compares the exact keys used by the two sides of
// sort elimination. A logical sort names a column through its owning
// quantifier, while a physical ordering provider names the same column through
// the values-owned current-row carrier. RichOrdering.Satisfies bridges that
// phase boundary; the coverage checks that license a strictness claim must use
// the same bridge rather than falling back to ExplainValue text.
//
// Field reads are identity-bearing. Decide them with SameOrderingColumn first
// so equal ordinals from different layouts cannot meet through the structural
// comparator; CanBridgeOrderingValueRoots then handles only its documented
// current-row/owning-quantifier seam. Non-field expressions retain structural
// equality, with the same narrow root bridge for wrapped ordering values.
func sortCoverageValuesEqual(left, right values.Value) bool {
	if values.OrderingFieldPair(left, right) {
		return values.SameOrderingColumn(left, right) ||
			values.CanBridgeOrderingValueRoots(left, right)
	}
	return values.ValuesStructurallyEqual(left, right) ||
		values.CanBridgeOrderingValueRoots(left, right)
}

func orderedFlatMapCandidatesAtSort(
	call *ImplementationRuleCall,
	base expressions.RelationalExpression,
	requested *properties.RequestedOrdering,
	sortInput values.QuantifiedObjectValue,
) ([]expressions.RelationalExpression, error) {
	flatMap, ok := base.(*plans.RecordQueryFlatMapPlan)
	if !ok || requested == nil || requested.IsPreserve() {
		return nil, nil
	}
	quantifiers := flatMap.GetQuantifiers()
	if len(quantifiers) != 2 {
		return nil, nil
	}
	outerRef := quantifiers[0].GetRangesOver()
	innerRef := quantifiers[1].GetRangesOver()
	resultValue := flatMap.GetResultValue()
	if outerRef == nil || innerRef == nil || resultValue == nil {
		return nil, nil
	}
	outputRequested, admitted, err := requestedOrderingOnExactPlanOutput(
		requested, sortInput, flatMap)
	if err != nil {
		return nil, err
	}
	if !admitted {
		return nil, nil
	}
	outerOrderingResultValue := flatMapOrderingResultForChild(
		flatMap, flatMap.GetOuterAlias(), true)

	localAliases := map[values.CorrelationIdentifier]struct{}{
		flatMap.GetOuterAlias(): {},
		flatMap.GetInnerAlias(): {},
	}
	outerRequested := pushRequestedOrderingToSelectChildThroughOutput(
		outputRequested, outerOrderingResultValue,
		values.CurrentCorrelation(), flatMap.GetOuterAlias(), localAliases)
	innerRequested := pushRequestedOrderingToSelectChildThroughOutput(
		outputRequested, resultValue,
		values.CurrentCorrelation(), flatMap.GetInnerAlias(), localAliases)
	less := lessWithHashTieBreak(call.CostModel())

	rawOuters, err := collectJoinLegOrderingVariants(
		call,
		outerRef, properties.PreserveOrdering(), outerOrderingResultValue,
		flatMap.GetOuterAlias(), localAliases, less, false, call.Context)
	if err != nil {
		return nil, err
	}
	rawInners, err := collectJoinLegOrderingVariants(
		call,
		innerRef, properties.PreserveOrdering(), resultValue,
		flatMap.GetInnerAlias(), localAliases, less, false, call.Context)
	if err != nil {
		return nil, err
	}
	orderedOuters, err := collectJoinLegOrderingVariants(
		call,
		outerRef, outerRequested, outerOrderingResultValue,
		flatMap.GetOuterAlias(), localAliases, less, true, call.Context)
	if err != nil {
		return nil, err
	}
	orderedInners, err := collectJoinLegOrderingVariants(
		call,
		innerRef, innerRequested, resultValue,
		flatMap.GetInnerAlias(), localAliases, less, true, call.Context)
	if err != nil {
		return nil, err
	}
	var result []expressions.RelationalExpression
	for _, pair := range orderedJoinLegPairs(
		rawOuters, rawInners, orderedOuters, orderedInners,
		outputRequested, less,
	) {
		var addErr error
		result, addErr = appendOrderedFlatMapCandidate(
			result, flatMap, quantifiers, call, requested, sortInput, pair.outer, pair.inner)
		if addErr != nil {
			return nil, addErr
		}
	}
	return result, nil
}

func rebuildFlatMapWithExactChildren(
	flatMap *plans.RecordQueryFlatMapPlan,
	quantifiers []expressions.Quantifier,
	call *ImplementationRuleCall,
	outer, inner expressions.RelationalExpression,
) (expressions.RelationalExpression, error) {
	if outer == nil || inner == nil {
		return nil, nil
	}
	exactQuantifiers := []expressions.Quantifier{
		expressions.RebuildQuantifier(
			quantifiers[0], call.MemoizeFinalExpression(outer)),
		expressions.RebuildQuantifier(
			quantifiers[1], call.MemoizeFinalExpression(inner)),
	}
	return flatMap.WithQuantifiers(exactQuantifiers)
}

func appendOrderedFlatMapCandidate(
	result []expressions.RelationalExpression,
	flatMap *plans.RecordQueryFlatMapPlan,
	quantifiers []expressions.Quantifier,
	call *ImplementationRuleCall,
	requested *properties.RequestedOrdering,
	sortInput values.QuantifiedObjectValue,
	outer, inner expressions.RelationalExpression,
) ([]expressions.RelationalExpression, error) {
	candidate, err := rebuildFlatMapWithExactChildren(flatMap, quantifiers, call, outer, inner)
	if err != nil {
		return nil, err
	}
	ph, ok := candidate.(physicalPlanExpression)
	if !ok {
		return result, nil
	}
	candidateRequested, candidateAdmitted, err := requestedOrderingOnExactPlanOutput(
		requested, sortInput, ph.GetRecordQueryPlan())
	if err != nil {
		return nil, err
	}
	if !candidateAdmitted {
		return result, nil
	}
	ordering := computeWrapperRichOrdering(ph)
	if ordering == nil || !ordering.Satisfies(candidateRequested) {
		return result, nil
	}
	for _, existing := range result {
		existingPhysical, ok := existing.(physicalPlanExpression)
		if ok && plans.Equals(
			existingPhysical.GetRecordQueryPlan(),
			ph.GetRecordQueryPlan(),
		) {
			return result, nil
		}
	}
	return append(result, candidate), nil
}

// requestedOrderingOnExactPlanOutput moves a Sort's requested keys from its
// declared input edge onto one selected plan's exact current-row carrier. This
// is deliberately local to FlatMap recovery: two ordinary named roots are
// distinct owners and must not be made equivalent by the generic ordering
// comparator.
//
// Admission requires every requested part to be rewritten from the declared
// edge and to end exclusively in the selected carrier's correlation space. An
// independently minted current root, a foreign named root, or a same-alias
// exact-type drift therefore declines instead of borrowing this boundary.
func requestedOrderingOnExactPlanOutput(
	requested *properties.RequestedOrdering,
	declaration values.QuantifiedObjectValue,
	plan plans.RecordQueryPlan,
) (*properties.RequestedOrdering, bool, error) {
	if requested == nil || requested.IsPreserve() || declaration == nil || plan == nil {
		return nil, false, nil
	}
	layout, err := plan.ProvidedOutputLayout()
	if err != nil {
		return nil, false, err
	}
	if layout == nil || layout.Carrier() == nil ||
		layout.Carrier().Correlation() != values.CurrentCorrelation() {
		return nil, false, nil
	}

	parts := make([]properties.RequestedOrderingPart, len(requested.GetParts()))
	for i, part := range requested.GetParts() {
		translated, translateErr := values.TranslateDeclaredEdgeRoot(
			part.Value, declaration, layout.Carrier())
		if translateErr != nil {
			return nil, false, translateErr
		}
		if translated == part.Value {
			if _, isCurrent := values.GetCorrelatedToOfValue(part.Value)[values.CurrentCorrelation()]; isCurrent {
				// A current root that did not match the Sort's declared input edge
				// belongs to an independently constructed physical phase. Neither
				// the retained-leg producer bridge nor a structural layout reanchor
				// may claim it.
				return nil, false, nil
			}
			// A Sort can retain a leg key (O.ID) even though its declared input
			// edge names the complete FlatMap row. The selected FlatMap result
			// program is the checked source-to-output ordinal authority. Restrict
			// the producer bridge to the two declared runtime legs (plus any exact
			// retained windows) so its ordinary unique-name fallback cannot claim
			// a same-named foreign sibling.
			if flatMap, ok := plan.(*plans.RecordQueryFlatMapPlan); ok {
				owned := map[values.CorrelationIdentifier]struct{}{
					flatMap.GetOuterAlias(): {},
					flatMap.GetInnerAlias(): {},
				}
				for _, source := range layout.WindowSources() {
					owned[source.Correlation()] = struct{}{}
				}
				translated, translateErr = values.ReanchorOwnedValueThroughProducer(
					part.Value, flatMap.GetResultValue(), layout.Carrier(), owned)
				if translateErr != nil {
					return nil, false, translateErr
				}
			}
		}
		if translated == part.Value {
			// A retained layout window can prove a buried leg that the top result
			// program does not spell directly. This remains fail-closed for an
			// undeclared source, exact type drift, or independently owned current.
			translated, translateErr = values.ReanchorValueForLayout(
				part.Value, layout.Carrier(), layout)
			if translateErr != nil {
				return nil, false, translateErr
			}
			if translated == part.Value {
				return nil, false, nil
			}
		}
		correlations := values.GetCorrelatedToOfValue(translated)
		if len(correlations) != 1 {
			return nil, false, nil
		}
		if _, ok := correlations[layout.Carrier().Correlation()]; !ok {
			return nil, false, nil
		}
		parts[i] = properties.RequestedOrderingPart{
			Value: translated, SortOrder: part.SortOrder,
		}
	}
	return properties.NewRequestedOrdering(
		parts, requested.GetDistinctness(), requested.IsExhaustive()), true, nil
}

func (r *ImplementSortRule) GetRequestedOrderings(
	expr expressions.RelationalExpression,
) []*properties.RequestedOrdering {
	s, ok := expr.(*expressions.LogicalSortExpression)
	if !ok {
		return nil
	}
	return []*properties.RequestedOrdering{sortExpressionToRequestedOrdering(s)}
}

func sortExpressionToRequestedOrdering(s *expressions.LogicalSortExpression) *properties.RequestedOrdering {
	keys := s.GetSortKeys()
	if len(keys) == 0 {
		return properties.PreserveOrdering()
	}
	parts := make([]properties.RequestedOrderingPart, len(keys))
	for i, k := range keys {
		// Carry the explicit NULL placement (k.NullsFirst, nil = natural:
		// ASC→FIRST, DESC→LAST). An explicit non-natural placement maps to the
		// *NullsLast/*NullsFirst variant so the satisfaction check retains the
		// sort instead of eliding it against an opposite-null-placement scan.
		var sortOrder properties.RequestedSortOrder
		if !k.Reverse {
			sortOrder = properties.RequestedSortOrderAscending
			if k.NullsFirst != nil && !*k.NullsFirst {
				sortOrder = properties.RequestedSortOrderAscendingNullsLast
			}
		} else {
			sortOrder = properties.RequestedSortOrderDescending
			if k.NullsFirst != nil && *k.NullsFirst {
				sortOrder = properties.RequestedSortOrderDescendingNullsFirst
			}
		}
		parts[i] = properties.RequestedOrderingPart{
			Value:     k.Value,
			SortOrder: sortOrder,
		}
	}
	return properties.NewRequestedOrdering(parts, properties.DistinctnessNotDistinct, false)
}

// strictlyOrderedIfUnique checks whether the given expression is a unique
// index scan whose column count is covered by numKeys (requested sort keys +
// equality-bound unsorted keys). Mirrors Java's RemoveSortRule.strictlyOrderedIfUnique.
// Looks through Fetch wrappers to find the underlying index scan.
func strictlyOrderedIfUnique(expr expressions.RelationalExpression, numKeys int) bool {
	scan := indexScanUnderOrderPreservingWrappers(expr)
	if scan == nil {
		return false
	}
	return numKeys >= len(scan.GetColumnNames()) &&
		indexHasStreamEnforcedUniqueKey(scan)
}

// indexScanUnderOrderPreservingWrappers finds the index scan this expression's
// claimed ordering ultimately comes from.
//
// IT DELIBERATELY DOES NOT DESCEND THROUGH A FILTER, and that is a soundness
// requirement rather than a missing case. R2's two routes are NOT symmetric
// across its two consumers, which is the mirror image of the asymmetry recorded
// at indexHasStreamEnforcedUniqueKey:
//
//   - For the DISTINCT consumer, a residual filter's conjuncts are valid
//     evidence. The elision happens at the DISTINCT node, which sits ABOVE the
//     filter, so the stream the proof is about is the stream the decision is
//     made on.
//   - For THIS consumer it is not, because there is nowhere to put the
//     conclusion. `strictlySorted` is a field on RecordQueryIndexPlan, and
//     ordering.go:1222 hands it to NewRichOrdering as the scan's own DISTINCTNESS.
//     A filter's conjuncts prove something about the FILTER's output; marking the
//     scan below it asserts that property of a stream that still contains the
//     index's NULL entries. The claim is then readable from the bare scan node by
//     any consumer that never sees the filter — measured: `WHERE n <> 'z' ORDER
//     BY n` produced `PredicatesFilter(IndexScan(U, [*]))` whose scan reported
//     IsDistinct() == true over a full scan including every NULL entry.
//
// So only evidence that is a property of the SCAN ITSELF may license this claim,
// which is exactly the scan-range route: the range determines what the scan
// emits, so a range excluding the NULL boundary is a fact about the marked node.
// The refutation is pinned in the SQL-path witness rather than left as prose.
func indexScanUnderOrderPreservingWrappers(
	expr expressions.RelationalExpression,
) *plans.RecordQueryIndexPlan {
	if p, ok := expr.(*plans.RecordQueryIndexPlan); ok {
		return p
	}
	// A COVERING scan reads the same physical range; only the row shape differs,
	// so the ordering claim describes the same stream. This arm and
	// makeStrictlySorted move together — a shape admitted here but not stamped
	// there is a claim proved and then silently dropped.
	if cov, ok := expr.(*plans.RecordQueryCoveringIndexPlan); ok {
		return cov.GetIndexPlan()
	}
	// A fetch reshapes rows without removing any, so the scan under it emits
	// exactly what the fetch does and the flag describes the right stream.
	if fw, ok := expr.(*plans.RecordQueryFetchFromPartialRecordPlan); ok {
		ref := fw.GetInnerQuantifier().GetRangesOver()
		if ref == nil {
			return nil
		}
		for _, m := range ref.AllMembers() {
			if p, ok := m.(*plans.RecordQueryIndexPlan); ok {
				return p
			}
			if cov, ok := m.(*plans.RecordQueryCoveringIndexPlan); ok {
				return cov.GetIndexPlan()
			}
		}
	}
	return nil
}

// indexHasStreamEnforcedUniqueKey is the strict-ordering consumer of the same
// gate the DISTINCT elision uses, and the nullability clause inside it is a
// DELIBERATE DIVERGENCE FROM JAVA rather than an extra check to be simplified
// away.
//
// Java decides the whole question at RemoveSortRule.java:153 —
//
//	return matchCandidate.isUnique() && numKeys >= matchCandidate.getColumnSize();
//
// with NO nullability term anywhere on the path into it. Over a UNIQUE index on
// a NULLABLE column that claim is FALSE: under NULLS DISTINCT the uniqueness
// check is skipped when a component is NULL, so the index legitimately holds
// (NULL, pk=1), (NULL, pk=2), (NULL, pk=3) — three entries whose claimed sort
// key is identical. A consumer trusting strictlySorted to mean "no two rows
// compare equal on the sort key" is being told something false by construction,
// not in an edge case. Upstream soundness bug; see DIVERGENCES.md.
//
// The gate is therefore NOT relaxed to match Java. What makes the claim reachable
// on the streams where it is TRUE is a NULL-rejecting predicate emptying the
// index's exempt set, exactly as for the DISTINCT consumer.
//
// R2's two routes are not interchangeable, and the difference was recorded here
// as an open soundness question before it was settled. It is settled now, and
// the answer is in null_rejecting_scan_range.go with the binder citations: the
// DISTINCT route reads FILTER conjuncts, where three-valued semantics does the
// work, while an index scan's ComparisonRange is a PHYSICAL KEY ENCLOSURE, and
// comparison_range.go:196-203 classifies ComparisonEquals, ComparisonIsNull and
// ComparisonNotDistinctFrom alike as scan-range equality types.
//
// The worry was that an Equals over a NULL literal or a NULL-bound parameter
// would compile to a singleton range ENCLOSING the NULL boundary and, with no
// residual filter, emit NULL entries under a strict-sorting claim that has no
// residual to catch the error. That shape IS constructible — the planner builds
// the equality range and leaves no residual — but it does not enclose the NULL
// boundary: the binder short-circuits a NULL-valued equality to an EMPTY range
// (scan_range_binding.go:321-325) rather than seeking [null]. Zero rows have no
// ties. The two kinds that DO enclose the NULL boundary, IS NULL and IS NOT
// DISTINCT FROM, are the two the allow-list already refuses.
//
// So the scan-range route licenses the claim, and it is the ONLY route that may.
// The `WHERE email IS NOT NULL` of §5.7 is SARGed into the scan range, so this is
// also the route that fires on the shape the RFC quotes.
//
// The FILTER route is deliberately absent, and its absence is a second soundness
// finding rather than an omission — see indexScanUnderOrderPreservingWrappers.
// R2's routes are not symmetric across its two consumers: a residual filter's
// conjuncts prove something about the FILTER's output, and this consumer's only
// place to record a conclusion is a field on the SCAN below it.
//
// indexHasStreamEnforcedUniqueKey is therefore the same predicate restricted to
// ONE STREAM, exactly as the DISTINCT consumer's clause 8 is — with the stream
// described by what the scan's own range encloses.
func indexHasStreamEnforcedUniqueKey(p *plans.RecordQueryIndexPlan) bool {
	if p == nil || !p.IsUnique() {
		return false
	}
	keyColumns := p.GetColumnNames()
	// Each key column needs its own evidence and the positions are never rounded
	// up: a composite UNIQUE (a, b) with only `a` constrained still admits
	// (1, NULL) and (1, NULL), so an uncovered position stays false and declines
	// the proof. nullRejectedByScanRange states the evidence in the index's own
	// KEY COLUMN ORDER, which is the order GetKeyComponentTypes arrives in and
	// therefore the only order the gate can consume.
	return properties.SecondaryUniqueKeyEnforcedOnStream(
		p.GetKeyComponentTypes(), len(keyColumns),
		nullRejectedByScanRange(p.GetScanComparisons(), len(keyColumns)),
	)
}

// makeStrictlySorted returns an expression with its inner plan marked
// as strictlySorted. For index scans, this creates a new wrapper with
// a cloned plan. For Fetch wrappers, creates a new Fetch wrapping a
// strictlySorted index plan. For other plan types, returns unchanged.
//
// The wrappers it rebuilds must be exactly those
// indexScanUnderOrderPreservingWrappers descends through: a shape the walk
// admits but this function returns unchanged is a claim that was proved and then
// silently dropped, so the two enumerations move together.
func makeStrictlySorted(expr expressions.RelationalExpression) (expressions.RelationalExpression, error) {
	if p, ok := expr.(*plans.RecordQueryIndexPlan); ok {
		// WithStrictlySorted is a struct copy — it preserves the index metadata
		// (columns/pk/unique) the plan already carries (RFC-184 W2).
		return p.WithStrictlySorted(), nil
	}
	// A COVERING scan is the shape the access path now emits (RFC-220), so it
	// must be stamped too. Omitting it does not fail loudly: the walk above
	// admits the shape, proves the strict-ordering claim, and this function then
	// hands back the plan unchanged — the claim is silently dropped and the sort
	// it would have eliminated reappears. The stamp goes on the INNER scan, which
	// is where strictlySorted lives and where IsStrictlySorted() reads it from.
	if cov, ok := expr.(*plans.RecordQueryCoveringIndexPlan); ok {
		return cov.WithIndexPlan(cov.GetIndexPlan().WithStrictlySorted()), nil
	}
	if fw, ok := expr.(*plans.RecordQueryFetchFromPartialRecordPlan); ok {
		inner := fw.GetInner()
		if cov, ok := inner.(*plans.RecordQueryCoveringIndexPlan); ok {
			newCov := cov.WithIndexPlan(cov.GetIndexPlan().WithStrictlySorted())
			// A plan is memoized as a final at the planned stage (Java's memoizePlan).
			newCovRef := expressions.FinalOfAtStage(newCov, expressions.StagePlanned)
			return plans.NewRecordQueryFetchFromPartialRecordPlanFromQuantifier(
				expressions.NewPhysicalQuantifier(newCovRef),
				fw.GetTranslateValueFunction(),
				fw.GetResultType(),
				fw.GetFetchIndexRecords(),
			)
		}
		if idxPlan, ok := inner.(*plans.RecordQueryIndexPlan); ok {
			// The index scan is its own cascades expression (RFC-184 W2), carrying its
			// metadata on the plan; WithStrictlySorted preserves it (struct copy). The
			// strictly-sorted path is only reached for a unique index (see
			// strictlyOrderedIfUnique), so the plan's unique flag is already true.
			newIdxPlan := idxPlan.WithStrictlySorted()
			newIdxRef := expressions.FinalOfAtStage(newIdxPlan, expressions.StagePlanned)
			newFetchQ := expressions.NewPhysicalQuantifier(newIdxRef)
			// The fetch is its own cascades expression carrying the live newIdxRef
			// edge (RFC-184 W2).
			return plans.NewRecordQueryFetchFromPartialRecordPlanFromQuantifier(
				newFetchQ,
				fw.GetTranslateValueFunction(),
				fw.GetResultType(),
				fw.GetFetchIndexRecords(),
			)
		}
	}
	return expr, nil
}

var _ ImplementationRule = (*ImplementSortRule)(nil)
