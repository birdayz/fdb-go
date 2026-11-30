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
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// matchSelectSubsumption streams the general Select-to-Select semantic route.
// Each dependency-sound quantifier mapping is expanded through the compatible
// child PartialMatch Cartesian product. For one concrete child product, the
// composed translation is applied exactly once, then predicate alternatives
// are handed to the shared expansion pipeline as lazy builders.
//
// The caller owns routing and the shared budget. In particular, this route runs
// even when the exact structural route already produced a match, so a proper
// semantic subset is not suppressed by an exact alternative.
func matchSelectSubsumption(
	call *ExpressionRuleCall,
	querySelect *expressions.SelectExpression,
	candidateSelect *expressions.SelectExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	budget *matchIntermediateSearchBudget,
) bool {
	if call == nil || querySelect == nil || candidateSelect == nil ||
		candidate == nil || candidateRef == nil || budget == nil ||
		budget.shouldStop() {
		return false
	}

	queryQuantifiers := querySelect.GetQuantifiers()
	candidateQuantifiers := candidateSelect.GetQuantifiers()
	matched := false
	enumerateSelectSubsumptionMappings(
		querySelect,
		candidateSelect,
		budget,
		func(mapping []quantifierMapping, topAliasMap *AliasMap) bool {
			if budget.shouldStop() {
				return false
			}
			requiresPrimaryKeyDistinct := selectSubsumptionMappingRequiresPrimaryKeyDistinct(
				queryQuantifiers,
				candidateQuantifiers,
				mapping,
			)
			if expandIntermediateChildPartialMatches(
				call,
				querySelect,
				candidate,
				candidateRef,
				queryQuantifiers,
				candidateQuantifiers,
				mapping,
				topAliasMap,
				budget,
				func(
					bindingAliasMap *AliasMap,
					children []quantifierPartialMatch,
					yield func(intermediateMatchInfoBuilder) bool,
				) bool {
					return matchSelectSubsumptionChildProduct(
						querySelect,
						candidateSelect,
						queryQuantifiers,
						candidateQuantifiers,
						mapping,
						requiresPrimaryKeyDistinct,
						bindingAliasMap,
						children,
						budget,
						yield,
					)
				},
			) {
				matched = true
			}
			return !budget.shouldStop()
		},
	)
	return matched
}

func matchSelectSubsumptionChildProduct(
	querySelect *expressions.SelectExpression,
	candidateSelect *expressions.SelectExpression,
	queryQuantifiers []expressions.Quantifier,
	candidateQuantifiers []expressions.Quantifier,
	mapping []quantifierMapping,
	requiresPrimaryKeyDistinct bool,
	bindingAliasMap *AliasMap,
	children []quantifierPartialMatch,
	budget *matchIntermediateSearchBudget,
	yield func(intermediateMatchInfoBuilder) bool,
) bool {
	if budget.shouldStop() {
		return false
	}
	if selectSubsumptionCompleteProductIsStructurallyExact(
		querySelect,
		candidateSelect,
		mapping,
		bindingAliasMap,
	) {
		return true
	}
	if !selectSubsumptionChildMatchesCanBeDeferred(children) {
		return true
	}

	translation, ok := buildSelectSubsumptionTranslationMapMaybe(
		queryQuantifiers,
		candidateQuantifiers,
		mapping,
		children,
		bindingAliasMap,
	)
	if !ok {
		return true
	}
	translatedPredicates, translatedResult, ok := translateSelectSubsumptionInputs(
		querySelect,
		translation,
	)
	if !ok {
		return true
	}
	originalPredicates, ok := selectSubsumptionPredicatesWellFormedMaybe(
		querySelect.GetPredicates(),
	)
	if !ok {
		return true
	}
	translatedPredicates, ok = selectSubsumptionPredicatesWellFormedMaybe(
		translatedPredicates,
	)
	if !ok || len(originalPredicates) != len(translatedPredicates) {
		return true
	}
	maxMatchMap := buildSelectSubsumptionMaxMatchMap(
		translatedResult,
		candidateSelect,
		bindingAliasMap,
	)
	if maxMatchMap == nil {
		return true
	}
	if !selectSubsumptionCandidateResultMappingSafe(
		candidateSelect,
		mapping,
		maxMatchMap,
	) {
		return true
	}

	return enumerateSelectSubsumptionPredicateAlternatives(
		originalPredicates,
		translatedPredicates,
		candidateSelect,
		bindingAliasMap,
		func(buildPredicateAlternative selectSubsumptionPredicateAlternativeBuilder) bool {
			if buildPredicateAlternative == nil || budget.shouldStop() {
				return false
			}
			return yield(makeSelectSubsumptionInputsBuilder(
				buildPredicateAlternative,
				maxMatchMap,
				requiresPrimaryKeyDistinct,
			))
		},
	)
}

func makeSelectSubsumptionInputsBuilder(
	buildPredicateAlternative selectSubsumptionPredicateAlternativeBuilder,
	maxMatchMap *MaxMatchMap,
	requiresPrimaryKeyDistinct bool,
) intermediateMatchInfoBuilder {
	return func() (intermediateMatchInfoInputs, bool) {
		parameterBindingMap, predicateMap, ok := buildPredicateAlternative()
		if !ok {
			return intermediateMatchInfoInputs{}, false
		}
		if predicateMap.Size() == 0 {
			// Match identity treats nil and non-nil
			// empty predicate maps distinctly. The
			// semantic zero-predicate alternative
			// carries no metadata, so normalize it to
			// the structural representation and let
			// shared result deduplication collapse an
			// otherwise exact duplicate.
			predicateMap = nil
		}
		return intermediateMatchInfoInputs{
			parameterBindingMap:        parameterBindingMap,
			predicateMap:               predicateMap,
			maxMatchMap:                maxMatchMap,
			additionalGroupByMappings:  EmptyGroupByMappings(),
			requiresPrimaryKeyDistinct: requiresPrimaryKeyDistinct,
		}, true
	}
}

// selectSubsumptionCompleteProductIsStructurallyExact identifies only the
// semantic child products the structural route already emitted. Completeness
// and exact edge compatibility prove the same quantifier mapping was eligible;
// EqualsWithoutChildren under the fully composed child alias map proves the
// parent node itself is identical. Proper subsets and full mappings with
// different predicate/result semantics remain eligible for subsumption.
func selectSubsumptionCompleteProductIsStructurallyExact(
	querySelect *expressions.SelectExpression,
	candidateSelect *expressions.SelectExpression,
	mapping []quantifierMapping,
	bindingAliasMap *AliasMap,
) bool {
	if querySelect == nil || candidateSelect == nil || bindingAliasMap == nil {
		return false
	}
	queryQuantifiers := querySelect.GetQuantifiers()
	candidateQuantifiers := candidateSelect.GetQuantifiers()
	if len(mapping) != len(queryQuantifiers) ||
		len(mapping) != len(candidateQuantifiers) {
		return false
	}
	for _, pair := range mapping {
		if pair.queryIndex < 0 ||
			pair.queryIndex >= len(queryQuantifiers) ||
			pair.candidateIndex < 0 ||
			pair.candidateIndex >= len(candidateQuantifiers) ||
			!quantifierEdgesCompatible(
				queryQuantifiers[pair.queryIndex],
				candidateQuantifiers[pair.candidateIndex],
			) {
			return false
		}
	}

	nodeAliasMap := expressions.EmptyAliasMap()
	for _, source := range bindingAliasMap.Sources() {
		nextAliasMap, ok := nodeAliasMap.With(
			source,
			bindingAliasMap.GetTarget(source),
		)
		if !ok {
			return false
		}
		nodeAliasMap = nextAliasMap
	}
	return querySelect.EqualsWithoutChildren(candidateSelect, nodeAliasMap)
}

// selectSubsumptionCandidateResultMappingSafe preserves the legacy safety
// contract for a candidate result produced solely by an omitted local
// quantifier. A non-empty MaxMatchMap proves that the query result can be
// recovered from some candidate result component, so wider candidate records
// that also contain an omitted existential remain eligible. Empty maps remain
// valid generally; they are rejected only when the candidate result observes
// an omitted local value that query compensation cannot recreate.
func selectSubsumptionCandidateResultMappingSafe(
	candidateSelect *expressions.SelectExpression,
	mapping []quantifierMapping,
	maxMatchMap *MaxMatchMap,
) bool {
	if candidateSelect == nil || maxMatchMap == nil {
		return false
	}
	if maxMatchMap.Size() > 0 {
		return true
	}
	candidateQuantifiers := candidateSelect.GetQuantifiers()
	candidateResult := candidateSelect.GetResultValue()
	if !selectSubsumptionValueTreeWellFormed(candidateResult) {
		return false
	}
	selectedCandidateIndexes := make(map[int]struct{}, len(mapping))
	for _, pair := range mapping {
		if pair.candidateIndex < 0 ||
			pair.candidateIndex >= len(candidateQuantifiers) {
			return false
		}
		selectedCandidateIndexes[pair.candidateIndex] = struct{}{}
	}
	resultCorrelations := values.GetCorrelatedToOfValue(candidateResult)
	for candidateIndex, candidateQuantifier := range candidateQuantifiers {
		if _, selected := selectedCandidateIndexes[candidateIndex]; selected {
			continue
		}
		if _, observed := resultCorrelations[candidateQuantifier.GetAlias()]; observed {
			return false
		}
	}
	return true
}

// quantifierEdgesCompatible reports whether two quantifiers agree on the edge
// attributes that RelationalExpression.EqualsWithoutChildren excludes: kind,
// null-on-empty, and strict-single. Java pairs quantifiers via
// quantifier.semanticEquals (RelationalExpression.match's matchPredicate), which
// includes these; a match that ignored them could let e.g. a plain-ForEach leg
// substitute a NULL-ON-EMPTY leg and drop the null-extended row. Used on BOTH
// the structural bijection path and the single-source subsumption path so no
// match route can accept an edge-incompatible quantifier pairing.
func quantifierEdgesCompatible(a, b expressions.Quantifier) bool {
	return a.Kind() == b.Kind() &&
		a.IsNullOnEmpty() == b.IsNullOnEmpty() &&
		a.IsStrictSingle() == b.IsStrictSingle()
}
