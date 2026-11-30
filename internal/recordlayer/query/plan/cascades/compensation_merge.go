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
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// Intersect / Union
// ---------------------------------------------------------------------------

// Intersect combines this compensation with another by keeping only
// predicates that appear in both (common residuals for index
// intersections). Returns ImpossibleCompensation if the intersection
// is infeasible.
//
// Ports Java's Compensation.WithSelectCompensation.intersect.
func (c *ForMatchCompensation) Intersect(other *ForMatchCompensation) Compensation {
	// Phase 1: Handle edge cases.
	//
	// NoCompensation is the absorbing element for intersection: if one side
	// needs nothing, there is no residual common to both sides. Do not inherit
	// either ForMatch's aggregate impossible flag here. An intersection can
	// legitimately discard a leg-local impossible residual and retain a
	// possible residual shared by both legs; the algorithm below recomputes
	// impossibility from exactly what survives.
	if !c.IsNeeded() {
		return primaryKeyDistinctOnlyCompensation(other)
	}
	if !other.IsNeeded() {
		return primaryKeyDistinctOnlyCompensation(c)
	}
	requiresPrimaryKeyDistinct := c.requiresPrimaryKeyDistinct ||
		other.requiresPrimaryKeyDistinct

	// Phase 2: Intersect child compensations.
	intersectedChild := intersectChildCompensation(c.childCompensation, other.childCompensation)
	if intersectedChild.IsImpossible() || !intersectedChild.CanBeDeferred() {
		return intersectImpossibleChild(c, requiresPrimaryKeyDistinct)
	}

	// Phase 3: Merge GroupByMappings.
	newGroupByMappings, amendedMatchedAggMap := intersectGroupByMappings(c.groupByMappings, other.groupByMappings)
	unmatchedAggMap := c.groupByMappings.UnmatchedAggregatesMap()

	// Phase 4: Result compensation.
	newResultFn, isImpossible, ok := intersectResultCompensation(
		c.resultCompensationFn,
		other.resultCompensationFn,
		unmatchedAggMap,
		amendedMatchedAggMap,
	)
	if !ok {
		return ImpossibleCompensation
	}

	// Phase 5: Predicate map intersection — keep only predicates in BOTH maps.
	combinedPredMap, combinedKeys, predImpossible := intersectPredicateCompensationMaps(
		c.predicateCompensationMap,
		other.predicateCompensationMap,
		unmatchedAggMap,
		amendedMatchedAggMap,
	)
	isImpossible = isImpossible || predImpossible

	// Phase 6: Early returns.
	if !compensationIsPreFinalNeeded(intersectedChild) &&
		!newResultFn.IsNeeded() &&
		combinedPredMap.IsEmpty() &&
		!requiresPrimaryKeyDistinct {
		return NoCompensation
	}
	if !newResultFn.IsNeeded() &&
		combinedPredMap.IsEmpty() &&
		!requiresPrimaryKeyDistinct {
		return intersectedChild
	}

	// Phase 7: Quantifier intersection.
	// matchedQuantifiers = union of both sides, INSERTION-ORDERED (Java
	// LinkedIdentitySet): ranging a map here leaked iteration order into
	// the compensation's quantifier list — downstream expression trees, and
	// with them plan identity, varied run to run.
	intersectedMatched := unionQuantifiersOrdered(c.matchedQuantifiers, other.matchedQuantifiers)

	// unmatchedQuantifiers = intersection of both sides.
	intersectedUnmatched, unmatchedAliases := intersectUnmatchedQuantifiers(c.unmatchedQuantifiers, other.unmatchedQuantifiers)

	// Check if any combined predicate references an unmatched quantifier.
	if !isImpossible && predicatesReferenceUnmatched(combinedKeys, unmatchedAliases) {
		isImpossible = true
	}

	// Phase 8: Build derived compensation. Both legs must carry the same alias
	// responsibility. Merging different sets manufactures a responsibility
	// neither leg proved and can make an invalid intersection look possible
	// merely because the union also matches the unioned quantifier set.
	if !aliasSetsEqual(c.compensatedAliases, other.compensatedAliases) {
		return ImpossibleCompensation
	}
	compensatedAliases := make(map[values.CorrelationIdentifier]struct{}, len(c.compensatedAliases))
	for k, v := range c.compensatedAliases {
		compensatedAliases[k] = v
	}
	return DerivedCompensationWithPrimaryKeyDistinct(
		intersectedChild,
		isImpossible,
		combinedPredMap,
		intersectedMatched,
		intersectedUnmatched,
		compensatedAliases,
		newResultFn,
		newGroupByMappings,
		requiresPrimaryKeyDistinct,
	)
}

func intersectImpossibleChild(c *ForMatchCompensation, requiresPrimaryKeyDistinct bool) Compensation {
	if !requiresPrimaryKeyDistinct {
		return ImpossibleCompensation
	}
	// Returning the bare ImpossibleCompensation singleton here would discard
	// the requiresPrimaryKeyDistinct just computed, and that loss is not
	// recoverable: intersectTwo treats the singleton as the intersection
	// IDENTITY (impossible ∩ X = X, matching Java's reduce from
	// impossibleCompensation), so it is ABSORBED by the fold rather than
	// poisoning it, taking the obligation with it.
	//
	// The two are different KINDS of need, which is why one may be dropped
	// here and the other may not. A filtering residual is satisfiable by any
	// single leg — that is what licenses the identity — whereas a
	// primary-key-distinct obligation is a CARDINALITY correction that no
	// other leg supplies, and intersecting two streams does not deduplicate
	// them. IsNeededForFiltering already draws exactly this line: it excludes
	// requiresPrimaryKeyDistinct while IsNeeded includes it.
	//
	// So the filtering half is reported impossible, as before, and the
	// obligation rides along on a compensation that carries nothing else.
	// Phase 1 above deliberately does not inherit either side's aggregate
	// impossible flag and recomputes it from what survives, so this value
	// composes with a further leg without wrongly poisoning it.
	return NewForMatchCompensationWithPrimaryKeyDistinct(
		true,
		NoCompensation,
		EmptyPredicateCompensationMap(),
		c.matchedQuantifiers,
		nil,
		c.compensatedAliases,
		NoResultCompensation(),
		EmptyGroupByMappings(),
		true,
	)
}

func intersectChildCompensation(a, b Compensation) Compensation {
	// Java: childCompensation.intersect(other.getChildCompensation())
	// Uses interface dispatch. In Go, ForMatchCompensation.Intersect
	// handles the impossible check; for non-ForMatch types, use
	// intersectTwo which handles the monoid identities.
	if childFM, ok := a.(*ForMatchCompensation); ok {
		if otherChildFM, ok2 := b.(*ForMatchCompensation); ok2 {
			return childFM.Intersect(otherChildFM)
		}
	}
	return intersectTwo(a, b)
}

func intersectGroupByMappings(a, b *GroupByMappings) (*GroupByMappings, map[values.Value]values.Value) {
	// Matched groupings: union of both sides.
	newMatchedGroupings := a.MatchedGroupingsMap().Copy()
	b.MatchedGroupingsMap().Range(func(k, v values.Value) bool {
		if _, ok := newMatchedGroupings.Get(k); !ok {
			newMatchedGroupings.Put(k, v)
		}
		return true
	})

	// Matched aggregates: union of both sides.
	newMatchedAggregates := a.MatchedAggregatesMap().Copy()
	b.MatchedAggregatesMap().Range(func(k, v values.Value) bool {
		if _, ok := newMatchedAggregates.Get(k); !ok {
			newMatchedAggregates.Put(k, v)
		}
		return true
	})

	// Unmatched aggregates: filter out those that are now matched.
	newUnmatchedAggregates := NewCorrValueBiMap()
	unmatchedAggMap := a.UnmatchedAggregatesMap()
	unmatchedAggMap.Range(func(k values.CorrelationIdentifier, v values.Value) bool {
		if _, matched := newMatchedAggregates.Get(v); !matched {
			newUnmatchedAggregates.Put(k, v)
		}
		return true
	})
	b.UnmatchedAggregatesMap().Range(func(k values.CorrelationIdentifier, v values.Value) bool {
		if _, matched := newMatchedAggregates.Get(v); !matched {
			if _, alreadyIn := unmatchedAggMap.GetInverse(v); !alreadyIn {
				newUnmatchedAggregates.Put(k, v)
			}
		}
		return true
	})

	// Build the amended matched-aggregates map for Amend calls.
	amendedMatchedAggMap := make(map[values.Value]values.Value)
	newMatchedAggregates.Range(func(k, v values.Value) bool {
		amendedMatchedAggMap[k] = v
		return true
	})

	return NewGroupByMappings(newMatchedGroupings, newMatchedAggregates, newUnmatchedAggregates), amendedMatchedAggMap
}

func intersectResultCompensation(
	rcf, otherRcf *ResultCompensationFunction,
	unmatchedAggMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggMap map[values.Value]values.Value,
) (*ResultCompensationFunction, bool, bool) {
	if !rcf.IsNeeded() && !otherRcf.IsNeeded() {
		return NoResultCompensation(), false, true
	}
	if !rcf.IsNeeded() || !otherRcf.IsNeeded() {
		// Java: Verify.verify(both needed). Invariant violation —
		// return impossible instead of panicking.
		return nil, false, false
	}
	newResultFn := rcf.Amend(unmatchedAggMap, amendedMatchedAggMap)
	return newResultFn, newResultFn.IsImpossible(), true
}

func intersectPredicateCompensationMaps(
	predMap, otherPredMap *PredicateCompensationMap,
	unmatchedAggMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggMap map[values.Value]values.Value,
) (*PredicateCompensationMap, []predicates.QueryPredicate, bool) {
	var combinedKeys []predicates.QueryPredicate
	var combinedVals []PredicateCompensationFunc
	isImpossible := false
	predKeys, predVals := predMap.Entries()
	for i, key := range predKeys {
		if otherPredMap.Get(key) != nil {
			newFn := predVals[i].Amend(unmatchedAggMap, amendedMatchedAggMap)
			combinedKeys = append(combinedKeys, key)
			combinedVals = append(combinedVals, newFn)
			isImpossible = isImpossible || newFn.IsImpossible()
		}
	}
	return NewPredicateCompensationMap(combinedKeys, combinedVals), combinedKeys, isImpossible
}

func intersectUnmatchedQuantifiers(
	a, b []expressions.Quantifier,
) ([]expressions.Quantifier, map[values.CorrelationIdentifier]struct{}) {
	otherUnmatchedSet := make(map[values.CorrelationIdentifier]struct{}, len(b))
	for _, q := range b {
		otherUnmatchedSet[q.GetAlias()] = struct{}{}
	}
	var intersectedUnmatched []expressions.Quantifier
	unmatchedAliases := make(map[values.CorrelationIdentifier]struct{})
	for _, q := range a {
		if _, ok := otherUnmatchedSet[q.GetAlias()]; ok {
			intersectedUnmatched = append(intersectedUnmatched, q)
			unmatchedAliases[q.GetAlias()] = struct{}{}
		}
	}
	return intersectedUnmatched, unmatchedAliases
}

func predicatesReferenceUnmatched(
	keys []predicates.QueryPredicate,
	unmatchedAliases map[values.CorrelationIdentifier]struct{},
) bool {
	for _, key := range keys {
		correlated := predicates.GetCorrelatedToOfPredicate(key)
		for alias := range correlated {
			if _, unmatched := unmatchedAliases[alias]; unmatched {
				return true
			}
		}
	}
	return false
}

// Union combines this compensation with another by merging predicate
// maps from both sides. Used when multiple partial matches combine
// their compensations (e.g. union of data access matches).
//
// Ports Java's Compensation.WithSelectCompensation.union.
func (c *ForMatchCompensation) Union(other *ForMatchCompensation) Compensation {
	if c.IsImpossible() || other.IsImpossible() {
		return ImpossibleCompensation
	}
	if !c.IsNeeded() && !other.IsNeeded() {
		return NoCompensation
	}
	if !c.IsNeeded() {
		return other
	}
	if !other.IsNeeded() {
		return c
	}
	requiresPrimaryKeyDistinct := c.requiresPrimaryKeyDistinct ||
		other.requiresPrimaryKeyDistinct

	// Check: union of matched quantifiers must have at most one ForEach.
	// Insertion-ordered union (Java LinkedIdentitySet) — see the
	// intersection path for why map iteration order must not leak here.
	unionedMatched := unionQuantifiersOrdered(c.matchedQuantifiers, other.matchedQuantifiers)
	forEachCount := 0
	for _, q := range unionedMatched {
		if q.Kind() == expressions.QuantifierForEach {
			forEachCount++
		}
	}
	if forEachCount > 1 {
		return ImpossibleCompensation
	}

	// If either side has unmatched ForEach quantifiers, union is impossible.
	if len(c.GetUnmatchedForEachQuantifiers()) > 0 || len(other.GetUnmatchedForEachQuantifiers()) > 0 {
		return ImpossibleCompensation
	}

	// Union child compensations.
	var unionedChild Compensation
	if childFM, ok := c.childCompensation.(*ForMatchCompensation); ok {
		if otherChildFM, ok2 := other.childCompensation.(*ForMatchCompensation); ok2 {
			unionedChild = childFM.Union(otherChildFM)
		} else {
			unionedChild = unionTwo(c.childCompensation, other.childCompensation)
		}
	} else {
		unionedChild = unionTwo(c.childCompensation, other.childCompensation)
	}
	if unionedChild.IsImpossible() || !unionedChild.CanBeDeferred() {
		return ImpossibleCompensation
	}

	// Result compensation: both legs must share the result shape, so Java
	// (Compensation.java:617-624) ASSERTS both sides are needed (Verify.verify)
	// before picking one. Go previously picked c's rcf UNCONDITIONALLY — even
	// when only other's was needed — yielding the wrong output shape.
	newResultFn, ok := unionResultCompensation(c.resultCompensationFn, other.resultCompensationFn)
	if !ok {
		return ImpossibleCompensation
	}

	// Predicate map union: merge both sides. Java throws on duplicates;
	// Go uses identity (pointer) comparison so duplicates shouldn't happen
	// unless the same predicate pointer appears in both maps.
	var combinedKeys []predicates.QueryPredicate
	var combinedVals []PredicateCompensationFunc

	predKeys, predVals := c.predicateCompensationMap.Entries()
	combinedKeys = append(combinedKeys, predKeys...)
	combinedVals = append(combinedVals, predVals...)

	otherKeys, otherVals := other.predicateCompensationMap.Entries()
	existingSet := make(map[predicates.QueryPredicate]struct{})
	for _, k := range predKeys {
		existingSet[k] = struct{}{}
	}
	for i, k := range otherKeys {
		if _, dup := existingSet[k]; dup {
			return ImpossibleCompensation
		}
		combinedKeys = append(combinedKeys, k)
		combinedVals = append(combinedVals, otherVals[i])
	}
	combinedPredMap := NewPredicateCompensationMap(combinedKeys, combinedVals)

	// Early returns.
	if !compensationIsPreFinalNeeded(unionedChild) &&
		!newResultFn.IsNeeded() &&
		combinedPredMap.IsEmpty() &&
		!requiresPrimaryKeyDistinct {
		return NoCompensation
	}
	if !newResultFn.IsNeeded() &&
		combinedPredMap.IsEmpty() &&
		!requiresPrimaryKeyDistinct {
		return unionedChild
	}

	mergedAliases := unionAliasSets(c.compensatedAliases, other.compensatedAliases)

	return DerivedCompensationWithPrimaryKeyDistinct(
		unionedChild,
		false,
		combinedPredMap,
		unionedMatched,
		nil, // unmatched is empty in union
		mergedAliases,
		newResultFn,
		EmptyGroupByMappings(),
		requiresPrimaryKeyDistinct,
	)
}
