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
	"fdb.dev/internal/unicode15"
)

// windowedOrdinalSeed reports whether a translated unnest SelectExpression carries the
// WINDOWED ORDINAL seed — the gather actually ran and produced a positional
// RecordConstructorValue with per-leg windows — versus an ANCHORED name-model binary
// seed (the gather was prevEnclosure-skipped, e.g. this cluster used as a name-model
// CTE leg, or never admitted). The E-1b in-select conjunct bake and the E-1a
// alias-aware correlation bake are BOTH valid ONLY over the windowed seed; over an
// anchored seed they leave leg refs unbound (0 rows). It also returns the seed's merged
// RecordType for the E-1a bake. This is the direct-seed proof the box arm gets for free
// from its recorded map (written only when the gather ran).
func windowedOrdinalSeed(sel *expressions.SelectExpression) (bool, *values.RecordType) {
	rc, isRC := sel.GetResultValue().(*values.RecordConstructorValue)
	if !isRC {
		return false, nil
	}
	w, mt := values.OrdinalSeedLegWindows(rc)
	return w != nil, mt
}

// ordinalSlotInLegWindow resolves a QUALIFIED outer-leg column (`leg`.`field`) to
// its ABSOLUTE slot in the merged prefix. When the merged type carries per-leg
// boundaries (rt.Legs — populated by buriedLegBounds for a MULTI-ALIAS box outer),
// it searches ONLY within the named leg's [Start, Start+Width) window, so a
// dup-named column (two aliases each with "ID") resolves to the CORRECT alias's
// slot. Anything not found within the qualifier's window — a column absent from it,
// OR a qualifier absent from the leg list entirely — declines LOUDLY (0,false),
// NEVER a flat first-match (which would silently read another alias's same-named
// column). Consumes the same rt.Legs metadata OrdinalSeedLegWindows emits for
// the serve side — one layout authority, so translator-rebase and executor
// windows agree.
//
// SCOPE OF THE MULTI-ALIAS BRANCH, stated because the previous note here was
// FALSE and manufactured work that did not exist: it claimed the branch was
// "wired but scope-gated OFF end-to-end (unnestExistsSeedSafe keeps multi-alias
// outers name-model)". It is LIVE. unnestExistsSeedSafe's terminal disjunct is
// `len(outerBoundAliases(left)) == 1 || t.boxGatesFresh(left)`, so a multi-alias
// FULL OUTER box that gates fresh is ADMITTED and reaches this branch with
// rt.Legs populated. What the branch SERVES is a fresh-gating OUTER box
// (LEFT/RIGHT/FULL) whose legs are simple; what it DECLINES is a multi-alias
// INNER cluster and a box whose leg exposes a buried outer box. Those declines
// are DELIBERATE and permanent-until-verified, not a guard awaiting a lift: an
// INNER cluster's seed cannot express the flattened multi-source outer, and a
// buried outer box has no recorded [Start,Width) bounds, so building positional
// over either yields an unrebased ref rather than a slower plan. See
// boxGatesFresh for the exclusion list and TestMultiAliasOuterGatesOrdinal /
// TestMultiSourceInnerClusterDeclines for the admit and decline pins.
//
// multiAlias is the CALLER's structural fact (len(outerLegs) > 1). The flat
// whole-row name fallback is legitimate ONLY for a single-alias prefix (the
// pristine-prefix-at-offset-0 case, where every column belongs to the one
// alias). A MULTI-alias prefix that arrives WITHOUT leg windows must DECLINE:
// the flat fallback would silently first-match a dup-named column across
// aliases — a qualified B.ID resolving to A's slot 0, observed as
// `WHERE B.ID = 20` admitting {A.ID:20, B.ID:null} rows. Correct-or-loud at
// the resolution site: the decline keeps the whole class fail-closed even if
// a window-propagation gap upstream ever leaves Legs empty.
func ordinalSlotInLegWindow(rt *values.RecordType, leg values.CorrelationIdentifier, field string, multiAlias bool) (int, bool) {
	if rt == nil {
		return 0, false
	}
	if len(rt.Legs) > 0 {
		for _, lw := range rt.Legs {
			if h := values.Census(); h != nil {
				// RETIRED PREDICATE: `lw.Name == strings.ToUpper(leg.Name())` — this
				// function took the qualifier as a string and every caller passed the
				// UPPER fold of the correlation. Recording the verdict is what makes the
				// conversion's claim checkable: a fold-only count over the identity pair
				// sees a match that became a decline, but NOT a decline that became a
				// match (a lowercase machine-minted leg matches itself exactly while the
				// folding predicate rejected it, and that pair lands in ExactEqual).
				h.LegIdentityConversion(
					values.LegSiteOrdinalSlotInLegWindow, lw.Alias, leg,
					lw.Name == unicode15.ToUpperString(leg.Name()))
				h.LegIdentityLeg(lw)
			}
			// "Does this correlation name that leg window?" — the same IDENTITY
			// question every other Group-A reader asks, so it gets the same answer
			// the same way. This used to compare the leg's TEXT against the UPPER
			// fold of the correlation, which is a text match dressed as an identity
			// check: it happened to agree because buried legs are user aliases and
			// those are upper-folded at the semantic scope's registration
			// chokepoint, but the agreement was a property of today's producers
			// rather than of the comparison.
			if !values.SameLeg(lw.Alias, leg) {
				continue
			}
			if lw.Start < 0 {
				return 0, false // malformed window — never index at a negative slot
			}
			for i := lw.Start; i < lw.Start+lw.Width && i < len(rt.Fields); i++ {
				if rt.Fields[i].Name == field {
					return i, true
				}
			}
			return 0, false // column NOT in this leg's window — loud decline
		}
		return 0, false // qualifier NOT among the leg windows — loud decline (never flat)
	}
	if multiAlias {
		return 0, false // multi-alias prefix WITHOUT windows — loud decline (never flat)
	}
	return rt.FieldIndexUnique(field)
}

// rebaseUnnestOuterLegPredicateOrdinal bakes outer-table-leg references in a
// BURIED subquery predicate to FrontierPinned ofOrdinals over the typed merged
// QOV — the ordinal-seed twin of rebaseUnnestOuterLegPredicate, for the ONE
// channel the executor's positional hoist cannot reach: a predicate INSIDE an
// existential inner plan (the under-∃ placement of a subquery-internal
// outer-only conjunct). For a single-alias outer the leg is the pristine merged
// PREFIX at offset 0, so an outer column's ordinal in the outer leg type IS its
// merged-row ordinal. The multi-alias branch (a
// box with rt.Legs, ordinal resolved WITHIN the qualifier's leg window via
// ordinalSlotInLegWindow so a dup-named column bakes the right alias's slot) is
// WIRED AND LIVE — the note that used to sit here calling it "scope-gated OFF
// end-to-end (unnestExistsSeedSafe keeps multi-alias outers name-model)" was
// FALSE and is corrected in place, because two investigations planned a
// guard-lift off it. unnestExistsSeedSafe ends in
// `len(outerBoundAliases(left)) == 1 || t.boxGatesFresh(left)`, so a fresh-gating
// multi-alias OUTER box is ADMITTED (TestMultiAliasOuterGatesOrdinal pins it).
// The shapes that stay name-model are a multi-alias INNER cluster and a box with
// a buried outer-box leg, and those are deliberate declines rather than a
// pending lift — see ordinalSlotInLegWindow's scope note and boxGatesFresh.
// The baked ref is exactly the
// shape the disabled-build probe binds positionally below the FOD. The
// translator is the SINGLE rebase authority for buried refs (RULE-level
// predicates stay the executor hoist's), so no double-rebase exists. Returns
// ok=false (caller declines, CORRECT-or-LOUD) for an outer ref the leg type
// cannot map or a missing type authority — never a half-baked tree.
func rebaseUnnestOuterLegPredicateOrdinal(
	p predicates.QueryPredicate,
	outerLegType, mergedType *values.RecordType,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
) (predicates.QueryPredicate, bool) {
	// Counted BEFORE the inert guard, for the same reason its name-keyed twin is:
	// a call that finds nothing to rebase and a call that never happens print the
	// same zero afterwards, and the two mean opposite things about whether this
	// arm is the one the corpus takes.
	if h := values.Census(); h != nil {
		h.UnnestLegOrdinalTwinCall()
	}
	if p == nil || len(outerLegs) == 0 {
		return p, true // genuinely nothing to rebase
	}
	if outerLegType == nil || mergedType == nil {
		return p, false // no positional authority to bake against — fail closed
	}
	mergedQOV, qovErr := values.NewQuantifiedObjectValue(mergedCorr, mergedType)
	if qovErr != nil {
		return p, false
	}
	ok := true
	rewrite := func(v values.Value) values.Value {
		if v == nil {
			return v
		}
		return values.Replace(v, func(node values.Value) values.Value {
			fv, isFV := values.AsFieldValue(node)
			if !isFV {
				return node
			}
			qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !isQOV {
				return node
			}
			leg := unicode15.ToUpperString(qov.Correlation().Name())
			if _, isOuterLeg := outerLegs[leg]; !isOuterLeg {
				return node
			}
			// Resolve the slot WITHIN the qualifier's per-leg window when the outer
			// carries leg boundaries (rt.Legs — a MULTI-ALIAS outer like a FULL OUTER
			// box): a qualified ref to a dup-named column must pick THAT leg's slot,
			// not the flat first-match across the whole merged prefix (which silently
			// reads the OTHER alias's same-named column).
			// A single-alias outer has no rt.Legs and falls back to a flat whole-row
			// name lookup.
			// The MAP lookup above is keyed by upper text (the outerLegs set is built
			// from the same text channel), but the WINDOW resolution below is an
			// identity question and takes the correlation itself.
			// A DESCENT cannot be rebased by name. The slot this resolves is the
			// slot of a whole column in the leg's window, and the bake below
			// An exact ordinal field access keeps only that ordinal — the accessor
			// suffix is dropped. For a multi-accessor reference that is a read of
			// the struct ROOT where a member was named, and it is silent: the name
			// offered to the window is one segment of the path, so it either misses
			// (and the rebase declines, which is fine) or hits a DIFFERENT column
			// that happens to share the leaf's spelling, which is not.
			//
			// Declining is the fail-closed direction this function already uses for
			// an unresolvable slot, and it is the correct one: a rebase that cannot
			// carry the suffix must not pretend it did.
			path := fv.Path().Ordinals()
			root, hasRoot := fv.Path().Accessor(0)
			if !hasRoot || len(path) == 0 {
				ok = false
				return node
			}
			rootName, hasName := root.DisplayName()
			if !hasName {
				ok = false
				return node
			}
			ord, found := ordinalSlotInLegWindow(outerLegType, qov.Correlation(), unicode15.ToUpperString(rootName), len(outerLegs) > 1)
			if !found {
				ok = false
				return node
			}
			suffix := make([]values.FieldRequest, 0, len(path)-1)
			for _, suffixOrdinal := range path[1:] {
				request, requestErr := values.FieldByOrdinal(suffixOrdinal)
				if requestErr != nil {
					ok = false
					return node
				}
				suffix = append(suffix, request)
			}
			baked, err := values.ResolveOrdinalSeedAccess(mergedQOV, ord, suffix)
			if err != nil || baked.Type() == nil || !baked.Type().Equals(fv.ResultType()) {
				ok = false
				return node
			}
			return baked
		})
	}
	np := predicates.TransformEmbeddedValues(p, rewrite)
	return np, ok
}

// bakeUnnestElementRefOrdinal bakes an existential predicate's ELEMENT references
// (the unnest AS alias) to FrontierPinned ofOrdinals at the element's own seed
// slot over mergedQOV. It rewrites ONLY the element: a BARE ref (no QOV child)
// whose column names an element slot, OR one qualified by the MERGED/unnest corr.
// An inner-table QOV whose column happens to match an element alias (`A.arr AS CK`
// with inner `EE.CK`) is LEFT UNTOUCHED — it resolves in the existential inner
// (review-caught: a nil-windows bakeGatheredGroupValue mis-baked it to the element
// slot). Leg refs are the caller's job (rebaseUnnestOuterLegPredicateOrdinal); an
// already-Resolved node (a leg ref the prior pass baked) is skipped.
func bakeUnnestElementRefOrdinal(
	p predicates.QueryPredicate,
	elementSlots map[string]int,
	mergedCorr values.CorrelationIdentifier,
	mergedType *values.RecordType,
) predicates.QueryPredicate {
	if p == nil || len(elementSlots) == 0 || mergedType == nil {
		return p
	}
	mergedQOV, qovErr := values.NewQuantifiedObjectValue(mergedCorr, mergedType)
	if qovErr != nil {
		return p
	}
	mergedName := unicode15.ToUpperString(mergedCorr.Name())
	rewrite := func(v values.Value) values.Value {
		if v == nil {
			return v
		}
		return values.Replace(v, func(node values.Value) values.Value {
			fv, isFV := values.AsFieldValue(node)
			// An UNPINNED baked element ref re-bakes to its seed slot like its
			// lazy twin; machinery-owned (pinned) nodes are final.
			//
			// Keyed on the ROOT's leg-relativity, NOT on SourceRelativeBaked:
			// the narrower predicate additionally demands a SINGLE accessor, so
			// it waved through a MEMBER of a struct element (`x.ek`, `x.d.dk` —
			// a two-accessor unpinned path). Such a ref then reached the merged
			// row still addressing the EXISTS scope's own layout, the comparison
			// went NULL, and EXISTS dropped every row SILENTLY — the exact
			// failure the single-accessor arm below was written to prevent, one
			// accessor deeper. The safety net shared the same narrow predicate,
			// so it reported the tree clean.
			if !isFV || fv.Path().IsFrontierPinned() {
				return node
			}
			qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !isQOV || unicode15.ToUpperString(qov.Correlation().Name()) != mergedName {
				return node // inner-table or other QOV — not the element
			}
			// The slot is named by the path's ROOT, which is the element alias;
			// fv.Field is the display LEAF and names the MEMBER on a descent.
			path := fv.Path().Ordinals()
			root, hasRoot := fv.Path().Accessor(0)
			if !hasRoot || len(path) == 0 {
				return node
			}
			rootName, hasName := root.DisplayName()
			if !hasName {
				return node
			}
			slot, ok := elementSlots[unicode15.ToUpperString(rootName)]
			if !ok {
				return node
			}
			suffix := make([]values.FieldRequest, 0, len(path)-1)
			for _, suffixOrdinal := range path[1:] {
				request, requestErr := values.FieldByOrdinal(suffixOrdinal)
				if requestErr != nil {
					return node
				}
				suffix = append(suffix, request)
			}
			baked, err := values.ResolveOrdinalSeedAccess(mergedQOV, slot, suffix)
			if err != nil || baked.Type() == nil || !baked.Type().Equals(fv.ResultType()) {
				return node
			}
			return baked
		})
	}
	return predicates.TransformEmbeddedValues(p, rewrite)
}

// bakeWindowlessSeedLegRefs bakes an existential correlation's outer-leg refs
// over a windowless ordinal seed's row, failing closed when one survives.
func (t *cascadesTranslator) bakeWindowlessSeedLegRefs(
	tc translateCtx,
	p predicates.QueryPredicate,
	leftJoin logical.LogicalOperator,
	seedType *values.RecordType,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
) (predicates.QueryPredicate, bool) {
	baked, ok := rebaseUnnestOuterLegPredicateOrdinal(p, t.ordinalLegType(tc, leftJoin), seedType, outerLegs, mergedCorr)
	if !ok || unnestExistsRefSurvivesUnbaked(baked, outerLegs, values.CorrelationIdentifier{}) {
		return p, false
	}
	return baked, true
}

// unnestExistsRefSurvivesUnbaked reports whether any OUTER-leg or ELEMENT (merged
// corr) FieldValue survives UNBAKED (Resolved==nil) in a baked INNER-cluster
// existential predicate — the E-1a safety net (the box path's twin
// predicateRefsBuriedLeg assert). Over the INNER cluster's NLJ layout such a ref
// mis-resolves SILENTLY (0 rows), so the caller declines to name-model rather than
// ship a half-baked tree. Inner-table refs pass through (they resolve inside ∃).
func unnestExistsRefSurvivesUnbaked(
	p predicates.QueryPredicate,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
) bool {
	mergedName := unicode15.ToUpperString(mergedCorr.Name())
	survives := false
	scanVal := func(v values.Value) {
		if v == nil || survives {
			return
		}
		values.WalkValue(v, func(node values.Value) bool {
			fv, isFV := values.AsFieldValue(node)
			// An UNPINNED baked ref mis-resolves over the NLJ layout exactly
			// like a lazy one — it SURVIVES; only machinery-owned (PINNED)
			// baked nodes are safe.
			//
			// Keyed on the ROOT's leg-relativity, NOT on SourceRelativeBaked,
			// which also demanded a SINGLE accessor and so declared a
			// struct-element MEMBER ref (`x.ek`, two unpinned accessors) safe.
			// That is the shape whose bake the sibling above was missing, so
			// the one instrument that could have caught the silent 0-row drop
			// was blind to precisely it.
			if !isFV || fv.Path().IsFrontierPinned() {
				return true // pinned ofOrdinal (or non-FieldValue) — descend/skip
			}
			if qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV {
				leg := unicode15.ToUpperString(qov.Correlation().Name())
				if leg == mergedName {
					survives = true
					return false
				}
				if _, isLeg := outerLegs[leg]; isLeg {
					survives = true
					return false
				}
			}
			return true
		})
	}
	// Inspect the same embedded values as the rewriter, without rebuilding.
	predicates.TransformEmbeddedValues(p, func(v values.Value) values.Value {
		scanVal(v)
		return v
	})
	return survives
}

// bakeInnerExistsPredicateOrdinal bakes an INNER-cluster existential correlation
// predicate's OUTER references — leg columns (alias-aware, dup-named
// disambiguation via ordinalSlotInLegWindow) AND the unnest element — to
// positional ofOrdinals over the gathered seed's mergedType QOV. E-1a's single
// bake authority: the INNER cluster physicalizes to a NestedLoopJoin whose result
// value drops the windowed layout, so the executor's below-FOD hoist recovers no
// windows — the translator bakes both channels' refs directly. ok=false (caller
// declines to the name-model binary path, CORRECT-or-LOUD) when a leg ref cannot
// map, OR the safety net finds an outer/element ref that survived unbaked.
func (t *cascadesTranslator) bakeInnerExistsPredicateOrdinal(
	tc translateCtx,
	p predicates.QueryPredicate,
	leftJoin logical.LogicalOperator,
	elementSlots map[string]int,
	mergedType *values.RecordType,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
) (predicates.QueryPredicate, bool) {
	if p == nil {
		return p, true
	}
	baked, ok := rebaseUnnestOuterLegPredicateOrdinal(p, t.ordinalLegType(tc, leftJoin), mergedType, outerLegs, mergedCorr)
	if !ok {
		return p, false
	}
	baked = bakeUnnestElementRefOrdinal(baked, elementSlots, mergedCorr, mergedType)
	if unnestExistsRefSurvivesUnbaked(baked, outerLegs, mergedCorr) {
		return p, false
	}
	return baked, true
}
