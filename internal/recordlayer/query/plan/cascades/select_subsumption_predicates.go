// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, LeafQueryPredicate.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// selectSubsumptionPredicateAlternativeBuilder finalizes one predicate-mapping
// cross-product after the shared intermediate-match budget has admitted it.
// Keeping finalization lazy is important: fresh residual predicates, checked
// parameter merges, and PredicateMultiMap construction must not run for an
// alternative the caller cannot visit.
type selectSubsumptionPredicateAlternativeBuilder func() (
	map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	*PredicateMultiMap,
	bool,
)

// selectSubsumptionPredicateCandidateGroup holds every query-predicate mapping
// that can cover one candidate predicate. Candidate identity, rather than
// semantic equality, defines a group. Each alternative is the list of
// mappings the product selects for the candidate together: one mapping, or
// the members of a simple placeholder comparison fold
// (see selectSubsumptionGroupAlternatives).
type selectSubsumptionPredicateCandidateGroup struct {
	candidate    predicates.QueryPredicate
	alternatives [][]*PredicateMapping
}

// enumerateSelectSubsumptionPredicateAlternatives streams the predicate
// alternatives for one already-translated Select child product.
//
// Like Java SelectExpression.subsumedBy, the product is grouped by candidate
// predicate identity: each filtering candidate must choose exactly one query
// predicate that implies it, while one query predicate may cover several
// distinct candidates. The Select constructor groups same-value comparisons
// into PredicateWithValueAndRanges, as Java does. For callers still supplying
// individual ComparisonPredicates, a placeholder's simple comparison mappings
// fold into ONE alternative (foldPlaceholderBindings), the members sharing
// the merged range. Range predicates retain their own mappings, including
// residual-only mappings with no scan range. Go completes every product with a
// fresh TRUE residual mapping for each original query predicate that the
// selected candidate mappings did not use — the fold's non-members among
// them. PartialMatch compensation ignores a query predicate with no mapping,
// so this completion is required to preserve every query-side filter.
//
// Candidate groups and their mappings retain first-discovery order (query
// order, then candidate order). visit receives a stable lazy builder and may
// retain it after this function returns. false from visit stops enumeration
// immediately and is propagated to the caller.
func enumerateSelectSubsumptionPredicateAlternatives(
	originalQueryPredicates []predicates.QueryPredicate,
	translatedQueryPredicates []predicates.QueryPredicate,
	candidateSelect *expressions.SelectExpression,
	bindingAliasMap *AliasMap,
	visit func(selectSubsumptionPredicateAlternativeBuilder) bool,
) bool {
	if candidateSelect == nil ||
		bindingAliasMap == nil ||
		visit == nil ||
		len(originalQueryPredicates) != len(translatedQueryPredicates) {
		return true
	}

	originalQueryPredicates = append(
		[]predicates.QueryPredicate(nil),
		originalQueryPredicates...,
	)
	translatedQueryPredicates = append(
		[]predicates.QueryPredicate(nil),
		translatedQueryPredicates...,
	)
	// The candidate's list is its conjunction (the Select constructor lifts
	// every top-level AND), so each Placeholder leaf participates directly
	// with its pointer identity, which candidate-group coverage keys on.
	candidatePredicates, candidatePredicatesOK := selectSubsumptionPredicatesWellFormedMaybe(
		append(
			[]predicates.QueryPredicate(nil),
			candidateSelect.GetPredicates()...,
		),
	)
	if !candidatePredicatesOK {
		return true
	}
	candidateQuantifiers := append(
		[]expressions.Quantifier(nil),
		candidateSelect.GetQuantifiers()...,
	)

	for predicateIndex := range originalQueryPredicates {
		if !selectSubsumptionImplicationPredicateWellFormed(
			originalQueryPredicates[predicateIndex],
		) || !selectSubsumptionImplicationPredicateWellFormed(
			translatedQueryPredicates[predicateIndex],
		) {
			return true
		}
	}
	for _, candidatePredicate := range candidatePredicates {
		if !selectSubsumptionImplicationPredicateWellFormed(
			candidatePredicate,
		) {
			return true
		}
	}

	groups := make([]selectSubsumptionPredicateCandidateGroup, 0)
	groupMappings := make([][]*PredicateMapping, 0)
	groupIndexes := make(map[string]int, len(candidatePredicates))
	for queryIndex, translatedQueryPredicate := range translatedQueryPredicates {
		var impliedMappings []*PredicateMapping
		seenCandidates := make(map[string]struct{}, len(candidatePredicates))
		for _, candidatePredicate := range candidatePredicates {
			candidateKey := predicateKey(candidatePredicate)
			if _, duplicate := seenCandidates[candidateKey]; duplicate {
				continue
			}
			seenCandidates[candidateKey] = struct{}{}

			mapping, implied := selectSubsumptionPredicateImpliedMappingMaybe(
				originalQueryPredicates[queryIndex],
				translatedQueryPredicate,
				candidatePredicate,
				candidateQuantifiers,
				bindingAliasMap,
			)
			if !implied {
				continue
			}
			// Java findImpliedMappings deduplicates semantic MappingKeys for
			// this original predicate before grouping by candidate identity.
			duplicate := false
			for _, previous := range impliedMappings {
				if previous.GetMappingKind() == mapping.GetMappingKind() &&
					predicates.SemanticEqualsUnderAliasMap(previous.GetCandidatePredicate(), mapping.GetCandidatePredicate(), nil) {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			impliedMappings = append(impliedMappings, mapping)

			candidateKey = predicateKey(mapping.GetCandidatePredicate())
			groupIndex, grouped := groupIndexes[candidateKey]
			if !grouped {
				groupIndex = len(groups)
				groupIndexes[candidateKey] = groupIndex
				groups = append(
					groups,
					selectSubsumptionPredicateCandidateGroup{
						candidate: mapping.GetCandidatePredicate(),
					},
				)
				groupMappings = append(groupMappings, nil)
			}
			groupMappings[groupIndex] = append(groupMappings[groupIndex], mapping)
		}
	}
	for groupIndex := range groups {
		groups[groupIndex].alternatives = selectSubsumptionGroupAlternatives(
			groups[groupIndex].candidate,
			groupMappings[groupIndex],
		)
	}

	selectedMappings := make([][]*PredicateMapping, len(groups))
	var enumerate func(int) bool
	enumerate = func(depth int) bool {
		if depth == len(groups) {
			var mappingSnapshot []*PredicateMapping
			for _, selected := range selectedMappings {
				mappingSnapshot = append(mappingSnapshot, selected...)
			}
			return visit(func() (
				map[values.CorrelationIdentifier]*predicates.ComparisonRange,
				*PredicateMultiMap,
				bool,
			) {
				return buildSelectSubsumptionPredicateAlternative(
					originalQueryPredicates,
					translatedQueryPredicates,
					candidatePredicates,
					mappingSnapshot,
				)
			})
		}

		for _, alternative := range groups[depth].alternatives {
			selectedMappings[depth] = alternative
			if !enumerate(depth + 1) {
				return false
			}
		}
		selectedMappings[depth] = nil
		return true
	}
	return enumerate(0)
}

// selectSubsumptionGroupAlternatives turns one candidate's mappings into the
// alternatives the product enumerates. A non-placeholder candidate offers
// each mapping on its own, as Java's cross product does. A placeholder group
// consisting solely of single-comparison bindings folds into ONE alternative
// holding the members of the fold, each rebuilt over the merged range.
// Range predicates and residual-only mappings use the cross product unchanged;
// rebuilding them as simple bindings would lose their compensation. The
// non-members carry no mapping and are completed as residuals by
// buildSelectSubsumptionPredicateAlternative.
func selectSubsumptionGroupAlternatives(
	candidate predicates.QueryPredicate,
	mappings []*PredicateMapping,
) [][]*PredicateMapping {
	oneEach := func() [][]*PredicateMapping {
		alternatives := make([][]*PredicateMapping, 0, len(mappings))
		for _, mapping := range mappings {
			alternatives = append(alternatives, []*PredicateMapping{mapping})
		}
		return alternatives
	}
	placeholder, isPlaceholder := candidate.(*predicates.Placeholder)
	if !isPlaceholder || placeholder == nil || len(mappings) < 2 {
		return oneEach()
	}

	bound := make([]placeholderBinding, 0, len(mappings))
	for _, mapping := range mappings {
		cp, isComparison := mapping.GetTranslatedQueryPredicate().(*predicates.ComparisonPredicate)
		comparisonRange := mapping.GetComparisonRange()
		if !isComparison || cp == nil || comparisonRange == nil ||
			len(comparisonRange.GetComparisons()) != 1 {
			// A normalized range predicate can have its own partial residual
			// or no scan range at all. Keep its mapping and compensation intact.
			return oneEach()
		}
		bound = append(bound, placeholderBinding{
			pred:       mapping.GetOriginalQueryPredicate(),
			cp:         cp,
			comparison: comparisonRange.GetComparisons()[0],
		})
	}
	merged, members := foldPlaceholderBindings(bound)
	if len(members) == 0 {
		return oneEach()
	}
	alternative := make([]*PredicateMapping, 0, len(members))
	for _, member := range members {
		alternative = append(alternative, selectSubsumptionSargableMapping(
			member.pred,
			member.cp,
			placeholder,
			merged,
		))
	}
	return [][]*PredicateMapping{alternative}
}

// selectSubsumptionSargableMapping builds the mapping of one query
// comparison onto a candidate placeholder over the given range: the
// compensation re-applies the predicate unless the placeholder's alias is in
// the scan prefix.
func selectSubsumptionSargableMapping(
	originalQueryPredicate predicates.QueryPredicate,
	translatedQueryPredicate predicates.QueryPredicate,
	placeholder *predicates.Placeholder,
	comparisonRange *predicates.ComparisonRange,
) *PredicateMapping {
	parameterAlias := placeholder.GetParameterAlias()
	return RegularMappingBuilder(
		originalQueryPredicate,
		translatedQueryPredicate,
		placeholder,
	).SetSargable(
		parameterAlias,
		comparisonRange,
	).setKnownPredicateCompensation(
		selectSubsumptionSargablePredicateCompensation(
			originalQueryPredicate,
			parameterAlias,
		),
		"select-sargable-prefix",
	).Build()
}

// buildSelectSubsumptionPredicateAlternative completes and validates one
// candidate-group product. Every original query predicate occurs in the
// resulting map: selected predicates retain their actual candidate mapping;
// absent predicates receive distinct synthetic TRUE candidates and residual
// compensation.
func buildSelectSubsumptionPredicateAlternative(
	originalQueryPredicates []predicates.QueryPredicate,
	translatedQueryPredicates []predicates.QueryPredicate,
	candidatePredicates []predicates.QueryPredicate,
	selectedMappings []*PredicateMapping,
) (
	map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	*PredicateMultiMap,
	bool,
) {
	if len(originalQueryPredicates) != len(translatedQueryPredicates) {
		return nil, nil, false
	}

	predicateMapBuilder := NewPredicateMultiMapBuilder()
	parameterBindingMap := make(map[values.CorrelationIdentifier]*predicates.ComparisonRange)
	mappedQueryPredicates := make(map[string]struct{}, len(originalQueryPredicates))
	coveredCandidatePredicates := make(map[string]struct{}, len(selectedMappings))

	for _, mapping := range selectedMappings {
		if mapping == nil ||
			selectSubsumptionPredicateIsNil(
				mapping.GetOriginalQueryPredicate(),
			) ||
			selectSubsumptionPredicateIsNil(
				mapping.GetTranslatedQueryPredicate(),
			) ||
			selectSubsumptionPredicateIsNil(
				mapping.GetCandidatePredicate(),
			) {
			return nil, nil, false
		}

		originalQueryPredicate := mapping.GetOriginalQueryPredicate()
		predicateMapBuilder.Put(originalQueryPredicate, mapping)
		mappedQueryPredicates[predicateKey(originalQueryPredicate)] = struct{}{}
		candidateKey := predicateKey(mapping.GetCandidatePredicate())
		coveredCandidatePredicates[candidateKey] = struct{}{}

		parameterAlias := mapping.GetParameterAlias()
		comparisonRange := mapping.GetComparisonRange()
		if parameterAlias == nil {
			if comparisonRange != nil {
				return nil, nil, false
			}
			continue
		}
		if parameterAlias.IsZero() {
			return nil, nil, false
		}
		if comparisonRange == nil {
			// Java retains the placeholder alias for a multi-range predicate
			// even though its entire predicate must be compensated.
			placeholder, ok := mapping.GetCandidatePredicate().(*predicates.Placeholder)
			if !ok || !selectSubsumptionCandidatePredicateIsNonFiltering(placeholder) ||
				placeholder.GetParameterAlias() != *parameterAlias {
				return nil, nil, false
			}
			continue
		}

		var merged bool
		parameterBindingMap, merged = tryMergeParameterBindings(
			parameterBindingMap,
			map[values.CorrelationIdentifier]*predicates.ComparisonRange{
				*parameterAlias: comparisonRange,
			},
		)
		if !merged {
			return nil, nil, false
		}
	}

	seenOriginalPredicates := make(
		map[string]struct{},
		len(originalQueryPredicates),
	)
	for queryIndex, originalQueryPredicate := range originalQueryPredicates {
		queryKey := predicateKey(originalQueryPredicate)
		if _, duplicate := seenOriginalPredicates[queryKey]; duplicate {
			continue
		}
		seenOriginalPredicates[queryKey] = struct{}{}
		if _, mapped := mappedQueryPredicates[queryKey]; mapped {
			continue
		}

		// A separate object per residual is load-bearing. PredicateMultiMap
		// conflict checks use candidate identity, so sharing one TRUE object
		// across two query predicates would reject an otherwise valid product.
		freshTautology := predicates.NewConstantPredicate(predicates.TriTrue)
		residualMappingBuilder := RegularMappingBuilder(
			originalQueryPredicate,
			translatedQueryPredicates[queryIndex],
			freshTautology,
		)
		residualMapping := selectSubsumptionMappingBuilderWithCompensation(
			residualMappingBuilder,
			originalQueryPredicate,
			reapplyResidualCompensation(originalQueryPredicate),
			"residual",
		).Build()
		predicateMapBuilder.Put(
			originalQueryPredicate,
			residualMapping,
		)
		mappedQueryPredicates[queryKey] = struct{}{}
	}

	for _, candidatePredicate := range candidatePredicates {
		candidateKey := predicateKey(candidatePredicate)
		if _, covered := coveredCandidatePredicates[candidateKey]; covered {
			continue
		}
		if !selectSubsumptionCandidatePredicateIsNonFiltering(
			candidatePredicate,
		) {
			return nil, nil, false
		}
	}

	predicateMap := predicateMapBuilder.BuildMaybe()
	if predicateMap == nil {
		return nil, nil, false
	}
	return parameterBindingMap, predicateMap, true
}
