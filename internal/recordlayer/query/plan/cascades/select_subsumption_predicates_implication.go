// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, LeafQueryPredicate.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// selectSubsumptionPredicateImpliedMappingMaybe implements the bounded
// predicate shapes currently supported by Go's matcher:
//   - ComparisonPredicate or PredicateWithValueAndRanges to an unconstraining
//     Placeholder, retaining any comparisons the scan cannot consume;
//   - OR leaf value to a Placeholder, as a residual-only exploration hint;
//   - any query predicate to a non-placeholder TRUE predicate, with residual;
//   - semantic equality for all other non-placeholder predicates supported by
//     predicates.SemanticEqualsUnderAliasMap.
func selectSubsumptionPredicateImpliedMappingMaybe(
	originalQueryPredicate predicates.QueryPredicate,
	translatedQueryPredicate predicates.QueryPredicate,
	candidatePredicate predicates.QueryPredicate,
	candidateQuantifiers []expressions.Quantifier,
	bindingAliasMap *AliasMap,
) (*PredicateMapping, bool) {
	if bindingAliasMap == nil ||
		!selectSubsumptionImplicationPredicateWellFormed(
			originalQueryPredicate,
		) ||
		!selectSubsumptionImplicationPredicateWellFormed(
			translatedQueryPredicate,
		) ||
		!selectSubsumptionImplicationPredicateWellFormed(
			candidatePredicate,
		) {
		return nil, false
	}

	if placeholder, isPlaceholder := candidatePredicate.(*predicates.Placeholder); isPlaceholder {
		if placeholder == nil ||
			placeholder.GetComparisonRange() == nil ||
			placeholder.IsConstraining() ||
			placeholder.GetParameterAlias().IsZero() {
			return nil, false
		}
		if disjunction, isOr := translatedQueryPredicate.(*predicates.OrPredicate); isOr {
			aliases, err := bindingAliasMap.ForwardMap()
			if err != nil || !selectSubsumptionOrHasMatchingLeaf(disjunction, placeholder.GetValue(), aliases) {
				return nil, false
			}
			// Java's OR-term hint licenses exploration, never a scan bound.
			return OrTermMappingBuilder(originalQueryPredicate, translatedQueryPredicate,
				predicates.NewConstantPredicate(predicates.TriTrue)).
				setKnownPredicateCompensation(reapplyResidualCompensation(originalQueryPredicate), "residual").Build(), true
		}
		if ranges, ok := translatedQueryPredicate.(*predicates.PredicateWithValueAndRanges); ok {
			return selectSubsumptionRangeMapping(originalQueryPredicate, ranges, placeholder, candidateQuantifiers)
		}
		comparisonPredicate, isComparison := translatedQueryPredicate.(*predicates.ComparisonPredicate)
		if !isComparison || comparisonPredicate == nil {
			return nil, false
		}
		comparisonRange, bound := bindSelectSubsumptionComparisonToPlaceholder(
			comparisonPredicate,
			placeholder,
			candidateQuantifiers,
		)
		if !bound {
			return nil, false
		}

		return selectSubsumptionSargableMapping(
			originalQueryPredicate,
			translatedQueryPredicate,
			placeholder,
			comparisonRange,
		), true
	}

	if selectSubsumptionCandidatePredicateIsNonFiltering(
		candidatePredicate,
	) {
		mappingBuilder := RegularMappingBuilder(
			originalQueryPredicate,
			translatedQueryPredicate,
			candidatePredicate,
		)
		return selectSubsumptionMappingBuilderWithCompensation(
			mappingBuilder,
			originalQueryPredicate,
			reapplyResidualCompensation(originalQueryPredicate),
			"residual",
		).Build(), true
	}

	valuesAliasMap, err := bindingAliasMap.ForwardMap()
	if err != nil {
		return nil, false
	}
	// Literal bounds are immutable, so their containment needs no runtime
	// parameter constraint. Retain the query predicate as compensation when
	// the candidate's range is strictly wider (Java range implication).
	queryValue, queryRanges := selectSubsumptionValueRanges(translatedQueryPredicate)
	candidateValue, candidateRanges := selectSubsumptionValueRanges(candidatePredicate)
	if len(queryRanges) > 0 && len(candidateRanges) > 0 && values.SemanticEqualsUnderAliasMap(queryValue, candidateValue, valuesAliasMap) {
		if selectSubsumptionRangesEnclose(candidateRanges, queryRanges) {
			compensation := DefaultPredicateCompensation()
			identity := "default"
			if !selectSubsumptionRangesEnclose(queryRanges, candidateRanges) {
				compensation = reapplyResidualCompensation(originalQueryPredicate)
				identity = "residual"
			}
			return selectSubsumptionMappingBuilderWithCompensation(
				RegularMappingBuilder(originalQueryPredicate, translatedQueryPredicate, candidatePredicate),
				originalQueryPredicate, compensation, identity,
			).Build(), true
		}
	}
	if !predicates.SemanticEqualsUnderAliasMap(
		translatedQueryPredicate,
		candidatePredicate,
		valuesAliasMap,
	) {
		return nil, false
	}
	mappingBuilder := RegularMappingBuilder(
		originalQueryPredicate,
		translatedQueryPredicate,
		candidatePredicate,
	)
	return selectSubsumptionMappingBuilderWithCompensation(
		mappingBuilder,
		originalQueryPredicate,
		DefaultPredicateCompensation(),
		"default",
	).Build(), true
}

func selectSubsumptionValueRanges(predicate predicates.QueryPredicate) (values.Value, []*predicates.RangeConstraints) {
	switch p := predicate.(type) {
	case *predicates.ComparisonPredicate:
		return p.Operand, []*predicates.RangeConstraints{predicates.NewRangeConstraints([]predicates.Comparison{p.Comparison}, nil)}
	case *predicates.PredicateWithValueAndRanges:
		return p.GetValue(), p.GetRanges()
	default:
		return nil, nil
	}
}

func selectSubsumptionRangesEnclose(outer, inner []*predicates.RangeConstraints) bool {
	for _, rangeToCover := range inner {
		covered := false
		for _, covering := range outer {
			if covering.Encloses(rangeToCover) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func selectSubsumptionRangeMapping(original predicates.QueryPredicate, translated *predicates.PredicateWithValueAndRanges, placeholder *predicates.Placeholder, quantifiers []expressions.Quantifier) (*PredicateMapping, bool) {
	if len(translated.GetRanges()) == 0 {
		return nil, false
	}
	builder := RegularMappingBuilder(original, translated, placeholder).
		SetParameterAlias(placeholder.GetParameterAlias())
	if len(translated.GetRanges()) > 1 {
		if _, ok := selectSubsumptionValueMatchesPlaceholder(translated.GetValue(), placeholder, quantifiers); !ok {
			return nil, false
		}
		return builder.setKnownPredicateCompensation(
			selectSubsumptionRangePredicateCompensation(translated, translated, placeholder.GetParameterAlias()),
			"select-range-prefix",
		).Build(), true
	}

	var comparisons []*predicates.Comparison
	var residuals []predicates.Comparison
	// MergeAll returns the very comparisons it was handed, including bounds
	// displaced by a later equality. Preserve their pre-orientation forms so
	// a residual of `5 > x` never becomes `5 < 5` after binding `x < 5`.
	unoriented := make(map[*predicates.Comparison]predicates.Comparison)
	for _, comparison := range translated.GetRanges()[0].GetComparisons() {
		bound, ok := bindSelectSubsumptionComparisonToPlaceholder(
			predicates.NewComparisonPredicate(translated.GetValue(), comparison), placeholder, quantifiers,
		)
		if !ok {
			residuals = append(residuals, comparison)
			continue
		}
		for _, boundComparison := range bound.GetComparisons() {
			comparisons = append(comparisons, boundComparison)
			unoriented[boundComparison] = comparison
		}
	}
	if len(comparisons) == 0 {
		return nil, false
	}
	merged := predicates.MergeAll(comparisons)
	for _, comparison := range merged.Residuals {
		residuals = append(residuals, unoriented[comparison])
	}
	var residual predicates.QueryPredicate
	if len(residuals) > 0 {
		residual = predicates.NewPredicateWithValueAndRanges(translated.GetValue(), []*predicates.RangeConstraints{
			predicates.NewRangeConstraints(residuals, nil),
		})
	}
	return builder.SetComparisonRange(merged.Range).setKnownPredicateCompensation(
		selectSubsumptionRangePredicateCompensation(translated, residual, placeholder.GetParameterAlias()),
		"select-range-prefix",
	).Build(), true
}

// selectSubsumptionRangePredicateCompensation follows Java's
// mapPredicateToPlaceholder and LeafQueryPredicate.computeCompensationFunctionForLeaf:
// a bound prefix leaves only the unconsumed comparisons; an unbound prefix
// leaves the whole query predicate. Both are already translated into candidate
// scope and must be pulled through the candidate before apply-time rebasing.
// Reversing the binding alias map cannot undo general Value translations.
func selectSubsumptionRangePredicateCompensation(
	translated predicates.QueryPredicate,
	residual predicates.QueryPredicate,
	parameterAlias values.CorrelationIdentifier,
) PredicateCompensation {
	return func(_ PartialMatch, prefix map[values.CorrelationIdentifier]*predicates.ComparisonRange, pullUp *PullUp) PredicateCompensationFunc {
		predicate := translated
		if _, bound := prefix[parameterAlias]; bound {
			predicate = residual
		}
		if predicate == nil {
			return NoPredicateCompensationNeeded()
		}
		if pullUp == nil {
			return ImpossiblePredicateCompensation()
		}
		predicate, err := predicates.ToResidualPredicate(predicate)
		if err != nil {
			return ImpossiblePredicateCompensation()
		}
		pulledUp, err := predicates.TransformEmbeddedValuesChecked(predicate, func(value values.Value) (values.Value, error) {
			// Literals and external correlations need no candidate output.
			// Go's MaxMatchMap refuses an empty mapping even for these values;
			// establish independence from the entire pull-up chain explicitly.
			correlatedTo := values.GetCorrelatedToOfValue(value)
			independent := true
			for level := pullUp; level != nil; level = level.GetParent() {
				for alias := range level.GetRangedOverAliases() {
					if _, correlated := correlatedTo[alias]; correlated {
						independent = false
					}
				}
			}
			if independent {
				return value, nil
			}
			result := pullUp.PullUpValueMaybe(value)
			if result == nil {
				return nil, fmt.Errorf("select range residual value cannot be pulled through the candidate")
			}
			return result, nil
		})
		if err != nil {
			return ImpossiblePredicateCompensation()
		}
		return OfPredicateCompensation(pulledUp, true)
	}
}

func selectSubsumptionOrHasMatchingLeaf(predicate predicates.QueryPredicate, candidate values.Value, aliases values.AliasMap) bool {
	if len(predicate.Children()) == 0 {
		var operand values.Value
		switch leaf := predicate.(type) {
		case *predicates.ComparisonPredicate:
			operand = leaf.Operand
		case *predicates.ValuePredicate:
			operand = leaf.Value
		case *predicates.PredicateWithValueAndRanges:
			operand = leaf.GetValue()
		}
		return operand != nil && values.SemanticEqualsUnderAliasMap(operand, candidate, aliases)
	}
	for _, child := range predicate.Children() {
		if selectSubsumptionOrHasMatchingLeaf(child, candidate, aliases) {
			return true
		}
	}
	return false
}

// selectSubsumptionMappingBuilderWithCompensation installs Java's
// child-aware EVP compensation factory whenever the original query predicate
// owns an existential. All other predicate kinds retain their branch-specific
// compensation.
func selectSubsumptionMappingBuilderWithCompensation(
	mappingBuilder *PredicateMappingBuilder,
	originalQueryPredicate predicates.QueryPredicate,
	fallback PredicateCompensation,
	fallbackIdentity string,
) *PredicateMappingBuilder {
	existentialPredicate, isExistential := originalQueryPredicate.(*predicates.ExistentialValuePredicate)
	if isExistential && existentialPredicate != nil {
		return mappingBuilder.setKnownPredicateCompensation(
			selectSubsumptionExistentialPredicateCompensation(
				existentialPredicate,
			),
			"select-existential-child",
		)
	}
	return mappingBuilder.setKnownPredicateCompensation(
		fallback,
		fallbackIdentity,
	)
}

type existentialCompensatingPartialMatch interface {
	CompensateExistential(
		map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	) Compensation
}

// selectSubsumptionExistentialPredicateCompensation ports
// ExistentialValuePredicate.computeCompensationFunction. The matched owning
// existential's child decides whether EXISTS itself still needs to be
// evaluated: a missing/invalid child, impossible child compensation, or any
// child filtering requirement reapplies the original EVP. A possible child
// with no filtering requirement makes the EVP redundant, even when that child
// still needs result-only compensation.
func selectSubsumptionExistentialPredicateCompensation(
	originalQueryPredicate *predicates.ExistentialValuePredicate,
) PredicateCompensation {
	return func(
		partialMatch PartialMatch,
		boundParameterPrefixMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
		_ *PullUp,
	) PredicateCompensationFunc {
		reapply := func() PredicateCompensationFunc {
			return OfExistentialValuePredicateCompensation(
				originalQueryPredicate,
			)
		}
		if originalQueryPredicate == nil ||
			partialMatch == nil ||
			selectSubsumptionIsTypedNil(partialMatch) {
			return reapply()
		}

		existentialAlias := originalQueryPredicate.GetExistentialAlias()
		if existentialAlias.IsZero() {
			return reapply()
		}
		queryExpression := partialMatch.GetQueryExpression()
		if queryExpression == nil ||
			selectSubsumptionIsTypedNil(queryExpression) {
			return reapply()
		}

		ownerFound := false
		for _, queryQuantifier := range queryExpression.GetQuantifiers() {
			if queryQuantifier.GetAlias() != existentialAlias {
				continue
			}
			if ownerFound ||
				queryQuantifier.Kind() != expressions.QuantifierExistential {
				return reapply()
			}
			ownerFound = true
		}
		if !ownerFound {
			// The EVP sits in this Select's predicates, so no other Select
			// applies it; its existential is an outer binding (PartitionSelectRule
			// moves a predicate correlated to an upper existential into the
			// lower Select). Java returns noCompensationNeeded here and drops the
			// filter; reapplied, it is an ordinary residual over the outer row.
			return reapply()
		}

		regularMatchInfo := partialMatch.GetRegularMatchInfo()
		if regularMatchInfo == nil {
			return reapply()
		}
		childPartialMatch := regularMatchInfo.GetChildPartialMatchMaybe(
			existentialAlias,
		)
		if childPartialMatch == nil ||
			selectSubsumptionIsTypedNil(childPartialMatch) {
			return reapply()
		}
		compensatingChild, ok := childPartialMatch.(existentialCompensatingPartialMatch)
		if !ok || selectSubsumptionIsTypedNil(compensatingChild) {
			return reapply()
		}
		childCompensation := compensatingChild.CompensateExistential(
			boundParameterPrefixMap,
		)
		if childCompensation == nil ||
			selectSubsumptionIsTypedNil(childCompensation) ||
			childCompensation.IsImpossible() ||
			childCompensation.IsNeededForFiltering() {
			return reapply()
		}
		return NoPredicateCompensationNeeded()
	}
}

func selectSubsumptionSargablePredicateCompensation(
	originalQueryPredicate predicates.QueryPredicate,
	parameterAlias values.CorrelationIdentifier,
) PredicateCompensation {
	return func(
		_ PartialMatch,
		boundParameterPrefixMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
		_ *PullUp,
	) PredicateCompensationFunc {
		if _, bound := boundParameterPrefixMap[parameterAlias]; bound {
			return NoPredicateCompensationNeeded()
		}
		return OfPredicateCompensation(originalQueryPredicate, true)
	}
}

// selectSubsumptionCandidatePredicateIsNonFiltering is deliberately local to
// Select subsumption. Go's general IsTautology helper only recognizes a
// constant TRUE, while Java Select also treats an unconstraining Placeholder
// as removable during candidate coverage.
func selectSubsumptionCandidatePredicateIsNonFiltering(
	candidatePredicate predicates.QueryPredicate,
) bool {
	if predicates.IsTautology(candidatePredicate) {
		return true
	}
	placeholder, isPlaceholder := candidatePredicate.(*predicates.Placeholder)
	return isPlaceholder &&
		placeholder != nil &&
		placeholder.GetComparisonRange() != nil &&
		!placeholder.IsConstraining()
}

func bindSelectSubsumptionComparisonToPlaceholder(
	comparisonPredicate *predicates.ComparisonPredicate,
	placeholder *predicates.Placeholder,
	candidateQuantifiers []expressions.Quantifier,
) (*predicates.ComparisonRange, bool) {
	if comparisonPredicate == nil || selectSubsumptionIsTypedNil(comparisonPredicate.Operand) {
		return nil, false
	}
	for _, orientation := range comparisonOrientations(
		comparisonPredicate,
	) {
		if !isSargableComparisonForMatch(
			orientation.comparison.Type,
		) {
			continue
		}
		sourceAlias, matches := selectSubsumptionValueMatchesPlaceholder(
			orientation.column, placeholder, candidateQuantifiers,
		)
		if !matches {
			continue
		}
		if !comparandIndependentOfSource(
			orientation.comparison.Operand,
			sourceAlias,
		) {
			continue
		}
		if fieldValue, isFieldValue := values.AsFieldValue(orientation.column); isFieldValue &&
			!comparisonTypesCompatible(
				fieldValue,
				&orientation.comparison,
			) {
			continue
		}

		comparison := orientation.comparison
		mergeResult := predicates.EmptyComparisonRange().Merge(&comparison)
		if mergeResult.Complete() {
			return mergeResult.Range, true
		}
	}
	return nil, false
}

func selectSubsumptionValueMatchesPlaceholder(
	value values.Value,
	placeholder *predicates.Placeholder,
	candidateQuantifiers []expressions.Quantifier,
) (values.CorrelationIdentifier, bool) {
	var zero values.CorrelationIdentifier
	if value == nil || selectSubsumptionIsTypedNil(value) || placeholder == nil ||
		placeholder.GetValue() == nil || selectSubsumptionIsTypedNil(placeholder.GetValue()) {
		return zero, false
	}
	candidateKinds := make(map[values.CorrelationIdentifier]expressions.QuantifierKind, len(candidateQuantifiers))
	for _, quantifier := range candidateQuantifiers {
		alias := quantifier.GetAlias()
		if alias.IsZero() {
			return zero, false
		}
		if _, duplicate := candidateKinds[alias]; duplicate {
			return zero, false
		}
		candidateKinds[alias] = quantifier.Kind()
	}
	source, hasSource := selectSubsumptionSingleLocalValueSource(placeholder.GetValue(), candidateKinds)
	if !hasSource || candidateKinds[source] != expressions.QuantifierForEach {
		return zero, false
	}
	columnSource, hasColumnSource := selectSubsumptionSingleLocalValueSource(value, candidateKinds)
	if !hasColumnSource || columnSource != source || !valuesMatchColumn(value, placeholder.GetValue()) {
		return zero, false
	}
	return source, true
}

// selectSubsumptionSingleLocalValueSource returns the value's sole correlation
// when it names a candidate-owned alias. A placeholder column and a comparison
// LHS must be wholly owned by one candidate leg; a value that also reads an
// outer scope is not a single-leg column even if its accessor name happens to
// match.
func selectSubsumptionSingleLocalValueSource(
	value values.Value,
	candidateKinds map[values.CorrelationIdentifier]expressions.QuantifierKind,
) (values.CorrelationIdentifier, bool) {
	if value == nil || selectSubsumptionIsTypedNil(value) {
		var zero values.CorrelationIdentifier
		return zero, false
	}
	correlatedTo := make(map[values.CorrelationIdentifier]struct{})
	values.CollectCorrelatedToOfValue(value, correlatedTo)
	if len(correlatedTo) != 1 {
		var zero values.CorrelationIdentifier
		return zero, false
	}
	for source := range correlatedTo {
		if _, local := candidateKinds[source]; local {
			return source, true
		}
	}
	var zero values.CorrelationIdentifier
	return zero, false
}

func selectSubsumptionImplicationPredicateWellFormed(
	queryPredicate predicates.QueryPredicate,
) bool {
	if selectSubsumptionPredicateIsNil(queryPredicate) ||
		!selectSubsumptionPredicateTreeWellFormed(queryPredicate) {
		return false
	}

	comparisonWellFormed := func(comparison predicates.Comparison) bool {
		if comparison.Operand != nil &&
			!selectSubsumptionValueTreeWellFormed(comparison.Operand) {
			return false
		}
		if comparison.QueryVector != nil &&
			!selectSubsumptionValueTreeWellFormed(comparison.QueryVector) {
			return false
		}
		switch comparison.Type {
		case predicates.ComparisonDistanceRankEquals,
			predicates.ComparisonDistanceRankLessThan,
			predicates.ComparisonDistanceRankLessThanOrEq:
			return comparison.Operand != nil &&
				comparison.QueryVector != nil
		default:
			return comparison.Type.IsUnary() ||
				comparison.Operand != nil ||
				comparison.ParameterName != ""
		}
	}
	valueWellFormed := func(value values.Value) bool {
		return selectSubsumptionValueTreeWellFormed(value)
	}

	switch typedPredicate := queryPredicate.(type) {
	case *predicates.ComparisonPredicate:
		if !valueWellFormed(typedPredicate.Operand) ||
			!comparisonWellFormed(typedPredicate.Comparison) {
			return false
		}
	case *predicates.ValuePredicate:
		if !valueWellFormed(typedPredicate.Value) {
			return false
		}
	case *predicates.ExistentialValuePredicate:
		if !valueWellFormed(typedPredicate.Value) ||
			!comparisonWellFormed(typedPredicate.Comparison) {
			return false
		}
	case *predicates.Placeholder:
		if !valueWellFormed(typedPredicate.GetValue()) ||
			typedPredicate.GetComparisonRange() == nil {
			return false
		}
		for _, comparison := range typedPredicate.GetComparisonRange().GetComparisons() {
			if comparison == nil || !comparisonWellFormed(*comparison) {
				return false
			}
		}
	case *predicates.PredicateWithValueAndRanges:
		if !valueWellFormed(typedPredicate.GetValue()) {
			return false
		}
		for _, rangeConstraint := range typedPredicate.GetRanges() {
			if rangeConstraint == nil {
				return false
			}
			for _, comparison := range rangeConstraint.GetComparisons() {
				if !comparisonWellFormed(comparison) {
					return false
				}
			}
		}
	}

	for _, child := range queryPredicate.Children() {
		if !selectSubsumptionImplicationPredicateWellFormed(child) {
			return false
		}
	}
	return true
}
