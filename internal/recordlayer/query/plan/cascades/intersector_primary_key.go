// Portions derived from FoundationDB Record Layer (AbstractDataAccessRule.java,
// WithPrimaryKeyDataAccessRule.java, ChooseK.java),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"google.golang.org/protobuf/proto"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// WithPrimaryKeyIntersector returns an IntersectorFunc that creates physical
// intersection plans from compatible partial-match subsets. Every subset must
// share a structural primary key and a rich directional ordering whose
// comparison key contains every non-fixed primary-key component.
//
// It creates RecordQueryIntersectionPlan directly (physical, not logical).
// This avoids the task cascade that would occur if a logical intersection were
// inserted and then explored — fresh child References trigger re-exploration
// loops.
func WithPrimaryKeyIntersector(memoizer Memoizer, ctx PlanContext) IntersectorFunc {
	return func(accesses []Vectored[*SingleMatchedAccess], requestedOrderings []*properties.RequestedOrdering) *IntersectionResult {
		return withPrimaryKeyIntersector(memoizer, ctx)(accesses, requestedOrderings, make(accessRealizations))
	}
}

type realizingIntersectorFunc func(
	accesses []Vectored[*SingleMatchedAccess],
	requestedOrderings []*properties.RequestedOrdering,
	realizations accessRealizations,
) *IntersectionResult

// Planner consumption shares its private batch across standalone and intersected accesses.
func withPrimaryKeyIntersector(memoizer Memoizer, ctx PlanContext) realizingIntersectorFunc {
	return func(
		accesses []Vectored[*SingleMatchedAccess],
		requestedOrderings []*properties.RequestedOrdering,
		realizations accessRealizations,
	) *IntersectionResult {
		if len(accesses) < 2 {
			return NoViableIntersection()
		}
		requestedOrderings = normalizeIntersectionRequestedOrderings(requestedOrderings)
		if realizations == nil {
			realizations = make(accessRealizations)
		}
		intersectionInfos := initializeSingletonIntersectionInfos(memoizer, accesses, ctx, realizations)
		var intersectionInfoOrder []intersectionInfoKey

		// Java's AbstractDataAccessRule enumerates ChooseK(accesses, k) for
		// every k from 2 through the candidate count. Record the structurally
		// incompatible binary pairs as a sieve: every larger partition that
		// contains one can be rejected without rebuilding its scans. Do NOT
		// put compensation failures in the sieve — compensation intersection
		// is a separate semantic question, and a larger partition must still
		// get its own fold.
		badPairs := make(map[[2]int]struct{})
		for size := 2; size <= len(accesses); size++ {
			hasViablePartition := false
			forEachAccessCombination(accesses, size, func(partition []Vectored[*SingleMatchedAccess]) {
				if partitionContainsBadPair(partition, badPairs) {
					return
				}

				built := createPrimaryKeyIntersection(memoizer, partition, requestedOrderings, ctx, realizations)
				if !built.structurallyCompatible {
					if size == 2 {
						badPairs[orderedPositionPair(partition[0].Position, partition[1].Position)] = struct{}{}
					}
					return
				}
				if isPrimaryKeyPartitionRedundant(
					partition,
					built.equalityBoundValues,
					intersectionInfos,
				) {
					// Java treats a redundant binary partition exactly like
					// one without a common ordering for sieve purposes: every
					// superset containing that useless pair is useless too.
					if size == 2 {
						badPairs[orderedPositionPair(partition[0].Position, partition[1].Position)] = struct{}{}
					}
					return
				}
				// A common ordering is viable even when compensation is
				// impossible and therefore yields zero expressions. Java
				// stores that proof metadata and keeps the k-level alive.
				hasViablePartition = true

				key := intersectionInfoKeyForPartition(partition)
				intersectionInfos[key] = IntersectionInfoOfIntersection(
					built.commonOrdering,
					built.compensation,
					built.expressions,
				)
				intersectionInfoOrder = append(intersectionInfoOrder, key)

				// A useful larger partition supersedes its immediate
				// subpartitions only after the Java redundancy proof above
				// says the extra access adds filtering. An impossible
				// compensation produces no replacement expression and must
				// never evict a usable smaller plan.
				if len(built.expressions) > 0 {
					evictSubpartitionExpressions(partition, intersectionInfos)
				}
			})
			if !hasViablePartition {
				// Java's early-out: if no size-k partition can share the
				// useful comparison contract, no size-(k+1) partition can
				// either.
				break
			}
		}

		return collectIntersectionResult(intersectionInfoOrder, intersectionInfos)
	}
}

func normalizeIntersectionRequestedOrderings(
	requestedOrderings []*properties.RequestedOrdering,
) []*properties.RequestedOrdering {
	if len(requestedOrderings) == 0 {
		return []*properties.RequestedOrdering{properties.PreserveOrdering()}
	}
	nonNil := requestedOrderings[:0:0]
	for _, requested := range requestedOrderings {
		if requested != nil {
			nonNil = append(nonNil, requested)
		}
	}
	if len(nonNil) == 0 {
		return []*properties.RequestedOrdering{properties.PreserveOrdering()}
	}
	return nonNil
}

func evictSubpartitionExpressions(
	partition []Vectored[*SingleMatchedAccess],
	intersectionInfos map[intersectionInfoKey]*IntersectionInfo,
) {
	for _, subpartition := range immediateSubpartitions(partition) {
		subpartitionKey := intersectionInfoKeyForPartition(subpartition)
		if subInfo := intersectionInfos[subpartitionKey]; subInfo != nil {
			subInfo.EvictExpressions()
		}
	}
}

func collectIntersectionResult(
	intersectionInfoOrder []intersectionInfoKey,
	intersectionInfos map[intersectionInfoKey]*IntersectionInfo,
) *IntersectionResult {
	var resultExprs []expressions.RelationalExpression
	var resultOrdering *properties.RichOrdering
	resultCompensation := Compensation(NoCompensation)
	for _, key := range intersectionInfoOrder {
		info := intersectionInfos[key]
		if info == nil || len(info.GetExpressions()) == 0 {
			continue
		}
		if resultOrdering == nil {
			resultOrdering = info.GetOrdering()
			resultCompensation = info.GetCompensation()
		}
		resultExprs = append(resultExprs, info.GetExpressions()...)
	}
	if len(resultExprs) == 0 {
		return NoViableIntersection()
	}
	return NewIntersectionResult(resultOrdering, resultCompensation, resultExprs)
}

type mergedPartitionOrderings struct {
	commonOrdering               *properties.RichOrdering
	equalityBoundValues          []values.Value
	legOrderings                 []*properties.RichOrdering
	admittedComparisonKeySources map[values.QuantifiedObjectValue]struct{}
	canonicalComparisonKeySource values.QuantifiedObjectValue
	ok                           bool
}

// createPrimaryKeyIntersection builds one arbitrary-arity partition. A
// structurally-compatible result has distinct candidate names, a common
// structural primary key, realizable scans, and at least one rich common
// comparison ordering that includes every non-fixed primary-key component and
// bakes against every child layout. It may still carry no expression when the
// compensation fold cannot be realized; callers must not turn that semantic
// miss into an ordering-sieve failure.
func createPrimaryKeyIntersection(
	memoizer Memoizer,
	partition []Vectored[*SingleMatchedAccess],
	requestedOrderings []*properties.RequestedOrdering,
	ctx PlanContext,
	realizations accessRealizations,
) primaryKeyIntersectionBuild {
	accesses, scans, ok := collectPartitionScans(ctx, partition, realizations)
	if !ok {
		return primaryKeyIntersectionBuild{}
	}

	pkValues := commonPrimaryKeyValuesForPartition(partition, ctx)
	if len(pkValues) == 0 {
		return primaryKeyIntersectionBuild{}
	}
	comparisonKeyLayout := intersectionKeyLayout(partition)
	if comparisonKeyLayout == nil {
		return primaryKeyIntersectionBuild{}
	}
	implicitFixedValues := implicitFixedPrimaryKeyValues(partition, pkValues)

	merged := mergePartitionOrderings(accesses, implicitFixedValues, comparisonKeyLayout)
	if !merged.ok {
		return primaryKeyIntersectionBuild{}
	}
	mustCompare := primaryKeyComponentsToCompare(pkValues, merged.legOrderings)
	offeredComponents := mergedOrderingKeysFor(merged.commonOrdering, mustCompare)

	compensations := make([]Compensation, 0, len(accesses))
	for _, access := range accesses {
		compensations = append(compensations, access.GetCompensation())
	}
	intersectionCompensation := IntersectCompensations(compensations)

	alternatives := collectIntersectionAlternatives(
		requestedOrderings,
		accesses[0].GetTopToTopTranslationMap(),
		merged,
		offeredComponents,
		mustCompare,
		scans,
		comparisonKeyLayout,
	)
	if len(alternatives) == 0 {
		return primaryKeyIntersectionBuild{}
	}

	childQs, ok := buildPartitionChildQuantifiers(ctx, accesses, realizations)
	if !ok {
		return primaryKeyIntersectionBuild{}
	}

	built := primaryKeyIntersectionBuild{
		commonOrdering:         merged.commonOrdering,
		compensation:           intersectionCompensation,
		equalityBoundValues:    merged.equalityBoundValues,
		structurallyCompatible: true,
	}
	for _, alternative := range alternatives {
		intersectionPlan, planErr := plans.NewRecordQueryIntersectionPlanFromQuantifiersWithOrderingAndSource(
			childQs,
			alternative.parts,
			alternative.reverse,
			alternative.source,
		)
		if planErr != nil || intersectionPlan == nil {
			continue
		}
		expr, viable := compensateIntersection(memoizer, accesses, intersectionPlan)
		if viable {
			built.expressions = append(built.expressions, expr)
		}
	}
	return built
}

func collectPartitionScans(
	ctx PlanContext,
	partition []Vectored[*SingleMatchedAccess],
	realizations accessRealizations,
) ([]*SingleMatchedAccess, []plans.RecordQueryPlan, bool) {
	accesses := make([]*SingleMatchedAccess, 0, len(partition))
	scans := make([]plans.RecordQueryPlan, 0, len(partition))
	seenCandidates := make(map[string]struct{}, len(partition))
	for _, vectored := range partition {
		access := vectored.Value
		name := access.GetPartialMatch().GetMatchCandidate().CandidateName()
		if _, duplicate := seenCandidates[name]; duplicate {
			return nil, nil, false
		}
		seenCandidates[name] = struct{}{}

		scan := realizations.realize(ctx, access).scan
		if scan == nil {
			return nil, nil, false
		}
		accesses = append(accesses, access)
		scans = append(scans, scan)
	}
	return accesses, scans, true
}

func mergePartitionOrderings(
	accesses []*SingleMatchedAccess,
	implicitFixedValues []values.Value,
	comparisonKeyLayout *values.RecordType,
) mergedPartitionOrderings {
	var commonOrdering *properties.RichOrdering
	var equalityBoundValues []values.Value
	legOrderings := make([]*properties.RichOrdering, 0, len(accesses))
	admittedSources := make(map[values.QuantifiedObjectValue]struct{})
	var canonicalSource values.QuantifiedObjectValue
	for _, access := range accesses {
		ordering := adjustedIntersectionOrdering(access, implicitFixedValues)
		if ordering == nil {
			return mergedPartitionOrderings{}
		}
		legOrderings = append(legOrderings, ordering)
		orderingSources := intersectionOrderingSources(ordering, comparisonKeyLayout)
		if len(orderingSources) == 0 {
			return mergedPartitionOrderings{}
		}
		for _, source := range orderingSources {
			admittedSources[source] = struct{}{}
			if canonicalSource == nil {
				canonicalSource = source
			}
		}
		if commonOrdering == nil {
			commonOrdering = ordering
		} else {
			commonOrdering = properties.MergeOrderingsForIntersection(commonOrdering, ordering)
		}
		for value := range ordering.GetEqualityBoundValues() {
			if !containsIntersectionValue(equalityBoundValues, value) {
				equalityBoundValues = append(equalityBoundValues, value)
			}
		}
	}
	if commonOrdering == nil {
		return mergedPartitionOrderings{}
	}
	return mergedPartitionOrderings{
		commonOrdering:               commonOrdering,
		equalityBoundValues:          equalityBoundValues,
		legOrderings:                 legOrderings,
		admittedComparisonKeySources: admittedSources,
		canonicalComparisonKeySource: canonicalSource,
		ok:                           true,
	}
}

func collectIntersectionAlternatives(
	requestedOrderings []*properties.RequestedOrdering,
	topToTopTranslation TranslationMap,
	merged mergedPartitionOrderings,
	offeredComponents []values.Value,
	mustCompare []values.Value,
	scans []plans.RecordQueryPlan,
	comparisonKeyLayout *values.RecordType,
) []primaryKeyComparisonAlternative {
	var alternatives []primaryKeyComparisonAlternative
	for _, requested := range requestedOrderings {
		requested = translateIntersectionRequestedOrdering(requested, topToTopTranslation)
		if requested == nil {
			continue
		}
		enumerated := merged.commonOrdering.EnumerateSatisfyingIntersectionComparisonKeyValues(
			requested, offeredComponents,
		)
		for _, comparisonValues := range enumerated {
			// An empty physical merge key cannot establish cursor progress.
			// Java can represent more Value shapes than Go's executor today;
			// declining here is the bounded, safe optimization miss.
			if len(comparisonValues) == 0 ||
				!comparisonKeyIdentifiesRecordInEveryLeg(comparisonValues, mustCompare) {
				continue
			}

			parts := merged.commonOrdering.DirectionalOrderingParts(
				comparisonValues,
				requested,
				properties.ProvidedSortOrderFixed,
			)
			parts = widenedPartsTakeTheMergeDirection(parts, merged.commonOrdering)
			reverse := ResolveComparisonDirection(parts)
			parts = AdjustFixedBindings(parts, reverse)
			if !everyLegDeliversComparisonKey(merged.legOrderings, parts) {
				continue
			}
			if _, ok := properties.NaturalComparisonKeyValues(parts, reverse); !ok {
				continue
			}
			if !plainFieldComparisonParts(parts) {
				continue
			}

			bakedParts := bakeIntersectionOrderingParts(parts, scans)
			if bakedParts == nil {
				continue
			}
			bakedParts, comparisonSource, sourceOK := canonicalizeIntersectionOrderingParts(
				bakedParts,
				comparisonKeyLayout,
				merged.canonicalComparisonKeySource,
				merged.admittedComparisonKeySources,
			)
			if !sourceOK || containsComparisonAlternative(alternatives, bakedParts, reverse) {
				continue
			}
			alternatives = append(alternatives, primaryKeyComparisonAlternative{
				parts:   bakedParts,
				source:  comparisonSource,
				reverse: reverse,
			})
		}
	}
	return alternatives
}

func buildPartitionChildQuantifiers(
	ctx PlanContext,
	accesses []*SingleMatchedAccess,
	realizations accessRealizations,
) ([]expressions.Quantifier, bool) {
	childQs := make([]expressions.Quantifier, 0, len(accesses))
	for _, access := range accesses {
		expr := realizations.distinctPlan(ctx, access)
		if expr == nil {
			return nil, false
		}
		childQs = append(childQs, expressions.NewPhysicalQuantifier(
			expressions.FinalOfAtStage(expr, expressions.StageCanonical),
		))
	}
	return childQs, true
}

func createScanForAccess(ctx PlanContext, access *SingleMatchedAccess) plans.RecordQueryPlan {
	pm := access.GetPartialMatch()
	candidate := pm.GetMatchCandidate()
	matchInfo := pm.GetMatchInfo()
	regularInfo := matchInfo.GetRegularMatchInfo()
	bindings := regularInfo.GetParameterBindingMap()
	if !candidateBindingRangesEligible(candidate, bindings) {
		return nil
	}
	prefix := candidate.ComputeBoundParameterPrefixMap(bindings)
	scan := candidate.ToScanPlan(ctx, prefix, access.IsReverseScanOrder())
	vc, isValue := candidate.(*ValueIndexScanMatchCandidate)
	if !isValue || vc.predicateProto == nil {
		return scan
	}
	// A root match has discharged every filtering candidate predicate through
	// select subsumption. A leaf match cannot prove sparse-index completeness.
	pmi, ok := pm.(*PartialMatchImpl)
	if !ok || vc.GetTraversal() == nil || pmi.GetCandidateRef() != vc.GetTraversal().GetRootReference() {
		return nil
	}
	encoded, err := (proto.MarshalOptions{Deterministic: true}).Marshal(vc.predicateProto)
	if err != nil {
		return nil
	}
	if bare, ok := scan.(*plans.RecordQueryIndexPlan); ok {
		return bare.WithMatchedIndexPredicate(encoded)
	}
	fetch, ok := scan.(*plans.RecordQueryFetchFromPartialRecordPlan)
	if !ok {
		return nil
	}
	index, ok := plans.IndexPlanOf(fetch.GetInner())
	if !ok {
		return nil
	}
	proved := index.WithMatchedIndexPredicate(encoded)
	if covering, ok := fetch.GetInner().(*plans.RecordQueryCoveringIndexPlan); ok {
		return fetch.WithInner(covering.WithIndexPlan(proved))
	}
	return fetch.WithInner(proved)
}
