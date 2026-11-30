// Portions derived from FoundationDB Record Layer (FieldValue.java,
// QueryVisitor.java, SelectExpression.java, QuantifiedObjectValue.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// bakeLegType is one gated-join leg's predicate-bake entry: the leg's flowed
// type (the baked QOV's type — the flat concat for a box leg) plus the BAKE
// WINDOW bare names resolve within. A box leg is NAMED after its rightmost
// LEAF (sourceAlias), so a bare reference `b.col` addressing the box alias
// means THAT LEAF's column: the name lookup must run against the leaf's own type
// at its concat offset, never across the whole concat — an earlier leg carrying
// the same name makes a whole-concat lookup ambiguous, and it declines rather
// than picking one, so the ref never reaches its leaf at all. For a
// plain (non-join) leg the window IS the whole type at offset 0.
type bakeLegType struct {
	typ        *values.RecordType // the leg's flowed type (the baked QOV's type)
	leafOffset int                // the leaf's column offset within typ
	leafTyp    *values.RecordType // the leaf's own type (== typ for plain legs)
	// bakeCorr is the correlation the baked reference binds to when it
	// DIFFERS from the referenced alias: a BURIED leg of a clustered box leg
	// has no quantifier of its own — the box's single quantifier is named by
	// its RIGHTMOST leaf (the sourceBinding convention), so every other
	// buried leaf bakes onto that correlation at its own offset within the
	// box concat. Empty = the referenced alias itself (every top-level leg
	// and the rightmost leaf).
	bakeCorr string
}

// legBakeWindow resolves a leg's bake window: the rightmost LEAF's offset and
// own type, recursing through gated join boxes exactly as sourceAlias recurses
// to the name (legsOfGatedJoin's last leg IS sourceAlias's j.Right chain, for
// both gathered inner clusters and FULL box legs). nil leafTyp when a
// sub-leg's columns are underivable — the caller then omits the entry and the
// references stay lazy (sound by the load-bearing lazy invariant).
func (t *cascadesTranslator) legBakeWindow(tc translateCtx, op logical.LogicalOperator) (int, *values.RecordType) {
	j := gatedLegBox(op)
	if j == nil {
		return 0, t.ordinalLegType(tc, op)
	}
	legs := t.legsOfGatedJoin(j)
	offset := 0
	for _, leg := range legs[:len(legs)-1] {
		cols := t.ordinalLegColumns(tc, leg.op)
		if cols == nil {
			return 0, nil
		}
		offset += len(cols)
	}
	subOffset, leafTyp := t.legBakeWindow(tc, legs[len(legs)-1].op)
	if leafTyp == nil {
		return 0, nil
	}
	return offset + subOffset, leafTyp
}

// gatedJoinLegTypes builds the predicate-bake legTypes map (UPPER alias →
// bakeLegType) for a GATED join from its GATHERED legs — the exact pairing the
// seed's quantifiers use. Deriving it from the binary root's two operands is
// WRONG for a nested-binary cluster: sourceAlias(join-operand) recurses to the
// buried RIGHTMOST table while ordinalLegType(join-operand) is the whole
// subtree's concat, so a bake would pin a single table's reference to a
// concat-relative ordinal (out of range at runtime). A leg
// with an empty alias or an undeciphered type is simply absent: its references
// stay lazy, which is sound (the load-bearing lazy invariant).
func (t *cascadesTranslator) gatedJoinLegTypes(tc translateCtx, j *logical.LogicalJoin) map[string]bakeLegType {
	legs := t.legsOfGatedJoin(j)
	legTypes := make(map[string]bakeLegType, len(legs))
	for _, leg := range legs {
		entry, ok := t.legBakeEntry(tc, leg)
		if !ok {
			continue
		}
		// Keyed by the BINDING correlation name (== UPPER alias for every
		// non-duplicate leg; the parser-minted id for a later duplicate —
		// using the alias directly here would let two duplicate legs collide
		// on the same map key).
		legTypes[leg.binding] = entry
		// A CLUSTERED box leg buries sources whose references bake onto the
		// BOX quantifier at each buried leaf's offset within the concat —
		// the same registration the seed's own legTypes get in
		// ordinalJoinSeedFields. Without it a WHERE conjunct naming a
		// buried source stays lazy at the box select and grandchild-binds.
		if bj := gatedLegBox(leg.op); bj != nil {
			t.addBuriedBakeWindows(tc, bj, leg.binding, entry.typ, 0, legTypes)
		}
	}
	return legTypes
}

// legBakeEntry is the ONE derivation of a leg's predicate-bake entry, shared by
// the seed builder and by gatedJoinLegTypes, which used to derive it separately.
//
// The type here is the leg's OWN row, NOT null-extended, even when the leg is
// null-supplying. That is deliberate and it is the half of the outer-join
// nullability story that is easy to get backwards: a baked predicate is
// evaluated INSIDE the join's loop, against a row of that leg that is present by
// construction, and it binds through the executor's edge channel, which declares
// the child plan's own (non-nullable) row. The null-extension belongs to the
// join's OUTPUT, where the seed's quantifier carries it — see the caller.
//
// ok=false when the leg has no binding or its columns are underivable; the
// caller then omits the entry and its references stay lazy, which is sound by
// the load-bearing lazy invariant.
func (t *cascadesTranslator) legBakeEntry(tc translateCtx, leg clusterLeg) (bakeLegType, bool) {
	if leg.binding == "" {
		return bakeLegType{}, false
	}
	typ := t.ordinalLegType(tc, leg.op)
	if typ == nil {
		return bakeLegType{}, false
	}
	leafOffset, leafTyp := t.legBakeWindow(tc, leg.op)
	if leafTyp == nil {
		return bakeLegType{}, false
	}
	return bakeLegType{typ: typ, leafOffset: leafOffset, leafTyp: leafTyp}, true
}

// gatherInnerClusterPreds collects every nested inner join's ON predicate in
// the gathered cluster (the root's own ON is the caller's — translateJoin
// already extracts it), post-order so a deterministic pred order rides the
// seed select.
func gatherInnerClusterPreds(j *logical.LogicalJoin) []predicates.QueryPredicate {
	var preds []predicates.QueryPredicate
	var walk func(op logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		nj, isJoin := op.(*logical.LogicalJoin)
		if !isJoin || nj.Kind != logical.JoinInner {
			return
		}
		if _, isUnnest := nj.Right.(*logical.LogicalUnnest); isUnnest {
			return
		}
		walk(nj.Left)
		walk(nj.Right)
		if nj.OnPredicate != nil {
			if qp, ok := nj.OnPredicate.(predicates.QueryPredicate); ok {
				preds = append(preds, qp)
			}
		}
	}
	walk(j.Left)
	walk(j.Right)
	return preds
}

// translateGatheredInnerCluster builds the FLAT N-quantifier select for a
// gated inner cluster with nested direct joins (Java's aligned translation
// shape): one ForEach quantifier per gathered leg in FROM order, the flat
// N-leg ordinal seed RC, and the union of every nested join's ON predicates
// with cross-leg conjuncts baked. Legs translate ENCLOSED (their own nested
// content — derived bodies etc. — is inside this cluster). extraPreds
// carries WHERE conjuncts a caller folds INTO the cluster (the existential
// wrap passes the filter's non-EXISTS conjuncts so a comma-join's
// `b.aid=a.id` is baked/pushed exactly as an ON predicate — the SARG-preserving
// position). nil for the plain translateJoin dispatch.
func (t *cascadesTranslator) translateGatheredInnerCluster(tc translateCtx, j *logical.LogicalJoin, legs []clusterLeg, extraPreds []predicates.QueryPredicate) expressions.RelationalExpression {
	// Legs of a GATED parent translate FRESH: a leg's own inner joins gate
	// independently and SelectMergeRule composes the leg's ordinal RV into
	// this parent via translateValueCorrelations + the fuse arm — Java's
	// model. (Enclosure poisoning survives only for the few name-model
	// parents still standing: the residual unnest compositions and ungated
	// correlated-scalar outers — recursive-CTE REFERENCE joins gate ordinal,
	// and gated existential selects take the ordinal rebase.)
	legTc := tc.withInnerCluster(false)
	quantifiers := make([]expressions.Quantifier, 0, len(legs))
	sourceAliases := make([]string, 0, len(legs))
	for _, leg := range legs {
		ref := t.translateRef(legTc, leg.op)
		if ref == nil {
			return nil
		}
		quantifiers = append(quantifiers, expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier(leg.binding), ref,
		))
		sourceAliases = append(sourceAliases, leg.binding)
	}

	var preds []predicates.QueryPredicate
	if j.OnPredicate != nil {
		if qp, ok := j.OnPredicate.(predicates.QueryPredicate); ok {
			preds = append(preds, qp)
		}
	}
	preds = append(preds, gatherInnerClusterPreds(j)...)
	preds = append(preds, extraPreds...)

	resultValue, legTypes := t.buildOrdinalJoinResultValue(tc, legs)
	if resultValue == nil {
		// A leg's columns are not derivable (catalog-free nil-md path) —
		// untranslatable, same rule as the binary seed.
		return nil
	}
	preds = bakeGatedJoinPredicates(preds, legTypes)

	selectExpr, err := expressions.NewSelectExpressionWithJoinType(
		resultValue,
		quantifiers,
		preds,
		sourceAliases,
		expressions.JoinInner,
	)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	return selectExpr
}

// buildOrdinalJoinResultValue builds the gated 2-way join's result value: the
// raw RC of ofOrdinalNumber references over the two legs' typed QOVs, in
// DECLARATION order (the caller passes rvLeft/rvRight — `SELECT *` column
// order follows the SQL FROM order, not the RIGHT-join execution swap; the
// executor binds legs by ALIAS, so RC leg order is independent of cursor
// outer/inner roles). Returns nil when a leg is untranslatable (same rule as
// the anchored seed). The seed shape is asserted loud
// (values.ValidateOrdinalJoinSeedForLegs checks every declared input, including
// zero-width legs).
// The returned legTypes map (UPPER alias → bakeLegType) feeds
// bakeGatedJoinPredicates at the seed and the WHERE-merge site.
func (t *cascadesTranslator) buildOrdinalJoinResultValue(tc translateCtx, legs []clusterLeg) (values.Value, map[string]bakeLegType) {
	fields, legTypes, owners := t.ordinalJoinSeedFields(tc, legs)
	if fields == nil {
		return nil, nil
	}
	rc := values.NewRawRecordConstructorValue(fields...)
	if err := values.ValidateOrdinalJoinSeedForLegs(rc, owners); err != nil {
		t.setTranslateErr(err)
		return nil, nil
	}
	return rc, legTypes
}

// ordinalJoinSeedFields builds the flat ordinal leg runs + the predicate-bake
// legTypes map WITHOUT constructing/asserting the RC — the gathered-unnest
// seed composes these outer runs with the unnest inner-leg fields (whose
// mixed/partial shapes legitimately skip AssertOrdinalJoinSeed) before
// deciding on the assert. nil fields = a leg is untranslatable (same decline
// rule as the seed).
func (t *cascadesTranslator) ordinalJoinSeedFields(tc translateCtx, legs []clusterLeg) ([]values.RecordConstructorField, map[string]bakeLegType, []values.QuantifiedObjectValue) {
	fields := make([]values.RecordConstructorField, 0)
	owners := make([]values.QuantifiedObjectValue, 0, len(legs))
	legTypes := make(map[string]bakeLegType, len(legs))
	for _, leg := range legs {
		entry, ok := t.legBakeEntry(tc, leg)
		if !ok {
			return nil, nil, nil
		}
		typ := entry.typ
		// BINDING-keyed: == UPPER alias for every non-duplicate leg; the
		// parser-minted id for later duplicates keeps the map and the QOV
		// correlations collision-free. The BAKE type stays the leg's own row
		// (see legBakeEntry); only the seed's own quantifier below carries the
		// outer-join null-extension.
		legTypes[leg.binding] = entry
		// A CLUSTERED box leg buries sources whose references must bake onto
		// the BOX's quantifier at each buried leg's offset within the box
		// concat — Java's collapseLeftSideOperators + rewireQov-by-ordinal
		// analog. Without these entries predicateLegAliases counts a
		// cross-leg conjunct spanning a buried source (`c.a_id = a.id` over
		// `(A⋈B) LEFT C`) as single-leg and leaves a grandchild-correlated
		// lazy reference on the box select. Registered from the same
		// not-null-extended row as the leg's own entry, for the same reason.
		if bj := gatedLegBox(leg.op); bj != nil {
			t.addBuriedBakeWindows(tc, bj, leg.binding, typ, 0, legTypes)
		}
		if leg.nullSupplying {
			// The outer-join null side: the QOV's RECORD TYPE goes nullable
			// (Java's type.withNullability(true) at the pull-up; the verify
			// keys on the QOV's result type). Column types stay their own; the
			// record-level bit is what the executor's null-leg build and the
			// metadata nullability read. WithNullability, NOT NewRecordType: a
			// CLUSTERED null-supplying leg concatenates its buried legs'
			// columns positionally and duplicate bare names legitimately
			// survive (the same rule as ordinalLegType's own construction); the
			// constructor's duplicate check is for name-addressed types.
			typ = values.WithNullability(typ, true).(*values.RecordType)
		}
		qov, err := values.NewQuantifiedObjectValue(values.NamedCorrelationIdentifier(leg.binding), typ)
		if err != nil {
			return nil, nil, nil
		}
		owners = append(owners, qov)
		for i := range typ.Fields {
			// This is the one purpose boundary that mints the physical seed's
			// top-level positional references. Ordinary resolved FieldValues are
			// deliberately unpinned; feeding those into the seed would make the
			// translator claim a layout contract it never recorded and trips the
			// loud seed invariant below.
			resolved, err := values.ResolveOrdinalSeedField(qov, i)
			if err != nil {
				return nil, nil, nil
			}
			fv, ok := values.AsFieldValue(resolved)
			if !ok {
				return nil, nil, nil
			}
			fields = append(fields, values.RecordConstructorField{Name: fv.DisplayName(), Value: fv})
		}
	}
	return fields, legTypes, owners
}

// addBuriedBakeWindows registers a bake window for every leaf buried inside a
// clustered box leg: binding → {the box's flowed concat type, the leaf's
// cumulative offset within it, the leaf's own type, the box quantifier's
// correlation (boxCorr — the rightmost-leaf binding the box's QOV is named
// by)}. Nested gated boxes recurse with the
// SAME boxCorr and cumulative offset — everything within the box leg binds
// to its single quantifier. The rightmost leaf's own-keyed entry (written by
// the caller) is preserved (first-writer wins). An underivable sub-leg stops
// the walk — its references stay lazy (the load-bearing lazy invariant).
func (t *cascadesTranslator) addBuriedBakeWindows(tc translateCtx, j *logical.LogicalJoin, boxCorr string, boxTyp *values.RecordType, base int, legTypes map[string]bakeLegType) {
	off := base
	for _, sub := range t.legsOfGatedJoin(j) {
		subTyp := t.ordinalLegType(tc, sub.op)
		if subTyp == nil {
			return
		}
		if sj := gatedLegBox(sub.op); sj != nil {
			t.addBuriedBakeWindows(tc, sj, boxCorr, boxTyp, off, legTypes)
		} else if _, exists := legTypes[sub.binding]; !exists && sub.binding != "" {
			legTypes[sub.binding] = bakeLegType{typ: boxTyp, leafOffset: off, leafTyp: subTyp, bakeCorr: boxCorr}
		}
		off += len(subTyp.Fields)
	}
}

// bakeGatedJoinPredicates rewrites a gated join's CROSS-LEG predicates so
// direct leg references — lazy `FieldValue(QOV(leg), col)`, bare (non-dotted)
// names — become BAKED `ofOrdinalNumber(typedQOV(leg), idx)`: eager
// (quantifier, field ordinal) resolution for the predicates the join loop
// itself evaluates.
//
// Only predicates referencing BOTH legs are baked: a SINGLE-LEG predicate is
// pushdown fodder (PushFilterBelowJoinRule / SARG extraction move it into the
// leg's own select — including NAME-MODEL legs like aggregate boxes whose
// rows carry no positional; a baked node there is a loud
// BakedNameContextError — the live catch that guards a CTE-aggregate join
// leg from being mis-baked). Lazy single-leg predicates are SOUND wherever
// they land by the load-bearing lazy invariant itself: they evaluate against
// ONE leg's row and nothing re-types a leg between plan-finalize and eval —
// pushdown moves the predicate, never the leg's type. Cross-leg predicates
// cannot be pushed below either leg (they need both), so they stay in the
// join select where the per-leg binder context resolves them.
//
// References that are not direct leg columns (dotted names, outer
// correlations, columns absent from the leg type, already-baked nodes) pass
// through untouched. Shares the exact predicate-walk spine the planner rules
// use (predicates.ReplaceValues).
func bakeGatedJoinPredicates(preds []predicates.QueryPredicate, legTypes map[string]bakeLegType) []predicates.QueryPredicate {
	out, _ := bakeGatedJoinPredicatesChecked(preds, legTypes)
	return out
}

// bakeGatedJoinPredicatesChecked is bakeGatedJoinPredicates plus a DRIFT signal: the
// bool is true iff a leg ref the bake ATTEMPTED (a ≥2-leg or buried conjunct, past
// the per-conjunct lazy gate) could not be positionally resolved — its leg carries no
// bakeable window, or the leaf window has no such field. The classifier pre-verifies
// the same unique-name resolution before admitting, so drift is unreachable via
// production SQL today; it is
// the safety net the gathered-merge arms decline (INNER) / loud-error (box) on,
// guarding against a future classifier/bake divergence that would otherwise strand a
// leg ref as a silent-NULL name read (0 rows). A SINGLE-LEG non-buried ref is left
// lazy (it never reaches bake), so it is NOT drift — predicateRefsBuriedLeg alone
// caught only BURIED survivors, inert for a flat-leg drift (review-caught).
func bakeGatedJoinPredicatesChecked(preds []predicates.QueryPredicate, legTypes map[string]bakeLegType) ([]predicates.QueryPredicate, bool) {
	if len(preds) == 0 || len(legTypes) == 0 {
		return preds, false
	}
	drift := false
	bake := func(v values.Value) values.Value {
		key, isRef := legRef(v)
		if !isRef {
			return v
		}
		legType, isLeg := legTypes[key]
		if !isLeg {
			return v // a foreign correlation — the classifier's domain, not a bake miss
		}
		if legType.typ == nil || legType.leafTyp == nil {
			drift = true // a should-bake leg has no positional window
			return v
		}
		fv, _ := values.AsFieldValue(v) // legRef confirmed the exact view
		// Resolve the ROOT column within the leg's BAKE WINDOW (the rightmost
		// leaf for a box leg — the alias names that leaf), then offset into
		// the leg's flowed concat. Resolving over the whole concat instead would
		// meet an earlier leg's duplicate name and decline, stranding the ref.
		idx, suffix, resolved := legRefRootInWindow(fv, legType.leafTyp)
		if !resolved {
			drift = true // the leaf window has no such root — verdict/bake drift
			return v
		}
		// The baked node's correlation takes the LEG-ALIAS CASE the gather
		// minted (UPPER via sourceAlias — the one case authority): legRef
		// already uppercased it, but emitting the reference's ORIGINAL case
		// would let a baked node's correlation diverge from the quantifier it
		// must bind to — downstream classification compares correlations
		// exactly, and a case-mismatched ON conjunct would silently classify
		// as deeply-correlated instead (unreachable via production SQL,
		// which uppercases upstream; pinned white-box).
		bakeCorr := key
		if legType.bakeCorr != "" {
			// A BURIED leg: the reference binds the box's quantifier —
			// named by its rightmost leaf — not the buried alias, which has
			// no quantifier at this select.
			bakeCorr = unicode15.ToUpperString(legType.bakeCorr)
		}
		typedQOV, err := values.NewQuantifiedObjectValue(
			values.NamedCorrelationIdentifier(bakeCorr), legType.typ,
		)
		if err != nil {
			drift = true
			return v
		}
		path := make([]int, 0, 1+len(suffix))
		path = append(path, legType.leafOffset+idx)
		path = append(path, suffix...)
		baked, err := values.ResolveFieldOrdinals(typedQOV, path)
		if err != nil || baked.Type() == nil || !baked.Type().Equals(fv.ResultType()) {
			drift = true
			return v
		}
		return baked
	}
	// Bake per CONJUNCT: a top-level AND is split by the partition/pushdown
	// rules later, so the cross-leg test must apply to each conjunct
	// independently (`c.id = sub.id AND sub.cnt > 1` — the first bakes, the
	// second is single-leg pushdown fodder and stays lazy).
	var bakeConjuncts func(p predicates.QueryPredicate) predicates.QueryPredicate
	bakeConjuncts = func(p predicates.QueryPredicate) predicates.QueryPredicate {
		if and, isAnd := p.(*predicates.AndPredicate); isAnd {
			changed := false
			newSubs := make([]predicates.QueryPredicate, len(and.SubPredicates))
			for i, s := range and.SubPredicates {
				newSubs[i] = bakeConjuncts(s)
				if newSubs[i] != s {
					changed = true
				}
			}
			if !changed {
				return p
			}
			return predicates.NewAnd(newSubs...)
		}
		if predicateLegAliases(p, legTypes) < 2 && !predicateRefsBuriedLeg(p, legTypes) {
			return p // single-leg TOP-LEVEL or leg-free: stays lazy (pushdown-safe)
		}
		return predicates.ReplaceValues(p, bake)
	}
	out := make([]predicates.QueryPredicate, len(preds))
	for i, p := range preds {
		out[i] = bakeConjuncts(p)
	}
	return out, drift
}

// legRef returns the upper-case correlation of an unpinned FieldValue over a QOV.
// Frontier pins, not path arity, prevent rebaking references to an already-composed row.
func legRef(v values.Value) (string, bool) {
	fv, isFV := values.AsFieldValue(v)
	if !isFV || fv.Path().IsFrontierPinned() {
		return "", false
	}
	qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
	if !isQOV {
		return "", false
	}
	return unicode15.ToUpperString(qov.Correlation().Name()), true
}

// legRefRootInWindow resolves a leg reference's ROOT column within one leg
// BAKE WINDOW, returning its ordinal in that window and the accessors the
// reference still has to travel INSIDE it (empty for a flat reference).
//
// THE ROOT IS NAMED BY THE RESOLVED PATH, NEVER BY fv.Field, and that
// distinction is the whole reason this is a function. A FUSED nested node is
// DISPLAY-named after its LEAF (RFC-231: one name, and no consumer may key on
// it), so `m.n.sk` renders as `SK` — which routinely names a REAL FLAT COLUMN of
// the same leg. Resolving the display name then lands on that flat column: a
// valid ordinal into a real field of the wrong type, which no ordinal check can
// reject because an ordinal does not fail the way an unresolvable name does.
// MEASURED, on `nt(id, sk, n gst)` with `gst(sk, …)`: keying on fv.Field
// resolved `m.n.sk` to the top-level `SK` at ordinal 1 instead of `N` at
// ordinal 2.
//
// RFC-232 resolves the nested case from the exact path view. The root accessor
// supplies both its display name and carried source ordinal; this helper accepts
// the window only when the unique field lookup and that ordinal agree, then
// carries the remaining ordinal suffix unchanged. A flat reference follows the
// same path: its sole accessor is both root and leaf.
//
// Both the bake and the gather-admission verdict call this, so a verdict cannot
// say "resolves" about a different column than the bake reads.
func legRefRootInWindow(fv values.FieldValue, window *values.RecordType) (int, []int, bool) {
	if fv == nil || window == nil {
		return 0, nil, false
	}
	path := fv.Path()
	root, ok := path.Accessor(0)
	if !ok {
		return 0, nil, false
	}
	rootName, hasName := root.DisplayName()
	if !hasName {
		return 0, nil, false
	}
	idx, found := window.FieldIndexUnique(rootName)
	if !found {
		return 0, nil, false
	}
	if root.Ordinal() != idx {
		return 0, nil, false
	}
	ordinals := path.Ordinals()
	return idx, append([]int(nil), ordinals[1:]...), true
}

// predicateLegAliases counts how many DISTINCT gated-join leg aliases a predicate's
// value trees reference directly (bare unbaked FieldValues over a leg QOV — the same
// references the bake rewrites; see legRef).
func predicateLegAliases(p predicates.QueryPredicate, legTypes map[string]bakeLegType) int {
	seen := make(map[string]struct{}, 2)
	predicates.ReplaceValues(p, func(v values.Value) values.Value {
		if key, ok := legRef(v); ok {
			if _, isLeg := legTypes[key]; isLeg {
				seen[key] = struct{}{}
			}
		}
		return v
	})
	return len(seen)
}

// predicateRefsBuriedLeg reports whether a predicate references a BURIED box leg
// (a legType with bakeCorr != "" — the buried leaf has NO quantifier of its own;
// the box's single quantifier, named by its rightmost leaf, holds its slot). Such a
// reference MUST bake even as the ONLY leg named: a single-leg predicate is normally
// left lazy for pushdown, but a lazy BURIED reference has no per-leg select or
// quantifier to push into, so it evaluates QOV(buriedAlias) → unbound → NULL and
// silently drops rows. This is the buried-vs-element WHERE class (`WHERE A.K = X`,
// A buried in `(A FULL C)`, X the unnest element): the element is not a leg, so the
// two-leg cross-leg test never fires; only the buried single-leg check catches it.
func predicateRefsBuriedLeg(p predicates.QueryPredicate, legTypes map[string]bakeLegType) bool {
	buried := false
	predicates.ReplaceValues(p, func(v values.Value) values.Value {
		if key, ok := legRef(v); ok {
			if lt, ok := legTypes[key]; ok && lt.bakeCorr != "" {
				buried = true
			}
		}
		return v
	})
	return buried
}
