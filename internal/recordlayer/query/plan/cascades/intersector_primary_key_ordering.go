// Portions derived from FoundationDB Record Layer (AbstractDataAccessRule.java,
// WithPrimaryKeyDataAccessRule.java, ChooseK.java),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

type primaryKeyIntersectionBuild struct {
	expressions            []expressions.RelationalExpression
	commonOrdering         *properties.RichOrdering
	compensation           Compensation
	equalityBoundValues    []values.Value
	structurallyCompatible bool
}

type primaryKeyComparisonAlternative struct {
	parts   []properties.ProvidedOrderingPart
	source  values.QuantifiedObjectValue
	reverse bool
}

// requestedOrderingTranslationAdapter exposes the planner-level TranslationMap
// through the Value package's equivalent leaf-translation interface. The two
// interfaces differ only because values is the dependency-leaf package and
// cannot import cascades.
type requestedOrderingTranslationAdapter struct {
	translation TranslationMap
}

func (a requestedOrderingTranslationAdapter) ContainsSourceAlias(
	alias values.CorrelationIdentifier,
) bool {
	return a.translation != nil && a.translation.ContainsSourceAlias(alias)
}

func (a requestedOrderingTranslationAdapter) ApplyTranslationFunction(
	sourceAlias values.CorrelationIdentifier,
	leaf values.Value,
) values.Value {
	leafValue, ok := leaf.(values.LeafValue)
	if !ok || a.translation == nil {
		return leaf
	}
	return a.translation.ApplyTranslationFunction(sourceAlias, leafValue)
}

func (a requestedOrderingTranslationAdapter) DefinesOnlyIdentities() bool {
	return a.translation == nil || a.translation.DefinesOnlyIdentities()
}

// translateIntersectionRequestedOrdering expresses a query-top requested
// ordering in the first access candidate's top scope. Java performs this
// translation before enumerating the common comparison keys; omitting it makes
// an adjusted/non-identity match either over-decline or compare aliases from
// different frames.
func translateIntersectionRequestedOrdering(
	requested *properties.RequestedOrdering,
	translation TranslationMap,
) *properties.RequestedOrdering {
	if requested == nil || translation == nil ||
		translation.DefinesOnlyIdentities() {
		return requested
	}
	parts := requested.GetParts()
	translated := make([]properties.RequestedOrderingPart, len(parts))
	adapter := requestedOrderingTranslationAdapter{translation: translation}
	for i, part := range parts {
		translated[i] = properties.RequestedOrderingPart{
			Value: values.TranslateCorrelations(
				part.Value,
				adapter,
			),
			SortOrder: part.SortOrder,
		}
	}
	return properties.NewRequestedOrdering(
		translated,
		requested.GetDistinctness(),
		requested.IsExhaustive(),
	)
}

func adjustedIntersectionOrdering(
	access *SingleMatchedAccess,
	implicitFixedValues []values.Value,
) *properties.RichOrdering {
	if access == nil || access.GetPartialMatch() == nil {
		return nil
	}
	pm := access.GetPartialMatch()
	matchInfo := pm.GetMatchInfo()
	if matchInfo == nil || matchInfo.GetRegularMatchInfo() == nil {
		return nil
	}
	candidate := pm.GetMatchCandidate()
	if candidate == nil {
		return nil
	}
	prefix := candidate.ComputeBoundParameterPrefixMap(
		matchInfo.GetRegularMatchInfo().GetParameterBindingMap(),
	)

	bindings := make(map[values.Value][]properties.OrderingBinding)
	var keys []values.Value
	var seen []values.Value
	for _, value := range implicitFixedValues {
		if value == nil || containsIntersectionValue(seen, value) {
			continue
		}
		seen = append(seen, value)
		keys = append(keys, value)
		bindings[value] = []properties.OrderingBinding{
			properties.FixedBinding(nil),
		}
	}
	for _, part := range matchInfo.GetMatchedOrderingParts() {
		if part == nil || part.GetValue() == nil ||
			containsIntersectionValue(seen, part.GetValue()) {
			continue
		}
		value := part.GetValue()
		seen = append(seen, value)
		keys = append(keys, value)

		// Only an equality that the physical scan's ACTUAL consumed prefix
		// contains is fixed. A matched equality after a prefix gap is not
		// enforced by the scan and must remain directional.
		actualRange := prefix[part.GetParameterId()]
		shape := candidatePhysicalEqualityShape(
			candidate,
			part.GetParameterId(),
			actualRange,
		)
		if shape.EqualityPrefixLength == 1 && shape.PhysicallyFixed {
			bindings[value] = []properties.OrderingBinding{
				properties.FixedBinding(actualRange.GetEqualityComparison()),
			}
		} else {
			bindings[value] = []properties.OrderingBinding{
				properties.SortedBinding(
					part.GetMatchedSortOrder().ToProvidedSortOrder(
						access.IsReverseScanOrder(),
					),
				),
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	return properties.NewRichOrdering(bindings, keys, properties.NotDistinct())
}

// mergedOrderingKeysFor resolves each value to the merged ordering's own key
// object, which is what the enumeration filters by; a value the merged
// ordering does not carry is dropped here and declined by the proof below.
func mergedOrderingKeysFor(
	merged *properties.RichOrdering,
	wanted []values.Value,
) []values.Value {
	var keys []values.Value
	for _, key := range merged.GetKeys() {
		if containsIntersectionValue(wanted, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// comparisonKeyIdentifiesRecordInEveryLeg is the proof step over an offered
// key: it must contain every component primaryKeyComponentsToCompare named.
func comparisonKeyIdentifiesRecordInEveryLeg(
	comparisonValues []values.Value,
	mustCompare []values.Value,
) bool {
	for _, value := range mustCompare {
		if !containsIntersectionValue(comparisonValues, value) {
			return false
		}
	}
	return true
}

// widenedPartsTakeTheMergeDirection resets a part the MERGED ordering binds
// FIXED back to FIXED so AdjustFixedBindings gives it the merge's direction.
// Such a part is in the key only because the intersector widened it (Java's
// filter never offers a fixed value), and DirectionalOrderingParts stamps it
// with the REQUESTED direction when the request names it. That direction is
// vacuous: the merged ordering binds the value FIXED because some leg fixes
// it, so every row the intersection emits carries that one value and any
// requested direction on it is satisfied by the output as it stands. Keeping
// the stamp would make `ORDER BY pk2 DESC, pk1` produce the parts
// [pk1 ASC, pk2 DESC] — a mixed key no leg delivers and
// NaturalComparisonKeyValues refuses — and forfeit the merge for a request the
// merged ordering satisfies. A part the merged ordering SORTS keeps its
// direction: that is the direction the merge takes, and the legs' own
// directions still decide, through everyLegDeliversComparisonKey, whether the
// merge is built at all.
func widenedPartsTakeTheMergeDirection(
	parts []properties.ProvidedOrderingPart,
	merged *properties.RichOrdering,
) []properties.ProvidedOrderingPart {
	result := make([]properties.ProvidedOrderingPart, len(parts))
	for i, part := range parts {
		result[i] = part
		if bindings := merged.GetBindingMap()[part.Value]; len(bindings) > 0 &&
			properties.AreAllBindingsFixed(bindings) {
			result[i].SortOrder = properties.ProvidedSortOrderFixed
		}
	}
	return result
}

// everyLegDeliversComparisonKey is the directed proof (RFC-247 step 4): the
// comparison key, with the directions the merge will use, must be an ordering
// EVERY leg satisfies on its own. The merged ordering cannot make that claim
// for a component the intersector widened into the key — once a leg fixes a
// value, combineBindingsForIntersection binds it FIXED in the merge and
// normalisation strips its edges, so the enumeration offers it in any position
// — but each leg's own ordering still knows: a leg that sorts pk2 only within
// pk1 refuses [pk2, pk1] (Satisfies filters the leg's poset to the requested
// values, and MapAll drops a value only once ALL its dependencies are gone,
// so the surviving pk2→pk1 edge contradicts the request); a leg that sorts
// pk2 only within a value the key omits loses pk2 in that filter and refuses
// the key outright; a leg that fixes the value satisfies any direction.
//
// This stands on NewRichOrdering chaining only a leg's NON-fixed keys: a
// fixed key has no edges and nothing depends on it, so filtering the
// (b, pk1) leg to {pk1, pk2} does not cascade through the fixed b. Pinned by
// TestNewRichOrdering_FixedKeysCarryNoEdges.
func everyLegDeliversComparisonKey(
	legOrderings []*properties.RichOrdering,
	parts []properties.ProvidedOrderingPart,
) bool {
	requestedParts := make([]properties.RequestedOrderingPart, 0, len(parts))
	for _, part := range parts {
		requestedParts = append(requestedParts, properties.RequestedOrderingPart{
			Value:     part.Value,
			SortOrder: part.SortOrder.ToRequestedSortOrder(),
		})
	}
	requested := properties.NewRequestedOrdering(
		requestedParts, properties.DistinctnessPreserveDistinctness, false,
	)
	for _, leg := range legOrderings {
		if !leg.Satisfies(requested) {
			return false
		}
	}
	return true
}

func containsIntersectionValue(haystack []values.Value, needle values.Value) bool {
	for _, value := range haystack {
		if intersectionValuesEqualIn(value, needle) {
			return true
		}
	}
	return false
}

// intersectionValuesEqualIn is orderingValuesEqualIn's counterpart for the
// primary-key intersection's own value lists (comparison keys, equality-bound
// values, the implicit record-type discriminators). Same TYPE dispatch and the
// same reason: a pair of plain FieldValues is decided by column identity alone,
// because ValuesStructurallyEqual compares two baked ordinal paths without
// comparing the layouts they index.
//
// Transitivity is load-bearing HERE in a way it is not anywhere else in the
// intersector, because adjustedIntersectionOrdering builds its key list through
// a `seen` dedup (containsIntersectionValue against the keys accepted so far).
// An intransitive comparator makes membership in `seen` depend on the order the
// keys were visited, so the same partition yields different comparison keys and
// different bindings on different runs. That is not a lost merge, it is a
// nondeterministic plan — which is why the FieldValue arm may not fall through
// even when it declines.
//
// The ordinal-free NAME bridge that used to sit under the structural arm is
// GONE, and it is unreachable rather than merely unused:
// CanBridgeOrderingFieldValues requires BOTH operands to be *FieldValue, and
// every such pair now returns from the arm above. Keeping a call that cannot
// fire would read as a live fallback for the very class the identity arm was
// made final over.
func intersectionValuesEqualIn(left, right values.Value) bool {
	if h := values.OrderingCensus(); h != nil {
		h.OrderingComparison(
			values.OrderingSiteIntersectionKeys, left, right,
			values.CanBridgeOrderingFieldValues,
		)
	}
	if values.OrderingFieldPair(left, right) {
		return values.SameOrderingColumn(left, right)
	}
	return values.ValuesStructurallyEqual(left, right)
}

func plainFieldComparisonParts(parts []properties.ProvidedOrderingPart) bool {
	for _, part := range parts {
		field, ok := values.AsFieldValue(part.Value)
		if !ok || field.ChildValue() == nil || field.Path() == nil || field.Path().Len() != 1 {
			return false
		}
	}
	return true
}

func intersectionComparisonKeySource(
	parts []properties.ProvidedOrderingPart,
) (values.QuantifiedObjectValue, bool) {
	var source values.QuantifiedObjectValue
	for _, part := range parts {
		field, isField := values.AsFieldValue(part.Value)
		if !isField || field.Path() == nil || field.Path().Len() != 1 {
			return nil, false
		}
		root, isRoot := values.AsQuantifiedObjectValue(field.ChildValue())
		if !isRoot || root.Correlation() != values.CurrentCorrelation() {
			return nil, false
		}
		if source == nil {
			source = root
			continue
		}
		if root != source {
			return nil, false
		}
	}
	return source, source != nil
}

// intersectionOrderingSources returns the exact current-row carriers that an
// access candidate itself used for top-level ordering fields in layout. The
// result is pointer-authoritative: an independently minted current QOV with the
// same flowed type is deliberately absent. The intersector uses this census to
// distinguish candidate-owned ordering metadata from a foreign phase root
// before it canonicalizes a cross-candidate comparison key.
func intersectionOrderingSources(
	ordering *properties.RichOrdering,
	layout *values.RecordType,
) []values.QuantifiedObjectValue {
	if ordering == nil || layout == nil {
		return nil
	}
	domain := values.OrdinalDomainOfType(layout)
	if !domain.IsKnown() {
		return nil
	}
	seen := make(map[values.QuantifiedObjectValue]struct{})
	var sources []values.QuantifiedObjectValue
	for _, key := range ordering.GetKeys() {
		field, isField := values.AsFieldValue(key)
		if !isField || field.Path() == nil || field.Path().Len() != 1 ||
			field.Path().RootDomain() != domain {
			continue
		}
		root, isRoot := values.AsQuantifiedObjectValue(field.ChildValue())
		if !isRoot || root.Correlation() != values.CurrentCorrelation() ||
			!sameExactType(root.FlowedType(), layout) {
			continue
		}
		if _, duplicate := seen[root]; duplicate {
			continue
		}
		seen[root] = struct{}{}
		sources = append(sources, root)
	}
	return sources
}

// canonicalizeIntersectionOrderingParts moves candidate-owned, top-level
// comparison fields onto one candidate carrier before the strict physical-plan
// constructor moves them to the intersection's output carrier. A common rich
// ordering can legitimately select TENANT from one index candidate and SEQ
// from another; those sources are different QOV pointers even though both
// index the same admitted record layout. Keeping the alternating roots makes a
// composite primary-key intersection unconstructible.
//
// The bridge is intentionally local to the intersector's candidate proof. It
// requires the unanimous row layout and admits only QOV pointers observed in
// those candidates' own orderings. Foreign named roots, independently minted
// current roots, different exact types/domains, and nested paths all decline.
// Parts are rebuilt copy-on-write from their proven ordinal, so neither a
// candidate ordering nor the caller's slice is mutated.
func canonicalizeIntersectionOrderingParts(
	parts []properties.ProvidedOrderingPart,
	layout *values.RecordType,
	canonical values.QuantifiedObjectValue,
	admitted map[values.QuantifiedObjectValue]struct{},
) ([]properties.ProvidedOrderingPart, values.QuantifiedObjectValue, bool) {
	if len(parts) == 0 || layout == nil || canonical == nil ||
		canonical.Correlation() != values.CurrentCorrelation() ||
		!sameExactType(canonical.FlowedType(), layout) {
		return nil, nil, false
	}
	if _, ok := admitted[canonical]; !ok {
		return nil, nil, false
	}
	domain := values.OrdinalDomainOfType(layout)
	if !domain.IsKnown() {
		return nil, nil, false
	}
	normalized := make([]properties.ProvidedOrderingPart, len(parts))
	for i, part := range parts {
		field, isField := values.AsFieldValue(part.Value)
		if !isField || field.Path() == nil || field.Path().Len() != 1 ||
			field.Path().RootDomain() != domain {
			return nil, nil, false
		}
		root, isRoot := values.AsQuantifiedObjectValue(field.ChildValue())
		if !isRoot || root.Correlation() != values.CurrentCorrelation() ||
			!sameExactType(root.FlowedType(), layout) {
			return nil, nil, false
		}
		if _, ok := admitted[root]; !ok {
			return nil, nil, false
		}
		resolved, err := values.ResolveFieldOrdinals(canonical, field.Path().Ordinals())
		if err != nil || !sameExactType(resolved.Type(), field.ResultType()) {
			return nil, nil, false
		}
		normalized[i] = properties.ProvidedOrderingPart{
			Value:     resolved,
			SortOrder: part.SortOrder,
		}
	}
	return normalized, canonical, true
}

func bakeIntersectionOrderingParts(
	parts []properties.ProvidedOrderingPart,
	scans []plans.RecordQueryPlan,
) []properties.ProvidedOrderingPart {
	valuesToBake := make([]values.Value, len(parts))
	for i, part := range parts {
		valuesToBake[i] = part.Value
	}
	baked := bakedIntersectionKeys(valuesToBake, scans)
	if baked == nil {
		return nil
	}
	result := make([]properties.ProvidedOrderingPart, len(parts))
	for i, part := range parts {
		result[i] = properties.ProvidedOrderingPart{
			Value:     baked[i],
			SortOrder: part.SortOrder,
		}
	}
	return result
}

func containsComparisonAlternative(
	alternatives []primaryKeyComparisonAlternative,
	parts []properties.ProvidedOrderingPart,
	reverse bool,
) bool {
	for _, alternative := range alternatives {
		if alternative.reverse != reverse || len(alternative.parts) != len(parts) {
			continue
		}
		equal := true
		for i := range parts {
			if alternative.parts[i].SortOrder != parts[i].SortOrder ||
				!values.ValuesStructurallyEqual(
					alternative.parts[i].Value,
					parts[i].Value,
				) {
				equal = false
				break
			}
		}
		if equal {
			return true
		}
	}
	return false
}
