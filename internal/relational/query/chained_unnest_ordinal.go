// Portions derived from FoundationDB Record Layer (QueryVisitor.java),
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
)

// ownedByALegAboveTheTip reports whether u unnests the array column of a FROM
// item standing between u and the spine tip below it in left.
func ownedByALegAboveTheTip(left logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	for {
		lj, isJoin := left.(*logical.LogicalJoin)
		if !isJoin || lj.Kind != logical.JoinInner {
			return false
		}
		if lu, isUnnest := lj.Right.(*logical.LogicalUnnest); isUnnest {
			if !ownedByALegAboveTheTip(lj.Left, lu) {
				return false // lu is the tip
			}
		} else if boundUnnestSingleSource(lj.Right, u) {
			return true
		}
		left = lj.Left
	}
}

// logicalReads reports whether op's values read any of corrs; enumerated is
// false when op carries a node or subquery rider the value walk cannot visit.
func logicalReads(op logical.LogicalOperator, corrs map[values.CorrelationIdentifier]struct{}) (reads, enumerated bool) {
	_, enumerated = rebuildInnerWithValues(op, func(node values.Value) values.Value {
		if qov, isQOV := values.AsQuantifiedObjectValue(node); isQOV {
			if _, hit := corrs[qov.Correlation()]; hit {
				reads = true
			}
		}
		return node
	})
	return reads, enumerated
}

// subtreeUnnestsOffAlias reports whether op's subtree contains a LogicalUnnest
// whose OWNER (Segments[0]) is one of `aliases` — i.e. a lateral unnest correlated
// to that alias. rotateBuriedChainedSpine uses it as a defense-in-depth guard: a
// trailing leg that laterally reads a spine element cannot be reparented below the
// spine links. Case-insensitive to match the alias-comparison convention here.
func subtreeUnnestsOffAlias(op logical.LogicalOperator, aliases map[string]struct{}) bool {
	if op == nil {
		return false
	}
	if un, ok := op.(*logical.LogicalUnnest); ok {
		owner, _, _ := boundUnnestCollection(un)
		if owner == nil {
			return len(aliases) > 0 // unknown dependencies cannot justify a rotation
		}
		if _, hit := aliases[owner.Correlation().Name()]; hit {
			return true
		}
	}
	for _, c := range op.Children() {
		if subtreeUnnestsOffAlias(c, aliases) {
			return true
		}
	}
	return false
}

// chainedOwnerElementSlot resolves ownerAlias to exactly one walked link and
// returns its ELEMENT's slot in the merged ordinal row. The layout law (pinned
// per AT-combination in the slot tests): each link appends [element, AT?] to
// the row, so the element is always the FIRST column its link contributes —
// slot = len(ordinalLegColumns(owner.join.Left)) — invariant under the owner's
// own AT ordinal (which FOLLOWS the element), under downstream links (which
// append after), and under upstream AT columns (counted inside the prefix, an
// AT-only upstream link contributing ONE column included). ok=false declines to
// name-model: absent alias, a defensive duplicate (42712-loud upstream), or an
// underivable prefix. NEVER resolve the root by name — an outer scalar with
// the owner's name precedes the element in the merged row and would shadow it.
func (t *cascadesTranslator) chainedOwnerElementSlot(tc translateCtx, bottom logical.LogicalOperator, links []chainedSpineLink, ownerAlias string) (int, bool) {
	ownerIdx := -1
	for i, l := range links {
		if l.un.Alias != "" && ownerAlias == unnestSourceCorrelation(l.un).Name() {
			if ownerIdx >= 0 {
				return 0, false
			}
			ownerIdx = i
		}
	}
	// A standalone first-item bottom leads the merged row with its own
	// element, so an owner it binds is slot 0 — unless a link binds the same
	// name too, the defensive duplicate.
	if b := standaloneUnnestLeg(bottom); b != nil && b.Alias != "" && ownerAlias == unnestSourceCorrelation(b).Name() {
		if ownerIdx >= 0 {
			return 0, false
		}
		return 0, true
	}
	if ownerIdx < 0 {
		return 0, false
	}
	prefix := t.ordinalLegColumns(tc, links[ownerIdx].join.Left)
	if prefix == nil {
		return 0, false
	}
	return len(prefix), true
}

// chainedUnnestOrdinalGate decides — SIDE-EFFECT-FREE — whether a chained
// unnest join (j, u) takes the ordinal seed, and builds the baked collection +
// seed result value it would carry. ok=false DECLINES (the translation caller
// fails open; the star-body admission stays un-admitted). Factored out of
// translateChainedUnnestOrdinal so the star-body admission
// (derivedBodyStarOrdinalLeg) consumes the EXACT gate the fresh body
// translation runs — an admission/translation drift would type a derived
// boundary positionally over a residual body (misaligned reads), so both
// consumers must share one predicate.
//
// The spine walk peels j.Left (the WHOLE outer) into its links, admitting a
// spine whose bottom is a single lateral source (clusterArity 1 — a plain
// source or a merge-opaque FULL box) with every above-first link's owner
// resolving to exactly one deeper link (forks included; the walk doc has
// the ownership law). A multi-source BOX base (c5b territory) or an
// exists-unsafe base declines here so we never build an ordinal seed over a
// first link that stays name-model. Spine admission is computed BEFORE the
// seed-safe call, and only pureSpine — NOT admitted — exempts the
// box-leg-conjunct decline arm (whose "box legs" a pure chained spine does
// not have; the chained rebase authority bakes or lazies every reachable
// outer ref, with the (pred, !ok) fail-closed net behind it), while every
// OTHER decline arm (existential scope today, anything added later) stays
// live for spines too. An admitted spine that bottoms in a FULL box keeps
// the arm ACTIVE (its bottom aliases are box legs), so a box-leg WHERE
// declines the WHOLE chain to name-model coherently with the first link's
// own gate. The seed-safe operand is the TIP link's base — the same operand
// the pre-fork gate passed. Under an EXISTS the scope arm admits a pure
// spine: its correlation bakes over the merged row like its WHERE refs.
func (t *cascadesTranslator) chainedUnnestOrdinalGate(
	tc translateCtx,
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	outerCorr, innerCorr values.CorrelationIdentifier,
	elementType values.Type,
) (collection, resultValue values.Value, ok bool) {
	owner, _, _ := boundUnnestCollection(u)
	if owner == nil {
		return nil, nil, false
	}
	links, spineAdmitted, pureSpine := t.chainedSpineWalk(tc, j.Left)
	// The bottom a spine's first link sits on — the whole outer when the
	// only link is u itself, which is chained exactly when that bottom is a
	// standalone first-item unnest owning it.
	bottom := j.Left
	if len(links) > 0 {
		bottom = links[0].join.Left
	}
	if !spineAdmitted || (len(links) == 0 && standaloneUnnestLeg(bottom) == nil) {
		return nil, nil, false
	}
	tipBase := j.Left
	if len(links) > 0 {
		tipBase = links[len(links)-1].join.Left
	}
	if !t.unnestExistsSeedSafe(tc, tipBase, pureSpine) {
		return nil, nil, false
	}
	// A CONSERVATIVE COHERENCE GUARD for an IMPURE bottom — the chained twin of
	// the single-unnest law at the box-outer enclosure site ("either half alone
	// is broken"), applied through the SAME predicate
	// (boxOuterBuildsPositional): the seed advertises the bottom box
	// positionally only when that predicate says the box builds positional.
	// HONEST SCOPE: no demonstrated wrong-rows shape motivates this guard on
	// the reachable path — adversarial rows-probes on the pre-guard tree (a
	// nested outer box `(A LEFT B) FULL C` under a chain, element/box-column/
	// null-supplied-leg projections) all answered CORRECTLY, because the
	// cleared-enclosure recursive translate ordinalizes the first link too (the
	// ordinal-seed gate does not consult boxGatesFresh), leaving the tower coherently
	// positional. What the guard buys: ordinal-over-a-non-fresh-gating box is
	// an UNVALIDATED tower (zero e2e coverage; boxGatesFresh excludes these
	// shapes from the box paths' verified surface) — so
	// until that substrate is validated, the whole chain
	// declines to name-model: fail-open, rows correct by name, and the
	// boundary is a pinned LAW rather than a guess that happens to work today.
	if !pureSpine && !t.boxOuterBuildsPositional(tc, bottom) {
		return nil, nil, false
	}

	// Build the ordinal collection + seed (types only — no translation): a
	// nil from either declines WITHOUT the caller having cleared the enclosure
	// or translated an ordinal first link, so the name-model fallback stays
	// sound. The collection roots at u's OWNER ALIAS (Segments[0]) — the owner
	// link's ELEMENT column, resolved to its slot in the merged ordinal row by
	// chainedOwnerElementSlot over the SAME walk's links (for a linear chain the
	// owner is the tip link and the slot equals the old
	// len(ordinalLegColumns(tip.Left)); for a FORK it is the deeper owner's
	// element — the generalization this admission relies on). Pass the slot
	// EXPLICITLY: a name lookup would pick an OUTER column that SHADOWS the
	// alias (an outer scalar named the same as the owner precedes the element in
	// the merged row → wrong root → the sub-path descends the wrong column, the
	// silent-wrong axis the colliding-schema cert pins).
	switch {
	case enclosingOwnedLink(j.Left, u):
		collection = u.CorrelatedCollection
	default:
		collection = t.chainedBottomSourceCollection(tc, j, bottom, outerCorr, u)
	}
	if collection == nil {
		elementRootIdx, slotOK := t.chainedOwnerElementSlot(tc, bottom, links, owner.Correlation().Name())
		if !slotOK {
			return nil, nil, false
		}
		collection = t.unnestBakedRootCollection(tc, j.Left, outerCorr, u, elementRootIdx)
		if collection == nil {
			return nil, nil, false
		}
	}
	resultValue = t.unnestOrdinalSeed(tc, j.Left, outerCorr, innerCorr, u, elementType)
	if resultValue == nil {
		return nil, nil, false
	}
	return collection, resultValue, true
}

// translateChainedUnnestOrdinal builds the ORDINAL SelectExpression for a chained
// unnest whose FIRST link ordinalizes, or returns nil to
// DECLINE (the caller fails open to the name-model path). The seed is the SAME
// unnestOrdinalSeed the single-source unnest path uses — its outer positional run
// (ofOrdinal over ordinalLegType(j.Left)) carries the first link's merged row
// [outer cols … element] positionally, and unnestSeedInnerFields carries the
// chained element/ordinal — and the collection is unnestBakedRootCollection
// rooted at the OWNER ALIAS column (rootSegmentIndex 0). Both DECLINE (nil) on an
// underivable leg, keeping this fail-open. The whole decision + seed/collection
// construction is chainedUnnestOrdinalGate (shared with the star-body admission).
func (t *cascadesTranslator) translateChainedUnnestOrdinal(
	tc translateCtx,
	j *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	outerAlias string,
	outerCorr, innerCorr values.CorrelationIdentifier,
	elementType values.Type,
	prevEnclosure bool,
) expressions.RelationalExpression {
	// The enclosure bit no longer forces the name-model residual —
	// with the name-keyed row deleted, an ENCLOSED chained link's outer flows an
	// ORDINAL row too (a chain buried behind a trailing table `..., T4C`), so it
	// must ordinalize rather than strand its baked references at the -1 sentinel.
	_ = prevEnclosure
	collection, resultValue, ok := t.chainedUnnestOrdinalGate(tc, j, u, outerCorr, innerCorr, elementType)
	if !ok {
		return nil
	}

	// The ordinal path: clear enclosure ONLY for the first link's translateRef so
	// it takes its own binary ordinal seed (flowing a POSITIONAL row the seed's
	// ofOrdinal reads land on), then restore.
	outerRef := t.translateRef(tc.withInnerCluster(false), j.Left)
	if outerRef == nil {
		return nil
	}

	explode, err := unnestExplode(collection, u)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	innerQ := expressions.NamedForEachQuantifier(innerCorr, expressions.InitialOf(explode))
	outerQ := expressions.NamedForEachQuantifier(outerCorr, outerRef)
	selectExpr, err := expressions.NewSelectExpressionWithJoinType(
		resultValue,
		[]expressions.Quantifier{outerQ, innerQ},
		nil,
		[]string{outerAlias, innerCorr.Name()},
		expressions.JoinInner,
	)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	return selectExpr
}

// siblingSpineLeft is the left operand u is joined to inside the spine rooted
// at op, or nil when u is not a join's right-hand unnest there.
func siblingSpineLeft(op logical.LogicalOperator, u *logical.LogicalUnnest) logical.LogicalOperator {
	for {
		bj, ok := op.(*logical.LogicalJoin)
		if !ok {
			return nil
		}
		if bj.Right == logical.LogicalOperator(u) {
			return bj.Left
		}
		op = bj.Left
	}
}

// spineElementLink is one unnest link of a spine and the slot its columns
// (boundUnnestLegColumns: the element, then the ordinal) start at in the
// spine's merged row.
type spineElementLink struct {
	link *logical.LogicalUnnest
	corr values.CorrelationIdentifier
	slot int
}

// root maps a reference path over the link's element, or over its AT pair
// (element, ordinal), to the merged-row slot it starts at and the path left
// to walk from there. An AT-only link emits only its ordinal.
func (l spineElementLink) root(path []int) (int, []int, bool) {
	if l.link.AtAlias == "" {
		return l.slot, path, true
	}
	if len(path) == 0 {
		return 0, nil, false
	}
	switch {
	case l.link.Alias != "" && (path[0] == 0 || path[0] == 1):
		return l.slot + path[0], path[1:], true
	case l.link.Alias == "" && path[0] == 1:
		return l.slot, path[1:], true
	}
	return 0, nil, false
}

// spineElementLinks lists every unnest link of the spine rooted at op, the
// link under the tip first, then a standalone first-item bottom beneath the
// links. ok=false when a link's prefix is underivable.
func (t *cascadesTranslator) spineElementLinks(tc translateCtx, op logical.LogicalOperator) ([]spineElementLink, bool) {
	var links []spineElementLink
	cur := op
	for {
		sj, isJoin := cur.(*logical.LogicalJoin)
		if !isJoin {
			break
		}
		link, isUnnest := sj.Right.(*logical.LogicalUnnest)
		if !isUnnest {
			break
		}
		prefix := t.ordinalLegColumns(tc, sj.Left)
		if bottom := standaloneUnnestLeg(sj.Left); bottom != nil {
			prefix = boundUnnestLegColumns(bottom)
		}
		if prefix == nil {
			return nil, false
		}
		links = append(links, spineElementLink{link: link, corr: unnestSourceCorrelation(link), slot: len(prefix)})
		cur = sj.Left
	}
	if bottom := standaloneUnnestLeg(cur); bottom != nil && cur != op {
		links = append(links, spineElementLink{link: bottom, corr: unnestSourceCorrelation(bottom), slot: 0})
	}
	return links, true
}

// rebaseSpineElementRefs bakes a WHERE conjunct's references to the element of
// any link of a spine onto that element's slot of the merged row. The merged
// row is bound under the binding of the link directly under the tip
// (sourceBinding(spine) — its rightmost leaf), so `b.k` in `FROM q, q.bs AS b,
// b.tags AS t WHERE t > b.k` names B's ELEMENT while the chained select's
// outer quantifier B flows the whole merged row: left as is, one correlation
// carries two exact types and the plan is malformed at execution. A deeper
// link's element (`c.k` under `qq.cs AS c, c.bs AS b, b.tags AS t`) is bound
// at no level above its own, so it re-roots the same way. The element is a
// whole-object slot (no AT) or the flat element/ordinal run (AT), exactly as
// resolveBoundSeedCollection roots a link's collection.
//
// A first-item bottom directly under the tip needs nothing: there the outer
// IS that element. Refs to base legs are rebaseChainedOuterLegPredicate's.
// ok=false when a reference cannot be re-rooted (a bare AT pair, an AT-only
// link's hidden element, an underivable prefix): the caller declines.
func (t *cascadesTranslator) rebaseSpineElementRefs(
	tc translateCtx,
	p predicates.QueryPredicate,
	spine logical.LogicalOperator,
	mergedCorr values.CorrelationIdentifier,
	ordType *values.RecordType,
) (predicates.QueryPredicate, bool) {
	if p == nil || ordType == nil {
		return p, true
	}
	links, ok := t.spineElementLinks(tc, spine)
	if !ok {
		return p, false
	}
	if len(links) == 0 {
		return p, true
	}
	merged, err := values.NewQuantifiedObjectValue(mergedCorr, ordType)
	if err != nil {
		return p, false
	}
	// The link under the tip shares its binding with the merged row, so its
	// element reference is told from the merged row by exact type; one whose
	// type cannot be established is left alone — the plan then fails loud on
	// it — never re-rooted on a guess. A deeper link's binding names only its
	// element.
	linkOf := func(v values.Value) (spineElementLink, bool) {
		qov, isQOV := values.AsQuantifiedObjectValue(v)
		if !isQOV {
			return spineElementLink{}, false
		}
		for _, l := range links {
			if qov.Correlation() != l.corr {
				continue
			}
			if l.corr == mergedCorr && (values.FlowedExactType(qov) == nil || values.FlowedTypesEqual(qov, merged)) {
				return spineElementLink{}, false
			}
			return l, true
		}
		return spineElementLink{}, false
	}
	rebased := predicates.ReplaceValues(p, func(v values.Value) values.Value {
		if !ok {
			return v
		}
		if fv, isFV := values.AsFieldValue(v); isFV {
			l, isElement := linkOf(fv.ChildValue())
			if !isElement {
				return v
			}
			root, rest, rooted := l.root(fv.Path().Ordinals())
			if !rooted {
				ok = false
				return v
			}
			requests := make([]values.FieldRequest, len(rest))
			for i, ordinal := range rest {
				request, err := values.FieldByOrdinal(ordinal)
				if err != nil {
					ok = false
					return v
				}
				requests[i] = request
			}
			access, err := values.ResolveOrdinalSeedAccess(merged, root, requests)
			if err != nil {
				ok = false
				return v
			}
			return access
		}
		if l, isElement := linkOf(v); isElement {
			if l.link.AtAlias != "" {
				ok = false
				return v
			}
			access, err := values.ResolveOrdinalSeedField(merged, l.slot)
			if err != nil {
				ok = false
				return v
			}
			return access
		}
		return v
	})
	return rebased, ok
}
