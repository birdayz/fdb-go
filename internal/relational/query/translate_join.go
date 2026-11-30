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
	"fdb.dev/internal/unicode15"
)

// commuteLeadingEnclosingUnnest rebuilds an INNER join spine whose first FROM
// item is a standalone unnest over an ENCLOSING query's array (`EXISTS (SELECT
// v FROM w.arr AS v, h WHERE …)` over an outer w; LogicalUnnest.EnclosingOwner)
// with that unnest as the root's right-hand lateral source: Join(rest, unnest),
// every ON conjunct of the spine on the root. Java makes the item one more
// ForEach quantifier of the block's select either way
// (generateCorrelatedFieldAccess), and the root form is the one
// translateUnnestJoin and the enclosed gather already lower (`FROM h, w.arr AS
// v`). The commute moves the unnest in the LOGICAL spine only; it is sound for
// inner joins because execution order is decided by correlation, not by that
// order. The collection reads no source of this FROM, and a later leg that
// reads the element is correlated to the unnest's binding, so the planner
// makes it the inner of a FlatMap over the Explode: `EXISTS (SELECT 1 FROM
// w.arr AS v, (SELECT h.id FROM h WHERE h.f + 3 = v) AS d)` plans
// FlatMap(outer=Explode, inner=d) and answers Java's rows (measured,
// conformance/ws_f_table_qualifier_conformance_test.go). Every leg keeps its
// binding, which is what every reference resolves through. nil when the spine
// is not that shape.
func commuteLeadingEnclosingUnnest(j *logical.LogicalJoin) *logical.LogicalJoin {
	if j.Kind != logical.JoinInner {
		return nil
	}
	var spine []*logical.LogicalJoin
	var leaf logical.LogicalOperator = j
	for {
		nj, isJoin := leaf.(*logical.LogicalJoin)
		if !isJoin {
			break
		}
		if nj.Kind != logical.JoinInner {
			return nil
		}
		if _, rightUnnest := nj.Right.(*logical.LogicalUnnest); rightUnnest {
			return nil // a lateral link above the leaf: the chained/gathered paths own it
		}
		if _, structured := nj.OnPredicate.(predicates.QueryPredicate); !structured && (nj.OnPredicate != nil || nj.OnText != "") {
			return nil // an ON with no structured predicate cannot ride the root
		}
		spine = append(spine, nj)
		leaf = nj.Left
	}
	u, isUnnest := leaf.(*logical.LogicalUnnest)
	if !isUnnest || !u.EnclosingOwner || u.CorrelatedCollection == nil {
		return nil
	}
	// spine is root-first; the bottom join's right is the first other source.
	var rest logical.LogicalOperator
	var ons []predicates.QueryPredicate
	for i := len(spine) - 1; i >= 0; i-- {
		nj := spine[i]
		if rest == nil {
			rest = nj.Right
		} else {
			rest = logical.NewJoin(rest, nj.Right, logical.JoinInner, "")
		}
		if qp, isQP := nj.OnPredicate.(predicates.QueryPredicate); isQP && qp != nil {
			ons = append(ons, qp)
		}
	}
	var on predicates.QueryPredicate
	switch len(ons) {
	case 0:
	case 1:
		on = ons[0]
	default:
		on = predicates.NewAnd(ons...)
	}
	return logical.NewJoinWithPredicate(rest, u, logical.JoinInner, on)
}

func (t *cascadesTranslator) translateJoin(tc translateCtx, j *logical.LogicalJoin) expressions.RelationalExpression {
	return t.translateJoinGather(tc, j, nil).expr
}

// translateJoinGather is translateJoin that also returns the box legTypes of a
// gathered unnest the join itself lowered (for the WHERE merge that bakes
// against them), and that takes the enclosed-gather probe built for j.
func (t *cascadesTranslator) translateJoinGather(tc translateCtx, j *logical.LogicalJoin, probe *enclosedGatherProbe) unnestGather {
	if redirected, handled := t.translateJoinRedirect(tc, j, probe); handled {
		return redirected
	}
	return unnestGather{expr: t.translateJoinBinary(tc, j)}
}

func (t *cascadesTranslator) translateJoinBinary(tc translateCtx, j *logical.LogicalJoin) expressions.RelationalExpression {
	left := j.Left
	right := j.Right
	kind := j.Kind
	if kind == logical.JoinRight {
		left, right = right, left
		kind = logical.JoinLeft
	}

	// Decide (and record) the ordinal-wedge gate for this
	// seed BEFORE leg translation mutates the enclosure flag. Consumed
	// below: a gated join seeds the ORDINAL result value + baked
	// predicates instead of the name-model anchored RC.
	gateDecision := t.ordinalWedgeGate(tc, j)

	// A GATED INNER root with NESTED inner joins translates FLAT
	// — one select over ALL the cluster's direct-nesting legs (Java flattens
	// inner joins at translation, QueryVisitor.java:429-434; nested binaries
	// are never seeded). Derived/filter boundaries stay legs and compose via
	// SelectMergeRule during rewriting. The 2-leg case (no nesting) and the
	// gated FULL box keep the binary flow below unchanged.
	if gateDecision.Gated && kind == logical.JoinInner {
		if legs := t.gatherInnerClusterLegs(j); len(legs) > 2 {
			return t.translateGatheredInnerCluster(tc, j, legs, nil)
		}
	}

	// Leg enclosure: an INNER (incl. cross) join's legs are part of THIS
	// cluster — a nested join there merges into a ≥3-way select and must stay
	// name-model. A LEFT-outer box's PRESERVED (left) leg is ALSO enclosed:
	// RewriteOuterJoinRule dissolves the box into an INNER + null-on-empty
	// select during REWRITING, and SelectMergeRule then flattens the
	// preserved child into it (the RFC-153 joined-preserved machinery — the
	// W3b flip's drift assert caught a gated preserved-leg join being merged
	// exactly there). The NULL-SUPPLYING (right) leg becomes the
	// null-on-empty subselect — never a merge target — and FULL-outer boxes
	// are never rewritten: those legs root fresh clusters. Restored before
	// the OnExists subplan loop: existential subplans are never merged into
	// this select, so they root fresh clusters too.
	leftRef, rightRef, ok := t.translateJoinLegRefs(tc, left, right, kind, gateDecision.Gated)
	if !ok {
		return nil
	}
	leftAlias, rightAlias, ok := t.joinLegAliases(left, right, gateDecision)
	if !ok {
		return nil
	}

	// Use named quantifiers so aliases match the predicate QOV
	// correlations created by the SQL resolver.
	leftQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(leftAlias), leftRef,
	)
	rightQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(rightAlias), rightRef,
	)

	var preds []predicates.QueryPredicate
	if j.OnPredicate != nil {
		if qp, ok := j.OnPredicate.(predicates.QueryPredicate); ok {
			preds = []predicates.QueryPredicate{qp}
		}
	}

	var joinType expressions.JoinType
	switch kind {
	case logical.JoinLeft:
		joinType = expressions.JoinLeftOuter
	case logical.JoinFull:
		// FULL OUTER is symmetric — no operand swap (the JoinRight swap
		// above does not fire for JoinFull). The materialized NLJ keeps
		// the original left/right column layout.
		joinType = expressions.JoinFullOuter
	default:
		joinType = expressions.JoinInner
	}

	resultValue, preds, ok := t.joinSeedResultValue(tc, j, gateDecision, preds)
	if !ok {
		return nil
	}

	quantifiers := []expressions.Quantifier{leftQ, rightQ}
	sourceAliases := []string{leftAlias, rightAlias}

	return t.exactSelectWithJoinType(
		resultValue,
		quantifiers,
		preds,
		sourceAliases,
		joinType,
	)
}

// translateJoinRedirect applies the dispatches that re-route a join to another
// lowering before the binary join flow; handled is false when none applies.
func (t *cascadesTranslator) translateJoinRedirect(tc translateCtx, j *logical.LogicalJoin, probe *enclosedGatherProbe) (unnestGather, bool) {
	// An inner join's ON-clause EXISTS is a WHERE-EXISTS and the builder folds
	// it into the block's filter before the plan leaves it
	// (embedded/on_exists_fold.go); a join still carrying one is a builder
	// invariant broken, refused here rather than planned without its
	// quantifier.
	if len(j.OnExistsSubqueries) > 0 {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"a JOIN ON clause EXISTS reached the translator unfolded (%d subqueries); the builder folds it into the WHERE",
			len(j.OnExistsSubqueries)))
		return unnestGather{}, true
	}
	// For RIGHT JOIN, swap branches and treat as LEFT JOIN. The NLJ
	// executor iterates the "outer" (left) and for each unmatched row
	// emits NULLs for the inner (right) columns. Swapping makes the
	// originally-right table the outer, which is exactly RIGHT JOIN
	// semantics. This matches the standard approach — Java's Cascades
	// doesn't distinguish RIGHT from LEFT either; the planner
	// normalises RIGHT → LEFT with swapped children.
	if hoisted, ok := hoistInterleavedSpineLinks(j); ok {
		return unnestGather{expr: t.translateJoin(tc, hoisted)}, true
	}
	if !tc.inInnerCluster && !tc.unnestUnderExistential {
		if sel, applies := t.translateLateralLegsOverSpine(tc, j, nil); applies {
			return unnestGather{expr: sel}, true
		}
	}
	// Lateral array UNNEST (`FROM t, t.arr AS x [AT ord]`): the right child is
	// a LogicalUnnest. Lower it to a correlated FlatMap-over-Explode rather
	// than a generic join (RFC-142).
	if u, ok := j.Right.(*logical.LogicalUnnest); ok {
		return t.translateUnnestJoin(tc, j, u), true
	}
	if rotated := commuteLeadingEnclosingUnnest(j); rotated != nil {
		return unnestGather{expr: t.translateJoin(tc, rotated)}, true
	}

	// The ENCLOSED unnest class (`FROM A, A.arr AS x, B`
	// — an unnest join buried as a leg of this inner cluster) gathers into
	// the same flat (N+1)-quantifier select via rotation. Fail-open: nil
	// falls through to the paths below, which translate the buried unnest
	// ENCLOSED (the name-model residual) with the faithful diagnostics.
	if sel := t.translateEnclosedUnnestGather(tc, j, probe); sel != nil {
		return unnestGather{expr: sel}, true
	}

	// The BURIED CHAINED spine (`FROM t, t.arr AS x, x.sub AS y,
	// z` — a chained spine behind trailing plain legs) rotates to the
	// box-bottom chained form and re-dispatches, so the whole cluster takes
	// the chained ordinal seed instead of name-modeling the trailing join
	// around a buried spine leg. Same enclosure stance as the single-link
	// gather above; fail-open (an inadmissible rotated spine keeps the
	// original tree and the paths below).
	if !tc.inInnerCluster && !tc.unnestUnderExistential {
		if rotated, ok := t.rotateBuriedChainedSpine(tc, j); ok {
			return unnestGather{expr: t.translateJoin(tc, rotated)}, true
		}
	}
	return unnestGather{}, false
}

// translateJoinLegRefs translates the two legs of a binary join with the
// enclosure flag the gate decision calls for, restoring it before returning.
func (t *cascadesTranslator) translateJoinLegRefs(tc translateCtx, left, right logical.LogicalOperator, kind logical.JoinKind, gated bool) (*expressions.Reference, *expressions.Reference, bool) {
	// Legs of a GATED parent translate FRESH (their own inner
	// joins gate independently; SelectMergeRule composes ordinal RVs -- see
	// translateGatheredInnerCluster). Enclosure poisoning survives only for
	// NAME-MODEL parents (a non-gated inner cluster, a LEFT box preserved
	// leg -- the RFC-153 dissolve/flatten machinery stays name-model).
	legTc := tc.withInnerCluster(!gated && (kind == logical.JoinInner || kind == logical.JoinLeft))
	leftRef := t.translateRef(legTc, left)
	if leftRef == nil {
		return nil, nil, false
	}
	if kind == logical.JoinLeft {
		// Null-supplying leg: fresh cluster (see above).
		legTc = legTc.withInnerCluster(false)
	}
	rightRef := t.translateRef(legTc, right)
	if rightRef == nil {
		return nil, nil, false
	}
	return leftRef, rightRef, true
}

// joinLegAliases picks the quantifier aliases of a binary join's legs, declining
// a minted-binding leg the name-model arm cannot carry.
func (t *cascadesTranslator) joinLegAliases(left, right logical.LogicalOperator, gateDecision wedgeGateDecision) (string, string, bool) {
	leftAlias := sourceAlias(left)
	rightAlias := sourceAlias(right)
	// A GATED binary join's quantifiers and
	// row namespaces carry the BINDING correlation (== the alias for every
	// non-duplicate leg; the parser-minted id for a later duplicate) —
	// matching the ordinal seed RC's QOVs, the bake maps and the executor's
	// span windows, and matching what the resolver emits for a reference
	// bound to a duplicate leg. The NAME-MODEL arm keeps the DISPLAY alias:
	// its anchored RC and merged-row keys are alias-qualified, and swapping
	// namespaces there would nil every qualified read (the still-poisoned
	// dup classes stay correct-or-loud via per-attribute 42702 + the gate).
	if gateDecision.Gated {
		leftAlias = legBinding(left)
		rightAlias = legBinding(right)
	} else if leg := mintedBindingLeg(left, right); leg != "" {
		// A minted-binding leg reached the NAME-MODEL arm (the gate narrowed
		// off — nesting, arity, poison): its display-keyed anchored RC and
		// merged rows cannot carry the binding, so the resolver's
		// binding-qualified reads would serve silent NULLs. Decline LOUDLY
		// (correct-or-loud; the ordinal seed is the only representation for
		// duplicate legs — the differential carve-out class).
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"leg %s is bound under a minted correlation (a duplicate FROM alias or a lateral binding) that only the ordinal seed carries; the name-model join cannot serve it (%s)",
			leg, gateDecision.Reason))
		return "", "", false
	}
	return leftAlias, rightAlias, true
}

// joinSeedResultValue builds the join's result value (and bakes preds) from the
// ordinal seed; ok is false when the join did not ordinalize.
func (t *cascadesTranslator) joinSeedResultValue(
	tc translateCtx,
	j *logical.LogicalJoin,
	gateDecision wedgeGateDecision,
	preds []predicates.QueryPredicate,
) (values.Value, []predicates.QueryPredicate, bool) {
	// The result value (which drives `SELECT *` column order) follows the
	// ORIGINAL SQL FROM declaration order — j.Left then j.Right — NOT the
	// execution swap a RIGHT JOIN applies (swapping to drive the originally-right
	// table as the NLJ outer). Java's RIGHT JOIN normalizes to LEFT with swapped
	// children too, but its `SELECT *` still lists the columns in declaration
	// order; building the anchored RC from (left,right) post-swap would emit the
	// right table's columns first (dept.*, emp.* for `emp RIGHT JOIN dept`), a
	// column-order divergence. The quantifiers stay in execution (swapped) order;
	// the RC keys columns by alias, so leg ORDER only affects `SELECT *` layout.
	rvLeft, rvRight := j.Left, j.Right
	var resultValue values.Value
	if gateDecision.Gated {
		// The ordinal wedge seed: baked ofOrdinalNumber
		// concatenation of the two legs + eager (leg, ordinal) predicate
		// baking.
		// rvLeft/rvRight are DECLARATION order — only the
		// null-supplying ROLE keys on the original kind; a RIGHT join's null
		// side is its LEFT operand.
		var legTypes map[string]bakeLegType
		resultValue, legTypes = t.buildOrdinalJoinResultValue(tc, []clusterLeg{
			clusterLegOf(rvLeft, j.Kind == logical.JoinRight || j.Kind == logical.JoinFull),
			clusterLegOf(rvRight, j.Kind == logical.JoinLeft || j.Kind == logical.JoinFull),
		})
		preds = bakeGatedJoinPredicates(preds, legTypes)
	}
	if resultValue == nil {
		// UNGATED, or a gated leg's columns are not derivable (the catalog-free
		// nil-md path). The name-model anchored seed has been deleted (a
		// full-suite producer census fired zero, so no production shape
		// reaches here); an ungated join is untranslatable — LOUD, with the
		// gate's own Reason naming the cause, never silent wrong rows.
		if t.translateErr == nil {
			reason := gateDecision.Reason
			if reason == "" {
				reason = "a leg's columns are not derivable"
			}
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"join did not ordinalize (%s)", reason))
		}
		return nil, nil, false
	}
	return resultValue, preds, true
}

// flattenLegIsOneQuantifier reports whether an existential flatten's leg is
// ONE quantifier of the flat select whatever the gate's cluster arity counts
// through it: a scan, or a non-recursive derived table. The gate walks through
// a derived carrier and counts its body's legs, so `FROM (SELECT … FROM w, g)
// AS a, h AS d WHERE EXISTS (…)` reads as arity 3; but a derived table is one
// quantifier over its own block (Java's visitSubqueryTableItem), the flatten
// builds it as one leg typed by what ordinalLegType derives for it (a
// projection-less join body's own row; a projected, star-unnest or
// column-list body's boundary columns), and SelectMergeRule does not dissolve
// the body into the flat select — a projected body is no Select, and a
// projection-less join body would re-tile the row
// (expressions.LegTableConflictsWith) — so the two-leg seed is the row the plan
// flows. The flatten's legs then translate fresh, and the body's own join
// gates on its own arity. Measured in the join spec for each body kind.
func flattenLegIsOneQuantifier(op logical.LogicalOperator) bool {
	switch o := op.(type) {
	case *logical.LogicalScan:
		return true
	case *logical.LogicalCTE:
		return !o.Recursive()
	}
	return false
}

// translateJoinWithExists builds a flat SelectExpression from a LogicalJoin
// + LogicalFilter that carries EXISTS subqueries. Instead of nesting one
// SelectExpression (the join) inside another (the EXISTS filter), this
// method produces a single SelectExpression with ForEach(left),
// ForEach(right), and Existential quantifiers. The combined predicate
// covers both the join ON and the filter WHERE. PartitionSelectRule peels
// the existential off this 2+1 pattern (RFC-235).
func (t *cascadesTranslator) translateJoinWithExists(
	tc translateCtx,
	j *logical.LogicalJoin,
	f *logical.LogicalFilter,
) expressions.RelationalExpression {
	// The flatten is INNER-only BY CONTRACT: the dispatch in translateFilter
	// routes every OUTER kind to the generic arm (merging a preserved-side
	// WHERE conjunct into the flat select would turn it into ON semantics —
	// null-padding rows that must drop). A non-INNER join here is a caller
	// bug; decline rather than silently mistranslate it to INNER.
	if j.Kind != logical.JoinInner {
		return nil
	}
	left := j.Left
	right := j.Right

	// Collect scalar subquery plans from the filter.
	for _, ssq := range f.ScalarSubqueries {
		t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{
			Alias: ssq.Alias,
			Plan:  ssq.Plan,
		})
	}

	gatedFlatten, gateDecision := t.existsFlattenGate(tc, j, f, left, right)

	leftRef, rightRef, ok := t.translateExistsFlattenLegRefs(tc, left, right, gatedFlatten)
	if !ok {
		return nil
	}

	leftAlias, rightAlias, ok := t.existsFlattenAliases(left, right, gatedFlatten, gateDecision)
	if !ok {
		return nil
	}

	leftQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(leftAlias), leftRef,
	)
	rightQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(rightAlias), rightRef,
	)
	quantifiers := []expressions.Quantifier{leftQ, rightQ}

	// Combine join ON predicates + filter WHERE predicates.
	var allPreds []predicates.QueryPredicate
	if j.OnPredicate != nil {
		if qp, ok := j.OnPredicate.(predicates.QueryPredicate); ok {
			allPreds = append(allPreds, qp)
		}
	}
	if f.Predicate != nil {
		if and, ok := f.Predicate.(*predicates.AndPredicate); ok {
			allPreds = append(allPreds, and.SubPredicates...)
		} else {
			allPreds = append(allPreds, f.Predicate)
		}
	}

	quantifiers, sourceAliases, ok := t.existsFlattenExistentials(tc, f, quantifiers, leftAlias, rightAlias)
	if !ok {
		return nil
	}

	resultValue, allPreds, ok := t.existsFlattenResultValue(tc, j, gatedFlatten, gateDecision, allPreds)
	if !ok {
		return nil
	}
	return t.exactSelectWithJoinType(
		resultValue,
		quantifiers,
		allPreds,
		sourceAliases,
		expressions.JoinInner,
	)
}

// existsFlattenGate decides (and records) whether the existential flatten takes
// the ordinal seed, narrowing the shared wedge-gate decision.
func (t *cascadesTranslator) existsFlattenGate(
	tc translateCtx,
	j *logical.LogicalJoin,
	f *logical.LogicalFilter,
	left, right logical.LogicalOperator,
) (bool, wedgeGateDecision) {
	// The flatten consults the wedge
	// gate (ONE authority — ordinalWedgeGate) and,
	// when the join gates, seeds the baked ordinal RC below instead of the
	// anchored one. Decided BEFORE leg translation mutates the enclosure flag
	// (the translateJoin convention). Two flatten-specific narrowings on top
	// of the shared decision:
	//   - Arity EXACTLY 2: this arm builds exactly two ForEach legs, and
	//     buildOrdinalJoinResultValue types them as single-source legs — a
	//     nested-cluster leg would seed a 2-leg concat whose windows
	//     disagree with the arity SelectMergeRule's flattening produces.
	//     The DECLINE is the safety mechanism itself. The N-way flatten
	//     rides the gathered-cluster machinery instead. The one exception
	//     is a gate arity counted THROUGH a leg that is nonetheless one
	//     quantifier of the flat select (flattenLegIsOneQuantifier: a scan
	//     or a derived table, whose body the merge does not dissolve), where
	//     the two-leg seed is the row the plan flows.
	//   - No existential-alias collisions: an EXISTS alias colliding with a
	//     leg alias (or another EXISTS alias) makes the flat select's
	//     correlations indistinguishable — fail toward the name model, the
	//     gate's unclassifiable direction.
	gateDecision := t.ordinalWedgeGateDecide(tc, j)
	gatedFlatten := gateDecision.Gated
	if gatedFlatten && gateDecision.Arity != 2 && !(flattenLegIsOneQuantifier(left) && flattenLegIsOneQuantifier(right)) {
		gatedFlatten = false
		gateDecision = wedgeGateDecision{
			Arity:  gateDecision.Arity,
			Reason: "existential flatten builds exactly two ForEach legs (nested-cluster leg would drift the seed against post-flattening arity)",
		}
	}
	if gatedFlatten {
		// Key the collision namespace on the BINDING correlations — the names
		// the gated quantifiers actually carry (a later duplicate leg is
		// Q$DUPn, its display alias shared): an existential alias must not
		// collide with either.
		seen := map[string]struct{}{
			unicode15.ToUpperString(sourceBinding(left)):  {},
			unicode15.ToUpperString(sourceBinding(right)): {},
		}
		for _, esq := range f.ExistsSubqueries {
			key := unicode15.ToUpperString(esq.Alias.Name())
			if _, dup := seen[key]; dup {
				gatedFlatten = false
				gateDecision = wedgeGateDecision{
					Arity:  gateDecision.Arity,
					Reason: "existential alias collides with a leg alias (indistinguishable correlations)",
				}
				break
			}
			seen[key] = struct{}{}
		}
	}
	// Record the NARROWED decision — the map is the one truth downstream
	// consumers (the WHERE-conjunct baking arm, the ENCLOSURE LIFT above)
	// read, and a Gated record over an ANCHORED seed would misroute
	// them. The record always matches the seed actually built below.
	if t.wedgeGate == nil {
		t.wedgeGate = make(map[*logical.LogicalJoin]wedgeGateDecision)
	}
	t.wedgeGate[j] = gateDecision
	return gatedFlatten, gateDecision
}

// translateExistsFlattenLegRefs translates the two ForEach legs of the existential
// flatten, restoring the enclosure flag before returning.
func (t *cascadesTranslator) translateExistsFlattenLegRefs(tc translateCtx, left, right logical.LogicalOperator, gatedFlatten bool) (*expressions.Reference, *expressions.Reference, bool) {
	// Flatten join + EXISTS into a single SelectExpression
	// with ForEach(left), ForEach(right), and Existential quantifiers.
	// A NON-gated flat select is a
	// name-model merge-absorbing parent, so its ForEach legs are ENCLOSED — a
	// nested join there must not gate ordinal. Legs of a GATED flatten
	// translate FRESH (the translateJoin gated-parent convention: their own
	// inner joins gate independently).
	legTc := tc.withInnerCluster(!gatedFlatten)
	leftRef := t.translateRef(legTc, left)
	if leftRef == nil {
		return nil, nil, false
	}
	rightRef := t.translateRef(legTc, right)
	if rightRef == nil {
		return nil, nil, false
	}
	return leftRef, rightRef, true
}

// existsFlattenAliases picks the quantifier aliases of the existential flatten's
// legs, declining a minted-binding leg the name-model arm cannot carry.
func (t *cascadesTranslator) existsFlattenAliases(left, right logical.LogicalOperator, gatedFlatten bool, gateDecision wedgeGateDecision) (string, string, bool) {
	leftAlias := sourceAlias(left)
	rightAlias := sourceAlias(right)
	// A GATED flatten's quantifiers and source
	// aliases carry the BINDING correlation (== the alias for every
	// non-duplicate leg; the parser-minted id for a later duplicate) —
	// matching the ordinal seed RC's QOVs and the executor's span windows,
	// exactly as translateJoin's gated binary arm. Without this the dup
	// flatten seeded [A, Q$DUP1] while naming BOTH quantifiers [A, A]; the
	// step-1 NLJ then adapted the second leg's row against the first leg's
	// type and died loudly in the leg adapter. The NAME-MODEL arm keeps the
	// DISPLAY aliases (its anchored RC and merged-row keys are
	// alias-qualified).
	if gatedFlatten {
		leftAlias = legBinding(left)
		rightAlias = legBinding(right)
	} else if leg := mintedBindingLeg(left, right); leg != "" {
		// A minted-binding leg while the flatten narrowed off the gate
		// (arity ≠ 2, existential-alias collision): the name-model flat
		// select keys legs by display alias and would serve silent NULLs
		// for the binding's columns. Decline LOUDLY (correct-or-loud) —
		// "fail toward the name model" is not a safe direction for a
		// duplicate-alias query.
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"leg %s is bound under a minted correlation (a duplicate FROM alias or a lateral binding) that only the gated existential flatten carries; narrowed to the name model (%s)",
			leg, gateDecision.Reason))
		return "", "", false
	}
	return leftAlias, rightAlias, true
}

// existsFlattenExistentials appends the filter's EXISTS subqueries as existential
// quantifiers and returns the flat select's source aliases.
func (t *cascadesTranslator) existsFlattenExistentials(
	tc translateCtx,
	f *logical.LogicalFilter,
	quantifiers []expressions.Quantifier,
	leftAlias, rightAlias string,
) ([]expressions.Quantifier, []string, bool) {
	// Add EXISTS subqueries as existential quantifiers. A minted-binding
	// (duplicate-alias) gated flatten with a LEG-INDEPENDENT EXISTS does not
	// decline here — the executor's identity-FlatMap pass-through
	// propagates the gated outer's own positional row (keyed on the outer's
	// ordinal seed via downstreamLegWindows, not the exists inner's probe), so
	// the minted-dup upper (QOV(Q$DUPn)) resolves positionally instead of serving
	// NULLs off a name Datum that never had the binding-keyed column.
	// Every existential of the block is on the filter: an inner join's
	// ON-clause EXISTS was folded into the WHERE by the builder
	// (embedded/on_exists_fold.go), so a Select owning a marker always owns
	// its quantifier; CheckBuriedExistentialPredicate refuses a dangling one
	// (DanglingExistentialPredicateError) should a marker ever arrive alone.
	sourceAliases := []string{leftAlias, rightAlias}
	for _, esq := range f.ExistsSubqueries {
		subRef := t.existsInputRef(tc, esq)
		if subRef == nil {
			return nil, nil, false
		}
		existQ := expressions.NamedExistentialQuantifier(esq.Alias, subRef)
		quantifiers = append(quantifiers, existQ)
		sourceAliases = append(sourceAliases, esq.Alias.Name())
	}
	return quantifiers, sourceAliases, true
}

// existsFlattenResultValue builds the flatten's result value (and bakes allPreds)
// from the ordinal seed; ok is false when the flatten did not ordinalize.
func (t *cascadesTranslator) existsFlattenResultValue(
	tc translateCtx,
	j *logical.LogicalJoin,
	gatedFlatten bool,
	gateDecision wedgeGateDecision,
	allPreds []predicates.QueryPredicate,
) (values.Value, []predicates.QueryPredicate, bool) {
	// The RV uses DECLARATION order (Java assembles the
	// result value in source order regardless of join type).
	//
	// A GATED flatten seeds the baked
	// ordinal RC over its two ForEach legs — existential quantifiers
	// contribute NO columns (Java's model: existentials carry no output) —
	// and bakes the COMBINED predicate list (join ON + WHERE conjuncts + the
	// EXISTS correlation predicates). The baked correlation predicates
	// flow into the existential FlatMap's inner plan as FrontierPinned
	// references over the merged outer, where the outer binder binds the
	// outer positionally and the ordinal existential rebase handles the
	// merged references.
	var resultValue values.Value
	if gatedFlatten {
		var legTypes map[string]bakeLegType
		// The null-supplying side is the JOIN KIND's, exactly as the plain
		// gated binary arm derives it. Seeding both legs as preserved dropped
		// the outer-join null-extension from this shape alone: the seed's leg
		// QOV then flowed a NON-nullable record, and the physical join —
		// which computes its null-supplying aliases from the same join kind —
		// refused its own output layout ("null-supplying source Q must be
		// nullable"). A projected EXISTS over a LEFT JOIN could not plan at
		// all, which is a query Java answers.
		resultValue, legTypes = t.buildOrdinalJoinResultValue(tc, []clusterLeg{
			clusterLegOf(j.Left, j.Kind == logical.JoinRight || j.Kind == logical.JoinFull),
			clusterLegOf(j.Right, j.Kind == logical.JoinLeft || j.Kind == logical.JoinFull),
		})
		allPreds = bakeGatedJoinPredicates(allPreds, legTypes)
	}
	if resultValue == nil {
		// UNGATED, or a gated leg's columns are not derivable (the catalog-free
		// nil-md path). The name-model anchored seed has been deleted; mirrors
		// translateJoin — a nil result value must not flow into the
		// SelectExpression (it would nil-deref downstream, e.g.
		// GetCorrelatedToOfValue), so the shape is untranslatable — LOUD, with
		// the gate's own Reason naming the cause.
		if t.translateErr == nil {
			reason := gateDecision.Reason
			if reason == "" {
				reason = "a leg's columns are not derivable"
			}
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"existential join flatten did not ordinalize (%s)", reason))
		}
		return nil, nil, false
	}
	return resultValue, allPreds, true
}
