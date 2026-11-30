// Portions derived from FoundationDB Record Layer (Compensation.java,
// LinkedIdentitySet.java, LinkedIdentityMap.java, TranslationMap.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// Placeholder types for ForMatch dependencies
// ---------------------------------------------------------------------------

// PredicateCompensationMap maps query predicates to compensation
// functions using identity-based keying (pointer equality).
// Ports Java's LinkedIdentityMap<QueryPredicate, PredicateCompensationFunction>.
type PredicateCompensationMap struct {
	keys   []predicates.QueryPredicate
	values []PredicateCompensationFunc
}

// NewPredicateCompensationMap creates a PredicateCompensationMap from
// parallel slices of predicates and compensation functions.
func NewPredicateCompensationMap(keys []predicates.QueryPredicate, vals []PredicateCompensationFunc) *PredicateCompensationMap {
	if len(keys) != len(vals) {
		panic("NewPredicateCompensationMap: keys and values must have same length")
	}
	k := make([]predicates.QueryPredicate, len(keys))
	copy(k, keys)
	v := make([]PredicateCompensationFunc, len(vals))
	copy(v, vals)
	return &PredicateCompensationMap{keys: k, values: v}
}

// EmptyPredicateCompensationMap returns an empty predicate
// compensation map.
func EmptyPredicateCompensationMap() *PredicateCompensationMap {
	return &PredicateCompensationMap{}
}

// StubPredicateCompensationMap creates a PredicateCompensationMap with
// N no-op entries. Used by tests that need a non-empty map to drive
// IsNeeded/IsNeededForFiltering without real predicate content.
func StubPredicateCompensationMap(n int) *PredicateCompensationMap {
	if n <= 0 {
		return EmptyPredicateCompensationMap()
	}
	keys := make([]predicates.QueryPredicate, n)
	vals := make([]PredicateCompensationFunc, n)
	for i := 0; i < n; i++ {
		keys[i] = predicates.NewConstantPredicate(predicates.TriTrue)
		vals[i] = NoPredicateCompensationNeeded()
	}
	return &PredicateCompensationMap{keys: keys, values: vals}
}

// Get returns the compensation function for the given predicate key
// using identity (pointer) comparison. Returns nil if not found.
// Mirrors Java's LinkedIdentityMap.get().
func (m *PredicateCompensationMap) Get(key predicates.QueryPredicate) PredicateCompensationFunc {
	if m == nil {
		return nil
	}
	for i, k := range m.keys {
		if k == key { // pointer identity
			return m.values[i]
		}
	}
	return nil
}

// IsEmpty reports whether the map has no entries.
func (m *PredicateCompensationMap) IsEmpty() bool {
	return m == nil || len(m.keys) == 0
}

// Len returns the number of entries in the map.
func (m *PredicateCompensationMap) Len() int {
	if m == nil {
		return 0
	}
	return len(m.keys)
}

// Entries returns the predicate→compensation pairs in insertion order.
func (m *PredicateCompensationMap) Entries() ([]predicates.QueryPredicate, []PredicateCompensationFunc) {
	if m == nil {
		return nil, nil
	}
	return m.keys, m.values
}

// ApplyCompensations applies all compensation functions in this map
// via the given translation map and returns the collected residual
// predicates. Ports the iteration in Java's ForMatch.apply().
// The bool is false when any single compensation could not be expressed; see
// PredicateCompensationFunc.ApplyCompensationForPredicate for why a partial
// answer is not an acceptable substitute.
func (m *PredicateCompensationMap) ApplyCompensations(tm TranslationMap) ([]predicates.QueryPredicate, bool) {
	if m == nil {
		return nil, true
	}
	var result []predicates.QueryPredicate
	for _, fn := range m.values {
		applied, ok := fn.ApplyCompensationForPredicate(tm)
		if !ok {
			return nil, false
		}
		result = append(result, applied...)
	}
	return result, true
}

// Amend creates a new PredicateCompensationMap with all compensation
// functions amended. Ports the amend loop in Java's
// Compensation.ForMatch.intersect.
func (m *PredicateCompensationMap) Amend(
	unmatchedAggregateMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggregateMap map[values.Value]values.Value,
) *PredicateCompensationMap {
	if m == nil || len(m.keys) == 0 {
		return m
	}
	newVals := make([]PredicateCompensationFunc, len(m.values))
	for i, fn := range m.values {
		newVals[i] = fn.Amend(unmatchedAggregateMap, amendedMatchedAggregateMap)
	}
	newKeys := make([]predicates.QueryPredicate, len(m.keys))
	copy(newKeys, m.keys)
	return &PredicateCompensationMap{keys: newKeys, values: newVals}
}

// ResultCompensationFunction handles final result shape
// transformation. Ports Java's
// PredicateMultiMap.ResultCompensationFunction.
type ResultCompensationFunction struct {
	needed     bool
	impossible bool
	resultVal  values.Value
}

// NoResultCompensation returns a ResultCompensationFunction that
// indicates no result compensation is needed. Mirrors Java's
// ResultCompensationFunction.noCompensationNeeded().
func NoResultCompensation() *ResultCompensationFunction {
	return &ResultCompensationFunction{needed: false}
}

// NewResultCompensationFunction creates a ResultCompensationFunction.
func NewResultCompensationFunction(needed bool) *ResultCompensationFunction {
	return &ResultCompensationFunction{needed: needed}
}

// unionResultCompensation combines the two legs' result-compensation functions
// for a ForMatchCompensation.Union, mirroring Java Compensation.java:617-624:
//   - neither needed → no result compensation;
//   - BOTH needed → either serves (the legs share the result shape); Java picks
//     the first after Verify.verify asserts both;
//   - exactly one needed → the invariant Java asserts against. Return ok=false
//     so the caller declines the union (ImpossibleCompensation) instead of
//     silently emitting the wrong output shape — the fix for RFC-189 C3
//     (finding 12c). Fail-closed rather than panic (library code never panics).
func unionResultCompensation(rcf, otherRcf *ResultCompensationFunction) (*ResultCompensationFunction, bool) {
	switch {
	case !rcf.IsNeeded() && !otherRcf.IsNeeded():
		return NoResultCompensation(), true
	case rcf.IsNeeded() && otherRcf.IsNeeded():
		return rcf, true
	default:
		return nil, false
	}
}

// ResultCompensationOfValue creates a ResultCompensationFunction from
// a result Value. When applied, it translates the value through the
// translation map. Ports Java's ResultCompensationFunction.ofValue.
func ResultCompensationOfValue(v values.Value) *ResultCompensationFunction {
	return &ResultCompensationFunction{
		needed:     true,
		impossible: valueContainsUnmatchedAggregates(v),
		resultVal:  v,
	}
}

// valueContainsUnmatchedAggregates reports whether a Value tree
// contains any UnmatchedAggregateValue nodes. Ports Java's
// ResultCompensationFunction.valueContainsUnmatchedValues.
func valueContainsUnmatchedAggregates(v values.Value) bool {
	if v == nil {
		return false
	}
	found := false
	values.WalkValue(v, func(node values.Value) bool {
		if _, ok := node.(*values.UnmatchedAggregateValue); ok {
			found = true
			return false
		}
		return !found
	})
	return found
}

// NewImpossibleResultCompensation creates a ResultCompensationFunction
// that is both needed and impossible.
func NewImpossibleResultCompensation() *ResultCompensationFunction {
	return &ResultCompensationFunction{needed: true, impossible: true}
}

// IsNeeded reports whether result compensation must be applied.
func (f *ResultCompensationFunction) IsNeeded() bool {
	return f != nil && f.needed
}

// IsImpossible reports whether result compensation is impossible.
func (f *ResultCompensationFunction) IsImpossible() bool {
	return f != nil && f.impossible
}

// Amend recreates the result compensation function with updated
// aggregate value mappings. Ports Java's
// ResultCompensationFunction.amend.
func (f *ResultCompensationFunction) Amend(
	unmatchedAggregateMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggregateMap map[values.Value]values.Value,
) *ResultCompensationFunction {
	if f == nil || !f.needed {
		return f
	}
	if f.resultVal == nil {
		return f
	}
	amended := replaceUnmatchedAggregateValues(
		unmatchedAggregateMap, amendedMatchedAggregateMap, f.resultVal)
	return ResultCompensationOfValue(amended)
}

// ApplyCompensationForResult applies this compensation by translating
// the result value through the translation map. Returns the
// compensated result value.
// Ports Java's ResultCompensationFunction.applyCompensationForResult.
func (f *ResultCompensationFunction) ApplyCompensationForResult(tm TranslationMap) values.Value {
	if f == nil || f.resultVal == nil {
		return nil
	}
	if tm == nil || tm.DefinesOnlyIdentities() {
		return f.resultVal
	}
	// A failed translation returns nil, which this function's sole caller
	// already reads as "cannot compensate" and declines on.
	translated, _ := translateValueCorrelations(f.resultVal, tm)
	return translated
}
