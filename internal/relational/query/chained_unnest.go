// Portions derived from FoundationDB Record Layer (QueryVisitor.java),
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// isChainedUnnest reports whether u's owner (segment 0) is a prior lateral
// unnest's element in outerLeft (the positive gate for the chained dispatch —
// never merely outerTable=="").
func isChainedUnnest(outerLeft logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	return boundUnnestOwner(outerLeft, u) != nil
}

// isSpineLink reports whether u is a further link of a lateral-unnest spine —
// owned by a prior element (isChainedUnnest) or a sibling over it
// (isSiblingUnnestOverSpine). Every site that lowers, rebases or gates a chained
// link keys on this one predicate, so a sibling takes exactly the chained
// treatment: its outer is the spine's merged row, bound under the same
// correlation as the element it keeps, which only the chained WHERE rebase
// tells apart.
func isSpineLink(outerLeft logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	return isChainedUnnest(outerLeft, u) || isSiblingUnnestOverSpine(outerLeft, u)
}

// isSiblingUnnestOverSpine reports whether u is a further lateral unnest over
// a spine that is not owned by a prior element: one owned by the spine's
// bottom source — its single source (`FROM w, w.arr AS v, w.arr AS v2`) or a
// leaf of an INNER box bottom (`FROM w, h, w.arr AS v, w.arr AS v2`) — whose
// collection roots at that source's window of the merged row
// (chainedBottomSourceCollection), or one over an enclosing query's array
// (`EXISTS (SELECT 1 FROM h, w.arr AS v, w.arr AS v2 …)`), whose collection is
// that binding itself. Java makes either one more ForEach quantifier of the
// block; here it is one more link of the chain.
func isSiblingUnnestOverSpine(outerLeft logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	if boundUnnestOwner(outerLeft, u) != nil || !containsLateralUnnest(outerLeft) {
		return false
	}
	if enclosingOwnedLink(outerLeft, u) {
		return true
	}
	bottom := chainedSpineBottom(outerLeft)
	return bottom != nil && ownedByBottomSource(bottom, u)
}

// ownedByBottomSource reports whether u's owner is a source of the spine's
// bottom: its single source, or one leaf of an INNER box bottom (`FROM w, h,
// w.arr AS v, w.arr AS v2`), whose flat window the merged row carries.
func ownedByBottomSource(bottom logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	if boundUnnestSingleSource(bottom, u) {
		return true
	}
	bj, isJoin := bottom.(*logical.LogicalJoin)
	if !isJoin || bj.Kind != logical.JoinInner {
		return false
	}
	owner, _, _ := boundUnnestCollection(u)
	if owner == nil {
		return false
	}
	for _, leaf := range []logical.LogicalOperator{bj.Left, bj.Right} {
		if ownedByBottomSource(leaf, u) {
			return true
		}
	}
	return false
}

// enclosingOwnedLink reports whether u's collection is an enclosing query's
// array that no source of outer binds — a link that reads nothing of the
// merged row.
func enclosingOwnedLink(outer logical.LogicalOperator, u *logical.LogicalUnnest) bool {
	return u.EnclosingOwner && !unnestOwnedByLeft(outer, u)
}

// chainedSpineBottom peels the lateral-unnest links off a spine and returns
// what they sit on; nil when a peeled link is not a bound unnest.
func chainedSpineBottom(op logical.LogicalOperator) logical.LogicalOperator {
	for {
		bj, ok := op.(*logical.LogicalJoin)
		if !ok {
			return op
		}
		un, isU := bj.Right.(*logical.LogicalUnnest)
		if !isU {
			return op
		}
		if owner, _, _ := boundUnnestCollection(un); owner == nil {
			return nil
		}
		op = bj.Left
	}
}

// chainedBottomSourceCollection roots a link owned by the spine's bottom
// SOURCE (a sibling of the first link) at that source's flat window, which
// leads the merged row at slot 0; nil when the owner is not the bottom's whole
// single source.
func (t *cascadesTranslator) chainedBottomSourceCollection(
	tc translateCtx,
	j *logical.LogicalJoin,
	bottom logical.LogicalOperator,
	outerCorr values.CorrelationIdentifier,
	u *logical.LogicalUnnest,
) values.Value {
	if bottom == nil || !ownedByBottomSource(bottom, u) {
		return nil
	}
	if !boundUnnestSingleSource(bottom, u) {
		// A leaf of a box bottom: its window is one of the box's flat runs,
		// which the merged row's leg bounds locate (the box arm of
		// unnestBakedRootCollection); never assumed to start at slot 0.
		return t.unnestBakedRootCollection(tc, j.Left, outerCorr, u, -1)
	}
	outerType := t.ordinalLegType(tc, j.Left)
	if outerType == nil {
		return nil
	}
	outerQOV, err := values.NewQuantifiedObjectValue(outerCorr, outerType)
	if err != nil {
		return nil
	}
	return resolveBoundSeedCollection(outerQOV, u, 0, false)
}

// filterInputHasChainedUnnest reports whether a filter's input contains a CHAINED
// lateral unnest (`… t.a AS x, x.b AS y …` — a LogicalUnnest whose owner segment-0
// is a prior unnest's element) IN THE JOIN SPINE the filter directly filters. The
// typed gate for the scalar-subquery-over-chained narrowed decline in
// translateFilter. It walks the whole JOIN SPINE — not just the direct rightmost
// source — so a chained unnest buried behind a trailing table (`FROM t, t.a AS x,
// x.b AS y, z`) or in a join leg (`FROM (t, t.a AS x, x.b AS y), B`) is still caught
// and its scalar-subquery predicate rejected LOUDLY rather than shipping the
// name-model silent-wrong `[]`. It STOPS at a relation boundary (Project / CTE /
// Aggregate / Union / Distinct / …): a chained unnest ENCAPSULATED in a derived
// table produces a materialized relation this predicate is NOT correlated to, so
// its scalar subquery never rides the chained positional bake — descending there
// would falsely reject a working shape.
func filterInputHasChainedUnnest(input logical.LogicalOperator) bool {
	found := false
	var walk func(logical.LogicalOperator)
	walk = func(o logical.LogicalOperator) {
		if found || o == nil {
			return
		}
		switch n := o.(type) {
		case *logical.LogicalUnnest:
			if boundUnnestOwner(input, n) != nil || isSiblingUnnestOverSpine(siblingSpineLeft(input, n), n) {
				found = true
			}
		case *logical.LogicalJoin:
			// Descend ONLY the join spine — the direct FROM the filter filters.
			for _, c := range n.Children() {
				walk(c)
			}
		}
	}
	walk(input)
	return found
}

// translateChainedUnnestJoin lowers a chained lateral unnest (`FROM t, t.arr AS
// x, x.sub AS y`, second unnest owned by the first's element) into the residual
// nested FlatMap composition. The nesting falls out of translateRef(j.Left)
// recursing through the left-deep join tree (the first unnest is the outer's
// own SelectExpression).
//
// When the FIRST link ITSELF ordinalizes (a single-source
// base that takes the binary unnest ordinal seed — see translateUnnestJoin),
// the chained link takes an
// ORDINAL result-value seed (unnestOrdinalSeed) + a POSITIONAL collection
// (unnestBakedRootCollection rooted at the owner-alias column). Clearing the
// chained-unnest enclosure no
// longer strands the chained row (`field "T4.ID" not resolvable … ordinal -1`),
// because the ordinal seed carries the outer's own columns positionally
// (T4.ID etc.).
// The enclosure is CLEARED only for the first link's own translateRef (so it
// ordinalizes) and restored immediately; the rest of the lowering keeps the bit.
//
// Any decline — the chained gate not met (enclosed, deeper-chain
// base, non-single-source base), or a nil seed/collection — is untranslatable:
// there is no remaining name-model fallback for this shape, so the caller
// surfaces a loud UnsupportedQuery error rather than silently returning wrong
// rows.
//
// nil with a set translate error on a loud classification failure; nil with no
// error to decline to the caller's fallback.
func (t *cascadesTranslator) translateChainedUnnestJoin(tc translateCtx, j *logical.LogicalJoin, u *logical.LogicalUnnest, prevEnclosure bool) expressions.RelationalExpression {
	if err := unnestCorrelationReject(j.Left, u); err != nil {
		t.setTranslateErr(err)
		return nil
	}
	_, _, array := boundUnnestCollection(u)
	if array == nil {
		t.setTranslateErr(boundUnnestBindingError(u))
		return nil
	}
	elementType := array.ElementType

	outerAlias := sourceAlias(j.Left)
	outerCorr := unnestOuterCorrelation(j.Left)
	innerCorr := unnestSourceCorrelation(u)

	// Try the ORDINAL seed when the FIRST link ordinalizes.
	// Mirror the single-source binary seed gate (translateUnnestJoin's own
	// ordinal-seed condition) applied to the FIRST
	// LINK's own base: the chained link ordinalizes iff, with the enclosure bit
	// cleared, translateRef(j.Left) would take the first link's ordinal-seed
	// path — a
	// single-source base (clusterArity==1), exists-safe, and both links' segment
	// paths present. The gate is decided (and the seed/collection built) BEFORE
	// translating outerRef, so a decline never leaves an ORDINAL first link under
	// the name-model builder (which reads it by name → wrong rows).
	if sel := t.translateChainedUnnestOrdinal(tc, j, u, outerAlias, outerCorr, innerCorr, elementType, prevEnclosure); sel != nil {
		return sel
	}

	// The chained ordinal seed DECLINED. A chained lateral
	// unnest whose spine BOTTOMS in a FULL OUTER box that could not ordinalize (a
	// box-leg predicate the box-leg window composition cannot yet fold into the
	// chained seed, or a nested outer box) has no ordinal representation, and the
	// there is no remaining name-model residual — LOUD-REJECT rather than fall to it.
	// This is Java-aligned: Java rejects FULL OUTER JOIN at the grammar level
	// (RelationalParser.g4 `joinPart` has no FULL alternative; QueryVisitor asserts
	// ErrCodeUnsupportedQuery "FULL OUTER JOIN is not currently supported"), so a
	// lateral unnest over a FULL box is a shape Java cannot express at all — it is a
	// Go-only extension whose reach we cap here rather than sink into a per-leg window
	// composition for a shape Java lacks entirely. Plain FULL-box unnest (single link,
	// translateUnnestJoin) and the UNFILTERED chained FULL-box spine that DO ordinalize
	// return non-nil above and never reach here — only the un-ordinalizable straddle does.
	if chainedSpineBottomsInFullBox(j.Left) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"lateral unnest over a FULL OUTER JOIN with a join-leg predicate is not supported"))
		return nil
	}

	// The ordinal gate DECLINED and no special case matched (an inadmissible
	// spine — twin-fork ownership, an underivable leg). There is no remaining
	// name-model residual composition (a full-suite producer
	// census fired zero, so no production shape lands here); the chain is
	// untranslatable — LOUD, never silent wrong rows.
	if t.translateErr == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"chained lateral unnest did not ordinalize (inadmissible spine)"))
	}
	return nil
}

// chainedSpineBottomsInFullBox reports whether a chained-unnest outer subtree
// bottoms in a FULL OUTER box — the loud-reject discriminant for
// the un-ordinalizable straddle above. Peels the left-deep lateral-unnest joins (Right is a LogicalUnnest) off
// the top exactly as chainedSpineWalk does, then reports whether the remaining
// bottom operator is a FULL join. A nested outer box `(A LEFT B) FULL C` bottoms
// in the outermost FULL join and is detected too. Only consulted AFTER the ordinal
// seed declined, so an ordinalizing FULL-box spine never reaches it.
func chainedSpineBottomsInFullBox(op logical.LogicalOperator) bool {
	cur := op
	for {
		bj, ok := cur.(*logical.LogicalJoin)
		if !ok {
			return false
		}
		if _, isUnnest := bj.Right.(*logical.LogicalUnnest); isUnnest {
			cur = bj.Left
			continue
		}
		return bj.Kind == logical.JoinFull
	}
}

// chainedSpineBottomOuterBox peels a chained-unnest outer subtree's lateral
// links (Right is a LogicalUnnest) off the top — the same peel as
// chainedSpineBottomsInFullBox — and returns the remaining bottom operator IF
// it is a LEFT/RIGHT OUTER box. nil for every other bottom (a plain scan, an
// INNER cluster, a FULL box — each has its own arm). The translateFilter WHERE
// path consults it to LOUD-REJECT a box-leg WHERE conjunct over a chained
// LEFT/RIGHT box (the un-ordinalizable straddle).
func chainedSpineBottomOuterBox(op logical.LogicalOperator) *logical.LogicalJoin {
	cur := op
	sawLink := false
	for {
		bj, ok := cur.(*logical.LogicalJoin)
		if !ok {
			return nil
		}
		if _, isUnnest := bj.Right.(*logical.LogicalUnnest); isUnnest {
			sawLink = true
			cur = bj.Left
			continue
		}
		if !sawLink || (bj.Kind != logical.JoinLeft && bj.Kind != logical.JoinRight) {
			return nil
		}
		return bj
	}
}

// chainedSpineWalk PEELS a chained-unnest outer into its lateral links
// (bottom-most first) and reports whether the spine is ADMITTED to the ordinal
// seed — the single walk authority the chained gate and chainedOwnerElementSlot
// both consume. One iterative pass: strip unnest-right joins off the left-deep
// tree, then check the two admission laws over the peeled links.
//
// ADMISSION LAW 1 — the bottom: whatever remains under the deepest link must
// compose an ordinal row: a SINGLE lateral source (clusterArity 1 — a plain
// scan through transparent wrappers, or a merge-opaque FULL box), a bound
// standalone unnest (a block's first FROM item over an enclosing array), a
// gated INNER box (`FROM t, u, t.arr AS x, x.sub AS y`, whose per-leg windows
// compose into the merged row), or a gated LEFT/RIGHT box gathered as one
// opaque leg. The arms and their limits are spelled out at the bottom check
// below; anything else declines.
//
// ADMISSION LAW 2 — ownership: every link ABOVE the first must have exactly ONE
// owner, resolved BY ALIAS within this same walk (no second spine walk): a
// deeper link's element, the element of a standalone first-item bottom, a
// bottom source's own row (a sibling: `t, t.arr AS x, t.arr AS x2` on a single
// source, or a leaf of an INNER box bottom — ownedByBottomSource), or an
// enclosing query's row no source here binds. Forks are therefore admitted —
// `…, x.substruct AS y, x.sub AS w` (w's owner x is two links back) is as valid
// as a linear chain, because the collection root is computed from the OWNER's
// slot (chainedOwnerElementSlot, chainedBottomSourceCollection), never
// positionally from the preceding link. The first link's owner is a bottom
// source, the standalone bottom's element, or an enclosing row
// (`EXISTS (SELECT 1 FROM w.arr AS v, w.arr AS v2)`: v2 reads the enclosing w),
// validated by the chained classification machinery. An owner
// matching NONE of these, or MORE THAN ONE (duplicate FROM aliases — 42712-loud
// upstream; this arm is defensive), declines. The per-link len(Segments)<2 check is
// load-bearing, not decorative: a 1-segment LogicalUnnest is constructible via
// the AT-source parser path, and such a malformed link must decline
// conservatively.
//
// The seed machinery (ordinalLegColumns/unnestOrdinalSeed/unnestBakedRootCollection)
// accumulates the merged row per link for arbitrary depth,
// so any admitted spine seeds correctly regardless of length or fork topology.
//
// pureSpine reports whether the spine BOTTOMS at a source binding exactly ONE
// alias. A FULL OUTER box is ALSO clusterArity==1 (merge-opaque) and therefore
// ADMITTED — but it binds its LEG aliases, which are genuine BOX LEGS, not
// chain links: the box-leg-conjunct arm of unnestExistsSeedSafe must stay
// ACTIVE for it (pureSpine=false), or a box-leg WHERE ordinalizes the chained
// link while the first link's own gate keeps a name-model seed over the box —
// an ordinal read over a name-keyed row, SILENTLY WRONG rows. The discriminator
// is the arm's own authority (outerBoundAliases == 1), not a structural box
// probe, so any future single-arity multi-alias source stays conservatively
// impure.
func (t *cascadesTranslator) chainedSpineWalk(tc translateCtx, op logical.LogicalOperator) (links []chainedSpineLink, admitted, pureSpine bool) {
	// Peel the unnest-right joins off the left-deep spine, outermost-first.
	var rev []chainedSpineLink
	cur := op
	for {
		bj, ok := cur.(*logical.LogicalJoin)
		if !ok {
			break
		}
		un, isU := bj.Right.(*logical.LogicalUnnest)
		if !isU {
			break // a non-unnest join: the spine BOTTOM (a box)
		}
		if owner, _, _ := boundUnnestCollection(un); owner == nil {
			return nil, false, false
		}
		rev = append(rev, chainedSpineLink{join: bj, un: un})
		cur = bj.Left
	}
	// The spine BOTTOM must compose an ordinal row. Three admitted shapes:
	//   - clusterArity 1: a single lateral source (a plain scan through
	//     transparent wrappers) or a merge-opaque FULL box.
	//   - a MULTI-source gated INNER cluster (`FROM t, u, t.arr AS x, x.sub AS
	//     y` — the arr link's base is the box `t ⋈ u`): its per-leg windows
	//     compose into the chained merged row (ordinalLegColumns recurses into
	//     the box arm; buriedLegBounds records each leaf's [Start,Width) window)
	//     and the FIRST link over it ordinalizes via the GATHERED path
	//     (translateGatheredUnnestCluster).
	//   - a gated LEFT/RIGHT OUTER box (`a LEFT b [LEFT c], a.arr AS x, x.sub
	//     AS y` — single or nested): the FIRST link gathers it as ONE OPAQUE
	//     leg through the SAME fresh-gate authority
	//     (translateGatheredUnnestCluster's ordinalWedgeGateDecide probe =
	//     gatesAsFreshCluster), the box builds its whole leg-concat
	//     positionally (null-supplied legs NULL in their windows), and
	//     ordinalLegColumns' join arm composes the identical concat into the
	//     chained merged row. There is no remaining name-model way to serve this
	//     shape (a name-based collection descend would have nothing to read — the
	//     row has no name keys — a guaranteed loud ordinal-(-1) strand at
	//     execution), so ordinalizing here is the only working representation
	//     for the ELEMENT / leg-projection / element-or-AT-WHERE shapes. A
	//     box-leg WHERE conjunct over this bottom is the un-ordinalizable
	//     straddle (the merged-corr rebase collides with the first link's inner
	//     Explode; a box-quantifier bake sinks below the nested outer
	//     null-extension into the null-supplied scan) — it is set Unbakeable
	//     upstream and DECLINES here, then translateFilter LOUD-REJECTS it (never
	//     wrong rows). FULL stays on the clusterArity==1 arm above
	//     (pureSpine=false, box-leg-conjunct arm active + the FULL-box
	//     reject below).
	bottomInnerBox, bottomOuterBox, ok := t.chainedSpineBottomAdmission(tc, cur)
	if !ok {
		return nil, false, false
	}
	links = make([]chainedSpineLink, 0, len(rev))
	for i := len(rev) - 1; i >= 0; i-- {
		links = append(links, rev[i])
	}
	if !chainedSpineOwnersAdmitted(cur, links) {
		return nil, false, false
	}
	// pureSpine reports whether the chained rebase authority handles EVERY
	// reachable outer ref POSITIONALLY — true for a single-source bottom, for
	// a gated INNER box bottom, and for a gated LEFT/RIGHT OUTER box bottom
	// (all compose per-leg ordinal windows: a single-namespace prefix, or the
	// box's buried-leaf windows via buriedLegBounds/ordinalSlotInLegWindow).
	// These exempt the box-leg-conjunct decline arm (unnestExistsSeedSafe) — a
	// pure/INNER/LEFT-RIGHT spine has no box-leg WHERE that reaches the ordinal
	// seed here (an INNER-box straddle bakes over the gather record; a
	// LEFT/RIGHT-box straddle is Unbakeable and already declined above; a FULL
	// box keeps pureSpine=false so the arm stays active and
	// loud-rejects it). The LEFT/RIGHT bottom is admitted ONLY for the
	// element/leg-projection/element-WHERE shapes, whose refs are all
	// positional over the box's per-leg windows (buriedLegBounds/
	// ordinalSlotInLegWindow), null-supplied legs serving NULL in their slots.
	return links, true, bottomInnerBox || bottomOuterBox || len(outerBoundAliases(cur)) == 1
}

// chainedSpineLink is one lateral-unnest link of a chained spine as peeled by
// chainedSpineWalk, bottom-most first: join's Right IS un, and join.Left is
// everything below the link (the merged-row prefix its element appends to).
type chainedSpineLink struct {
	join *logical.LogicalJoin
	un   *logical.LogicalUnnest
}

// chainedSpineBottomAdmission is ADMISSION LAW 1 of chainedSpineWalk: whether
// the bottom under the deepest link composes an ordinal row, and which gated
// box kind (INNER, or LEFT/RIGHT OUTER) it is, if any.
func (t *cascadesTranslator) chainedSpineBottomAdmission(tc translateCtx, cur logical.LogicalOperator) (bottomInnerBox, bottomOuterBox, admitted bool) {
	if _, bareUnnest := cur.(*logical.LogicalUnnest); bareUnnest && standaloneUnnestLeg(cur) == nil {
		// Only a bound standalone unnest is a spine bottom. A block's first
		// FROM item over an enclosing query's array (`EXISTS (SELECT t FROM
		// q.bs AS b, b.tags AS t)`) is Java's first ForEach quantifier, the
		// links above read its element, and its Explode's flowed element or
		// element/ordinal pair is composed directly by the seeds'
		// standalone arms (unnestOrdinalSeed, unnestBakedRootCollection) and
		// typed by ordinalLegColumns'. Anything else is no leg row at all.
		return false, false, false
	}
	if t.clusterArity(tc, cur) != 1 {
		bj, isJoin := cur.(*logical.LogicalJoin)
		if !isJoin || !t.gatesAsFreshCluster(tc, bj) {
			return false, false, false
		}
		switch bj.Kind {
		case logical.JoinInner:
			bottomInnerBox = true
		case logical.JoinLeft, logical.JoinRight:
			if tc.unnestBoxLegConjunct == boxConjUnbakeable {
				return false, false, false
			}
			bottomOuterBox = true
		default:
			return false, false, false
		}
	}
	return bottomInnerBox, bottomOuterBox, true
}

// chainedSpineOwnersAdmitted is ADMISSION LAW 2 of chainedSpineWalk: every link
// above the first has exactly one owner among the bottom, an enclosing row and
// the links below it.
func chainedSpineOwnersAdmitted(cur logical.LogicalOperator, links []chainedSpineLink) bool {
	// A standalone first-item bottom binds an element exactly as a link does,
	// so a link above the first may own it too (`c.bs AS b, c.bs AS b2, …`).
	// A single-source bottom's own row owns a SIBLING link the same way (`w,
	// w.arr AS v, w.arr AS v2`): its collection roots at the bottom's window.
	bottomUnnest := standaloneUnnestLeg(cur)
	for i := 1; i < len(links); i++ {
		owner, _, _ := boundUnnestCollection(links[i].un)
		matches := 0
		if owner != nil && bottomUnnest != nil && bottomUnnest.Alias != "" &&
			owner.Correlation() == unnestSourceCorrelation(bottomUnnest) {
			matches++
		}
		if owner != nil && bottomUnnest == nil && ownedByBottomSource(cur, links[i].un) {
			matches++
		}
		if owner != nil && enclosingOwnedLink(links[i].join.Left, links[i].un) {
			matches++
		}
		for k := range i {
			if owner != nil && links[k].un.Alias != "" && owner.Correlation() == unnestSourceCorrelation(links[k].un) {
				matches++
			}
		}
		if matches != 1 {
			return false
		}
	}
	return true
}
