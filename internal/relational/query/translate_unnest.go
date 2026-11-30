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

// --- Lateral array UNNEST (RFC-142) --------------------------------------

// translateCorrelatedPrimaryUnnest lowers the standalone unnest a query block's
// first FROM item is when it names an enclosing query's array (an EXISTS or
// scalar subquery over its outer row, a derived table over the FROM's prior
// sources). Its collection was resolved in the enclosing semantic scope and
// therefore carries the exact external correlation that the enclosing ForEach
// quantifier binds: Java's generateCorrelatedFieldAccess, an Explode — with
// ordinality under AT — as the block's one quantifier. Regular lateral FROM
// unnests carry the same binding and are translated through translateUnnestJoin.
func (t *cascadesTranslator) translateCorrelatedPrimaryUnnest(
	u *logical.LogicalUnnest,
) expressions.RelationalExpression {
	if u == nil || u.CorrelatedCollection == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a standalone array unnest requires a resolved outer collection"))
		return nil
	}
	explode, err := unnestExplode(u.CorrelatedCollection, u)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated array source has no exact exploded element type: %v", err))
		return nil
	}
	return explode
}

// unnestOwnedByLeft reports whether a lateral unnest's collection is read from
// a source of the join's left leg. A collection an enclosing query owns
// (`EXISTS (SELECT 1 FROM h, w.arr AS v)` over an outer w) depends on no source
// of this FROM: Java's generateCorrelatedFieldAccess makes it one more ForEach
// quantifier of the block's select, an Explode over the value correlated to
// the outer query, which is what the bound collection already is
// (unnestSeedCollection). An unbound collection answers true, so the caller
// reports it.
func unnestOwnedByLeft(left logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	owner, _, _ := boundUnnestCollection(u)
	if owner == nil {
		return true
	}
	name := owner.Correlation().Name()
	for binding := range outerBoundAliases(left) {
		if unicode15.EqualFold(binding, name) {
			return true
		}
	}
	return false
}

// unnestSeedCollection is the collection a lateral unnest's Explode reads
// beside its left leg: the bound collection rebound onto the left leg's
// physical row when a source of that leg owns it (unnestBakedRootCollection),
// else, when the binder resolved it to an enclosing query's source
// (LogicalUnnest.EnclosingOwner), the bound collection itself, correlated to
// that query. Any other owner is bound nowhere this FROM can see: nil, a
// decline.
func (t *cascadesTranslator) unnestSeedCollection(tc translateCtx, left logical.LogicalOperator, leftCorr values.CorrelationIdentifier, u *logical.LogicalUnnest) values.Value {
	if !unnestOwnedByLeft(left, u) {
		if !u.EnclosingOwner {
			return nil
		}
		return u.CorrelatedCollection
	}
	return t.unnestBakedRootCollection(tc, left, leftCorr, u, -1)
}

// outerBoundAliases collects the source aliases bound by the outer leg of a
// lateral unnest (the scan/source aliases visible in `op`), so the unnest's
// element/ordinal binding alias can be checked for a collision against them
// (P1). It does NOT descend into CTE/derived
// BODIES — only the visible Main leg — so it sees exactly the aliases the
// unnest's merged outer row flows under. RFC-142.
func outerBoundAliases(op logical.LogicalOperator) map[string]struct{} {
	set := make(map[string]struct{})
	var walk func(logical.LogicalOperator)
	walk = func(o logical.LogicalOperator) {
		switch n := o.(type) {
		case *logical.LogicalInlineValues, *logical.LogicalScan, *logical.LogicalUnnest:
			if binding := sourceBinding(o); binding != "" {
				set[binding] = struct{}{}
			}
		case *logical.LogicalCTE:
			if n.PreserveMainSource {
				walk(n.Main)
			} else if binding := sourceBinding(n); binding != "" {
				set[binding] = struct{}{}
			}
		default:
			for _, c := range o.Children() {
				walk(c)
			}
		}
	}
	walk(op)
	return set
}

// unnestExistsSeedSafe reports whether a lateral unnest may take the ordinal
// seed given its EXISTS context. A SINGLE-NAMESPACE outer always qualifies. A
// MULTI-ALIAS outer qualifies ONLY when it is an OUTER-join box that gates fresh
// (boxGatesFresh): the box builds its whole leg-concat positionally and the
// per-leg-window rebase (channels 1+2)
// disambiguates its dup-named legs by their [Start,Width) windows, so a
// qualified correlation to a buried leg (`FOB.K` in `a FULL OUTER b`) resolves
// to THAT leg, not the same-named column of the other leg. This is coupled to
// AXIS 1 (the box-outer enclosure at the unnest's translateRef) through the
// SAME boxGatesFresh predicate — see boxGatesFresh; either half alone is broken.
//
// A multi-alias outer that is NOT a fresh-gating outer box (an INNER cluster, a
// name-model-enclosed box) stays NAME-MODEL: an INNER cluster's seed still
// declines the flattened multi-source outer (R1), and an ordinal seed over it
// would bake the merged prefix blind to the alias count.
//
// This is a genuine SCOPE gate, not a prediction of the executor's predicate
// routing: the shadow / outer-only-conjunct / inner-alias-collision shapes that
// earlier declines guarded are now handled POSITIONALLY by the executor — the
// mixed seed carries per-leg windows (including a synthesized element window,
// values.OrdinalSeedLegWindows), the below-FOD hoist rebases every
// inner-residual outer ref to a baked ofOrdinal, and the rule routes by the
// renamed correlation identity, not by name. A plain (non-EXISTS) unnest is
// unaffected.
func (t *cascadesTranslator) unnestExistsSeedSafe(tc translateCtx, left logical.LogicalOperator, pureSpine bool) bool {
	// A MULTI-alias box declines the BINARY ordinal seed whenever a regular
	// (non-EXISTS) WHERE conjunct references a box leg (unnestBoxLegConjunct !=
	// None) — for EITHER verdict, because the binary W4c seed has no per-leg
	// merge window for the conjunct: it would merge into the name-keyed unnest
	// SELECT, out of the executor's below-FOD hoist reach, and a positional box
	// leaves the ref unresolvable (malformed plan). Where the conjunct CAN bake
	// is the GATHERED path: a Bakeable verdict is admitted there and baked over
	// the gather's recorded legTypes (so a Bakeable shape never reaches this
	// binary gate); an Unbakeable one declines the gather AND this binary seed,
	// landing on name-model. The flag is set by translateUnnestExistsFilter
	// (EXISTS — always Unbakeable this slice) AND the non-EXISTS
	// filter-over-unnest merge (classified), so the check is BEFORE the
	// `!unnestUnderExistential` early return below. A single-source outer (==1)
	// is unaffected — its pristine prefix resolves a bare conjunct.
	//
	// This arm is scoped to genuine BOX bases: a PURE chained-unnest spine
	// (pureSpine, passed true ONLY by the chained ordinal gate when the
	// admitted spine BOTTOMS at a source binding exactly one alias) is
	// multi-alias by construction — its aliases are chain links, not box legs —
	// and the chained rebase authority (rebaseChainedOuterLegPredicate) bakes
	// or lazies every reachable outer ref on the chained select, with the
	// (pred, !ok) fail-closed net behind it. Declining here would needlessly
	// kick every FILTERED 3+-link chain to name-model. A spine that bottoms in
	// a FULL box (also clusterArity==1, so equally ADMITTED) passes
	// pureSpine=false — its bottom aliases ARE box legs, and suppressing this
	// arm for them would ordinalize the chained link over the first link's
	// name-model seed (silently wrong rows). Every OTHER decline arm below
	// stays live for spines.
	if tc.unnestBoxLegConjunct != boxConjNone && !pureSpine && len(outerBoundAliases(left)) > 1 {
		// ANY box-leg-conjunct verdict (Bakeable included) declines the BINARY
		// seed here: a Bakeable conjunct rides the GATHERED path (which admits it
		// and bakes over the recorded legTypes); the binary W4c seed has no merge
		// window for it, so the binary arm stays name-model either way.
		return false
	}
	if !tc.unnestUnderExistential {
		return true
	}
	if tc.unnestExistsScopeCollision {
		return false
	}
	// A pure spine's existential correlation bakes over its merged row like
	// any of its WHERE refs (rebaseSpineElementRefs + the leg windows).
	return pureSpine || len(outerBoundAliases(left)) == 1 || t.boxGatesFresh(tc, left)
}

// nonExistsConjunctRefsOuterLeg reports whether any NON-EXISTS conjunct of pred
// references an outer-leg alias in boxAliases — the box-leg reference that
// routes the conjunct verdict (see unnestBoxLegConjunct): Bakeable rides the
// gathered ordinal path and bakes over the recorded legTypes; Unbakeable — and
// the binary W4c seed in ALL flagged cases — stays name-model. Element/ordinal
// (unnest AS/AT) refs are NOT in boxAliases, so a WHERE on the element does not
// trip it.
func nonExistsConjunctRefsOuterLeg(pred predicates.QueryPredicate, boxAliases map[string]struct{}) bool {
	if len(boxAliases) == 0 {
		return false
	}
	for _, p := range splitNonExistsPredicates(pred) {
		for c := range predicates.GetCorrelatedToOfPredicate(p) {
			if _, ok := boxAliases[unicode15.ToUpperString(c.Name())]; ok {
				return true
			}
		}
	}
	return false
}

// boxOuterBuildsPositional reports whether the unnest's OUTER box will actually
// take the ordinal seed — the EXACT condition the box-outer POSITIONAL build
// (AXIS 1) must share with the seed gate (AXIS 2). Among outer boxes ONLY a FULL
// box qualifies: clusterArity==1 holds for a merge-opaque FULL box but NEVER for
// LEFT/RIGHT (whose clusterArity is preserved-side + 1 >= 2), so a LEFT/RIGHT
// box's seed can never ordinalize (the :1496 clusterArity==1 gate blocks it).
// Building a LEFT/RIGHT box POSITIONAL while its seed stays NAME-MODEL would
// strand the name-model builder over a positional row — it reads the box by the
// ABSENT qualified LEG.COL keys → NULL / bare last-leg-wins → wrong rows (or a
// loud unresolvable-field on the ON predicate). boxGatesFresh restricts to
// fresh-gating outer boxes (false for scans and INNER clusters);
// unnestExistsSeedSafe folds in the EXISTS scope-collision guard so AXIS 1
// declines EXACTLY when the seed does. For a single-source scan outer this is
// false (boxGatesFresh false) and AXIS 1 is a no-op — a scan ref ignores the
// enclosure bit — so nothing changes off the box path.
func (t *cascadesTranslator) boxOuterBuildsPositional(tc translateCtx, left logical.LogicalOperator) bool {
	return t.clusterArity(tc, left) == 1 && t.boxGatesFresh(tc, left) && t.unnestExistsSeedSafe(tc, left, false)
}

// existsInnerScopeCollidesOuter reports whether any EXISTS inner subquery's
// plan carries a source alias equal to an outer FROM leg's. VESTIGIAL for
// single-table catalog inners since the collision mint (buildCorrelatedExists
// builds those under a unique correlation — outerBoundAliases(esq.Plan) can
// never intersect the outer legs). It still fires for the UNMINTED shapes —
// multi-source and CTE inners keeping their SQL names — whose merged rows
// route by source-alias name keys, so a colliding name would be served from
// the wrong scope; those stay name-model as the conservative floor until
// mint-per-leg lands (booked; see unnestExistsScopeCollision).
func existsInnerScopeCollidesOuter(esqs []logical.ExistsSubquery, outerLegs map[string]struct{}) bool {
	if len(outerLegs) == 0 {
		return false
	}
	for _, esq := range esqs {
		// CLEAN-PATH SKIP: an esq with NO join predicate whose plan the
		// rename can re-identify contributes no collision. There is no
		// cross-scope predicate to mis-serve, the plan's internal refs are
		// self-contained (built by the full planner without outer scopes),
		// and the existential attachment binds the FOD under esq.Alias — a
		// generated name no SQL leg shares — so the runtime interface is
		// collision-free even though the plan's SOURCE alias may equal an
		// outer leg's. A JoinPredicate-nil inner the rename DECLINES (a
		// join/CTE plan) still counts: its merged rows route by source-alias
		// name keys under the ∃ and stay conservatively name-model.
		if esq.JoinPredicate == nil && existsInnerSafeToRename(esq.Plan) {
			continue
		}
		for a := range outerBoundAliases(esq.Plan) {
			if _, ok := outerLegs[a]; ok {
				return true
			}
		}
	}
	return false
}

// unnestOuterLegAliases returns the outer leg aliases of a lateral unnest's outer
// sub-plan EXCEPT the one the merged row flows under (mergedCorr =
// sourceAlias(j.Left), the RIGHTMOST leg). It is the set rebaseUnnestOuterLegPredicate
// must rewrite for a multi-source unnest WHERE: a reference to a NON-flow leg
// (`A.c` in `FROM A, B, A.arr AS X` where the row flows under B) reads its column
// off the merged QOV via the qualified `A.c` key, while the flow-leg's own column
// (`B.d`) is already read bare off the merged QOV and must NOT be re-qualified —
// a single-source unnest (`FROM t, t.arr`) flows under segment-0's own alias, so
// the set is empty and the rebase is a no-op. RFC-142.
// unnestOuterLegAliases is a USER-alias universe: outerBoundAliases
// gathers user source aliases (canonical UPPER) and the merged machine
// correlation — the only machine id in reach — is deleted before use, so
// the consumers' folded lookups are total over same-case keys (fold ≡
// exact here; machine q$N ids never enter this map).
func unnestOuterLegAliases(op logical.LogicalOperator, mergedCorr values.CorrelationIdentifier) map[string]struct{} {
	all := outerBoundAliases(op)
	delete(all, unicode15.ToUpperString(mergedCorr.Name()))
	return all
}

// containsLateralUnnest reports whether a logical sub-plan contains a
// LogicalUnnest in the SAME (current) FROM scope — i.e. this is a CHAINED /
// multi-unnest FROM list (`FROM t, t.arr1 AS v1, t.arr2 AS v2`). RFC-142.
//
// CRITICAL (P2a): the walk MUST NOT descend into a CTE / derived-table
// BODY. A derived table `(SELECT v FROM T1, T1.arr AS v) AS d` is its OWN FROM
// scope; its inner unnest belongs to that scope, not the outer one. The outer
// FROM scope only sees the derived table's OUTPUT alias `d` (its Main leg). If
// the walk descended into `LogicalCTE.Body()` it would count the derived table's
// own unnest and wrongly reject the outer query as "multiple lateral array
// unnests in one FROM clause" — a valid query falsely rejected. So at a
// LogicalCTE we inspect ONLY its Main (the visible alias projection), never its
// Body — mirroring outerBoundAliases, which resolves a
// derived/CTE source against its Main only.
func containsLateralUnnest(op logical.LogicalOperator) bool {
	if op == nil {
		return false
	}
	if _, ok := op.(*logical.LogicalUnnest); ok {
		return true
	}
	if cte, ok := op.(*logical.LogicalCTE); ok {
		// A derived/CTE source is its own FROM scope; only its Main (visible
		// alias projection) is in the current scope, never its Body.
		return containsLateralUnnest(cte.Main)
	}
	for _, c := range op.Children() {
		if containsLateralUnnest(c) {
			return true
		}
	}
	return false
}

// translateUnnestJoin lowers a lateral array unnest source (`FROM t, t.arr AS
// x [AT ord]`) — a LogicalJoin whose Right is a LogicalUnnest — into a
// correlated FlatMap-over-Explode SelectExpression, mirroring Java's
// `LogicalOperator.generateCorrelatedFieldAccess`:
//
//   - outer leg = the source the array field belongs to (j.Left);
//   - inner = Explode of the correlated array Value (FieldValue{arr} over
//     QOV(outerAlias)), wrapped in a forEach quantifier under the AS alias;
//     WITH ORDINALITY when an AT alias is present;
//   - result value projects the outer columns + the element bound to the AS
//     alias (and, with ordinality, the 1-based ordinal bound to the AT alias).
//
// The ImplementNestedLoopJoinRule's correlated-FlatMap path implements the
// SelectExpression as RecordQueryFlatMapPlan(outer, explode, …, resultValue,
// false) — the review-confirmed non-existential, no-FirstOrDefault path.
//
// Requires an exact, semantically bound array collection. Missing bindings or
// exact non-array values return the corresponding boundUnnestBindingError;
// lowering never reconstructs a table scan from the diagnostic spelling.
func (t *cascadesTranslator) translateUnnestJoin(tc translateCtx, j *logical.LogicalJoin, u *logical.LogicalUnnest) unnestGather {
	// Mark nested lowering enclosed initially. Gathered clusters and the exact
	// seed-owner path below select positional construction explicitly; the
	// remaining nested joins must not independently gate ordinal.
	//
	// prevEnclosure captures the ENCLOSED bit on entry (tc.inInnerCluster BEFORE
	// this unnest sets it): true iff THIS unnest is itself a leg of a larger
	// name-model cluster. The W4c ordinal-seed gate below reads it as "enclosed"
	// (an enclosed unnest declines to name-model — its ordinal seed would be
	// flattened into a name-model parent that panics on a baked leg).
	prevEnclosure := tc.inInnerCluster
	tc = tc.withInnerCluster(true)
	array, ok := t.validateUnnestJoin(j, u)
	if !ok {
		return unnestGather{}
	}
	if isSpineLink(j.Left, u) {
		return unnestGather{expr: t.translateChainedUnnestJoin(tc, j, u, prevEnclosure)}
	}
	outerAlias := sourceBinding(j.Left)
	elementType := array.ElementType

	if t.rejectMultipleLateralUnnests(j) {
		return unnestGather{}
	}

	// The inner quantifier's correlation MUST be the VISIBLE unnest alias — the
	// AS alias, or, in the AT-only form (`FROM t, t.arr AT a`), the AT alias.
	// This is exactly the correlation `unnestScopeSourceAdder` registers the
	// unnest's virtual scope source under, and the one `rewriteUnnestPredicate`
	// rebases a WHERE-on-ordinal predicate to (`QOV(<alias>)._1`). Binding the
	// inner under a PRIVATE synthesized name (as an earlier cut did for AT-only)
	// left the predicate correlated to `QOV(AT)` while the Explode flowed under
	// `QOV(__unnest_…)`, so the NLJ rule never pushed the predicate into the inner
	// Explode filter — `WHERE a = 1` planned as an unbound outer filter and
	// dropped the wrong rows. Mirrors Java's single `resultingQuantifier` driving
	// both the AS and AT bindings (`generateCorrelatedFieldAccess`). RFC-142.
	innerCorr := unnestSourceCorrelation(u)
	innerAlias := innerCorr.Name()

	if gathered := t.translateGatheredUnnestJoin(tc, j, u, innerCorr, elementType, prevEnclosure); gathered.expr != nil {
		return gathered
	}

	outerRef := t.translateUnnestOuterRef(tc, j, u, prevEnclosure)
	if outerRef == nil {
		return unnestGather{}
	}
	outerCorr := unnestOuterCorrelation(j.Left)

	// The correlated array Value is ALWAYS the ordinal bake below
	// (unnestBakedRootCollection). There is no name-keyed alternative: the
	// outer row this Explode reads is ordinal-addressed by the seed, so a
	// collection read keyed by a column NAME has nothing to resolve against.
	//
	// This is where the qualified-name channel used to be born (RFC-197 item 6).
	// A multi-namespace outer row exposes every leg's columns bare
	// (last-leg-wins, so a bare read followed the join's EXECUTION operand
	// order — the planner may legally swap it) AND qualified `LEG.COL`, and the
	// lowering used to pack the leg into the string, `FieldValue{Field: SEG0 +
	// "." + COL}`, to escape the ambiguity. Structure in a string is not an
	// escape: nothing downstream could tell that qualifier from a leaf name
	// containing a dot, and the recovery it forced (a correlation set keyed by
	// the sliced prefix) attributed the dependency by NAME, not by identity.
	// The ordinal bake states the same fact structurally — the leg's own
	// window offset — so the ambiguity never arises and the prefix has nothing
	// to encode.
	outerQ := expressions.NamedForEachQuantifier(outerCorr, outerRef)
	resultValue, innerQ, ok := t.unnestJoinOrdinalSeed(tc, j, u, outerCorr, innerCorr, elementType, prevEnclosure)
	if !ok {
		return unnestGather{}
	}

	selectExpr, err := expressions.NewSelectExpressionWithJoinType(
		resultValue,
		[]expressions.Quantifier{outerQ, innerQ},
		nil,
		[]string{outerAlias, innerAlias},
		expressions.JoinInner,
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"lateral unnest select has no exact result row: %v", err))
		return unnestGather{}
	}
	return unnestGather{expr: selectExpr}
}

// validateUnnestJoin checks the lateral unnest join's ON clause and bound array
// collection, returning the array type; ok is false when a typed error was recorded.
func (t *cascadesTranslator) validateUnnestJoin(j *logical.LogicalJoin, u *logical.LogicalUnnest) (*values.ArrayType, bool) {
	// An explicit INNER join's ON over an unnest leg is a WHERE conjunct, and
	// the builder lifts it there (foldInnerOnExistsIntoWhere); this lowering
	// reads no ON, so one still on the join would be dropped. Refuse it.
	if j.OnPredicate != nil || j.OnText != "" {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a lateral unnest joined with an ON clause the builder could not fold into the WHERE"))
		return nil, false
	}
	owner, _, array := boundUnnestCollection(u)
	if owner == nil {
		t.setTranslateErr(boundUnnestBindingError(u))
		return nil, false
	}
	if err := unnestCorrelationReject(j.Left, u); err != nil {
		t.setTranslateErr(err)
		return nil, false
	}
	return array, true
}

// rejectMultipleLateralUnnests records the typed error and reports true when the
// left side holds a lateral unnest that is not a standalone first-item leg.
func (t *cascadesTranslator) rejectMultipleLateralUnnests(j *logical.LogicalJoin) bool {
	// A further unnest over a left side that already holds one is a spine link
	// — owned by a prior element, by the spine's single-source bottom (a
	// sibling, `FROM t, t.arr1 AS v1, t.arr2 AS v2`) or by an enclosing row —
	// and took the chained lowering above (isSpineLink). What reaches here is
	// one owned by a source the spine cannot root it at (a leg of a box bottom
	// other than its single source), refused rather than read off the wrong
	// window. A standalone first-item unnest on the left is one leg whose
	// element the seed composes directly (unnestOrdinalSeed's standalone arm),
	// so a second unnest beside it — over an enclosing array too — is the
	// ordinary binary shape, not a second link over a merged row.
	if containsLateralUnnest(j.Left) && standaloneUnnestLeg(j.Left) == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"multiple lateral array unnests in one FROM clause are not yet supported"))
		return true
	}
	return false
}

// translateGatheredUnnestJoin tries the gathered ordinal cluster for the unnest
// join; nil is a decline and the binary path follows.
func (t *cascadesTranslator) translateGatheredUnnestJoin(
	tc translateCtx,
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	innerCorr values.CorrelationIdentifier,
	elementType values.Type,
	prevEnclosure bool,
) unnestGather {
	// A MULTI-SOURCE outer over a gated inner cluster gathers FLAT — the Explode
	// becomes an ordinary quantifier of one (N+1)-way select whose collection is
	// a genuine baked correlation to the OWNING source's own quantifier, matching
	// Java's shape. Runs AFTER the full validation gauntlet above (the rejections
	// are shared verbatim) and BEFORE the binary path translates j.Left as one
	// enclosed ref (the gathered path translates legs FRESH; translating both
	// ways would double-append side state, e.g. collected scalar-subquery plans).
	// A nil is a DECLINE — the binary fallback below.
	//
	// An under-EXISTS unnest admitted by unnestExistentialGatherOK (computed
	// pre-translation in translateUnnestExistsFilter) takes the gathered ordinal
	// cluster — the same path a non-EXISTS box unnest takes. A non-admitted
	// existential unnest keeps the name-model binary seed below.
	//
	// A NON-ENCLOSED unnest gathers the flat ordinal cluster. An ENCLOSED unnest
	// (prevEnclosure — an inner link of a chain, or a leg of a larger name-model
	// composition over an OUTER/nested box) keeps the name-model binary residual:
	// its ordinal seed would be a child under a still-name-model outer-box
	// parent, so gathering it here would strand the residual's box-leg rebase at
	// ordinal -1. A box outer's ON stays the null-on-empty condition INSIDE the
	// dissolve (translateGatheredUnnestCluster's LEFT/FULL guard). An under-EXISTS
	// unnest still declines the gather when its flat-leg conjunct is UNBAKEABLE
	// (unnestExistentialGatherOK false) — that shape keeps the name-model residual
	// (the scalar-subquery reach class).
	if !prevEnclosure && (!tc.unnestUnderExistential || tc.unnestExistentialGatherOK) {
		if gathered := t.translateGatheredUnnestCluster(tc, j, u, innerCorr, elementType, unnestTrailing); gathered.expr != nil {
			return gathered
		}
	}
	return unnestGather{}
}

// translateUnnestOuterRef translates the unnest's outer leg, clearing the
// enclosure flag only where the seed gate builds the box positional.
func (t *cascadesTranslator) translateUnnestOuterRef(tc translateCtx, j *logical.LogicalJoin, u *logical.LogicalUnnest, prevEnclosure bool) *expressions.Reference {
	// AXIS 1, coupled to the seed gate (AXIS 2) via boxOuterBuildsPositional: a
	// FULL outer box that will take the ordinal seed BUILDS a positional row instead
	// of the name-model Datum this unnest's `inInnerCluster=true` above would
	// otherwise force. The predicate is boxOuterBuildsPositional, NOT
	// boxGatesFresh alone: a LEFT/RIGHT box gates fresh but has clusterArity>=2 so its seed
	// stays name-model — building it positional would strand the name-model
	// builder over a positional row (wrong rows). We clear the enclosure ONLY
	// for the box's own translateRef, then restore it — the rest of the unnest
	// lowering keeps the enclosed bit. `prevEnclosure ||` keeps an
	// already-enclosed unnest name-model (matching the seed's own !prevEnclosure
	// gate below): the box only builds positional when this unnest is un-enclosed.
	// A one-source derived/CTE owner is positional for the same reason the seed
	// gate below admits it. Using only boundUnnestSingleSource here translated
	// that outer under the name model, then paired it with an ordinal seed; upper
	// D.* projections had no runtime binding. Keep the build and seed gates in
	// lockstep, with resolveBoundSeedCollection validating the exact owner type.
	singleSourceOuter := boundUnnestSingleSource(j.Left, u) || t.clusterArity(tc, j.Left) == 1
	return t.translateRef(tc.withInnerCluster(prevEnclosure || !(singleSourceOuter || t.boxOuterBuildsPositional(tc, j.Left))), j.Left)
}

// unnestJoinOrdinalSeed builds the ordinal seed result value and the inner
// Explode quantifier; ok is false when the seed declined or a typed error was
// recorded.
func (t *cascadesTranslator) unnestJoinOrdinalSeed(
	tc translateCtx,
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	outerCorr, innerCorr values.CorrelationIdentifier,
	elementType values.Type,
	prevEnclosure bool,
) (values.Value, expressions.Quantifier, bool) {
	var innerQ expressions.Quantifier

	// Ordinalize the seed when the OUTER is a SINGLE SOURCE (clusterArity==1) AND
	// the unnest is NOT ENCLOSED in a larger name-model composition — this
	// ordinal seed is what keeps the ISOLATED single-source lateral unnest alive.
	// Three decline gates, all the same "enclosure = poison" boundary — an
	// ENCLOSED unnest's ordinal seed (baked ofOrdinal refs, non-anchored RC)
	// would be flattened by SelectMergeRule into a name-model parent whose
	// machinery cannot consume it:
	//   - clusterArity(j.Left) > 1: a multi-source OUTER (`FROM A, B, A.arr AS x`)
	//     — ordinalizing a flattened multi-table outer cluster erases the buried
	//     source names.
	//   - prevEnclosure: the unnest is a LEG of a larger multi-source join cluster
	//     (`FROM A, A.arr AS x, B`). It flattens into the (unnest × B) select; a
	//     GROUP BY / aggregation over it re-enumerates via PartitionSelectRule,
	//     whose anchored re-enumeration (NewReEnumerationAnchoredRecord) cannot
	//     resolve a non-anchored ordinal-seed leg (a loud panic). Stays name-model
	//     until the enclosing multi-source cluster itself ordinalizes. (A
	//     projection over such a leg WOULD work via the name-keyed Datum's
	//     qualified keys, but the aggregation path forces the whole class
	//     name-model — the two are indistinguishable here, at lowering.)
	//   - unnestUnderExistential, but only for a SINGLE-ALIAS outer (see
	//     unnestExistsSeedSafe): the unnest is the OUTER of an EXISTS semi-join.
	//     This used to force name-model because the existential rebase read
	//     outer-leg refs by name and panicked on baked ofOrdinal refs; leaving
	//     the EXISTS correlation's outer-leg refs LEG-RELATIVE (the mixed seed
	//     now carries executor windows) lets the executor's below-FOD hoist
	//     rebase them POSITIONALLY — so a single-source unnest under EXISTS gates
	//     ordinal like any other. A MULTI-ALIAS outer (a merge-opaque FULL OUTER box),
	//     or an EXISTS inner scanning a table aliased the same as an outer leg, stays
	//     name-model (see unnestExistsSeedSafe / existsInnerScopeCollidesOuter).
	// A decline (nil) falls back to the name-model builder.
	var resultValue values.Value
	// SINGLE-SOURCE (clusterArity==1), non-enclosed, exists-safe unnest
	// ordinalizes the seed. A MULTI-SEGMENT path (`FROM t, t.rec.arr AS x`,
	// len(Segments)>2, unnest-residual class 2) needs its COLLECTION baked as a
	// fused ofOrdinal root (unnestBakedRootCollection below), and so does the
	// single-segment case — the suffix-free instance of the same root. When the
	// bake declines (nil), the whole shape is untranslatable and the decline
	// below is LOUD.
	if (boundUnnestSingleSource(j.Left, u) || t.clusterArity(tc, j.Left) == 1) && !prevEnclosure && t.unnestExistsSeedSafe(tc, j.Left, false) {
		resultValue = t.unnestOrdinalSeed(tc, j.Left, outerCorr, innerCorr, u, elementType)
		// The COLLECTION bakes positionally under the ordinal-seed build for
		// EVERY segment arity: the single-segment `t.arr`
		// collection is the suffix-free case of the same ofOrdinal root the
		// multi-segment path fuses — the outer row is ORDINAL-addressed at the
		// build, so a name-keyed collection read has nothing to resolve
		// against (the runtime name fallback is deleted).
		if resultValue != nil {
			if baked := t.unnestSeedCollection(tc, j.Left, outerCorr, u); baked != nil {
				bakedExplode, explodeErr := unnestExplode(baked, u)
				if explodeErr != nil {
					t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
						"lateral unnest collection has no exact element type: %v", explodeErr))
					return nil, expressions.Quantifier{}, false
				}
				innerQ = expressions.NamedForEachQuantifier(innerCorr, expressions.InitialOf(bakedExplode))
			} else {
				resultValue = nil // the collection is underivable — decline LOUD
			}
		}
	}
	if resultValue == nil {
		// The ordinal seed declined (multi-source enclosed outer, exists-unsafe
		// scope, an underivable leg). There is no name-model FlatMap fallback
		// left (a full-suite producer census found no production shape reaching
		// here); the shape is untranslatable — LOUD, never silent wrong rows.
		if t.translateErr == nil {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"lateral unnest did not ordinalize (multi-source or enclosed outer, or an exists-unsafe scope)"))
		}
		return nil, expressions.Quantifier{}, false
	}
	return resultValue, innerQ, true
}

// unnestSourceCorrelation is the correlation the unnest's WHERE references are
// qualified by — the AS alias, else the AT alias (mirroring
// unnestScopeSourceAdder's correlation-name choice). RFC-142.
func unnestSourceCorrelation(u *logical.LogicalUnnest) values.CorrelationIdentifier {
	return values.NamedCorrelationIdentifier(unicode15.ToUpperString(logical.UnnestBindingName(u.Binding, u.Alias, u.AtAlias)))
}
