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

// ---------------------------------------------------------------------------
// incrementalValueMatcher
// ---------------------------------------------------------------------------

// incrementalValueMatcher tracks which candidate subtrees could
// structurally match a query value as we descend through the tree.
// It implements a lazy, narrowing search: at each level we filter the
// parent's matches to only those whose child at the descended ordinal
// also matches structurally (sans children).
//
// Ports Java's MaxMatchMap.IncrementalValueMatcher.
type incrementalValueMatcher struct {
	matchingCandidates []values.Value // lazily populated
	computed           bool
	computeFn          func() []values.Value
}

// anyMatches reports whether there are any candidate values that still
// potentially match.
func (m *incrementalValueMatcher) anyMatches() bool {
	return len(m.getMatchingCandidates()) > 0
}

func (m *incrementalValueMatcher) getMatchingCandidates() []values.Value {
	if !m.computed {
		m.matchingCandidates = m.computeFn()
		m.computed = true
	}
	return m.matchingCandidates
}

// initialMatcher creates a root-level matcher. It walks the candidate
// tree in pre-order, descending only into RecordConstructorValue nodes
// (the only "invertible" structure), and collects all reachable
// candidate values where equalsWithoutChildren(queryValue, candidateValue)
// is true.
func initialMatcher(queryValue, candidateRoot values.Value) *incrementalValueMatcher {
	return &incrementalValueMatcher{
		computeFn: func() []values.Value {
			var result []values.Value
			walkReachable(candidateRoot, func(cv values.Value) {
				if cv == candidateRoot {
					// At root level, QuantifiedRecordValue always matches.
					if _, ok := queryValue.(*values.QuantifiedRecordValue); ok {
						result = append(result, cv)
						return
					}
				}
				if values.EqualsWithoutChildren(queryValue, cv) {
					result = append(result, cv)
				}
			})
			return result
		},
	}
}

// descendMatcher creates a child-level matcher by filtering the
// parent's matching candidates: for each parent match, take the child
// at ordinal and check if it structurally equals (sans children) the
// child query value.
func descendMatcher(parent *incrementalValueMatcher, childQueryValue values.Value, ordinal int) *incrementalValueMatcher {
	return &incrementalValueMatcher{
		computeFn: func() []values.Value {
			var result []values.Value
			for _, parentCandidate := range parent.getMatchingCandidates() {
				children := parentCandidate.Children()
				if ordinal >= len(children) {
					continue
				}
				candidateChild := children[ordinal]
				if values.EqualsWithoutChildren(childQueryValue, candidateChild) {
					result = append(result, candidateChild)
				}
			}
			return result
		},
	}
}

// walkReachable walks the candidate value tree in pre-order, only
// descending into RecordConstructorValue nodes. This mirrors Java's
// preOrderIterable(v -> v instanceof RecordConstructorValue) — only
// "invertible" structures (record construction) are considered
// reachable from the root.
func walkReachable(v values.Value, visit func(values.Value)) {
	if v == nil {
		return
	}
	visit(v)
	// Only descend into RecordConstructorValue — other composite types
	// are "destructive" (arithmetic, etc.) and their children are not
	// reachable from the root.
	if _, ok := v.(*values.RecordConstructorValue); ok {
		for _, c := range v.Children() {
			walkReachable(c, visit)
		}
	}
}

// ---------------------------------------------------------------------------
// recurseQueryResultValue — the main recursive algorithm
// ---------------------------------------------------------------------------

// recurseQueryResultValue recursively finds maximal matches between a
// query Value subtree and the candidate Value tree. Returns the query
// Value variants with their matchResults, in the order they were found.
//
// Ports Java's MaxMatchMap.recurseQueryResultValue; expandValueForMatching
// ports its Simplification step's record expansion (fused paths are canonical).
func recurseQueryResultValue(
	currentQueryValue values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
	descendOrdinal int,
	parentMatchers []*incrementalValueMatcher,
	maxDepthBound int,
	memoMap map[values.Value]matchResults,
	inProgress map[values.Value]struct{},
	valueEquivalence ...ValueEquivalence,
) matchResults {
	if maxDepthBound == 0 {
		return matchResults{{value: currentQueryValue, result: notMatched()}}
	}

	localMatchers, anyParentsMatching := descendParentMatchers(parentMatchers, currentQueryValue, descendOrdinal)

	// Memoization: if no parent is matching and we already computed
	// this value, return the cached result.
	if !anyParentsMatching {
		if cached, ok := memoMap[currentQueryValue]; ok {
			return cached
		}
	}

	// Exact record-typed QOVs expand into record constructors whose resolved
	// field children are rooted at that same QOV. Following such a field's
	// child can therefore revisit a value that is already being explored on
	// this recursion path. Decline only that cyclic branch. This is deliberately
	// separate from memoMap: a cycle is not a completed negative result, and a
	// sibling reached under different parent matchers must still be explored.
	if _, active := inProgress[currentQueryValue]; active {
		return matchResults{{value: currentQueryValue, result: notMatched()}}
	}
	inProgress[currentQueryValue] = struct{}{}
	defer delete(inProgress, currentQueryValue)

	// Create a matcher for this level.
	currentMatcher := initialMatcher(currentQueryValue, candidateValue)
	localMatchers = append([]*incrementalValueMatcher{currentMatcher}, localMatchers...)
	isCurrentMatching := currentMatcher.anyMatches()

	// bestMatches tracks the best result we've found so far. When
	// no parent is matching we can prune aggressively (local decisions
	// only); otherwise we must keep all variants, in insertion order.
	acc := &matchAccumulator{
		isPruning:    !anyParentsMatching,
		bestMaxDepth: -1,
	}

	ve := firstValueEquivalence(valueEquivalence)

	children := currentQueryValue.Children()
	if len(children) == 0 {
		// Leaf value: compute directly.
		result := computeForCurrent(maxDepthBound, currentQueryValue, candidateValue,
			rangedOverAliases, nil, ve)
		acc.put(currentQueryValue, result)
	} else {
		// Try direct match if no parents are matching but current level
		// potentially matches. If successful, this is the maximum match
		// (no need to descend further).
		directMatchFound := false
		if !anyParentsMatching && isCurrentMatching {
			directMatchFound = putDirectMatch(acc, currentQueryValue, candidateValue, ve)
		}

		if !directMatchFound {
			recurseChildrenMatches(currentQueryValue, children, candidateValue, rangedOverAliases,
				localMatchers, maxDepthBound, memoMap, inProgress, acc, ve, valueEquivalence)
		}
	}

	// Try to expand the current query value into a more matchable shape
	// and recurse with the expanded version. Ports Java's
	// MaxMatchMapSimplificationRuleSet (ExpandRecordRule +
	// ExpandFusedFieldValueRule).
	if anyParentsMatching || acc.bestMaxDepth > 0 {
		for _, expanded := range expandValueForMatching(currentQueryValue) {
			expandedResults := recurseQueryResultValue(
				expanded, candidateValue, rangedOverAliases,
				descendOrdinal, parentMatchers, maxDepthBound, memoMap, inProgress,
				valueEquivalence...,
			)
			for _, entry := range expandedResults {
				acc.put(entry.value, entry.result)
			}
		}
	}

	results := acc.results(currentQueryValue)

	// Memoize if appropriate.
	if !anyParentsMatching {
		memoMap[currentQueryValue] = results
	}

	return results
}

// firstValueEquivalence is the optional leading ValueEquivalence, or nil.
func firstValueEquivalence(valueEquivalence []ValueEquivalence) ValueEquivalence {
	var ve ValueEquivalence
	if len(valueEquivalence) > 0 {
		ve = valueEquivalence[0]
	}
	return ve
}

// putDirectMatch records the direct match of the current value against the
// candidate, if there is one, and reports whether it did.
func putDirectMatch(
	acc *matchAccumulator,
	currentQueryValue values.Value,
	candidateValue values.Value,
	ve ValueEquivalence,
) bool {
	if matched, candidateMatch := findMatchingReachableCandidateWithEquivalence(
		currentQueryValue, candidateValue, ve); matched {
		vm := map[string]maxMatchEntry{
			values.ExplainValue(currentQueryValue): {
				queryValue:     currentQueryValue,
				candidateValue: candidateMatch,
			},
		}
		acc.put(currentQueryValue, matchResultOf(vm, 0))
		return true
	}
	return false
}

// descendParentMatchers descends all parent matchers into the current value
// and reports whether any parent still has potential matches in this subtree.
func descendParentMatchers(
	parentMatchers []*incrementalValueMatcher,
	currentQueryValue values.Value,
	descendOrdinal int,
) (localMatchers []*incrementalValueMatcher, anyParentsMatching bool) {
	// Descend all parent matchers and track whether any parent still
	// has potential matches in this subtree.
	if descendOrdinal >= 0 {
		localMatchers = make([]*incrementalValueMatcher, 0, len(parentMatchers)+1)
		for _, m := range parentMatchers {
			if m.anyMatches() {
				anyParentsMatching = true
			}
			descended := descendMatcher(m, currentQueryValue, descendOrdinal)
			localMatchers = append(localMatchers, descended)
		}
	} else {
		localMatchers = make([]*incrementalValueMatcher, 0, 1)
	}
	return localMatchers, anyParentsMatching
}

// matchAccumulator tracks the best result found so far for one recursion level.
type matchAccumulator struct {
	isPruning    bool
	bestValue    values.Value
	bestResult   matchResult
	bestMaxDepth int
	allResults   matchResults // used when !isPruning
}

func (m *matchAccumulator) put(v values.Value, r matchResult) {
	if m.isPruning {
		if m.bestMaxDepth == -1 || r.maxDepth < m.bestMaxDepth {
			m.bestValue = v
			m.bestResult = r
			m.bestMaxDepth = r.maxDepth
		}
	} else {
		if m.bestMaxDepth == -1 || r.maxDepth < m.bestMaxDepth {
			m.bestMaxDepth = r.maxDepth
		}
		m.allResults = m.allResults.put(v, r)
	}
}

func (m *matchAccumulator) results(currentQueryValue values.Value) matchResults {
	if m.bestMaxDepth == -1 {
		return matchResults{{value: currentQueryValue, result: notMatched()}}
	}
	if m.isPruning {
		return matchResults{{value: m.bestValue, result: m.bestResult}}
	}
	return m.allResults
}

// recurseChildrenMatches recurses into each child of the current value and
// records the cross-product of the children's results in acc.
func recurseChildrenMatches(
	currentQueryValue values.Value,
	children []values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
	localMatchers []*incrementalValueMatcher,
	maxDepthBound int,
	memoMap map[values.Value]matchResults,
	inProgress map[values.Value]struct{},
	acc *matchAccumulator,
	ve ValueEquivalence,
	valueEquivalence []ValueEquivalence,
) {
	// Compute the maxDepthBound for children recursion.
	childrenMaxDepthBound := maxDepthBound
	if maxDepthBound < math.MaxInt32 {
		anyLocalMatching := false
		for _, lm := range localMatchers {
			if lm.anyMatches() {
				anyLocalMatching = true
				break
			}
		}
		if !anyLocalMatching {
			childrenMaxDepthBound = maxDepthBound - 1
		} else {
			childrenMaxDepthBound = math.MaxInt32
		}
	}

	// Recurse into each child, collecting per-child results.
	childrenResults := make([][]matchResultEntry, len(children))
	for i, child := range children {
		childrenResults[i] = recurseQueryResultValue(
			child, candidateValue, rangedOverAliases,
			i, localMatchers, childrenMaxDepthBound, memoMap, inProgress,
			valueEquivalence...,
		)
	}

	// Cross-product of all children's results: for each
	// combination, reconstruct the parent with the variant
	// children and compute the parent-level result.
	crossProductChildren(childrenResults, func(combo []matchResultEntry) {
		areAllSame := true
		childValues := make([]values.Value, len(children))
		for i, entry := range combo {
			childValues[i] = entry.value
			if entry.value != children[i] {
				areAllSame = false
			}
		}

		var resultQueryValue values.Value
		if areAllSame {
			resultQueryValue = currentQueryValue
		} else {
			resultQueryValue = values.WithChildren(currentQueryValue, childValues)
			if resultQueryValue == nil {
				// The node cannot be rebuilt around this variant's children
				// (WithChildren fails closed with nil); the variant matches nothing.
				return
			}
		}

		// Build the children result entries in the format
		// computeForCurrent expects.
		childEntries := make([]matchResultEntry, len(combo))
		copy(childEntries, combo)

		result := computeForCurrent(maxDepthBound, resultQueryValue,
			candidateValue, rangedOverAliases, childEntries, ve)
		acc.put(resultQueryValue, result)
	})
}

// matchResultEntry pairs a Value variant with its matchResult.
type matchResultEntry struct {
	value  values.Value
	result matchResult
}

// matchResults is Java's LinkedHashMap<Value, MatchResult>, keyed by
// semanticEquals: a structurally equal put replaces the result in place.
type matchResults []matchResultEntry

func (m matchResults) put(v values.Value, r matchResult) matchResults {
	for i := range m {
		if values.ValuesStructurallyEqual(m[i].value, v) {
			m[i].result = r
			return m
		}
	}
	return append(m, matchResultEntry{value: v, result: r})
}

// crossProductChildren iterates over the Cartesian product of the
// per-child result lists and calls fn for each combination.
func crossProductChildren(childrenResults [][]matchResultEntry, fn func([]matchResultEntry)) {
	if len(childrenResults) == 0 {
		fn(nil)
		return
	}

	// Build lists for CrossProduct.
	lists := make([][]matchResultEntry, len(childrenResults))
	for i, entries := range childrenResults {
		if len(entries) == 0 {
			return // empty list → no cross product
		}
		lists[i] = entries
	}

	combos := CrossProduct(lists)
	for _, combo := range combos {
		fn(combo)
	}
}

// ---------------------------------------------------------------------------
// computeForCurrent
// ---------------------------------------------------------------------------

// computeForCurrent combines children's matchResults into a parent
// result. First tries a direct match of resultQueryValue against the
// candidate tree. If that fails, merges children's mappings with
// adjusted depth.
//
// Ports Java's MaxMatchMap.computeForCurrent.
func computeForCurrent(
	maxDepthBound int,
	resultQueryValue values.Value,
	candidateValue values.Value,
	rangedOverAliases map[values.CorrelationIdentifier]struct{},
	childEntries []matchResultEntry,
	ve ValueEquivalence,
) matchResult {
	// Try direct match at this level first.
	if matched, candidateMatch := findMatchingReachableCandidateWithEquivalence(
		resultQueryValue, candidateValue, ve); matched {
		vm := map[string]maxMatchEntry{
			values.ExplainValue(resultQueryValue): {
				queryValue:     resultQueryValue,
				candidateValue: candidateMatch,
			},
		}
		return matchResultOf(vm, 0)
	}

	// Merge children's results.
	mergedMap := make(map[string]maxMatchEntry)
	childrenMaxDepth := -1

	for _, entry := range childEntries {
		childValue := entry.value
		childResult := entry.result
		childValueMap := childResult.valueMap

		if len(childValueMap) == 0 {
			// Child has no matches. If the child references any
			// rangedOverAlias (i.e. is not constant), this is a failure.
			childCorrelated := values.GetCorrelatedToOfValue(childValue)
			referencesRanged := false
			for alias := range rangedOverAliases {
				if _, found := childCorrelated[alias]; found {
					referencesRanged = true
					break
				}
			}
			if referencesRanged {
				return notMatched()
			}
			// Child is constant w.r.t. rangedOverAliases.
			if childrenMaxDepth < 0 {
				childrenMaxDepth = 0
			}
		} else {
			if childResult.maxDepth > childrenMaxDepth {
				childrenMaxDepth = childResult.maxDepth
			}
		}

		// Branch-and-bound: if accumulated children depth already
		// exceeds what we need, bail out.
		if maxDepthBound < math.MaxInt32 && childrenMaxDepth >= 0 && maxDepthBound-1 < childrenMaxDepth {
			return notMatched()
		}

		for k, v := range childValueMap {
			mergedMap[k] = v
		}
	}

	if childrenMaxDepth == -1 {
		childrenMaxDepth = math.MaxInt32
	}

	resultDepth := childrenMaxDepth
	if resultDepth < math.MaxInt32 {
		resultDepth = childrenMaxDepth + 1
	}

	return matchResultOf(mergedMap, resultDepth)
}

// ---------------------------------------------------------------------------
// findMatchingReachableCandidateWithEquivalence
// ---------------------------------------------------------------------------

// findMatchingReachableCandidateWithEquivalence walks the candidate tree (only
// descending into RecordConstructorValue for reachability) and checks if any
// reachable subtree is structurally equal to queryValue, or equal via the
// ValueEquivalence (if provided). Returns (true, candidateValue) on match,
// (false, nil) otherwise. Ports Java's
// MaxMatchMap.findMatchingReachableCandidateValue.
func findMatchingReachableCandidateWithEquivalence(
	queryValue values.Value,
	candidateRoot values.Value,
	ve ValueEquivalence,
) (bool, values.Value) {
	var found bool
	var match values.Value

	walkReachable(candidateRoot, func(cv values.Value) {
		if found {
			return
		}
		if cv == candidateRoot {
			if _, ok := queryValue.(*values.QuantifiedRecordValue); ok {
				found = true
				match = cv
				return
			}
		}
		if valuesEqualWithEquivalence(queryValue, cv, ve) {
			found = true
			match = cv
		}
	})

	return found, match
}

// valuesEqualWithEquivalence checks structural equality first, then
// consults the ValueEquivalence if provided.
func valuesEqualWithEquivalence(a, b values.Value, ve ValueEquivalence) bool {
	if values.ValuesStructurallyEqual(a, b) {
		return true
	}
	if ve == nil {
		return false
	}
	return ve.IsDefinedEqual(a, b).Value
}

// ---------------------------------------------------------------------------
// Value expansion for matching (MaxMatchMapSimplificationRuleSet)
// ---------------------------------------------------------------------------

// expandValueForMatching generates alternative representations of a
// Value that are more matchable against candidate value trees. Ports
// Java's MaxMatchMapSimplificationRuleSet (ExpandRecordRule +
// ExpandFusedFieldValueRule).
func expandValueForMatching(v values.Value) []values.Value {
	var results []values.Value

	// ExpandRecordRule: if v has a Record result type and is NOT already
	// a RecordConstructorValue, expand it to
	// RCV(FV(v, field0), FV(v, field1), ...).
	if _, isRCV := v.(*values.RecordConstructorValue); !isRCV {
		if expanded := expandRecordValue(v); expanded != nil {
			results = append(results, expanded)
		}
	}

	// Java also expands fused paths into chained alternatives here. RFC-232
	// makes the Go representation canonical instead: both sides are one
	// QOV-rooted full path, so no alternate chained form can be admitted.

	return results
}

// expandRecordValue expands a non-RCV value with Record type into a
// RecordConstructorValue with FieldValue children. Ports Java's
// ExpandRecordRule.onMatch.
//
// Every produced FieldValue keeps v as its typed base and resolves its ordinal
// immediately. Unsupported computed-record roots decline the expansion.
func expandRecordValue(v values.Value) values.Value {
	typ := v.Type()
	if typ == nil {
		return nil
	}
	rt, ok := typ.(*values.RecordType)
	if !ok {
		return nil
	}
	if len(rt.Fields) == 0 {
		return nil
	}

	fields := make([]values.RecordConstructorField, len(rt.Fields))
	for i, f := range rt.Fields {
		fieldValue, err := values.ResolveFieldOrdinals(v, []int{i})
		if err != nil {
			return nil
		}
		fields[i] = values.RecordConstructorField{
			Name:  f.Name,
			Value: fieldValue,
		}
	}
	return &values.RecordConstructorValue{Fields: fields}
}
