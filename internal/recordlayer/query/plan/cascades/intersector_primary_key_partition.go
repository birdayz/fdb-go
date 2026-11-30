// Portions derived from FoundationDB Record Layer (AbstractDataAccessRule.java,
// WithPrimaryKeyDataAccessRule.java, ChooseK.java),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// forEachAccessCombination streams lexicographic size-element subsets of
// accesses. The callback's partition is a fresh slice and may be retained.
func forEachAccessCombination(
	accesses []Vectored[*SingleMatchedAccess],
	size int,
	visit func([]Vectored[*SingleMatchedAccess]),
) {
	if size <= 0 || size > len(accesses) {
		return
	}
	partition := make([]Vectored[*SingleMatchedAccess], size)
	var enumerate func(depth, start int)
	enumerate = func(depth, start int) {
		if depth == size {
			visit(append([]Vectored[*SingleMatchedAccess](nil), partition...))
			return
		}
		remaining := size - depth
		for i := start; i <= len(accesses)-remaining; i++ {
			partition[depth] = accesses[i]
			enumerate(depth+1, i+1)
		}
	}
	enumerate(0, 0)
}

func orderedPositionPair(a, b int) [2]int {
	if a > b {
		a, b = b, a
	}
	return [2]int{a, b}
}

func partitionContainsBadPair(
	partition []Vectored[*SingleMatchedAccess],
	badPairs map[[2]int]struct{},
) bool {
	for i := 0; i < len(partition)-1; i++ {
		for j := i + 1; j < len(partition); j++ {
			if _, bad := badPairs[orderedPositionPair(partition[i].Position, partition[j].Position)]; bad {
				return true
			}
		}
	}
	return false
}

type intersectionInfoKey string

func intersectionInfoKeyForPartition(
	partition []Vectored[*SingleMatchedAccess],
) intersectionInfoKey {
	bits := NewBitSet()
	for _, vectored := range partition {
		bits.Set(vectored.Position)
	}
	return intersectionInfoKey(bits.String())
}

func immediateSubpartitions(
	partition []Vectored[*SingleMatchedAccess],
) [][]Vectored[*SingleMatchedAccess] {
	if len(partition) <= 1 {
		return nil
	}
	result := make([][]Vectored[*SingleMatchedAccess], 0, len(partition))
	for omitted := range partition {
		subpartition := make([]Vectored[*SingleMatchedAccess], 0, len(partition)-1)
		subpartition = append(subpartition, partition[:omitted]...)
		subpartition = append(subpartition, partition[omitted+1:]...)
		result = append(result, subpartition)
	}
	return result
}

func initializeSingletonIntersectionInfos(
	memoizer Memoizer,
	accesses []Vectored[*SingleMatchedAccess],
	ctx PlanContext,
	realizations accessRealizations,
) map[intersectionInfoKey]*IntersectionInfo {
	infos := make(map[intersectionInfoKey]*IntersectionInfo, len(accesses))
	for _, vectored := range accesses {
		partition := []Vectored[*SingleMatchedAccess]{vectored}
		access := vectored.Value
		pkValues := commonPrimaryKeyValuesForPartition(partition, ctx)
		ordering := adjustedIntersectionOrdering(
			access,
			implicitFixedPrimaryKeyValues(partition, pkValues),
		)
		if ordering == nil {
			ordering = properties.EmptyOrdering()
		}

		compensation := access.GetCompensation()
		expr := realizations.single(ctx, memoizer, access)
		if expr == nil {
			infos[intersectionInfoKeyForPartition(partition)] = IntersectionInfoOfImpossibleAccess(ordering, compensation)
			continue
		}
		infos[intersectionInfoKeyForPartition(partition)] = IntersectionInfoOfSingleAccess(
			ordering,
			compensation,
			expr,
			maxCardinalityForRedundancy(expr),
		)
	}
	return infos
}

// maxCardinalityForRedundancy computes only proof-grade upper bounds. Unknown
// remains unknown; the heuristic EstimateCardinality is intentionally not
// consulted because an underestimate would make redundancy pruning unsound.
func maxCardinalityForRedundancy(
	expr expressions.RelationalExpression,
) int64 {
	if expr == nil {
		return CardinalityUnknown
	}
	if physical, ok := expr.(physicalPlanExpression); ok {
		plan := physical.GetRecordQueryPlan()
		if plan == nil {
			return CardinalityUnknown
		}
		maxCardinality := computeCardinalities(
			physical,
			plan,
		).GetMaxCardinality()
		if maxCardinality.IsUnknown() {
			return CardinalityUnknown
		}
		return maxCardinality.Value()
	}

	switch expr.(type) {
	case *expressions.LogicalFilterExpression,
		*expressions.LogicalTypeFilterExpression,
		*expressions.LogicalDistinctExpression,
		*expressions.LogicalUniqueExpression,
		*expressions.LogicalSortExpression:
		quantifiers := expr.GetQuantifiers()
		if len(quantifiers) != 1 {
			return CardinalityUnknown
		}
		return maxCardinalityForRedundancyQuantifier(quantifiers[0])

	case *expressions.SelectExpression:
		const maxInt64 = int64(^uint64(0) >> 1)
		result := int64(1)
		for _, quantifier := range expr.GetQuantifiers() {
			if quantifier.Kind() == expressions.QuantifierExistential {
				continue
			}
			child := maxCardinalityForRedundancyQuantifier(quantifier)
			if child == CardinalityUnknown {
				return CardinalityUnknown
			}
			if quantifier.IsNullOnEmpty() && child == 0 {
				child = 1
			}
			if result != 0 && child > maxInt64/result {
				return CardinalityUnknown
			}
			result *= child
		}
		return result
	}
	return CardinalityUnknown
}

func maxCardinalityForRedundancyQuantifier(
	quantifier expressions.Quantifier,
) int64 {
	ref := quantifier.GetRangesOver()
	if ref == nil {
		return CardinalityUnknown
	}
	member, single := onlyReferenceMember(ref)
	if !single {
		return CardinalityUnknown
	}
	return maxCardinalityForRedundancy(member)
}

func isPrimaryKeyPartitionRedundant(
	partition []Vectored[*SingleMatchedAccess],
	equalityBoundValues []values.Value,
	infos map[intersectionInfoKey]*IntersectionInfo,
) bool {
	var partitionUnmatched map[values.CorrelationIdentifier]struct{}
	for i, vectored := range partition {
		singleton := []Vectored[*SingleMatchedAccess]{vectored}
		info := infos[intersectionInfoKeyForPartition(singleton)]
		if info == nil {
			return false
		}
		maxCardinality := info.GetMaxCardinality()
		if maxCardinality != CardinalityUnknown && maxCardinality <= 1 {
			return true
		}
		unmatched, known := compensationUnmatchedIDs(info.GetCompensation())
		if !known {
			return false
		}
		if i == 0 {
			partitionUnmatched = cloneCorrelationSet(unmatched)
		} else {
			partitionUnmatched = intersectUnmatchedIDSets(
				partitionUnmatched,
				unmatched,
			)
		}
	}

	for _, subpartition := range immediateSubpartitions(partition) {
		info := infos[intersectionInfoKeyForPartition(subpartition)]
		if info == nil ||
			!orderingContainsEqualityValues(
				info.GetOrdering(),
				equalityBoundValues,
			) {
			continue
		}
		subpartitionUnmatched, known := compensationUnmatchedIDs(
			info.GetCompensation(),
		)
		// Java fails this proof open as soon as a qualifying
		// subpartition's compensation metadata is unknown.
		if !known {
			return false
		}
		if correlationSetsEqual(partitionUnmatched, subpartitionUnmatched) {
			return true
		}
	}
	return false
}

// orderingContainsEqualityValues asks whether a SUBPARTITION's ordering fixes
// every equality the FULL partition fixes — the redundancy proof that lets a
// partition be dropped in favour of a smaller one.
//
// It compares through intersectionValuesEqualIn (via containsIntersectionValue),
// which is the same comparator the `required` list was DEDUPED by when it was
// built. That agreement is the point: a list built under one notion of "same
// value" and probed under another can report a member missing that it holds, and
// here the two notions differ exactly where it matters. A bare structural
// comparison is domain-blind, so two legs whose row layouts collide on ordinals
// have their DIFFERENT columns declared equal, the subpartition looks like it
// fixes an equality it does not, and the partition is dropped — and at arity two
// it is also entered in badPairs, killing every superset. A lost intersection
// plan, from a proof that was never entitled to succeed.
func orderingContainsEqualityValues(
	ordering *properties.RichOrdering,
	required []values.Value,
) bool {
	if ordering == nil {
		return len(required) == 0
	}
	var provided []values.Value
	for value := range ordering.GetEqualityBoundValues() {
		provided = append(provided, value)
	}
	for _, requiredValue := range required {
		if !containsIntersectionValue(provided, requiredValue) {
			return false
		}
	}
	return true
}

func compensationUnmatchedIDs(
	compensation Compensation,
) (map[values.CorrelationIdentifier]struct{}, bool) {
	if compensation == nil {
		return nil, false
	}
	if !compensation.IsNeeded() {
		return map[values.CorrelationIdentifier]struct{}{}, true
	}
	forMatch, ok := compensation.(*ForMatchCompensation)
	if !ok || forMatch == nil || forMatch.GetGroupByMappings() == nil {
		return nil, false
	}
	result := make(map[values.CorrelationIdentifier]struct{})
	forMatch.GetGroupByMappings().UnmatchedAggregatesMap().Range(
		func(id values.CorrelationIdentifier, _ values.Value) bool {
			result[id] = struct{}{}
			return true
		},
	)
	return result, true
}

func cloneCorrelationSet(
	source map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	result := make(map[values.CorrelationIdentifier]struct{}, len(source))
	for id := range source {
		result[id] = struct{}{}
	}
	return result
}

func intersectUnmatchedIDSets(
	left, right map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	result := make(map[values.CorrelationIdentifier]struct{})
	for id := range left {
		if _, ok := right[id]; ok {
			result[id] = struct{}{}
		}
	}
	return result
}

func correlationSetsEqual(
	left, right map[values.CorrelationIdentifier]struct{},
) bool {
	if len(left) != len(right) {
		return false
	}
	for id := range left {
		if _, ok := right[id]; !ok {
			return false
		}
	}
	return true
}

func candidateCreatesDuplicates(candidate MatchCandidate) bool {
	duplicateCandidate, ok := candidate.(interface {
		CreatesDuplicates() bool
	})
	return ok && duplicateCandidate.CreatesDuplicates()
}

// compensateIntersection ports the compensation clause of Java's
// WithPrimaryKeyDataAccessRule.createIntersectionAndCompensation
// (WithPrimaryKeyDataAccessRule.java:135-139, 166, 191-194): the per-leg
// compensations fold via the intersection monoid; an impossible fold
// declines the combination outright (Java builds no expression for it — a
// leg residual that cannot be reapplied must never be silently dropped),
// and a needed fold wraps the intersection with the compensated residual
// predicates. Every leg's candidate-top alias rebases onto the realized
// base alias, exactly Java's matchedToRealizedTranslationMap (:233-242).
//
// Without this, `WHERE a=? AND b=? AND c=?` over idx(a), idx(b) planned to
// a bare Intersection(idx_a, idx_b) and the c residual VANISHED — wrong
// rows, confirmed live against FDB (see the pinned regression tests).
func compensateIntersection(
	memoizer Memoizer,
	accesses []*SingleMatchedAccess,
	intersectionExpr expressions.RelationalExpression,
) (expressions.RelationalExpression, bool) {
	comps := make([]Compensation, 0, len(accesses))
	for _, a := range accesses {
		comps = append(comps, a.GetCompensation())
	}
	comp := IntersectCompensations(comps)
	if comp.IsImpossible() {
		return nil, false
	}
	if !comp.IsNeeded() {
		return intersectionExpr, true
	}
	fmc, ok := comp.(*ForMatchCompensation)
	if !ok {
		// A needed compensation only the ForMatch form can reapply;
		// anything else cannot be realized here — decline like Java's
		// impossible arm rather than drop the residual.
		return nil, false
	}
	return fmc.ApplyAllNeeded(memoizer, intersectionExpr, func(realizedAlias values.CorrelationIdentifier) TranslationMap {
		b := NewTranslationMapBuilder()
		for _, a := range accesses {
			topAlias := a.GetCandidateTopAlias()
			if topAlias.IsZero() {
				continue
			}
			b.When(topAlias).Then(func(_ values.CorrelationIdentifier, leafValue values.LeafValue) values.Value {
				return leafValue.RebaseLeaf(realizedAlias)
			})
		}
		return b.Build()
	})
}
