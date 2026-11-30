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

// RichOrdering captures a provided ordering as a binding map
// (Value → []OrderingBinding) plus a partially ordered set of value
// keys and a distinctness flag.
//
// The ordering set is a PartiallyOrderedSet[string] keyed by
// ExplainValue(v). A reverse map resolves keys back to values.
//
// Ports Java's com.apple.foundationdb.record.query.plan.cascades.Ordering.
type RichOrdering struct {
	bindingMap  map[values.Value][]OrderingBinding
	keys        []values.Value
	orderingSet *combinatorics.PartiallyOrderedSet[string]
	keyLookup   map[string]values.Value
	distinct    CoordinateBoundClaim
	// storageComplete states that these coordinates are the COMPLETE storage
	// key of the producer that built the ordering — nothing was truncated away.
	// Zero value is "not stated", which is the only safe default: a derivation
	// that reshapes an ordering has no way to know, so it must not inherit the
	// claim by omission.
	storageComplete CoordinateBoundClaim
	// recordIdentity states that its coordinates are the primary key of the
	// one stored record each row came from, and that no record flows twice.
	// Unlike a per-stream distinctness claim it holds across every binding of
	// the stream's correlations, because a record has one primary key.
	recordIdentity CoordinateBoundClaim
	// pastRecordTypeHorizon holds the keys (by ExplainValue) an index scan
	// reaches only past the record-type coordinate of its primary key, which no
	// comparison binds (RFC-257 WS-F 4.3 item 2). Java's match ordering stops at
	// that coordinate (ValueIndexLikeMatchCandidate.computeMatchedOrderingParts),
	// so its data-access rule never yields such a plan for a request naming one
	// of these keys. Go's read extension yields it, and every ordering consumer
	// reads the keys as usual; the in-union rule alone asks this set
	// (RequestReachesPastRecordTypeHorizon) so that it builds only the in-unions
	// the target's reference could hold. Renaming carries the marks; a merge of
	// several legs starts without them.
	pastRecordTypeHorizon map[string]struct{}
}

// NewRichOrdering creates a new ordering from bindings, key sequence,
// and distinctness. The ordering set is a total order matching the key sequence.
func NewRichOrdering(
	bindingMap map[values.Value][]OrderingBinding,
	keys []values.Value,
	distinct CoordinateBoundClaim,
) *RichOrdering {
	return NewRichOrderingWithDeps(bindingMap, keys, nil, distinct)
}

// NewRichOrderingWithDeps creates an ordering with explicit dependency edges
// in the ordering set.
func NewRichOrderingWithDeps(
	bindingMap map[values.Value][]OrderingBinding,
	keys []values.Value,
	deps combinatorics.SetMultimap[string],
	distinct CoordinateBoundClaim,
) *RichOrdering {
	bm := make(map[values.Value][]OrderingBinding, len(bindingMap))
	for k, v := range bindingMap {
		copied := make([]OrderingBinding, len(v))
		copy(copied, v)
		bm[k] = copied
	}

	keysCopy := make([]values.Value, len(keys))
	copy(keysCopy, keys)

	keyStrings := make([]string, len(keys))
	lookup := make(map[string]values.Value, len(keys))
	for i, k := range keys {
		s := values.ExplainValue(k)
		keyStrings[i] = s
		lookup[s] = k
	}

	var oset *combinatorics.PartiallyOrderedSet[string]
	if deps != nil {
		oset = combinatorics.NewPartiallyOrderedSet(keyStrings, deps)
	} else {
		bd := combinatorics.NewBuilder[string]()
		bd.AddAll(keyStrings)
		var lastSorted string
		for _, ks := range keyStrings {
			v := lookup[ks]
			bindings := bm[v]
			if !AreAllBindingsFixed(bindings) {
				if lastSorted != "" {
					bd.AddDependency(ks, lastSorted)
				}
				lastSorted = ks
			}
		}
		oset = bd.Build()
	}

	return &RichOrdering{
		bindingMap:  bm,
		keys:        keysCopy,
		orderingSet: oset,
		keyLookup:   lookup,
		distinct:    distinct.bindTo(keyStrings),
	}
}

// EmptyOrdering returns an ordering with no keys.
func EmptyOrdering() *RichOrdering {
	return &RichOrdering{
		bindingMap:  map[values.Value][]OrderingBinding{},
		orderingSet: combinatorics.EmptyPartiallyOrderedSet[string](),
		keyLookup:   map[string]values.Value{},
	}
}

// GetBindingMap returns the binding map.
func (o *RichOrdering) GetBindingMap() map[values.Value][]OrderingBinding {
	return o.bindingMap
}

// GetKeys returns the ordering keys in sequence.
func (o *RichOrdering) GetKeys() []values.Value {
	return o.keys
}

// OrderingSet returns the partially ordered set of value keys.
func (o *RichOrdering) OrderingSet() *combinatorics.PartiallyOrderedSet[string] {
	return o.orderingSet
}

// ValueForKey resolves a string key back to its Value.
func (o *RichOrdering) ValueForKey(key string) values.Value {
	return o.keyLookup[key]
}

// PlainOrdering is the partition-key projection of a rich ordering. Fixed keys
// do not consume a sort position; directional bindings retain both direction
// and counterflow NULL placement. Sort satisfaction itself still uses the full
// RichOrdering.
func (o *RichOrdering) PlainOrdering() Ordering {
	if o == nil {
		return Ordering{}
	}
	var (
		keys       []values.Value
		descending []bool
		nullsFirst []bool
	)
	for _, key := range o.keys {
		sortOrder := SortOrderOf(o.bindingMap[key])
		if !sortOrder.IsDirectional() {
			continue
		}
		keys = append(keys, key)
		descending = append(descending, sortOrder.IsAnyDescending())
		nullsFirst = append(nullsFirst,
			sortOrder == ProvidedSortOrderAscending || sortOrder == ProvidedSortOrderDescendingNullsFirst)
	}
	if len(keys) == 0 {
		return Ordering{}
	}
	return Ordering{IsKnown: true, Keys: keys, Descending: descending, NullsFirst: nullsFirst}
}

// IsDistinct returns whether the ordering guarantees distinct output — that
// is, whether its carried claim still holds over the coordinates it actually
// has. A claim proved over a longer key set does not answer for a reduced one.
func (o *RichOrdering) IsDistinct() bool {
	return o.distinct.holdsOver(o.keyLookup)
}

// WithStorageKeyComplete stamps (or withholds) the completeness claim. It is
// the PRODUCER's call and no one else's: the site that assembled the coordinate
// list is the site that knows whether it truncated one, and every consumer that
// re-derived the answer from key component types was asking a second property to
// agree with this one by hand.
func (o *RichOrdering) WithStorageKeyComplete(complete bool) *RichOrdering {
	if o == nil {
		return nil
	}
	// An ordering with NO coordinates cannot be the whole storage key, and the
	// refusal has to be here rather than in CoordinateBoundClaim.
	//
	// holdsOver is a FOR-ALL over the coordinates a claim was proved on, so a
	// claim bound to the EMPTY set holds over everything — including an ordering
	// with no coordinates, and including any ordering it is later carried into.
	// For DISTINCTNESS that is not a defect but the intended coordinate-free
	// case: "the rows flowed are distinct" is Java's plain boolean, and a
	// nested-loop join legitimately takes its inner leg's distinctness even when
	// that leg advertises no order at all (ConcatOrderings). Binding distinctness
	// to coordinates exists to stop it surviving a REDUCTION, not to require an
	// ordering before it can be asserted.
	//
	// COMPLETENESS has no such reading. "These coordinates are the whole storage
	// key" is a statement about a specific, non-empty coordinate list; over none
	// there is nothing to be complete about, and the vacuous answer is the
	// strongest one the type can give. The two properties share this mechanism
	// and diverge exactly here, so the guard belongs at the property-specific
	// stamping site — the one that knows which assertion is being made.
	if complete && len(o.keys) == 0 {
		stamped := *o
		stamped.storageComplete = NotDistinct()
		return &stamped
	}
	keyStrings := make([]string, 0, len(o.keys))
	for _, k := range o.keys {
		keyStrings = append(keyStrings, values.ExplainValue(k))
	}
	stamped := *o
	stamped.storageComplete = ClaimOverAllKeysIf(complete).bindTo(keyStrings)
	return &stamped
}

// StorageKeyIsComplete reports whether this ordering's coordinates are the whole
// storage key, answered against the coordinates it actually has. A truncated,
// prefixed, or reshaped ordering answers false even when the producer's original
// claim was true.
func (o *RichOrdering) StorageKeyIsComplete() bool {
	if o == nil {
		return false
	}
	return o.storageComplete.holdsOver(o.keyLookup)
}

// WithRecordIdentity stamps the record-identity claim over pk, the producer's
// primary-key coordinates. Every one of them must be a coordinate of this
// ordering, or nothing is claimed.
func (o *RichOrdering) WithRecordIdentity(pk []values.Value) *RichOrdering {
	if o == nil {
		return nil
	}
	stamped := *o
	stamped.recordIdentity = NotDistinct()
	if len(pk) == 0 {
		return &stamped
	}
	over := make([]string, 0, len(pk))
	for _, k := range pk {
		s := values.ExplainValue(k)
		if _, present := o.keyLookup[s]; !present {
			return &stamped
		}
		over = append(over, s)
	}
	stamped.recordIdentity = CoordinateBoundClaim{claimed: true, over: sortedUniqueKeys(over)}
	return &stamped
}

// WithPastRecordTypeHorizon marks the given keys of this ordering as reached
// only past the record-type coordinate (see the field). A value that is not a
// key of this ordering is ignored.
func (o *RichOrdering) WithPastRecordTypeHorizon(marked []values.Value) *RichOrdering {
	if o == nil || len(marked) == 0 {
		return o
	}
	stamped := *o
	stamped.pastRecordTypeHorizon = make(map[string]struct{}, len(o.pastRecordTypeHorizon)+len(marked))
	for k := range o.pastRecordTypeHorizon {
		stamped.pastRecordTypeHorizon[k] = struct{}{}
	}
	for _, v := range marked {
		if s := values.ExplainValue(v); o.keyLookup[s] != nil {
			stamped.pastRecordTypeHorizon[s] = struct{}{}
		}
	}
	return &stamped
}

// IsPastRecordTypeHorizon reports whether key, a key of this ordering, is
// marked as reached only past the record-type coordinate.
func (o *RichOrdering) IsPastRecordTypeHorizon(key values.Value) bool {
	if o == nil || key == nil {
		return false
	}
	_, marked := o.pastRecordTypeHorizon[values.ExplainValue(key)]
	return marked
}

// RequestReachesPastRecordTypeHorizon reports whether a part of requested
// resolves, as Satisfies resolves it, to a key marked past the record-type
// coordinate: Java's AbstractDataAccessRule.satisfiesRequestedOrdering stops
// at the unbound record-type part before such a key, so the target holds no
// plan of this ordering for this request.
func (o *RichOrdering) RequestReachesPastRecordTypeHorizon(requested *RequestedOrdering) bool {
	if o == nil || requested == nil || len(o.pastRecordTypeHorizon) == 0 {
		return false
	}
	for _, part := range requested.GetParts() {
		if k, ok := o.orderingKeyFor(part.Value); ok {
			if _, marked := o.pastRecordTypeHorizon[k]; marked {
				return true
			}
		}
	}
	return false
}

// RecordIdentityClaim returns the record-identity claim when it still holds
// over this ordering's coordinates, for a consumer that folds several legs'
// identities together (IntersectClaims) before checking them against a key.
func (o *RichOrdering) RecordIdentityClaim() CoordinateBoundClaim {
	if o == nil || !o.recordIdentity.holdsOver(o.keyLookup) {
		return NotDistinct()
	}
	return o.recordIdentity
}

// RecordIdentityWithin reports whether the record-identity claim holds and its
// primary-key coordinates are all among keys.
func (o *RichOrdering) RecordIdentityWithin(keys []values.Value) bool {
	if o == nil || !o.recordIdentity.holdsOver(o.keyLookup) {
		return false
	}
	within := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		within[values.ExplainValue(k)] = struct{}{}
	}
	return o.recordIdentity.coordinatesWithin(within)
}

// RowsIdentifiedBy reports whether equal values of keys can only come from the
// same row: a distinctness, storage-key or record-identity claim still holds
// and every coordinate it was proved over is among keys.
func (o *RichOrdering) RowsIdentifiedBy(keys []values.Value) bool {
	if o == nil {
		return false
	}
	within := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		within[values.ExplainValue(k)] = struct{}{}
	}
	for _, claim := range []CoordinateBoundClaim{o.distinct, o.storageComplete, o.recordIdentity} {
		if claim.holdsOver(o.keyLookup) && claim.coordinatesWithin(within) {
			return true
		}
	}
	return false
}

// GetEqualityBoundValues returns the set of values that have at least
// one fixed (equality-bound) binding. Matches Java's
// Ordering.getEqualityBoundValues() which uses
// Multimaps.filterValues(Binding::isFixed).keySet().
func (o *RichOrdering) GetEqualityBoundValues() map[values.Value]struct{} {
	result := make(map[values.Value]struct{})
	for v, bindings := range o.bindingMap {
		for _, b := range bindings {
			if b.IsFixed() {
				result[v] = struct{}{}
				break
			}
		}
	}
	return result
}

// GetOrderingKeys returns the non-equality-bound ordering keys (those
// that contribute to the sort order). Mirrors Java's
// Ordering.getOrderingSet().getSet() filtered to the keys list.
func (o *RichOrdering) GetOrderingKeys() []values.Value {
	var result []values.Value
	for _, v := range o.keys {
		bindings := o.bindingMap[v]
		if !AreAllBindingsFixed(bindings) {
			result = append(result, v)
		}
	}
	return result
}

// SortOrderOf returns the aggregate sort order of a value's bindings.
// If all bindings are sorted with the same direction, returns that
// direction. If mixed or all fixed, returns ProvidedSortOrderFixed.
func SortOrderOf(bindings []OrderingBinding) ProvidedSortOrder {
	if len(bindings) == 0 {
		return ProvidedSortOrderFixed
	}
	var seenSorted ProvidedSortOrder
	hasSorted := false
	for _, b := range bindings {
		if b.IsSorted() {
			if !hasSorted {
				seenSorted = b.GetSortOrder()
				hasSorted = true
			} else if seenSorted != b.GetSortOrder() {
				return ProvidedSortOrderFixed
			}
		}
	}
	if hasSorted {
		return seenSorted
	}
	return ProvidedSortOrderFixed
}

// AreAllBindingsFixed returns true if all bindings are fixed
// (equality-bound).
func AreAllBindingsFixed(bindings []OrderingBinding) bool {
	for _, b := range bindings {
		if !b.IsFixed() {
			return false
		}
	}
	return true
}

// HasMultipleFixedBindings returns true if there are 2+ fixed bindings.
func HasMultipleFixedBindings(bindings []OrderingBinding) bool {
	count := 0
	for _, b := range bindings {
		if b.IsFixed() {
			count++
			if count >= 2 {
				return true
			}
		}
	}
	return false
}

// SingleFixedBinding returns the single fixed binding from the list.
// Panics if there isn't exactly one.
func SingleFixedBinding(bindings []OrderingBinding) OrderingBinding {
	for _, b := range bindings {
		if b.IsFixed() {
			return b
		}
	}
	panic("no fixed binding found")
}

// IsSingularNonFixedValue returns true if the value has exactly one
// binding and that binding is not fixed (sorted or choose).
func (o *RichOrdering) IsSingularNonFixedValue(v values.Value) bool {
	bindings := o.bindingMap[v]
	return len(bindings) == 1 && !bindings[0].IsFixed()
}
