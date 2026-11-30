// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) translateFilter(tc translateCtx, f *logical.LogicalFilter) expressions.RelationalExpression {
	// Fold a WHERE-EXISTS whose post-pagination cardinality is known before any
	// routing. The front-end proves the inner either empty or non-empty (notably:
	// a non-grouped aggregate emits one row before LIMIT/OFFSET), so both EXISTS
	// and NOT EXISTS can be substituted with their exact boolean result. Running
	// here means the correlated-aggregate semi-join is never built, avoiding the
	// joined-outer correlation-placement hazard entirely.
	f = t.foldKnownExists(f)
	if t.declinesFilterShape(f) {
		return nil
	}
	// Correlated scalar predicates own a distinct two-level lowering: first
	// materialize the per-outer scalar (strict FirstOrDefault when required),
	// then evaluate WHERE above that LEFT-scalar box and strip the hidden slot.
	// Dispatch before every generic filter rewrite so no carrier clone can drop
	// the per-row plan or move the comparison below the cardinality barrier.
	if len(f.CorrelatedScalarSubqueries) > 0 {
		return t.translateFilterWithCorrelatedScalar(tc, f)
	}

	f = normalizeFilterJoinInput(f)
	enclosedGather := t.probeEnclosedGather(tc, f)
	existsEnclosedRotatable := t.probeExistsEnclosedRotatable(tc, f)
	f = t.rotateBuriedChainedFilter(tc, f)
	if sel, applies := t.translateFilterLateralLegs(tc, f); applies {
		return sel
	}

	f, pushedAllBuried := t.pushBuriedFilterPredicates(f, enclosedGather != nil, existsEnclosedRotatable)

	// Collect scalar subquery plans — they'll be planned independently
	// and pre-evaluated by the executor.
	for _, ssq := range f.ScalarSubqueries {
		t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{
			Alias: ssq.Alias,
			Plan:  ssq.Plan,
		})
	}

	// All conjuncts pushed below the join → lower the restructured join directly
	// rather than wrapping it in a no-op [0 preds] PredicatesFilter. (Scalar
	// subqueries were already collected above; ExistsSubqueries is empty here.)
	if pushedAllBuried {
		return t.translateOp(tc, f.Input)
	}

	if len(f.ExistsSubqueries) > 0 {
		if join, ok := f.Input.(*logical.LogicalJoin); ok {
			if expr, handled := t.translateFilterExistsOverJoin(tc, f, join, existsEnclosedRotatable); handled {
				return expr
			}
		}
	}

	// When the filter wraps an INNER join (FROM a, b WHERE ...), merge
	// the WHERE predicates into the SelectExpression so the NLJ rule
	// sees them as join predicates. For LEFT OUTER joins, the WHERE
	// must stay as a filter ABOVE the join — merging would turn WHERE
	// conditions into ON conditions, preventing NULL-padded rows from
	// being properly filtered.
	if join, ok := f.Input.(*logical.LogicalJoin); ok && f.Predicate != nil && len(f.ExistsSubqueries) == 0 && join.Kind != logical.JoinLeft && join.Kind != logical.JoinRight && join.Kind != logical.JoinFull {
		if expr, handled := t.mergeFilterIntoInnerJoin(tc, f, join, enclosedGather); handled {
			return expr
		}
	}

	innerRef := t.translateFilterInput(tc, f)
	if innerRef == nil {
		return nil
	}

	if len(f.ExistsSubqueries) > 0 {
		// resultOverride nil ⇒ WHERE-EXISTS: the SelectExpression returns the
		// bare outer row (a projection above handles the SELECT list). RFC-141
		// projected-EXISTS folds the projection's RecordConstructor in here as
		// the result value (see translateProjectOverExistsFilter).
		return t.buildExistentialSelect(tc, f, innerRef, nil)
	}

	pred := f.Predicate
	if u, ok := f.Input.(*logical.LogicalUnnest); ok && u.CorrelatedCollection != nil && pred != nil {
		// The semantic scope exposes the scalar element as a one-column local
		// virtual source, so E resolves as a source-relative baked E#0 leaf.
		// Explode itself flows the scalar QOV(E); collapse that wrapper exactly
		// as the lateral-join path does or every primitive predicate evaluates
		// through a field read on a scalar and filters all rows.
		pred = rewriteUnnestPredicate(pred, u)
	}
	var preds []predicates.QueryPredicate
	if pred != nil {
		preds = []predicates.QueryPredicate{pred}
	}
	return t.exactFilter(
		preds,
		t.namedQuantifier(sourceBinding(f.Input), innerRef),
	)
}

// declinesFilterShape reports whether the filter is a shape the translator
// declines (a typed error is recorded, or nil is the untranslatable signal).
func (t *cascadesTranslator) declinesFilterShape(f *logical.LogicalFilter) bool {
	// Every successfully substituted alias was removed from ExistsSubqueries.
	// Any KnownTruth that remains is an unsupported consumer/boolean shape (for
	// example a synthetic projected-EXISTS carrier).
	// Raw-semi-joining it would reintroduce the aggregate/pagination cardinality
	// bug, so decline typed-loud.
	if hasKnownExistsTruth(f.ExistsSubqueries) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a cardinality-known EXISTS in this boolean position is not yet supported"))
		return true
	}
	// Narrowed correct-or-loud decline: a SCALAR SUBQUERY in a filter over a chained
	// unnest (`FROM t, t.a AS x, x.b AS y WHERE t.id = (SELECT …)`) rides the wedgeGate
	// POSITIONAL bake (rebaseUnnestOuterLegPredicateOrdinal), NOT the per-conjunct
	// name-keyed rebase, and bakes the outer ref to ordinal -1 → a malformed plan. The
	// name-model residual answered it SILENT-WRONG ([] instead of Java's rows). Reject it
	// LOUDLY (0A000) rather than ship either the internal error or the silent-wrong rows.
	// Java answers this (reach gap, booked as its own slice: make the positional-bake path
	// carry the scalar-subquery predicate). TYPED detection (f.ScalarSubqueries), never a
	// text match. Every NON-subquery filter over a chained unnest ordinalizes correctly and
	// falls through here — the coarse "any filter suppresses" decline is retired.
	if len(f.ScalarSubqueries) > 0 && filterInputHasChainedUnnest(f.Input) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedOperation,
			"scalar subquery in a filter over a chained lateral unnest is not yet supported"))
		return true
	}
	if f.Predicate == nil && f.PredicateText != "" {
		return true
	}
	if f.Predicate != nil && predicateContainsUnsafeFunction(f.Predicate) {
		return true
	}
	return false
}

// normalizeFilterJoinInput rewrites a join input before any probe reads it.
func normalizeFilterJoinInput(f *logical.LogicalFilter) *logical.LogicalFilter {
	// A leading unnest over an ENCLOSING query's array takes its root form
	// first, exactly as translateJoin would commute it: left buried, the push
	// below would wrap it in a Filter that hides it from that commute.
	if join, isJ := f.Input.(*logical.LogicalJoin); isJ && f.Predicate != nil {
		if commuted := commuteLeadingEnclosingUnnest(join); commuted != nil {
			copied := *f
			copied.Input = commuted
			f = &copied
		}
	}
	// A link separated from its owner link joins it first (see
	// hoistInterleavedSpineLinks), before any probe below reads the input.
	if join, isJ := f.Input.(*logical.LogicalJoin); isJ && f.Predicate != nil {
		if hoisted, ok := hoistInterleavedSpineLinks(join); ok {
			copied := *f
			copied.Input = hoisted
			f = &copied
		}
	}
	return f
}

// When the input is an ENCLOSED-unnest cluster the
// gathered path will take (`FROM A, A.arr AS x, B WHERE …`), the push must
// STAND DOWN — its restructured tree (a Filter wrapping the unnest join)
// un-gathers the cluster, and a spanning conjunct (`x > B.c`, never
// pushable) would then land raw on the residual NLJ where the element is
// unbound → silent 0 rows. With the push skipped, the WHOLE conjunct set
// reaches the gathered merge arm below, which rewrites element refs and
// bakes leg refs uniformly (the root form's exact treatment — pushBuried
// already skips the root form for the same reason). The probe TRANSLATES
// the rotated cluster; the built select is returned as an enclosedGatherProbe
// (nil when the gather declined) that mergeFilterIntoInnerJoin hands to the
// dispatch below, which uses it instead of translating the cluster twice.
// Fail-open: a declined gather keeps today's push semantics.
//
// The `!tc.inInnerCluster` read is caller-contextual (merge-leg vs fresh-root, not
// subtree-derivable); its decouple to a downward enclosure parameter is booked in
// TODO.md. translateProjectOverExistsFilter documents why retiring that producer
// (`=false`) hands an enclosed derived body this gathered path correct-direction.
func (t *cascadesTranslator) probeEnclosedGather(tc translateCtx, f *logical.LogicalFilter) *enclosedGatherProbe {
	var enclosedGather *enclosedGatherProbe
	if f.Predicate != nil && len(f.ExistsSubqueries) == 0 && !tc.inInnerCluster && !tc.unnestUnderExistential {
		if join, isJ := f.Input.(*logical.LogicalJoin); isJ {
			if rebuilt, ru, et, rpos, rok := t.rotateEnclosedUnnest(join); rok {
				if sel := t.translateGatheredUnnestCluster(
					tc,
					rebuilt, ru, unnestSourceCorrelation(ru), et, rpos,
				).expr; sel != nil {
					enclosedGather = &enclosedGatherProbe{join: join, sel: sel}
				}
			}
		}
	}
	return enclosedGather
}

// The ENCLOSED-MIDDLE unnest under EXISTS (`FROM A, A.arr AS x,
// B WHERE [x > c AND] EXISTS (…)`). The rotation dispatch below routes this
// to translateUnnestExistsFilter, which FOLDS the non-EXISTS conjuncts into
// the gathered unnest select itself (splitNonExistsPredicates) — so, exactly
// like the non-EXISTS enclosed-gather probe above, pushBuriedUnnestPredicate
// Down must STAND DOWN: its restructured tree wraps the unnest join in a
// Filter, which hides the buried unnest from rotateEnclosedUnnest's walker and
// strands the cluster on the name-model path. Detection is metadata-only
// (rotateEnclosedUnnest is pure); the same guard as the enclosed-gather probe keeps a
// nested/enclosed EXISTS-unnest on the name-model path (correct-or-loud).
func (t *cascadesTranslator) probeExistsEnclosedRotatable(tc translateCtx, f *logical.LogicalFilter) bool {
	existsEnclosedRotatable := false
	if f.Predicate != nil && len(f.ExistsSubqueries) > 0 && !tc.inInnerCluster && !tc.unnestUnderExistential {
		if join, isJ := f.Input.(*logical.LogicalJoin); isJ && join.Kind == logical.JoinInner {
			if _, _, _, _, rok := t.rotateEnclosedUnnest(join); rok {
				existsEnclosedRotatable = true
			}
		}
	}
	return existsEnclosedRotatable
}

// A BURIED CHAINED spine behind trailing plain legs (`FROM t,
// t.arr AS x, x.sub AS y, z WHERE …`) rotates to the box-bottom chained
// form BEFORE the buried-predicate push — the push would filter-wrap the
// spine inside the trailing join and hide it (the rotation peel stops at a
// Filter), stranding the cluster on the name-model residual. With the
// rotation the top link is the rightmost source, so the buried push stands
// down (rightIsUnnest) and the chained WHERE arm below owns the whole
// predicate: pure-outer conjuncts ride the lazy ⊆-outerLegs path (SARG),
// straddles bake positionally over the chained merged row
// (rebaseChainedOuterLegPredicate) — the exact treatment the box-bottom
// chained certificates pin. Same enclosure stance as the single-link
// gather probe above.
func (t *cascadesTranslator) rotateBuriedChainedFilter(tc translateCtx, f *logical.LogicalFilter) *logical.LogicalFilter {
	if f.Predicate != nil && len(f.ExistsSubqueries) == 0 && !tc.inInnerCluster && !tc.unnestUnderExistential {
		if join, isJ := f.Input.(*logical.LogicalJoin); isJ {
			if rotated, rok := t.rotateBuriedChainedSpine(tc, join); rok {
				f = &logical.LogicalFilter{
					Input:                      rotated,
					Predicate:                  f.Predicate,
					PredicateText:              f.PredicateText,
					ExistsSubqueries:           f.ExistsSubqueries,
					ScalarSubqueries:           f.ScalarSubqueries,
					CorrelatedScalarSubqueries: f.CorrelatedScalarSubqueries,
				}
			}
		}
	}
	return f
}

// Lateral legs over a spine tip take the WHERE into their one select.
func (t *cascadesTranslator) translateFilterLateralLegs(tc translateCtx, f *logical.LogicalFilter) (expressions.RelationalExpression, bool) {
	if f.Predicate != nil && len(f.ExistsSubqueries) == 0 && len(f.ScalarSubqueries) == 0 &&
		len(f.CorrelatedScalarSubqueries) == 0 && !tc.inInnerCluster && !tc.unnestUnderExistential {
		if join, isJ := f.Input.(*logical.LogicalJoin); isJ {
			if sel, applies := t.translateLateralLegsOverSpine(tc, join, f.Predicate); applies {
				return sel, true
			}
		}
	}
	return nil, false
}

// BURIED lateral-unnest element/ordinal WHERE (P1): push the
// unnest-element conjuncts of a non-rightmost unnest (`FROM T1, T1.arr AS V, U
// WHERE V > 0`) DOWN to a filter wrapping the inner join where the unnest IS the
// rightmost source, so the proven direct-unnest WHERE path folds them into the
// inner Explode (Java's `EXPLODE … | FILTER …`) instead of leaving them on the
// outer NestedLoopJoin (where the element reference evaluates NULL and drops
// every row). A no-op for non-buried / pure-cross-leg shapes. The restructured
// filter's residual conjuncts (cross-leg / outer-table predicates) flow through
// the normal path below. RFC-142.
//
// This runs BEFORE the EXISTS dispatch: when a buried-unnest
// element/ordinal filter is combined with EXISTS (`… WHERE V > 1 AND EXISTS
// (…)`), the EXISTS early-return below would otherwise route the WHOLE filter
// through translateJoinWithExists, appending `V > 1` to the outer NLJ where
// QOV(V) is unbound → every matching row silently dropped. pushBuriedUnnest
// PredicateDown pushes only the buried-unnest NON-EXISTS conjuncts into the inner
// Explode and preserves the EXISTS subqueries + existential markers in the
// residual outer filter, so the EXISTS dispatch then handles only the remaining
// existential + outer conjuncts. RFC-142.
func (t *cascadesTranslator) pushBuriedFilterPredicates(f *logical.LogicalFilter, enclosedGathered, existsEnclosedRotatable bool) (*logical.LogicalFilter, bool) {
	pushedAllBuried := false
	if f.Predicate != nil && !enclosedGathered && !existsEnclosedRotatable {
		pushed := pushBuriedUnnestPredicateDown(f)
		if pushed != f && pushed.Predicate == nil && len(pushed.ExistsSubqueries) == 0 {
			// Every conjunct was pushed below the join (the buried-unnest
			// all-element WHERE, no EXISTS) — the residual filter is empty.
			pushedAllBuried = true
		}
		f = pushed
	}
	return f, pushedAllBuried
}

// EXISTS subqueries: when the filter carries existential subquery
// plans, build a SelectExpression with ForEach + Existential
// quantifiers. The ExistentialValuePredicate in the predicate tree references
// the existential alias; the planner's ImplementSimpleSelectRule
// handles the existential quantifier via FirstOrDefaultPlan.
// RFC-141: the existential quantifier attaches whenever the filter
// carries existential subqueries — including a PROJECTED EXISTS with no
// WHERE (f.Predicate == nil). For a projected-only EXISTS the existential
// boolean is computed by the projection's ExistsValue, so no existential
// WHERE filter is generated; the quantifier still must attach so the
// FlatMap (FirstOrDefault inner) is built.
//
// translateFilterExistsOverJoin dispatches a filter carrying EXISTS subqueries
// over a join; handled is false when the join falls through to the generic arm.
func (t *cascadesTranslator) translateFilterExistsOverJoin(tc translateCtx, f *logical.LogicalFilter, join *logical.LogicalJoin, existsEnclosedRotatable bool) (expressions.RelationalExpression, bool) {
	// When the filter's input is a join, flatten into a single
	// SelectExpression with ForEach(left), ForEach(right), and
	// Existential(exists_scan). This avoids nesting one
	// SelectExpression (the join) inside another (the EXISTS filter),
	// which causes the Cascades planner to diverge. The NLJ rule
	// handles the 2+1 quantifier shape directly.
	//
	// EXCEPTION — a lateral array UNNEST right child (`FROM t, t.arr AS v
	// WHERE EXISTS (…)`): the flatten path would feed the CORRELATED Explode
	// into the existential peel's binary NLJ, which materializes its
	// inner ONCE against an unbound context — the correlated Explode yields no
	// rows and the query returns empty. The unnest MUST stay its own
	// FlatMap-over-Explode (translateUnnestJoin) as the existential's OUTER.
	// translateUnnestExistsFilter builds that nested shape (and folds any
	// WHERE-on-the-unnest-column into the inner Explode). RFC-142 (P2b).
	if u, isUnnest := join.Right.(*logical.LogicalUnnest); isUnnest {
		return t.translateUnnestExistsFilter(tc, f, join, u), true
	}
	// The ENCLOSED-MIDDLE unnest under EXISTS
	// (`FROM A, A.arr AS x, B WHERE [x > c AND] EXISTS (…)`). Here the
	// unnest is a BURIED leg (`join.Right` is the trailing plain leg B, not
	// the unnest), so the root-form dispatch above misses it and the join
	// would fall to translateJoinWithExists, which translates the buried
	// unnest ENCLOSED → the name-model binary seed (the outer row read by
	// NAME). Rotate the cluster to the root form (Join(Join(plain legs),
	// Unnest)) the non-EXISTS path already gathers through
	// (translateEnclosedUnnestGather), then route it to the SAME
	// existential composition the unnest-LAST shape uses — where the (A,B)
	// INNER outer gathers via E-1a, the seed ordinalizes, and any non-EXISTS
	// element conjunct folds into the gathered select. The rotation runs on
	// the ORIGINAL filter (existsEnclosedRotatable stood the buried-predicate
	// push down above, so f still carries the whole WHERE for the fold). It
	// is inner-join-equivalent (comma legs) and fires ONLY for a genuine
	// buried unnest, so a plain `FROM A, B WHERE EXISTS` still falls through
	// to translateJoinWithExists unchanged.
	if existsEnclosedRotatable {
		if rebuilt, ru, _, _, rok := t.rotateEnclosedUnnest(join); rok {
			return t.translateUnnestExistsFilter(tc, f, rebuilt, ru), true
		}
	}
	// The join+EXISTS FLATTEN is INNER-only: it merges the WHERE's
	// non-EXISTS conjuncts into the select's predicate list, which
	// the existential implementation feeds to the NLJ as JOIN
	// predicates — for an OUTER join that turns a preserved-side
	// WHERE conjunct into ON semantics (the failing row NULL-PADS
	// instead of dropping: `dept d LEFT JOIN emp e ... WHERE d.id=3
	// AND NOT EXISTS(...)` returned every dept — a pre-existing
	// silent-wrong, reproducible on master too). OUTER
	// kinds fall through to the generic arm below: the join
	// translates as its own (enclosed) select with proper
	// WHERE-above-LEFT placement and the existential select wraps
	// it — post-rewriting the box dissolves and merges back into
	// the 2+1 shape with the predicates at their correct levels.
	if join.Kind == logical.JoinInner {
		return t.translateJoinWithExists(tc, join, f), true
	}
	return nil, false
}

// mergeFilterIntoInnerJoin merges the WHERE of a filter over a non-outer join
// into the join's select; handled is false when the join did not translate to
// a select, leaving the generic path to run.
func (t *cascadesTranslator) mergeFilterIntoInnerJoin(tc translateCtx, f *logical.LogicalFilter, join *logical.LogicalJoin, enclosedGather *enclosedGatherProbe) (expressions.RelationalExpression, bool) {
	// A NON-EXISTS direct unnest whose outer is a multi-alias box: classify a
	// WHERE conjunct referencing a box leg BEFORE translating the unnest —
	// the verdict is metadata-only (classifyBoxLegConjunct), so a decline is
	// never poisoned by translation side state. BAKEABLE conjuncts ride the
	// gathered ordinal path (the gather records its legTypes; the merge below
	// bakes over the record); UNBAKEABLE ones (subquery-carrying, foreign
	// correlation, unresolvable ref) keep the name-model plan, where the
	// conjunct resolves via qualified keys. The EXISTS path
	// (translateUnnestExistsFilter) always sets Unbakeable this slice.
	// The verdict rides the join translation's context only, so no sibling
	// translation observes it.
	joinTc := tc
	if bu, isUnnest := join.Right.(*logical.LogicalUnnest); isUnnest {
		verdict, declined := t.declinesUnnestBoxLegWhere(tc, f, join, bu)
		if declined {
			return nil, true
		}
		joinTc = tc.withUnnestBoxLegConjunct(verdict)
	}
	joined := t.translateJoinGather(joinTc, join, enclosedGather)
	joinExpr := joined.expr
	if joinExpr == nil {
		return nil, true
	}
	if sel, ok := joinExpr.(*expressions.SelectExpression); ok {
		return t.mergeWhereIntoJoinSelect(tc, f, join, sel, enclosedGather != nil, joined.boxLegTypes), true
	}
	return nil, false
}

// declinesUnnestBoxLegWhere classifies a WHERE conjunct on a box leg before the
// unnest translates, and reports whether the filter is loudly rejected; the
// verdict is what the unnest's translation sees.
func (t *cascadesTranslator) declinesUnnestBoxLegWhere(tc translateCtx, f *logical.LogicalFilter, join *logical.LogicalJoin, bu *logical.LogicalUnnest) (boxConjVerdict, bool) {
	// A WHERE conjunct on a join-leg column of a LEFT/RIGHT
	// OUTER box at the BOTTOM of a CHAINED lateral-unnest spine is the
	// un-ordinalizable straddle — LOUD-REJECT (correct-or-loud). The conjunct
	// is NULL-SUPPLIED WHERE-above-OUTER: it must evaluate on the box's
	// OUTPUT row (dropping null-padded rows), and neither representation
	// serves it — the chained merged-corr rebase bakes onto mergedCorr
	// (which COLLIDES with the first link's own inner Explode quantifier, so
	// a pushed-down ofOrdinal binds to the ELEMENT row, an ordinal-(-1)
	// strand), a box-quantifier bake lets PushFilterBelowJoinRule sink it
	// below the nested outer null-extension into the null-supplying scan
	// (LEFT→INNER, silent wrong rows), and the name-model residual strands
	// at physicalization. The check is metadata-only, so it runs BEFORE the
	// join translates: the doomed translation must not run at all (its
	// fallback would fire the name-model result-value producers for
	// a plan that is discarded). Row-answering chained shapes (element rows,
	// leg projections, element/AT WHERE, deeper links) carry no box-leg
	// conjunct and never trip this. Ordinalizing the straddle is a
	// booked reach extension (TODO.md).
	if isSpineLink(join.Left, bu) {
		if boxJoin := chainedSpineBottomOuterBox(join.Left); boxJoin != nil &&
			nonExistsConjunctRefsOuterLeg(f.Predicate, outerBoundAliases(boxJoin)) {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"WHERE on a join-leg column of an OUTER JOIN under a chained lateral unnest is not supported"))
			return boxConjNone, true
		}
	}
	verdict := boxConjNone
	if nonExistsConjunctRefsOuterLeg(f.Predicate, outerBoundAliases(join.Left)) {
		if bj, isBoxJoin := join.Left.(*logical.LogicalJoin); isBoxJoin && bj.Kind != logical.JoinInner {
			verdict = t.classifyBoxLegConjunct(tc.withUnnestBoxLegConjunct(boxConjNone), bj, bu, f.Predicate)
		} else {
			verdict = boxConjUnbakeable
		}
	}
	return verdict, false
}

// mergeWhereIntoJoinSelect merges the filter predicate into the translated join select.
func (t *cascadesTranslator) mergeWhereIntoJoinSelect(tc translateCtx, f *logical.LogicalFilter, join *logical.LogicalJoin, sel *expressions.SelectExpression, enclosedGathered bool, boxLegTypes map[string]bakeLegType) expressions.RelationalExpression {
	pred := f.Predicate
	if _, rootUnnest := join.Right.(*logical.LogicalUnnest); !rootUnnest && enclosedGathered {
		if merged, done := t.mergeEnclosedGatheredWhere(tc, join, sel, pred); done {
			return merged
		}
	}
	if u, ok := join.Right.(*logical.LogicalUnnest); ok {
		var result expressions.RelationalExpression
		var done bool
		pred, result, done = t.rewriteUnnestWhereForMerge(tc, join, sel, u, pred, boxLegTypes)
		if done {
			return result
		}
	}
	toMerge := []predicates.QueryPredicate{pred}
	// WHERE conjuncts merged into a GATED join's
	// select are join predicates too — bake their direct leg
	// references exactly like the ON predicates at the seed (contract
	// ruling #2: eager (leg, ordinal), one baking rule for every
	// predicate the ordinal select carries).
	if d, gok := t.wedgeGate[join]; gok && d.Gated {
		// legTypes MUST pair aliases with types per GATHERED leg
		// (gatedJoinLegTypes) — pairing sourceAlias(join.Left) with
		// ordinalLegType(join.Left) breaks on a nested-binary cluster:
		// the alias recurses to the buried rightmost table while the
		// type is the whole subtree's concat, baking concat-relative
		// ordinals onto single-table quantifiers.
		toMerge = bakeGatedJoinPredicates(toMerge, t.gatedJoinLegTypes(tc, join))
	}
	merged := append(sel.GetPredicates(), toMerge...)
	return t.exactSelectWithJoinType(
		sel.GetResultValue(),
		sel.GetQuantifiers(),
		merged,
		sel.GetSourceAliases(),
		sel.GetJoinType(),
	)
}

// The ENCLOSED gathered form (`FROM A, A.arr
// AS x, B WHERE …` — translateJoin above returned the flat
// gathered select via rotation). Same WHERE treatment as the
// root-form gathered arm below: rewrite element/ordinal refs to
// what the Explode flows, bake leg refs through the rotated plain
// cluster's own leg types. The signature check (>2 quantifiers,
// SOME quantifier binds the unnest correlation — the Explode sits
// at its FROM position, mid-list for the enclosed form) keeps
// declined residual translations on the name-model path below.
func (t *cascadesTranslator) mergeEnclosedGatheredWhere(tc translateCtx, join *logical.LogicalJoin, sel *expressions.SelectExpression, pred predicates.QueryPredicate) (expressions.RelationalExpression, bool) {
	if rebuilt, ru, _, _, rok := t.rotateEnclosedUnnest(join); rok {
		quants := sel.GetQuantifiers()
		bindsUnnest := false
		for _, q := range quants {
			if q.GetAlias() == unnestSourceCorrelation(ru) {
				bindsUnnest = true
				break
			}
		}
		if len(quants) > 2 && bindsUnnest {
			toMerge := []predicates.QueryPredicate{rewriteUnnestPredicate(pred, ru)}
			if lj, isLJ := rebuilt.Left.(*logical.LogicalJoin); isLJ {
				toMerge = bakeGatedJoinPredicates(toMerge, t.gatedJoinLegTypes(tc, lj))
			}
			return t.exactSelectWithJoinType(
				sel.GetResultValue(),
				sel.GetQuantifiers(),
				append(sel.GetPredicates(), toMerge...),
				sel.GetSourceAliases(),
				sel.GetJoinType(),
			), true
		}
	}
	return nil, false
}

// A WHERE predicate over a lateral array unnest references the
// unnest's AS/AT columns by their user aliases (qualified by the
// unnest correlation). The inner Explode does NOT flow a row keyed by
// those aliases, so rewrite the references to what it actually flows:
//   - WITH ORDINALITY: a 2-field record keyed `_0`/`_1` → VAL becomes
//     ordinal-0, AT becomes ordinal-1 over the unnest QOV.
//   - NON-ORDINAL: a BARE SCALAR element → the AS reference collapses
//     to the whole QOV(unnestCorr) (the scalar itself); a FieldValue
//     over the scalar would read a named subfield of a scalar and
//     evaluate NULL, filtering every element out (the P1a bug).
//
// The NLJ rule then pushes the rewritten predicate into the inner
// Explode filter (Java's `EXPLODE … | FILTER …`). RFC-142.
//
// A WHERE that also references an OUTER-LEG column needs a second
// rebase when the unnest follows ≥2 prior sources (`FROM A, B, A.arr
// AS X WHERE X = A.c`). rewriteUnnestPredicate touches only the X/AT
// references; `A.c` stays `FieldValue{c, QOV(A)}`. But the unnest
// FlatMap binds the merged outer row under sourceAlias(j.Left) (the
// RIGHTMOST leg B), so QOV(A) is UNBOUND inside the inner Explode's
// PredicatesFilter → `X = NULL` drops every matching element. The
// merged row carries the qualified `A.c` key (the executor's mergeRows,
// now the sole authority), so rebase any outer-leg reference (any
// outerBoundAliases(j.Left) leg, e.g. A) to that key off the merged
// QOV — the SAME outer-leg-to-merged rebase the EXISTS path
// (rebaseUnnestOuterLegPredicate) and the real-JOIN+EXISTS path
// (rebaseOuterLegRefsToMerged) perform. A single outer scan
// (`FROM t, t.arr`) flows under segment-0's own alias, so its leg is
// the merged corr itself and the rebase is a no-op. RFC-142.
func (t *cascadesTranslator) rewriteUnnestWhereForMerge(tc translateCtx, join *logical.LogicalJoin, sel *expressions.SelectExpression, u *logical.LogicalUnnest, pred predicates.QueryPredicate, boxLegTypes map[string]bakeLegType) (predicates.QueryPredicate, expressions.RelationalExpression, bool) {
	pred = rewriteUnnestPredicate(pred, u)
	// The GATHERED BOX-outer seed (exactly 2 quantifiers —
	// the $BOX leg + the Explode, indistinguishable by count from the
	// binary name-model select). The gather RETURNED its legTypes; the
	// conjunct bakes over that EXACT map (the seed⟺merge one-authority
	// law) so every box-leg reference lands on its buried window —
	// ofOrdinal(QOV($BOX), leafOffset+idx), WHERE-above-LEFT semantics
	// for both legs. The record's presence IS the discriminator (a
	// reachability fact, not a re-derivation argument).
	if boxLegTypes != nil {
		return pred, t.mergeRecordedBoxLegWhere(sel, pred, boxLegTypes), true
	}
	if len(sel.GetQuantifiers()) > 2 {
		return pred, t.mergeGatheredFlatUnnestWhere(tc, join, sel, pred), true
	}
	mergedCorr := values.NamedCorrelationIdentifier(sourceBinding(join.Left))
	outerLegs := unnestOuterLegAliases(join.Left, mergedCorr)
	if isSpineLink(join.Left, u) {
		// (The box-leg-WHERE-over-a-chained-OUTER-box straddle never reaches
		// this rebase: the check above loud-rejects it BEFORE the join
		// translates — see the hoisted check at the top of this merge arm —
		// so the doomed translation never runs its name-model fallback.)
		baked, ok := t.chainedSpineConjunct(tc, join, sel, pred)
		if !ok {
			return pred, nil, true
		}
		pred = baked
	} else {
		mergedType, _ := sel.GetResultValue().Type().(*values.RecordType)
		var rebased bool
		pred, rebased = rebaseUnnestOuterLegPredicate(pred, outerLegs, mergedCorr, mergedType, values.UnnestLegMintSiteNonChainedMerge)
		if !rebased {
			return pred, nil, true
		}
	}
	return pred, nil, false
}

func (t *cascadesTranslator) mergeRecordedBoxLegWhere(sel *expressions.SelectExpression, pred predicates.QueryPredicate, recorded map[string]bakeLegType) expressions.RelationalExpression {
	// The record arrives by value from the gather that built sel, never
	// through the translator: a shared subtree (a CTE body referenced
	// twice) retranslates this SAME node, and a later translation whose
	// gather DECLINED (e.g. enclosed) must not see a record from an
	// earlier one — the positional bake would land on a name-model select.
	toMerge := bakeGatedJoinPredicates([]predicates.QueryPredicate{pred}, recorded)
	// Defensive net: the pre-translation verdict guaranteed
	// bakeability, so no unbaked buried-leg reference may survive.
	// A survivor would strand as a lazy name read over the
	// positional row (silent NULL) — loud internal error instead.
	for _, mp := range toMerge {
		if predicateRefsBuriedLeg(mp, recorded) {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeInternalError,
				"box-leg conjunct reference survived the merge bake unbaked (verdict/bake drift)"))
			return nil
		}
	}
	return t.exactSelectWithJoinType(
		sel.GetResultValue(),
		sel.GetQuantifiers(),
		append(sel.GetPredicates(), toMerge...),
		sel.GetSourceAliases(),
		sel.GetJoinType(),
	)
}

func (t *cascadesTranslator) mergeGatheredFlatUnnestWhere(tc translateCtx, join *logical.LogicalJoin, sel *expressions.SelectExpression, pred predicates.QueryPredicate) expressions.RelationalExpression {
	// The GATHERED flat unnest select — the cluster
	// legs are the select's OWN quantifiers, so an outer-leg
	// reference (`FieldValue(QOV(MA), c)`) is a GENUINE leg ref;
	// there is no merged row to rebase onto (the rebase would
	// point refs at a key the flat select never flows). Bake
	// cross-leg conjuncts through the cluster's own spine
	// instead, exactly as a gated join's WHERE merge does.
	//
	// (An earlier spanning fail-open here is gone — it guarded a
	// phantom bug: non-discriminating seed data misread a
	// correct all-rows result as a dropped predicate. Spanning
	// conjuncts classify, rewrite (bare QOVs are translated),
	// and filter correctly through the gathered path.)
	toMerge := []predicates.QueryPredicate{pred}
	if lj, isLJ := join.Left.(*logical.LogicalJoin); isLJ {
		toMerge = bakeGatedJoinPredicates(toMerge, t.gatedJoinLegTypes(tc, lj))
	}
	return t.exactSelectWithJoinType(
		sel.GetResultValue(),
		sel.GetQuantifiers(),
		append(sel.GetPredicates(), toMerge...),
		sel.GetSourceAliases(),
		sel.GetJoinType(),
	)
}

// translateFilterInput translates the filter's input, lifting the name-model
// enclosure for a WHERE-EXISTS filter only for the duration of that translation.
func (t *cascadesTranslator) translateFilterInput(tc translateCtx, f *logical.LogicalFilter) *expressions.Reference {
	// When this filter carries EXISTS subqueries, its select
	// gains existential quantifiers (buildExistentialSelect below) — a
	// name-model parent the outer ForEach leg merges into (post-flattening
	// arity ≥ 3 counting the existential). A join inside the leg (derived
	// table over a join) must therefore gate name-model: mark it enclosed.
	//
	// THE ENCLOSURE LIFT: a gate-eligible OUTER box (a single-source LEFT/RIGHT
	// box that gates fresh — see boxGatesFresh) is NOT enclosed, so it gates
	// ORDINAL and implementExistentialSelect's below-FOD ordinal rebase fires.
	// Everything else keeps the name-model enclosure — a buried/clustered/FULL
	// box, a non-join input. The decision routes through the ONE gate authority
	// (existsOuterGatesFresh → ordinalWedgeGateDecide).
	prevEnclosure := tc.inInnerCluster
	if len(f.ExistsSubqueries) > 0 {
		// Lift the enclosure ONLY when not ALREADY enclosed: if this
		// WHERE-EXISTS filter is itself a leg of a larger name-model merge
		// (prevEnclosure true — a transparent join / derived body that will
		// flatten-merge the box), the parent name-models the box regardless, so
		// letting the child gate ordinal here seeds a positional row the merge
		// then mis-binds. existsOuterGatesFresh probes with a FRESH position, so
		// it cannot see the enclosing context on its own — prevEnclosure carries
		// it. When already enclosed, stay enclosed.
		tc = tc.withInnerCluster(prevEnclosure || !t.existsOuterGatesFresh(tc, f.Input))
	}
	return t.translateRef(tc, f.Input)
}
