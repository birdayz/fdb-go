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
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// PullUp translates this ordering through a string-keyed value mapping.
// For each ordering key, if the mapping contains a replacement (keyed
// by ExplainValue string), the key is renamed. Bindings are preserved.
// Keys not in the mapping are dropped.
//
// This is the simpler of two pull-up paths:
//   - PullUp(mapping): string-keyed FieldValue-to-FieldValue renaming.
//     Used by projection rules and callers that build an explicit
//     rename map.
//   - PullUpThroughValue(resultValue, alias): full Value-tree-aware
//     pull-up via values.PullUpValue. Handles RecordConstructorValue
//     decomposition and passthrough (QOV/ObjectValue) semantics.
//     Used by callers that have a result-value structure rather than
//     a flat rename map.
//
// Both paths produce correct results for their use cases. Callers
// should prefer PullUpThroughValue when the result value is available,
// as it handles nested value structures (e.g. record constructors)
// that a flat string map cannot represent.
func (o *RichOrdering) PullUp(mapping map[string]values.Value) *RichOrdering {
	if o == nil {
		return nil
	}
	return o.translateKeys(mapping)
}

// PushDown is the inverse of PullUp — translates ordering keys
// back through a reverse mapping.
func (o *RichOrdering) PushDown(mapping map[string]values.Value) *RichOrdering {
	return o.PullUp(mapping)
}

// PullUpThroughValue translates this ordering through a result value.
// For each ordering key, uses Value.PullUpValue to compute the pulled-up key.
// Value-backed fixed comparison operands are translated through the same
// result value; literal, parameter, and opaque fixed bindings are unchanged.
// A dynamic fixed binding that cannot be translated is dropped, and a key
// whose last binding is dropped cannot contribute an ordering above the
// projection.
//
// Ports Java's Ordering.pullUp(Value, EvaluationContext, AliasMap,
// Set<CorrelationIdentifier>) using the direct algorithmic pullUp
// from values.PullUpValue.
//
// localAliases are the aliases the operator itself binds. A fixed binding's
// operand reading none of them is constant over the operator and passes
// through unchanged: Java's MatchConstantValueRule over constantAliases, the
// operator's external correlations.
func (o *RichOrdering) PullUpThroughValue(
	resultValue values.Value,
	alias values.CorrelationIdentifier,
	localAliases map[values.CorrelationIdentifier]struct{},
) (*RichOrdering, error) {
	if o == nil {
		return nil, nil
	}

	pulledUpMap, err := values.PullUpValues(o.keys, resultValue, alias)
	if err != nil {
		return nil, err
	}
	if len(pulledUpMap) == 0 {
		return NewRichOrdering(nil, nil, o.distinct), nil
	}

	translated := make(map[string]values.Value, len(pulledUpMap))
	for _, key := range o.keys {
		if pulledUp, ok := pulledUpMap[key]; ok {
			translated[values.ExplainValue(key)] = pulledUp
		}
	}
	var translateErr error
	pulled := o.translateKeysAndBindings(translated, func(value values.Value) values.Value {
		if translateErr != nil {
			return nil
		}
		if values.IsConstantOver(value, localAliases) {
			return value
		}
		var translatedValue values.Value
		translatedValue, translateErr = values.PullUpValue(value, resultValue, alias)
		return translatedValue
	})
	if translateErr != nil {
		return nil, translateErr
	}
	return pulled, nil
}

// PushDownThroughValue translates this ordering's keys from output
// space back to input space through a result value. For each ordering
// key, uses Value.PushDownValue to compute the pushed-down key. Value-backed
// fixed comparison operands are pushed down through the same result value;
// literal, parameter, and opaque fixed bindings are unchanged. Keys that
// cannot be pushed down, or whose last dynamic fixed binding cannot be pushed
// down, are dropped.
//
// Ports Java's Ordering.pushDown(Value, EvaluationContext, AliasMap,
// Set<CorrelationIdentifier>).
func (o *RichOrdering) PushDownThroughValue(resultValue values.Value, upperAlias values.CorrelationIdentifier) *RichOrdering {
	if o == nil {
		return nil
	}

	pushed := values.PushDownValues(o.keys, resultValue, upperAlias)

	translated := make(map[string]values.Value, len(o.keys))
	for i, key := range o.keys {
		if pushed[i] != nil {
			translated[values.ExplainValue(key)] = pushed[i]
		}
	}
	return o.translateKeysAndBindings(translated, func(value values.Value) values.Value {
		return values.PushDownValue(value, resultValue, upperAlias)
	})
}

// translateKeys maps the ordering-set domain without inventing dependencies.
// Rebuilding the surviving keys through NewRichOrdering would create a total
// order and could turn independent keys into a false lexicographic guarantee.
// MapAll also removes a key whose last prerequisite was not translatable; that
// conservative loss is necessary because the dependent key can reset whenever
// the omitted prerequisite changes.
func (o *RichOrdering) translateKeys(mapping map[string]values.Value) *RichOrdering {
	return o.translateKeysWithOverrides(mapping, nil)
}

// translateKeysAndBindings applies the same value translation to fixed
// comparison operands before remapping the ordering-set domain. Java's
// Ordering.translateBindings translates only ValueComparison bindings:
// literal/simple and parameter comparisons stay unchanged, while an
// untranslatable value comparison disappears. Go represents scan equality
// bindings as *predicates.ComparisonRange, so the equivalent operation rebuilds
// its equality comparison with the translated Operand.
func (o *RichOrdering) translateKeysAndBindings(
	mapping map[string]values.Value,
	translateValue func(values.Value) values.Value,
) *RichOrdering {
	filteredMapping := make(map[string]values.Value, len(mapping))
	bindingOverrides := make(map[string][]OrderingBinding, len(mapping))
	for oldKey, mappedValue := range mapping {
		oldValue := o.keyLookup[oldKey]
		if oldValue == nil || mappedValue == nil {
			continue
		}
		translatedBindings := translateOrderingBindings(
			o.bindingMap[oldValue], translateValue)
		if len(translatedBindings) == 0 {
			continue
		}
		filteredMapping[oldKey] = mappedValue
		bindingOverrides[oldKey] = translatedBindings
	}
	return o.translateKeysWithOverrides(filteredMapping, bindingOverrides)
}

func (o *RichOrdering) translateKeysWithOverrides(
	mapping map[string]values.Value,
	bindingOverrides map[string][]OrderingBinding,
) *RichOrdering {
	if len(mapping) == 0 {
		return NewRichOrdering(nil, nil, o.distinct)
	}

	stringMapping := make(map[string]string, len(mapping))
	valueByMappedKey := make(map[string]values.Value, len(mapping))
	oldKeyByMappedKey := make(map[string]string, len(mapping))
	for oldKey, mappedValue := range mapping {
		if mappedValue == nil {
			continue
		}
		mappedKey := values.ExplainValue(mappedValue)
		if previous, collision := oldKeyByMappedKey[mappedKey]; collision && previous != oldKey {
			// Two source keys collapsing onto one output key require binding
			// and dependency coalescing. Decline rather than guess.
			return NewRichOrdering(nil, nil, o.distinct)
		}
		stringMapping[oldKey] = mappedKey
		valueByMappedKey[mappedKey] = mappedValue
		oldKeyByMappedKey[mappedKey] = oldKey
	}

	mappedSet := combinatorics.MapAll(o.orderingSet, stringMapping)
	if mappedSet.IsEmpty() {
		return NewRichOrdering(nil, nil, o.distinct)
	}

	newBM := make(map[values.Value][]OrderingBinding, mappedSet.Size())
	newKeys := make([]values.Value, 0, mappedSet.Size())
	for _, mappedKey := range mappedSet.Set() {
		mappedValue := valueByMappedKey[mappedKey]
		oldValue := o.keyLookup[oldKeyByMappedKey[mappedKey]]
		if mappedValue == nil || oldValue == nil {
			// Malformed translations fail closed.
			return NewRichOrdering(nil, nil, o.distinct)
		}
		newKeys = append(newKeys, mappedValue)
		if translatedBindings, ok := bindingOverrides[oldKeyByMappedKey[mappedKey]]; ok {
			newBM[mappedValue] = translatedBindings
		} else {
			newBM[mappedValue] = o.bindingMap[oldValue]
		}
	}
	// The claim's coordinates are OLD keys; the ordering being built is stated
	// in NEW ones. Renaming is the one reduction-adjacent operation where a
	// claim can legitimately be carried in full, and only when it is TOTAL:
	// every coordinate the claim was proved over must have both a rename and a
	// surviving place in the mapped set. `translate` drops the claim outright
	// when one does not, which is the (a) branch of §5.5's rule — the fact that
	// established distinctness lives at the producer, so it cannot be recomputed
	// here against a smaller set.
	survived := make(map[string]string, mappedSet.Size())
	for _, mappedKey := range mappedSet.Set() {
		survived[oldKeyByMappedKey[mappedKey]] = mappedKey
	}
	translated := NewRichOrderingWithDeps(
		newBM, newKeys, mappedSet.DependencyMap(), o.distinct.translate(survived))
	translated.storageComplete = o.storageComplete.translate(survived)
	translated.recordIdentity = o.recordIdentity.translate(survived)
	for oldKey := range o.pastRecordTypeHorizon {
		if mappedKey, ok := survived[oldKey]; ok {
			if translated.pastRecordTypeHorizon == nil {
				translated.pastRecordTypeHorizon = make(map[string]struct{}, len(o.pastRecordTypeHorizon))
			}
			translated.pastRecordTypeHorizon[mappedKey] = struct{}{}
		}
	}
	return translated
}

// translateOrderingBindings mirrors Java Ordering.translateBindings for Go's
// binding representation. Non-fixed bindings need no comparand translation.
// Unknown fixed payloads remain opaque, matching Java's treatment of
// non-ValueComparison comparison subclasses.
func translateOrderingBindings(
	bindings []OrderingBinding,
	translateValue func(values.Value) values.Value,
) []OrderingBinding {
	if !AreAllBindingsFixed(bindings) {
		// Java deliberately discards any comparison detail once a value is
		// directional: a valid non-fixed binding set is represented by one
		// sorted binding. Go accepts a few broader intermediate shapes, so
		// collapse every consistently directional one and fail closed for an
		// inconsistent mix. CHOOSE is already a single, comparison-free
		// binding and can pass through unchanged.
		if len(bindings) == 1 && bindings[0].IsChoose() {
			return []OrderingBinding{bindings[0]}
		}
		sortOrder := SortOrderOf(bindings)
		if !sortOrder.IsDirectional() {
			return nil
		}
		return []OrderingBinding{SortedBinding(sortOrder)}
	}

	translated := make([]OrderingBinding, 0, len(bindings))
	for _, binding := range bindings {
		comparison, ok := translateFixedOrderingComparison(
			binding.GetComparison(), translateValue)
		if ok {
			translated = append(translated, FixedBinding(comparison))
		}
	}
	return translated
}

func translateFixedOrderingComparison(
	comparison any,
	translateValue func(values.Value) values.Value,
) (any, bool) {
	if comparison == nil {
		return nil, true
	}

	switch comparison := comparison.(type) {
	case *predicates.ComparisonRange:
		if comparison == nil || !comparison.IsEquality() {
			// A non-equality range cannot soundly be a FIXED binding.
			return nil, false
		}
		translatedComparison, ok := translateOrderingComparison(
			comparison.GetEqualityComparison(), translateValue)
		if !ok {
			return nil, false
		}
		if translatedComparison == comparison.GetEqualityComparison() {
			return comparison, true
		}
		merged := predicates.EmptyComparisonRange().Merge(translatedComparison)
		if !merged.Complete() {
			return nil, false
		}
		return merged.Range, true

	case *predicates.Comparison:
		return translateOrderingComparison(comparison, translateValue)

	case predicates.Comparison:
		translatedComparison, ok := translateOrderingComparison(
			&comparison, translateValue)
		if !ok {
			return nil, false
		}
		return *translatedComparison, true

	default:
		return comparison, true
	}
}

func translateOrderingComparison(
	comparison *predicates.Comparison,
	translateValue func(values.Value) values.Value,
) (*predicates.Comparison, bool) {
	if comparison == nil {
		return nil, false
	}
	if comparison.Operand == nil ||
		comparison.ParameterName != "" ||
		values.IsConstantExpression(comparison.Operand) {
		return comparison, true
	}
	if _, isParameterValue := comparison.Operand.(*values.ParameterValue); isParameterValue {
		return comparison, true
	}

	translatedOperand := translateValue(comparison.Operand)
	if translatedOperand == nil {
		return nil, false
	}
	translatedComparison := *comparison
	translatedComparison.Operand = translatedOperand
	return &translatedComparison, true
}
