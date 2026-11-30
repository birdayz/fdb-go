// Portions derived from FoundationDB Record Layer (LogicalOperator.java,
// RecordQueryFlatMapPlan.java, Quantifier.java, RecordQueryExplodePlan.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/unicode15"
)

// fieldValueReferencesInner reports whether a seed field's VALUE reads the unnest's
// Explode inner correlation (a bare QOV(inner) for a scalar element, or ofOrdinal
// over QOV(inner) for a with-ordinality element/ordinal). It is the seed's OWN
// definition of "which field is the element"; translateAggregate uses it to locate
// the ELEMENT/ordinal field(s) and bake a grouped element read POSITIONALLY at that
// slot (element-first — winning the bare namespace over a same-named outer column,
// the name-model shadow), and slotInGatheredSeed consults the resulting element slots.
func fieldValueReferencesInner(v values.Value, inner values.CorrelationIdentifier) bool {
	if qov, ok := values.AsQuantifiedObjectValue(v); ok {
		return qov.Correlation() == inner
	}
	if field, ok := values.AsFieldValue(v); ok {
		if qov, isQOV := values.AsQuantifiedObjectValue(field.ChildValue()); isQOV {
			return qov.Correlation() == inner
		}
	}
	return false
}

// bakeGatheredGroupValue rewrites a GROUP-BY key / aggregate operand Value into a
// POSITIONAL read over the un-collapsed gathered seed. It
// RECURSES the value tree (values.Replace) so a compound operand — `SUM(A.K+B.K)`,
// `SUM(A.K*2)` — bakes each nested FieldValue LEAF that names a seed slot (a
// top-level-only bake would leave a dup column in the operand reading first-match
// = silent wrong rows). Each leaf: a qualified (`FieldValue{Field:"K",Child:QOV("B")}`),
// flat-dotted (`FieldValue{Field:"A.K"}`), or bare/element (`FieldValue{Field:"EL"}`)
// column that names a slot becomes a resolved-ordinal read there; a literal, `*`, or a
// reference the seed doesn't carry passes through unchanged (name-model, resolved
// elsewhere). This is the group-by twin of bakeGatedJoinPredicates — the
// qualifier-honoring positional read that replaces the wrap's name key.
//
// Two of those three bake. The flat-dotted shape DECLINES (slotInGatheredSeed's
// first arm): its qualifier is text with no identifier behind it, and this walk
// selects a leg window by correlation. It is still recognized here — `qualified`
// is set for it — because a dotted reference must not fall into the BARE
// namespace, which is the fail-open that made `A.K` read a same-named element.
//
// That last sentence describes what the flag does NOW. It did not describe what
// the flag did when it was written: the flag reached only the bare-LEG scan, while
// the element arm beside it was ungated, so a qualified read whose correlation
// failed to select a window still read the element. The flag gates the whole bare
// namespace today because slotInGatheredSeed declines every unresolved qualified
// read before either bare arm — see the gate there.
func bakeGatheredGroupValue(
	v values.Value,
	windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow,
	elementSlots map[string]int,
	seedQOV values.Value,
) (values.Value, error) {
	if _, ok := values.AsQuantifiedObjectValue(seedQOV); !ok {
		return nil, fmt.Errorf("gathered group value has no exact seed owner")
	}
	var bindErr error
	bakedValue := values.Replace(v, func(node values.Value) values.Value {
		if bindErr != nil {
			return node
		}
		fv, isFV := values.AsFieldValue(node)
		// A source-relative baked ref names a seed slot like its lazy twin —
		// re-bake it here; only machinery-owned baked nodes are final.
		// SourceRelativeBaked() requires len(Accessors) == 1, so a multi-accessor element MEMBER is skipped here; measured NOT to reproduce the sibling silent drop (TestFDB_UnnestElementMemberInGather), classification still owed (TODO.md).
		if !isFV || fv.Path().Len() != 1 || fv.Path().IsFrontierPinned() {
			return node
		}
		qualified, col := false, unicode15.ToUpperString(fv.DisplayName())
		// corr is the reference's OWN correlation where it has one, and the zero
		// identifier where the qualifier was sliced out of the NAME instead. The
		// leg window is selected by the correlation, so only the arm that has one
		// can select a leg.
		//
		// `qualified` still tracks BOTH, and carrying the dotted arm in it is what
		// makes the resolver SAFE. It gates the ENTIRE bare namespace of
		// slotInGatheredSeed — the element arm and the bare-leg scan alike.
		// Dropping the flag on the dotted arm would send `A.K` into that namespace,
		// where the element-first fallback answers whenever the two share a leaf name. A
		// dotted reference is not a bare one whether or not its qualifier resolves;
		// that is the whole content of the flag.
		//
		// The standing seed-window reader census pins the dotted arm's population:
		// its QUALIFIED-NO-IDENTITY class is a hard zero, so a producer that starts
		// routing flat-dotted names here reads RED instead of silently declining the
		// gather to the name model.
		var corr values.CorrelationIdentifier
		if qov, ok := values.AsQuantifiedObjectValue(fv.ChildValue()); ok {
			qualified, corr = true, qov.Correlation()
		} else if dot := strings.IndexByte(col, '.'); dot >= 0 {
			qualified, col = true, col[dot+1:]
		}
		if slot, ok := slotInGatheredSeed(windows, elementSlots, corr, col, qualified); ok {
			baked, err := values.ResolveFieldOrdinals(seedQOV, []int{slot})
			if err != nil {
				bindErr = fmt.Errorf("gathered seed slot %d: %w", slot, err)
				return node
			}
			if fv.ResultType() == nil || baked.Type() == nil || !fv.ResultType().Equals(baked.Type()) {
				bindErr = fmt.Errorf("gathered seed slot %d changes the source field type", slot)
				return node
			}
			return baked
		}
		return node
	})
	if bindErr != nil {
		return nil, bindErr
	}
	return bakedValue, nil
}

// slotInGatheredSeed resolves a group-by key / operand reference to its flat slot in
// the gathered seed. It has TWO namespaces and they do not overlap.
//
// A QUALIFIED read is answered by its qualifier's leg window or not at all: the
// leg routes through its [Offset,Width) window from the SHARED authority
// OrdinalSeedLegWindows (agreeing bit-for-bit with the executor spans by the
// cross-agreement fixture), and every way of failing that lookup declines.
//
// A BARE read gets the element-first namespace: the ELEMENT wins (so an element AS
// alias shadowing a leg column reads the element), its slot being its rc index
// located via the seed's OWN element predicate (fieldValueReferencesInner) — a
// single distinguished field, NOT a layout window (rc-index↔slot is the substrate,
// no drift) — and a bare LEG column resolves only when exactly one leg carries it.
//
// Element-first is a BARE-namespace rule only: the element never answers a
// qualified reference it does not name.
func slotInGatheredSeed(windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, elementSlots map[string]int, corr values.CorrelationIdentifier, col string, qualified bool) (int, bool) {
	if qualifiedWithoutIdentity(corr, qualified) {
		return 0, false
	}
	// A QUALIFIED read whose CORRELATION names a LEG window resolves to THAT leg's
	// column — the qualifier wins (`U.V` is U's V, never the element, even when the
	// element AS alias is also `V`). This precedes element-first so an explicit leg
	// qualifier is never shadowed by a same-named element.
	if slot, found := gatheredQualifiedLegSlot(windows, corr, col); found {
		return slot, true
	}
	// A QUALIFIED read that its own qualifier could not resolve DECLINES, and this
	// is the GENERAL form of the rule the no-correlation arm states at the top of
	// this function: a reference that names a source is answered BY that source or
	// not at all; falling through into the element/bare arms below would let
	// `U.V` silently read the ELEMENT's `V`. Three shapes fail the lookup above,
	// and they are NOT equally reachable:
	//
	//   - LIVE — a correlation no window is filed under (an existential inner's
	//     quantifier, say) — the same shape bakeUnnestElementRefOrdinal dodges
	//     at the PRODUCER; this gate covers every other producer;
	//   - LIVE — a FLAT window that declares `col` TWICE, so FieldIndexUnique
	//     picks nothing: a leg window's Typ is a leg-concat for a clustered box
	//     run and may legitimately repeat a leaf name;
	//   - DEFENSIVE at THIS call site — a window whose Kind cannot be
	//     flat-addressed (LegKindNested, LegKindUnset), per the block above. No
	//     nested window can exist here at all: LegKindNested is stamped in exactly
	//     one place, positionalMergeWindows, which is reachable only through
	//     `acceptNested && IsPositionalMergeRC` — and the windows here come from
	//     gatheredSeedBakeContext, which calls OrdinalSeedLegWindows with
	//     acceptNested=false. So the kind is never minted on this path, rather
	//     than being minted and then filtered. (The neighbouring
	//     `leg.Kind == LegKindNested && !acceptNested` refusal is a different
	//     mechanism — it governs SUB-legs of a box run — and is not what makes
	//     this arm unreachable.)
	//     Every window that survives to this function is stamped LegKindFlatRun.
	//     The dispatch stays because the refusal must be by KIND and not by luck
	//     of which entry point the caller picked — but it is a contract guard,
	//     not a class with production traffic, and the difference matters to
	//     anyone reasoning about what the gate below actually catches.
	//
	// Java answers the same way structurally rather than by a rule: each
	// quantifier is bound under its OWN alias (RecordQueryFlatMapPlan.java:135,140)
	// and the unnest element lives on the Explode's own quantifier
	// (LogicalOperator.java:318-329), so there is no shared namespace a qualified
	// read could fall into.
	//
	// ONE gate, not one per arm. The arms below are the BARE namespace and nothing
	// else, and carry no `!qualified` guard of their own: two encodings of one
	// rule invite a reader to assume an arm carries a guard it does not.
	//
	// IT DOES NOT SWALLOW THE ELEMENT-QUALIFIED READ, and that is worth stating
	// because `qualified` is set for ANY FieldValue over a QuantifiedObjectValue —
	// not only for a dotted spelling — so this line reads like a gate on a
	// namespace the ELEMENT legitimately owns. The corpus really does mint an
	// element-qualified key: `FROM GD, GD.ARR AS V GROUP BY V` groups on
	// FieldValue(QOV(V), V), so the grouping is the ELEMENT and not a later
	// same-named column. It resolves above this gate, in the leg arm, because
	// OrdinalSeedLegWindows files the unnest element under its OWN correlation —
	// a synthesized one-column flat run for a scalar element, an ordinary leg run
	// for a record one. The gate is therefore reachable only by a qualifier that
	// names NO source in the seed, which is the whole of its intent. That
	// invariant lives in the producer, not here, so it is pinned there:
	// TestGatheredSeed_ElementQualifiedReadIsServedByItsOwnLegWindow drives all
	// three arms off a real seed, and TestFDB_ArrayUnnestOrdinality/R19b pins the
	// end-to-end consequence — the group key bakes to the element's slot rather
	// than degrading to the name model.
	if qualified {
		return 0, false
	}
	// A BARE read: the ELEMENT wins the bare namespace (element-first — an element
	// AS alias shadowing a later leg column reads the element, matching the
	// name-model shadow the un-collapse preserves). Element-first is a rule about
	// the BARE namespace only; a qualified read never arrives here.
	if slot, ok := elementSlots[col]; ok {
		return slot, true
	}
	// A BARE LEG column that is neither the element nor an alias-qualified read — e.g.
	// GROUP BY over a SELECT-* CTE/derived source, where the CTE output column `AID`
	// carries no `A.` qualifier. Resolve it against the leg windows when exactly ONE leg
	// carries it (unambiguous). An ambiguous bare column (a dup-named `K` present in two
	// legs) declines here → name-model, exactly as an unqualified dup would be ambiguous
	// in SQL. Map order is irrelevant: a unique hit is order-independent; >1 declines.
	//
	// It carried its own `!qualified` guard until the single gate above took over.
	// The guard was real here and ABSENT on the element arm above, which is
	// precisely how the fall-through hid: two bare arms, one gated, and a reader
	// checking either one drew the wrong conclusion about the other.
	return gatheredBareLegSlot(windows, col)
}

// qualifiedWithoutIdentity reports a QUALIFIED read with NO correlation, which
// declines the slot resolution outright.
func qualifiedWithoutIdentity(corr values.CorrelationIdentifier, qualified bool) bool {
	// A QUALIFIED read with NO correlation DECLINES here, before anything else.
	// This is the flat-dotted arm (`FieldValue{Field:"A.K"}`), whose qualifier was
	// sliced out of the NAME: there is no identifier to select a leg window with,
	// so the leg lookup below cannot run. Falling through would FAIL OPEN — the
	// element-first fallback would answer with the ELEMENT's slot whenever the
	// element and the qualified leg column share a leaf name, so `A.K` silently
	// read the element instead of A's K. The qualifier is not advisory; a read
	// that states one and cannot be resolved BY it must resolve to nothing.
	//
	// A decline, not a text route. Re-keying by the sliced qualifier would mint a
	// CorrelationIdentifier out of a column name — the forgery RFC-197 exists to
	// remove — and the sibling walk (rebaseLegRefsToBox) declines the identical
	// shape for the identical reason. The real answer is CQ-52: the parser HAS
	// the qualifier/leaf segments and joins them only for this site to split them
	// back apart. Until it hands them over, this shape goes to the name model.
	if qualified && corr.IsZero() {
		if h := values.Census(); h != nil {
			h.SeedWindowRead(values.SeedWindowSiteGatheredGroupSlot,
				values.SeedWindowQualifiedNoIdentity)
		}
		return true
	}
	return false
}

// gatheredQualifiedLegSlot resolves a QUALIFIED read whose CORRELATION names a
// LEG window to that leg's column slot.
func gatheredQualifiedLegSlot(windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, corr values.CorrelationIdentifier, col string) (int, bool) {
	if !corr.IsZero() {
		w, isLeg := windows[corr]
		if h := values.Census(); h != nil {
			h.SeedWindowLookup(values.SeedWindowSiteGatheredGroupSlot, isLeg)
		}
		// This site's CONTRACT is a flat slot index into the gathered seed's row,
		// and a NESTED leg has none: its column lives one level down, reachable
		// only by descending. LegKindUnset is refused for a different reason — a
		// window that reached a slot resolver without a stated kind is a producer
		// bug, and the key it would have resolved is better unresolved than
		// resolved to a guess.
		//
		// Neither refusal happens HERE. Failing this condition only leaves the
		// block; the decline that answers for it is the `qualified` gate below,
		// which owns every way a qualified read can fail to resolve.
		if isLeg && w.Kind == values.LegKindFlatRun {
			if idx, found := w.Typ.FieldIndexUnique(col); found {
				return w.Offset + idx, true
			}
		}
	}
	return 0, false
}

// gatheredBareLegSlot resolves a BARE LEG column against the leg windows when
// exactly ONE leg carries it.
func gatheredBareLegSlot(windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, col string) (int, bool) {
	slot, hits := 0, 0
	for _, w := range windows {
		// THE CENSUS CANNOT SEE THIS ARM. It is not a keyed read — it ranges
		// every window instead of selecting one — so the seed-window reader
		// census records nothing here, and this line is exactly as dangerous as
		// the five keyed sites: it does offset arithmetic.
		//
		// A NESTED window must not contribute a hit, for the same reason the
		// qualified gate above declines one: `w.Offset + idx` is not this leg's
		// column, and worse, a nested contribution would ALSO move `hits` — so a
		// column present in one flat leg and one nested leg would go from a
		// unique resolution to an ambiguous decline, or a nested-only column
		// would resolve to a slot in a neighbouring leg.
		if w.Kind != values.LegKindFlatRun {
			continue
		}
		if idx, found := w.Typ.FieldIndexUnique(col); found {
			slot, hits = w.Offset+idx, hits+1
		}
	}
	if hits == 1 {
		return slot, true
	}
	return 0, false
}
