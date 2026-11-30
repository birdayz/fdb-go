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

// admitExistentialGather is the admission predicate for the
// under-EXISTS box unnest — metadata-only, computed PRE-translation (a decline
// is never poisoned by translation side state). See the
// unnestExistentialGatherOK field doc: a non-INNER
// LEFT/RIGHT box at verdict ∈ {None, Bakeable} is admitted (a None shape's
// merge is a no-op; a Bakeable box-leg conjunct bakes over the gather's
// recorded legTypes at the EXISTS merge site). FULL rides the certified binary
// seed (already producer-free) until FULL+Bakeable is supported.
func (t *cascadesTranslator) admitExistentialGather(join *logical.LogicalJoin, f *logical.LogicalFilter, verdict boxConjVerdict) bool {
	if len(f.ExistsSubqueries) == 0 {
		return false
	}
	// MULTI-ESQ admission: the gathered wrap `[ForEach(seed), ∃, ∃]` peels in
	// PartitionSelectRule to a NestedLoopJoin, which drops the seed's windowed
	// layout. The INNER-flat-cluster seed and the LEFT/RIGHT/FULL BOX seed BOTH
	// physicalize this way — for the box, translateUnnestExistsFilter's
	// multiEsqPeelBox arm bakes each existential correlation positionally at plan
	// time (the E-1a authority) so the peel keeps ∃ with the seed rather than
	// stranding a leg-relative name ref. So every box kind admits multi-esq below.
	// FULL rides the same peel; only FULL+None SINGLE-esq stays on the certified
	// binary seed (already producer-free).
	multiEsq := len(f.ExistsSubqueries) > 1
	// No inner/outer scope collision — a colliding unminted inner alias would
	// get refs meaning the INNER row baked onto the outer window (silent wrong
	// rows); the binary seed already declines on this, the gather must too.
	if t.unnestExistsScopeCollision {
		return false
	}
	// Shape arm: box or INNER flat cluster left.
	bj, isBoxJoin := join.Left.(*logical.LogicalJoin)
	if !isBoxJoin {
		return false
	}
	switch bj.Kind {
	case logical.JoinLeft, logical.JoinRight:
		// A multi-esq LEFT/RIGHT box is admitted: its `[seed, ∃, ∃]` wrap peels via
		// PartitionSelectRule to a NestedLoopJoin, and the translator BAKES each
		// existential correlation positionally at plan time (the multiEsqPeelBox arm
		// in translateUnnestExistsFilter), so the peel keeps ∃ with the seed instead
		// of stranding a leg-relative name ref.
		return verdict == boxConjNone || verdict == boxConjBakeable
	case logical.JoinInner:
		// E-1a: the INNER flat N-way cluster under EXISTS. Its existential
		// correlation leg refs are BAKED alias-aware in the translator (over the
		// gathered seed's OrdinalSeedLegWindows), NOT left leg-relative for the
		// executor hoist — the INNER cluster physicalizes to a NestedLoopJoin whose
		// result value drops the windowed layout, so the hoist recovers 0 windows
		// (the box physicalizes to a FlatMap that keeps it). Verdict-None only.
		// An aggregate over this gather ORDINALIZES, but ONLY the DIRECT shape (see the
		// under-aggregate gate above): E-1a's former blanket decline masked a nil-seedQOV
		// bug, not an NLJ limit. gatheredSeedBakeContext peels the single existential wrapper
		// to reach the seed's element slot + leg windows, so COUNT(X)/SUM(A.K)/GROUP BY bake
		// correctly. A CTE/DISTINCT-WRAPPED aggregate qualifies its group keys with the
		// wrapper alias (unbakeable over the seed windows), so the direct-gate declines it to
		// name-model (correct rows) rather than partial-baking a silent collapse.
		// E-1b: a Bakeable leg conjunct (`… A.K = 100 AND EXISTS(…)`) is
		// admitted too — it bakes IN-SELECT over the re-derivable gatedJoinLegTypes
		// (the WHERE-path channel), not the box's recorded machinery. Unbakeable
		// stays name-model (correct-or-loud).
		// INNER flat cluster: multi-esq is ADMITTED — the gathered wrap physicalizes
		// via the existential peel (pinned by the box multi-EXISTS-gather FDB
		// integration tests).
		return verdict == boxConjNone || verdict == boxConjBakeable
	default: // FULL: only a Bakeable box-leg conjunct gathers; FULL+None
		// stays on the certified binary seed (already producer-free).
		if multiEsq {
			// A multi-esq FULL box gathers like LEFT/RIGHT: its wrap peels to NLJ
			// and the existential correlations bake positionally at plan time
			// (multiEsqPeelBox). FULL+None single-esq stays on the certified binary
			// seed, but a multi-esq FULL peels the same as LEFT/RIGHT.
			return verdict == boxConjNone || verdict == boxConjBakeable
		}
		return verdict == boxConjBakeable
	}
}

// translateUnnestExistsFilter composes a lateral array UNNEST in the FROM list
// with a WHERE EXISTS (`SELECT v FROM t, t.arr AS v WHERE [v > 100 AND] EXISTS
// (…)`). The unnest stays its OWN FlatMap-over-Explode (it CANNOT be flattened
// into the existential peel's binary NLJ — a correlated Explode in a
// plain NLJ materializes its inner once against an unbound context and yields no
// rows). The composition is therefore NESTED:
//
//		FlatMap(outer = <unnest FlatMap, WHERE-on-element folded into the Explode>,
//		        inner = FirstOrDefault(EXISTS subplan) | residual existential filter)
//
//	  - The unnest leg lowers via translateUnnestJoin (the SAME path the non-EXISTS
//	    unnest uses — no duplicated lowering). A WHERE that references the unnest's
//	    AS/AT column is rewritten (rewriteUnnestPredicate) and MERGED into the
//	    unnest SelectExpression — IDENTICAL to translateFilter's non-EXISTS
//	    unnest+WHERE merge — so the NLJ rule pushes it into the inner Explode filter
//	    (Java's `EXPLODE … | FILTER …`). Without the fold the element predicate
//	    would land on the OUTER scan, where the unnest column does not exist
//	    (silently dropping every row).
//	  - The existential semi-join wraps that unnest reference via the shared
//	    buildExistentialSelect. The non-EXISTS predicate is already folded into the
//	    unnest ref, so the existential filter passed down carries ONLY the EXISTS
//	    subqueries + their correlation predicates (Predicate cleared) — never
//	    re-applying the element filter at the wrong (outer) level.
//
// RFC-142 (P2b).
func (t *cascadesTranslator) translateUnnestExistsFilter(
	f *logical.LogicalFilter,
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
) expressions.RelationalExpression {
	unnestExpr, gatheredHere := t.translateUnnestExistsLeg(f, join, u)
	if unnestExpr == nil {
		return nil
	}

	// Fold the NON-EXISTS WHERE predicates into the unnest SelectExpression,
	// rewriting unnest-column references to what the inner Explode flows — the
	// IDENTICAL merge translateFilter performs for a non-EXISTS unnest+WHERE. Only
	// the non-EXISTS parts (splitNonExistsPredicates) are merged here; the EXISTS
	// predicate stays out of the unnest select (it references the existential alias,
	// which the unnest select does not bind) and is threaded by the existential
	// select below.
	nonExists := splitNonExistsPredicates(f.Predicate)
	if len(nonExists) > 0 {
		merged, ok := t.foldUnnestExistsNonExists(join, u, unnestExpr, nonExists, gatheredHere)
		if !ok {
			return nil
		}
		unnestExpr = merged
	}
	// Record hygiene (B2-B): a verdict-None gather writes a box-leg record no
	// merge above read (nonExists was empty) — discard it so a shared-node
	// double-reference can never bake over a stale record. A Bakeable merge
	// already consumed (deleted) it above, so this is then a no-op.
	if gatheredHere && t.unnestGatherBoxLegTypes != nil {
		delete(t.unnestGatherBoxLegTypes, join)
	}

	innerRef := expressions.InitialOf(unnestExpr)
	existsSubqueries, ok := t.rebaseUnnestExistsSubqueries(f, join, u, unnestExpr)
	if !ok {
		return nil
	}

	// The unnest ref now owns the WHERE-on-element; the existential select must
	// thread ONLY the EXISTS predicate(s) — the ExistentialValuePredicate /
	// NOT(ExistentialValuePredicate) marker that drives the residual semi-join
	// filter (QOV IS NOT NULL / IS NULL) in the NLJ rule. The NON-EXISTS parts are
	// already folded into the unnest ref above; re-applying them here (above the
	// FlatMap) would push the element filter onto the outer scan where the unnest
	// column does not exist. Carry ONLY the existential markers in the synthesized
	// filter's Predicate. The existential's outer correlation is sourceAlias(join)
	// = the unnest's AS/AT alias, which is what the unnest SelectExpression flows up.
	existsPreds := extractExistsPredicates(f.Predicate)
	existsOnly := &logical.LogicalFilter{
		Input:            join,
		Predicate:        andOf(existsPreds),
		ExistsSubqueries: existsSubqueries,
		ScalarSubqueries: f.ScalarSubqueries,
	}
	return t.buildExistentialSelect(existsOnly, innerRef, nil)
}

// translateUnnestExistsLeg lowers the unnest leg of translateUnnestExistsFilter
// and reports whether the existential gather ran for it. The translator state
// the lowering reads is saved and restored here.
func (t *cascadesTranslator) translateUnnestExistsLeg(
	f *logical.LogicalFilter,
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
) (expressions.RelationalExpression, bool) {
	// Lower the unnest leg (validates the array field; records a faithful
	// diagnostic + returns nil for an invalid unnest, e.g. AT-on-a-non-array).
	// unnestUnderExistential is set so unnestExistsSeedSafe applies the single-alias
	// SCOPE gate: a single-source unnest under EXISTS ordinalizes
	// (takes the ordinal seed) and leaves the EXISTS correlation LEG-RELATIVE for the
	// executor's positional rebase. A MULTI-ALIAS outer stays name-model.
	outerAliases := outerBoundAliases(join.Left)
	prevCollision := t.unnestExistsScopeCollision
	t.unnestExistsScopeCollision = existsInnerScopeCollidesOuter(f.ExistsSubqueries, outerAliases)
	prevOuterConj := t.unnestBoxLegConjunct
	prevGatherOK := t.unnestExistentialGatherOK
	// Classify the box-leg conjunct (metadata-only, mirroring
	// the non-EXISTS WHERE-merge arm in translateFilter) and compute the gather admission. A
	// verdict-None LEFT/RIGHT box (single esq — a multi-esq box wrap strands, no
	// collision) takes the gathered ordinal cluster; the INNER cluster gathers at any
	// esq count; everything else keeps the name-model binary seed, where a box-leg
	// conjunct resolves via qualified keys.
	verdict := boxConjNone
	if nonExistsConjunctRefsOuterLeg(f.Predicate, outerAliases) {
		verdict = boxConjUnbakeable
		if bj, isBoxJoin := join.Left.(*logical.LogicalJoin); isBoxJoin {
			// E-1b: an INNER flat cluster's leg conjunct classifies via
			// the flat arm (top-level leg windows); a box's via the box arm (buried
			// leaves). Both feed admitExistentialGather's Bakeable admission.
			if bj.Kind == logical.JoinInner {
				verdict = t.classifyFlatLegConjunct(bj, u, f.Predicate)
			} else {
				verdict = t.classifyBoxLegConjunct(bj, u, f.Predicate)
			}
		}
	}
	t.unnestBoxLegConjunct = verdict
	t.unnestExistentialGatherOK = t.admitExistentialGather(join, f, verdict)
	prevUnderExist := t.unnestUnderExistential
	t.unnestUnderExistential = true
	unnestExpr := t.translateUnnestJoin(join, u)
	t.unnestUnderExistential = prevUnderExist
	t.unnestExistsScopeCollision = prevCollision
	t.unnestBoxLegConjunct = prevOuterConj
	gatheredHere := t.unnestExistentialGatherOK
	t.unnestExistentialGatherOK = prevGatherOK
	return unnestExpr, gatheredHere
}

// foldUnnestExistsNonExists merges the non-EXISTS WHERE conjuncts into the unnest
// SelectExpression; ok is false when the composition declines.
func (t *cascadesTranslator) foldUnnestExistsNonExists(
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	unnestExpr expressions.RelationalExpression,
	nonExists []predicates.QueryPredicate,
	gatheredHere bool,
) (expressions.RelationalExpression, bool) {
	sel, ok := unnestExpr.(*expressions.SelectExpression)
	if !ok {
		return nil, false
	}
	merged := append([]predicates.QueryPredicate{}, sel.GetPredicates()...)
	merged, ok = t.mergeUnnestExistsConjuncts(join, u, sel, merged, nonExists, gatheredHere)
	if !ok {
		return nil, false
	}
	return t.exactSelectWithJoinType(
		sel.GetResultValue(),
		sel.GetQuantifiers(),
		merged,
		sel.GetSourceAliases(),
		sel.GetJoinType(),
	), true
}

// mergeUnnestExistsConjuncts appends the baked or rebased non-EXISTS conjuncts to
// merged, choosing the arm by how the unnest's gather ran.
func (t *cascadesTranslator) mergeUnnestExistsConjuncts(
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	sel *expressions.SelectExpression,
	merged []predicates.QueryPredicate,
	nonExists []predicates.QueryPredicate,
	gatheredHere bool,
) ([]predicates.QueryPredicate, bool) {
	// An ADMITTED Bakeable box conjunct bakes over the
	// gather's RECORDED legTypes — the FUNCTIONAL twin of the non-EXISTS
	// WHERE-merge arm's record handling in translateFilter, with EXISTS-context adaptations (the gatheredHere
	// guard — EXISTS admission can hold while the gather was
	// enclosure-skipped, which the WHERE path has no gate for — and the
	// multi-`nonExists`-pred iteration appending to `merged`). The gather recorded its box-leg types;
	// each conjunct bakes onto its buried window
	// (ofOrdinal(QOV($BOX), leafOffset+idx)), consume-once (delete on read
	// so a shared-node retranslation whose gather declined can never bake
	// over a stale record), with the predicateRefsBuriedLeg loud assert
	// behind it (the verdict guaranteed bakeability; a survivor would
	// strand as a silent-NULL name read — loud internal error instead).
	bj, isInnerCluster := join.Left.(*logical.LogicalJoin)
	isInnerCluster = isInnerCluster && bj.Kind == logical.JoinInner
	// Element-rewritten non-EXISTS conjuncts — the shared input BOTH gathered-bake
	// arms fold; only the legTypes differ (box RECORDED vs INNER RE-DERIVED).
	rewritten := make([]predicates.QueryPredicate, 0, len(nonExists))
	for _, p := range nonExists {
		rewritten = append(rewritten, rewriteUnnestPredicate(p, u))
	}
	// seedWindowed: the gather ACTUALLY ran and produced the positional ordinal seed
	// (vs an ANCHORED name-model binary seed — the gather was prevEnclosure-skipped
	// while EXISTS admission still held). The box arm gets this proof for free from
	// its recorded map (written only when the gather ran); the INNER arm re-derives
	// its windows, so it MUST check the seed directly — else it bakes the conjunct
	// over an anchored seed and the leg ref strands unbound → 0 rows (review-caught:
	// the enclosed-CTE-leg regression, this cluster used as a name-model CTE leg).
	seedWindowed, _ := windowedOrdinalSeed(sel)
	if isSpineLink(join.Left, u) {
		// A spine link's select is the chained one, exactly as without the
		// EXISTS beside these conjuncts.
		for _, p := range rewritten {
			baked, ok := t.chainedSpineConjunct(join, sel, p)
			if !ok {
				return nil, false
			}
			merged = append(merged, baked)
		}
	} else if recorded, hasRecord := t.unnestGatherBoxLegTypes[join]; hasRecord && gatheredHere {
		delete(t.unnestGatherBoxLegTypes, join)
		toMerge, drift := bakeGatedJoinPredicatesChecked(rewritten, recorded)
		if drift {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeInternalError,
				"box-leg conjunct reference survived the merge bake unbaked (verdict/bake drift)"))
			return nil, false
		}
		merged = append(merged, toMerge...)
	} else if isInnerCluster && gatheredHere && seedWindowed {
		// E-1b: an ADMITTED INNER flat cluster (verdict None or a
		// Bakeable leg conjunct) whose gather PRODUCED THE WINDOWED SEED bakes the
		// conjunct IN-SELECT over the cluster's leg windows — RE-DERIVED on the spot
		// via gatedJoinLegTypes (the WHERE path's channel), NOT the box's
		// recorded/consume-once machinery: the flat cluster's top-level legs are
		// re-derivable, so no record is needed. A conjunct on the ELEMENT rides
		// rewriteUnnestPredicate (no leg ref, so the bake leaves it, its element
		// already rewritten). The seedWindowed guard is load-bearing: without it an
		// enclosure-skipped anchored seed bakes the conjunct over unbound legs.
		legTypes := t.gatedJoinLegTypes(bj)
		toMerge, drift := bakeGatedJoinPredicatesChecked(rewritten, legTypes)
		// Safety net (CORRECT-or-name-model): the classifier guaranteed Bakeable, but
		// bakeGatedJoinPredicatesChecked reports a should-bake leg ref that failed to
		// positionally resolve (verdict/bake drift — FLAT or buried, the E-1b twin of
		// E-1a's unnestExistsRefSurvivesUnbaked). Decline to the name-model binary
		// path (correct today); the box loud-errors because it already consumed its
		// record, but E-1b always has a name-model fallback, so decline-to-correct is
		// the better disposition. (predicateRefsBuriedLeg alone was inert for a
		// flat-leg survivor — review-caught.)
		if drift {
			return nil, false
		}
		merged = append(merged, toMerge...)
	} else {
		// Anchored name-model seed (not admitted / no record): the
		// multi-source outer-leg rebase translateFilter applies — a
		// non-EXISTS WHERE on an outer-leg column of a ≥2-prior-source
		// unnest references QOV(A), which the inner Explode does not bind;
		// rebase it to the qualified `A.c` key off the merged outer QOV.
		// RFC-142. This is the correct and now ONLY domain of the
		// name-keyed rebase.
		mergedCorr := values.NamedCorrelationIdentifier(sourceBinding(join.Left))
		outerLegs := unnestOuterLegAliases(join.Left, mergedCorr)
		mergedType, _ := sel.GetResultValue().Type().(*values.RecordType)
		for _, p := range nonExists {
			rebased, ok := rebaseUnnestOuterLegPredicate(rewriteUnnestPredicate(p, u), outerLegs, mergedCorr, mergedType, values.UnnestLegMintSiteAnchoredNonExists)
			if !ok {
				return nil, false
			}
			merged = append(merged, rebased)
		}
	}
	return merged, true
}

// unnestExistsRebase is the state the EXISTS correlation rebase of
// translateUnnestExistsFilter shares across its predicate channels.
type unnestExistsRebase struct {
	join               *logical.LogicalJoin
	unnestExpr         expressions.RelationalExpression
	mergedCorr         values.CorrelationIdentifier
	outerLegs          map[string]struct{}
	seedWindowed       bool
	ordMergedType      *values.RecordType
	windowlessSeedType *values.RecordType
	planTimeBake       bool
	innerElementSlots  map[string]int
	spineElements      func(predicates.QueryPredicate) (predicates.QueryPredicate, bool)
}

// rebaseUnnestExistsSubqueries rebases every EXISTS subquery's correlation onto
// the unnest FlatMap's merged row; ok is false when the composition declines.
func (t *cascadesTranslator) rebaseUnnestExistsSubqueries(
	f *logical.LogicalFilter,
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	unnestExpr expressions.RelationalExpression,
) ([]logical.ExistsSubquery, bool) {
	env := t.newUnnestExistsRebase(f, join, u, unnestExpr)
	existsSubqueries := f.ExistsSubqueries
	if len(env.outerLegs) > 0 && env.mergedCorr.Name() != "" {
		existsSubqueries = make([]logical.ExistsSubquery, len(f.ExistsSubqueries))
		for i, esq := range f.ExistsSubqueries {
			rebasedEsq, ok := t.rebaseUnnestExistsBuried(env, esq)
			if !ok {
				return nil, false
			}
			rebasedEsq, ok = t.rebaseUnnestExistsJoinPredicate(env, rebasedEsq)
			if !ok {
				return nil, false
			}
			existsSubqueries[i] = rebasedEsq
		}
	}
	return existsSubqueries, true
}

// newUnnestExistsRebase derives the seed layout facts the rebase channels route on.
func (t *cascadesTranslator) newUnnestExistsRebase(
	f *logical.LogicalFilter,
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	unnestExpr expressions.RelationalExpression,
) *unnestExistsRebase {
	// P2a (silent-wrong): an EXISTS subquery whose residual
	// correlation references the ORIGINAL OUTER TABLE (`EXISTS (SELECT 1 FROM U
	// WHERE U.V > T1.ID)` — the residual `T1.ID`) — NOT the unnest element/ordinal.
	// buildCorrelatedExists resolved `T1.ID` against the outer scope's REAL table
	// source T1, so its JoinPredicate carries FieldValue{ID, Child:QOV(T1)}. But the
	// existential's outer here is the UNNEST FlatMap, whose merged output row is
	// bound under sourceAlias(join) (= the unnest's AS/AT alias VAL), NOT under T1.
	// So at execution the residual's QOV(T1) is unbound → `U.V > NULL` is false for
	// every row → ALL rows silently dropped. The unnest FlatMap output anchors the
	// outer leg's columns under BOTH bare (ID) and qualified (T1.ID) keys
	// (the executor's mergeRows, now the sole authority), exactly as a non-unnest
	// `WHERE EXISTS` correlates to its FROM source. Rebase every EXISTS subquery's
	// JoinPredicate so a reference to an outer-table leg alias (outerBoundAliases of
	// join.Left, e.g. T1) reads the qualified T1.ID key off the unnest FlatMap's
	// merged binding (QOV(unnestAlias)) — the same outer-leg-to-merged rebase the
	// real-JOIN+EXISTS path performs (rebaseOuterLegRefsToMerged). A residual
	// referencing the unnest ELEMENT (VAL) is bound by the FlatMap already (the
	// P2c path) and is left untouched: it is NOT an outer-table-leg alias.
	// RFC-142.
	mergedCorr := values.NamedCorrelationIdentifier(sourceBinding(join))
	outerLegs := outerBoundAliases(join.Left)
	// The EXISTS correlation's outer-leg refs, routed by whether
	// the seed carries executor WINDOWS, checked DIRECTLY (not proxied through
	// !rc.AnchoredJoin):
	//   - WINDOWED ordinal seed (mixed no-AT → 1 outer window, fully-baked AS+AT →
	//     2 windows; accept-equivalent to the executor's ordinalJoinSpans): leave the
	//     refs LEG-RELATIVE. The executor's below-FOD hoist rebases each inner-residual
	//     outer ref POSITIONALLY — one layout authority, no translator prediction.
	//   - otherwise (an ANCHORED name-model seed — a MULTI-ALIAS outer or an
	//     inner-scope collision; a non-RC/non-Select unnest; or the unreachable
	//     windowless-ordinal seed): rebase to the qualified "LEG.COL" key. Every
	//     REACHABLE non-anchored seed IS windowed, so this equals !rc.AnchoredJoin
	//     today — but the direct window check keeps the routing correct-or-name-model
	//     (never a positional ref over a windowless row) if a windowless ordinal seed
	//     ever becomes reachable, rather than silently mis-routing it leg-relative.
	seedWindowed := false
	var ordMergedType *values.RecordType
	// A windowless ORDINAL seed — a record element, whose bare whole-object slot
	// states no executor window — still flows a positional row: an outer-leg ref
	// bakes at plan time over the seed's own row, where a name key would read
	// nothing. Element refs stay leg-relative; the FlatMap binds the element.
	var windowlessSeedType *values.RecordType
	if s, ok := unnestExpr.(*expressions.SelectExpression); ok {
		seedWindowed, ordMergedType = windowedOrdinalSeed(s)
		if _, isRC := s.GetResultValue().(*values.RecordConstructorValue); isRC && !seedWindowed {
			windowlessSeedType, _ = s.GetResultValue().Type().(*values.RecordType)
		}
	}
	// E-1a: a windowed INNER flat cluster (admitted by
	// admitExistentialGather) bakes BOTH the JoinPredicate channel AND the buried
	// (esq.Plan) channel alias-aware in the translator — the hoist cannot recover
	// the NLJ's dropped windows. The element-slot map is the seed's own layout.
	lj, isInnerLJ := join.Left.(*logical.LogicalJoin)
	isInnerCluster := seedWindowed && isInnerLJ && lj.Kind == logical.JoinInner
	// A MULTI-esq box (LEFT/RIGHT/FULL) is admitted to the gather but,
	// unlike a single-esq box, its `[seed, ∃, ∃]` wrap goes through the existential
	// PEEL (PartitionSelectRule) → NestedLoopJoin, which DROPS the windowed layout
	// exactly like the INNER cluster. The executor's below-FOD hoist can then no
	// longer recover the windows, so a LEG-RELATIVE JoinPredicate would strand
	// unbound (the box+seed lost in a mis-peel). The correlation must therefore be
	// BAKED positionally at plan time — the same E-1a authority the INNER cluster
	// uses — which also gives the peel a proper sibling-quantifier correlation edge
	// (∃ → seed), so the peel keeps each existential with the seed. A SINGLE-esq box
	// stays a FlatMap that keeps the layout, so it stays leg-relative (hoist rebases).
	multiEsqPeelBox := seedWindowed && isInnerLJ && lj.Kind != logical.JoinInner && len(f.ExistsSubqueries) > 1
	planTimeBake := isInnerCluster || multiEsqPeelBox
	var innerElementSlots map[string]int
	if planTimeBake {
		innerElementSlots = unnestSeedElementSlots(unnestExpr)
	}
	spineElements := t.unnestExistsSpineElements(join, u, unnestExpr, mergedCorr)
	return &unnestExistsRebase{
		join:               join,
		unnestExpr:         unnestExpr,
		mergedCorr:         mergedCorr,
		outerLegs:          outerLegs,
		seedWindowed:       seedWindowed,
		ordMergedType:      ordMergedType,
		windowlessSeedType: windowlessSeedType,
		planTimeBake:       planTimeBake,
		innerElementSlots:  innerElementSlots,
		spineElements:      spineElements,
	}
}

// unnestExistsSpineElements returns the element re-root applied before any leg
// rebase; the identity unless the unnest is a spine link.
func (t *cascadesTranslator) unnestExistsSpineElements(
	join *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	unnestExpr expressions.RelationalExpression,
	mergedCorr values.CorrelationIdentifier,
) func(predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
	// Over a spine, the merged row holds every link's element in one
	// whole-object slot: those refs re-root through the spine's layout before
	// any leg rebase reads the row by column name.
	spineElements := func(p predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
		return p, true
	}
	if isSpineLink(join.Left, u) {
		spineType, _ := unnestExpr.GetResultValue().Type().(*values.RecordType)
		spineElements = func(p predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
			return t.rebaseSpineElementRefs(p, join, mergedCorr, spineType)
		}
	}
	return spineElements
}

// rebaseUnnestExistsBuried rebases the external reads inside one EXISTS
// subquery's child WHERE; ok is false when the composition declines.
func (t *cascadesTranslator) rebaseUnnestExistsBuried(env *unnestExistsRebase, esq logical.ExistsSubquery) (logical.ExistsSubquery, bool) {
	// Rebase external reads inside the child WHERE, including mixed
	// inner/outer predicates; FirstOrDefault must see the filtered input.
	if lf, isLF := esq.Plan.(*logical.LogicalFilter); isLF &&
		len(lf.ExistsSubqueries) == 0 && len(lf.ScalarSubqueries) == 0 && lf.Predicate != nil {
		rebase := func(original predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
			return t.rebaseUnnestExistsBuriedPredicate(env, original)
		}
		rebased, ok := rebase(lf.Predicate)
		if !ok {
			return esq, false
		}
		esq, ok = rebaseExistsInputPredicates(esq, rebase)
		if !ok {
			return esq, false
		}
		esq.Plan = &logical.LogicalFilter{
			Input:                      lf.Input,
			Predicate:                  rebased,
			PredicateText:              lf.PredicateText,
			ExistsSubqueries:           lf.ExistsSubqueries,
			ScalarSubqueries:           lf.ScalarSubqueries,
			CorrelatedScalarSubqueries: lf.CorrelatedScalarSubqueries,
		}
	}
	return esq, true
}

// rebaseUnnestExistsBuriedPredicate rebases one predicate inside an EXISTS child
// WHERE, routed by how the unnest seed carries its leg layout.
func (t *cascadesTranslator) rebaseUnnestExistsBuriedPredicate(env *unnestExistsRebase, original predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
	original, ok := env.spineElements(original)
	if !ok {
		return nil, false
	}
	var rebased predicates.QueryPredicate
	armCensus := values.Census()
	if armCensus != nil {
		armCensus.UnnestLegMintBranchReached(values.UnnestLegMintSiteBuriedNotWindowed)
	}
	if env.planTimeBake {
		if armCensus != nil {
			armCensus.UnnestLegMintArm(values.UnnestLegMintSiteBuriedNotWindowed, values.UnnestLegMintArmPlanTimeBake)
		}
		// E-1a: a BURIED outer-only predicate over the INNER cluster (or a
		// multi-esq peel box) may reference a leg OR the ELEMENT (`… WHERE
		// X = 7` — an outer-only conjunct with no inner-table ref that
		// buildCorrelatedExists keeps here, review-caught). Bake BOTH
		// channels + the safety net.
		baked, ok := t.bakeInnerExistsPredicateOrdinal(original, env.join.Left, env.innerElementSlots, env.ordMergedType, env.outerLegs, env.mergedCorr)
		if !ok {
			return nil, false
		}
		rebased = baked
	} else if env.seedWindowed {
		if armCensus != nil {
			armCensus.UnnestLegMintArm(values.UnnestLegMintSiteBuriedNotWindowed, values.UnnestLegMintArmOrdinalTwin)
		}
		baked, ok := rebaseUnnestOuterLegPredicateOrdinal(original, t.ordinalLegType(env.join.Left), env.ordMergedType, env.outerLegs, env.mergedCorr)
		if !ok {
			// CORRECT-or-LOUD: an outer ref the seed's outer leg type
			// cannot map is never a valid correlation — decline the
			// whole composition rather than ship a half-baked tree.
			return nil, false
		}
		// The buried conjunct may ALSO reference the unnest ELEMENT
		// (`EXISTS (… WHERE MA.C = X)` — outer-only relative to the
		// EXISTS inner, mixing a leg ref and the element). Below the
		// FOD only the merged outer row is bound, so the element ref
		// must bake to its seed slot exactly like the leg refs —
		// unbaked it read an unbound correlation, the comparison
		// went NULL, and EXISTS silently dropped every row (R5m/R5n).
		baked = bakeUnnestElementRefOrdinal(baked, unnestSeedElementSlots(env.unnestExpr), env.mergedCorr, env.ordMergedType)
		if unnestExistsRefSurvivesUnbaked(baked, env.outerLegs, env.mergedCorr) {
			// The safety net (the E-1a floor): a surviving outer/element
			// ref would mis-resolve silently — decline instead.
			return nil, false
		}
		rebased = baked
	} else if env.windowlessSeedType != nil {
		if armCensus != nil {
			armCensus.UnnestLegMintArm(values.UnnestLegMintSiteBuriedNotWindowed, values.UnnestLegMintArmOrdinalTwin)
		}
		baked, ok := t.bakeWindowlessSeedLegRefs(original, env.join.Left, env.windowlessSeedType, env.outerLegs, env.mergedCorr)
		if !ok {
			return nil, false
		}
		rebased = baked
	} else {
		if armCensus != nil {
			armCensus.UnnestLegMintArm(values.UnnestLegMintSiteBuriedNotWindowed, values.UnnestLegMintArmName)
		}
		var ok bool
		rebased, ok = rebaseUnnestOuterLegPredicate(original, env.outerLegs, env.mergedCorr, env.ordMergedType, values.UnnestLegMintSiteBuriedNotWindowed)
		if !ok {
			return nil, false
		}
	}
	return rebased, true
}

// rebaseUnnestExistsJoinPredicate rebases one EXISTS subquery's JoinPredicate
// channel; ok is false when the composition declines.
func (t *cascadesTranslator) rebaseUnnestExistsJoinPredicate(env *unnestExistsRebase, esq logical.ExistsSubquery) (logical.ExistsSubquery, bool) {
	// The JoinPredicate channel: name-model rebase for an anchored seed;
	// leg-relative for a windowed BOX ordinal seed (the executor's below-FOD
	// hoist rebases it positionally — RULE-level, unlike the buried refs).
	// For a windowed INNER flat CLUSTER (E-1a) the hoist CANNOT recover the
	// windows — the cluster physicalizes to a NestedLoopJoin whose result
	// value drops the windowed layout (the box keeps it via a FlatMap) — so
	// the translator BAKES the leg ref alias-aware over the seed's windows
	// here, exactly as the buried refs above (ordinalSlotInLegWindow resolves
	// each dup-named leg's own slot).
	var spineOK bool
	if esq.JoinPredicate, spineOK = env.spineElements(esq.JoinPredicate); !spineOK {
		return esq, false
	}
	jpCensus := values.Census()
	if jpCensus != nil {
		jpCensus.UnnestLegMintBranchReached(values.UnnestLegMintSiteJoinPredNotWindowed)
	}
	if env.windowlessSeedType != nil {
		if jpCensus != nil {
			jpCensus.UnnestLegMintArm(values.UnnestLegMintSiteJoinPredNotWindowed, values.UnnestLegMintArmOrdinalTwin)
		}
		baked, ok := t.bakeWindowlessSeedLegRefs(esq.JoinPredicate, env.join.Left, env.windowlessSeedType, env.outerLegs, env.mergedCorr)
		if !ok {
			return esq, false
		}
		esq.JoinPredicate = baked
	} else if !env.seedWindowed {
		if jpCensus != nil {
			jpCensus.UnnestLegMintArm(values.UnnestLegMintSiteJoinPredNotWindowed, values.UnnestLegMintArmName)
		}
		var ok bool
		esq.JoinPredicate, ok = rebaseUnnestOuterLegPredicate(esq.JoinPredicate, env.outerLegs, env.mergedCorr, env.ordMergedType, values.UnnestLegMintSiteJoinPredNotWindowed)
		if !ok {
			return esq, false
		}
	} else if env.planTimeBake {
		if jpCensus != nil {
			jpCensus.UnnestLegMintArm(values.UnnestLegMintSiteJoinPredNotWindowed, values.UnnestLegMintArmPlanTimeBake)
		}
		// Bake the existential correlation's LEG refs (alias-aware, dup-named
		// disambiguation) AND the ELEMENT ref (`EEV.VK = X` — the merged
		// corr's own slot, only merged-corr/bare refs, NOT an inner-table
		// QOV with the same col name) onto the merged QOV, with the safety
		// net. Correct-or-loud decline → name-model binary path.
		baked, ok := t.bakeInnerExistsPredicateOrdinal(esq.JoinPredicate, env.join.Left, env.innerElementSlots, env.ordMergedType, env.outerLegs, env.mergedCorr)
		if !ok {
			return esq, false
		}
		esq.JoinPredicate = baked
	} else if jpCensus != nil {
		// The windowed, non-plan-time-bake fall-through: this channel rebases
		// NOTHING and leaves the refs leg-relative for the executor's below-FOD
		// hoist. Recorded so the branch's arms PARTITION — without it a zero on
		// the name arm cannot be told from a branch nothing reaches.
		jpCensus.UnnestLegMintArm(values.UnnestLegMintSiteJoinPredNotWindowed, values.UnnestLegMintArmLegRelative)
	}
	return esq, true
}
