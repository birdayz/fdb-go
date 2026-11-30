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
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// admitCorrelatedFastPathOuterValue proves the outer operand against exactly
// one runtime object installed by the selected outer FlatMap: either its whole
// row binding or one retained source window. A logical source may differ from
// that object only in its top-level record name. Correlation, record
// nullability, field ordinals/names, nested types, complete path, and result
// type remain exact through TranslateLogicalSourceNameNormalization.
//
// A whole row and retained source can intentionally share a correlation. If
// both are shape-compatible with the request, the owner is ambiguous and the
// shortcut declines. The general correlated path remains available; the
// binder is never asked to guess.
func admitCorrelatedFastPathOuterValue(
	outerValue values.FieldValue,
	wholeBinding values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
) (values.FieldValue, values.CorrelationIdentifier, bool, bool, error) {
	if outerValue == nil || wholeBinding == nil || outerLayout == nil {
		return nil, values.CorrelationIdentifier{}, false, false, nil
	}
	root, ok := values.AsQuantifiedObjectValue(outerValue.ChildValue())
	if !ok || root.Correlation().IsZero() {
		return nil, values.CorrelationIdentifier{}, false, false, nil
	}
	if path := outerValue.Path(); path != nil && path.IsFrontierPinned() {
		authorizedCorrelation := root.Correlation() == wholeBinding.Correlation()
		if !authorizedCorrelation {
			for _, source := range outerLayout.WindowSources() {
				if source != nil && source.Correlation() == root.Correlation() {
					authorizedCorrelation = true
					break
				}
			}
		}
		if !authorizedCorrelation {
			return nil, values.CorrelationIdentifier{}, false, false, nil
		}
		// Preserve the old ordinal-seed contract. matchJoinPKPredicate has
		// already proved this root belongs to one admitted outer correlation;
		// its frontier-pinned path is the complete ownership proof and must not
		// be re-derived through a retained object window.
		return outerValue, root.Correlation(), false, true, nil
	}
	if root.Correlation() == values.CurrentCorrelation() {
		return nil, values.CorrelationIdentifier{}, false, false, nil
	}
	type candidate struct {
		root   values.QuantifiedObjectValue
		window bool
	}
	candidates := []candidate{{root: wholeBinding}}
	for _, source := range outerLayout.WindowSources() {
		if source == nil || source.Correlation().IsZero() {
			continue
		}
		candidates = append(candidates, candidate{root: source, window: true})
	}

	var admitted values.FieldValue
	var admittedCorrelation values.CorrelationIdentifier
	admittedWindow := false
	claims := 0
	for _, candidate := range candidates {
		if candidate.root.Correlation() != root.Correlation() {
			continue
		}
		normalized, err := values.TranslateLogicalSourceNameNormalization(
			outerValue, root.Correlation(), candidate.root,
		)
		if err != nil {
			return nil, values.CorrelationIdentifier{}, false, false, err
		}
		normalizedField, isField := values.AsFieldValue(normalized)
		if !isField {
			return nil, values.CorrelationIdentifier{}, false, false, fmt.Errorf(
				"correlated fast-path normalization produced %T", normalized,
			)
		}
		normalizedRoot, hasRoot := values.AsQuantifiedObjectValue(
			normalizedField.ChildValue(),
		)
		claimed := normalized != outerValue
		if !claimed && values.FlowedTypesEqual(root, candidate.root) {
			claimed = true
		}
		if !claimed || !hasRoot ||
			normalizedRoot.Correlation() != candidate.root.Correlation() ||
			!values.FlowedTypesEqual(normalizedRoot, candidate.root) ||
			!normalizedField.ResultType().Equals(outerValue.ResultType()) {
			continue
		}
		claims++
		admitted = normalizedField
		admittedCorrelation = candidate.root.Correlation()
		admittedWindow = candidate.window
	}
	if claims != 1 {
		return nil, values.CorrelationIdentifier{}, false, false, nil
	}
	return admitted, admittedCorrelation, admittedWindow, true, nil
}

// typeUnstated reports whether t carries no inferred type — nil, or the
// UnknownType placeholder. Both mean the same thing to a comparison: this side
// has nothing to say, so it can neither confirm nor contradict the other.
func typeUnstated(t values.Type) bool {
	if t == nil {
		return true
	}
	pt, ok := t.(*values.PrimitiveType)
	return ok && pt.TypeCode == values.TypeCodeUnknown
}

// rebaseOuterLegRefsToMerged walks a predicate's values so that references to the
// original join-outer leg IDENTITIES (legAliases, e.g. ["E","D"]) can be placed
// against the inner-join's MERGED row bound under mergedCorr (RFC-141 Phase 2,
// P1a). It is the predicate-shape recursion only — Comparison/And/Or/Not, the
// shapes that can appear in existPreds; other shapes are returned unchanged, and
// what actually happens to a matched reference is rebaseOuterLegValue's three
// arms.
//
// It used to be accurate to say a leg reference `FieldValue{Field:"ID",
// Child:QOV("E")}` BECOMES `FieldValue{Field:"E.ID", Child:QOV(mergedCorr)}`,
// targeting the merged row's qualified "LEG.COL" key. That is no longer what
// happens: the qualified mint is deleted, and where a merged layout IS stated
// the re-anchor is by ORDINAL (Java's PartitionSelectRule.java:296-303), while
// where it is not the reference is handed back on its own leg correlation.
// References to any other alias (the existential inner P, parameters, constants)
// pass through untouched, as before.
// predicateReferencesInnerLeg reports whether a predicate references any
// correlation in the existential inner's FROM-source-alias set (innerLegs) —
// i.e. it touches the existential inner subquery and must be evaluated BELOW the
// FirstOrDefault (against the inner row), not above/around the FlatMap (against
// the outer row(s) alone).
//
// This is POSITIVE membership in the KNOWN inner-leg set, not the negation
// "references any correlation that is NOT the outer". The two disagree on a
// correlation that is neither outer NOR an inner leg: an UNCORRELATED SCALAR
// SUBQUERY in a predicate (`price > (SELECT MAX(x) FROM t2)`) carries its own
// ScalarSubqueryValue alias (a non-outer correlation), and a parameter marker
// may too. Those are pre-evaluated EXTERNAL bindings, never inner table legs;
// the absence test wrongly routed them below the FOD where, alongside an empty
// NOT-EXISTS, they never evaluated and the comparison was silently dropped
// (RFC-141 R4). Membership in innerLegs keeps the multi-table
// fix (every inner leg routes below) AND keeps such external-binding predicates
// outer-side (the comparison actually filters the outer row).
func predicateReferencesInnerLeg(p predicates.QueryPredicate, innerLegs map[values.CorrelationIdentifier]struct{}) bool {
	for corr := range predicates.GetCorrelatedToOfPredicate(p) {
		if _, ok := innerLegs[corr]; ok {
			return true
		}
	}
	return false
}

// collectInnerLegAliases admits declared inner sources only when innerCorr names
// one of them; an opaque existential binding must not capture a shadowed outer.
func collectInnerLegAliases(innerRef *expressions.Reference, innerCorr values.CorrelationIdentifier) map[values.CorrelationIdentifier]struct{} {
	declared := map[values.CorrelationIdentifier]struct{}{}
	if innerRef != nil {
		visited := map[*expressions.Reference]struct{}{}
		var walk func(r *expressions.Reference)
		walk = func(r *expressions.Reference) {
			if r == nil {
				return
			}
			r = r.Canonical()
			if _, seen := visited[r]; seen {
				return
			}
			visited[r] = struct{}{}
			for _, m := range r.Members() {
				if sel, ok := m.(*expressions.SelectExpression); ok {
					for _, a := range sel.GetSourceAliases() {
						if a != "" {
							declared[values.NamedCorrelationIdentifier(a)] = struct{}{}
						}
					}
				}
				for _, q := range m.GetQuantifiers() {
					if q.Kind() == expressions.QuantifierForEach || q.Kind() == expressions.QuantifierPhysical {
						declared[q.GetAlias()] = struct{}{}
					}
					walk(q.GetRangesOver())
				}
			}
		}
		walk(innerRef)
	}

	// SQL-owned inputs keep their WHERE predicates inside the child; only legacy
	// explicit source bindings expose child aliases to the parent's predicates.
	out := map[values.CorrelationIdentifier]struct{}{innerCorr: {}}
	if _, ok := declared[innerCorr]; ok {
		for a := range declared {
			out[a] = struct{}{}
		}
	}
	return out
}

func correlatedExistsComparisonRange(
	outerValue values.FieldValue,
	outerCorrelation values.CorrelationIdentifier,
) (*predicates.ComparisonRange, bool) {
	correlatedOperand, ok := correlatedFastPathOperand(outerValue, outerCorrelation)
	if !ok {
		return nil, false
	}
	comparison := &predicates.Comparison{
		Type:    predicates.ComparisonEquals,
		Operand: correlatedOperand,
	}
	mergeResult := predicates.EmptyComparisonRange().Merge(comparison)
	return mergeResult.Range, mergeResult.Complete()
}

// scalarSubqueryAliasesOfPredicate collects the correlation aliases a
// predicate references through ScalarSubqueryValue nodes — STRUCTURAL
// detection (the node type carries its own alias), never name matching. These
// aliases are pre-evaluated external bindings resolved from the root
// evaluation context, not quantifier legs: rebase authorities and buried-ref
// declines must pass them through.
func scalarSubqueryAliasesOfPredicate(p predicates.QueryPredicate) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	// ReplaceValues already visits every value node pre-order (the legRowTypes
	// idiom) — inspect v directly, no nested walk.
	predicates.ReplaceValues(p, func(v values.Value) values.Value {
		if ssv, ok := v.(*values.ScalarSubqueryValue); ok {
			out[ssv.Alias] = struct{}{}
		}
		return v
	})
	return out
}

// matchJoinPKPredicate reports the OUTER-side comparand of an equality
// predicate shaped `outer.FK = inner.<key>` (or reversed), where `<key>` is
// the inner leg's primary-key or index first column. nil means no match.
//
// The inner side is matched by column IDENTITY, not by leaf name: keyIdent is
// the metadata key column resolved ONCE against the inner leg's own row layout
// (the boundary rule), and frontier is that layout. See readsKeyColumn for the
// Java citations — Java matches a key column through Placeholder/semanticEquals
// on resolved ordinals and never compares a column name here at all.
//
// There is deliberately no third, "deep-flowed" arm. One existed, accepting an
// outer comparand on ANY leg other than the inner one so a re-enumerated
// multi-way chain could probe through a table buried inside the outer
// sub-join. The exact fast-path admission now names only the complete outer
// binding and the selected layout's declared retained windows; an unrelated
// buried leg is not one of those authorities. Re-arming a deeper capability
// must therefore go through the buried-leg rebase rather than a silent
// bare-name read of the merged row.
func (r *ImplementNestedLoopJoinRule) matchJoinPKPredicate(
	cp *predicates.ComparisonPredicate,
	outerCorr, innerCorr values.CorrelationIdentifier,
	keyIdent values.ColumnIdentity,
	frontier values.OrdinalDomain,
) values.FieldValue {
	lhsFV, lhsOk := values.AsFieldValue(cp.Operand)
	rhsFV, rhsOk := values.AsFieldValue(cp.Comparison.Operand)
	if !lhsOk || !rhsOk {
		return nil
	}
	lhsLeg, lhsHasLeg := legCorrelationOf(lhsFV)
	rhsLeg, rhsHasLeg := legCorrelationOf(rhsFV)
	if !lhsHasLeg || !rhsHasLeg {
		return nil
	}
	if values.SameLeg(lhsLeg, outerCorr) && readsKeyColumn(rhsFV, innerCorr, keyIdent, frontier) {
		return lhsFV
	}
	if values.SameLeg(rhsLeg, outerCorr) && readsKeyColumn(lhsFV, innerCorr, keyIdent, frontier) {
		return rhsFV
	}
	return nil
}

// legCorrelationOf returns the CORRELATION whose row a comparand reads its
// column off — RFC-197's first identity element, and the only thing the
// alias-only callers ever wanted out of the old fieldValueAliasAndCol.
//
// The correlation comes STRUCTURALLY from a direct QuantifiedObjectValue
// child. A fused multi-accessor path (Child=QOV directly, Resolved=[ADDRESS,
// ID]) declines: it reads a column of a NESTED record, so the quantifier's row
// is not the layout its leaf names, and reporting the root quantifier would
// let `inner.address.id` impersonate the table's real top-level `ID` — a
// wrong-rows rewrite, not merely a worse plan. Same allowlist as
// correlatedFieldOf (fk_chain_cardinality.go) and correlatedInnerField
// (plans/cost_joins.go).
//
// Not-ok is the FAIL-CLOSED answer; every caller treats it as "cannot state
// which leg this reads" and declines the rewrite.
func legCorrelationOf(fv values.FieldValue) (values.CorrelationIdentifier, bool) {
	if fv == nil {
		return values.CorrelationIdentifier{}, false
	}
	if qov, ok := values.AsQuantifiedObjectValue(fv.ChildValue()); ok {
		if fv.Path() == nil || fv.Path().Len() != 1 {
			return values.CorrelationIdentifier{}, false
		}
		return qov.Correlation(), true
	}
	// A CHILDLESS value states no quantifier. There used to be an arm here that
	// recovered one by slicing the qualifier out of the display name — the
	// qualified-name CHANNEL (RFC-197 bucket 6). It is gone rather than
	// retagged, because keeping it would have moved a name decision somewhere
	// the build-time gate cannot see: the slice fed a CorrelationIdentifier
	// constructor, and the gate deliberately does not flag construction, so the
	// site would have gone quiet while still deciding which leg a value reads
	// from how it is spelled. A migration that launders a decision into
	// invisibility is worse than one that leaves it listed.
	//
	// Failing closed here lets matchJoinPKPredicate decline the rewrite rather
	// than read a wrong slot. Predicate pushdown uses the complete predicate
	// correlation set instead: ignoring an unrecognized field in that decision
	// could hide a sibling dependency while another field licenses the push.
	return values.CorrelationIdentifier{}, false
}

// readsKeyColumn reports whether fv is a bare reference to keyIdent's column,
// read off the leg bound under legCorr.
//
// This is the identity comparison that replaces the leaf-name match. Java
// never asks this question by name: an index/PK key column becomes a
// Placeholder at candidate-expansion time and the query predicate is matched
// to it by Value.semanticEquals under a ValueEquivalence
// (PredicateWithValueAndRanges.java:312-323, Value.java:763-771), where
// FieldValue.equalsWithoutChildren compares the resolved field PATH
// (FieldValue.java:214-216) and ResolvedAccessor.equals compares the ORDINAL
// ONLY (FieldValue.java:683-684). The metadata name is resolved to that
// ordinal exactly once, in FieldValue.resolveFieldPath
// (FieldValue.java:270-298), and is dead weight afterwards — Java even says so
// where it kept one for debugging (ScanWithFetchMatchCandidate.java:123: "field
// names are for debugging purposes only, we should probably use field ordinals
// here instead").
//
// keyIdent is that once-resolved metadata name, stated in the inner leg's own
// row layout; frontier is that same layout. A comparand whose ordinal indexes
// some OTHER layout fails OrdinalIn and declines rather than matching on the
// name it happens to share.
func readsKeyColumn(
	fv values.FieldValue,
	legCorr values.CorrelationIdentifier,
	keyIdent values.ColumnIdentity,
	frontier values.OrdinalDomain,
) bool {
	id, ok := values.CorrelatedFieldIdentityIn(fv, frontier)
	if !ok {
		return false
	}
	return values.SameLeg(id.Correlation, legCorr) &&
		id.Domain == keyIdent.Domain && id.Ordinal == keyIdent.Ordinal
}

// correlatedFastPathOperand builds the outer-side operand pushed into the
// parameterized inner PK/index scan, or declines.
//
// A BAKED ordinal ref (FrontierPinned — the ordinal-seed contract) is used
// AS-IS: it already reads its outer column POSITIONALLY off the merged row
// bound under outerCorrelation, and re-deriving it by bare NAME would misread a
// SHADOWED or duplicate column name in the merged row — the unnest's AS/AT
// alias and an outer column can share a name, and a bare
// `QOV(outer).<name>` read then resolves to the element instead of the outer
// column (`FROM t, t.arr AS ID WHERE EXISTS(u.id = t.id)` probed U with the
// element and dropped every row).
//
// A LAZY ref (no resolved path at all) DECLINES. It used to be rebuilt as a
// bare `QOV(outer).<name>`, which is not a weaker operand but an UNEVALUABLE
// one: FieldValue.evaluateOrdinal has no runtime name-resolution fallback and
// answers OrdinalResolutionError{Ordinal: -1} for any unbaked reference
// (values.go:789-793, "There is NO runtime name-resolution fallback"). So that
// arm could only ever have manufactured a plan that fails loud at execution;
// declining hands the query to the general correlated path, which rebases the
// reference properly. Nothing in the explaindiff corpus reaches it.
func correlatedFastPathOperand(
	outerVal values.FieldValue,
	outerCorrelation values.CorrelationIdentifier,
) (values.Value, bool) {
	path := outerVal.Path()
	if path != nil && path.IsFrontierPinned() {
		return outerVal, true
	}
	// A SOURCE-RELATIVE bake (the resolver's construction-time
	// ordinal, addressed to a real SQL source) transfers to the rebuilt operand
	// verbatim. matchJoinPKPredicate first restricts the operand to an explicit
	// whole-row or authored source correlation, and
	// admitCorrelatedFastPathOuterValue then proves that exact object against the
	// selected layout. The declared-column-order ordinal therefore reads the
	// right source slot without a name lookup.
	// SourceRelativeBaked() requires len(Accessors) == 1, so this ADMITS only a FLAT outer reference; a nested descent on the outer source is not eligible for the fast path.
	if path != nil && path.Len() == 1 && path.RootDomain().IsKnown() {
		// The rebuilt operand's DISPLAY name. Its identity is the ordinal
		// passed beside it; this string is never compared, keyed or resolved,
		// and the constructor is the one place RFC-197 leaves a name
		// legitimate. It is taken VERBATIM: there used to be a branch here
		// that sliced a qualifier out of a CHILDLESS reference's dotted
		// display name (the qualified-name channel, RFC-197 bucket 6), and it
		// is unreachable now because exact fast-path admission requires a direct
		// QuantifiedObjectValue child before this helper runs.
		qov, ok := values.AsQuantifiedObjectValue(outerVal.ChildValue())
		if !ok || qov.Correlation() != outerCorrelation {
			return nil, false
		}
		return outerVal, true
	}
	return nil, false
}

func splitExistentialRegularPredicates(
	regularPreds []predicates.QueryPredicate,
	innerLegs map[values.CorrelationIdentifier]struct{},
) (joinPreds, outerOnlyPreds, existentialResiduals []predicates.QueryPredicate, err error) {
	// Split the non-EXISTS predicates: anything that references the INNER
	// subquery filters the inner rows BELOW the FOD (so the FOD picks the first
	// surviving match); a predicate that references ONLY the outer (or a
	// pre-evaluated external binding) filters the outer above the FlatMap.
	//
	// The discriminator is POSITIVE membership in the existential inner's
	// FROM-source-alias set (innerLegs): a predicate routes below the FOD iff it
	// references a correlation IN that set. innerLegs is `{innerCorr}` ∪ {all
	// FROM-source aliases the existential subplan declares} — for a single-table
	// inner the one renamed inner correlation, for a multi-table FROM inner like
	// `EXISTS (SELECT 1 FROM t2, t3 WHERE t2.t1_id = t1.id)` EVERY leg (t2, t3).
	//
	// Earlier rounds tested by ABSENCE — "references any correlation other than
	// the outer". That over-routed: an UNCORRELATED SCALAR SUBQUERY in a
	// predicate (`price > (SELECT MAX(x) FROM t2)`) has its OWN alias
	// (ScalarSubqueryValue.GetCorrelatedTo adds it) that is non-outer yet NOT an
	// inner leg — it is a pre-evaluated external binding. The absence test pushed
	// that scalar predicate BELOW the FOD; alongside an empty NOT-EXISTS it never
	// evaluated (the empty FOD's IS-NULL residual admitted every outer row), so
	// the scalar comparison was silently dropped (RFC-141 R4). Routing
	// by inner-leg-set MEMBERSHIP keeps the multi-table fix (all inner legs
	// route below, where the merged inner row's qualified leg keys T2.T1_ID and
	// the live outer binding both resolve) AND keeps scalar-subquery / parameter /
	// other external-binding predicates outer (where their pre-evaluated value is
	// read and the comparison actually filters the outer row). innerLegs is
	// computed above (the hoist uses the same routing authority).
	for _, p := range regularPreds {
		if predicates.ContainsExistentialPredicate(p) {
			residual, convErr := predicates.ToResidualPredicate(p)
			if convErr != nil {
				return nil, nil, nil, convErr
			}
			existentialResiduals = append(existentialResiduals, residual)
		} else if predicateReferencesInnerLeg(p, innerLegs) {
			joinPreds = append(joinPreds, p)
		} else {
			outerOnlyPreds = append(outerOnlyPreds, p)
		}
	}
	return joinPreds, outerOnlyPreds, existentialResiduals, nil
}

func verifyExistentialInnerLegCorrelations(
	joinPreds []predicates.QueryPredicate,
	outerCorr values.CorrelationIdentifier,
	windowsHoisted bool,
	innerLegs map[values.CorrelationIdentifier]struct{},
	outerLayoutPlan plans.RecordQueryPlan,
) bool {
	// Below-FOD OUTER-LEG references. When the outer box's result value is a
	// baked ordinal seed, its output row is the merged POSITIONAL row: a
	// below-FOD buried-leg reference (`b.emp_id = e.id`, e a leg of the box)
	// was already rebased, above this point (windowsHoisted), to a BAKED
	// ofOrdinalNumber over the box's binding (outerCorr) at
	// legOffset+columnOrdinal. This is the 2-quantifier (1 outer + 1 inner)
	// counterpart of the existential peel's 3-quantifier (2 ForEach +
	// 1 Existential) ordinal rebase; the executor binds the box row
	// positionally through the FlatMap's identity result value plus these
	// baked inner references over outerCorr. Re-running the window rebase
	// here would DOUBLE-rebase (the merged corr coincides with the inner-leg
	// window key) — the whole reason the rebase was hoisted.
	//
	// A NON-windowed outer (no ordinal seed windows) FAILS CLOSED: a
	// below-FOD predicate referencing any alias beyond the binding alias and
	// the existential inner's own legs is a buried reference this builder
	// cannot bind — it would silently resolve against the wrong row. Decline
	// the yield; do not gamble on the correlation-unchecked fallback.
	if len(joinPreds) == 0 || outerCorr.Name() == "" || windowsHoisted {
		return true
	}
	for _, p := range joinPreds {
		corrSet := predicates.GetCorrelatedToOfPredicate(p)
		if corrSet == nil {
			corrSet = map[values.CorrelationIdentifier]struct{}{}
		}
		// A scalar-subquery alias is NOT a buried leg: its value is
		// pre-evaluated into the ROOT evaluation context, which every
		// below-FOD filter arm threads (RowContext/positional/strict
		// and passesJoinPredicatesLegs all attach ScalarSubqueries) —
		// so the reference resolves without any rebase authority.
		// Declining on it turned a valid scalar-in-EXISTS conjunct
		// into a loud 0AF00 (the class-K limitation).
		scalarAliases := scalarSubqueryAliasesOfPredicate(p)
		for a := range corrSet {
			// EXACT identifier comparisons (like the innerLegs
			// lookup): CorrelationIdentifier is case-sensitive by
			// design, and a fold here would fail OPEN — a
			// case-variant alias would skip the decline this guard
			// exists for. A mismatch declines (fails closed).
			if a == outerCorr {
				continue
			}
			if _, ok := innerLegs[a]; ok {
				continue
			}
			if _, ok := scalarAliases[a]; ok {
				continue
			}
			// A collision-free whole-row alias deliberately leaves an
			// exact retained scalar source at its authored correlation. The
			// selected outer layout is the only authority that can distinguish
			// that source from an unbindable buried leg. Admit the correlation
			// only when every exact QOV with that identity in this predicate is
			// provided by the layout; a same-spelled foreign type stays loud.
			if predicateCorrelationProvidedByOuterLayout(p, outerLayoutPlan, a) {
				continue
			}
			return false
		}
	}
	return true
}
