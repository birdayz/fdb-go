// Portions derived from FoundationDB Record Layer (PartitionSelectRule.java,
// Quantifier.java, SelectExpression.java, ExplorationCascadesRule.java,
// and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

func buildPartitionHalves(
	ctx *partitionSelectContext,
	mask int,
	shouldJoinRightDeep, shouldDeferCrossProducts bool,
) (
	lowerAliases, upperAliases map[values.CorrelationIdentifier]struct{},
	keepsForEachBlock, keepsFilteredBlock, ok bool,
) {
	n := len(ctx.allAliases)
	lowerAliases = make(map[values.CorrelationIdentifier]struct{})
	for bit := 0; bit < n; bit++ {
		if mask&(1<<bit) != 0 {
			lowerAliases[ctx.allAliases[bit]] = struct{}{}
		}
	}
	if len(lowerAliases) == 0 {
		return nil, nil, false, false, false
	}
	// If right-deep only, require upper has exactly 1 quantifier.
	if shouldJoinRightDeep && len(lowerAliases) != len(ctx.quantifiers)-1 {
		return nil, nil, false, false, false
	}
	upperAliases = make(map[values.CorrelationIdentifier]struct{})
	for _, q := range ctx.quantifiers {
		a := q.GetAlias()
		if _, inLower := lowerAliases[a]; !inLower {
			upperAliases[a] = struct{}{}
		}
	}
	if len(upperAliases) == 0 {
		return nil, nil, false, false, false
	}

	// Search preferences cannot eliminate the sole implementable projected
	// existential continuation. Other partitions still honor deferral.
	_, continuationAbove := upperAliases[ctx.projectedContinuation]
	keepsForEachBlock = ctx.hasProjectedContinuation && len(upperAliases) == 1 && continuationAbove
	// Its FILTERING twin: a `WHERE EXISTS` whose conjuncts each read a
	// different leg (`z.k = w.id AND z.v > h.f` over `FROM w, h`) connects
	// the legs only THROUGH itself, so the whole ForEach block below it is
	// the one bipartition that keeps the semi-join's predicates together
	// (other splits can strand the upper structural existential predicate).
	// The block is disconnected on its own, and the guard below would
	// prune it, leaving the select with no plan (0AF00 where the Java
	// target answers). Admit it exactly when counting the existential's
	// predicates connects the block.
	_, filteringAbove := upperAliases[ctx.filteringContinuation]
	keepsFilteredBlock = ctx.hasFilteringContinuation && len(upperAliases) == 1 && filteringAbove &&
		aliasesConnectedByPredicates(withAlias(lowerAliases, ctx.filteringContinuation), ctx.allPredicates)

	// Check independent quantifiers partitioning for cross-product deferral.
	if len(ctx.independentPartitioning) > 1 && !keepsForEachBlock && shouldDeferCrossProducts {
		if !isCrossProduct(ctx.independentPartitioning, lowerAliases, upperAliases) {
			return nil, nil, false, false, false
		}
	}
	return lowerAliases, upperAliases, keepsForEachBlock, keepsFilteredBlock, true
}

func checkPartitionDependencies(
	ctx *partitionSelectContext,
	lowerAliases, upperAliases map[values.CorrelationIdentifier]struct{},
) (
	uppersDependingOnLowers map[values.CorrelationIdentifier]struct{},
	lowersCorrelatedToByUpperAliases map[values.CorrelationIdentifier]struct{},
	lowerAliasCorrelatedToByUpperAliases values.CorrelationIdentifier,
	ok bool,
) {
	// A LOWER quantifier may depend on an UPPER one: the lower select is then
	// correlated to that upper quantifier, and the upper select's own
	// partitioning makes it the inner of the leg it reads — Java's rule has
	// no check here, and for lateral legs correlated to an earlier leg
	// (`FROM w, (… w.arr …) AS d, (… d.k …) AS e`) the lower {d, e} under
	// {w} is the only bipartition there is. What admitting such a lower
	// newly allows is a null-on-empty quantifier (a LEFT JOIN's
	// null-supplying leg) as the lower's OUTER, whose extension must not be
	// lost; the NLJ rule wraps that outer in DefaultOnEmpty as Java's
	// planPartitionToPhysical does, and declines the existential lowering
	// that has no such wrap. The LEFT JOIN shapes themselves plan without
	// this admission (restoring the old refusal leaves them green).

	// Reject partitioning if it would cause a dependency cycle.
	// Collect upper aliases that depend on lower aliases.
	uppersDependingOnLowers = make(map[values.CorrelationIdentifier]struct{})
	for upperAlias := range upperAliases {
		deps := ctx.fullCorrelationOrder[upperAlias]
		for lowerAlias := range lowerAliases {
			if _, hasDep := deps[lowerAlias]; hasDep {
				uppersDependingOnLowers[upperAlias] = struct{}{}
				break
			}
		}
	}
	// Check if any lower aliases depend on those upper aliases.
	for lowerAlias := range lowerAliases {
		deps := ctx.fullCorrelationOrder[lowerAlias]
		for upperDep := range uppersDependingOnLowers {
			if _, hasDep := deps[upperDep]; hasDep {
				return nil, nil, values.CorrelationIdentifier{}, false
			}
		}
	}

	// Prefer right-deep DAGs: reject partitioning that would force
	// rebasing the outer side (when multiple lowers are correlated to
	// by uppers).
	lowersCorrelatedToByUpperAliases = make(map[values.CorrelationIdentifier]struct{})
	for upperAlias := range upperAliases {
		deps := ctx.fullCorrelationOrder[upperAlias]
		for lowerAlias := range lowerAliases {
			if _, hasDep := deps[lowerAlias]; hasDep {
				lowersCorrelatedToByUpperAliases[lowerAlias] = struct{}{}
			}
		}
	}
	if len(lowersCorrelatedToByUpperAliases) > 1 {
		return nil, nil, values.CorrelationIdentifier{}, false
	}
	if len(lowersCorrelatedToByUpperAliases) == 0 {
		lowerAliasCorrelatedToByUpperAliases = values.UniqueCorrelationIdentifier()
	} else {
		for a := range lowersCorrelatedToByUpperAliases {
			lowerAliasCorrelatedToByUpperAliases = a
			break
		}
	}
	return uppersDependingOnLowers, lowersCorrelatedToByUpperAliases, lowerAliasCorrelatedToByUpperAliases, true
}

func classifyPartitionPredicates(
	ctx *partitionSelectContext,
	lowerAliases, upperAliases, uppersDependingOnLowers map[values.CorrelationIdentifier]struct{},
) (
	lowerPredicates, upperPredicates, deeplyCorrelatedPredicates []predicates.QueryPredicate,
	lowersCorrelatedToByUppers []values.CorrelationIdentifier,
	liveViaPredicate map[values.CorrelationIdentifier]struct{},
) {
	// Track which lower aliases are referenced by upper predicates
	// or the result value (the "live" set this lower must flow up).
	//
	// Determine which lower aliases the result value needs ("live" via the
	// result): exactly the lowers it references (GetCorrelatedToOfValue) —
	// an ordinal seed's referenced set is trustworthy (no RV hides its
	// real projection).
	// liveViaPredicate records the lowers made live by a SPANNING PREDICATE, as
	// against those made live only by the result value. The two are the same
	// thing for a ForEach and different things for an existential.
	liveViaPredicate = map[values.CorrelationIdentifier]struct{}{}
	resultCorrelatedToLowers := intersectAliases(lowerAliases, values.GetCorrelatedToOfValue(ctx.resultValue))
	for a := range resultCorrelatedToLowers {
		lowersCorrelatedToByUppers = append(lowersCorrelatedToByUppers, a)
	}

	// Classify predicates.
	for _, pred := range ctx.allPredicates {
		correlatedTo := predicates.GetCorrelatedToOfPredicate(pred)
		// A reference to an alias BURIED inside an existential quantifier's
		// subgraph correlates the predicate to THAT quantifier (see
		// buriedToExistential above) — it must land in the half holding the
		// existential, never float free of it.
		for c := range correlatedTo {
			if esqAlias, buried := ctx.buriedToExistential[c]; buried {
				correlatedTo[esqAlias] = struct{}{}
			}
		}
		correlatedToLower := intersectAliases(lowerAliases, correlatedTo)
		correlatedToUpper := intersectAliases(upperAliases, correlatedTo)

		if len(correlatedToUpper) > 0 {
			if len(correlatedToLower) > 0 {
				// Java allows a correlated lower unless an upper dependency
				// would turn the new predicate correlation into a cycle.
				if len(intersectAliases(correlatedToUpper, uppersDependingOnLowers)) == 0 {
					lowerPredicates = append(lowerPredicates, pred)
					continue
				}
				upperPredicates = append(upperPredicates, pred)
				for a := range correlatedToLower {
					lowersCorrelatedToByUppers = append(lowersCorrelatedToByUppers, a)
					// Structural existential predicates cannot read a positional witness.
					liveViaPredicate[a] = struct{}{}
				}
			} else {
				upperPredicates = append(upperPredicates, pred)
			}
		} else if len(correlatedToLower) > 0 {
			lowerPredicates = append(lowerPredicates, pred)
		} else {
			deeplyCorrelatedPredicates = append(deeplyCorrelatedPredicates, pred)
		}
	}
	// Dedup the lower aliases the upper correlates to (the live set — the same
	// alias can be added by both the result value and a spanning predicate).
	// Without this a merged lower would list duplicate
	// aliases.
	lowersCorrelatedToByUppers = dedupAliases(lowersCorrelatedToByUppers)
	return lowerPredicates, upperPredicates, deeplyCorrelatedPredicates, lowersCorrelatedToByUppers, liveViaPredicate
}

func isPartitionAdmissible(
	ctx *partitionSelectContext,
	lowerAliases, upperAliases, lowersCorrelatedToByUpperAliases map[values.CorrelationIdentifier]struct{},
	lowerAliasCorrelatedToByUpperAliases values.CorrelationIdentifier,
	lowersCorrelatedToByUppers []values.CorrelationIdentifier,
	liveViaPredicate map[values.CorrelationIdentifier]struct{},
	lowerPredicates []predicates.QueryPredicate,
	keepsForEachBlock, keepsFilteredBlock bool,
) bool {
	// Structural existential predicates require a QOV operand; they cannot read
	// a positional witness field. Projected ExistsValue has no such restriction.
	for _, a := range lowersCorrelatedToByUppers {
		if ctx.aliasToQ[a].Kind() == expressions.QuantifierExistential {
			if _, viaPredicate := liveViaPredicate[a]; viaPredicate {
				return false
			}
		}
	}

	// Skip a disconnected lower: ≥2 quantifiers no predicate links (a pure
	// cross product, e.g. {A,C} for chain A—B—C or {xx,yy} for a star). Its
	// tables share no join, so the partition is a genuine cartesian product
	// — never the cost-optimal shape, and the connected associativities
	// cover the same join orders. Go-tighter than Java (Java explores such
	// lowers and lets cost pruning kill them — dropping this guard blows
	// the 4-chain task baseline past the MaxTasks budget), so it must
	// never eat a bipartition Java NEEDS:
	//   - connectivity is judged by ANY select predicate touching both
	//     aliases — a spanning N-ary predicate (`a.x = b.y OR a.x = c.y`)
	//     connects its aliases even when dependencies keep it UPPER
	//     (judging by lowerPredicates alone starved that select of every
	//     bipartition → 0AF00); binary equijoins behave identically under
	//     both readings, so the pinned task baselines are unchanged;
	//   - a COMPONENT-ALIGNED split (isCrossProduct — no component
	//     straddles the halves) whose lower unions SINGLETON components is
	//     exempt: those are the UNAVOIDABLE cross products (`FROM a, b,
	//     c`, the EXISTS body `SELECT 1 FROM t2, t3, t4 …`), the only
	//     bipartitions such a select has. BOTH restrictions are
	//     load-bearing: the component-ALIGNED requirement (isCrossProduct)
	//     rejects a straddling lower ({d,PB} for
	//     `FROM (derived) d, PB, PB.ARR AS X`), which tears a lateral unnest
	//     from its array source; the SINGLETON requirement
	//     (lowerComponentsAreSingletons) bounds the exemption itself — a
	//     multi-alias component in the lower is a real join component, not an
	//     unavoidable cross product. Dropping the singleton conjunct does NOT
	//     surface as a plan-time error: the mis-partition (a lower unioning a
	//     whole multi-alias component with an extra leg, e.g. {A,Explode(A.ARR),B}
	//     for `FROM A, B, EE, A.ARR AS X`) PLANS cleanly and is cost-CHOSEN,
	//     then fails only at RUNTIME in the executor via the RFC-173 ordinal
	//     tripwire — RowEvalContext "multi-leg row cannot serve a source-relative
	//     ordinal" — because positionalMergeCase mis-wires the source-relative
	//     references for such a lower. That deeper gap (Go's positionalMergeCase
	//     cannot correctly wire a bipartition Java's PartitionSelectRule — which
	//     has only isCrossProduct — both plans AND executes) is a tracked
	//     follow-on; this guard keeps Go correct meanwhile by never admitting the
	//     shape into the search.
	//   - For an ORDINAL parent (the
	//     gathered flat unnest seed — every parent),
	//     a quantifier-level correlation edge IS
	//     connectivity: a lower of {source, Explode} is exactly the correct
	//     FlatMap pairing (the binary unnest shape), and rejecting it left
	//     the flat (N+1)-way select unimplementable.
	lowerConnected := aliasesConnectedByPredicates(lowerAliases, ctx.allPredicates)
	if !lowerConnected {
		lowerConnected = aliasesConnectedByPredicatesOrCorrelation(lowerAliases, ctx.allPredicates, ctx.fullCorrelationOrder)
	}
	disconnectedLower := len(lowerAliases) >= 2 && !lowerConnected
	// Preserve the complete row-producing block even when it is disconnected;
	// an existential dependency on several lower rows can require this split.
	if disconnectedLower && !keepsForEachBlock && !keepsFilteredBlock &&
		!(isCrossProduct(ctx.independentPartitioning, lowerAliases, upperAliases) &&
			lowerComponentsAreSingletons(ctx.independentPartitioning, lowerAliases)) {
		return false
	}

	// Validate upper-quantifier dependency constraints.
	if len(lowersCorrelatedToByUpperAliases) > 0 {
		if len(lowersCorrelatedToByUppers) > 1 {
			return false
		}
		if len(lowersCorrelatedToByUppers) == 1 && lowersCorrelatedToByUppers[0] != lowerAliasCorrelatedToByUpperAliases {
			return false
		}
	}

	// Only proceed if the partitioning is useful.
	if len(lowerAliases) == 1 && len(lowerPredicates) == 0 {
		return false
	}
	return true
}

// lowerComponentsAreSingletons reports whether every independent component
// intersecting the lower alias set is a SINGLETON — the pure-cross exemption's
// second gate: a multi-alias component inside a disconnected lower is glued by
// quantifier correlation, not predicates (a lateral unnest and its source),
// and tearing it apart builds plans the unnest machinery cannot evaluate.
// Singleton components are plain unjoined tables — the genuine
// unavoidable cross product.
func lowerComponentsAreSingletons(
	partitioning []map[values.CorrelationIdentifier]struct{},
	lowerAliases map[values.CorrelationIdentifier]struct{},
) bool {
	for _, comp := range partitioning {
		if len(comp) == 1 {
			continue
		}
		for a := range comp {
			if _, inLower := lowerAliases[a]; inLower {
				return false
			}
		}
	}
	return true
}

// independentForEachBlockBelowProjectedExistential declines ordinary joins,
// predicate-only or multiple existentials, and lower edge semantics/dependencies.
// Otherwise the sole existential's result-live identity determines the canonical
// partition: all ordinary ForEach rows below, the projected existential above.
// Existing partition dependency, liveness and exact-row guards still apply.
func independentForEachBlockBelowProjectedExistential(
	sel *expressions.SelectExpression,
	correlationOrder map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{},
) (values.CorrelationIdentifier, bool) {
	continuation, ok := soleExistentialOverIndependentForEach(sel, correlationOrder)
	if !ok {
		return values.CorrelationIdentifier{}, false
	}
	_, projected := values.GetCorrelatedToOfValue(sel.GetResultValue())[continuation]
	return continuation, projected
}

// independentForEachBlockBelowFilteringExistential is the predicate-only twin:
// the sole existential over two or more independent ForEach legs, read by the
// select's predicates and not by its result value (`WHERE EXISTS`). The caller
// admits the all-ForEach-below partition only when the existential's predicates
// are what connect that block.
func independentForEachBlockBelowFilteringExistential(
	sel *expressions.SelectExpression,
	correlationOrder map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{},
) (values.CorrelationIdentifier, bool) {
	continuation, ok := soleExistentialOverIndependentForEach(sel, correlationOrder)
	if !ok {
		return values.CorrelationIdentifier{}, false
	}
	if _, projected := values.GetCorrelatedToOfValue(sel.GetResultValue())[continuation]; projected {
		return values.CorrelationIdentifier{}, false
	}
	return continuation, true
}

func withAlias(set map[values.CorrelationIdentifier]struct{}, alias values.CorrelationIdentifier) map[values.CorrelationIdentifier]struct{} {
	out := make(map[values.CorrelationIdentifier]struct{}, len(set)+1)
	for a := range set {
		out[a] = struct{}{}
	}
	out[alias] = struct{}{}
	return out
}

// soleExistentialOverIndependentForEach declines ordinary joins, multiple
// existentials, and lower edge semantics/dependencies, and returns the one
// existential over two or more plain, mutually independent ForEach legs.
func soleExistentialOverIndependentForEach(
	sel *expressions.SelectExpression,
	correlationOrder map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{},
) (values.CorrelationIdentifier, bool) {
	var continuation values.CorrelationIdentifier
	ordinary, existentials := 0, 0
	for _, q := range sel.GetQuantifiers() {
		switch q.Kind() {
		case expressions.QuantifierForEach:
			if q.IsNullOnEmpty() || q.IsStrictSingle() || len(correlationOrder[q.GetAlias()]) != 0 {
				return values.CorrelationIdentifier{}, false
			}
			ordinary++
		case expressions.QuantifierExistential:
			existentials++
			continuation = q.GetAlias()
		default:
			return values.CorrelationIdentifier{}, false
		}
	}
	if ordinary < 2 || existentials != 1 {
		return values.CorrelationIdentifier{}, false
	}
	return continuation, true
}
