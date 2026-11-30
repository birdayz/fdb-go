// Portions derived from FoundationDB Record Layer (
// ImplementNestedLoopJoinRule.java, FieldValue.java, PartitionSelectRule.java,
// RewriteOuterJoinRule.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// implementExistentialSelect handles a binary SelectExpression with at least
// one existential edge; each such edge gets its own FirstOrDefault witness.
//
// RFC-141: this matches Java's ImplementNestedLoopJoinRule exactly. The
// FlatMap is a PURE MAP — there is no EXISTS/NOT-EXISTS join mode. The
// existential semantics are emergent from what wraps the inner:
//
//   - The existential inner is wrapped in FirstOrDefault(inner, NULL) so it
//     yields EXACTLY ONE row (the first real inner row, or a NULL default on
//     an empty subquery), and that FOD plan is used AS THE FLATMAP INNER.
//   - WHERE-EXISTS is a SEPARATE residual filter on top of the FOD: Java's
//     ExistentialValuePredicate.toResidualPredicate() → ValuePredicate(QOV,
//     NOT_NULL). For an empty subquery FOD yields NULL → QOV IS NOT NULL is
//     FALSE → the inner yields zero rows → the pure-map FlatMap emits nothing
//     for that outer row (the semi-join). NOT-EXISTS flips the comparison to
//     IS NULL (the FlatMap inner yields the outer iff the subquery is empty).
//   - SELECT-EXISTS (projection) needs NO residual filter at all: the boolean
//     is computed by the map's resultValue (ExistsValue.eval reads the inner
//     binding — bound non-null ⇒ true, NULL ⇒ false).
//
// Correlation/join predicates that filter the inner rows (e.g. child.pid =
// parent.id) live INSIDE the inner subquery's plan already, or are pushed onto
// the inner scan range by tryExistsFlatMap; they filter the inner BELOW the
// FOD so FOD takes the first MATCHING inner row.
func (r *ImplementNestedLoopJoinRule) implementExistentialSelect(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	quants []expressions.Quantifier,
	aliases []string,
) {
	outerRef := quants[0].GetRangesOver()
	innerRef := quants[1].GetRangesOver()
	if outerRef == nil || innerRef == nil {
		return
	}
	// Java rejects this orientation before selecting plans: the outer executes
	// before the existential inner has installed its binding.
	if referenceIsCorrelatedTo(outerRef, quants[1].GetAlias()) {
		return
	}

	// Java's rule rolls the legs' plan partitions up (the outer per ordering,
	// the inner to ONE partition under a preserve request) and ranges each
	// edge over a reference holding every plan of its partition, which that
	// reference's own cost comparison resolves. The existential inner is
	// frozen under FirstOrDefault and rewritten per concrete plan below
	// (correlated-layout normalization), so Go takes that same local choice
	// here, with the same comparator: the group's preserve winner. The outer
	// member only seeds the outer layout; the FlatMap's outer edge interns it
	// back to its whole group. Measured and reverted (RFC-257 WS-F F-8,
	// 2026-10-06): yielding per inner member moved 3 golden and 15 factory
	// plans, several worse (a fetch before the residual instead of after
	// it), because the choice then happens at the parent group instead; per
	// outer member too exhausts the task budget on a union-heavy outer
	// (TestPlanHarness_FixedFactorUnionJavaComparable).
	//
	// The outer is rolled up per ordering, as Java does: besides the preserve
	// winner, the cheapest outer member satisfying each ordering requested of
	// the outer group seeds its own FlatMap. Without it a cheaper unordered
	// outer (a full index scan) is the only seed, and an ORDER BY its group
	// can satisfy (the primary key) needs an in-memory sort Java never plans.
	for _, outerExpr := range existentialOuterSeeds(call, outerRef) {
		r.implementExistentialSelectFrom(call, sel, quants, aliases, outerRef, innerRef, outerExpr)
		if call.Err() != nil {
			return
		}
	}
}

// existentialOuterSeeds returns the outer group's preserve winner followed by
// the distinct cheapest members satisfying each ordering requested of it.
func existentialOuterSeeds(call *ExpressionRuleCall, outerRef *expressions.Reference) []expressions.RelationalExpression {
	less := call.CostModel()
	winner, _ := getWinnerForOrdering(outerRef, properties.PreserveOrdering(), less)
	if winner == nil {
		return nil
	}
	seeds := []expressions.RelationalExpression{winner}
	requested, _ := Get(call.Constraints, outerRef, RequestedOrderingConstraintKey)
	for _, ro := range requested {
		if ro == nil || ro.IsPreserve() {
			continue
		}
		best := bestSatisfyingMember(outerRef, ro, less)
		if best == nil || slices.Contains(seeds, best) {
			continue
		}
		seeds = append(seeds, best)
	}
	return seeds
}

// implementExistentialSelectFrom plans the existential FlatMap over one outer
// seed.
func (r *ImplementNestedLoopJoinRule) implementExistentialSelectFrom(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	quants []expressions.Quantifier,
	aliases []string,
	outerRef, innerRef *expressions.Reference,
	outerExpr expressions.RelationalExpression,
) {
	outerExpr, outerPlan, innerExpr, innerPlan, ok := prepareExistentialOuterAndInnerPlans(
		call, quants, outerExpr, innerRef,
	)
	if !ok {
		return
	}

	innerIsExistential := quants[1].Kind() == expressions.QuantifierExistential
	regularPreds, hasExistsFilter, negated, hasBooleanExists, ok := partitionExistentialSelectPredicates(
		call, sel, quants[1].GetAlias(), innerIsExistential,
	)
	if !ok {
		return
	}

	outerCorr, innerCorr := resolveExistentialCorrelations(quants, aliases)
	resultValue, outerLayoutPlan, outerExpr, outerPlan, exactOuterAuthority, ok := prepareExistentialOuterLayout(
		call, sel, quants, outerCorr, innerCorr, outerExpr, outerPlan, innerPlan, regularPreds,
	)
	if !ok {
		return
	}

	// The inner-leg alias set — the below-FOD-vs-outer routing authority (see the
	// detailed note at the below-FOD rebase). Computed here so the hoist can rebase
	// exactly the inner-residual preds.
	innerLegs := collectInnerLegAliases(innerRef, innerCorr)

	originalOuterCorr, outerCorr, originalOuterRoot, reboundOuterRoot, regularPreds, innerPlan, innerExpr, err := rebindExistentialCollisions(
		call, outerLayoutPlan, outerCorr, regularPreds, innerPlan, innerExpr,
	)
	if err != nil {
		call.Fail(err)
		return
	}

	outerLayout, physicalOuter, regularPreds, innerPlan, innerExpr, resultValue, outerLayoutDependent, err := normalizeExistentialProgramsForOuterLayout(
		outerLayoutPlan, outerCorr, regularPreds, innerPlan, innerExpr,
		originalOuterRoot, reboundOuterRoot, resultValue,
	)
	if err != nil {
		call.Fail(err)
		return
	}

	outerExpr, outerPlan, windowsHoisted, ok := hoistExistentialOuterOrdinalWindows(
		call, outerRef, outerExpr, outerPlan, outerCorr, innerLegs, regularPreds,
	)
	if !ok {
		return
	}

	// Try correlated-scan FlatMap: if a correlated predicate matches the
	// inner table's PK or index, push the correlation into a parameterized
	// inner scan (fast path). This is the pure-map FlatMap with the FOD
	// inner; see yieldExistsFlatMap. The fast path MUST use the SAME rebased
	// resultValue: it binds the inner under innerCorr, so a projected
	// ExistsValue's QOV(existential-quantifier) would otherwise stay unbound
	// and read FALSE for every matched row (the non-fast path's rebase is the
	// only thing that makes the projected boolean resolve).
	if innerIsExistential && len(regularPreds) > 0 && !hasBooleanExists && !sel.IsQuantifiersSwapped() {
		if r.tryExistsFlatMap(
			call, resultValue, outerPlan, innerPlan,
			originalOuterCorr, outerCorr, innerCorr,
			physicalOuter, outerLayout,
			exactOuterAuthority, outerLayoutDependent,
			outerExpr, innerExpr, hasExistsFilter, negated, regularPreds,
		) {
			return
		}
	}

	joinPreds, outerOnlyPreds, existentialResiduals, err := splitExistentialRegularPredicates(
		regularPreds, innerLegs,
	)
	if err != nil {
		call.Fail(err)
		return
	}

	if !verifyExistentialInnerLegCorrelations(
		joinPreds, outerCorr, windowsHoisted, innerLegs, outerLayoutPlan,
	) {
		return
	}

	r.assembleAndYieldExistentialFlatMap(
		call, quants, outerExpr, outerPlan, innerExpr, innerPlan,
		originalOuterCorr, outerCorr, innerCorr,
		innerIsExistential, hasExistsFilter, negated,
		exactOuterAuthority, outerLayoutDependent,
		resultValue, joinPreds, outerOnlyPreds, existentialResiduals,
	)
}

func prepareExistentialOuterLayout(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	quants []expressions.Quantifier,
	outerCorr, innerCorr values.CorrelationIdentifier,
	outerExpr expressions.RelationalExpression,
	outerPlan, innerPlan plans.RecordQueryPlan,
	regularPreds []predicates.QueryPredicate,
) (values.Value, plans.RecordQueryPlan, expressions.RelationalExpression, plans.RecordQueryPlan, bool, bool) {
	// Resolve the Select result onto the runtime source aliases before choosing
	// the outer layout authority. A projected retained source can be the only
	// consumer of a late-discovered window; omitting it here would let the helper
	// treat the stale outer member as sufficient and lose that object later.
	resultValue, err := remapExistentialResultValue(sel.GetResultValue(),
		quants[0].GetAlias(), outerCorr, quants[1].GetAlias(), innerCorr)
	if err != nil {
		call.Fail(err)
		return nil, nil, nil, nil, false, false
	}

	// The chosen outer FlatMap can predate its child winners. Rebuild one level
	// privately when those exact winners add a retained source this existential
	// reads; collision selection and predicate normalization must see the same
	// layout extraction will construct later. Only when the new retained source
	// is actually referenced do we execute the exact clone through a private
	// edge; unrelated outer alternatives stay live.
	outerLayoutPlan, exactOuterAuthority, err := selectedExistentialOuterLayoutAuthority(
		call, outerPlan, regularPreds, innerPlan, resultValue,
	)
	if err != nil {
		call.Fail(err)
		return nil, nil, nil, nil, false, false
	}
	if exactOuterAuthority {
		// The correlated program below is now normalized to this clone's exact
		// retained source. Execute that same clone through a private final edge;
		// allowing extraction to swap in another live-group member would separate
		// the operand proof from the object installed at runtime.
		outerExpr = outerLayoutPlan
		outerPlan = outerLayoutPlan
	}
	return resultValue, outerLayoutPlan, outerExpr, outerPlan, exactOuterAuthority, true
}

func prepareExistentialOuterAndInnerPlans(
	call *ExpressionRuleCall,
	quants []expressions.Quantifier,
	outerExpr expressions.RelationalExpression,
	innerRef *expressions.Reference,
) (expressions.RelationalExpression, plans.RecordQueryPlan, expressions.RelationalExpression, plans.RecordQueryPlan, bool) {
	outerPh, ok := outerExpr.(physicalPlanExpression)
	if !ok {
		return nil, nil, nil, nil, false
	}
	outerPlan := outerPh.GetRecordQueryPlan()
	if quants[0].Kind() == expressions.QuantifierExistential {
		outerQ := expressions.NamedPhysicalQuantifier(quants[0].GetAlias(), call.MemoizeFinalExpression(outerPlan))
		flowedType, err := outerQ.GetFlowedObjectType()
		if err != nil {
			call.Fail(err)
			return nil, nil, nil, nil, false
		}
		wrapped, err := plans.NewRecordQueryFirstOrDefaultPlanFromQuantifier(outerQ, values.NewNullValue(flowedType))
		if err != nil {
			call.Fail(err)
			return nil, nil, nil, nil, false
		}
		outerPlan, outerExpr = wrapped, wrapped
	} else if quants[0].IsNullOnEmpty() {
		// Java's planPartitionToPhysical: a null-on-empty leg flows one NULL row
		// when its input is empty.
		outerQ := expressions.NamedPhysicalQuantifier(quants[0].GetAlias(), call.MemoizeFinalExpression(outerPlan))
		flowedType, err := outerQ.GetFlowedObjectType()
		if err != nil {
			call.Fail(err)
			return nil, nil, nil, nil, false
		}
		wrapped, err := plans.NewRecordQueryDefaultOnEmptyPlanFromQuantifier(outerQ, values.NewNullValue(flowedType))
		if err != nil {
			call.Fail(err)
			return nil, nil, nil, nil, false
		}
		outerPlan, outerExpr = wrapped, wrapped
	}

	innerExpr, _ := getWinnerForOrdering(innerRef, properties.PreserveOrdering(), call.CostModel())
	if innerExpr == nil {
		return nil, nil, nil, nil, false
	}
	innerPh, ok := innerExpr.(physicalPlanExpression)
	if !ok {
		return nil, nil, nil, nil, false
	}
	return outerExpr, outerPlan, innerExpr, innerPh.GetRecordQueryPlan(), true
}

func partitionExistentialSelectPredicates(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	innerQAlias values.CorrelationIdentifier,
	innerIsExistential bool,
) (regularPreds []predicates.QueryPredicate, hasExistsFilter, negated, hasBooleanExists, ok bool) {
	// Separate predicates into EXISTS-related and non-EXISTS. A bare
	// EXISTS (no surrounding NOT) gives a positive existential filter; a
	// NOT-EXISTS wraps it in NotPredicate, which flips the residual
	// comparison polarity below.
	for _, p := range flattenAndPredicates(sel.GetPredicates()) {
		if alias, isEx := predicates.IsExistentialPredicate(p); isEx && innerIsExistential && alias == innerQAlias {
			hasExistsFilter = true
			continue
		}
		if alias, isNotEx := predicates.IsNotExistentialPredicate(p); isNotEx && innerIsExistential && alias == innerQAlias {
			hasExistsFilter = true
			negated = true
			continue
		}
		regularPreds = append(regularPreds, p)
	}
	// Preserve boolean existential consumers until placement is decided:
	// their FALSE branch exists only after FirstOrDefault supplies NULL.
	for i, p := range regularPreds {
		if predicates.ContainsExistentialPredicate(p) {
			hasBooleanExists = true
			continue
		}
		residual, err := predicates.ToResidualPredicate(p)
		if err != nil {
			call.Fail(err)
			return nil, false, false, false, false
		}
		regularPreds[i] = residual
	}
	// A single PVR range can hold an equality AND additional bounds. Expose
	// those conjuncts to the PK/index shortcut so it consumes only the equality
	// it proves, leaving the other bounds as residuals below FirstOrDefault.
	// Multiple ranges remain an OR; neither arm is an unconditional probe key.
	return predicates.FlattenConjunction(regularPreds), hasExistsFilter, negated, hasBooleanExists, true
}

func resolveExistentialCorrelations(
	quants []expressions.Quantifier,
	aliases []string,
) (outerCorr, innerCorr values.CorrelationIdentifier) {
	// Extract source aliases (parallel to quants) for datum qualification.
	var outerAlias, innerAlias string
	if len(aliases) >= 1 {
		outerAlias = aliases[0]
	}
	if len(aliases) >= 2 {
		innerAlias = aliases[1]
	}

	// Source aliases are optional display metadata. The quantifier aliases are
	// the binding authority when no source name was recorded; constructing a
	// named correlation from "" would make an otherwise valid projected EXISTS
	// fail before the FlatMap is built.
	outerCorr = correlationForSourceAlias(quants[0].GetAlias(), outerAlias)
	if referenceIsCorrelatedTo(quants[1].GetRangesOver(), quants[0].GetAlias()) {
		// The inner reads the outer by its quantifier; nothing rebases it.
		outerCorr = quants[0].GetAlias()
	}
	innerCorr = correlationForSourceAlias(quants[1].GetAlias(), innerAlias)
	return outerCorr, innerCorr
}

func hoistExistentialOuterOrdinalWindows(
	call *ExpressionRuleCall,
	outerRef *expressions.Reference,
	outerExpr expressions.RelationalExpression,
	outerPlan plans.RecordQueryPlan,
	outerCorr values.CorrelationIdentifier,
	innerLegs map[values.CorrelationIdentifier]struct{},
	regularPreds []predicates.QueryPredicate,
) (expressions.RelationalExpression, plans.RecordQueryPlan, bool, bool) {
	// HOIST the below-FOD window rebase ABOVE the fast path.
	// A fully-baked (AS+AT) seed's outer-leg refs must rebase to baked ofOrdinals
	// over the merged positional row BEFORE tryExistsFlatMap. An equality on the
	// element/ordinal can be swallowed by the fast path (a parameterized inner
	// scan) which RETURNS before the old below-FOD rebase ran — leaving a SIBLING
	// inner-residual's outer-table ref (`JU.K < MA.ID + 1000`) unrebased, evaluated
	// against the inner row → wrong rows. Rebase, ONCE, only the INNER-RESIDUAL
	// preds (predicateReferencesInnerLeg): those are evaluated BELOW the FOD against
	// the merged positional row. An OUTER-ONLY pred is evaluated in the outer-row
	// context, whose row lacks the merged row's higher slots — baking it there
	// reads a non-existent ordinal (a LEFT-box residual on the null-supplied leg).
	// Both the fast path and the below-FOD path then see correct refs; the below-FOD
	// window branch is a no-op (single rebase authority — no double-rebase).
	// CORRECT-or-LOUD: an unmappable ref declines the yield.
	// PROPERTY-DRIVEN outer selection: a below-FOD predicate that references a
	// BURIED leg of the outer box (an alias that is neither the outer binding,
	// an inner leg, nor a pre-evaluated scalar binding) can only be bound
	// through the positional-seed window rebase — the outer's result value must
	// BE the baked ordinal-seed RecordConstructor. That is a REQUIRED PROPERTY
	// of the outer child for this shape, exactly like a requested ordering: the
	// cost winner is only usable if it satisfies it. Equivalence-class members
	// share row SEMANTICS, not result-value STRUCTURE — a name-keyed merged
	// select and the gathered seed coexist as finals of the same group — so
	// when the cost winner lacks the seed shape, reselect the cheapest final
	// that HAS it rather than failing closed on an arbitrary tie-break. (Blind
	// winner consumption only ever worked because kind/noe-blind memo identity
	// used to dedup the non-seed twins away; RFC-186's refined identity keeps
	// them, making the tie-break — and this reselection — load-bearing.)
	// If NO final carries the seed shape, the fail-closed buried-ref guard
	// below still declines the yield.
	if w, _ := ordinalSeedLegWindowsOf(planResultValue(outerPlan)); w == nil {
		needBuried := false
		for _, p := range regularPreds {
			if predicates.ContainsExistentialPredicate(p) || !predicateReferencesInnerLeg(p, innerLegs) {
				continue
			}
			scalarAliases := scalarSubqueryAliasesOfPredicate(p)
			for a := range predicates.GetCorrelatedToOfPredicate(p) {
				if a == outerCorr {
					continue
				}
				if _, ok := innerLegs[a]; ok {
					continue
				}
				if _, ok := scalarAliases[a]; ok {
					continue
				}
				needBuried = true
			}
		}
		if needBuried {
			less := call.CostModel()
			var bestSeed physicalPlanExpression
			for _, fm := range outerRef.FinalMembers() {
				ph, isPh := fm.(physicalPlanExpression)
				if !isPh {
					continue
				}
				if fw, _ := ordinalSeedLegWindowsOf(planResultValue(ph.GetRecordQueryPlan())); fw == nil {
					continue
				}
				if bestSeed == nil || less(ph, bestSeed) {
					bestSeed = ph
				}
			}
			if bestSeed != nil {
				outerExpr = bestSeed
				outerPlan = bestSeed.GetRecordQueryPlan()
			}
		}
	}
	windows, mergedRowType := ordinalSeedLegWindowsOf(planResultValue(outerPlan))
	if windows == nil {
		return outerExpr, outerPlan, false, true
	}
	expectedOuterRoots := map[values.CorrelationIdentifier]struct{}{outerCorr: {}}
	for _, predicate := range regularPreds {
		if predicates.ContainsExistentialPredicate(predicate) || !predicateReferencesInnerLeg(predicate, innerLegs) {
			continue
		}
		scalarAliases := scalarSubqueryAliasesOfPredicate(predicate)
		for correlation := range predicates.GetCorrelatedToOfPredicate(predicate) {
			if _, isInner := innerLegs[correlation]; isInner {
				continue
			}
			if _, isScalar := scalarAliases[correlation]; isScalar {
				continue
			}
			expectedOuterRoots[correlation] = struct{}{}
		}
	}
	mergedQOV, err := values.NewQuantifiedObjectValue(outerCorr, mergedRowType)
	if err != nil {
		call.Fail(err)
		return nil, nil, false, false
	}
	for i, p := range regularPreds {
		if predicates.ContainsExistentialPredicate(p) || !predicateReferencesInnerLeg(p, innerLegs) {
			continue // not a child-row predicate
		}
		np, ok := rebaseOuterLegRefsOrdinal(p, windows, mergedQOV, expectedOuterRoots)
		if !ok {
			return nil, nil, false, false
		}
		regularPreds[i] = np
	}
	return outerExpr, outerPlan, true, true
}

func (r *ImplementNestedLoopJoinRule) assembleAndYieldExistentialFlatMap(
	call *ExpressionRuleCall,
	quants []expressions.Quantifier,
	outerExpr expressions.RelationalExpression,
	outerPlan plans.RecordQueryPlan,
	innerExpr expressions.RelationalExpression,
	innerPlan plans.RecordQueryPlan,
	originalOuterCorr, outerCorr, innerCorr values.CorrelationIdentifier,
	innerIsExistential, hasExistsFilter, negated bool,
	exactOuterAuthority, outerLayoutDependent bool,
	resultValue values.Value,
	joinPreds, outerOnlyPreds, existentialResiduals []predicates.QueryPredicate,
) {
	// This path deliberately asks the shared chain builder for FRESH
	// bookkeeping aliases. The FlatMap's executable bindings remain
	// outerCorr/innerCorr; fresh wrapper aliases prevent alias-aware memo
	// interning from collapsing the below-FOD and existential residual filters.
	innerQ := expressions.NamedPhysicalQuantifier(
		quants[1].GetAlias(), call.MemoizeExpression(innerExpr),
	)
	var err error
	if innerIsExistential {
		innerQ, err = buildExistsCompensationChain(
			call, innerQ, innerPlan, innerCorr, joinPreds,
			hasExistsFilter, negated, false,
		)
		if err != nil {
			call.Fail(err)
			return
		}
	} else {
		// An ordinary inner retains all its rows, including an empty result.
		innerQ = expressions.NamedPhysicalQuantifier(quants[1].GetAlias(), call.MemoizeFinalExpression(innerPlan))
		existentialResiduals = append(joinPreds, existentialResiduals...)
	}

	if len(existentialResiduals) > 0 {
		filter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(innerQ, existentialResiduals, innerCorr)
		if err != nil {
			call.Fail(err)
			return
		}
		innerQ = expressions.NewPhysicalQuantifier(call.MemoizeFinalExpression(filter))
	}

	// outerOnlyPreds deliberately keep the buried-leg references the
	// below-FOD rebase above rewrites: this filter runs ABOVE the FlatMap on
	// the outer's OWN row, where the merged-row producer doesn't alias-bind
	// (producesMergedRows suppresses the binding) and a buried QOV(D).ID
	// resolves through the row's QUALIFIED "D.ID" Datum key directly — the
	// masked-conjunct pin (`d.id = 3 AND NOT EXISTS …`) exercises exactly
	// this path. The below-FOD preds needed the rebase because THEIR row
	// context is the inner scan's frontier row, not the outer's.
	outerExpressionRef := call.MemoizeExpression(outerExpr)
	if exactOuterAuthority || outerLayoutDependent || outerCorr != originalOuterCorr {
		// The correlated programs below are rooted in this member's exact
		// retained-source layout. A later outer-group alternative must not replace
		// the member after collision selection or name normalization has frozen
		// those roots.
		outerExpressionRef = call.MemoizeFinalExpression(outerExpr)
	}
	outerQ := expressions.NamedPhysicalQuantifier(
		quants[0].GetAlias(), outerExpressionRef,
	)

	if len(outerOnlyPreds) > 0 {
		ofInnerQ := expressions.NamedPhysicalQuantifier(outerQ.GetAlias(),
			call.MemoizeFinalExpression(outerPlan))
		outerFilter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(ofInnerQ, outerOnlyPreds, outerCorr)
		if err != nil {
			call.Fail(err)
			return
		}
		outerQ = expressions.NewPhysicalQuantifier(
			call.MemoizeFinalExpression(outerFilter),
		)
	}

	// The pure-map existential FlatMap is its own cascades expression carrying
	// its outer/inner memo edges directly (RFC-184 W2, no physicalFlatMapWrapper).
	// The compensating operators (below-FOD filter, FirstOrDefault, residual
	// existential filter, outer-only filter) already advanced innerQ/outerQ in
	// lockstep with what executes, so the plan and its quantifiers no longer
	// diverge. The correlated inner is a frozen final singleton, so extraction
	// resolves it faithfully and the EXISTS correlation is preserved.
	flatMapPlan, err := plans.NewRecordQueryFlatMapPlanFromQuantifiersWithNullSupplying(
		outerQ, innerQ,
		outerCorr, innerCorr,
		resultValue, innerIsExistential,
		quants[0].IsNullOnEmpty(), false,
	)
	if err != nil {
		call.Fail(err)
		return
	}

	// The quantifiers range over the SAME compensated expressions the plan holds
	// — that is what the lockstep chains above buy, and it is what makes this
	// collapse safe. The rule builds three compensating operators (the below-FOD
	// join-pred filter, the above-FOD existential residual, and the outer-only
	// filter) and memoizes each, advancing outerQ/innerQ in lockstep, so the plan
	// pointer and the quantifiers can no longer name different expressions (the
	// 472 semantically-divergent edges that once forced the wrapper). Collapsing
	// the FlatMap onto its quantifiers therefore keeps the DefaultOnEmpty (outer-
	// join NULLs) and the residuals (correct rows) — the drop RFC-183 P5's
	// terminal step feared cannot happen once the edges coincide.
	//
	// rule_implement_simple_select.go:97-117 always had this shape.
	if exactOuterAuthority || outerLayoutDependent || outerCorr != originalOuterCorr {
		// The executable predicate is normalized against the preserve-order
		// winner's exact retained-source layout. An ordered alternative can expose
		// a different window set; keep the correct fallback plan and its enclosing
		// sort rather than pairing that predicate with unproven ownership.
		call.Yield(flatMapPlan)
	} else {
		r.yieldBinaryJoinWithOrderingVariants(call, flatMapPlan)
	}
}
