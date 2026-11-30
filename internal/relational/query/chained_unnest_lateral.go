// Portions derived from FoundationDB Record Layer (QueryVisitor.java),
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// rotateBuriedChainedSpine probes the BURIED chained-spine class — a CHAINED
// lateral-unnest spine followed by TRAILING plain comma legs (`FROM t, t.arr AS
// x, x.sub AS y, z`) — and, when it classifies, ROTATES the cluster to the
// BOX-BOTTOM chained form the ordinal machinery owns: the trailing legs join
// the spine's bottom (`FROM t, z, t.arr AS x, x.sub AS y`), so the spine's top
// link is the rightmost source and the whole chain takes the chained ordinal
// dispatch (chainedSpineWalk admits the widened INNER-box bottom; the ordinal
// seed composes the box's per-leg windows). Without the rotation the spine is
// a buried LEG of the trailing join, which name-models the parent (the
// unnest-right gate poison) — the exact producer-caller class the retired
// name-model builder used to own. The chained twin of rotateEnclosedUnnest (which owns the
// SINGLE-link buried class and declines chains); like it, the rotation is
// inner-join-equivalent — every link references only sources at or below its
// own spine position, and a trailing leg is independent of the links, so
// re-parenting it below the spine preserves rows and multiplicities.
//
// Fail-open (ok=false keeps the ORIGINAL tree): declines on any ON-carrying
// or non-INNER join in the peel (an ON conjunct may reference a link element,
// which is out of scope below the links), a single-link spine
// (rotateEnclosedUnnest's), a top link that is no spine link (isSpineLink:
// owned by a deeper element, a sibling over a bottom source, or an enclosing
// row), or a rotated spine the
// chained walk does NOT admit — so a shape the ordinal path cannot serve
// keeps today's name-model translation instead of trading it for a decline.
func (t *cascadesTranslator) rotateBuriedChainedSpine(tc translateCtx, j *logical.LogicalJoin) (*logical.LogicalJoin, bool) {
	if t.md == nil || j.Kind != logical.JoinInner ||
		j.OnPredicate != nil || j.OnText != "" {
		return nil, false
	}
	if _, rightUnnest := j.Right.(*logical.LogicalUnnest); rightUnnest {
		return nil, false // root form — the unnest dispatch owns it
	}
	// Peel the TRAILING legs (collected in REVERSE FROM order) off the
	// left-deep tree until the spine's top link surfaces.
	var trailingRev []logical.LogicalOperator
	cur := j
	var spineTop *logical.LogicalJoin
	for {
		trailingRev = append(trailingRev, cur.Right)
		lj, isJ := cur.Left.(*logical.LogicalJoin)
		if !isJ {
			return nil, false
		}
		if _, isU := lj.Right.(*logical.LogicalUnnest); isU {
			spineTop = lj
			break
		}
		if lj.Kind != logical.JoinInner ||
			lj.OnPredicate != nil || lj.OnText != "" {
			return nil, false
		}
		cur = lj
	}
	// Collect the spine's link joins, top-down, and its bottom.
	var linksTopDown []*logical.LogicalJoin
	var bottom logical.LogicalOperator
	for sj := spineTop; ; {
		_, isU := sj.Right.(*logical.LogicalUnnest)
		if !isU {
			bottom = sj
			break
		}
		if sj.Kind != logical.JoinInner ||
			sj.OnPredicate != nil || sj.OnText != "" {
			return nil, false
		}
		linksTopDown = append(linksTopDown, sj)
		nj, isJ := sj.Left.(*logical.LogicalJoin)
		if !isJ {
			bottom = sj.Left
			break
		}
		sj = nj
	}
	// A block's first FROM item over an enclosing array at the bottom reads no
	// source of this FROM, so it becomes the FIRST LINK over the trailing legs
	// (`FROM q.bs AS b, b.tags AS t, h` rotates to `FROM h, q.bs AS b,
	// b.tags AS t`) and counts as one.
	bottomUnnest := standaloneUnnestLeg(bottom)
	links := len(linksTopDown)
	if bottomUnnest != nil {
		links++
	}
	// Only a spine of ≥2 links whose top is a spine link (isSpineLink: owned
	// by a deeper element, a sibling over a bottom source, or an enclosing
	// row): the single-link buried class rotates via rotateEnclosedUnnest
	// into the FLAT gathered form instead.
	if links < 2 ||
		!isSpineLink(spineTop.Left, spineTop.Right.(*logical.LogicalUnnest)) {
		return nil, false
	}
	// DEFENSE-IN-DEPTH (rotation safety): each trailing leg is reparented BELOW the
	// spine links, so it must NOT laterally correlate to a link's element/AT alias —
	// a leg that read a spine element would find it out of scope once moved below.
	// A trailing unnest owned by a spine element is already peeled as a FORK by
	// chainedSpineWalk (never a plain trailing leg); this asserts it rather than rely on
	// that. A lateral leg reading a link element through its values (`…, (SELECT … t …)
	// AS d`) is not an unnest; lateralTrailingLegs keeps it above the links instead.
	if trailingLegReadsSpineAlias(linksTopDown, bottomUnnest, links, trailingRev) {
		return nil, false
	}
	trailingRev, lateral := lateralTrailingLegs(trailingRev, linksTopDown, bottomUnnest != nil)
	if len(trailingRev) == 0 {
		return nil, false // only lateral legs: translateLateralLegsOverSpine joins them
	}
	// Rebuild: bottom ⋈ trailing legs (FROM order) as the new spine bottom,
	// then the links re-stacked bottom-most first — a first-item bottom as the
	// first of them.
	rotated := rebuildRotatedSpine(bottom, bottomUnnest, trailingRev, linksTopDown)
	// Admission probe: rotate only when the rotated spine ORDINALIZES
	// (chainedSpineWalk is side-effect-free). A declined rotated form (a poison
	// trailing leg, an inadmissible bottom) keeps the original tree — its
	// name-model translation answers correct rows today, while the rotated
	// residual is an unverified shape.
	if _, admitted, _ := t.chainedSpineWalk(tc, rotated.Left); !admitted {
		return nil, false
	}
	for _, leg := range lateral {
		rotated = &logical.LogicalJoin{Left: rotated, Right: leg, Kind: logical.JoinInner}
	}
	return rotated, true
}

// trailingLegReadsSpineAlias reports whether a trailing leg unnests off a
// spine link's element/AT alias.
func trailingLegReadsSpineAlias(
	linksTopDown []*logical.LogicalJoin,
	bottomUnnest *logical.LogicalUnnest,
	links int,
	trailingRev []logical.LogicalOperator,
) bool {
	spineAliases := make(map[string]struct{}, 2*links)
	spineUnnests := make([]*logical.LogicalUnnest, 0, links)
	for _, lk := range linksTopDown {
		if un, ok := lk.Right.(*logical.LogicalUnnest); ok {
			spineUnnests = append(spineUnnests, un)
		}
	}
	if bottomUnnest != nil {
		spineUnnests = append(spineUnnests, bottomUnnest)
	}
	for _, un := range spineUnnests {
		if un.Alias != "" {
			spineAliases[unicode15.ToUpperString(un.Alias)] = struct{}{}
		}
		if un.AtAlias != "" {
			spineAliases[unicode15.ToUpperString(un.AtAlias)] = struct{}{}
		}
	}
	for _, leg := range trailingRev {
		if subtreeUnnestsOffAlias(leg, spineAliases) {
			return true
		}
	}
	return false
}

// rebuildRotatedSpine rebuilds bottom ⋈ trailing legs (FROM order) as the new
// spine bottom, then re-stacks the links bottom-most first.
func rebuildRotatedSpine(
	bottom logical.LogicalOperator,
	bottomUnnest *logical.LogicalUnnest,
	trailingRev []logical.LogicalOperator,
	linksTopDown []*logical.LogicalJoin,
) *logical.LogicalJoin {
	var newOp logical.LogicalOperator
	if bottomUnnest != nil {
		newOp = trailingRev[len(trailingRev)-1]
		for i := len(trailingRev) - 2; i >= 0; i-- {
			newOp = &logical.LogicalJoin{Left: newOp, Right: trailingRev[i], Kind: logical.JoinInner}
		}
		newOp = &logical.LogicalJoin{Left: newOp, Right: bottomUnnest, Kind: logical.JoinInner}
	} else {
		newOp = bottom
		for i := len(trailingRev) - 1; i >= 0; i-- {
			newOp = &logical.LogicalJoin{Left: newOp, Right: trailingRev[i], Kind: logical.JoinInner}
		}
	}
	for i := len(linksTopDown) - 1; i >= 0; i-- {
		newOp = &logical.LogicalJoin{Left: newOp, Right: linksTopDown[i].Right, Kind: logical.JoinInner}
	}
	return newOp.(*logical.LogicalJoin)
}

// lateralTrailingLegs splits a buried spine's trailing legs (reverse FROM
// order) into those the rotation may reparent below the links and the LATERAL
// ones (FROM order), which read the element of a link that would then sit
// above them — every link but the first over a table bottom, whose select the
// reparented legs share, and every link over a first-item bottom. A leg reading
// a lateral leg is lateral too. A leg whose values cannot be enumerated is
// reparented, as before.
func lateralTrailingLegs(
	trailingRev []logical.LogicalOperator,
	linksTopDown []*logical.LogicalJoin,
	firstItemBottom bool,
) (safeRev, lateral []logical.LogicalOperator) {
	upper := linksTopDown
	if !firstItemBottom && len(upper) > 0 {
		upper = upper[:len(upper)-1]
	}
	above := make(map[values.CorrelationIdentifier]struct{}, len(upper))
	for _, lk := range upper {
		if un, isUnnest := lk.Right.(*logical.LogicalUnnest); isUnnest {
			above[unnestSourceCorrelation(un)] = struct{}{}
		}
	}
	var safe []logical.LogicalOperator
	for i := len(trailingRev) - 1; i >= 0; i-- {
		leg := trailingRev[i]
		if reads, enumerated := logicalReads(leg, above); enumerated && reads {
			lateral = append(lateral, leg)
			above[values.NamedCorrelationIdentifier(sourceBinding(leg))] = struct{}{}
			continue
		}
		safe = append(safe, leg)
	}
	for i := len(safe) - 1; i >= 0; i-- {
		safeRev = append(safeRev, safe[i])
	}
	return safeRev, lateral
}

// hoistInterleavedSpineLinks moves a spine link that a later FROM item
// separates from the link owning it back beside that owner (`FROM q, q.bs AS
// b, h, b.tags AS t` becomes `FROM q, q.bs AS b, b.tags AS t, h`). Java binds
// every FROM item as a quantifier of one select wherever it stands; the
// chained spine composes its merged row from adjacent links only. Comma items
// are inner joins and a link reads only its owner's element, so the move keeps
// every row; the separating item then trails the spine, where
// rotateBuriedChainedSpine or translateLateralLegsOverSpine places it.
func hoistInterleavedSpineLinks(j *logical.LogicalJoin) (*logical.LogicalJoin, bool) {
	plainComma := func(lj *logical.LogicalJoin) bool {
		return lj.Kind == logical.JoinInner && lj.OnPredicate == nil && lj.OnText == "" &&
			(lj.BoundOn == nil || (lj.BoundOn.Predicate == nil && len(lj.BoundOn.Exists) == 0)) &&
			len(lj.OnExistsSubqueries) == 0
	}
	if !plainComma(j) {
		return nil, false
	}
	var rev []logical.LogicalOperator
	var base logical.LogicalOperator
	for cur := j; ; {
		rev = append(rev, cur.Right)
		next, isJoin := cur.Left.(*logical.LogicalJoin)
		if !isJoin || !plainComma(next) {
			base = cur.Left
			break
		}
		cur = next
	}
	// The base owns a link when it is a block's first FROM item over an
	// enclosing array (`FROM q.bs AS b, h, b.tags AS t`); it sits before
	// every item, at index -1.
	baseUnnest, _ := base.(*logical.LogicalUnnest)
	var items []logical.LogicalOperator
	moved := false
	for i := len(rev) - 1; i >= 0; i-- {
		item := rev[i]
		owner, owned := -1, false
		if u, isUnnest := item.(*logical.LogicalUnnest); isUnnest {
			if bound, _, _ := boundUnnestCollection(u); bound != nil {
				if baseUnnest != nil && unnestSourceCorrelation(baseUnnest) == bound.Correlation() {
					owned = true
				}
				for k, prior := range items {
					if pu, isPrior := prior.(*logical.LogicalUnnest); isPrior && unnestSourceCorrelation(pu) == bound.Correlation() {
						owner, owned = k, true
					}
				}
			}
		}
		if !owned {
			items = append(items, item)
			continue
		}
		at := owner + 1
		for at < len(items) {
			if _, isUnnest := items[at].(*logical.LogicalUnnest); !isUnnest {
				break
			}
			at++
		}
		moved = moved || at < len(items)
		items = append(items[:at], append([]logical.LogicalOperator{item}, items[at:]...)...)
	}
	// A source owning a later unnest, standing after another unnest, joins the
	// spine's bottom box ahead of every link (`FROM w, w.arr AS v, q, q.bs AS
	// x` becomes `FROM w, q, w.arr AS v, q.bs AS x`) unless it reads a
	// source it would pass, including a lateral source depending on a link.
	for i := 0; i < len(items); i++ {
		source := items[i]
		if _, isUnnest := source.(*logical.LogicalUnnest); isUnnest {
			continue
		}
		passed := make(map[values.CorrelationIdentifier]struct{})
		if baseUnnest != nil {
			passed[unnestSourceCorrelation(baseUnnest)] = struct{}{}
		}
		first := -1
		for k := 0; k < i; k++ {
			if _, isUnnest := items[k].(*logical.LogicalUnnest); isUnnest && first < 0 {
				first = k
			}
			if first >= 0 || baseUnnest != nil {
				for binding := range outerBoundAliases(items[k]) {
					passed[values.NamedCorrelationIdentifier(binding)] = struct{}{}
				}
			}
		}
		if len(passed) == 0 || !ownsALaterUnnest(source, items[i+1:]) {
			continue
		}
		if reads, enumerated := logicalReads(source, passed); !enumerated || reads {
			continue
		}
		rest := append(append([]logical.LogicalOperator(nil), items[:i]...), items[i+1:]...)
		if baseUnnest != nil {
			// The block's first FROM item is itself an unnest: the source
			// becomes the bottom and that unnest its first link.
			items = append([]logical.LogicalOperator{base}, rest...)
			base, baseUnnest = source, nil
		} else {
			items = append(rest[:first], append([]logical.LogicalOperator{source}, rest[first:]...)...)
		}
		moved = true
	}
	if !moved {
		return nil, false
	}
	op := base
	for _, item := range items {
		op = &logical.LogicalJoin{Left: op, Right: item, Kind: logical.JoinInner}
	}
	return op.(*logical.LogicalJoin), true
}

// ownsALaterUnnest reports whether source is the whole single source a later
// unnest reads its collection from.
func ownsALaterUnnest(source logical.LogicalOperator, later []logical.LogicalOperator) bool {
	for _, item := range later {
		if u, isUnnest := item.(*logical.LogicalUnnest); isUnnest && boundUnnestSingleSource(source, u) {
			return true
		}
	}
	return false
}

// translateLateralLegsOverSpine translates trailing legs that read a spine
// link's element (`FROM q, q.bs AS b, b.tags AS t, (SELECT … t …) AS d`) as
// further quantifiers of the spine tip's select — Java's one select over every
// FROM item, at the level where the elements they read are bound. The tip's
// element is a sibling quantifier; reads of deeper links and of the spine's
// tables re-root on the tip's outer merged row, exactly as the tip's WHERE
// does, and so does where. applies is false when j is not that shape; a nil
// expression that applies carries a translate error.
func (t *cascadesTranslator) translateLateralLegsOverSpine(
	tc translateCtx,
	j *logical.LogicalJoin,
	where predicates.QueryPredicate,
) (expr expressions.RelationalExpression, applies bool) {
	legs, unnestLeg, firstItem, cur, ok := peelLateralLegs(j)
	if !ok {
		return nil, false
	}
	u := firstItem
	var prefix logical.LogicalOperator
	if u == nil {
		u = cur.Right.(*logical.LogicalUnnest)
		prefix = cur.Left
	}
	_, _, array := boundUnnestCollection(u)
	if len(legs) == 0 || array == nil {
		return nil, false
	}
	var outerAlias string
	var outerCorr values.CorrelationIdentifier
	if prefix != nil {
		outerAlias = sourceAlias(prefix)
		outerCorr = unnestOuterCorrelation(prefix)
	}
	innerCorr := unnestSourceCorrelation(u)
	read := make(map[values.CorrelationIdentifier]struct{}, len(legs)+2)
	collection, seed, ok := t.lateralSpineSeed(tc, read, cur, firstItem, u, unnestLeg, outerCorr, innerCorr, array)
	if !ok {
		return nil, false
	}
	seedRC, isRC := seed.(*values.RecordConstructorValue)
	if !isRC {
		return nil, false
	}
	if !lateralLegsReadSpine(legs, read) {
		return nil, false
	}

	b := &lateralLegsBuild{}
	if !t.lateralLegQuantifiers(tc, b, prefix, outerAlias, outerCorr, innerCorr, collection, u) {
		return nil, true
	}
	b.fields = append([]values.RecordConstructorField(nil), seedRC.Fields...)

	rb := &lateralLegRebaser{t: t, tc: tc, spine: cur.Left, prefix: prefix, outerCorr: outerCorr, rebased: true}
	if prefix != nil {
		rb.ordType = t.ordinalLegType(tc, prefix)
		rb.outerLegs = unnestOuterLegAliases(prefix, outerCorr)
	}
	for _, leg := range legs {
		if lu, isUnnest := leg.(*logical.LogicalUnnest); isUnnest {
			if !t.lateralUnnestLeg(b, lu) {
				return nil, true
			}
			continue
		}
		if !t.lateralPlainLeg(tc, b, leg, rb) {
			return nil, true
		}
	}
	return t.lateralLegsSelect(tc, b, cur, u, prefix, where), true
}

// lateralFail records an unsupported-query translate error unless one is
// already set; the lateral-legs translation then applies with a nil result.
func (t *cascadesTranslator) lateralFail(format string, args ...any) bool {
	if t.translateErr == nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, format, args...))
	}
	return false
}

// lateralLegsBuild accumulates the quantifiers, aliases and merged-row fields
// of translateLateralLegsOverSpine.
type lateralLegsBuild struct {
	quants     []expressions.Quantifier
	aliases    []string
	fields     []values.RecordConstructorField
	unnestLegs []*logical.LogicalUnnest
}

// lateralLegRebaser re-roots a lateral leg's reads of the spine on the tip's
// outer merged row; rebased turns false once a read cannot be placed.
type lateralLegRebaser struct {
	t         *cascadesTranslator
	tc        translateCtx
	spine     logical.LogicalOperator
	prefix    logical.LogicalOperator
	outerCorr values.CorrelationIdentifier
	ordType   *values.RecordType
	outerLegs map[string]struct{}
	rebased   bool
}

func (r *lateralLegRebaser) rebase(node values.Value) values.Value {
	if !r.rebased || r.prefix == nil {
		return node
	}
	if fv, isFV := values.AsFieldValue(node); isFV {
		if _, rooted := values.AsQuantifiedObjectValue(fv.ChildValue()); !rooted {
			return node
		}
	} else if _, isQOV := values.AsQuantifiedObjectValue(node); !isQOV {
		return node
	}
	var p predicates.QueryPredicate = predicates.NewValuePredicate(node)
	p, ok := r.t.rebaseSpineElementRefs(r.tc, p, r.spine, r.outerCorr, r.ordType)
	if ok {
		p, ok = rebaseUnnestOuterLegPredicateOrdinal(p, r.ordType, r.ordType, r.outerLegs, r.outerCorr)
	}
	vp, isVP := p.(*predicates.ValuePredicate)
	if !ok || !isVP {
		r.rebased = false
		return node
	}
	return vp.Value
}

// peelLateralLegs peels the legs above the tip: FROM items reading the spine,
// and unnests of their array columns. cur is the tip's join (or the join over a
// standalone first item).
func peelLateralLegs(j *logical.LogicalJoin) (
	legs []logical.LogicalOperator,
	unnestLeg bool,
	firstItem *logical.LogicalUnnest,
	cur *logical.LogicalJoin,
	ok bool,
) {
	cur = j
	for {
		if cur.Kind != logical.JoinInner || cur.OnPredicate != nil || cur.OnText != "" {
			return nil, false, nil, nil, false
		}
		if u, isUnnest := cur.Right.(*logical.LogicalUnnest); isUnnest {
			if !ownedByALegAboveTheTip(cur.Left, u) {
				break
			}
			unnestLeg = true
		}
		legs = append([]logical.LogicalOperator{cur.Right}, legs...)
		next, isJoin := cur.Left.(*logical.LogicalJoin)
		if !isJoin {
			firstItem = standaloneUnnestLeg(cur.Left)
			if firstItem == nil {
				return nil, false, nil, nil, false
			}
			break
		}
		cur = next
	}
	return legs, unnestLeg, firstItem, cur, true
}

// lateralSpineSeed builds the tip's collection and merged-row seed, filling
// read with the correlations the lateral legs may read; ok is false when no
// spine shape serves them.
func (t *cascadesTranslator) lateralSpineSeed(
	tc translateCtx,
	read map[values.CorrelationIdentifier]struct{},
	cur *logical.LogicalJoin,
	firstItem, u *logical.LogicalUnnest,
	unnestLeg bool,
	outerCorr, innerCorr values.CorrelationIdentifier,
	array *values.ArrayType,
) (values.Value, values.Value, bool) {
	var collection, seed values.Value
	switch {
	case firstItem != nil:
		// The block starts at the enclosing array's Explode; it has no outer
		// row of its own to rebase, just the element its later legs read.
		read[innerCorr] = struct{}{}
		fields, _, ok := unnestSeedInnerFields(innerCorr, u, array.ElementType)
		if !ok {
			return nil, nil, false
		}
		collection = u.CorrelatedCollection
		seed = values.NewRawRecordConstructorValue(fields...)
	case isSpineLink(cur.Left, u):
		if _, admitted, _ := t.chainedSpineWalk(tc, cur); !admitted {
			return nil, nil, false
		}
		links, ok := t.spineElementLinks(tc, cur)
		if !ok {
			return nil, nil, false
		}
		for _, l := range links {
			read[l.corr] = struct{}{}
		}
		var gated bool
		collection, seed, gated = t.chainedUnnestOrdinalGate(tc, cur, u, outerCorr, innerCorr, array.ElementType)
		if !gated {
			return nil, nil, false
		}
	case unnestLeg && boundUnnestSingleSource(cur.Left, u):
		// A single link: legs without an unnest of their own take the
		// gathered path, which already places them.
		read[innerCorr] = struct{}{}
		seed = t.unnestOrdinalSeed(tc, cur.Left, outerCorr, innerCorr, u, array.ElementType)
		collection = t.unnestSeedCollection(tc, cur.Left, outerCorr, u)
		if collection == nil {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	return collection, seed, true
}

// lateralLegsReadSpine reports whether every lateral leg reads the spine (or an
// earlier lateral leg), growing read with each leg's own binding.
func lateralLegsReadSpine(legs []logical.LogicalOperator, read map[values.CorrelationIdentifier]struct{}) bool {
	for _, leg := range legs {
		if lu, isUnnest := leg.(*logical.LogicalUnnest); isUnnest {
			read[unnestSourceCorrelation(lu)] = struct{}{}
			continue
		}
		if reads, enumerated := logicalReads(leg, read); !enumerated || !reads || legBinding(leg) != sourceBinding(leg) {
			return false
		}
		read[values.NamedCorrelationIdentifier(sourceBinding(leg))] = struct{}{}
	}
	return true
}

// lateralLegQuantifiers adds the spine prefix's and the tip element's
// quantifiers to b; false carries a translate error.
func (t *cascadesTranslator) lateralLegQuantifiers(
	tc translateCtx,
	b *lateralLegsBuild,
	prefix logical.LogicalOperator,
	outerAlias string,
	outerCorr, innerCorr values.CorrelationIdentifier,
	collection values.Value,
	u *logical.LogicalUnnest,
) bool {
	if prefix != nil {
		outerRef := t.translateRef(tc.withInnerCluster(false), prefix)
		if outerRef == nil {
			return t.lateralFail("lateral leg over a chained unnest: the spine below its last link did not translate")
		}
		b.quants = append(b.quants, expressions.NamedForEachQuantifier(outerCorr, outerRef))
		b.aliases = append(b.aliases, outerAlias)
	}
	explode, err := unnestExplode(collection, u)
	if err != nil {
		t.setTranslateErr(err)
		return false
	}
	b.quants = append(b.quants, expressions.NamedForEachQuantifier(innerCorr, expressions.InitialOf(explode)))
	b.aliases = append(b.aliases, innerCorr.Name())
	return true
}

// lateralUnnestLeg adds an unnest of a leg's array column: one more Explode
// quantifier, its collection read off that leg's quantifier. false carries a
// translate error.
func (t *cascadesTranslator) lateralUnnestLeg(b *lateralLegsBuild, lu *logical.LogicalUnnest) bool {
	_, _, legArray := boundUnnestCollection(lu)
	if legArray == nil || lu.CorrelatedCollection == nil {
		return t.lateralFail("unnest %s over a lateral leg has no exact collection", sourceAlias(lu))
	}
	legExplode, err := unnestExplode(lu.CorrelatedCollection, lu)
	if err != nil {
		t.setTranslateErr(err)
		return false
	}
	legCorr := unnestSourceCorrelation(lu)
	legFields, _, ok := unnestSeedInnerFields(legCorr, lu, legArray.ElementType)
	if !ok {
		return t.lateralFail("unnest %s over a lateral leg binds no column", sourceAlias(lu))
	}
	b.fields = append(b.fields, legFields...)
	b.quants = append(b.quants, expressions.NamedForEachQuantifier(legCorr, expressions.InitialOf(legExplode)))
	b.aliases = append(b.aliases, legCorr.Name())
	b.unnestLegs = append(b.unnestLegs, lu)
	return true
}

// lateralPlainLeg adds a non-unnest leg re-rooted on the tip's merged row; false
// carries a translate error, or none when its translation already failed.
func (t *cascadesTranslator) lateralPlainLeg(tc translateCtx, b *lateralLegsBuild, leg logical.LogicalOperator, rb *lateralLegRebaser) bool {
	rebuilt, enumerated := rebuildInnerWithValues(leg, rb.rebase)
	if !enumerated || !rb.rebased {
		return t.lateralFail("lateral leg %s over a chained unnest reads the spine where its merged row cannot place it", sourceAlias(leg))
	}
	ref := t.translateRef(tc, rebuilt)
	if ref == nil {
		return false
	}
	legCorr := values.NamedCorrelationIdentifier(legBinding(rebuilt))
	legType := t.ordinalLegType(tc, rebuilt)
	if legType == nil {
		return t.lateralFail("lateral leg %s over a chained unnest has no positional row", sourceAlias(leg))
	}
	legQOV, err := values.NewQuantifiedObjectValue(legCorr, legType)
	if err != nil {
		t.setTranslateErr(err)
		return false
	}
	for i := range legType.Fields {
		resolved, err := values.ResolveOrdinalSeedField(legQOV, i)
		if err != nil {
			t.setTranslateErr(err)
			return false
		}
		fv, _ := values.AsFieldValue(resolved)
		b.fields = append(b.fields, values.RecordConstructorField{Name: fv.DisplayName(), Value: resolved})
	}
	b.quants = append(b.quants, expressions.NamedForEachQuantifier(legCorr, ref))
	b.aliases = append(b.aliases, sourceAlias(leg))
	return true
}

// lateralLegsSelect builds the tip's select over the accumulated quantifiers
// and bakes where onto it; nil carries a translate error.
func (t *cascadesTranslator) lateralLegsSelect(
	tc translateCtx,
	b *lateralLegsBuild,
	cur *logical.LogicalJoin,
	u *logical.LogicalUnnest,
	prefix logical.LogicalOperator,
	where predicates.QueryPredicate,
) expressions.RelationalExpression {
	sel, err := expressions.NewSelectExpressionWithJoinType(
		values.NewRawRecordConstructorValue(b.fields...), b.quants, nil, b.aliases, expressions.JoinInner)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	if where == nil {
		return sel
	}
	var preds []predicates.QueryPredicate
	for _, conjunct := range predicates.FlattenConjunction([]predicates.QueryPredicate{where}) {
		conjunct = rewriteUnnestPredicate(conjunct, u)
		for _, lu := range b.unnestLegs {
			conjunct = rewriteUnnestPredicate(conjunct, lu)
		}
		if prefix != nil {
			baked, ok := t.chainedSpineConjunct(tc, cur, sel, conjunct)
			if !ok {
				t.lateralFail("a WHERE over a chained unnest and its lateral legs reads the spine where its merged row cannot place it")
				return nil
			}
			conjunct = baked
		}
		preds = append(preds, conjunct)
	}
	return t.exactSelectWithJoinType(sel.GetResultValue(), b.quants, preds, b.aliases, expressions.JoinInner)
}
