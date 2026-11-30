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

// rewriteUnnestPredicate rewrites a WHERE predicate's references to a lateral
// unnest's AS/AT columns so they match what the inner Explode actually flows,
// then the NLJ rule pushes the rewritten predicate into the inner Explode filter
// (Java's `EXPLODE … | FILTER …`). The unnest's WHERE references are
// `FieldValue{Field:<alias>, Child:QOV(unnestCorr)}` (the virtual scope source
// resolves the AS/AT columns to a field over the unnest correlation). What the
// inner Explode flows depends on the ordinality:
//
//   - WITH ORDINALITY: the inner flows a 2-field record (`_0`=element,
//     `_1`=ordinal). Rewrite the AS reference to ordinal field 0 and the AT
//     reference to ordinal field 1 (`FieldValue{_0|_1, QOV}`) — Java's
//     `FieldValue.ofOrdinalNumber(qov, 0|1)`.
//
//   - NON-ORDINAL: the inner flows the BARE SCALAR element (no struct). The AS
//     reference must collapse to the WHOLE `QuantifiedObjectValue(unnestCorr)`
//     (the scalar itself), NOT a FieldValue over it — a FieldValue would read a
//     named subfield of a scalar and evaluate NULL, filtering everything out.
//     This mirrors Java's `generateCorrelatedFieldAccess` primitive branch, which
//     binds the alias directly to `resultingQuantifier.getFlowedObjectValue()`
//     (the QOV) rather than a FieldValue accessor. RFC-142.
func rewriteUnnestPredicate(p predicates.QueryPredicate, u *logical.LogicalUnnest) predicates.QueryPredicate {
	unnestCorr := unnestSourceCorrelation(u)
	asAlias := unicode15.ToUpperString(u.Alias)
	atAlias := unicode15.ToUpperString(u.AtAlias)
	withOrdinality := u.AtAlias != ""
	rewriteValue := func(v values.Value) values.Value {
		if v == nil {
			return v
		}
		return values.Replace(v, func(node values.Value) values.Value {
			fv, ok := values.AsFieldValue(node)
			if !ok {
				return node
			}
			// A correlated-primary unnest is resolved as a one-column LOCAL
			// virtual source inside the EXISTS scope. Its element reference is
			// therefore a source-relative baked leaf (E#0), not the correlated
			// FieldValue(QOV(E), E) produced by an ordinary lateral join. The
			// Explode still flows the primitive element as the whole QOV. Admit
			// exactly that standalone shape here: correlated collection,
			// no ordinality, the explicit element alias, and source ordinal 0.
			// A field below a record element has a child or a longer path and
			// remains a real field access.
			if _, hasOwner := values.AsQuantifiedObjectValue(fv.ChildValue()); !hasOwner {
				return node
			}
			qov, ok := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !ok || qov.Correlation() != unnestCorr {
				return node
			}
			// A reference that DESCENDED into the element (`i.sku`) names a
			// MEMBER of the element, and no member is the element itself. The arms
			// below answer "this reference IS the whole flowed element (or its
			// ordinality companion)", so a descent must not reach them: the element
			// QOV they return carries the descent nowhere, and returning it reads
			// the whole struct where a member was asked for.
			//
			// The gate is on the ACCESSOR COUNT and cannot be on fv.Field, because
			// the name is one segment of the path and so collides by construction.
			// Under the mint that named a fused value after its ROOT it collided
			// ALWAYS — the root of a descent through an unnest binding IS the alias,
			// so every `i.<member>` matched here and was replaced by the bare
			// element (measured: `WHERE i.sku = 'x'` over `orders.items AS i`
			// reached this switch with Field="I"). Naming the fused value after its
			// LEAF narrows that to the shapes where a member is spelled like the
			// alias (`AS sku` … `sku.sku`) — narrower, and still wrong. Neither is a
			// question one segment can answer, so the arity is what decides.
			//
			// The comment above already asserted that "a field below a record
			// element has a child or a longer path and remains a real field access".
			// The longer-path half of that was never tested; this is it.
			if fv.Path().Len() > 1 {
				return node
			}
			switch unicode15.ToUpperString(fv.DisplayName()) {
			case asAlias:
				if asAlias != "" {
					if withOrdinality {
						if resolved, err := values.ResolveFieldOrdinals(qov, []int{0}); err == nil {
							return resolved
						}
						return node
					}
					// Bare scalar element: the alias IS the whole flowed object.
					return qov
				}
			case atAlias:
				if atAlias != "" {
					if resolved, err := values.ResolveFieldOrdinals(qov, []int{1}); err == nil {
						return resolved
					}
					return node
				}
			}
			return node
		})
	}
	return predicates.TransformEmbeddedValues(p, rewriteValue)
}

// buriedUnnestLegs collects every lateral-unnest leg in `op` whose element/ordinal
// columns survive into the outer (NON-rightmost) join's merged row — i.e. an unnest
// BURIED in the left subtree of a 3+-source FROM list (`FROM T1, T1.arr AS V, U`,
// where the outer LogicalJoin's Right is U and the unnest is in its Left). Mirrors
// the `containsLateralUnnest` recursion (and `outerBoundAliases`): it does NOT
// descend into a CTE / derived-table Body — a
// derived source is its own FROM scope, and its inner unnest belongs to that scope,
// not the current one. RFC-142.
func buriedUnnestLegs(op logical.LogicalOperator) []*logical.LogicalUnnest {
	var out []*logical.LogicalUnnest
	var walk func(logical.LogicalOperator)
	walk = func(o logical.LogicalOperator) {
		if o == nil {
			return
		}
		if u, ok := o.(*logical.LogicalUnnest); ok {
			out = append(out, u)
			return
		}
		if cte, ok := o.(*logical.LogicalCTE); ok {
			// A derived/CTE source is its own FROM scope; only its visible Main.
			walk(cte.Main)
			return
		}
		for _, c := range o.Children() {
			walk(c)
		}
	}
	walk(op)
	return out
}

// predicateRefsCorrelation reports whether predicate p references the
// correlation identifier corr anywhere in its value tree (GetCorrelatedTo).
func predicateRefsCorrelation(p predicates.QueryPredicate, corr values.CorrelationIdentifier) bool {
	if p == nil {
		return false
	}
	_, ok := predicates.GetCorrelatedToOfPredicate(p)[corr]
	return ok
}

// pushBuriedUnnestPredicateDown rewrites the logical tree so a WHERE conjunct that
// filters a BURIED lateral-unnest element/ordinal — an unnest that is NOT the
// rightmost FROM item (`FROM T1, T1.arr AS V, U WHERE V > 0`, where the outer
// LogicalJoin's Right is U and the unnest is in its Left) — is pushed DOWN to a
// LogicalFilter wrapping the inner join in which the unnest IS the rightmost source.
// That makes the buried case structurally identical to the direct
// `FROM T1, T1.arr AS V WHERE V > 0` shape, so the SAME proven direct-unnest WHERE
// path (rewriteUnnestPredicate → folded into the inner Explode's PredicatesFilter,
// Java's `EXPLODE … | FILTER …`) handles it — for EVERY comparison operator. Left at
// the OUTER NestedLoopJoin the element reference would read the FlatMap binding under
// an ambiguous correlation and evaluate NULL → every matching row dropped (P1,
// silent-wrong).
//
// Only a conjunct that references the buried unnest's correlation AND no source
// OUTSIDE join.Left (i.e. not the rightmost-leg join.Right) is pushed — a conjunct
// also referencing the rightmost leg (`V = U.x`) is a genuine cross-leg join
// predicate and STAYS at the outer level. The returned operator is the restructured
// tree (`Join(Filter(Left, pushedConjuncts), Right)` under the residual
// LogicalFilter); when nothing is pushable f is returned unchanged so non-buried and
// pure-cross-leg shapes are untouched. RFC-142.
//
// EXISTS composition (silent-wrong): this push runs BEFORE the
// EXISTS early-return in translateFilter so a buried-unnest element/ordinal filter
// combined with EXISTS (`FROM T1, T1.arr AS V, U WHERE V > 1 AND EXISTS (…)`) is
// pushed into the inner Explode FIRST. Otherwise the EXISTS dispatch routes the
// whole filter through the generic join+EXISTS path (translateJoinWithExists), which
// appends `V > 1` to the outer NLJ's predicates where QOV(V) is UNBOUND → every
// matching row silently dropped. Only the buried-unnest NON-EXISTS conjuncts move
// down; the EXISTS subqueries + their existential markers (extractExistsPredicates)
// stay in the residual outer filter so the existential semi-join is preserved.
func pushBuriedUnnestPredicateDown(f *logical.LogicalFilter) *logical.LogicalFilter {
	if f == nil || f.Predicate == nil {
		return f
	}
	join, ok := f.Input.(*logical.LogicalJoin)
	if !ok || join.Kind != logical.JoinInner {
		return f
	}
	// Only the BURIED shape: the rightmost source (join.Right) is NOT itself the
	// unnest (that direct shape is handled by the existing path), but join.Left
	// contains one or more buried unnest legs.
	if _, rightIsUnnest := join.Right.(*logical.LogicalUnnest); rightIsUnnest {
		return f
	}
	buried := buriedUnnestLegs(join.Left)
	if len(buried) == 0 {
		return f
	}
	// The aliases bound by the RIGHTMOST leg (join.Right) — a conjunct that
	// references any of these is a cross-leg predicate and must NOT be pushed
	// below the join.
	rightAliases := outerBoundAliases(join.Right)

	conjuncts := splitNonExistsPredicates(f.Predicate)
	var pushed, residual []predicates.QueryPredicate
	for _, c := range conjuncts {
		corrSet := predicates.GetCorrelatedToOfPredicate(c)
		// References the rightmost leg? → cross-leg, stays at the outer level.
		refsRight := false
		for ra := range rightAliases {
			if _, ok := corrSet[values.NamedCorrelationIdentifier(ra)]; ok {
				refsRight = true
				break
			}
		}
		// References any buried unnest's element/ordinal correlation?
		refsUnnest := false
		for _, u := range buried {
			if predicateRefsCorrelation(c, unnestSourceCorrelation(u)) {
				refsUnnest = true
				break
			}
		}
		if refsUnnest && !refsRight {
			pushed = append(pushed, c)
		} else {
			residual = append(residual, c)
		}
	}
	if len(pushed) == 0 {
		return f
	}

	// Wrap join.Left in a LogicalFilter carrying the pushed conjuncts (where the
	// unnest is the rightmost source → the direct-unnest WHERE path fires), then
	// re-join with join.Right. The residual conjuncts stay in the outer filter.
	innerFilter := &logical.LogicalFilter{Input: join.Left, Predicate: andOf(pushed)}
	newJoin := &logical.LogicalJoin{
		Left:        innerFilter,
		Right:       join.Right,
		Kind:        join.Kind,
		OnText:      join.OnText,
		OnPredicate: join.OnPredicate,
	}
	// When the original filter carried EXISTS, the existential markers
	// (ExistentialValuePredicate / NOT(...)) and their subqueries MUST survive in
	// the residual outer filter — splitNonExistsPredicates dropped the markers, so
	// re-attach them. The EXISTS dispatch in translateFilter then runs on the
	// restructured tree (the buried-unnest element conjuncts already pushed into the
	// inner Explode) and threads only the existential + remaining outer conjuncts to
	// the semi-join. RFC-142.
	residualPreds := append([]predicates.QueryPredicate{}, residual...)
	residualPreds = append(residualPreds, extractExistsPredicates(f.Predicate)...)
	return &logical.LogicalFilter{
		Input:                      newJoin,
		Predicate:                  andOf(residualPreds),
		ExistsSubqueries:           f.ExistsSubqueries,
		ScalarSubqueries:           f.ScalarSubqueries,
		CorrelatedScalarSubqueries: f.CorrelatedScalarSubqueries,
	}
}

// rebaseUnnestOuterLegPredicate rewrites references to an outer-table leg alias
// (outerLegs — the FROM-source aliases bound under the unnest's outer FlatMap,
// e.g. T1) so they resolve against the unnest FlatMap's MERGED output row bound
// under mergedCorr (the unnest's AS/AT alias). A leg reference
// `FieldValue{Field:"ID", Child:QOV("T1")}` becomes
// `FieldValue{Field:"T1.ID", Child:QOV(mergedCorr)}` — the qualified "LEG.COL"
// key the unnest FlatMap output carries (the executor's mergeRows). This is the
// query-package twin of the cascades NLJ rule's rebaseOuterLegRefsToMerged (the
// real-JOIN+EXISTS path); both turn an outer-leg-qualified residual into a read
// off the existential outer's merged binding. References to the unnest element
// (the merged corr itself) or to the existential inner pass through untouched.
// RFC-142.
// site names WHICH of the five callers reached it, so the unnest leg-mint
// census can report them apart. The five are not one arm — three sit in an
// explicit `!seedWindowed` / `!ordinalSeed` else-branch and two apply no seed
// test at all — and a conversion driven by flipping a seed test moves only the
// first three. It is a PARAMETER rather than a call-site counter so that a new
// caller has to state which population it joins.
func rebaseUnnestOuterLegPredicate(
	p predicates.QueryPredicate,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
	mergedType *values.RecordType,
	site values.UnnestLegMintSite,
) (predicates.QueryPredicate, bool) {
	// Counted BEFORE the inert guard, deliberately. A site that is reached with
	// nothing to rewrite and a site that is never reached print the same zero
	// once the guard has run, and they mean opposite things: the first is a live
	// arm carrying no traffic, the second is dead code.
	census := values.Census()
	if census != nil {
		census.UnnestLegMintCall(site)
	}
	if p == nil || len(outerLegs) == 0 {
		return p, true
	}
	needsRebase := false
	for correlation := range predicates.GetCorrelatedToOfPredicate(p) {
		if _, isOuterLeg := outerLegs[unicode15.ToUpperString(correlation.Name())]; isOuterLeg {
			needsRebase = true
			break
		}
	}
	// A record-valued UNNEST element makes the seed non-windowed, so there is
	// no merged row type to name-key. That is irrelevant when this predicate
	// reads only the element and existential inner: no outer-table leg needs a
	// rewrite. Preserve it verbatim; an actual outer-leg read still requires the
	// exact merged carrier below and fails closed when that carrier is absent.
	if !needsRebase {
		return p, true
	}
	if mergedType == nil {
		return p, false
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
			fv, isField := values.AsFieldValue(node)
			if !isField {
				return node
			}
			qov, hasOwner := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !hasOwner {
				return node
			}
			leg := unicode15.ToUpperString(qov.Correlation().Name())
			if _, isOuterLeg := outerLegs[leg]; !isOuterLeg {
				return node
			}
			// Read the qualified "LEG.COL" key off the merged unnest output. The
			// field already carries a bare column name here (resolved against the
			// outer table source), so prefix it with the leg alias.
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
			minted := leg + "." + unicode15.ToUpperString(rootName)
			if census != nil {
				census.UnnestLegMintName(site, minted)
			}
			slot, found := mergedType.FieldIndexUnique(minted)
			if !found {
				ok = false
				return node
			}
			resolvedPath := append([]int{slot}, path[1:]...)
			resolved, err := values.ResolveFieldOrdinals(mergedQOV, resolvedPath)
			if err != nil || resolved.Type() == nil || !resolved.Type().Equals(fv.ResultType()) {
				ok = false
				return node
			}
			return resolved
		})
	}
	return predicates.TransformEmbeddedValues(p, rewrite), ok
}

// chainedSpineConjunct re-roots a WHERE conjunct merged into a spine link's
// select (join = the spine below the link ⋈ the link; sel = its translation),
// its element/AT refs already rewritten to what the link's Explode flows.
//
// CHAINED unnest (`FROM t, t.a AS x, x.b AS y`): rebase outer-col refs PER
// conjunct, gated on PUSHABLE-TO-SCAN (correlated-to ⊆ outer base legs). A
// conjunct referencing an in-chain element (x/y) is NOT scan-pushable — it bakes
// POSITIONALLY over ordinalLegType(join.Left) (the outer QOV's own type) so an
// ofOrdinal resolves on the ordinal row at every level CNF + pushdown lands it
// (a name key would strand ordinal -1, so an ordinalized OR malformed-plans). An
// outer-col-ONLY conjunct stays lazy (SARG on Scan(t)). A seed with no positional
// authority → decline (correct-or-loud). This path is linearity-agnostic:
// ordinalLegType accumulates every link's columns in spine order regardless of
// ownership topology, so fork spines rebase identically.
func (t *cascadesTranslator) chainedSpineConjunct(
	tc translateCtx,
	join *logical.LogicalJoin,
	sel *expressions.SelectExpression,
	pred predicates.QueryPredicate,
) (predicates.QueryPredicate, bool) {
	mergedCorr := values.NamedCorrelationIdentifier(sourceBinding(join.Left))
	outerLegs := unnestOuterLegAliases(join.Left, mergedCorr)
	_, ordinalSeed := sel.GetResultValue().(*values.RecordConstructorValue)
	ordType := t.ordinalLegType(tc, join.Left)
	bakeElements := func(p predicates.QueryPredicate) (predicates.QueryPredicate, bool) {
		return t.rebaseSpineElementRefs(tc, p, join.Left, mergedCorr, ordType)
	}
	return rebaseChainedOuterLegPredicate(pred, outerLegs, mergedCorr, ordType, ordinalSeed, bakeElements)
}

// rebaseChainedOuterLegPredicate rebases outer-leg references PER CONJUNCT for a CHAINED
// unnest (`FROM t, t.a AS x, x.b AS y`). The discriminator is PUSHABLE-TO-SCAN, expressed
// structurally as "correlated-to ⊆ outerLegs": a conjunct whose every referenced correlation
// is an outer base leg (outerLegs, e.g. {t}) is pushed by PushFilterBelowJoinRule down toward
// Scan(t) where t is directly correlated — leave its refs lazy (QOV(t)) so they resolve as a
// SARG. A conjunct referencing ANY correlation bound INSIDE the chained structure (the
// first-link element x, the second-link element y) is NOT scan-pushable: it stays at the
// FlatMap/Explode level whose row is the ordinal merged row, so bake its outer-leg refs
// POSITIONALLY over ordType — ordinalLegType(j.Left), the SAME type the seed's outer leg run
// uses. Positional, NOT a name key: after this predicate is merged into the ordinal select,
// NormalizePredicatesRule distributes an OR to CNF and PredicatePushDownRule pushes each clause
// to whichever level its quantifiers allow. A name accessor resolves on the merged row ONLY at
// the inner Explode but STRANDS (ordinal -1) on the first-link ordinal FlatMap where a pushed
// PURE-OUTER CNF clause (`t.id=10 OR t.id=3` from `(t.id=10 AND y>2) OR (t.id=3 AND y<5)`)
// lands; an ofOrdinal over ordType (= the outer QOV's own type, so the baked QOV MATCHES the
// seed's — no drift tripwire) resolves on the ordinal row at BOTH levels. Splits the top-level
// AND (bakeConjuncts discipline) so a straddling `t.id = y` bakes positionally while a sibling
// `t.id = 1` (outer-only) stays lazy. Returns ok=false (→ caller declines to name-model,
// correct-or-loud) when a non-pushable conjunct cannot be positionally baked (no windowed type).
//
// SEED-FORM ENFORCED by the ordinalSeed arg (NOT the chain depth): the POSITIONAL bake fires
// ONLY over an ORDINAL seed; a NAME-MODEL seed takes the NAME-KEY rebase (its merged row carries
// qualified `leg.col` keys). The caller sets ordinalSeed from `sel`'s own RC (`!AnchoredJoin`) —
// so ANY chained unnest that declined to name-model (a 3+-link chain via clusterArity poison, a
// 2-chain buried behind a trailing table, or a `!ok` positional decline) correctly keeps the
// name-key rebase, exactly as before this slice. The positional bake is validated only for the
// ordinalizing 2-CHAIN; a 3+-link chain's ordinalization + its mixed-inner-ref placement (the
// strand living in pushBuriedUnnestPredicateDown/rewriteUnnestPredicate) is the deeper-nesting
// slice.
func rebaseChainedOuterLegPredicate(
	p predicates.QueryPredicate,
	outerLegs map[string]struct{},
	mergedCorr values.CorrelationIdentifier,
	ordType *values.RecordType,
	ordinalSeed bool,
	bakeElements func(predicates.QueryPredicate) (predicates.QueryPredicate, bool),
) (predicates.QueryPredicate, bool) {
	if p == nil {
		return p, true
	}
	if and, isAnd := p.(*predicates.AndPredicate); isAnd {
		newSubs := make([]predicates.QueryPredicate, len(and.SubPredicates))
		changed := false
		for i, s := range and.SubPredicates {
			sub, ok := rebaseChainedOuterLegPredicate(s, outerLegs, mergedCorr, ordType, ordinalSeed, bakeElements)
			if !ok {
				return p, false
			}
			newSubs[i] = sub
			if newSubs[i] != s {
				changed = true
			}
		}
		if !changed {
			return p, true
		}
		return predicates.NewAnd(newSubs...), true
	}
	if chainedPredScanPushable(p, outerLegs) {
		return p, true // outer-base-leg refs only → pushed to Scan(t); leave lazy (SARG)
	}
	// A spine link's element occupies a whole-object slot, not a run of named
	// columns, so its refs re-root through the spine's own layout first.
	p, ok := bakeElements(p)
	if !ok || len(outerLegs) == 0 {
		return p, ok
	}
	// A non-pushable conjunct (references an in-chain element): rebase its outer-leg refs onto
	// the merged row. Over an ORDINAL seed, bake POSITIONALLY over ordType so an ofOrdinal
	// resolves on the ordinal row at every level CNF + pushdown lands the clause (a name key
	// would strand ordinal -1). Over a NAME-MODEL seed (a declined 3+-link fallback), the merged
	// row carries qualified `leg.col` keys — use the NAME-KEY rebase (a positional bake against
	// the name-keyed row would strand DEEP ordinal -1).
	chainCensus := values.Census()
	if chainCensus != nil {
		chainCensus.UnnestLegMintBranchReached(values.UnnestLegMintSiteChainedNameModel)
	}
	if ordinalSeed {
		if chainCensus != nil {
			chainCensus.UnnestLegMintArm(values.UnnestLegMintSiteChainedNameModel, values.UnnestLegMintArmOrdinalTwin)
		}
		return rebaseUnnestOuterLegPredicateOrdinal(p, ordType, ordType, outerLegs, mergedCorr)
	}
	if chainCensus != nil {
		chainCensus.UnnestLegMintArm(values.UnnestLegMintSiteChainedNameModel, values.UnnestLegMintArmName)
	}
	return rebaseUnnestOuterLegPredicate(p, outerLegs, mergedCorr, ordType, values.UnnestLegMintSiteChainedNameModel)
}

// chainedPredScanPushable reports whether every correlation the conjunct references is an
// outer base leg (outerLegs) — i.e. PushFilterBelowJoinRule can push it all the way to
// Scan(t). A conjunct that also references a correlation bound inside the chained structure
// (the first-link element x, the second-link element y) is NOT scan-pushable. A constant
// predicate (empty correlated-to) is vacuously pushable — it has no outer-leg refs to rebase,
// so gate/keep are both no-ops.
func chainedPredScanPushable(p predicates.QueryPredicate, outerLegs map[string]struct{}) bool {
	for corr := range predicates.GetCorrelatedToOfPredicate(p) {
		if _, ok := outerLegs[unicode15.ToUpperString(corr.Name())]; !ok {
			return false
		}
	}
	return true
}
