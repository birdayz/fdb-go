// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, MatchIntermediateRule.java,
// MatchCandidate.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// intermediateMatchInfoInputs is the node-local metadata to merge with one
// selected Cartesian product of child PartialMatches.
type intermediateMatchInfoInputs struct {
	parameterBindingMap        map[values.CorrelationIdentifier]*predicates.ComparisonRange
	predicateMap               *PredicateMultiMap
	maxMatchMap                *MaxMatchMap
	additionalGroupByMappings  *GroupByMappings
	rollUpToGroupingValues     []values.Value
	additionalPlanConstraint   *QueryPlanConstraint
	requiresPrimaryKeyDistinct bool
}

// intermediateMatchInfoBuilder computes one node-local metadata alternative
// after the shared search budget has admitted it. Returning false rejects that
// alternative without suppressing later alternatives or child products.
type intermediateMatchInfoBuilder func() (intermediateMatchInfoInputs, bool)

// intermediateMatchInfoFactory validates one complete child product and
// streams every node-local metadata alternative it produces through yield.
// The factory must stop and return false when yield returns false; returning
// true means its alternatives were exhausted normally. It must not eagerly
// materialize a cross-product before yielding: the builder handed to yield is
// invoked only after the shared budget charges that alternative.
type intermediateMatchInfoFactory func(
	bindingAliasMap *AliasMap,
	children []quantifierPartialMatch,
	yield func(intermediateMatchInfoBuilder) bool,
) bool

// tryIntermediateMapping expands every compatible child-PartialMatch branch
// for one complete alias skeleton. It returns true if the skeleton produced a
// semantically valid parent match, including an exact match already stored by
// an earlier rule firing.
func tryIntermediateMapping(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	candidateExpr expressions.RelationalExpression,
	queryQs, candidateQs []expressions.Quantifier,
	mapping []quantifierMapping,
	budget *matchIntermediateSearchBudget,
) bool {
	topAliasBuilder := NewAliasMapBuilder()
	for _, pair := range mapping {
		queryQ := queryQs[pair.queryIndex]
		candidateQ := candidateQs[pair.candidateIndex]

		// Strict edge equality belongs to this exact structural consumer, not
		// the generic enumerator: Select subsumption can later authorize a
		// query Existential→candidate ForEach pair under additional gates.
		if !quantifierEdgesCompatible(queryQ, candidateQ) {
			return false
		}
		if !topAliasBuilder.PutChecked(
			queryQ.GetAlias(),
			candidateQ.GetAlias(),
		) {
			return false
		}
	}
	topAliasMap := topAliasBuilder.Build()

	return expandIntermediateChildPartialMatches(
		call,
		queryExpr,
		candidate,
		candidateRef,
		queryQs,
		candidateQs,
		mapping,
		topAliasMap,
		budget,
		func(
			composed *AliasMap,
			_ []quantifierPartialMatch,
			yield func(intermediateMatchInfoBuilder) bool,
		) bool {
			return yield(func() (intermediateMatchInfoInputs, bool) {
				nodeAliasMap := expressions.EmptyAliasMap()
				for _, source := range composed.Sources() {
					var ok bool
					nodeAliasMap, ok = nodeAliasMap.With(
						source,
						composed.GetTarget(source),
					)
					if !ok {
						return intermediateMatchInfoInputs{}, false
					}
				}
				if !queryExpr.EqualsWithoutChildren(
					candidateExpr,
					nodeAliasMap,
				) {
					return intermediateMatchInfoInputs{}, false
				}

				return intermediateMatchInfoInputs{
					maxMatchMap: buildMatchMaxMatchMap(
						queryExpr.GetResultValue(),
						candidateExpr.GetResultValue(),
						composed,
					),
					additionalGroupByMappings: EmptyGroupByMappings(),
				}, true
			})
		},
	)
}

// expandIntermediateChildPartialMatches expands the child PartialMatch
// Cartesian product for a quantifier mapping, merges each accepted product's
// metadata, and records every semantically distinct parent PartialMatch.
//
// Pair semantics remain the caller's responsibility. This helper enforces only
// the mechanics shared by exact structural and Select-subsumption consumers:
// canonical candidate-reference identity, checked alias-map composition,
// single use of each child PartialMatch per product, branch-local rejection,
// bounded-work charging, checked RegularMatchInfo merge, and semantic result
// deduplication.
func expandIntermediateChildPartialMatches(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	queryQs, candidateQs []expressions.Quantifier,
	mapping []quantifierMapping,
	initialAliasMap *AliasMap,
	budget *matchIntermediateSearchBudget,
	matchInfoFactory intermediateMatchInfoFactory,
) bool {
	selected := make([]quantifierPartialMatch, len(mapping))
	usedChildren := make(map[*PartialMatchImpl]struct{}, len(mapping))
	matched := false
	var expand func(int, *AliasMap) bool
	expand = func(depth int, composed *AliasMap) bool {
		if budget.shouldStop() {
			return false
		}
		if depth == len(mapping) {
			return admitIntermediateChildProduct(
				call,
				queryExpr,
				candidate,
				candidateRef,
				composed,
				selected,
				budget,
				matchInfoFactory,
				&matched,
			)
		}

		pair := mapping[depth]
		queryQ := queryQs[pair.queryIndex]
		candidateQ := candidateQs[pair.candidateIndex]
		return forEachPartialMatchForCandidate(
			queryQ.GetRangesOver(),
			candidate,
			func(child PartialMatch) bool {
				if !budget.chargeState() {
					return false
				}
				childImpl, ok := child.(*PartialMatchImpl)
				if !ok ||
					childImpl.GetCandidateRef().Canonical() !=
						candidateQ.GetRangesOver().Canonical() {
					return true
				}
				if _, duplicate := usedChildren[childImpl]; duplicate {
					return true
				}
				next, ok := mergeAliasMapsChecked(
					composed,
					childImpl.GetBoundAliasMap(),
				)
				if !ok {
					return true
				}
				usedChildren[childImpl] = struct{}{}
				selected[depth] = quantifierPartialMatch{
					quantifier:   queryQ,
					partialMatch: child,
				}
				if !expand(depth+1, next) {
					return false
				}
				delete(usedChildren, childImpl)
				selected[depth] = quantifierPartialMatch{}
				return true
			},
		)
	}
	expand(0, initialAliasMap)
	return matched
}

func admitIntermediateChildProduct(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	composed *AliasMap,
	selected []quantifierPartialMatch,
	budget *matchIntermediateSearchBudget,
	matchInfoFactory intermediateMatchInfoFactory,
	matched *bool,
) bool {
	// Reaching a complete child product is a semantic match attempt,
	// whether node equality or metadata merge ultimately accepts it.
	// Charge before either potentially expensive operation so rejected
	// leaves cannot bypass the shared work cap.
	if !budget.chargeState() {
		return false
	}
	// selected is the recursive walker's scratch storage and is
	// overwritten during backtracking. Give the expression-specific
	// consumer a stable snapshot so it can safely retain or compare
	// child products after this callback returns.
	childSnapshot := append([]quantifierPartialMatch(nil), selected...)
	alternativeIndex := 0
	exhaustedAlternatives := matchInfoFactory(
		composed,
		childSnapshot,
		func(buildInputs intermediateMatchInfoBuilder) bool {
			if buildInputs == nil || budget.shouldStop() {
				return false
			}
			// The complete-child-product charge above covers the first
			// semantic metadata alternative. Every additional predicate
			// cross-product is admitted before its metadata is computed.
			if alternativeIndex > 0 && !budget.chargeState() {
				return false
			}
			alternativeIndex++
			inputs, ok := buildInputs()
			if !ok {
				return !budget.shouldStop()
			}
			mi, ok := tryMergeRegularMatchInfoWithPrimaryKeyDistinct(
				composed,
				selected,
				inputs.parameterBindingMap,
				inputs.predicateMap,
				inputs.maxMatchMap,
				inputs.additionalGroupByMappings,
				inputs.rollUpToGroupingValues,
				inputs.additionalPlanConstraint,
				inputs.requiresPrimaryKeyDistinct,
			)
			if !ok {
				return !budget.shouldStop()
			}
			pm := NewPartialMatch(
				composed,
				candidate,
				call.Reference,
				queryExpr,
				candidateRef,
				mi,
			)
			*matched = true
			if budget.recordResult(pm) {
				AddPartialMatchForCandidate(call.Reference, candidate, pm)
			}
			return !budget.shouldStop()
		},
	)
	return exhaustedAlternatives && !budget.shouldStop()
}

func mergeAliasMapsChecked(left, right *AliasMap) (*AliasMap, bool) {
	builder := NewAliasMapBuilder()
	if left != nil && !builder.PutAllChecked(left) {
		return nil, false
	}
	if right != nil && !builder.PutAllChecked(right) {
		return nil, false
	}
	return builder.Build(), true
}
