package query

// The existential wrap over a gathered ordinal cluster: a multi-way
// (arity >= 3) INNER join under a correlated WHERE EXISTS ORDINALIZES while
// preserving the index SARG.
//
// WHY A WRAP: RFC-190 190.1 retired the ordinal N-way arm that built a
// predicate-free left-deep cross-product and applied all join predicates as one
// post-filter, losing the SARG. A general flat [ForEach×N, Existential] select
// now decomposes through PartitionSelectRule into ordinary binary NLJs,
// including the correlated form emitted by buildExistentialJoinSelect. This
// wrap serves a different contract: for a folded, non-projected WHERE EXISTS
// over a fresh gathered cluster, the join must remain separately enumerable so
// its index probes survive and the folded projection/correlation can be rebased
// onto one positional output. Go's single-pass Cascades cannot re-plan a
// sub-select minted at OnMatch, so the join can only be enumerated separately
// when translation creates a SEPARATE REFERENCE. Hence:
// translate the join + the WHERE's non-EXISTS conjuncts
// as its OWN gathered ordinal cluster (SARG-preserving,
// PartitionSelectRule-enumerable, zero name-model producers), and wrap it
// with a 2-quantifier [ForEach(box), Existential...] select
// (implementExistentialSelect plans it as FlatMap(box, FirstOrDefault(inner))).
//
// THE REBASE (the one new mechanism): predicates and the folded projection
// reference join LEGS (FieldValue over QOV(leg)). Above the wrap those
// quantifiers are gone — the box flows ONE positional row under its own
// quantifier — so every leg reference is rewritten AT TRANSLATION to
// FieldValue.ofOrdinal(QOV(box), window.Offset + columnIndex) using the box
// seed's leg-window layout (values.OrdinalSeedLegWindows — the same authority
// the executor's spans agree with). By ordinal, not name: the merged concat's
// field names may collide (duplicates survive); the window is unambiguous.
// The box's internal positionalMergeCase collapse preserves the flat output
// layout (same field count and order), so the translation-time windows and the
// runtime row agree by construction.
//
// FAIL-OPEN: every unhandled shape declines (nil) to the existing name-model
// paths — dup-alias FROM (minted bindings), an un-gated cluster, an unrebasable
// reference (verified by a post-walk: NO leg-correlated QOV may survive), a
// non-RC seed. The wrap only replaces the name-model plan when the whole
// composition succeeds.

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// existsFoldableGatheredCluster reports whether f is a WHERE-EXISTS filter over
// a gated arity>=3 non-dup INNER cluster — the shape whose projection fold must
// route through translateExistsOverGatheredCluster (the projection's leg
// references only resolve over the wrap when folded + rebased; an ordinary Map
// above the wrap could not see the legs). Used to WIDEN the projected-EXISTS
// fold gating: for this shape the fold fires even when the SELECT list carries
// no projected EXISTS.
func (t *cascadesTranslator) existsFoldableGatheredCluster(tc translateCtx, f *logical.LogicalFilter) bool {
	if len(f.ExistsSubqueries) == 0 {
		return false
	}
	j, ok := f.Input.(*logical.LogicalJoin)
	if !ok || j.Kind != logical.JoinInner {
		return false
	}
	legs := t.gatherInnerClusterLegs(j)
	if len(legs) <= 2 {
		return false
	}
	ops := make([]logical.LogicalOperator, len(legs))
	for i, l := range legs {
		ops[i] = l.op
	}
	if mintedBindingLeg(ops...) != "" {
		return false
	}
	return t.gatesAsFreshCluster(tc, j)
}

// rebaseLegRefsToBox rewrites every leg reference to the positional read
// ofOrdinal(QOV(box), slot). ONE reference shape is rewritten, and every other
// childless shape DECLINES the whole wrap:
//
//   - QOV-shaped: FieldValue{COL, Child: QOV(leg)} → the leg window selected by
//     the reference's OWN correlation, plus COL's index within it. This is the
//     only shape that CAN be rewritten, because it is the only one carrying an
//     identity, and the window map is keyed by identity.
//   - CHILDLESS (DOTTED "LEG.COL" or BARE "COL", lazy or source-relative baked):
//     no correlation, so no window — the walk sets childlessRead and the caller
//     declines to the name model.
//
// The rebase must stay TOTAL over what it accepts: a partial rewrite leaves
// frontier reads unrebased, and a MIXED result value then silently NULLs them
// (the baked fields flip the wrap cursor to build-ordinal evaluation, whose
// context has no name channel for the remainder). That is why the childless
// shapes decline the wrap outright rather than passing through.
//
// Two arms once baked the childless shapes by TEXT — the bare one by matching
// the display name across the merged concat, the dotted one by slicing a
// qualifier out at the first dot and keying the window namespace with it. Both
// are gone with the text key: re-keying the dotted one means minting a
// CorrelationIdentifier out of a column name, which is the forgery this
// conversion exists to remove, and both were measured unreachable before removal
// (a panic wired into each is hit by nothing across ./pkg/relational/... or
// ./pkg/recordlayer/query/...).
//
// Returns ok=false when any leg-correlated QOV survives the rewrite (whole-row
// reads, unresolvable columns) or any childless read was seen — the caller
// declines to the name model rather than ship an unbound reference (silent NULL)
// or a leg-relative ordinal (silent wrong column). Result-value callers must
// apply the STRICTER wrapRVFullyBaked check on top (no lazy read of ANY shape
// may survive in the RV; predicates legitimately keep existential-QOV refs).
func rebaseLegRefsToBox(v values.Value, windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, mergedType *values.RecordType, boxQOV values.Value) (values.Value, bool) {
	if v == nil {
		return nil, true
	}
	rewriteOK := true
	out := values.Replace(v, func(n values.Value) values.Value {
		fv, isFV := values.AsFieldValue(n)
		if !isFV {
			return n
		}
		qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
		if !isQOV {
			rewriteOK = false
			return n
		}
		w, isLeg := windows[qov.Correlation()]
		if h := values.Census(); h != nil {
			h.SeedWindowLookupOfKind(values.SeedWindowSiteBoxLegRef, isLeg, w.Kind)
		}
		if !isLeg {
			return n
		}
		if w.Typ == nil || (w.Kind != values.LegKindFlatRun && w.Kind != values.LegKindNested) {
			rewriteOK = false
			return n
		}
		idx, suffix, found := legRefRootInWindow(fv, w.Typ)
		if !found {
			rewriteOK = false
			return n
		}
		path := make([]int, 0, 2+len(suffix))
		if w.Kind == values.LegKindNested {
			path = append(path, w.Offset, idx)
		} else {
			path = append(path, w.Offset+idx)
		}
		path = append(path, suffix...)
		rebased, err := values.ResolveFieldOrdinals(boxQOV, path)
		if err != nil || rebased.Type() == nil || !rebased.Type().Equals(fv.ResultType()) {
			rewriteOK = false
			return n
		}
		return rebased
	})
	// Post-walk: no leg-correlated QOV may survive, and no childless lazy read may
	// either (see the decline above).
	//
	// This reader and the correlation scan in translateExistsOverGatheredCluster
	// are MEMBERSHIP tests — "is this correlation a leg of the seed at all?" — and
	// membership is KIND-INDEPENDENT. They deliberately do not dispatch on
	// LegKind, and the omission is decided rather than overlooked: a nested leg is
	// still a leg, and a survivor correlated to one must still decline the wrap.
	// Adding a kind test here would make a nested leg invisible to the very check
	// that keeps an unrebased reference from shipping.
	ok := rewriteOK
	values.WalkValue(out, func(n values.Value) bool {
		if qov, isQOV := values.AsQuantifiedObjectValue(n); isQOV {
			_, isLeg := windows[qov.Correlation()]
			if h := values.Census(); h != nil {
				h.SeedWindowLookup(values.SeedWindowSiteBoxSurvivorQOV, isLeg)
			}
			if isLeg {
				ok = false
				return false
			}
		}
		return true
	})
	return out, ok
}

// wrapRVFullyBaked rejects values that cannot evaluate over the positional build
// context; joinBuildRowContext preserves constant pools and registered scalars.
func wrapRVFullyBaked(v values.Value, boxBinding string, scalarAliases map[values.CorrelationIdentifier]struct{}) bool {
	ok := true
	values.WalkValue(v, func(n values.Value) bool {
		if field, isField := values.AsFieldValue(n); isField {
			qov, isQOV := values.AsQuantifiedObjectValue(field.ChildValue())
			if !isQOV || !unicode15.EqualFold(qov.Correlation().Name(), boxBinding) {
				ok = false
				return false
			}
			return true
		}
		if qov, isQOV := values.AsQuantifiedObjectValue(n); isQOV {
			if !unicode15.EqualFold(qov.Correlation().Name(), boxBinding) {
				ok = false
				return false
			}
			return true
		}
		switch nv := n.(type) {
		case *values.RecordConstructorValue:
			return true
		case *values.ScalarSubqueryValue:
			if _, registered := scalarAliases[nv.Alias]; !registered {
				ok = false
				return false
			}
			return true
		case *values.ConstantValue, *values.ConstantObjectValue, *values.NullValue, *values.BooleanValue:
			return true
		case *values.ArithmeticValue, *values.AndOrValue, *values.NotValue,
			*values.CastValue, *values.PromoteValue, *values.EvaluatesToValue,
			*values.ConditionSelectorValue, *values.PickValue,
			*values.ScalarFunctionValue, *values.InOpValue,
			*values.LikeOperatorValue, *values.PatternForLikeValue:
			return true
		default:
			ok = false
			return false
		}
	})
	return ok
}

// registeredScalarAliases is the set of scalar-subquery aliases already registered
// for executor pre-evaluation (t.scalarSubqueries) — the aliases wrapRVFullyBaked
// admits into a build-evaluable wrap result value. Every projection/filter scalar
// subquery on the path to the wrap is appended before the wrap is built
// (translateProject, translateProjectOverExistsFilter), so a ScalarSubqueryValue
// surviving into the folded RV is registered iff its alias is in this set.
func (t *cascadesTranslator) registeredScalarAliases() map[values.CorrelationIdentifier]struct{} {
	aliases := make(map[values.CorrelationIdentifier]struct{}, len(t.scalarSubqueries))
	for _, ss := range t.scalarSubqueries {
		aliases[ss.Alias] = struct{}{}
	}
	return aliases
}

// rebaseBuriedExistsPlanLegRefs bakes leg references buried in an EXISTS
// subquery's retained plan onto the box's positional output. The builder keeps an
// outer-only conjunct (`EXISTS(... WHERE p.id = 2)`) INSIDE esq.Plan rather than
// extracting it to the JoinPredicate; over the wrap only QOV(box) survives, so the
// buried leg reference must be baked to an ofOrdinal over the box QOV (the same
// leg-window authority the projection and JoinPredicate channels use) so the
// translated inner correlates to the box, not to a renamed-away leg. Only the
// top-level LogicalFilter's predicate is rebased (the reachable retained shape) —
// a leg reference deeper than that survives and the caller's post-translation
// surviving-leg-ref check declines it (correct-or-decline). Non-leg references
// (the inner sources, a nested scalar subquery) pass through untouched. Returns
// (plan, false) only when a leg-correlated QOV survives the top-level rebase.
func rebaseBuriedExistsPlanLegRefs(plan logical.LogicalOperator, windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, mergedType *values.RecordType, boxQOV values.Value) (logical.LogicalOperator, bool) {
	lf, isLF := plan.(*logical.LogicalFilter)
	if !isLF || lf.Predicate == nil {
		return plan, true
	}
	rebased, ok := rebaseLegRefsToBoxPred(lf.Predicate, windows, mergedType, boxQOV)
	if !ok {
		return plan, false
	}
	lfCopy := *lf
	lfCopy.Predicate = rebased
	return &lfCopy, true
}

// rebaseLegRefsToBoxPred is rebaseLegRefsToBox over a predicate's value trees.
func rebaseLegRefsToBoxPred(p predicates.QueryPredicate, windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, mergedType *values.RecordType, boxQOV values.Value) (predicates.QueryPredicate, bool) {
	ok := true
	out := predicates.ReplaceValues(p, func(v values.Value) values.Value {
		rebased, vOK := rebaseLegRefsToBox(v, windows, mergedType, boxQOV)
		if !vOK {
			ok = false
		}
		return rebased
	})
	return out, ok
}

// translateExistsOverGatheredCluster handles the folded projection
// (resultOverride) over a WHERE-EXISTS whose input is a gated arity>=3 non-dup
// INNER cluster. Builds the join + non-EXISTS WHERE conjuncts as its own
// gathered ordinal cluster (SARG-preserving), wraps it with the existential
// quantifiers, and rebases the projection + each EXISTS correlation onto the
// box's positional output. Returns nil (fail-open to the name-model paths) on
// any unhandled shape.
func (t *cascadesTranslator) translateExistsOverGatheredCluster(
	tc translateCtx,
	join *logical.LogicalJoin,
	f *logical.LogicalFilter,
	resultOverride values.Value,
) expressions.RelationalExpression {
	legs, ok := t.existsGatheredClusterLegs(tc, join, f, resultOverride)
	if !ok {
		return nil
	}

	// From here on, translation has a SIDE EFFECT the fallback path would repeat:
	// translateSubqueryRef registers any uncorrelated scalar subquery nested in
	// an EXISTS plan on t.scalarSubqueries, and the executor pre-evaluates EVERY
	// entry — a decline after that registration would run the scalar TWICE (the
	// abandoned entry plus the fallback's own). Roll the slice back on every
	// decline; only a successful wrap keeps its registrations.
	scalarMark := len(t.scalarSubqueries)
	committed := false
	defer func() {
		if !committed {
			t.scalarSubqueries = t.scalarSubqueries[:scalarMark]
		}
	}()

	wb, ok := t.existsWrapBoxFor(tc, join, legs, f)
	if !ok {
		return nil
	}

	// The wrap's result value: the folded projection with EVERY leg reference —
	// QOV-shaped, dotted-frontier, and unique-bare — rebased onto the box output
	// (the TOTAL rebase), then verified uniformly baked: the wrap cursor builds
	// positionally when any field is baked and evaluates every field over the
	// build context, so a single surviving lazy read would silently NULL (a
	// mixed-projection can produce exactly that). Correct-or-decline.
	rv, rvOK := rebaseLegRefsToBox(resultOverride, wb.windows, wb.mergedType, wb.qov)
	if !rvOK || !wrapRVFullyBaked(rv, wb.binding, t.registeredScalarAliases()) {
		return nil
	}

	quantifiers := []expressions.Quantifier{wb.outerQ}
	sourceAliases := []string{wb.binding}
	var preds []predicates.QueryPredicate
	// The EXISTS polarity markers (ExistentialValuePredicate / its negation)
	// reference the existential QOVs only; rebase defensively anyway.
	for _, mp := range extractExistsPredicates(f.Predicate) {
		rebased, mpOK := wb.rebasePred(mp)
		if !mpOK {
			return nil
		}
		preds = append(preds, rebased)
	}
	for _, esq := range f.ExistsSubqueries {
		q, ok := t.existsWrapQuantifier(tc, esq, wb)
		if !ok {
			return nil
		}
		quantifiers = append(quantifiers, q)
		sourceAliases = append(sourceAliases, esq.Alias.Name())
	}

	// Record the gate decision (mirroring translateJoin's gather dispatch) so
	// downstream wedge-gate consumers see this join as Gated.
	if t.wedgeGate == nil {
		t.wedgeGate = make(map[*logical.LogicalJoin]wedgeGateDecision)
	}
	t.wedgeGate[join] = wedgeGateDecision{
		Gated:  true,
		Arity:  len(legs),
		Reason: "existential wrap over a gathered ordinal cluster (B1)",
	}

	committed = true
	selectExpr, err := expressions.NewSelectExpressionWithAliases(rv, quantifiers, preds, sourceAliases)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	return selectExpr
}

// existsGatheredClusterLegs gates the wrap: the folded WHERE-EXISTS projection
// over a gated arity>=3 non-dup INNER cluster, returning the cluster's legs;
// ok=false declines.
func (t *cascadesTranslator) existsGatheredClusterLegs(
	tc translateCtx,
	join *logical.LogicalJoin,
	f *logical.LogicalFilter,
	resultOverride values.Value,
) ([]clusterLeg, bool) {
	if join.Kind != logical.JoinInner || len(f.ExistsSubqueries) == 0 || resultOverride == nil {
		return nil, false
	}
	if projectionReferencesExistsSubquery([]values.Value{resultOverride}) {
		// PROJECTED EXISTS (the boolean in the SELECT list) keeps today's
		// buildExistentialJoinSelect path byte-identical — its FOD/row-preserving
		// semantics and the EXISTS-inner-join composition are pinned by their own
		// tests and are NOT re-verified over the wrap. This handles WHERE-EXISTS
		// only; a projected-EXISTS extension over the wrap is not implemented.
		return nil, false
	}
	// A CHAINED fold (ORDER BY / LIMIT between the project and the filter) IS
	// supported: translateProjectOverExistsFilter re-applies the chain ABOVE the
	// wrap, and every emission it carries is baked onto the wrap's positional
	// output before it reaches here — the result value (including any hidden
	// remainingOrderBy columns collectExtraSortColumns appended) is uniformly
	// rebased + wrapRVFullyBaked-verified below, and each re-applied sort key
	// pull-up (pullUpSortKeyValue) resolves to an OUTPUT column name that reads the
	// wrap's positional output, never a renamed-away leg. A key that cannot pull up
	// to a bakeable output column declines through the RV verification
	// (correct-or-decline), so tc.existsFoldHasChain no longer gates the wrap.
	// Multi-esq (>1 EXISTS) is ADMITTED here: the folded-projection gathers the
	// cluster into ONE ordinal seed, so the wrap `[ForEach(seed), ∃, ∃]` peels via
	// PartitionSelectRule Case 2 (one live lower) — NOT the ≥2-leg merge arm — and
	// physicalizes. Declining instead (name-model) routes a ≥3-way-join multi-esq
	// through the merge arm's anchored re-enumeration, which PANICS; gathering it into
	// a single seed is the safe path. Pinned by the multi-EXISTS n-way join FDB test.
	legs := t.gatherInnerClusterLegs(join)
	if len(legs) <= 2 {
		return nil, false
	}
	ops := make([]logical.LogicalOperator, len(legs))
	for i, l := range legs {
		ops[i] = l.op
	}
	if mintedBindingLeg(ops...) != "" {
		return nil, false // dup-alias FROM keeps the loud name-model decline
	}
	if !t.gatesAsFreshCluster(tc, join) {
		return nil, false
	}
	return legs, true
}

// existsWrapBox is the translated box of the existential wrap: its outer
// quantifier, box binding and positional row, and the seed's leg windows the
// leg references rebase through.
type existsWrapBox struct {
	outerQ     expressions.Quantifier
	binding    string
	qov        values.QuantifiedObjectValue
	windows    map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow
	mergedType *values.RecordType
}

// rebasePred rebases a predicate's leg references onto the box's positional
// output.
func (b *existsWrapBox) rebasePred(p predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
	return rebaseLegRefsToBoxPred(p, b.windows, b.mergedType, b.qov)
}

// existsWrapBoxFor translates the box: join legs + ON preds + the WHERE's
// non-EXISTS conjuncts as a FRESH ordinal cluster; ok=false declines.
func (t *cascadesTranslator) existsWrapBoxFor(
	tc translateCtx,
	join *logical.LogicalJoin,
	legs []clusterLeg,
	f *logical.LogicalFilter,
) (*existsWrapBox, bool) {
	// The box: join legs + ON preds + the WHERE's non-EXISTS conjuncts, as a
	// FRESH ordinal cluster (the P1 shape). The conjuncts ride INSIDE the box so
	// cross-leg equijoins bake per-leg / single-leg predicates stay lazy — the
	// SARG-preserving positions.
	box := t.translateGatheredInnerCluster(tc.withInnerCluster(false), join, legs, splitNonExistsPredicates(f.Predicate))
	if box == nil {
		return nil, false
	}
	boxSel, isSel := box.(*expressions.SelectExpression)
	if !isSel {
		return nil, false
	}
	boxRC, isRC := boxSel.GetResultValue().(*values.RecordConstructorValue)
	if !isRC {
		return nil, false
	}
	windows, mergedType := values.OrdinalSeedLegWindows(boxRC)
	if windows == nil || mergedType == nil {
		return nil, false
	}

	boxBinding := unicode15.ToUpperString(legBinding(join))
	if boxBinding == "" {
		return nil, false
	}
	boxCorr := values.NamedCorrelationIdentifier(boxBinding)
	outerQ := expressions.NamedForEachQuantifier(boxCorr, expressions.InitialOf(box))
	boxQOV, err := values.NewQuantifiedObjectValue(boxCorr, mergedType)
	if err != nil {
		return nil, false
	}
	return &existsWrapBox{outerQ: outerQ, binding: boxBinding, qov: boxQOV, windows: windows, mergedType: mergedType}, true
}

// existsWrapQuantifier rebases one EXISTS subquery's leg references onto the
// box and translates it into its existential quantifier; ok=false declines.
func (t *cascadesTranslator) existsWrapQuantifier(
	tc translateCtx,
	esq logical.ExistsSubquery,
	wb *existsWrapBox,
) (expressions.Quantifier, bool) {
	// The builder RETAINS an outer-only conjunct (`EXISTS(... WHERE p.id=2)`)
	// INSIDE esq.Plan rather than extracting it to the JoinPredicate. Left
	// alone, the translated inner free-correlates to a LEG, which the wrap
	// renames away (only QOV(box) survives above it). BAKE it onto the box's
	// positional output first — the same leg-window rebase the folded
	// projection and the JoinPredicate channel use — so the retained conjunct
	// reads QOV(box) by ordinal (the supported correlation channel), exactly
	// as the unnest path bakes a buried outer-only conjunct
	// (rebaseUnnestOuterLegPredicateOrdinal). A leg reference the rebase cannot
	// resolve (a shape deeper than the top-level filter) still survives and the
	// post-translation check below declines it — correct-or-decline.
	if filter, ok := esq.Plan.(*logical.LogicalFilter); ok && filter.Predicate != nil {
		var rebased bool
		esq, rebased = rebaseExistsInputPredicates(esq, func(pred predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
			return wb.rebasePred(pred)
		})
		if !rebased {
			return expressions.Quantifier{}, false
		}
	}
	if baked, ok := rebaseBuriedExistsPlanLegRefs(esq.Plan, wb.windows, wb.mergedType, wb.qov); ok {
		esq.Plan = baked
	} else {
		return expressions.Quantifier{}, false
	}
	if esq.JoinPredicate != nil {
		rebased, ok := wb.rebasePred(esq.JoinPredicate)
		if !ok {
			return expressions.Quantifier{}, false
		}
		esq.JoinPredicate = rebased
	}
	subRef := t.existsInputRef(tc, esq)
	if subRef == nil {
		return expressions.Quantifier{}, false
	}
	// Correct-or-decline safety net: any leg-correlated QOV that survived the
	// rebase (a retained reference the top-level bake did not reach) would fail
	// ordinal resolution over the wrap's positional output, so decline to the
	// name model rather than ship an unbound reference.
	for corr := range subRef.GetCorrelatedTo() {
		_, isLeg := wb.windows[corr]
		if h := values.Census(); h != nil {
			h.SeedWindowLookup(values.SeedWindowSiteBoxSurvivorCorrelation, isLeg)
		}
		if isLeg {
			return expressions.Quantifier{}, false
		}
	}
	return expressions.NamedExistentialQuantifier(esq.Alias, subRef), true
}
