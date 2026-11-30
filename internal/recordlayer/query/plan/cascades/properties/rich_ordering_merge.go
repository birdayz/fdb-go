// Portions derived from FoundationDB Record Layer (Ordering.java,
// OrderingPart.java, AbstractDataAccessRule.java, EvaluationContext.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package properties

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/combinatorics"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// OrderingMergeKind determines the semantics of merging two orderings.
type OrderingMergeKind int

const (
	OrderingMergeUnion OrderingMergeKind = iota
	OrderingMergeIntersection
)

// ConcatOrderings concatenates two orderings using proper partial-order
// semantics. The maximum elements of the left ordering become dependencies
// of the minimum elements of the right ordering (for non-fixed keys).
func ConcatOrderings(outer, inner *RichOrdering) *RichOrdering {
	if outer == nil || inner == nil {
		panic("ConcatOrderings: both orderings are required")
	}
	if !outer.IsDistinct() {
		panic("ConcatOrderings: outer ordering must be distinct")
	}

	bm := make(map[values.Value][]OrderingBinding, len(outer.bindingMap)+len(inner.bindingMap))
	for k, v := range outer.bindingMap {
		bm[k] = append([]OrderingBinding{}, v...)
	}
	for k, v := range inner.bindingMap {
		if _, exists := bm[k]; !exists {
			bm[k] = append([]OrderingBinding{}, v...)
		}
	}

	outerKeySet := make(map[string]struct{}, len(outer.keys))
	for _, k := range outer.keys {
		outerKeySet[values.ExplainValue(k)] = struct{}{}
	}

	keys := make([]values.Value, len(outer.keys))
	copy(keys, outer.keys)
	for _, k := range inner.keys {
		if _, exists := outerKeySet[values.ExplainValue(k)]; !exists {
			keys = append(keys, k)
		}
	}

	deps := combinatorics.NewSetMultimap[string]()
	for _, entry := range outer.orderingSet.DependencyMap().Entries() {
		deps.Put(entry.Key, entry.Value)
	}
	for _, entry := range inner.orderingSet.DependencyMap().Entries() {
		deps.Put(entry.Key, entry.Value)
	}

	leftMax := outer.orderingSet.DualOrder().EligibleSet().EligibleElements()
	rightMin := inner.orderingSet.EligibleSet().EligibleElements()

	for lm := range leftMax {
		lv := outer.keyLookup[lm]
		if lv != nil && AreAllBindingsFixed(outer.bindingMap[lv]) {
			continue
		}
		for rm := range rightMin {
			rv := inner.keyLookup[rm]
			if rv != nil && AreAllBindingsFixed(inner.bindingMap[rv]) {
				continue
			}
			deps.Put(rm, lm)
		}
	}

	// Java Ordering.concatOrderings requires the left ordering to be
	// distinct: only then does one complete inner run precede the next
	// without interleaving. The concatenated rows themselves are distinct
	// exactly when the RIGHT ordering is distinct; outer distinctness alone
	// does not prevent duplicate rows within one inner run.
	concat := NewRichOrderingWithDeps(bm, keys, deps, inner.DistinctnessClaim())
	// Each key keeps its leg's horizon mark; a key both legs carry is the
	// outer's, as its bindings are.
	for _, k := range keys {
		s := values.ExplainValue(k)
		_, fromOuter := outerKeySet[s]
		if (fromOuter && outer.IsPastRecordTypeHorizon(k)) || (!fromOuter && inner.IsPastRecordTypeHorizon(k)) {
			if concat.pastRecordTypeHorizon == nil {
				concat.pastRecordTypeHorizon = make(map[string]struct{})
			}
			concat.pastRecordTypeHorizon[s] = struct{}{}
		}
	}
	return concat
}

// CreateUnionOrdering creates a RichOrdering from a single provided
// ordering, treating all sorted bindings as union-compatible.
// Used as the starting point for union-merge in ImplementDistinctUnionRule.
func CreateUnionOrdering(o *RichOrdering) *RichOrdering {
	bm := make(map[values.Value][]OrderingBinding, len(o.bindingMap))
	for k, v := range o.bindingMap {
		bm[k] = append([]OrderingBinding{}, v...)
	}
	keys := make([]values.Value, len(o.keys))
	copy(keys, o.keys)
	return NewRichOrdering(bm, keys, o.DistinctnessClaim())
}

// MergeOrderingsForUnion merges two orderings with union semantics.
// Uses the full EligibleSet-based merge algorithm from Java.
func MergeOrderingsForUnion(a, b *RichOrdering) *RichOrdering {
	return mergeOrderings(a, b, combineBindingsForUnion,
		IntersectClaims(a.DistinctnessClaim(), b.DistinctnessClaim()), false)
}

// MergeOrderingsForIntersection merges two orderings with intersection semantics.
func MergeOrderingsForIntersection(a, b *RichOrdering) *RichOrdering {
	// Java passes (left, right) -> true for intersection: rows surviving
	// every leg are distinct under the comparison contract even when an
	// individual input ordering does not advertise distinctness.
	return mergeOrderings(a, b, combineBindingsForIntersection,
		DistinctOverAllKeys(), true)
}

// MergeOrderings merges two orderings (union semantics, backward-compat alias).
func MergeOrderings(a, b *RichOrdering) *RichOrdering {
	return MergeOrderingsForUnion(a, b)
}

type bindingCombiner func(left, right []OrderingBinding) []OrderingBinding

func mergeOrderings(
	a, b *RichOrdering,
	combine bindingCombiner,
	distinct CoordinateBoundClaim,
	normalizeFixedDependencies bool,
) *RichOrdering {
	leftES := a.orderingSet.EligibleSet()
	rightES := b.orderingSet.EligibleSet()

	var elements []string
	deps := combinatorics.NewSetMultimap[string]()
	bm := make(map[values.Value][]OrderingBinding)
	lookup := make(map[string]values.Value)
	seenElements := make(map[string]struct{})

	var lastElements []string

	addElement := func(element string, value values.Value, bindings []OrderingBinding) {
		if value == nil || len(bindings) == 0 {
			return
		}
		if _, seen := seenElements[element]; !seen {
			elements = append(elements, element)
			seenElements[element] = struct{}{}
		}
		lookup[element] = value
		bm[value] = bindings
	}

	for !leftES.IsEmpty() && !rightES.IsEmpty() {
		leftElems := leftES.EligibleElements()
		rightElems := rightES.EligibleElements()
		// The merged key sequence follows the inputs' set order, never map
		// iteration order.
		leftOrdered := leftES.EligibleElementsInOrder()
		rightOrdered := rightES.EligibleElementsInOrder()

		var intersected []string
		for _, le := range leftOrdered {
			for _, re := range rightOrdered {
				if le == re {
					lv := a.keyLookup[le]
					rv := b.keyLookup[re]
					combined := combine(a.bindingMap[lv], b.bindingMap[rv])
					if len(combined) > 0 {
						intersected = append(intersected, le)
						if lv != nil {
							addElement(le, lv, combined)
						} else if rv != nil {
							addElement(le, rv, combined)
						}
					}
				}
			}
		}

		for _, le := range leftOrdered {
			if _, inRight := rightElems[le]; !inRight {
				lv := a.keyLookup[le]
				combined := combine(a.bindingMap[lv], nil)
				if len(combined) > 0 {
					addElement(le, lv, combined)
				}
			}
		}
		for _, re := range rightOrdered {
			if _, inLeft := leftElems[re]; !inLeft {
				rv := b.keyLookup[re]
				combined := combine(nil, b.bindingMap[rv])
				if len(combined) > 0 {
					addElement(re, rv, combined)
				}
			}
		}

		if len(intersected) == 0 {
			break
		}

		for _, ie := range intersected {
			for _, le := range lastElements {
				if a.orderingSet.DependencyMap().Contains(ie, le) ||
					b.orderingSet.DependencyMap().Contains(ie, le) {
					deps.Put(ie, le)
				}
			}
		}

		removeSet := make(map[string]struct{}, len(intersected))
		for _, ie := range intersected {
			removeSet[ie] = struct{}{}
		}
		leftES = leftES.RemoveEligibleElements(removeSet)
		rightES = rightES.RemoveEligibleElements(removeSet)

		lastElements = intersected
	}

	vals := make([]values.Value, 0, len(elements))
	for _, e := range elements {
		if v, ok := lookup[e]; ok {
			vals = append(vals, v)
		}
	}

	if normalizeFixedDependencies {
		deps = normalizeOrderingDependencies(bm, lookup, deps)
	}
	return NewRichOrderingWithDeps(bm, vals, deps, distinct)
}

// normalizeOrderingDependencies mirrors Java Ordering.normalizeOrderingSet.
// A value that becomes fixed while two orderings are merged is independent of
// every other value. Remove dependencies from that value, and bypass it when a
// non-fixed value depended on it, retaining any transitive non-fixed
// dependencies beyond the fixed value.
func normalizeOrderingDependencies(
	bindingMap map[values.Value][]OrderingBinding,
	keyLookup map[string]values.Value,
	dependencyMap combinatorics.SetMultimap[string],
) combinatorics.SetMultimap[string] {
	normalized := combinatorics.NewSetMultimap[string]()
	isFixed := func(key string) bool {
		return AreAllBindingsFixed(bindingMap[keyLookup[key]])
	}

	for key, dependencies := range dependencyMap {
		if isFixed(key) {
			continue
		}

		queue := make([]string, 0, len(dependencies))
		for dependency := range dependencies {
			queue = append(queue, dependency)
		}
		visitedFixed := make(map[string]struct{})
		for len(queue) > 0 {
			dependency := queue[0]
			queue = queue[1:]
			if !isFixed(dependency) {
				normalized.Put(key, dependency)
				continue
			}
			if _, seen := visitedFixed[dependency]; seen {
				continue
			}
			visitedFixed[dependency] = struct{}{}
			for transitiveDependency := range dependencyMap.Get(dependency) {
				queue = append(queue, transitiveDependency)
			}
		}
	}

	return normalized
}

func combineBindingsForUnion(left, right []OrderingBinding) []OrderingBinding {
	if len(left) == 0 || len(right) == 0 {
		return nil
	}
	leftSort := SortOrderOf(left)
	rightSort := SortOrderOf(right)

	if leftSort.IsDirectional() && rightSort.IsDirectional() {
		if leftSort != rightSort {
			return nil
		}
		return []OrderingBinding{SortedBinding(leftSort)}
	}
	if leftSort.IsDirectional() && rightSort == ProvidedSortOrderFixed {
		return []OrderingBinding{SortedBinding(leftSort)}
	}
	if leftSort == ProvidedSortOrderFixed && rightSort.IsDirectional() {
		return []OrderingBinding{SortedBinding(rightSort)}
	}
	result := make([]OrderingBinding, 0, len(left)+len(right))
	result = append(result, left...)
	result = append(result, right...)
	return result
}

func combineBindingsForIntersection(left, right []OrderingBinding) []OrderingBinding {
	if len(left) == 0 && len(right) == 0 {
		return nil
	}
	if len(right) == 0 && AreAllBindingsFixed(left) {
		return append([]OrderingBinding{}, left...)
	}
	if len(left) == 0 && AreAllBindingsFixed(right) {
		return append([]OrderingBinding{}, right...)
	}
	if len(left) == 0 || len(right) == 0 {
		return nil
	}
	leftSort := SortOrderOf(left)
	rightSort := SortOrderOf(right)

	if leftSort.IsDirectional() && rightSort.IsDirectional() {
		if leftSort != rightSort {
			return nil
		}
		return []OrderingBinding{SortedBinding(leftSort)}
	}
	if leftSort.IsDirectional() && rightSort == ProvidedSortOrderFixed {
		return append([]OrderingBinding{}, right...)
	}
	if leftSort == ProvidedSortOrderFixed && rightSort.IsDirectional() {
		return append([]OrderingBinding{}, left...)
	}
	result := make([]OrderingBinding, 0, len(left)+len(right))
	result = append(result, left...)
	result = append(result, right...)
	return result
}
