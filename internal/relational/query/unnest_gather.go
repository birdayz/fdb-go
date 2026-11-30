// Portions derived from FoundationDB Record Layer (LogicalOperator.java,
// RecordQueryFlatMapPlan.java, Quantifier.java, RecordQueryExplodePlan.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// The GATHERED multi-source lateral unnest, translated flat.
//
// `FROM A, B, A.arr AS x [AT o]` translated as Java translates it
// (LogicalOperator.generateCorrelatedFieldAccess + generateSimpleSelect): ONE
// flat select over {QOV(A), QOV(B), ForEach(Explode)} where the Explode's
// collection is a BAKED reference to the OWNING source's own quantifier —
// `ofOrdinal(QOV(A, typA), FieldIndexUnique(ARR))` — a genuine per-source
// correlation every Cascades rule can see. This replaces the name-model
// binary FlatMap-over-merged-outer whose buried dotted read
// (`FieldValue(QOV(rightmost), "A.ARR")`) required the dotted-prefix
// bipartition classifiers; with the per-source edge, bipartition validity is
// EMERGENT (the rangesOver sibling-edge keeps A with its Explode — exactly
// Java's Quantifier.getCorrelatedTo edge; a whole-cluster concat alternative
// was ruled out for over-constraining re-enumeration).
//
// The single-source binary seed (unnest_seed.go) remains the N=1 path (this
// builder is N>=2 only). A decline is correct-or-loud: shapes that retain a
// surviving non-ordinal lowering fall back to it (several ungated/residual
// compositions work today that way, and declining loud instead would regress
// them); an enclosed outer box whose anchored seed was deleted has no such
// residual and is LOUD-rejected downstream (0AF00 "join did not ordinalize"),
// never silently wrong.

// unnestGather is a gathered unnest translation: the flat select, plus — when
// the gathered seed's outer is a non-INNER box — the legTypes map the seed was
// built with (translateGatheredUnnestCluster's non-INNER arm). It travels up
// the call path by value to the WHERE-merge arm that bakes against it: the
// seed⟺merge ONE-AUTHORITY LAW — the conjunct must bake over the EXACT map the
// seed used (the box-as-one-leg buried windows, bakeCorr = the $BOX
// quantifier), never a re-derived map (gatedJoinLegTypes would decompose the
// box into top-level legs keyed by aliases the gathered select does not bind).
// A carried record is a reachability FACT where re-derivation is a
// reachability argument. A nil expr is a decline.
type unnestGather struct {
	expr        expressions.RelationalExpression
	boxLegTypes map[string]bakeLegType
}

// enclosedGatherProbe is the flat select translateFilter's enclosed-gather
// PROBE built for the ORIGINAL join root join, handed down to the dispatch
// (translateEnclosedUnnestGather via translateJoinGather), which returns sel
// for that exact join instead of translating the whole cluster a second time.
// It is consumed by the one translateJoinGather call it is passed to (the
// probe runs immediately before the dispatch on the same tree), so no entry
// can survive a decline elsewhere and be read as a wrong-tree translation.
// This also closes the latent side-state hazard both W5 impl reviews flagged:
// a discarded probe translation re-runs translateRef per leg, which is pure
// ONLY while ordinalEligible bars subquery-bearing legs (a scalar-subquery leg
// would double-append t.scalarSubqueries — the translateUnnestJoin
// call-ordering hazard).
type enclosedGatherProbe struct {
	join *logical.LogicalJoin
	sel  expressions.RelationalExpression
}

// unnestTrailing is the unnestPos for the ROOT form: the unnest follows every
// plain leg in FROM order (`FROM A, B, A.arr AS x`), so the element fields and
// the Explode quantifier append last.
const unnestTrailing = -1

// translateGatheredUnnestCluster builds the flat (N+1)-quantifier select for
// a multi-source lateral unnest. The caller (translateUnnestJoin) has already
// run the FULL classification/validation gauntlet — metadata, CTE/derived
// rejection, array-field typing, chained-unnest guard, alias-collision, and
// AS/AT-distinct rejections — so every input reaching this point is a VALID
// unnest; nil here means DECLINE (the caller falls back to the binary
// name-model path), never an error.
//
// unnestPos is the unnest's FROM position (the number of plain legs BEFORE
// it): the enclosed form (`FROM A, A.arr AS x, B`) places the element
// fields/quantifier mid-list so a `SELECT *` expansion preserves the user's
// FROM order — the seed assert accepts leg runs in any order, and every
// downstream consumer resolves by span offset, not run position.
func (t *cascadesTranslator) translateGatheredUnnestCluster(
	tc translateCtx,
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	innerCorr values.CorrelationIdentifier,
	elementType values.Type,
	unnestPos int,
) unnestGather {
	leftJoin, isJoin := j.Left.(*logical.LogicalJoin)
	if !isJoin {
		return unnestGather{} // single-source outer — the single-source binary seed owns it
	}
	// The left cluster must be a GATED-if-fresh cluster (the enclosure-free
	// probe, side-effect-free Decide — the ordinalEligible pattern): an
	// ungated cluster flows name-model rows the baked collection read cannot
	// consume, so it falls through to the fail-open name-model residual.
	if !t.gatheredLeftClusterGated(tc, leftJoin) {
		return unnestGather{}
	}

	legs, fields, legTypes, ok := t.gatheredClusterLegSeed(tc, leftJoin)
	if !ok {
		return unnestGather{}
	}

	collection, ok := gatheredUnnestCollection(j, u, legTypes)
	if !ok {
		return unnestGather{}
	}

	// Legs translate FRESH (legs of a GATED parent gate
	// independently); the Explode is one more ordinary quantifier, correlated
	// to its owner by the baked collection itself.
	quantifiers, sourceAliases, ok := t.gatheredLegQuantifiers(tc, legs)
	if !ok {
		return unnestGather{}
	}

	// The unnest's FROM position: quantifier index + seed-field offset (the
	// sum of the preceding legs' run widths). Out-of-range = trailing.
	if unnestPos < 0 || unnestPos > len(legs) {
		unnestPos = len(legs)
	}
	fieldsAt := 0
	for i := 0; i < unnestPos; i++ {
		// BINDING-keyed, matching ordinalJoinSeedFields' map — an alias
		// lookup would nil-miss a duplicate leg's entry and panic on .typ
		// (the seed and this consumer must share ONE key discipline).
		fieldsAt += len(legTypes[legs[i].binding].typ.Fields)
	}

	explode, err := unnestExplode(collection, u)
	if err != nil {
		t.setTranslateErr(err)
		return unnestGather{}
	}
	explodeQ := expressions.NamedForEachQuantifier(innerCorr, expressions.InitialOf(explode))
	quantifiers = append(quantifiers[:unnestPos:unnestPos],
		append([]expressions.Quantifier{explodeQ}, quantifiers[unnestPos:]...)...)
	sourceAliases = append(sourceAliases[:unnestPos:unnestPos],
		append([]string{innerCorr.Name()}, sourceAliases[unnestPos:]...)...)

	// Seed RV: the flat ordinal leg runs + the unnest inner fields (the
	// element/ordinal branch shared with the single-source seed) at the
	// unnest's FROM position. The assert runs only for the full-baked shape
	// (AS+AT); the mixed direct-QOV element and the AT-only partial run
	// legitimately skip it — exactly the single-source seed's rule.
	rc, ok := gatheredSeedRecord(fields, fieldsAt, innerCorr, u, elementType)
	if !ok {
		return unnestGather{} // degenerate no-AS/no-AT — name-model residual
	}

	preds := gatheredClusterPreds(j, leftJoin, u, legTypes)

	// RECORD the seed's legTypes for the BOX-outer arm, keyed by the
	// unnest-join node — the WHERE-merge arm bakes the filter's box-leg
	// conjunct over THIS map (the seed and the merge must share one
	// authority: the box select has only 2 quantifiers, indistinguishable by
	// count from the binary name-model select, and a re-derived map would
	// key the box's legs by aliases this select does not bind). Written only
	// on SUCCESS (every decline above returns before this point).
	var boxLegTypes map[string]bakeLegType
	if leftJoin.Kind != logical.JoinInner {
		boxLegTypes = legTypes
	}

	seedSel, err := expressions.NewSelectExpressionWithJoinType(
		rc,
		quantifiers,
		preds,
		sourceAliases,
		expressions.JoinInner,
	)
	if err != nil {
		t.setTranslateErr(err)
		return unnestGather{}
	}
	return unnestGather{expr: seedSel, boxLegTypes: boxLegTypes}
}

// gatheredLeftClusterGated reports whether the left cluster is a GATED-if-fresh
// cluster, probed enclosure-free.
func (t *cascadesTranslator) gatheredLeftClusterGated(tc translateCtx, leftJoin *logical.LogicalJoin) bool {
	d := t.ordinalWedgeGateDecide(tc.withInnerCluster(false), leftJoin)
	return d.Gated
}

// gatheredClusterLegSeed collects the gathered cluster's legs and their ordinal
// seed fields and leg types; ok=false declines.
func (t *cascadesTranslator) gatheredClusterLegSeed(tc translateCtx, leftJoin *logical.LogicalJoin) (
	legs []clusterLeg,
	fields []values.RecordConstructorField,
	legTypes map[string]bakeLegType,
	ok bool,
) {
	if leftJoin.Kind != logical.JoinInner {
		// A non-EXISTS WHERE conjunct on a box leg (unnestBoxLegConjunct): the
		// box gathered as ONE OPAQUE leg still carries a BURIED window for every
		// leaf (addBuriedBakeWindows: bakeCorr = the $BOX quantifier), so a
		// BAKEABLE conjunct (pre-verified metadata-only: every box-leg ref
		// resolves in its buried window's leafTyp, no subquery values) is
		// ADMITTED — the WHERE-merge arm bakes it over this seed's RECORDED
		// legTypes (the seed⟺merge one-authority law; the record is written at
		// the tail below). Only an UNBAKEABLE verdict (EXISTS path,
		// subquery-carrying, unresolvable ref) declines — correct-or-loud: a shape
		// with a surviving non-ordinal lowering takes it; an enclosed outer box,
		// whose anchored seed was deleted, is LOUD-rejected downstream (never a
		// silent wrong-rows plan). (The gathered path is
		// unreachable under EXISTS — translateUnnestJoin gates it on
		// !unnestUnderExistential — so a non-None verdict here always reflects a
		// plain non-EXISTS WHERE.)
		if tc.unnestBoxLegConjunct == boxConjUnbakeable {
			return nil, nil, nil, false
		}
		// A gated OUTER box as the unnest's left: the box is ONE OPAQUE leg —
		// its legs are never gathered into the flat inner select (the flat
		// seed has no arm for null-supplying roles; the box quantifier
		// carries them, and its buried leaves stay addressable through the
		// buried bake windows). The unnest is the user's own INNER comma
		// lateral over the box: a null-supplying owner's NULL array explodes
		// to zero rows and drops that padded row — Java's Explode-over-NULL
		// spec (RecordQueryExplodePlan: null collection → List.of()), not
		// a LEFT violation.
		legs = []clusterLeg{clusterLegOf(leftJoin, false)}
	} else {
		legs = t.legsOfGatedJoin(leftJoin)
	}
	fields, legTypes, _ = t.ordinalJoinSeedFields(tc, legs)
	if fields == nil {
		return nil, nil, nil, false // a leg untranslatable — same decline rule as the seed
	}

	// EVERY dup column name GATHERS via the RAW seed (NO decline, NO wrap) — shared ACROSS
	// legs (the bare-twin `FROM A, B, A.arr AS x` with A,B both carrying `k`; the box-buried
	// cross-leg `FROM (A FULL C), B, C.arr AS x` with buried A.k dup-named with scan B.k) OR
	// twice WITHIN ONE box's concat (a `(A FULL B)` box carrying both A.k and B.k). Each
	// buried leaf gets its OWN [Offset,Width) window (buriedLegBounds / finalizeSeedWindows,
	// recursing through nested boxes), so a QUALIFIED read routes to its own SLOT, not
	// first-match, uniformly through every outer operator — SELECT / WHERE / GROUP BY /
	// ORDER BY / DISTINCT / cross-leg predicate / buried-element predicate (the qualifier-
	// honoring authority). A within-box dup's DOUBLY-NULL-fill (both same-named leaves NULL
	// on OPPOSITE unmatched rows) resolves through the FULL-NULL substrate, discriminated by
	// disjoint value sets. A BARE ambiguous reference (`SELECT k`, `GROUP BY k`) errors 42702
	// at semantic analysis BEFORE the translator, so only qualified reads reach here — NO dup
	// shape declines. A positional wrap is NOT needed and is actively WRONG: its bare
	// pass-through key first-matches a qualified dup column, dropping every row of
	// `WHERE B.k=200`. (The former declineBoxDup gate — cross-leg-to-box, then within-box —
	// is fully retired; both classes gather uniformly on the same buried-leaf-window +
	// FULL-NULL substrate.)
	// A GROUPED gather (underAggregate) UN-COLLAPSES to the raw per-leg seed (below)
	// — no name-keyed wrap — and the ancestor GROUP-BY POSITIONALLY BAKES its keys /
	// operands over it (translateAggregate: OrdinalSeedLegWindows for leg columns,
	// element-anywhere including the MID-LIST split-run; fieldValueReferencesInner for
	// the element). The grouped bare-twin's qualified dup keys route by slot (not
	// first-match), and the outer WHERE bakes for free (bakeGatedJoinPredicates fires
	// on the SelectExpression). This retires the collapse AND the ALIAS.COL name keys
	// (the name-model residue).
	return legs, fields, legTypes, true
}

// gatheredUnnestCollection builds the Explode's collection: baked at its
// owning leg's window, or the bound collection itself when an enclosing query
// owns it; ok=false declines.
func gatheredUnnestCollection(
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	legTypes map[string]bakeLegType,
) (values.Value, bool) {
	// The OWNING source: the legTypes map IS the owner index — a PLAIN leg's
	// own window keyed by its binding (== UPPER alias for the FROM-order
	// first match; a later duplicate's minted binding is unreachable by
	// name), and every BURIED leaf of a box leg via its buried window
	// (bakeCorr = the box quantifier, leafOffset = the leaf's slot in the
	// concat). The collection bakes at the WINDOW: ofOrdinal(QOV(corr,
	// window type), leafOffset + arrIdx) — for a plain leg that degenerates
	// to the old leg-local bake verbatim (offset 0, own type, own binding).
	owner, _, array := boundUnnestCollection(u)
	if owner == nil {
		return nil, false
	}
	// A collection an enclosing query owns reads no leg of this cluster: the
	// Explode is correlated to the outer query by the bound collection itself
	// (unnestSeedCollection). Any other foreign owner declines.
	collection := u.CorrelatedCollection
	if !unnestOwnedByLeft(j.Left, u) && !u.EnclosingOwner {
		return nil, false
	}
	if unnestOwnedByLeft(j.Left, u) {
		seg0 := owner.Correlation().Name()
		ownerWindow, isOwner := legTypes[seg0]
		if !isOwner || ownerWindow.typ == nil || ownerWindow.leafTyp == nil {
			return nil, false
		}
		ownerCorr := seg0
		if ownerWindow.bakeCorr != "" {
			ownerCorr = unicode15.ToUpperString(ownerWindow.bakeCorr)
		}
		ownerQOV, err := values.NewQuantifiedObjectValue(values.NamedCorrelationIdentifier(ownerCorr), ownerWindow.typ)
		if err != nil {
			return nil, false
		}
		collection = resolveBoundSeedCollection(ownerQOV, u, ownerWindow.leafOffset, false)
	}
	if collection == nil {
		return nil, false
	}
	if !collection.Type().Equals(array) {
		return nil, false
	}
	return collection, true
}

// gatheredLegQuantifiers translates each leg fresh into its own ForEach
// quantifier and source alias; ok=false declines.
func (t *cascadesTranslator) gatheredLegQuantifiers(tc translateCtx, legs []clusterLeg) ([]expressions.Quantifier, []string, bool) {
	legTc := tc.withInnerCluster(false)
	quantifiers := make([]expressions.Quantifier, 0, len(legs)+1)
	sourceAliases := make([]string, 0, len(legs)+1)
	for _, leg := range legs {
		ref := t.translateRef(legTc, leg.op)
		if ref == nil {
			return nil, nil, false
		}
		quantifiers = append(quantifiers, expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier(leg.binding), ref,
		))
		sourceAliases = append(sourceAliases, leg.binding)
	}
	return quantifiers, sourceAliases, true
}

// gatheredSeedRecord builds the seed RV: the flat ordinal leg runs + the unnest
// inner fields at the unnest's FROM position (fieldsAt); ok=false declines.
func gatheredSeedRecord(
	fields []values.RecordConstructorField,
	fieldsAt int,
	innerCorr values.CorrelationIdentifier,
	u *logical.LogicalUnnest,
	elementType values.Type,
) (*values.RecordConstructorValue, bool) {
	innerFields, fullBaked, ok := unnestSeedInnerFields(innerCorr, u, elementType)
	if !ok {
		return nil, false
	}
	fields = append(fields[:fieldsAt:fieldsAt],
		append(innerFields, fields[fieldsAt:]...)...)
	rc := values.NewRawRecordConstructorValue(fields...)
	if fullBaked {
		values.AssertOrdinalJoinSeed(rc)
	}
	return rc, true
}

// gatheredClusterPreds collects the flat select's predicates, baked over the
// seed's legTypes.
func gatheredClusterPreds(
	j, leftJoin *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	legTypes map[string]bakeLegType,
) []predicates.QueryPredicate {
	// Predicates: the cluster root's OWN ON conjunct (gatherInnerClusterPreds
	// deliberately skips its argument's own ON — "the root's own ON is the
	// caller's") + the nested inner joins' ON conjuncts + the unnest join's
	// (a comma join carries none itself, but the ROTATION parks every
	// collected enclosed-spine conjunct here), cross-leg conjuncts baked
	// through the same legTypes the seed used. The root ON may reference the
	// ELEMENT/ordinal alias (that is WHY the rotation parks it at the root),
	// so it takes rewriteUnnestPredicate — the WHERE merge arm's exact
	// treatment: the Explode flows a bare scalar (no-AT) or `_0`/`_1` fields,
	// and an unrewritten `FieldValue(QOV(EL), "EL")` evaluates NIL, silently
	// dropping or misfiltering every row (review finding, pinned). The
	// LEFT-cluster ONs cannot reference the element (SQL scope: bound after
	// them) and stay unrewritten.
	var preds []predicates.QueryPredicate
	// INNER root only: an inner cluster root's ON is WHERE-equivalent and the
	// gather (via gatherInnerClusterPreds' "the root's own ON is the caller's"
	// contract) must hoist it here. A NON-inner root is the class-1 OPAQUE
	// OUTER box: its ON is the outer join's GATING condition, already carried
	// inside the box leg's own translation — hoisting it too would re-apply it
	// as a flat-select filter and silently convert LEFT to INNER (the padded
	// row's NULL-supplied columns fail the re-applied ON and the row drops).
	if leftJoin.Kind == logical.JoinInner {
		if qp, isQP := leftJoin.OnPredicate.(predicates.QueryPredicate); isQP && qp != nil {
			preds = append(preds, qp)
		}
	}
	if j.OnPredicate != nil {
		if qp, isQP := j.OnPredicate.(predicates.QueryPredicate); isQP {
			preds = append(preds, rewriteUnnestPredicate(qp, u))
		}
	}
	// INNER root only — the SAME opaque-box barrier as the ON-hoist guard
	// above, for the NESTED cluster ONs. A non-inner root is the class-1
	// opaque OUTER box; its whole internal predicate spine (e.g. the nested
	// inner cluster ON of `SRC LEFT JOIN (AUX JOIN AUX2 ON x.XID = y.YID)`)
	// is already enforced inside the box leg's own translation. Re-collecting
	// those here and re-applying them flat over the box's NULL-padded rows
	// fails on the null-supplied slots and silently drops the preserved row
	// (LEFT→INNER — the ON-hoist bug's twin). Only an INNER root's nested ONs
	// are WHERE-equivalent and belong on the flat select.
	if leftJoin.Kind == logical.JoinInner {
		preds = append(preds, gatherInnerClusterPreds(leftJoin)...)
	}
	preds = bakeGatedJoinPredicates(preds, legTypes)
	return preds
}

// gatherLegsWithBuriedUnnest walks j's direct inner-join spine collecting the
// PLAIN legs (FROM order), every nested ON conjunct, and exactly ONE buried
// unnest (a nested `Join(L, Unnest)` — the `FROM A, A.arr AS x, B` enclosed
// class). ok=false when there is no unnest or more than one — the caller then
// leaves the original tree to today's paths. A NON-INNER (or existential-
// rider) nested join is NOT a decline: the walk absorbs that whole subtree as
// ONE OPAQUE plain leg (never decomposing across it), which is exactly what
// makes rotating the remaining inner legs safe — an unnest buried UNDER such
// a subtree is invisible here and stays on the residual path.
func gatherLegsWithBuriedUnnest(j *logical.LogicalJoin) (plainLegs []logical.LogicalOperator, preds []predicates.QueryPredicate, uLeft logical.LogicalOperator, u *logical.LogicalUnnest, unnestPos int, ok bool) {
	ok = true
	var walk func(op logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		if !ok {
			return
		}
		nj, isJoin := op.(*logical.LogicalJoin)
		if !isJoin || nj.Kind != logical.JoinInner {
			plainLegs = append(plainLegs, op)
			return
		}
		if un, isUn := nj.Right.(*logical.LogicalUnnest); isUn {
			if u != nil {
				ok = false // a second unnest — out of scope (chained/multi)
				return
			}
			walk(nj.Left)
			u = un
			uLeft = nj.Left
			unnestPos = len(plainLegs) // FROM position: legs before it are walked
			if qp, isQP := nj.OnPredicate.(predicates.QueryPredicate); isQP && qp != nil {
				preds = append(preds, qp)
			}
			return
		}
		walk(nj.Left)
		walk(nj.Right)
		if qp, isQP := nj.OnPredicate.(predicates.QueryPredicate); isQP && qp != nil {
			preds = append(preds, qp)
		}
	}
	walk(j)
	if !ok || u == nil {
		return nil, nil, nil, nil, 0, false
	}
	return plainLegs, preds, uLeft, u, unnestPos, true
}

// rotateEnclosedUnnest probes the ENCLOSED unnest class (`FROM A, A.arr AS x,
// B` — the unnest join buried as a LEG of a larger inner cluster) and, when
// it classifies, ROTATES the cluster to the root form
// translateGatheredUnnestCluster owns: Join(Join(plain legs, FROM order),
// Unnest). The rotation is inner-join-equivalent — the lateral dependency
// needs only the owner in scope, and every collected ON conjunct rides the
// rebuilt ROOT's OnPredicate (a conjunct may reference the ELEMENT/ordinal
// alias, `... INNER JOIN B ON B.K = EL`, which is only in scope at the flat
// select the builder folds the root ON into; an ON-free left also keeps the
// gate probe on the pure comma cluster case).
//
// The classification is MINIMAL and fail-open (ok=false — the caller keeps
// the ORIGINAL tree, whose residual path still produces the faithful
// diagnostics), mirroring translateUnnestJoin's gauntlet with DECLINES
// instead of errors. Seed-field order places the element LAST (not at its
// FROM position) — observable only via SELECT-*-over-multi-source, which
// cannot plan today (a known follow-on fix, not yet implemented).
func (t *cascadesTranslator) rotateEnclosedUnnest(j *logical.LogicalJoin) (rebuilt *logical.LogicalJoin, u *logical.LogicalUnnest, elementType values.Type, unnestPos int, ok bool) {
	if t.md == nil || j.Kind != logical.JoinInner {
		return nil, nil, nil, 0, false
	}
	if _, rootUnnest := j.Right.(*logical.LogicalUnnest); rootUnnest {
		return nil, nil, nil, 0, false // the root form — translateUnnestJoin owns it
	}
	plainLegs, preds, uLeft, u, unnestPos, gok := gatherLegsWithBuriedUnnest(j)
	if !gok || len(plainLegs) < 2 {
		return nil, nil, nil, 0, false
	}

	_, _, array := boundUnnestCollection(u)
	if array == nil {
		return nil, nil, nil, 0, false
	}
	elementType = array.ElementType

	if containsLateralUnnest(uLeft) {
		return nil, nil, nil, 0, false
	}

	newLeft := plainLegs[0]
	for _, leg := range plainLegs[1:] {
		newLeft = logical.NewJoin(newLeft, leg, logical.JoinInner, "")
	}
	if _, isLJ := newLeft.(*logical.LogicalJoin); !isLJ {
		return nil, nil, nil, 0, false
	}

	if unnestCorrelationReject(newLeft, u) != nil {
		return nil, nil, nil, 0, false
	}

	var onPred predicates.QueryPredicate
	if len(preds) > 0 {
		onPred = preds[0]
		if len(preds) > 1 {
			onPred = predicates.NewAnd(preds...)
		}
	}
	return logical.NewJoinWithPredicate(newLeft, u, logical.JoinInner, onPred), u, elementType, unnestPos, true
}

// translateEnclosedUnnestGather is the dispatch for the enclosed unnest
// class: rotate (rotateEnclosedUnnest), then hand the root form to the
// shared gathered builder. Fail-open — nil falls back to the caller's
// name-model paths.
func (t *cascadesTranslator) translateEnclosedUnnestGather(tc translateCtx, j *logical.LogicalJoin, probe *enclosedGatherProbe) expressions.RelationalExpression {
	if tc.inInnerCluster || tc.unnestUnderExistential {
		return nil
	}
	// The translateFilter probe already built this select — use it instead of
	// translating the cluster a second time.
	if probe != nil && probe.join == j {
		return probe.sel
	}
	rebuilt, u, elementType, unnestPos, ok := t.rotateEnclosedUnnest(j)
	if !ok {
		return nil
	}
	return t.translateGatheredUnnestCluster(tc, rebuilt, u, unnestSourceCorrelation(u), elementType, unnestPos).expr
}
