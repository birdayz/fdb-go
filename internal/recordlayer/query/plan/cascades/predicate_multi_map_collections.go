// Portions derived from FoundationDB Record Layer (PredicateMultiMap.java,
// PredicateMap.java, LinkedIdentityMap.java, ValuePredicate.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// PredicateMultiMap
// ---------------------------------------------------------------------------

// predicateEntry pairs a query predicate with its mappings, preserving
// insertion order.
type predicateEntry struct {
	predicate predicates.QueryPredicate
	mappings  []*PredicateMapping
}

// PredicateMultiMap maps query predicates to sets of candidate
// predicate mappings. Uses identity-based keying (pointer equality)
// for predicates, matching Java's LinkedIdentityMap semantics.
//
// The zero value is a valid, empty PredicateMultiMap.
//
// Ports Java's com.apple.foundationdb.record.query.plan.cascades.PredicateMultiMap.
type PredicateMultiMap struct {
	// entries preserves insertion order (like Java's
	// LinkedIdentityMap). Each entry holds a distinct query
	// predicate (by pointer identity) and its associated mappings.
	entries []*predicateEntry

	// index maps predicate pointer to index in entries for O(1)
	// lookup. Uses fmt.Sprintf("%p", pred) as key to achieve
	// identity semantics without requiring predicates to be
	// comparable by value.
	index map[string]int
}

// predicateKey returns the identity key for a predicate pointer.
func predicateKey(p predicates.QueryPredicate) string {
	return fmt.Sprintf("%p", p)
}

// Get returns the mappings for the given query predicate, or nil if
// the predicate is not in the map. Uses identity (pointer) equality.
func (m *PredicateMultiMap) Get(pred predicates.QueryPredicate) []*PredicateMapping {
	if m == nil || m.index == nil {
		return nil
	}
	idx, ok := m.index[predicateKey(pred)]
	if !ok {
		return nil
	}
	return m.entries[idx].mappings
}

// Entries returns all (predicate, mapping) pairs in insertion order.
// Each predicate may appear once; each entry may have multiple mappings.
func (m *PredicateMultiMap) Entries() []struct {
	Predicate predicates.QueryPredicate
	Mapping   *PredicateMapping
} {
	if m == nil {
		return nil
	}
	var result []struct {
		Predicate predicates.QueryPredicate
		Mapping   *PredicateMapping
	}
	for _, entry := range m.entries {
		for _, mapping := range entry.mappings {
			result = append(result, struct {
				Predicate predicates.QueryPredicate
				Mapping   *PredicateMapping
			}{
				Predicate: entry.predicate,
				Mapping:   mapping,
			})
		}
	}
	return result
}

// KeySet returns the distinct query predicates in insertion order.
func (m *PredicateMultiMap) KeySet() []predicates.QueryPredicate {
	if m == nil || len(m.entries) == 0 {
		return nil
	}
	result := make([]predicates.QueryPredicate, len(m.entries))
	for i, entry := range m.entries {
		result[i] = entry.predicate
	}
	return result
}

// Values returns all mappings across all predicates, in insertion order.
func (m *PredicateMultiMap) Values() []*PredicateMapping {
	if m == nil {
		return nil
	}
	var result []*PredicateMapping
	for _, entry := range m.entries {
		result = append(result, entry.mappings...)
	}
	return result
}

// Size returns the total number of mappings across all predicates.
func (m *PredicateMultiMap) Size() int {
	if m == nil {
		return 0
	}
	n := 0
	for _, entry := range m.entries {
		n += len(entry.mappings)
	}
	return n
}

// PredicateCount returns the number of distinct predicates in the map.
func (m *PredicateMultiMap) PredicateCount() int {
	if m == nil {
		return 0
	}
	return len(m.entries)
}

// ---------------------------------------------------------------------------
// PredicateMultiMapBuilder
// ---------------------------------------------------------------------------

// PredicateMultiMapBuilder builds a PredicateMultiMap.
// Ports Java's PredicateMultiMap.Builder.
type PredicateMultiMapBuilder struct {
	entries []*predicateEntry
	index   map[string]int
}

// NewPredicateMultiMapBuilder creates a new empty builder.
func NewPredicateMultiMapBuilder() *PredicateMultiMapBuilder {
	return &PredicateMultiMapBuilder{
		index: make(map[string]int),
	}
}

// Put adds a mapping for the given query predicate. Returns true if
// the mapping was actually added (not a duplicate).
func (b *PredicateMultiMapBuilder) Put(
	queryPredicate predicates.QueryPredicate,
	mapping *PredicateMapping,
) bool {
	key := predicateKey(queryPredicate)
	if idx, ok := b.index[key]; ok {
		// Check for duplicate mapping (identity).
		for _, existing := range b.entries[idx].mappings {
			if existing == mapping {
				return false
			}
		}
		b.entries[idx].mappings = append(b.entries[idx].mappings, mapping)
		return true
	}
	b.index[key] = len(b.entries)
	b.entries = append(b.entries, &predicateEntry{
		predicate: queryPredicate,
		mappings:  []*PredicateMapping{mapping},
	})
	return true
}

// PutAll adds all entries from an existing PredicateMultiMap. Returns
// true if any mapping was added.
func (b *PredicateMultiMapBuilder) PutAll(other *PredicateMultiMap) bool {
	if other == nil {
		return false
	}
	modified := false
	for _, entry := range other.entries {
		for _, mapping := range entry.mappings {
			if b.Put(entry.predicate, mapping) {
				modified = true
			}
		}
	}
	return modified
}

// PutAllMappings adds all mappings for a single query predicate.
// Returns true if any mapping was added.
func (b *PredicateMultiMapBuilder) PutAllMappings(
	queryPredicate predicates.QueryPredicate,
	mappings []*PredicateMapping,
) bool {
	modified := false
	for _, mapping := range mappings {
		if b.Put(queryPredicate, mapping) {
			modified = true
		}
	}
	return modified
}

// checkConflicts verifies that no candidate predicate is claimed by more
// than one query predicate — Java's PredicateMultiMap.checkConflicts, keyed
// by candidate identity — with ONE admitted shape Java never needs: a FOLD
// GROUP. Java folds every comparison on one column into a single sargable
// before matching, so one placeholder is only ever mapped by one query
// predicate. Go keeps one comparison per query predicate and folds at
// binding time (foldPlaceholderBindings), so the members of one fold are
// several query predicates mapping one placeholder, each carrying the SAME
// parameter alias and the SAME (pointer-identical) merged range. That shape
// is Java's one sargable spelled over Go's leaves and is admitted; two
// mappings of one candidate that differ in alias or range are still a
// conflict. Returns false on a conflict.
func (b *PredicateMultiMapBuilder) checkConflicts() bool {
	seen := make(map[string]*PredicateMapping)
	for _, entry := range b.entries {
		for _, mapping := range entry.mappings {
			key := predicateKey(mapping.GetCandidatePredicate())
			first, exists := seen[key]
			if !exists {
				seen[key] = mapping
				continue
			}
			if !mappingsFormFoldGroup(first, mapping) {
				return false
			}
		}
	}
	return true
}

// mappingsFormFoldGroup reports whether two mappings of one candidate
// placeholder are members of the same fold: both sargable on the same
// parameter alias with the same merged range object.
func mappingsFormFoldGroup(a, b *PredicateMapping) bool {
	if a.parameterAlias == nil || b.parameterAlias == nil ||
		*a.parameterAlias != *b.parameterAlias {
		return false
	}
	return a.comparisonRange != nil && a.comparisonRange == b.comparisonRange
}

// Build constructs the PredicateMultiMap. Panics if there are
// conflicts (a candidate predicate mapped from multiple query
// predicates). Mirrors Java's Builder.build().
func (b *PredicateMultiMapBuilder) Build() *PredicateMultiMap {
	if !b.checkConflicts() {
		panic("PredicateMultiMapBuilder.Build: conflicts in mapping")
	}
	return b.buildUnchecked()
}

// BuildMaybe constructs the PredicateMultiMap, returning nil if there
// are conflicts. Mirrors Java's Builder.buildMaybe().
func (b *PredicateMultiMapBuilder) BuildMaybe() *PredicateMultiMap {
	if !b.checkConflicts() {
		return nil
	}
	return b.buildUnchecked()
}

func (b *PredicateMultiMapBuilder) buildUnchecked() *PredicateMultiMap {
	// Defensive copy of entries.
	entries := make([]*predicateEntry, len(b.entries))
	idx := make(map[string]int, len(b.entries))
	for i, entry := range b.entries {
		mappings := make([]*PredicateMapping, len(entry.mappings))
		copy(mappings, entry.mappings)
		entries[i] = &predicateEntry{
			predicate: entry.predicate,
			mappings:  mappings,
		}
		idx[predicateKey(entry.predicate)] = i
	}
	return &PredicateMultiMap{
		entries: entries,
		index:   idx,
	}
}

// ---------------------------------------------------------------------------
// PredicateMap — single-mapping variant
// ---------------------------------------------------------------------------

// PredicateMap is a PredicateMultiMap that enforces the constraint
// that each query predicate maps to at most one candidate predicate
// mapping. Ports Java's PredicateMap.
type PredicateMap struct {
	PredicateMultiMap
}

// GetMappingOptional returns the single mapping for the given
// predicate, or nil/false if the predicate has no mapping or has more
// than one. Mirrors Java's PredicateMap.getMappingOptional().
func (m *PredicateMap) GetMappingOptional(pred predicates.QueryPredicate) (*PredicateMapping, bool) {
	mappings := m.Get(pred)
	if len(mappings) != 1 {
		return nil, false
	}
	return mappings[0], true
}

// EmptyPredicateMap returns an empty PredicateMap.
func EmptyPredicateMap() *PredicateMap {
	return &PredicateMap{}
}

// ---------------------------------------------------------------------------
// PredicateMapBuilder
// ---------------------------------------------------------------------------

// PredicateMapBuilder builds a PredicateMap, enforcing uniqueness.
// Ports Java's PredicateMap.Builder.
type PredicateMapBuilder struct {
	PredicateMultiMapBuilder
}

// NewPredicateMapBuilder creates a new empty PredicateMapBuilder.
func NewPredicateMapBuilder() *PredicateMapBuilder {
	return &PredicateMapBuilder{
		PredicateMultiMapBuilder: *NewPredicateMultiMapBuilder(),
	}
}

// checkUniqueness verifies that each query predicate maps to at most
// one candidate predicate mapping. If multiple mappings exist for a
// predicate, they must all be equivalent (same kind, alias, range,
// constraint, and semantically equal candidate predicates). Non-
// equivalent duplicates cause the check to fail.
//
// Mirrors Java's PredicateMap.checkUniqueness().
func (b *PredicateMapBuilder) checkUniqueness() bool {
	for _, entry := range b.entries {
		if len(entry.mappings) <= 1 {
			continue
		}
		first := entry.mappings[0]
		for _, other := range entry.mappings[1:] {
			if !predicateMappingsEquivalent(first, other) {
				return false
			}
		}
		// Deduplicate to first.
		entry.mappings = entry.mappings[:1]
	}
	return true
}

// predicateMappingsEquivalent checks whether two predicate mappings
// are equivalent. Mirrors Java's PredicateMap.mappingsAreEquivalent().
func predicateMappingsEquivalent(a, b *PredicateMapping) bool {
	if a.GetMappingKind() != b.GetMappingKind() {
		return false
	}
	// Compare parameter aliases.
	if (a.parameterAlias == nil) != (b.parameterAlias == nil) {
		return false
	}
	if a.parameterAlias != nil && *a.parameterAlias != *b.parameterAlias {
		return false
	}
	// Compare comparison ranges by pointer — nil means absent.
	if (a.comparisonRange == nil) != (b.comparisonRange == nil) {
		return false
	}
	// Compare constraints by pointer — nil means absent.
	if (a.constraint == nil) != (b.constraint == nil) {
		return false
	}
	cp1 := a.GetCandidatePredicate()
	cp2 := b.GetCandidatePredicate()
	if cp1 == nil || cp2 == nil {
		return cp1 == cp2
	}
	return predicates.StructurallyEqual(cp1, cp2)
}

// Build constructs the PredicateMap. Panics if there are conflicts or
// non-unique mappings.
func (b *PredicateMapBuilder) Build() *PredicateMap {
	if !b.checkConflicts() {
		panic("PredicateMapBuilder.Build: conflicts in mapping")
	}
	if !b.checkUniqueness() {
		panic("PredicateMapBuilder.Build: non-unique mappings")
	}
	return &PredicateMap{
		PredicateMultiMap: *b.buildUnchecked(),
	}
}

// BuildMaybe constructs the PredicateMap, returning nil if there are
// conflicts or non-unique mappings.
func (b *PredicateMapBuilder) BuildMaybe() *PredicateMap {
	if !b.checkConflicts() {
		return nil
	}
	if !b.checkUniqueness() {
		return nil
	}
	return &PredicateMap{
		PredicateMultiMap: *b.buildUnchecked(),
	}
}

// ---------------------------------------------------------------------------
// Amend helpers — ports Java's replaceNewlyMatchedValues and checks
// ---------------------------------------------------------------------------

// replaceUnmatchedAggregateValues walks a Value tree and replaces
// UnmatchedAggregateValue markers with the corresponding matched
// aggregate value. Ports Java's
// PredicateMultiMap.replaceNewlyMatchedValues.
func replaceUnmatchedAggregateValues(
	unmatchedAggregateMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggregateMap map[values.Value]values.Value,
	rootValue values.Value,
) values.Value {
	if rootValue == nil {
		return nil
	}
	return values.Replace(rootValue, func(v values.Value) values.Value {
		uav, ok := v.(*values.UnmatchedAggregateValue)
		if !ok {
			return v
		}
		queryValue, found := unmatchedAggregateMap.Get(uav.UnmatchedID)
		if !found {
			return v
		}
		if translated, ok := amendedMatchedAggregateMap[queryValue]; ok {
			return translated
		}
		return v
	})
}

// replacePredicateValues delegates to the exported predicates.ReplaceValues —
// the walk lives there so the translator can bake gated-join leg references
// with the identical spine: single source, no rule-vs-seed drift.
func replacePredicateValues(p predicates.QueryPredicate, fn func(values.Value) values.Value) predicates.QueryPredicate {
	return predicates.ReplaceValues(p, fn)
}

// predicateContainsUncompensatableValues reports whether a predicate
// contains UnmatchedAggregateValue or IndexOnlyValue markers in its
// value trees. Ports Java's predicateContainsUncompensatableValues.
//
// Java dispatches on the PredicateWithValue / PredicateWithComparisons
// INTERFACES; Go switches on the two concrete query-predicate types that carry a
// value or comparison — ComparisonPredicate (Java ValuePredicate's value +
// comparison) and ValuePredicate — descending And/Or/Not via WalkPredicate. This
// is exhaustive for the predicates that actually reach this gate: it is only ever
// called on QUERY predicates (residual query preds in rule_match_intermediate /
// the amended query pred), which the SQL translator builds exclusively from
// Comparison/Value/And/Or/Not/Constant nodes. Java's other PredicateWithValue
// implementors — PredicateWithValueAndRanges and Placeholder — are CANDIDATE-side
// / matching constructs (PredicateWithValueAndRanges is never even constructed in
// the Go port) and never flow in; ExistentialValuePredicate's value is always a
// QuantifiedObjectValue and its comparison a NullComparison, so it carries no
// uncompensatable value and the false default matches Java. (Verified during the
// RFC-153 bug-hunt: this is not the fail-open gate it superficially resembles.)
func predicateContainsUncompensatableValues(p predicates.QueryPredicate) bool {
	found := false
	predicates.WalkPredicate(p, func(node predicates.QueryPredicate) bool {
		if found {
			return false
		}
		switch pred := node.(type) {
		case *predicates.ComparisonPredicate:
			if valueContainsUncompensatable(pred.Operand) {
				found = true
				return false
			}
			if pred.Comparison.Operand != nil && valueContainsUncompensatable(pred.Comparison.Operand) {
				found = true
				return false
			}
		case *predicates.ValuePredicate:
			if valueContainsUncompensatable(pred.Value) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// valueContainsUncompensatable reports whether a Value tree contains an
// index-only value (Java's Value.IndexOnlyValue marker) or an
// UnmatchedAggregateValue — values that can only be produced by an index scan
// and so cannot be evaluated as a residual filter on a base-record scan.
// Mirrors Java's predicateContainsUncompensatableValues: any IsIndexOnly value
// (IndexOnlyAggregateValue, RowNumberValue, the metric-specific
// DistanceRowNumberValues) makes the predicate uncompensatable, so a candidate
// that would leave it as a residual forms an impossible match and is discarded.
func valueContainsUncompensatable(v values.Value) bool {
	found := false
	values.WalkValue(v, func(node values.Value) bool {
		if found {
			return false
		}
		if values.IsIndexOnly(node) {
			found = true
			return false
		}
		if _, ok := node.(*values.UnmatchedAggregateValue); ok {
			found = true
			return false
		}
		return true
	})
	return found
}
