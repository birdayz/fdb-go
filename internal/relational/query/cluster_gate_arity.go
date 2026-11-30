// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SelectMergeRule.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// derivedBodyOpaqueOrdinalLeg reports whether a CTE/derived-table body presents a
// CLEAN single-namespace ordinal row at its derived boundary — so a parent may
// gate over the derived source as an OPAQUE arity-1 leg even though the body's
// internal cluster is an unnest (which poisons clusterArity/ordinalEligible as a
// direct leg). It admits ONLY the BARE-PROJECTED unnest-cluster body:
//
//	WITH D AS (SELECT x [, y …] FROM <sources>, <lateral unnest> [WHERE …]) …
//
// The projection to BARE (unqualified) names is load-bearing: the parent's
// `D.col` read resolves POSITIONALLY to the renamed bare column, whereas a
// `SELECT *` body keeps qualified multi-source names (`LA.K`) that the parent's
// `D.K` read cannot map (ordinal -1 strand). A correlated-scalar projection stays
// name-model (per-row scalar needs the clusterPullUp rework). This makes the
// enclosed-CTE E-1b leg (`WITH D AS (SELECT X FROM A,B,A.arr AS X WHERE …) SELECT
// D.X FROM D, EEV`) ordinalize coherently: the PARENT gates → the body translates
// FRESH (prevEnclosure false) → its unnest cluster gathers, and the parent reads
// D's projected row opaquely. No anchored re-enumeration (the name-model residual)
// is involved — the opposite of forcing the enclosed inner cluster to gate under a
// still-name-model parent, which strands the seed at 0 rows.
func (t *cascadesTranslator) derivedBodyOpaqueOrdinalLeg(tc translateCtx, body logical.LogicalOperator) bool {
	proj, ok := body.(*logical.LogicalProject)
	if !ok || len(proj.Projections) == 0 || len(proj.CorrelatedScalarSubqueries) > 0 {
		return false
	}
	for i := range proj.Projections {
		name := proj.Projections[i]
		if i < len(proj.Aliases) && proj.Aliases[i] != "" {
			name = proj.Aliases[i]
		}
		if name == "*" || strings.Contains(name, ".") {
			return false
		}
	}
	// The projection body must reduce (through row-preserving filters) to a
	// lateral-unnest cluster — the shape that poisons clusterArity as a direct leg
	// but ordinalizes fresh via the gather path. A non-unnest body is either
	// already computable (a plain flattening join — not poison) or a shape whose
	// opaque-leg ordinalization is unverified; keep it name-model.
	//
	// A cluster with the unnest BURIED behind a later leg (`FROM q, q.bs AS b,
	// h`, a chain behind one, a first FROM item's chain behind one) is the
	// same cluster: the fresh body translation rotates it to the root form
	// before it lowers (rotateEnclosedUnnest, rotateBuriedChainedSpine), so it
	// is admitted exactly when one of those rotations classifies it.
	op := proj.Input
	for {
		switch o := op.(type) {
		case *logical.LogicalFilter:
			op = o.Input
		case *logical.LogicalJoin:
			if _, isUnnest := o.Right.(*logical.LogicalUnnest); isUnnest {
				return true
			}
			if _, _, _, _, rotates := t.rotateEnclosedUnnest(o); rotates {
				return true
			}
			_, rotates := t.rotateBuriedChainedSpine(tc, o)
			return rotates
		default:
			return false
		}
	}
}

// derivedBodyStarOrdinalLeg is derivedBodyOpaqueOrdinalLeg's STAR sibling: it
// reports whether a PROJECTION-LESS CTE/derived-table body (`WITH S AS (SELECT
// * FROM t, t.arr AS x [AT o] [WHERE …]) …`) is a SINGLE-LINK, SINGLE-SOURCE
// lateral unnest whose FRESH translation takes the ordinal seed — so the
// derived boundary flows the seed's POSITIONAL row under the seed's own labels
// (the outer scan's bare columns then the AS/AT aliases), and a parent may gate
// over the reference as an OPAQUE arity-1 leg. Returns the unnest join so the
// leg-schema authority (ordinalLegColumns) derives the boundary labels from the
// SAME node the seed builds over (its unnest-join arm — the layout-identity
// invariant).
//
// The admission mirrors the fresh body translation's own ordinal-seed gate
// EXACTLY (translateUnnestJoin: single-source arity, exists-safety via the
// single-alias bypass, segment classification) — an over-admission would type
// the leg positionally while the body falls back to the name-model anchored RC,
// whose interleaved bare+qualified field layout silently misaligns every
// positional read. Conditions:
//   - plain filters only above the join (a subquery-carrying WHERE routes the
//     body through the EXISTS/scalar dispatches — different seeds);
//   - a bare INNER comma unnest join (no ON) with an AS or AT
//     binding and a segment path (`t.arr`, `t.rec.arr`);
//   - a SINGLE-SOURCE, single-alias outer (clusterArity 1 — excludes the
//     merge-opaque FULL box, which is also arity 1 but multi-alias) bound to a
//     REAL table whose segment path names an ARRAY (the classification
//     gauntlet's own resolvers: a non-resolving segment 0 is a template-qualified
//     cross join, not an unnest; a CTE/derived-bound source classifies through
//     its body — residual class 3);
//   - NOT under an existential (the under-EXISTS seed gate adds scope-collision
//     arms this admission does not replicate);
//   - SHADOW-DEDUPED, then UNIQUE, boundary labels: a link's AS/AT alias
//     SHADOWS a same-named column of the spine's BOTTOM source (`t.scarr AS
//     SUB` over a table with a scalar SUB) — the RFC-142 collision rule the
//     name model applied everywhere (buildUnnestResultValue drops the outer's
//     bare field; the star expansion of the direct query exposes ONE such
//     column, the element). The boundary labels drop the shadowed bottom
//     occurrence, so the normalization's bare projection resolves the
//     surviving label through the SAME shadow rule — element/ordinal wins,
//     identical to the WITH form's pinned rows. (Java resolves this collision
//     differently — a duplicate-label CTE column reference is AMBIGUOUS_COLUMN,
//     SemanticAnalyzer.resolveIdentifier — but Go's deployed RFC-142 shadow
//     semantics governs the whole unnest surface; aligning the collision model
//     with Java's is a conformance question for that surface as a whole, not a
//     per-boundary special case.) Any dup the shadow rule does NOT explain
//     (two links sharing an alias, bottom-internal dups) still declines.
//
// A CHAINED star body (`SELECT * FROM t, t.arr AS x, x.sub AS y`) is admitted
// through the SAME gate its fresh translation runs — chainedUnnestOrdinalGate,
// the side-effect-free factoring of translateChainedUnnestOrdinal's decision
// (spine walk + seed-safety + owner slot + collection/seed construction) — so
// admission ⇔ the top link ordinalizes; no admission/translation drift is
// possible for the top link, and the gate's whole-spine derivations
// (ordinalLegType over every prefix) cover the deeper links' schemas.
//
// Returns the boundary LABELS (shadow-deduped, unique) — the single authority
// every consumer shares: the translateScan normalization projects exactly
// these names, and the leg-schema arms (legColumns cteScope/LogicalCTE) type
// the boundary by them.
func (t *cascadesTranslator) derivedBodyStarOrdinalLeg(tc translateCtx, body logical.LogicalOperator) ([]values.Field, bool) {
	if t.md == nil || tc.unnestUnderExistential {
		return nil, false
	}
	op := body
	for {
		f, isF := op.(*logical.LogicalFilter)
		if !isF {
			break
		}
		if len(f.ExistsSubqueries) > 0 || len(f.ScalarSubqueries) > 0 ||
			len(f.CorrelatedScalarSubqueries) > 0 {
			return nil, false
		}
		op = f.Input
	}
	j, isJ := op.(*logical.LogicalJoin)
	if !isJ || j.Kind != logical.JoinInner || j.OnPredicate != nil {
		return nil, false
	}
	u, isU := j.Right.(*logical.LogicalUnnest)
	if !isU || (u.Alias == "" && u.AtAlias == "") {
		return nil, false
	}
	if isSpineLink(j.Left, u) {
		// The CHAINED star body: the top link is owned by a deeper link's
		// element. Mirror translateChainedUnnestJoin's gauntlet side-effect-free:
		// the AS==AT overwrite reject (translation loud-errors it; the admission
		// just declines so the raw body surfaces that error itself), the
		// classification (must be a genuine ARRAY sub-path — the non-array
		// dispositions loud-error in translation), then the factored ordinal
		// gate. The correlations passed are the seed's own (sourceAlias /
		// unnestSourceCorrelation); the built values are discarded — the gate is
		// side-effect-free construction.
		if unnestCorrelationReject(j.Left, u) != nil {
			return nil, false
		}
		_, _, array := boundUnnestCollection(u)
		if array == nil {
			return nil, false
		}
		outerCorr := unnestOuterCorrelation(j.Left)
		if _, _, ok := t.chainedUnnestOrdinalGate(tc, j, u, outerCorr, unnestSourceCorrelation(u), array.ElementType); !ok {
			return nil, false
		}
	} else {
		if t.clusterArity(tc, j.Left) != 1 || len(outerBoundAliases(j.Left)) != 1 {
			return nil, false
		}
		if _, _, array := boundUnnestCollection(u); array == nil {
			return nil, false
		}
	}
	cols := t.ordinalLegColumns(tc, j)
	if cols == nil {
		return nil, false
	}
	// Collect the spine links' AS/AT aliases (the SHADOWING names) and their
	// column count. The seed layout appends the link columns AFTER the bottom
	// source's run, so the alias columns are exactly the trailing aliasCount
	// entries of cols — an earlier same-named entry in the BOTTOM region is the
	// shadowed outer occurrence (dropped); a dup wholly inside the alias region
	// (two links sharing a name) is not a shadow and declines below.
	shadowing, aliasCount := starSpineAliasBindings(j)
	bottomLen := len(cols) - aliasCount
	lastIdx := make(map[string]int, len(cols))
	for i, c := range cols {
		lastIdx[unicode15.ToUpperString(c.Name)] = i
	}
	labels := make([]values.Field, 0, len(cols))
	for i, c := range cols {
		key := unicode15.ToUpperString(c.Name)
		if _, shadowed := shadowing[key]; shadowed && i < bottomLen && lastIdx[key] != i {
			continue // a bottom-source column a link's AS/AT alias shadows
		}
		labels = append(labels, c)
	}
	seen := make(map[string]struct{}, len(labels))
	for _, c := range labels {
		key := unicode15.ToUpperString(c.Name)
		if _, dup := seen[key]; dup {
			return nil, false
		}
		seen[key] = struct{}{}
	}
	return labels, true
}

// starBodyBoundaryInputOrdinals maps the shadow-deduplicated boundary columns
// returned by derivedBodyStarOrdinalLeg back to the raw ordinal row emitted by
// the admitted unnest spine. A shadowing AS/AT column is the LAST same-named
// occurrence in that row: bottom-source fields precede every link field, and
// derivedBodyStarOrdinalLeg has already rejected every duplicate not explained
// by that shadow rule. Keeping this mapping separate from Field.Ordinal matters:
// the returned fields describe the compact OUTPUT row and must retain their
// ordinary slice-position ordinals; the source positions can contain gaps.
func (t *cascadesTranslator) starBodyBoundaryInputOrdinals(
	tc translateCtx,
	body logical.LogicalOperator,
	boundary []values.Field,
) ([]int, bool) {
	op := body
	for {
		filter, ok := op.(*logical.LogicalFilter)
		if !ok {
			break
		}
		op = filter.Input
	}
	join, ok := op.(*logical.LogicalJoin)
	if !ok {
		return nil, false
	}
	raw := t.ordinalLegColumns(tc, join)
	if len(raw) < len(boundary) {
		return nil, false
	}
	ordinals := make([]int, len(boundary))
	previous := -1
	for i, output := range boundary {
		ordinal := -1
		for j, input := range raw {
			if unicode15.EqualFold(input.Name, output.Name) {
				ordinal = j // last occurrence is the shadow winner
			}
		}
		// Boundary order is raw-row order with shadowed bottom occurrences
		// removed, so the mapping must remain strictly increasing. This also
		// rejects any future dedup policy that the last-occurrence rule cannot
		// represent instead of silently permuting slots.
		if ordinal <= previous {
			return nil, false
		}
		ordinals[i] = ordinal
		previous = ordinal
	}
	return ordinals, true
}

// starSpineAliasBinding is one spine link label's binding: the link's VISIBLE
// correlation name plus the label's slot WITHIN the link's leg window (the
// element rides slot 0, the AT ordinal slot 1 — the AT Explode's layout).
type starSpineAliasBinding struct {
	Corr string
	Ord  int
}

// starSpineAliasBindings walks a star body's unnest-right spine (the top join
// down through every lateral link) and returns each link's AS/AT LABEL mapped
// to the link's VISIBLE correlation name (unnestSourceCorrelation — the
// quantifier both bindings ride, the exact correlation the SQL resolver's
// ResolveColumnShadowingQualified emits for a reference to the binding) plus
// the label's leg-window ordinal, plus the total alias-column COUNT (kept
// separately: two links sharing a label collapse to one map key but still
// contribute two seed columns — the count anchors the bottom-region boundary
// in the shadow dedup, and the shared-label shape itself declines at the
// unique guard).
func starSpineAliasBindings(j *logical.LogicalJoin) (map[string]starSpineAliasBinding, int) {
	bindings := make(map[string]starSpineAliasBinding, 2)
	count := 0
	for cur := logical.LogicalOperator(j); ; {
		bj, isJoin := cur.(*logical.LogicalJoin)
		if !isJoin {
			break
		}
		un, isUn := bj.Right.(*logical.LogicalUnnest)
		if !isUn {
			break
		}
		corr := unnestSourceCorrelation(un).Name()
		ord := 0
		if un.Alias != "" {
			bindings[unicode15.ToUpperString(un.Alias)] = starSpineAliasBinding{Corr: corr, Ord: ord}
			ord++
			count++
		}
		if un.AtAlias != "" {
			bindings[unicode15.ToUpperString(un.AtAlias)] = starSpineAliasBinding{Corr: corr, Ord: ord}
			count++
		}
		cur = bj.Left
	}
	return bindings, count
}

// clusterArity computes the post-flattening ForEach arity of the transitive
// inner-join-equivalent cluster rooted at op: how many ForEach quantifiers
// this subtree contributes to the select that ultimately absorbs it under
// maximal SelectMergeRule flattening.
//
// The classification mirrors the rule's ACTUAL mergeability, not a simpler
// shorthand (two deliberate simplifications below, both failing toward the
// name model when in doubt):
//
//   - inner/cross join: arity(L) + arity(R) — the join select merges into
//     inner-equivalent parents and absorbs mergeable children;
//   - filter/project WITHOUT subqueries: transparent — they lower to selects
//     the rule merges through (rule_select_merge.go TranslationMap path);
//   - filter/project WITH rider subqueries: TRANSPARENT
//     for EXISTS riders and UNCORRELATED scalar riders. Their selects merge
//     (ChildrenAsSet is true) and the rule splices ALL child quantifiers —
//     the existential legs ride the merged select, which the 2+1 flatten's
//     ordinal seed threads; an uncorrelated scalar is a
//     pre-evaluated root-context binding (shape-agnostic).
//     Neither adds a ForEach quantifier. A CORRELATED projection scalar
//     still POISONS: per-outer-row evaluation needs a dedicated pull-up
//     rework (booked);
//   - outer join: opaque leaf of 1 (ChildrenAsSet opacity, both directions);
//   - aggregate / DISTINCT / sort / limit / union: opaque leaf of 1 — they
//     lower to non-SelectExpression boxes (not
//     RelationalExpressionWithPredicates), which the rule cannot merge or
//     merge through;
//   - scan of a cteScope-registered body: arity(body) — translateScan inlines
//     the body per scan site and its selects merge up through the projection
//     wrapper (the flattening-evasion shape flows through here). The body is
//     temporarily removed from scope while walking, exactly like
//     translateScan/legColumns, so a same-named scan inside the body resolves
//     to the real table instead of recursing forever;
//   - scan of a cteExprScope name (recursive-CTE self-reference / temp
//     table): leaf of 1 — a pre-translated opaque reference;
//   - base-table scan: leaf of 1;
//   - non-recursive LogicalCTE (derived table): arity(Main) with the body in
//     scope; recursive: POISON (rare in a leg; conservative);
//   - anything else: POISON.
func (t *cascadesTranslator) clusterArity(tc translateCtx, op logical.LogicalOperator) int {
	switch o := op.(type) {
	case *logical.LogicalJoin:
		if _, isUnnest := o.Right.(*logical.LogicalUnnest); isUnnest {
			return arityPoison
		}
		if o.Kind == logical.JoinFull {
			// FULL OUTER: genuinely opaque (never rewritten, never merged).
			return 1
		}
		if o.Kind != logical.JoinInner {
			// LEFT/RIGHT OUTER: RewriteOuterJoinRule
			// dissolves the box into an INNER + null-on-empty select, and
			// the dissolved select MERGES into inner-equivalent parents —
			// the PRESERVED side's legs splice in and the null-on-empty
			// quantifier splices as EXACTLY ONE leg whose child never
			// merges (verified in both engines: Java's SelectMergeRule
			// matches via forEachQuantifierWithoutDefaultOnEmptyOverRef;
			// Go's rule skips IsNullOnEmpty quantifiers identically). So
			// post-flattening arity IS computable: preserved + 1. Poison
			// propagates from the preserved side.
			preserved := o.Left
			if o.Kind == logical.JoinRight {
				preserved = o.Right
			}
			p := t.clusterArity(tc, preserved)
			if p == arityPoison {
				return arityPoison
			}
			return p + 1
		}
		l := t.clusterArity(tc, o.Left)
		if l == arityPoison {
			return arityPoison
		}
		r := t.clusterArity(tc, o.Right)
		if r == arityPoison {
			return arityPoison
		}
		return l + r
	case *logical.LogicalFilter:
		if len(o.CorrelatedScalarSubqueries) > 0 {
			// A correlated scalar filter materializes a per-row LEFT-scalar box
			// before applying WHERE; it is not transparent to cluster arity.
			return arityPoison
		}
		// Rider subqueries are TRANSPARENT to arity. An
		// EXISTS rider's existential quantifier rides the post-flattening
		// merge (the 2+1 flatten's ordinal seed threads existential
		// quantifiers on the seed select), and an uncorrelated scalar rider
		// uncorrelated scalar rider is a pre-evaluated ROOT-context binding,
		// shape-agnostic. Neither adds a ForEach quantifier, so the filter
		// contributes its input's arity — the poison here made every cluster
		// with a subquery-bearing leg name-model for no structural reason.
		// TODO: two PRE-EXISTING reach limits are newly VISIBLE on
		// gated paths (loud 0AF00 on master too): a
		// rider filter OVER A JOIN body consumed as a leg, and multiple
		// existential riders on one filter — both bail in the single-
		// existential 2+1 implementation, never wrong rows.
		return t.clusterArity(tc, o.Input)
	case *logical.LogicalProject:
		if len(o.CorrelatedScalarSubqueries) > 0 {
			// A CORRELATED scalar needs per-outer-row evaluation the flat
			// seed cannot express (needs a clusterPullUp extension, booked) —
			// still poison.
			return arityPoison
		}
		// Uncorrelated projection scalars: root-context bindings — transparent,
		// same as an uncorrelated scalar rider on a filter.
		return t.clusterArity(tc, o.Input)
	case *logical.LogicalScan:
		producer := logical.ResolveScan(o, t.cteScope)
		if _, ok := t.cteExprScope[producer]; ok {
			return 1
		}
		if producer != nil {
			if producer.Recursive() {
				return 1
			}
			body := producer.Body()
			if t.derivedBodyOpaqueOrdinalLeg(tc, body) {
				// A bare-projected unnest-cluster derived boundary is OPAQUE: its
				// internal unnest poison does not propagate past the boundary — the
				// parent sees ONE projected leg (arity 1). Its unnest cluster
				// ordinalizes fresh inside the boundary.
				return 1
			}
			if _, star := t.derivedBodyStarOrdinalLeg(tc, body); star {
				// The single-link STAR body is equally opaque: its boundary is
				// the unnest seed's positional row (one leg, arity 1).
				return 1
			}
			var a int
			t.inCTEDefiningScope(producer, func() { a = t.clusterArity(tc, body) })
			return a
		}
		return 1
	case *logical.LogicalInlineValues, *logical.LogicalSingleton:
		return 1
	case *logical.LogicalUnnest:
		// A standalone correlated unnest (a block's first FROM item over an
		// enclosing query's array, translateCorrelatedPrimaryUnnest) is ONE
		// quantifier, its Explode, correlated only outside the cluster.
		return 1
	case *logical.LogicalCTE:
		if o.Recursive() {
			return arityPoison
		}
		previous := t.cteScope
		t.cteScope = previous.With(o.CTEProducer)
		defer func() { t.cteScope = previous }()
		return t.clusterArity(tc, o.Main)
	case *logical.LogicalAggregate, *logical.LogicalDistinct, *logical.LogicalSort,
		*logical.LogicalLimit, *logical.LogicalUnion:
		return 1
	default:
		return arityPoison
	}
}
