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
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ImplementNestedLoopJoinRule implements a SelectExpression with
// exactly 2 quantifiers (a binary join) as a physical nested-loop join
// plan. The left (first) quantifier becomes the outer and the right
// (second) becomes the inner.
//
//	Select(predicates, [Q_left, Q_right])
//	  → NestedLoopJoin(outer=physical(Q_left), inner=physical(Q_right), predicates)
//
// This is the simplest and most general join implementation — it works
// for all join shapes without requiring sorted input or hash tables.
// Cost model: O(N_outer × N_inner) with predicate filtering.
//
// Mirrors Java's `ImplementNestedLoopJoinRule`.
type ImplementNestedLoopJoinRule struct {
	matcher matching.BindingMatcher
}

func NewImplementNestedLoopJoinRule() *ImplementNestedLoopJoinRule {
	return &ImplementNestedLoopJoinRule{
		matcher: NewExpressionMatcher[*expressions.SelectExpression]("select_for_nlj").WithRootPredicate(
			func(sel *expressions.SelectExpression) bool { return len(sel.GetQuantifiers()) == 2 },
		),
	}
}

func (r *ImplementNestedLoopJoinRule) Matcher() matching.BindingMatcher { return r.matcher }

// hasStrictSingleQuantifier reports whether an expression owns a semantic
// at-most-one-row edge. Rewrites that do not explicitly preserve and implement
// this carrier must treat it as a barrier; otherwise an ordinary ForEach rebuild
// can silently turn a scalar cardinality violation into fan-out.
func hasStrictSingleQuantifier(quantifiers []expressions.Quantifier) bool {
	for _, q := range quantifiers {
		if q.IsStrictSingle() {
			return true
		}
	}
	return false
}

// ConstraintDependencies is Java's ImmutableSet.of(REQUESTED_ORDERING).
func (r *ImplementNestedLoopJoinRule) ConstraintDependencies() []any {
	return []any{RequestedOrderingConstraintKey}
}

type nljBinaryLegs struct {
	leftRef   *expressions.Reference
	rightRef  *expressions.Reference
	leftExpr  expressions.RelationalExpression
	rightExpr expressions.RelationalExpression
	leftPlan  plans.RecordQueryPlan
	rightPlan plans.RecordQueryPlan
	leftCorr  values.CorrelationIdentifier
	rightCorr values.CorrelationIdentifier
	joinType  plans.JoinType
}

func (r *ImplementNestedLoopJoinRule) OnMatch(call *ExpressionRuleCall) {
	sel := matching.Get[*expressions.SelectExpression](call.Bindings, r.matcher)
	quants := sel.GetQuantifiers()

	// Stage 1: StrictSingle guard, binary check, and existential dispatch.
	if hasStrictSingleQuantifier(quants) && !isSupportedStrictSingleShape(quants, sel.GetJoinType()) {
		return
	}
	// Every select this rule implements is BINARY, matching Java, whose matcher is
	// `exactlyInAnyOrder(outerQuantifierMatcher, innerQuantifierMatcher)`
	// (ImplementNestedLoopJoinRule.java:98). An N-ary select — including
	// [ForEach, ForEach, Existential] — is decomposed by PartitionSelectRule
	// before it ever reaches here.
	//
	// A three-quantifier arm used to live at this spot, implementing that shape
	// directly as a two-level NLJ→FlatMap over a merged outer row. It existed
	// because PartitionSelectRule could not decompose the shape, and it could not
	// because Java's Case-1 existential peel produced a plan that returned zero
	// rows in Go — the peeled lower's EXISTS predicate reached a PredicatesFilter
	// in its structural form. With the residual conversion in place the peel works
	// and the arm is gone, and with it the merged outer row that had no ordinal
	// layout and the runtime alias namespace the executor kept to address it
	// (RFC-235).
	if len(quants) != 2 {
		return
	}
	if quants[0].Kind() == expressions.QuantifierExistential || quants[1].Kind() == expressions.QuantifierExistential {
		r.dispatchExistentialOnMatch(call, sel, quants)
		return
	}

	// Stage 2: Resolve physical leg plans, correlations, and join type.
	legs, ok := resolveBinaryJoinLegs(call, sel, quants)
	if !ok {
		return
	}

	// FULL OUTER JOIN is implemented exclusively by the materialized
	// nested-loop cursor, which tracks global inner-match state to drive
	// the drain phase (emit inner rows that matched no outer row). The
	// correlated FlatMap path re-scans the inner per outer row and
	// structurally cannot observe which inner rows matched nothing, so it
	// is not a valid FULL implementation — yielding it would be silently
	// wrong, not merely suboptimal. A single explicit guard here is
	// cleaner than threading `joinType != JoinFullOuter` through both
	// correlated-FlatMap branches below (and makes the `canSwap` swap-logic
	// unreachable for FULL — FULL is symmetric but we keep the original
	// left/right column layout).
	if legs.joinType == plans.JoinFullOuter {
		// Correlated FULL OUTER (inner ranges over the outer's alias) is
		// not standard SQL and cannot be materialized independently of the
		// outer; produce no plan rather than a wrong one.
		if referenceIsCorrelatedTo(legs.leftRef, quants[1].GetAlias()) ||
			referenceIsCorrelatedTo(legs.rightRef, quants[0].GetAlias()) {
			return
		}
		yieldMaterializedNLJ(call, sel, legs)
		return
	}

	// Correlated INNER/LEFT joins are implemented as a FlatMap (O(N×logM) via
	// the inner's correlated PK/index probes) by the leftDepsRight/rightDepsLeft
	// branches below; uncorrelated joins fall through to the materialized NLJ.
	// This is the SINGLE data-access-driven join path, matching Java (which has
	// no hand-rolled shortcut): PartitionBinary/PartitionSelectRule absorb the
	// join predicates into correlated sub-Selects and the data-access path
	// (MatchIntermediateRule → bindOrientedComparison) SARGs them into bare
	// correlated probes, so correlated index-nested-loop chains emerge from the
	// standard Cascades machinery (RFC-150 §8).
	//
	// This branch and the materialized one above share ONE identifier per leg —
	// leftCorr/rightCorr, threaded from the quantifiers near the top. It used to
	// re-mint them here from the source-alias text, giving the same leg two
	// spellings inside a single function while `physicalProvidedAliases` just below
	// read the quantifier's identifier directly. A second spelling of one leg is
	// how a downstream exact comparison matches the wrong window.
	leftNeedsRight, rightNeedsLeft, leftStrictSingle, rightStrictSingle, canSwap, leftProvided, rightProvided := classifyFlatMapNeeds(quants, legs)

	if !leftNeedsRight && !rightNeedsLeft {
		r.yieldUncorrelatedBinaryJoin(call, sel, quants, legs, leftProvided, rightProvided)
		return
	}

	// Correlated FlatMap: for PartitionBinarySelectRule / RewriteOuterJoinRule output
	// where predicates are absorbed into sub-Selects creating correlation. Each leg's
	// null-on-empty flag drives a DefaultOnEmpty null-extension of THAT leg inside
	// yieldGeneralFlatMap, whichever side it lands on — Java's planPartitionToPhysical
	// wraps the outer exactly as it wraps the inner. RewriteOuterJoinRule marks a LEFT
	// OUTER's inner; a partition that makes that quantifier the OUTER of a lower with
	// a leg correlated to it lands here with the flag on the outer
	// (TestImplementNestedLoopJoin_NullOnEmptyOuterIsExtended drives it). The SQL
	// shapes around it take other routes: `… LEFT JOIN e … WHERE NOT EXISTS (… e.id
	// …)` is declined by the existential lowering and plans with the DefaultOnEmpty
	// the simple-select rule puts over a one-quantifier lower, and `… LEFT JOIN e …,
	// (SELECT … e.x …) AS f` binds e inside the preserved side's FlatMap, whose inner
	// carries its own DefaultOnEmpty.
	if leftNeedsRight && !rightNeedsLeft && canSwap {
		r.yieldGeneralFlatMap(call, sel,
			legs.rightPlan, legs.leftPlan, legs.rightCorr, legs.leftCorr,
			legs.rightExpr, legs.leftExpr, legs.rightRef, legs.leftRef, legs.joinType,
			selQuantifierIsNullOnEmpty(sel, legs.rightCorr),
			selQuantifierIsNullOnEmpty(sel, legs.leftCorr),
			leftStrictSingle)
	} else if rightNeedsLeft && !leftNeedsRight {
		r.yieldGeneralFlatMap(call, sel,
			legs.leftPlan, legs.rightPlan, legs.leftCorr, legs.rightCorr,
			legs.leftExpr, legs.rightExpr, legs.leftRef, legs.rightRef, legs.joinType,
			selQuantifierIsNullOnEmpty(sel, legs.leftCorr),
			selQuantifierIsNullOnEmpty(sel, legs.rightCorr),
			rightStrictSingle)
	}
}

// isSupportedStrictSingleShape checks the supported StrictSingle join shape.
//
// StrictSingle has exactly one physical authority in this rule: the SQL
// translator's scalar-subquery shape, LEFT OUTER [plain outer, strict right].
// That path routes the flagged inner leg through buildCorrelatedFlatMapPlan's
// strict FirstOrDefault compensation. The orientation and join kind are part
// of the contract: applying the same null-defaulting compensation to an
// INNER/CROSS join would turn an empty inner into a NULL row, while a strict
// left leg is not an inner-per-outer scalar evaluation. Every other shape
// must therefore fail closed before it can yield a competing or
// semantics-changing plan.
func isSupportedStrictSingleShape(quants []expressions.Quantifier, joinType expressions.JoinType) bool {
	return len(quants) == 2 &&
		allForEach(quants) &&
		joinType == expressions.JoinLeftOuter &&
		!quants[0].IsStrictSingle() &&
		!quants[0].IsNullOnEmpty() &&
		quants[1].IsStrictSingle() &&
		!quants[1].IsNullOnEmpty()
}

func (r *ImplementNestedLoopJoinRule) dispatchExistentialOnMatch(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	quants []expressions.Quantifier,
) {
	leftDepends := referenceIsCorrelatedTo(quants[0].GetRangesOver(), quants[1].GetAlias())
	rightDepends := referenceIsCorrelatedTo(quants[1].GetRangesOver(), quants[0].GetAlias())
	if leftDepends && rightDepends {
		return
	}
	aliases := sel.GetSourceAliases()
	// Dependencies take precedence over the usual ForEach-outer orientation:
	// a correlated ForEach must execute after its existential witness.
	if leftDepends || (!rightDepends && quants[0].Kind() == expressions.QuantifierExistential && quants[1].Kind() == expressions.QuantifierForEach) {
		quants = []expressions.Quantifier{quants[1], quants[0]}
		if len(aliases) >= 2 {
			aliases = []string{aliases[1], aliases[0]}
		}
	}
	// The existential lowering wraps only a null-on-empty OUTER in its
	// DefaultOnEmpty; an inner one would lose its null-extended row.
	if quants[1].IsNullOnEmpty() {
		return
	}
	r.implementExistentialSelect(call, sel, quants, aliases)
}

func resolveBinaryJoinLegs(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	quants []expressions.Quantifier,
) (nljBinaryLegs, bool) {
	leftRef := quants[0].GetRangesOver()
	rightRef := quants[1].GetRangesOver()
	if leftRef == nil || rightRef == nil {
		return nljBinaryLegs{}, false
	}

	// Stats-aware child selection: with real cardinalities the cheaper join
	// order (drive from the smaller side) wins; under default stats every
	// table is LeafScanCardinality and selection ties to FROM-order (RFC-041).
	costModel := call.CostModel()
	// Select join children through the COST-BEST physical member rather than the
	// first-yielded one. The NLJ embeds the child's plan DIRECTLY
	// (GetRecordQueryPlan, never WithChildren), so whatever is picked here is what
	// executes — first-member order is not a selection criterion.
	// (RFC-150 B1a: the join-leg 0-row bug `... AND t.a>1 AND t.fk=o.id AND u.x=t.x`,
	// where the first member was a nil-inner Fetch shell; RFC-183 removed that state
	// at its source, and cost-best selection remains correct on its own terms.)
	leftExpr := findBestValidPhysicalExpr(leftRef, costModel)
	rightExpr := findBestValidPhysicalExpr(rightRef, costModel)
	if leftExpr == nil || rightExpr == nil {
		return nljBinaryLegs{}, false
	}
	leftPlan := leftExpr.(physicalPlanExpression).GetRecordQueryPlan()
	rightPlan := rightExpr.(physicalPlanExpression).GetRecordQueryPlan()
	if leftPlan == nil || rightPlan == nil {
		return nljBinaryLegs{}, false
	}

	aliases := sel.GetSourceAliases()
	var leftAlias, rightAlias string
	if len(aliases) >= 2 {
		leftAlias = aliases[0]
		rightAlias = aliases[1]
	}
	if leftAlias == "" {
		leftAlias = quants[0].GetAlias().Name()
	}
	if rightAlias == "" {
		rightAlias = quants[1].GetAlias().Name()
	}
	// The plan's leg identities are the SELECT'S QUANTIFIERS', threaded verbatim.
	// (Not leftQ/rightQ below — those are fresh memo quantifiers over the leg
	// EXPRESSIONS and carry minted aliases; what qualifies the merged row's keys is
	// the source leg's own correlation.)
	//
	// The plan used to carry leftAlias/rightAlias, the select's source-alias TEXT,
	// and the executor minted an identifier from it at the plan boundary. Those two
	// spellings are an empirical agreement, not a structural one — the source-alias
	// slice is populated independently of the quantifiers — so the substitution is
	// recorded rather than asserted, and its zero is what makes the retyping
	// representation-only.
	leftCorr, rightCorr := quants[0].GetAlias(), quants[1].GetAlias()
	if h := values.Census(); h != nil {
		h.LegIdentityComparison(values.LegSiteNLJPlanAlias, leftAlias, leftCorr.Name())
		h.LegIdentityComparison(values.LegSiteNLJPlanAlias, rightAlias, rightCorr.Name())
	}

	var joinType plans.JoinType
	switch sel.GetJoinType() {
	case expressions.JoinLeftOuter:
		joinType = plans.JoinLeftOuter
	case expressions.JoinCross:
		joinType = plans.JoinCross
	case expressions.JoinFullOuter:
		joinType = plans.JoinFullOuter
	default:
		joinType = plans.JoinInner
	}

	return nljBinaryLegs{
		leftRef:   leftRef,
		rightRef:  rightRef,
		leftExpr:  leftExpr,
		rightExpr: rightExpr,
		leftPlan:  leftPlan,
		rightPlan: rightPlan,
		leftCorr:  leftCorr,
		rightCorr: rightCorr,
		joinType:  joinType,
	}, true
}

func (r *ImplementNestedLoopJoinRule) yieldUncorrelatedBinaryJoin(
	call *ExpressionRuleCall, sel *expressions.SelectExpression,
	quants []expressions.Quantifier, legs nljBinaryLegs,
	leftProvided, rightProvided map[values.CorrelationIdentifier]struct{},
) {
	if legsShareExcludedSibling(legs.leftRef, legs.rightRef, leftProvided, rightProvided, quants[0].GetAlias(), quants[1].GetAlias()) {
		// Both legs read one alias neither provides. As a materialized NLJ
		// this select is only valid INSIDE the operator that binds that
		// alias, which a materialized plan cannot demand. A FlatMap can:
		// its inner is evaluated per outer row, with the enclosing binding
		// in scope, and it reports that correlation upward so it is never a
		// root with the alias unbound. It is Java's only implementation
		// of a binary select (ImplementNestedLoopJoinRule yields nothing
		// else), and for two lateral siblings correlated to one earlier
		// leg (`FROM w, (… w.f …) AS d, (… w.f …) AS e`, the lower {d, e})
		// it is the only one.
		// No leg is strict-single here (such a leg requires the FlatMap
		// above). The left leg is the outer of this orientation; an INNER
		// select is also fired swapped. A null-on-empty leg is one
		// RewriteOuterJoinRule produced (its ON conjuncts inside the leg),
		// which a partition of that rule's output select can separate from
		// the leg it reads — on either side; an output select whose inner
		// reads the preserved leg takes the correlated branch below. The
		// lowering wraps the flagged leg in DefaultOnEmpty where it sits, as
		// outer or as inner: bag-equivalent orientations, which Java
		// enumerates through its matcher (exactlyInAnyOrder,
		// ImplementNestedLoopJoinRule.java:99) and wraps in
		// planPartitionToPhysical. A LEFT OUTER input — the select the
		// rewrite starts from, which stays a member beside its output (`…
		// (… w.f …) AS a LEFT JOIN (… w.id …) AS b ON b.k > 1`) — has its
		// ON conjuncts in its own predicate list, and the lowering filters
		// them below the DefaultOnEmpty; the materialized join cannot bind
		// the sibling both legs read, so this is its implementation.
		r.yieldGeneralFlatMap(call, sel,
			legs.leftPlan, legs.rightPlan, legs.leftCorr, legs.rightCorr,
			legs.leftExpr, legs.rightExpr, legs.leftRef, legs.rightRef, legs.joinType,
			quants[0].IsNullOnEmpty(), quants[1].IsNullOnEmpty(), false)
		return
	}
	// RewriteOuterJoinRule represents LEFT OUTER as an INNER Select whose
	// null-supplying edge is marked NullOnEmpty.  That marker has meaning only
	// in the FlatMap lowering, where DefaultOnEmpty wraps the leg where it
	// sits. An ordinary materialized NLJ neither reads nor preserves the edge
	// flag: yielding one here with JoinInner would drop unmatched preserved
	// rows. Legs that read nothing of each other are bag-equivalent in either
	// orientation, so the FlatMap (Java's only implementation) serves.
	if quants[0].IsNullOnEmpty() || quants[1].IsNullOnEmpty() {
		r.yieldGeneralFlatMap(call, sel,
			legs.leftPlan, legs.rightPlan, legs.leftCorr, legs.rightCorr,
			legs.leftExpr, legs.rightExpr, legs.leftRef, legs.rightRef, legs.joinType,
			quants[0].IsNullOnEmpty(), quants[1].IsNullOnEmpty(), false)
		return
	}
	yieldMaterializedNLJ(call, sel, legs)
}

func yieldMaterializedNLJ(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	legs nljBinaryLegs,
) {
	// NOTE: a ChildrenAsSet-swapped firing (fireExprRuleOnMember) reuses
	// sel's resultValue verbatim under the swapped orientation, which would
	// be unsound for a pristine ordinal seed IF some downstream consumer
	// later read that seed's baked ordinals expecting the UNSWAPPED physical
	// layout. No such consumer exists at THIS construction site — this plan
	// is embedded and yielded as-is, nothing here reads its resultValue's
	// ordinals — so no orientation check belongs here; declining on a
	// mismatch nothing will act on rejected working, tested plans
	// (TestFDB_QuotedMachineShapedAliases/join_legs' swapped cross-join
	// orientation, which never consumes its own seed's ordinals downstream).
	//
	// There is now no such consumer ANYWHERE, which is a change worth stating
	// rather than leaving implied: the one site that did read this seed's
	// ordinal windows — to rebase EXISTS predicates onto baked slots — was the
	// three-quantifier arm, retired by RFC-235 along with the orientation
	// check it carried. So this is not "the check lives elsewhere"; it is
	// "nothing reads these ordinals". A future consumer must bring its own
	// check, and the argument above is the reason one cannot simply be added
	// here on suspicion.
	leftQ := expressions.NewPhysicalQuantifier(call.MemoizeExpression(legs.leftExpr))
	rightQ := expressions.NewPhysicalQuantifier(call.MemoizeExpression(legs.rightExpr))
	joinPredicates, joinResultValue, err := normalizeMaterializedJoinPrograms(
		sel.GetPredicates(), sel.GetResultValue(),
		legs.leftPlan, legs.leftCorr, legs.rightPlan, legs.rightCorr,
	)
	if err != nil {
		call.Fail(err)
		return
	}
	// The materialized NLJ is its own cascades expression carrying its two leg
	// edges directly (RFC-184 W2, no physicalNestedLoopJoinWrapper) — both legs
	// are the live shared-group edges over the memoized leg exprs.
	plan, err := plans.NewRecordQueryNestedLoopJoinPlanFromQuantifiers(
		leftQ, rightQ,
		joinPredicates,
		legs.joinType,
		legs.leftCorr, legs.rightCorr,
		joinResultValue,
	)
	if err != nil {
		call.Fail(err)
		return
	}
	call.Yield(plan)
}

func classifyFlatMapNeeds(
	quants []expressions.Quantifier,
	legs nljBinaryLegs,
) (
	leftNeedsRightEvaluation, rightNeedsLeftEvaluation bool,
	leftStrictSingle, rightStrictSingle, canSwap bool,
	leftProvided, rightProvided map[values.CorrelationIdentifier]struct{},
) {
	// Provided-alias sets are computed from the actual EMBEDDED physical exprs
	// (leftExpr/rightExpr) — not the logical refs — because a re-enumerated merge
	// leg's logical alias (e.g. `E`) ranges over a ref whose chosen PHYSICAL plan
	// is a whole sub-join `(DEPT⋈EMP)` that PROVIDES buried tables (D) the logical
	// ref doesn't expose. The materialized NLJ embeds those physical plans
	// directly, so a predicate in the OTHER leg that reads a buried table is a
	// genuine cross-leg correlation that must route to the FlatMap branch, not a
	// materialized NLJ with the buried table unbound → 0 rows
	// (TestFDB_DerivedTableExistsJoin three-way).
	leftProvided = physicalProvidedAliases(legs.leftExpr, quants[0].GetAlias())
	rightProvided = physicalProvidedAliases(legs.rightExpr, quants[1].GetAlias())
	leftDepsRight := legReferencesAny(legs.leftRef, rightProvided)
	rightDepsLeft := legReferencesAny(legs.rightRef, leftProvided)
	leftStrictSingle = quants[0].IsStrictSingle()
	rightStrictSingle = quants[1].IsStrictSingle()
	canSwap = legs.joinType != plans.JoinLeftOuter

	// StrictSingle is a semantic edge contract, not merely a hint attached to
	// syntactic correlation. Predicate simplification can erase the inner
	// reference to the outer row (`inner.fk = outer.id OR 1 = 1`) while the scalar
	// subquery must still enforce at-most-one row. Route such an edge through the
	// same FlatMap + strict FirstOrDefault compensation as an explicitly
	// correlated leg. In particular, do not yield the ordinary materialized NLJ:
	// it has no cardinality barrier and would be a competing fan-out plan in the
	// memo even when today's cost model happens to choose the strict alternative.
	leftNeedsRightEvaluation = leftDepsRight || leftStrictSingle
	rightNeedsLeftEvaluation = rightDepsLeft || rightStrictSingle
	// A leg that FLOWS a scalar (not a record) is joined by a FlatMap, as every
	// join is in Java (ImplementNestedLoopJoinRule yields
	// RecordQueryFlatMapPlan): the FlatMap binds each quantifier's alias to its
	// flowed object itself, where the materialized NLJ binds each leg as a
	// record and would read a scalar as its one-slot row. The flowed type is the
	// property, whatever produces it — a scalar Explode (a lateral unnest whose
	// collection an enclosing query owns, `EXISTS (SELECT 1 FROM h, w.arr AS
	// v)`) or a filter or projection over one. (An uncorrelated constant or
	// parameter list never gets here: the IN-join rule owns it, above.) The
	// scalar leg becomes the FlatMap's inner, re-evaluated
	// per outer row; when it is a LEFT OUTER's preserved leg, which cannot move
	// inside, it stays the outer and the other leg becomes the inner. (FULL
	// OUTER returned above: it has only the materialized implementation.)
	switch {
	case scalarFlowingLeg(quants[1]) && !leftNeedsRightEvaluation:
		rightNeedsLeftEvaluation = true
	case scalarFlowingLeg(quants[0]) && !rightNeedsLeftEvaluation:
		if canSwap {
			leftNeedsRightEvaluation = true
		} else {
			rightNeedsLeftEvaluation = true
		}
	}
	return leftNeedsRightEvaluation, rightNeedsLeftEvaluation,
		leftStrictSingle, rightStrictSingle, canSwap, leftProvided, rightProvided
}

// legsShareExcludedSibling checks the incomplete-bipartition guard.
//
// Incomplete-bipartition guard: if BOTH legs reference (via re-exposed
// merge seeds) the SAME external table that is neither leg's own provided
// alias, the two legs are connected through a sibling that this bipartition
// excluded — e.g. the 3-way `d,e,p WHERE d.id=e.dept_id AND d.id=p.dept_id`
// surfaces a {(d⋈e), p}-shaped select where both legs read d through a merge
// RC. As a materialized NLJ that select is only valid as the INNER of a
// FlatMap(d, …) that binds d; the cost model can otherwise pick it as a
// standalone root with d unbound → 0 rows (TestFDB_DerivedTableExistsJoin
// three-way). The leg's d-correlation is bound inside the leg's own merge select,
// so neither the ordinary leg-dependency check nor the planner's
// root-correlation check sees it.
// Skipping the materialized NLJ here leaves the COMPLETE bipartitions (which
// keep d as a real quantifier and produce the correct correlated FlatMap
// chain) to win. A legitimate leg-to-leg correlation is handled by the
// correlated FlatMap branch above; a true OUTER correlation is bound by
// an enclosing FlatMap and reaches only ONE leg, so it does not trip this
// both-legs-share guard.
func legsShareExcludedSibling(
	leftRef, rightRef *expressions.Reference,
	leftProvided, rightProvided map[values.CorrelationIdentifier]struct{},
	leftQAlias, rightQAlias values.CorrelationIdentifier,
) bool {
	leftExternal := legExternalAliases(leftRef, leftProvided)
	rightExternal := legExternalAliases(rightRef, rightProvided)
	for a := range leftExternal {
		if a == leftQAlias || a == rightQAlias {
			continue
		}
		if _, ok := rightExternal[a]; ok {
			return true
		}
	}
	return false
}

// scalarFlowingLeg reports whether a join leg's quantifier flows a value that
// is not a record — what the materialized NLJ cannot bind (see the FlatMap
// choice in onMatch). An unknown flowed type is not claimed scalar.
func scalarFlowingLeg(q expressions.Quantifier) bool {
	t, err := q.GetFlowedObjectType()
	if err != nil || t == nil {
		return false
	}
	_, isRecord := t.(*values.RecordType)
	return !isRecord
}

func referenceIsCorrelatedTo(ref *expressions.Reference, targetAlias values.CorrelationIdentifier) bool {
	_, ok := ref.GetCorrelatedTo()[targetAlias]
	return ok
}

// physicalProvidedAliases returns the correlation aliases a join leg subtree
// PROVIDES (binds) to a predicate referencing it: its own quantifier alias plus
// every table alias buried inside it — a MERGE leg `$m=(A⋈B)` provides {$m, A, B},
// so a spanning predicate in the OTHER leg that reads A's column (`p.x = a.y`) is
// seen as correlated to $m. Recurses through the leg's member quantifiers (the
// buried tables of a re-enumerated merge). Without this, a predicate referencing a
// BURIED merge leg (not the merge alias itself) is invisible to the leg-dependency
// check, so a spanning 3-way join (a connects both b and c) emits a MATERIALIZED
// NLJ that embeds a leg with the buried table unbound → 0 rows
// (TestFDB_DerivedTableExistsJoin three-way; the GROUP-BY-wrapped twin of
// TestFDB_JoinMerge_OuterColumn_NotDropped). Cycle-breaking is by pointer-identity
// on visited expressions (RelationalExpression members are pointers → comparable):
// a fixed depth bound would silently return an INCOMPLETE alias set for a deeply
// nested leg, re-introducing the exact unbound-buried-table 0-row bug class.
//
// A physical join binds its legs' rows under its EXECUTABLE aliases
// (GetOuterAlias/GetInnerAlias), which need not be its memo quantifiers' — a
// materialized NLJ over a dissolved LEFT box ranges fresh quantifiers (`q$N`)
// while its rows, and every predicate and correlation over them, are `D`/`E`.
// Those aliases are bound inside the leg as surely as the quantifiers are, so
// they are provided too; left out, a leg reading the box's `E` looked
// correlated to nothing the box provides, and the box itself looked correlated
// to its own `D`/`E` from outside.
func physicalProvidedAliases(expr expressions.RelationalExpression, ownAlias values.CorrelationIdentifier) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{ownAlias: {}}
	visited := map[expressions.RelationalExpression]struct{}{}
	var walk func(e expressions.RelationalExpression)
	walk = func(e expressions.RelationalExpression) {
		if e == nil {
			return
		}
		if _, ok := visited[e]; ok {
			return
		}
		visited[e] = struct{}{}
		if ph, ok := e.(physicalPlanExpression); ok {
			switch join := ph.GetRecordQueryPlan().(type) {
			case *plans.RecordQueryNestedLoopJoinPlan:
				out[join.GetOuterAlias()] = struct{}{}
				out[join.GetInnerAlias()] = struct{}{}
			case *plans.RecordQueryFlatMapPlan:
				out[join.GetOuterAlias()] = struct{}{}
				out[join.GetInnerAlias()] = struct{}{}
			}
		}
		for _, q := range e.GetQuantifiers() {
			out[q.GetAlias()] = struct{}{}
			r := q.GetRangesOver()
			if r == nil {
				continue
			}
			for _, m := range r.AllMembers() {
				walk(m)
			}
		}
	}
	walk(expr)
	return out
}

func legReferencesAny(ref *expressions.Reference, targetSet map[values.CorrelationIdentifier]struct{}) bool {
	for a := range ref.GetCorrelatedTo() {
		if _, ok := targetSet[a]; ok {
			return true
		}
	}
	return false
}

// legExternalAliases returns the aliases a leg subtree REFERENCES that it does
// NOT itself provide — its dangling external dependencies. Used by the
// incomplete-bipartition guard: when BOTH legs of a would-be materialized NLJ
// share an external alias, that alias is an excluded sibling table the two legs
// join through, so the materialized NLJ is unsafe as a standalone root (the
// sibling is unbound).
func legExternalAliases(ref *expressions.Reference, provided map[values.CorrelationIdentifier]struct{}) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	for a := range ref.GetCorrelatedTo() {
		// `_current` names the row local to a physical operator edge. Two
		// independently planned legs therefore both report it without sharing a
		// producer: their exact carrier QOVs (and often their row types) are
		// distinct. Treating the reserved spelling as an external sibling makes
		// every pair of projected CTE legs look like an incomplete three-way
		// bipartition and declines the only valid materialized cross join.
		//
		// A real excluded sibling is a named/unique correlation that survives
		// outside both legs. Keep those in the set; only the phase-local current
		// root is categorically incapable of naming the same sibling.
		if a == values.CurrentCorrelation() {
			continue
		}
		if _, ok := provided[a]; !ok {
			out[a] = struct{}{}
		}
	}
	return out
}

// selQuantifierIsNullOnEmpty reports whether sel's quantifier with the given alias is
// a NULL-on-empty ForEach (RewriteOuterJoinRule marks the LEFT-OUTER null-supplying
// leg this way). Drives the DefaultOnEmpty null-extension in yieldGeneralFlatMap.
func selQuantifierIsNullOnEmpty(sel *expressions.SelectExpression, alias values.CorrelationIdentifier) bool {
	for _, q := range sel.GetQuantifiers() {
		if q.GetAlias() == alias {
			return q.IsNullOnEmpty()
		}
	}
	return false
}

func (r *ImplementNestedLoopJoinRule) yieldGeneralFlatMap(
	call *ExpressionRuleCall,
	sel *expressions.SelectExpression,
	outerPlan, innerPlan plans.RecordQueryPlan,
	outerCorr, innerCorr values.CorrelationIdentifier,
	outerExpr, innerExpr expressions.RelationalExpression,
	outerSourceRef, innerSourceRef *expressions.Reference,
	joinType plans.JoinType,
	outerNullOnEmpty, innerNullOnEmpty bool,
	innerStrictSingle bool,
) {
	flatMapPlan, _, _, ok, err := buildCorrelatedFlatMapPlan(
		call,
		flattenAndPredicates(sel.GetPredicates()), sel.GetResultValue(),
		outerPlan, innerPlan, outerCorr, innerCorr, outerExpr, innerExpr,
		joinType, outerNullOnEmpty, innerNullOnEmpty, innerStrictSingle, false,
	)
	if err != nil {
		call.Fail(err)
		return
	}
	if !ok {
		return
	}
	// The FlatMap plan already carries its outer/inner memo quantifiers (RFC-184
	// W2, no physicalFlatMapWrapper) — yield it directly.
	rebuild := func(
		orderedOuter, orderedInner expressions.RelationalExpression,
	) (expressions.RelationalExpression, error) {
		outerPhysical, outerOK := orderedOuter.(physicalPlanExpression)
		innerPhysical, innerOK := orderedInner.(physicalPlanExpression)
		if !outerOK || !innerOK {
			return nil, nil
		}
		rebuilt, _, _, rebuiltOK, err := buildCorrelatedFlatMapPlan(
			call,
			flattenAndPredicates(sel.GetPredicates()), sel.GetResultValue(),
			outerPhysical.GetRecordQueryPlan(), innerPhysical.GetRecordQueryPlan(),
			outerCorr, innerCorr, orderedOuter, orderedInner,
			joinType, outerNullOnEmpty, innerNullOnEmpty, innerStrictSingle, true,
		)
		if err != nil {
			return nil, err
		}
		if !rebuiltOK {
			return nil, nil
		}
		return rebuilt, nil
	}
	r.yieldBinaryJoinWithSourceOrderingVariants(
		call, flatMapPlan, outerSourceRef, innerSourceRef, rebuild,
	)
}

// allForEach reports whether every quantifier in qs is a ForEach — the leading
// N ForEach legs of the `[ForEach×N, Existential]` fold shape.
func allForEach(qs []expressions.Quantifier) bool {
	for _, q := range qs {
		if q.Kind() != expressions.QuantifierForEach {
			return false
		}
	}
	return true
}

// flattenAndPredicates extracts individual predicates from an AND
// chain. If the list is a single AND predicate, returns its sub-
// predicates. Otherwise returns the list as-is.
func flattenAndPredicates(preds []predicates.QueryPredicate) []predicates.QueryPredicate {
	if len(preds) == 1 {
		if and, ok := preds[0].(*predicates.AndPredicate); ok {
			return and.SubPredicates
		}
	}
	return preds
}

var _ ExpressionRule = (*ImplementNestedLoopJoinRule)(nil)
