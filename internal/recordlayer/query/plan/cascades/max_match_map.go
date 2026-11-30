// Portions derived from FoundationDB Record Layer (MaxMatchMap.java,
// MaxMatchMapSimplificationRuleSet.java, ExpandRecordRule.java,
// RecordConstructorValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// MaxMatchMap represents the maximum matching between query and
// candidate Value subtrees. Each entry maps a query sub-value to a
// candidate sub-value (keyed by ExplainValue for structural equality,
// matching Java's BiMap approach).
//
// Ports Java's
// com.apple.foundationdb.record.query.plan.cascades.values.translation.MaxMatchMap.
type MaxMatchMap struct {
	mapping           map[string]maxMatchEntry // ExplainValue(queryValue) → entry
	queryValue        values.Value
	candidateValue    values.Value
	rangedOverAliases map[values.CorrelationIdentifier]struct{}
}

// maxMatchEntry holds both the query and candidate values for a single
// mapping entry.
type maxMatchEntry struct {
	queryValue     values.Value
	candidateValue values.Value
}

// matchResult captures the result of matching a query subtree variant
// to the candidate. valueMap holds the correspondences found, maxDepth
// measures match quality (0 = perfect match at current level,
// math.MaxInt32 = not matched).
//
// Ports Java's MaxMatchMap.MatchResult.
type matchResult struct {
	valueMap map[string]maxMatchEntry
	maxDepth int
}

// notMatched returns a sentinel matchResult indicating failure.
func notMatched() matchResult {
	return matchResult{
		valueMap: nil,
		maxDepth: math.MaxInt32,
	}
}

// isMatched reports whether this result represents a successful match.
func (r matchResult) isMatched() bool {
	return r.maxDepth < math.MaxInt32
}

// matchResultOf constructs a successful matchResult.
func matchResultOf(vm map[string]maxMatchEntry, maxDepth int) matchResult {
	return matchResult{valueMap: vm, maxDepth: maxDepth}
}

// ---------------------------------------------------------------------------
// ComputeMaxMatchMap — entry point
// ---------------------------------------------------------------------------

// ComputeMaxMatchMap creates a MaxMatchMap by finding the maximum
// matching between query and candidate value trees.
//
// Ports Java's MaxMatchMap.compute.
func ComputeMaxMatchMap(
	queryValue values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
) *MaxMatchMap {
	return ComputeMaxMatchMapWithEquivalence(queryValue, candidateValue, rangedOverAliases, nil)
}

// ComputeMaxMatchMapWithEquivalence is like ComputeMaxMatchMap but
// accepts an optional ValueEquivalence for cross-alias matching. When
// structural equality fails, the ValueEquivalence is consulted to
// determine whether two values should be considered equal.
//
// Ports Java's MaxMatchMap.compute(queryValue, candidateValue,
// rangedOverAliases, valueEquivalence).
func ComputeMaxMatchMapWithEquivalence(
	queryValue values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
	valueEquivalence ValueEquivalence,
) *MaxMatchMap {
	if rangedOverAliases == nil {
		rangedOverAliases = map[values.CorrelationIdentifier]struct{}{}
	}

	if queryValue == nil || candidateValue == nil {
		return &MaxMatchMap{
			mapping:           make(map[string]maxMatchEntry),
			queryValue:        queryValue,
			candidateValue:    candidateValue,
			rangedOverAliases: rangedOverAliases,
		}
	}

	// Short-circuit: if the candidate is a QOV over the single
	// rangedOverAlias and the query references that alias, the entire
	// candidate is the match.
	if sc := shortCircuitMaybe(queryValue, candidateValue, rangedOverAliases); sc != nil {
		return sc
	}

	// Run the recursive matching algorithm.
	matchers := make([]*incrementalValueMatcher, 0, 8)
	memoMap := make(map[values.Value]matchResults) // identity-keyed in Go via pointer
	inProgress := make(map[values.Value]struct{})
	var veArgs []ValueEquivalence
	if valueEquivalence != nil {
		veArgs = []ValueEquivalence{valueEquivalence}
	}
	results := recurseQueryResultValue(
		queryValue, candidateValue, rangedOverAliases,
		-1, matchers, math.MaxInt32, memoMap, inProgress,
		veArgs...,
	)

	// Pick the result with the minimum maxDepth; the first one wins a tie.
	var bestMapping map[string]maxMatchEntry
	var bestQueryValue values.Value
	bestMaxDepth := math.MaxInt32
	for _, entry := range results {
		if entry.result.maxDepth < bestMaxDepth {
			bestMapping = entry.result.valueMap
			bestQueryValue = entry.value
			bestMaxDepth = entry.result.maxDepth
		}
	}

	if bestMapping == nil {
		bestMapping = make(map[string]maxMatchEntry)
		bestQueryValue = queryValue
	}

	return &MaxMatchMap{
		mapping:           bestMapping,
		queryValue:        bestQueryValue,
		candidateValue:    candidateValue,
		rangedOverAliases: rangedOverAliases,
	}
}

// shortCircuitMaybe attempts to short-circuit matching when the
// candidate is a simple QuantifiedObjectValue over the single
// rangedOverAlias. In that case the entire candidate IS the flowing
// row, so any query that references that alias is trivially matched.
//
// Ports Java's MaxMatchMap.shortCircuitMaybe.
func shortCircuitMaybe(
	queryValue values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
) *MaxMatchMap {
	if len(rangedOverAliases) != 1 {
		return nil
	}

	// Extract the single alias.
	var singularAlias values.CorrelationIdentifier
	for a := range rangedOverAliases {
		singularAlias = a
	}

	qov, ok := values.AsQuantifiedObjectValue(candidateValue)
	if !ok || qov.Correlation() != singularAlias {
		return nil
	}

	// Query must reference the alias.
	correlated := values.GetCorrelatedToOfValue(queryValue)
	if _, found := correlated[singularAlias]; !found {
		return nil
	}

	// Ensure no QuantifiedRecordValue lurks in the query (Java checks
	// for non-QOV QuantifiedValue instances).
	hasNonQOV := false
	values.WalkValue(queryValue, func(v values.Value) bool {
		if _, isQRV := v.(*values.QuantifiedRecordValue); isQRV {
			hasNonQOV = true
			return false
		}
		return true
	})
	if hasNonQOV {
		return nil
	}

	// Build identity mapping: candidateValue → candidateValue.
	key := values.ExplainValue(candidateValue)
	mapping := map[string]maxMatchEntry{
		key: {queryValue: candidateValue, candidateValue: candidateValue},
	}
	return &MaxMatchMap{
		mapping:           mapping,
		queryValue:        queryValue,
		candidateValue:    candidateValue,
		rangedOverAliases: rangedOverAliases,
	}
}

// ---------------------------------------------------------------------------
// NewMaxMatchMap
// ---------------------------------------------------------------------------

// NewMaxMatchMap constructs a MaxMatchMap from a pre-built mapping.
// The mapping is defensively copied. Retained for backwards
// compatibility with existing call sites.
func NewMaxMatchMap(
	mapping map[values.Value]values.Value,
	queryValue values.Value,
	candidateValue values.Value,
) *MaxMatchMap {
	m := make(map[string]maxMatchEntry, len(mapping))
	for k, v := range mapping {
		key := values.ExplainValue(k)
		m[key] = maxMatchEntry{
			queryValue:     k,
			candidateValue: v,
		}
	}
	return &MaxMatchMap{
		mapping:           m,
		queryValue:        queryValue,
		candidateValue:    candidateValue,
		rangedOverAliases: map[values.CorrelationIdentifier]struct{}{},
	}
}

// ---------------------------------------------------------------------------
// MaxMatchMap methods (unchanged from original)
// ---------------------------------------------------------------------------

// GetMap returns the value-to-value mapping in the legacy format
// (map[values.Value]values.Value). This is the query→candidate
// direction.
func (m *MaxMatchMap) GetMap() map[values.Value]values.Value {
	out := make(map[values.Value]values.Value, len(m.mapping))
	for _, entry := range m.mapping {
		out[entry.queryValue] = entry.candidateValue
	}
	return out
}

// GetQueryValue returns the root query value.
func (m *MaxMatchMap) GetQueryValue() values.Value { return m.queryValue }

// GetCandidateValue returns the root candidate value.
func (m *MaxMatchMap) GetCandidateValue() values.Value { return m.candidateValue }

// Size returns the number of entries in the mapping.
func (m *MaxMatchMap) Size() int { return len(m.mapping) }

// TranslateQueryValueMaybe translates the query value so that it can
// be expressed in terms of candidateAlias.
//
// For the identity case (query == candidate structurally, single
// mapping entry), returns a QuantifiedObjectValue(candidateAlias).
//
// For non-identity mappings, uses values.Replace to substitute each
// mapped query subtree with a pulled-up reference through
// candidateAlias, then validates that no rangedOverAliases remain in
// the result.
//
// Returns nil if the translation fails.
//
// Ports Java's MaxMatchMap.translateQueryValueMaybe.
func (m *MaxMatchMap) TranslateQueryValueMaybe(
	candidateAlias values.CorrelationIdentifier,
) values.Value {
	if m.queryValue == nil {
		return nil
	}

	// Build substitution map: ExplainValue(query subtree) → pulled-up value.
	substitutions := make(map[string]values.Value, len(m.mapping))
	for key, entry := range m.mapping {
		// Pull up each candidate PART relative to the ROOT candidate value
		// (Java MaxMatchMap.translateQueryValueMaybe: candidateValue.pullUp(
		// mapping.values(), …)) — NOT against itself. A self-pull-up
		// (PullUpValue(part, part, alias)) collapses every part to QOV(alias)
		// via case-1 self-equality, so a multi-field covering-index
		// RecordConstructor result value mis-projects (every column becomes the
		// whole record / a wrong column). The identity case (part == root) still
		// resolves to QOV(alias) here via that same case-1, so it is unchanged.
		pulledUp, err := values.PullUpValue(entry.candidateValue, m.candidateValue, candidateAlias)
		if err != nil || pulledUp == nil {
			// Java returns Optional.empty() when a part cannot be pulled up
			// against the root — no QOV fallback. Fail the whole translation
			// (fail-closed); a translate that can't express a part must fail,
			// not silently emit QOV(alias).
			return nil
		}
		substitutions[key] = pulledUp
	}

	// Replace mapped subtrees in the query value tree.
	result := values.Replace(m.queryValue, func(v values.Value) values.Value {
		key := values.ExplainValue(v)
		if replacement, ok := substitutions[key]; ok {
			return replacement
		}
		return v
	})

	if result == nil {
		return nil
	}

	// Validate: remaining correlations should not include rangedOverAliases.
	if len(m.rangedOverAliases) > 0 {
		remaining := values.GetCorrelatedToOfValue(result)
		for alias := range m.rangedOverAliases {
			if _, found := remaining[alias]; found {
				return nil
			}
		}
	}

	return result
}

// PullUpMaybe creates a TranslationMap that translates queryAlias
// references to the query value expressed through candidateAlias.
//
// Returns (translationMap, true) on success, (nil, false) on failure.
//
// Ports Java's MaxMatchMap.pullUpMaybe.
func (m *MaxMatchMap) PullUpMaybe(
	queryAlias values.CorrelationIdentifier,
	candidateAlias values.CorrelationIdentifier,
) (*RegularTranslationMap, bool) {
	translated := m.TranslateQueryValueMaybe(candidateAlias)
	if translated == nil {
		return nil, false
	}

	// Build a TranslationMap: When(queryAlias).Then(fn that returns
	// the translated value for any leaf referencing queryAlias).
	b := NewTranslationMapBuilder()
	capturedValue := translated // capture for closure
	b.When(queryAlias).Then(func(_ values.CorrelationIdentifier, _ values.LeafValue) values.Value {
		return capturedValue
	})
	return b.Build(), true
}

// AdjustMaybe adjusts this MaxMatchMap through an upper candidate
// level. It translates the query value through upperCandidateAlias,
// then re-computes a MaxMatchMap against upperCandidateResultValue.
//
// Returns (adjustedMap, true) on success, (nil, false) on failure.
//
// Ports Java's MaxMatchMap.adjustMaybe.
func (m *MaxMatchMap) AdjustMaybe(
	upperCandidateAlias values.CorrelationIdentifier,
	upperCandidateResultValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
) (*MaxMatchMap, bool) {
	translated := m.TranslateQueryValueMaybe(upperCandidateAlias)
	if translated == nil {
		return nil, false
	}

	result := ComputeMaxMatchMap(translated, upperCandidateResultValue, rangedOverAliases)
	return result, true
}
