// Portions derived from FoundationDB Record Layer (ComparisonRange.java,
// MatchInfo.java, ObjectValue.java, ValueCompensation.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

func pullUpAndMergeGroupByMappings(
	bindingAliasMap *AliasMap,
	children []quantifierPartialMatch,
	additional *GroupByMappings,
) (*GroupByMappings, bool) {
	if additional == nil {
		additional = EmptyGroupByMappings()
	}
	result := EmptyGroupByMappings()
	if !mergeGroupByMappingsChecked(result, additional) {
		return nil, false
	}

	for _, child := range children {
		if child.quantifier.Kind() != expressions.QuantifierForEach {
			continue
		}
		candidateAlias, ok := bindingAliasMap.GetTargetOrEmpty(
			child.quantifier.GetAlias(),
		)
		if !ok {
			return nil, false
		}
		pulled, ok := pullUpChildGroupByMappings(
			child.partialMatch,
			child.quantifier.GetAlias(),
			candidateAlias,
		)
		if !ok || !mergeGroupByMappingsChecked(result, pulled) {
			return nil, false
		}
	}
	return result, true
}

func pullUpChildGroupByMappings(
	partialMatch PartialMatch,
	queryAlias values.CorrelationIdentifier,
	candidateAlias values.CorrelationIdentifier,
) (*GroupByMappings, bool) {
	groupByMappings := partialMatch.GetMatchInfo().GetGroupByMappings()
	if groupByMappings == nil {
		return EmptyGroupByMappings(), true
	}
	if groupByMappings.MatchedGroupingsMap().Len() == 0 &&
		groupByMappings.MatchedAggregatesMap().Len() == 0 &&
		groupByMappings.UnmatchedAggregatesMap().Len() == 0 {
		// Java only dereferences the candidate member while iterating an
		// actual group mapping. Empty metadata is valid even when the
		// candidate reference has grown to several equivalent members.
		return EmptyGroupByMappings(), true
	}

	queryExpression := partialMatch.GetQueryExpression()
	if queryExpression == nil {
		return nil, false
	}
	queryResult := queryExpression.GetResultValue()
	queryExpressionCorrelations := expressions.GetCorrelatedToOfExpression(queryExpression)
	matchedQueryConstantAliases := intersectCorrelationSets(
		values.GetCorrelatedToOfValue(queryResult),
		queryExpressionCorrelations,
	)
	var candidateExpression expressions.RelationalExpression
	var candidateResult values.Value
	var candidateExpressionCorrelations map[values.CorrelationIdentifier]struct{}
	if groupByMappings.MatchedGroupingsMap().Len() > 0 ||
		groupByMappings.MatchedAggregatesMap().Len() > 0 {
		var single bool
		candidateExpression, single = onlyReferenceMember(
			partialMatch.GetCandidateRef(),
		)
		if !single {
			return nil, false
		}
		candidateResult = candidateExpression.GetResultValue()
		candidateExpressionCorrelations = expressions.GetCorrelatedToOfExpression(candidateExpression)
	}

	pull := &groupByChildPull{
		queryResult:                     queryResult,
		queryAlias:                      queryAlias,
		candidateResult:                 candidateResult,
		candidateAlias:                  candidateAlias,
		queryExpressionCorrelations:     queryExpressionCorrelations,
		matchedQueryConstantAliases:     matchedQueryConstantAliases,
		candidateExpressionCorrelations: candidateExpressionCorrelations,
	}

	unmatched, unpullableUnmatched, unmatchedCollision := pull.pullUnmatched(
		groupByMappings.UnmatchedAggregatesMap(),
	)
	if unmatchedCollision {
		return nil, false
	}
	if unpullableUnmatched {
		return EmptyGroupByMappings(), true
	}

	matchedGroupings, ok := pull.pullMatched(
		groupByMappings.MatchedGroupingsMap(),
	)
	if !ok {
		return nil, false
	}
	matchedAggregates, ok := pull.pullMatched(
		groupByMappings.MatchedAggregatesMap(),
	)
	if !ok {
		return nil, false
	}
	return NewGroupByMappings(
		matchedGroupings,
		matchedAggregates,
		unmatched,
	), true
}

// groupByChildPull carries the query/candidate context for pulling one child's
// group-by metadata up through its result values.
type groupByChildPull struct {
	queryResult                     values.Value
	queryAlias                      values.CorrelationIdentifier
	candidateResult                 values.Value
	candidateAlias                  values.CorrelationIdentifier
	queryExpressionCorrelations     map[values.CorrelationIdentifier]struct{}
	matchedQueryConstantAliases     map[values.CorrelationIdentifier]struct{}
	candidateExpressionCorrelations map[values.CorrelationIdentifier]struct{}
}

// pullMatched pulls every matched (query, candidate) value pair up.
func (p *groupByChildPull) pullMatched(
	input *BiMap[values.Value, values.Value],
) (*BiMap[values.Value, values.Value], bool) {
	output := NewValueBiMap()
	ok := true
	input.Range(func(queryValue, candidateValue values.Value) bool {
		pulledQuery, queryOK := pullUpGroupByValue(
			queryValue,
			p.queryResult,
			p.queryAlias,
			p.matchedQueryConstantAliases,
		)
		candidateConstantAliases := differenceCorrelationSets(
			values.GetCorrelatedToWithoutChildrenOfValue(candidateValue),
			p.candidateExpressionCorrelations,
		)
		pulledCandidate, candidateOK := pullUpGroupByValue(
			candidateValue,
			p.candidateResult,
			p.candidateAlias,
			candidateConstantAliases,
		)
		if !queryOK || !candidateOK {
			ok = false
			return false
		}
		if pulledQuery != nil && pulledCandidate != nil {
			ok = putValueBiMapChecked(
				output,
				pulledQuery,
				pulledCandidate,
			)
		}
		return ok
	})
	return output, ok
}

// pullUnmatched pulls every unmatched aggregate up; it reports whether one was
// unpullable (the child's mappings are then discarded) or collided (failure).
func (p *groupByChildPull) pullUnmatched(
	input *BiMap[values.CorrelationIdentifier, values.Value],
) (unmatched *BiMap[values.CorrelationIdentifier, values.Value], unpullableUnmatched bool, unmatchedCollision bool) {
	unmatched = NewCorrValueBiMap()
	unpullableUnmatched = false
	unmatchedCollision = false
	input.Range(
		func(alias values.CorrelationIdentifier, queryValue values.Value) bool {
			constantAliases := differenceCorrelationSets(
				values.GetCorrelatedToWithoutChildrenOfValue(queryValue),
				p.queryExpressionCorrelations,
			)
			pulledQuery, pullOK := pullUpGroupByValue(
				queryValue,
				p.queryResult,
				p.queryAlias,
				constantAliases,
			)
			if !pullOK {
				unmatchedCollision = true
				return false
			}
			if pulledQuery == nil {
				// Java discards this child's aggregate mappings if an
				// unmatched aggregate cannot be pulled through the result.
				unpullableUnmatched = true
				return false
			}
			if !putCorrelationValueBiMapChecked(
				unmatched,
				alias,
				pulledQuery,
			) {
				unmatchedCollision = true
				return false
			}
			return true
		},
	)
	return unmatched, unpullableUnmatched, unmatchedCollision
}

func copyCorrelationSet(
	input map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	result := make(map[values.CorrelationIdentifier]struct{}, len(input)+1)
	for alias := range input {
		result[alias] = struct{}{}
	}
	return result
}

func intersectCorrelationSets(
	left, right map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	result := make(map[values.CorrelationIdentifier]struct{})
	for alias := range left {
		if _, present := right[alias]; present {
			result[alias] = struct{}{}
		}
	}
	return result
}

func differenceCorrelationSets(
	left, right map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	result := make(map[values.CorrelationIdentifier]struct{})
	for alias := range left {
		if _, present := right[alias]; !present {
			result[alias] = struct{}{}
		}
	}
	return result
}

func correlationSetContainsAll(
	superset, subset map[values.CorrelationIdentifier]struct{},
) bool {
	for alias := range subset {
		if _, present := superset[alias]; !present {
			return false
		}
	}
	return true
}

func mergeGroupByMappingsChecked(
	target, source *GroupByMappings,
) bool {
	if target == nil || source == nil {
		return target == source
	}
	ok := true
	source.MatchedGroupingsMap().Range(func(k, v values.Value) bool {
		ok = putValueBiMapChecked(target.MatchedGroupingsMap(), k, v)
		return ok
	})
	if !ok {
		return false
	}
	source.MatchedAggregatesMap().Range(func(k, v values.Value) bool {
		ok = putValueBiMapChecked(target.MatchedAggregatesMap(), k, v)
		return ok
	})
	if !ok {
		return false
	}
	source.UnmatchedAggregatesMap().Range(
		func(k values.CorrelationIdentifier, v values.Value) bool {
			ok = putCorrelationValueBiMapChecked(
				target.UnmatchedAggregatesMap(),
				k,
				v,
			)
			return ok
		},
	)
	return ok
}

func putValueBiMapChecked(
	target *BiMap[values.Value, values.Value],
	key, value values.Value,
) bool {
	equivalent := false
	valid := true
	target.Range(func(existingKey, existingValue values.Value) bool {
		keysEqual := values.SemanticEqualsUnderAliasMap(
			existingKey,
			key,
			nil,
		)
		valuesEqual := values.SemanticEqualsUnderAliasMap(
			existingValue,
			value,
			nil,
		)
		if keysEqual || valuesEqual {
			valid = keysEqual && valuesEqual
			equivalent = valid
			return false
		}
		// BiMap stores by rendered strings. If that representation would
		// collide despite semantic inequality, fail closed before Put can
		// overwrite/drop a distinct mapping.
		if target.keyStr(existingKey) == target.keyStr(key) ||
			target.valStr(existingValue) == target.valStr(value) {
			valid = false
			return false
		}
		return true
	})
	if !valid || equivalent {
		return valid
	}
	target.Put(key, value)
	return true
}

func putCorrelationValueBiMapChecked(
	target *BiMap[values.CorrelationIdentifier, values.Value],
	key values.CorrelationIdentifier,
	value values.Value,
) bool {
	equivalent := false
	valid := true
	target.Range(func(
		existingKey values.CorrelationIdentifier,
		existingValue values.Value,
	) bool {
		keysEqual := existingKey == key
		valuesEqual := values.SemanticEqualsUnderAliasMap(
			existingValue,
			value,
			nil,
		)
		if keysEqual || valuesEqual {
			valid = keysEqual && valuesEqual
			equivalent = valid
			return false
		}
		if target.keyStr(existingKey) == target.keyStr(key) ||
			target.valStr(existingValue) == target.valStr(value) {
			valid = false
			return false
		}
		return true
	})
	if !valid || equivalent {
		return valid
	}
	target.Put(key, value)
	return true
}
