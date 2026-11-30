// Portions derived from FoundationDB Record Layer (Compensation.java,
// LinkedIdentitySet.java, LinkedIdentityMap.java, TranslationMap.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// TranslationMapFunc maps a realized base-quantifier alias to a TranslationMap
// that rebases compensated predicates/result values from the candidate's top
// alias to that realized alias. Ports Java's
// Function<CorrelationIdentifier, TranslationMap> passed to
// Compensation.apply / applyFinal / applyAllNeededCompensations
// (AbstractDataAccessRule: realizedAlias -> TranslationMap.ofAliases(candidateTopAlias, realizedAlias)).
type TranslationMapFunc func(realizedAlias values.CorrelationIdentifier) TranslationMap

// Memoizer places logical intermediates in shared groups and physical plans in fresh final groups.
type Memoizer interface {
	MemoizeUnknownExpression(expressions.RelationalExpression) *expressions.Reference
}

// ---------------------------------------------------------------------------
// Compensation interface
// ---------------------------------------------------------------------------

// Compensation is the byproduct of expression DAG matching. When a
// query subgraph Q matches a materialized data set M (e.g. an index),
// M may subsume Q but produce extraneous records. A Compensation
// corrects for that by applying post-operations such as filtering,
// distinct-ing, or reshaping results.
//
// Ports Java's com.apple.foundationdb.record.query.plan.cascades.Compensation.
//
// ForMatchCompensation implements Intersect, Union, Apply, and ApplyFinal.
type Compensation interface {
	// IsNeeded reports whether this compensation must be applied.
	// A ForMatch compensation can also report false when all of its
	// components are empty.
	IsNeeded() bool

	// IsImpossible reports whether this compensation cannot be applied.
	// Returns true only for ImpossibleCompensation or a ForMatch with
	// impossible=true.
	IsImpossible() bool

	// IsNeededForFiltering reports whether this compensation needs to
	// be applied for correct filtering. This matters when a caller cares
	// about the correct set of rows but not the result shape (e.g.
	// EXISTS predicates).
	IsNeededForFiltering() bool

	// IsFinalNeeded reports whether final (result-shape) compensation
	// must be applied when this compensation is at the top of a
	// compensation chain.
	IsFinalNeeded() bool

	// CanBeDeferred reports whether this compensation can be combined
	// with subsequent compensations further up the matched DAG or
	// whether it must be applied at the exact position that created it.
	CanBeDeferred() bool
}

// ---------------------------------------------------------------------------
// noCompensation — the "no compensation needed" sentinel
// ---------------------------------------------------------------------------

type noCompensation struct{}

func (noCompensation) IsNeeded() bool             { return false }
func (noCompensation) IsImpossible() bool         { return false }
func (noCompensation) IsNeededForFiltering() bool { return false }
func (noCompensation) IsFinalNeeded() bool        { return false }
func (noCompensation) CanBeDeferred() bool        { return true }
func (noCompensation) String() string             { return "no-compensation" }

// ---------------------------------------------------------------------------
// impossibleCompensation — identity element for the intersection monoid
// ---------------------------------------------------------------------------

type impossibleCompensation struct{}

func (impossibleCompensation) IsNeeded() bool             { return true }
func (impossibleCompensation) IsImpossible() bool         { return true }
func (impossibleCompensation) IsNeededForFiltering() bool { return true }
func (impossibleCompensation) IsFinalNeeded() bool        { return true }
func (impossibleCompensation) CanBeDeferred() bool        { return true }
func (impossibleCompensation) String() string             { return "impossible-compensation" }

// ---------------------------------------------------------------------------
// Sentinel values
// ---------------------------------------------------------------------------

var (
	// NoCompensation indicates that no additional operators need to be
	// injected to compensate for a match. Equivalent to Java's
	// Compensation.NO_COMPENSATION.
	NoCompensation Compensation = noCompensation{}

	// ImpossibleCompensation indicates that compensation is needed but
	// cannot be computed. It is the identity element for the
	// intersection monoid on compensations. Equivalent to Java's
	// Compensation.IMPOSSIBLE_COMPENSATION.
	ImpossibleCompensation Compensation = impossibleCompensation{}
)

// CompensatedResult bundles the results of computing result
// compensation for a partial match. Ports Java's
// Compensation.CompensatedResult.
type CompensatedResult struct {
	Impossible           bool
	ResultCompensationFn *ResultCompensationFunction
	GroupByMappings      *GroupByMappings
}

// ComputeResultCompensation computes the result compensation for the
// top operation's partial match. Ports Java's
// Compensation.computeResultCompensation.
func ComputeResultCompensation(pm PartialMatch, rootOfMatchPullUp *PullUp) *CompensatedResult {
	matchInfo := pm.GetMatchInfo()

	if rootOfMatchPullUp == nil {
		return &CompensatedResult{
			Impossible:           false,
			ResultCompensationFn: NoResultCompensation(),
			GroupByMappings:      EmptyGroupByMappings(),
		}
	}

	// The ADJUSTED map, not GetRegularMatchInfo().GetMaxMatchMap(): for an
	// adjusted match (MatchableSort re-anchor) the wrapper's map is the
	// child's map re-expressed through the sort level (AdjustMaybe), and the
	// root pull-up's pull-through lives in that same level's namespace.
	// Reading the underlying regular info's map here fed the pull-up a
	// query value one candidate level too deep — the MaxMatchMap could not
	// bridge the level's alias and EVERY adjusted match's compensation
	// collapsed to Impossible (Java reads matchInfo.getMaxMatchMap() on the
	// wrapper, Compensation.java:466).
	mmm := matchInfo.GetMaxMatchMap()
	if mmm == nil {
		return nil
	}
	pulledUp := rootOfMatchPullUp.PullUpValueMaybe(mmm.GetQueryValue())
	if pulledUp == nil {
		return nil
	}

	var rcf *ResultCompensationFunction
	if qov, ok := values.AsQuantifiedObjectValue(pulledUp); ok && qov.Correlation() == rootOfMatchPullUp.GetCandidateAlias() {
		rcf = NoResultCompensation()
	} else {
		rcf = ResultCompensationOfValue(pulledUp)
	}

	return &CompensatedResult{
		Impossible:           rcf.IsImpossible(),
		ResultCompensationFn: rcf,
		GroupByMappings:      EmptyGroupByMappings(),
	}
}

// IntersectCompensations folds a slice of Compensations via the
// intersection monoid. The identity element is ImpossibleCompensation.
// Ports Java's `compensations.stream().reduce(impossibleCompensation, Compensation::intersect)`.
func IntersectCompensations(compensations []Compensation) Compensation {
	result := ImpossibleCompensation
	for _, c := range compensations {
		result = intersectTwo(result, c)
	}
	return result
}

// UnionCompensations folds a slice of Compensations via union.
// The identity element is NoCompensation.
func UnionCompensations(compensations []Compensation) Compensation {
	result := Compensation(NoCompensation)
	for _, c := range compensations {
		result = unionTwo(result, c)
	}
	return result
}

// intersectTwo dispatches intersection between any two Compensation
// values, handling the monoid identities.
func intersectTwo(a, b Compensation) Compensation {
	// ImpossibleCompensation is the identity: impossible ∩ X = X
	if _, ok := a.(impossibleCompensation); ok {
		return b
	}
	if _, ok := b.(impossibleCompensation); ok {
		return a
	}
	// A leg with NOTHING TO APPLY is absorbing for the intersection: it already
	// selects exactly its rows, so the intersection needs no residual of its
	// own. Primary-key distinct is a cardinality obligation rather than a
	// residual, so it is NOT absorbed — it combines with OR, and a leg that
	// needs it cannot lose it because another leg has no residual.
	//
	// The test is the pair of TERMS Java's WithSelectCompensation.intersect
	// checks at its own absorbing point (Compensation.java:771-774), not that
	// check transplanted: Java evaluates
	// `!intersectedChildCompensation.isNeededForFiltering() &&
	// !newResultResultCompensationFunction.isNeeded() &&
	// combinedPredicateMap.isEmpty()` on the COMBINED result, AFTER intersecting,
	// while this evaluates two of those terms PER OPERAND at dispatch and drops
	// the predicate-map term (IsNeededForFiltering already folds map emptiness
	// per operand). Neither the position nor the operands match; what carries
	// over is which two properties decide, and Java's own applyAllNeeded gates on
	// exactly those two (Compensation.java:220-229), which is why they are the
	// right pair at either position.
	//
	// What it is NOT is Java's `!isNeeded()` from the default intersect
	// (Compensation.java:369), which Go cannot spell here.
	// Go's IsNeeded carries requiresPrimaryKeyDistinct,
	// a term Java has no equivalent for, and including it stops the fold
	// absorbing after one step: NoCompensation ∩ pkDistinct yields a
	// PK-distinct-only compensation, IsNeeded reports it needed, the next leg
	// goes through the full Intersect and its residual comes back — while the
	// same three legs in another order keep absorbing.
	//
	// !IsNeededForFiltering() ALONE is not enough either, and that half is the
	// one a reader is likely to write. IsNeededForFiltering excludes the RESULT
	// compensation as well as the obligation, so on its own it swallows a leg
	// whose predicates are fully matched but whose result value must be
	// re-projected: primaryKeyDistinctOnlyCompensation rebuilds with
	// NoResultCompensation, IsFinalNeeded goes true to false, ApplyFinal is
	// skipped, and the intersection emits the index's flowed shape instead of
	// the query's projection. Wrong columns, not a lost optimization.
	//
	// A CHILD's result compensation is deliberately not part of this test.
	// Nothing can apply one — ApplyFinal reads its own function and does not
	// recurse — which is why IsNeeded stopped counting it too. See IsNeeded and
	// TestForMatchCompensation_AChildsResultCompensationIsUnreachable.
	if (!a.IsNeededForFiltering() && !a.IsFinalNeeded()) ||
		(!b.IsNeededForFiltering() && !b.IsFinalNeeded()) {
		return unionPrimaryKeyDistinctObligations(a, b)
	}
	// Both are ForMatchCompensation — delegate to the full algorithm.
	aFM, aOk := a.(*ForMatchCompensation)
	bFM, bOk := b.(*ForMatchCompensation)
	if aOk && bOk {
		return aFM.Intersect(bFM)
	}
	// Fallback: can't intersect non-ForMatch compensations.
	return ImpossibleCompensation
}

// unionPrimaryKeyDistinctObligations is the result of intersecting two
// compensations when at least ONE of them has nothing to apply. Both sides'
// filtering and result residuals are dropped and what survives is the union of
// their cardinality obligations.
//
// Only ONE leg is known to select exactly its rows, and the OTHER leg's residual
// is dropped anyway — that asymmetry is the whole content of this function and
// it is worth stating plainly rather than implying both were checked. It is what
// intersection means: a row must survive every leg, so a leg that filters
// nothing already selects the rows the intersection may return, and any further
// residual is redundant. Java's default intersect is the same shape
// (Compensation.java:369, `!isNeeded() || !other.isNeeded()` → noCompensation),
// dropping the residual of a leg it never examined.
//
// So this does NOT close the "wrong columns" case in general.
// intersectTwo(NoCompensation, resultOnly) still drops resultOnly's projection,
// and that is Java-conformant. What the IsFinalNeeded conjunct in intersectTwo's
// guard fixes is narrower: a leg is no longer treated as absorbing BECAUSE OF
// its own unapplied result function.
//
// NEITHER side's obligation may be discarded. Making this read only one
// operand's obligation reddens the order-independence laws in
// compensation_monoid_test.go; the test reports the violation count, which
// depends on its corpus size.
//
// The quantifier union below is NOT covered by those laws — see the note at the
// merge itself. The choice of representative is invisible to the laws but not
// to the quantifier set.
func unionPrimaryKeyDistinctObligations(a, b Compensation) Compensation {
	aOnly := primaryKeyDistinctOnlyCompensation(a)
	bOnly := primaryKeyDistinctOnlyCompensation(b)
	if !aOnly.IsNeeded() {
		return bOnly
	}
	if !bOnly.IsNeeded() {
		return aOnly
	}
	// Both carry an obligation. It is the same obligation either way — dedup by
	// primary key — but the two sides' MATCHED QUANTIFIERS are not
	// interchangeable, and returning one representative silently drops the
	// other's. Java unions them (Compensation.java:781-782, "each side can only
	// contribute at most one foreach quantifier"), and MatchedForEachAliasMaybe
	// later rebuilds on exactly that set.
	//
	// The COMPENSATED ALIASES are a different case and the citation above does
	// not cover them. Java takes ONE side (Compensation.java:801:
	// `getCompensatedAliases(), // both compensated aliases must be identical,
	// but too expensive to check`) — an asserted invariant it declines to
	// verify. Unioning is a deliberate WIDENING of that assertion: where Java
	// would be wrong if the sets ever differed, this is merely redundant, and
	// nothing here can afford to assume an unchecked invariant holds.
	//
	// Neither half is covered by the order-independence laws: shapeOf is five
	// booleans and can observe neither a quantifier set nor an alias set. Both
	// are here because of what Java does and what the downstream reader needs,
	// NOT because a test caught them — stated plainly rather than left to look
	// measured.
	aFM, aOk := aOnly.(*ForMatchCompensation)
	bFM, bOk := bOnly.(*ForMatchCompensation)
	if !aOk || !bOk {
		return aOnly
	}
	// The CHILD slot carries the two operands' NESTED obligations, combined by
	// the same rule one level down. Passing NoCompensation here instead drops
	// them, and a nested primary-key-distinct obligation IS applied — Apply
	// recurses through the chain, which is exactly why IsNeeded still counts it.
	// Measured before the recursion was added: a two-level chain intersected
	// with a one-level one came back at depth 1 with a noCompensation child.
	//
	// Recursion terminates because primaryKeyDistinctOnlyCompensation has
	// already reduced both sides, so each step strictly shortens the chain and
	// the non-ForMatch base case returns immediately.
	return NewForMatchCompensationWithPrimaryKeyDistinct(
		aFM.impossible || bFM.impossible,
		unionPrimaryKeyDistinctObligations(aFM.childCompensation, bFM.childCompensation),
		EmptyPredicateCompensationMap(),
		unionQuantifiersOrdered(aFM.matchedQuantifiers, bFM.matchedQuantifiers),
		nil,
		unionAliasSets(aFM.compensatedAliases, bFM.compensatedAliases),
		NoResultCompensation(),
		EmptyGroupByMappings(),
		true,
	)
}

// unionAliasSets is the set union of two compensated-alias sets, allocating a
// fresh map so neither operand is mutated.
func unionAliasSets(
	a, b map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	out := make(map[values.CorrelationIdentifier]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

// primaryKeyDistinctOnlyCompensation strips filtering and result residuals
// while retaining cardinality-correction obligations at their original match
// levels. This is the distinct-aware result of intersecting a compensation
// with NoCompensation.
func primaryKeyDistinctOnlyCompensation(compensation Compensation) Compensation {
	forMatch, ok := compensation.(*ForMatchCompensation)
	if !ok {
		return NoCompensation
	}

	child := primaryKeyDistinctOnlyCompensation(forMatch.childCompensation)
	if !forMatch.requiresPrimaryKeyDistinct {
		return child
	}

	return NewForMatchCompensationWithPrimaryKeyDistinct(
		child.IsImpossible(),
		child,
		EmptyPredicateCompensationMap(),
		forMatch.matchedQuantifiers,
		nil,
		forMatch.compensatedAliases,
		NoResultCompensation(),
		EmptyGroupByMappings(),
		true,
	)
}

// unionTwo dispatches union between any two Compensation values.
func unionTwo(a, b Compensation) Compensation {
	if !a.IsNeeded() && !b.IsNeeded() {
		return NoCompensation
	}
	if !a.IsNeeded() {
		return b
	}
	if !b.IsNeeded() {
		return a
	}
	aFM, aOk := a.(*ForMatchCompensation)
	bFM, bOk := b.(*ForMatchCompensation)
	if aOk && bOk {
		return aFM.Union(bFM)
	}
	return ImpossibleCompensation
}

// ---------------------------------------------------------------------------
// Compile-time interface satisfaction
// ---------------------------------------------------------------------------

var (
	_ Compensation = noCompensation{}
	_ Compensation = impossibleCompensation{}
	_ Compensation = (*ForMatchCompensation)(nil)
)
