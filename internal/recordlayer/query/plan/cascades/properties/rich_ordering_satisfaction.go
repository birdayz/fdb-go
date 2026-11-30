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

// Satisfies checks whether this provided ordering satisfies the given
// requested ordering. Uses the partial order to enumerate valid
// permutations that match the request prefix.
func (o *RichOrdering) Satisfies(requested *RequestedOrdering) bool {
	if requested.IsDistinct() && !o.IsDistinct() {
		return false
	}
	if requested.IsPreserve() {
		return true
	}
	parts := requested.GetParts()
	if len(parts) == 0 {
		return true
	}

	requestedValues := make(map[string]struct{}, len(parts))
	requestedKeys := make([]string, len(parts))
	for i, part := range parts {
		k, ok := o.orderingKeyFor(part.Value)
		if !ok {
			return false
		}
		bindings := o.bindingMapForExplain(k)
		if bindings == nil {
			return false
		}
		sortOrder := SortOrderOf(bindings)
		if !sortOrder.IsCompatibleWithRequestedSortOrder(part.SortOrder) {
			return false
		}
		requestedValues[k] = struct{}{}
		requestedKeys[i] = k
	}

	filtered := o.orderingSet.FilterElements(func(s string) bool {
		_, ok := requestedValues[s]
		return ok
	})

	iter := combinatorics.SatisfyingPermutations(
		filtered,
		requestedKeys,
		func(_ []string) int { return len(parts) },
	)
	return iter.Next() != nil
}

func valuesEqual(a, b values.Value) bool {
	return values.ValuesStructurallyEqual(a, b)
}

// BindingsFor returns the key a requested value resolves to, under the
// resolution Satisfies uses, and that key's bindings.
func (o *RichOrdering) BindingsFor(v values.Value) (string, []OrderingBinding, bool) {
	k, ok := o.orderingKeyFor(v)
	if !ok {
		return "", nil, false
	}
	bindings := o.bindingMapForExplain(k)
	return k, bindings, bindings != nil
}

// WithoutKeys drops the given keys unless singular and non-fixed — Java's
// getOrderingSet().filterElements(v -> isSingularNonFixedValue(v) ||
// !dropped.contains(v)) in ImplementInJoinRule.
func (o *RichOrdering) WithoutKeys(drop map[string]struct{}) *RichOrdering {
	mapping := make(map[string]values.Value, len(o.keys))
	for _, k := range o.keys {
		s := values.ExplainValue(k)
		if _, dropped := drop[s]; dropped && !o.IsSingularNonFixedValue(k) {
			continue
		}
		mapping[s] = k
	}
	return o.translateKeys(mapping)
}

func (o *RichOrdering) bindingMapForExplain(explain string) []OrderingBinding {
	v, ok := o.keyLookup[explain]
	if !ok {
		return nil
	}
	return o.bindingMap[v]
}

// orderingKeyFor resolves a requested-ordering part's Value to the ordering
// set's key for it: the exact ExplainValue rendering first, then the narrow
// quantifier-root bridge. ok=false when neither identifies a known ordering key.
//
// The separate ORDINAL-FREE same-column arm that used to sit between the two is
// GONE, and its removal is a SIMPLIFICATION, not a change of behaviour: it was a
// fast path for a comparison the quantifier-root arm below already performs.
// CanBridgeOrderingValueRoots begins by calling CanBridgeOrderingFieldValues,
// which is that same lazy-vs-baked ordinal-free name comparison, so every pair
// the deleted arm could resolve the loop below still resolves. Measured over the
// 2481-query corpus its own hit count fell 5289 → 0 as the ordering providers
// resolved their metadata column lists against the layouts they flow; the pairs
// did not stop meeting, they stopped needing this arm to meet.
//
// So the display name has NOT left this function. It survives inside the root
// arm, where 1824 corpus resolutions still run through it, and retiring it means
// putting the request into the provider's correlation space before matching —
// which is a translation, not a stricter comparison. Until that lands, what
// keeps the remaining name comparison from being a conflation is
// CanBridgeOrderingFieldValues' own refusal to bridge two BAKED values: two
// stated ordinals are decided by their ordinals, never by their spelling.
func (o *RichOrdering) orderingKeyFor(v values.Value) (string, bool) {
	k := values.ExplainValue(v)
	if _, ok := o.keyLookup[k]; ok {
		return k, true
	}

	// A requested key scoped to one SELECT child remains rooted at that
	// quantifier (C.NAME), while a scan/index ordering is source-local (NAME).
	// The two renderings cannot meet, so use the narrow full-accessor-path
	// bridge and reject an ambiguous multi-key match.
	var bridged string
	for key, provided := range o.keyLookup {
		if !values.CanBridgeOrderingValueRoots(v, provided) {
			continue
		}
		if bridged != "" && bridged != key {
			return "", false
		}
		bridged = key
	}
	if bridged != "" {
		return bridged, true
	}
	return "", false
}

// IsCompatibleWithRequestedSortOrder checks if a provided sort order is
// compatible with a requested sort order. Ports Java
// OrderingPart.ProvidedSortOrder.isCompatibleWithRequestedSortOrder
// (OrderingPart.java:322-332) exactly:
//
//   - ANY request, or a CHOOSE/FIXED provided order, is always compatible
//     (and these early-returns must come BEFORE the counterflow check, since
//     IsCounterflowNulls is only meaningful for directional values);
//   - otherwise the NULL placement must agree (counterflow-nulls equality);
//   - and the direction (ascending-ness) must agree, compared via
//     IsAnyAscending on BOTH sides (so e.g. ASC_NULLS_LAST provided is
//     compatible with an ASC_NULLS_LAST request, not just plain ASCENDING).
//
// This is the gate that keeps a forward (ASC_NULLS_FIRST) scan from
// satisfying an `ORDER BY x ASC NULLS LAST` (ASC_NULLS_LAST) request, so the
// sort is not wrongly elided.
func (p ProvidedSortOrder) IsCompatibleWithRequestedSortOrder(req RequestedSortOrder) bool {
	if req == RequestedSortOrderAny || p == ProvidedSortOrderChoose || p == ProvidedSortOrderFixed {
		return true
	}
	if p.IsCounterflowNulls() != req.IsCounterflowNulls() {
		return false
	}
	return p.IsAnyAscending() == req.IsAnyAscending()
}

// EnumerateSatisfyingComparisonKeyValues enumerates the comparison key
// sequences from this ordering that satisfy the requested ordering.
// Uses TopologicalSort.satisfyingPermutations on the partial order to
// find all valid orderings.
func (o *RichOrdering) EnumerateSatisfyingComparisonKeyValues(
	requested *RequestedOrdering,
) [][]values.Value {
	if requested.IsPreserve() || requested.Size() == 0 {
		return [][]values.Value{o.keys}
	}

	reqParts := requested.GetParts()
	requestedKeys := make([]string, len(reqParts))
	for i, part := range reqParts {
		// Counterflow NULL placement (e.g. ASC NULLS LAST) cannot be
		// satisfied by a set-operation comparison key here: Go emits a
		// plain comparison Value, not the ToOrderedBytesValue physical
		// encoding Java uses (ProvidedOrderingPart.comparisonKeyValue) to
		// re-order NULLs against the natural tuple order. Refusing here
		// (rather than relying on IsCompatibleWithRequestedSortOrder, which
		// early-returns true for FIXED/CHOOSE bindings) prevents a merge
		// set-op from claiming to satisfy a counterflow request while
		// emitting a natural-null key. Such requests fall back to an
		// in-memory sort. Porting ToOrderedBytesValue is tracked in
		// DIVERGENCES.md.
		if part.SortOrder.IsCounterflowNulls() {
			return nil
		}
		k, ok := o.orderingKeyFor(part.Value)
		if !ok {
			return nil
		}
		bindings := o.bindingMapForExplain(k)
		if bindings == nil {
			return nil
		}
		sortOrder := SortOrderOf(bindings)
		if !sortOrder.IsCompatibleWithRequestedSortOrder(part.SortOrder) {
			return nil
		}
		requestedKeys[i] = k
	}

	iter := combinatorics.SatisfyingPermutations(
		o.orderingSet,
		requestedKeys,
		func(_ []string) int { return len(reqParts) },
	)

	var results [][]values.Value
	for {
		perm := iter.Next()
		if perm == nil {
			break
		}
		keyValues := make([]values.Value, len(perm))
		for i, k := range perm {
			keyValues[i] = o.keyLookup[k]
		}
		results = append(results, keyValues)
	}
	if len(results) == 0 {
		return nil
	}
	return results
}

// EnumerateSatisfyingIntersectionComparisonKeyValues enumerates comparison
// keys with Java's intersection semantics. Equality-bound values remain in
// the merged ordering's binding metadata, but they do not participate in the
// physical merge key: every surviving row has one constant value there.
//
// This intentionally differs from EnumerateSatisfyingComparisonKeyValues,
// whose older Go callers treat o.keys as the physical key wholesale. Java's
// SetOperationsOrdering filters to singular non-fixed values, removes fixed
// values from the requested prefix, and then enumerates full topological
// permutations of that reduced set.
//
// mustCompare widens that filter (RFC-247): a value in it is offered as a
// key part even though the merged ordering binds it FIXED. The intersector
// computes the set from the legs' OWN orderings — a primary-key component
// one leg sorts, or one the legs fix to different constants, is constant in
// the merged output yet not the same record across the legs, so the merge
// cursor must compare it. It is the caller's set and not a property of this
// ordering because the merged ordering cannot say which leg sorted a value
// once combineBindingsForIntersection has collapsed SORTED ∧ FIXED to FIXED.
// The merged poset carries no edges for such a value (a fixed value's
// dependencies are normalised away), so it is offered in every position the
// sorted values allow; the intersector proves each offer against every leg
// (RFC-247 step 4). An empty set is Java's enumeration exactly.
func (o *RichOrdering) EnumerateSatisfyingIntersectionComparisonKeyValues(
	requested *RequestedOrdering,
	mustCompare []values.Value,
) [][]values.Value {
	if o == nil || requested == nil {
		return nil
	}
	if requested.IsDistinct() && !o.IsDistinct() {
		return nil
	}

	var reducedRequestedKeys []string
	for _, part := range requested.GetParts() {
		key, ok := o.orderingKeyFor(part.Value)
		if !ok {
			return nil
		}
		bindings := o.bindingMapForExplain(key)
		if bindings == nil {
			return nil
		}
		sortOrder := SortOrderOf(bindings)
		if !sortOrder.IsCompatibleWithRequestedSortOrder(part.SortOrder) {
			return nil
		}
		if sortOrder != ProvidedSortOrderFixed {
			reducedRequestedKeys = append(reducedRequestedKeys, key)
		}
	}

	filtered := o.orderingSet.FilterElements(func(key string) bool {
		value := o.keyLookup[key]
		if value == nil {
			return false
		}
		if o.IsSingularNonFixedValue(value) {
			return true
		}
		for _, must := range mustCompare {
			if valuesEqual(value, must) {
				return true
			}
		}
		return false
	})
	if filtered.Size() == 0 {
		// Java's topological iterator yields the one empty permutation.
		return [][]values.Value{{}}
	}

	iter := combinatorics.SatisfyingPermutations(
		filtered,
		reducedRequestedKeys,
		func(_ []string) int { return len(reducedRequestedKeys) },
	)
	var results [][]values.Value
	for {
		permutation := iter.Next()
		if permutation == nil {
			break
		}
		keyValues := make([]values.Value, len(permutation))
		for i, key := range permutation {
			keyValues[i] = o.keyLookup[key]
		}
		results = append(results, keyValues)
	}
	return results
}

// SatisfiesGroupingValues checks whether the given set of values can
// form a valid prefix of some topological ordering of this ordering set.
func (o *RichOrdering) SatisfiesGroupingValues(groupingValues map[string]struct{}) bool {
	if len(groupingValues) == 0 {
		return true
	}
	if o.orderingSet.Size() < len(groupingValues) {
		return false
	}
	for gv := range groupingValues {
		bindings := o.bindingMapForExplain(gv)
		if bindings == nil {
			return false
		}
		if AreAllBindingsFixed(bindings) && HasMultipleFixedBindings(bindings) {
			return false
		}
	}

	filtered := o.orderingSet.FilterElements(func(s string) bool {
		_, ok := groupingValues[s]
		return ok
	})
	iter := combinatorics.TopologicalOrderPermutations(filtered)
	for {
		perm := iter.Next()
		if perm == nil {
			break
		}
		if len(perm) >= len(groupingValues) {
			prefixOK := true
			for i := 0; i < len(groupingValues); i++ {
				if _, ok := groupingValues[perm[i]]; !ok {
					prefixOK = false
					break
				}
			}
			if prefixOK {
				return true
			}
		}
	}
	return false
}

// EnumerateCompatibleRequestedOrderings enumerates all valid orderings
// of the full ordering set that are compatible with the requested
// ordering prefix. Each result is a full-length sequence of
// RequestedOrderingParts (one per key in the ordering set).
func (o *RichOrdering) EnumerateCompatibleRequestedOrderings(
	requested *RequestedOrdering,
) [][]RequestedOrderingPart {
	parts := requested.GetParts()
	requestedKeys := make([]string, len(parts))
	for i, part := range parts {
		k, ok := o.orderingKeyFor(part.Value)
		if !ok {
			return nil
		}
		bindings := o.bindingMapForExplain(k)
		if bindings == nil {
			return nil
		}
		if !SortOrderOf(bindings).IsCompatibleWithRequestedSortOrder(part.SortOrder) {
			return nil
		}
		requestedKeys[i] = k
	}

	iter := combinatorics.SatisfyingPermutations(
		o.orderingSet,
		requestedKeys,
		func(_ []string) int { return len(parts) },
	)

	var results [][]RequestedOrderingPart
	for {
		perm := iter.Next()
		if perm == nil {
			break
		}
		reqParts := make([]RequestedOrderingPart, len(perm))
		for i, k := range perm {
			v := o.keyLookup[k]
			bindings := o.bindingMap[v]
			if AreAllBindingsFixed(bindings) {
				reqParts[i] = RequestedOrderingPart{Value: v, SortOrder: RequestedSortOrderAny}
			} else {
				reqParts[i] = RequestedOrderingPart{Value: v, SortOrder: SortOrderOf(bindings).ToRequestedSortOrder()}
			}
		}
		results = append(results, reqParts)
	}
	return results
}

// DirectionalOrderingParts creates ProvidedOrderingParts from a key
// sequence with sort directions from the binding map. Fixed keys get
// the provided fixedOrder direction.
func (o *RichOrdering) DirectionalOrderingParts(
	keyValues []values.Value,
	requested *RequestedOrdering,
	fixedOrder ProvidedSortOrder,
) []ProvidedOrderingPart {
	parts := make([]ProvidedOrderingPart, 0, len(keyValues))
	for _, key := range keyValues {
		bindings := o.bindingMap[key]
		sortOrder := SortOrderOf(bindings)

		if !sortOrder.IsDirectional() {
			if reqSort, ok := o.requestedSortOrderForKey(requested, key); ok && reqSort.IsDirectional() {
				// Map to the natural provided value for the direction. We
				// never stamp a counterflow provided order here: a counterflow
				// request is refused at the satisfaction gate
				// (IsCompatibleWithRequestedSortOrder) and in the comparison-key
				// enumeration, so this can never claim to satisfy NULLS LAST
				// via a plain (non-ToOrderedBytes) comparison key.
				if reqSort.IsAnyAscending() {
					sortOrder = ProvidedSortOrderAscending
				} else {
					sortOrder = ProvidedSortOrderDescending
				}
			} else {
				sortOrder = fixedOrder
			}
		}

		parts = append(parts, ProvidedOrderingPart{
			Value:     key,
			SortOrder: sortOrder,
		})
	}
	return parts
}

// requestedSortOrderForKey resolves a requested part through the ordering's
// semantic/normalized key bridge. Requested and provided FieldValues are
// routinely rebuilt independently (and may differ in case or bake state), so
// interface-key identity is not a valid lookup. Ambiguous conflicting requests
// collapse to ANY, matching RequestedOrdering's map semantics.
func (o *RichOrdering) requestedSortOrderForKey(
	requested *RequestedOrdering,
	value values.Value,
) (RequestedSortOrder, bool) {
	if requested == nil {
		return RequestedSortOrderAny, false
	}
	target, ok := o.orderingKeyFor(value)
	if !ok {
		return RequestedSortOrderAny, false
	}
	var result RequestedSortOrder
	found := false
	for _, part := range requested.GetParts() {
		key, partOK := o.orderingKeyFor(part.Value)
		if !partOK || key != target {
			continue
		}
		if !found {
			result = part.SortOrder
			found = true
		} else if result != part.SortOrder {
			return RequestedSortOrderAny, true
		}
	}
	return result, found
}
