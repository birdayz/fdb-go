// Portions derived from FoundationDB Record Layer (AbstractDataAccessRule.java,
// WithPrimaryKeyDataAccessRule.java, ChooseK.java),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// implicitFixedPrimaryKeyValues returns structural PK components that every
// leg fixes without an explicit scan comparison. A record-type discriminator
// is constant for a candidate over exactly one common record type; Java
// prepends the candidate's implicit equality parts before intersecting
// orderings. Go currently models only this implicit component.
func implicitFixedPrimaryKeyValues(
	partition []Vectored[*SingleMatchedAccess],
	pkValues []values.Value,
) []values.Value {
	var commonRecordType string
	for i, vectored := range partition {
		recordTypes := vectored.Value.GetPartialMatch().GetMatchCandidate().GetRecordTypes()
		if len(recordTypes) != 1 {
			return nil
		}
		if i == 0 {
			commonRecordType = recordTypes[0]
		} else if recordTypes[0] != commonRecordType {
			return nil
		}
	}
	var result []values.Value
	for _, pkValue := range pkValues {
		if _, ok := pkValue.(*values.RecordTypeValue); ok {
			result = append(result, pkValue)
		}
	}
	return result
}

// primaryKeyComponentsToCompare is the merge-soundness statement of a
// primary-key intersection, computed from the legs' OWN orderings: the merge
// cursor rests on "equal comparison keys across the legs ⇒ the same record",
// and a primary-key component may be OMITTED from the key only when every leg
// binds it FIXED and every leg fixes it to the same comparison. A component
// one leg sorts is not constant in that leg's stream; a component the legs
// fix to different constants is constant in each leg but differs between them
// (legs fixing VERSION = 1 and VERSION = 2 would align (id = 1, 1) with
// (id = 1, 2) on the key (ID) and emit a record for an empty conjunction).
// Either way it must be compared, and the intersector both offers it to the
// enumeration and requires it of every key (RFC-247).
//
// The same-comparison clause is asked with comparisonsEqual, the semantic
// equality the partial-match identity uses; a nil comparison equals nil,
// which is how the implicit record-type component every leg fixes without a
// scan comparison stays omittable. A component absent from a leg's ordering
// is not fixed there, so it must be compared — and, being absent from the
// merged ordering too, cannot be offered, so the partition declines.
//
// This deliberately diverges from Java's `isCompatibleComparisonKey`
// (AbstractDataAccessRule.java), which filters the primary key with the UNION
// of the legs' equality-bound values (`equalityBoundKeyValues` in
// WithPrimaryKeyDataAccessRule.java). That union is too permissive and produces
// a plan that returns wrong rows: over PRIMARY KEY (pk1, pk2) with indexes
// (b, pk1) and (pk2), `WHERE b = 1 AND pk2 = 3` intersects the legs on the key
// (pk1) alone — pk2 is equality-bound in the (pk2) leg, so the union drops it —
// while the (b, pk1) leg carries several records per pk1 that differ only in
// pk2. Measured on Java 4.12.11.0: `COVERING(TI_PK2) ∩ COVERING(TI_B_PK1)
// COMPARE BY (_.PK1)` returns every pk2 = 3 record regardless of b
// (conformance/pk_intersection_leg_bound_key_java_probe_test.go pins both
// engines' answers; TODO.md section 9 books the upstream report). Go compares
// on (pk1, pk2) there, a merge Java cannot express soundly.
func primaryKeyComponentsToCompare(
	pkValues []values.Value,
	legOrderings []*properties.RichOrdering,
) []values.Value {
	var mustCompare []values.Value
	for _, pkValue := range pkValues {
		var first *predicates.Comparison
		haveFirst := false
		for _, leg := range legOrderings {
			comparison, fixed := legFixedComparison(leg, pkValue)
			if !fixed {
				mustCompare = append(mustCompare, pkValue)
				break
			}
			if !haveFirst {
				first, haveFirst = comparison, true
				continue
			}
			if !comparisonsEqual(first, comparison) {
				mustCompare = append(mustCompare, pkValue)
				break
			}
		}
	}
	return mustCompare
}

// legFixedComparison reports whether a leg's ordering binds value FIXED to ONE
// comparison this proof can read, and that comparison (nil for the implicit
// record-type component, which adjustedIntersectionOrdering binds
// FixedBinding(nil) in every leg).
//
// It fails CLOSED, because "fixed" here means "omittable from the comparison
// key", and an omission this proof cannot justify is the unsound (ID)-only
// merge RFC-247 exists to close. A leg carrying more than one binding for the
// value, or a FIXED payload that is not a *predicates.Comparison (the plans
// package stores a *ComparisonRange in its own FIXED bindings; a hand-built
// ordering may store a string), reports NOT fixed — the component is then
// compared, which is always sound. Only a nil payload is read as the implicit
// component; a payload of another type must not collapse into it, or two legs
// fixing a component to different constants would compare "nil == nil" and
// drop it.
func legFixedComparison(
	leg *properties.RichOrdering,
	value values.Value,
) (*predicates.Comparison, bool) {
	for _, key := range leg.GetKeys() {
		if !intersectionValuesEqualIn(key, value) {
			continue
		}
		bindings := leg.GetBindingMap()[key]
		if len(bindings) != 1 || !bindings[0].IsFixed() {
			return nil, false
		}
		payload := bindings[0].GetComparison()
		if payload == nil {
			return nil, true
		}
		comparison, ok := payload.(*predicates.Comparison)
		if !ok || comparison == nil {
			return nil, false
		}
		return comparison, true
	}
	return nil, false
}

// commonPrimaryKeyValuesForPartition prefers the candidate-carried
// STRUCTURAL primary key used by PrimaryKeyProperty. If any candidate exposes
// that contract, every leg must expose the same non-nil Value list; mixing it
// with the legacy name-only metadata would erase record-type prefixes or
// nesting. Test doubles and older specialized candidates that expose no
// structural contract at all retain the single-record-type PlanContext
// fallback below.
func commonPrimaryKeyValuesForPartition(
	accesses []Vectored[*SingleMatchedAccess],
	ctx PlanContext,
) []values.Value {
	var common []values.Value
	exposedStructural := false
	missingStructural := false
	for _, vectored := range accesses {
		candidate := vectored.Value.GetPartialMatch().GetMatchCandidate()
		provider, exposed := candidate.(interface {
			GetCommonPrimaryKeyValues() []values.Value
		})
		if !exposed {
			missingStructural = true
			continue
		}
		exposedStructural = true
		pk := provider.GetCommonPrimaryKeyValues()
		if len(pk) == 0 {
			return nil
		}
		if common == nil {
			common = append([]values.Value(nil), pk...)
			continue
		}
		if len(common) != len(pk) {
			return nil
		}
		for i := range common {
			if !values.ValuesStructurallyEqual(common[i], pk[i]) {
				return nil
			}
		}
	}
	if exposedStructural {
		if missingStructural {
			return nil
		}
		return bakeIntersectionPrimaryKeyValues(accesses, common)
	}
	return bakeIntersectionPrimaryKeyValues(accesses, commonPrimaryKeyValues(accesses, ctx))
}

// bakeIntersectionPrimaryKeyValues states the layout each primary-key
// comparison key's ordinal indexes: the partition's ONE common record row.
//
// This is the domain rule for intersection keys, applied at the first place the
// domain is knowable. Every producer upstream is deliberately layout-free: the
// metadata translation (metadataIndexDef.IndexCommonPrimaryKeyValues, over
// TranslatePrimaryKeyToValues) describes a record type's key structure and has
// no row to resolve it against, and the PlanContext fallback below has only
// column names. The row layout belongs to the CANDIDATES, so the partition is
// where a name can become an ordinal — and it must happen here, because the
// comparison keys are compared against the legs' matched ordering parts, which
// ARE domained (bakeOrderingColumnIn), and a lazy key cannot meet a baked one
// under type dispatch.
//
// The layout is the record row and never a per-index entry layout: the keys
// exist for CROSS-LEG comparison, so per-index domains would hand two legs two
// different tokens for the same primary-key column and the merged ordering would
// come out empty. It also sits consistently beside the *RecordTypeValue
// discriminators in the same key list, which are record-level too and are left
// exactly as they are — a discriminator is not a column of any row and has no
// ordinal to state.
//
// A key that cannot be resolved is left LAZY rather than guessed. That is the
// fail-closed direction and it costs an intersection candidate, not a wrong
// answer: the comparator declines the unaddressable key, the free-primary-key
// proof fails, and the partition simply does not produce an intersection.
func bakeIntersectionPrimaryKeyValues(
	accesses []Vectored[*SingleMatchedAccess],
	pk []values.Value,
) []values.Value {
	if len(pk) == 0 {
		return pk
	}
	layout := intersectionKeyLayout(accesses)
	if layout == nil {
		return pk
	}
	out := make([]values.Value, len(pk))
	for i, v := range pk {
		out[i] = v
		field, isField := values.AsFieldValue(v)
		if !isField {
			continue
		}
		if qov, ok := values.AsQuantifiedObjectValue(field.ChildValue()); ok &&
			sameExactType(qov.FlowedType(), layout) {
			// Structural PK metadata is rooted at the synthetic
			// __primary_key_metadata correlation. The intersection ordering is
			// rooted at the stable owner-current carrier minted for this exact row
			// layout. Equal type/domain is not enough: SameOrderingColumn correctly
			// rejects two distinct named roots, so preserving the metadata root
			// makes ID#0 fail to match the legs' _current.ID#0 and eliminates every
			// intersection. Re-resolve the already-admitted ordinal path on the
			// canonical carrier; this preserves nested PK structure without a
			// display-name lookup.
			carrier, carrierOK := orderingKeyCarrier(layout)
			if !carrierOK || field.Path() == nil || field.Path().Len() == 0 {
				out[i] = nil
				continue
			}
			resolved, err := values.ResolveFieldOrdinals(carrier, field.Path().Ordinals())
			if err != nil {
				out[i] = nil
				continue
			}
			out[i] = resolved
			continue
		}
		out[i] = bakeOrderingColumnIn(layout, field.DisplayName())
	}
	return out
}

// intersectionKeyLayout returns the ONE record row layout every leg of the
// partition agrees its ordering keys are domained in, or nil.
//
// Unanimity is required, not majority or first: a token from one leg's layout
// stamped onto another leg's keys is precisely the ordinal-across-layouts
// conflation the domain exists to refuse. Agreement is tested on the DOMAIN
// TOKEN rather than on pointer identity of the RecordType, because the legs
// reach their layout through different candidate kinds and build it separately.
func intersectionKeyLayout(
	accesses []Vectored[*SingleMatchedAccess],
) *values.RecordType {
	var layout *values.RecordType
	var domain values.OrdinalDomain
	for _, vectored := range accesses {
		candidate := vectored.Value.GetPartialMatch().GetMatchCandidate()
		provider, ok := candidate.(orderingKeyLayoutProvider)
		if !ok {
			return nil
		}
		rt := provider.orderingKeyLayout()
		if rt == nil {
			return nil
		}
		rtDomain := values.OrdinalDomainOfType(rt)
		if !rtDomain.IsKnown() {
			return nil
		}
		if layout == nil {
			layout, domain = rt, rtDomain
			continue
		}
		if rtDomain != domain {
			return nil
		}
	}
	return layout
}

// orderingKeyLayoutProvider is implemented by the match candidates that can name
// the ONE record row layout their ordering keys are domained in. Both
// implementations return nil rather than choosing when their index or scan
// serves more than one row layout.
type orderingKeyLayoutProvider interface {
	orderingKeyLayout() *values.RecordType
}

func commonPrimaryKeyValues(accesses []Vectored[*SingleMatchedAccess], ctx PlanContext) []values.Value {
	if len(accesses) == 0 {
		return nil
	}

	var commonTypes []string
	for _, v := range accesses {
		types := v.Value.GetPartialMatch().GetMatchCandidate().GetRecordTypes()
		if len(types) == 0 {
			return nil
		}
		if commonTypes == nil {
			commonTypes = types
		} else if !slices.Equal(commonTypes, types) {
			return nil
		}
	}

	if len(commonTypes) != 1 {
		return nil
	}

	pkCols := ctx.GetPrimaryKeyColumns(commonTypes[0])
	if len(pkCols) == 0 {
		return nil
	}

	layout := intersectionKeyLayout(accesses)
	if layout == nil {
		return nil
	}
	return resolvedColumnsInRow(layout, pkCols)
}

// bakedIntersectionKeys resolves the name-only pk comparison keys against
// the legs' flowed row layout. EVERY leg must flow the same RecordType
// (the commonPrimaryKeyValues gate already pins one record type; the
// layout check is leg-order-agnostic so a single layout-less leg —
// whatever its slot — declines the candidate). The ordinal row model has
// no runtime name-resolution fallback: an unbaked FieldValue fails LOUD
// at merge time (OrdinalResolutionError), so a comparison key that
// cannot bake is a plan-time DECLINE of the intersection candidate,
// never a runtime error. Returns nil when any key stays unbaked.
func bakedIntersectionKeys(pkValues []values.Value, legs []plans.RecordQueryPlan) []values.Value {
	var rowType *values.RecordType
	for _, leg := range legs {
		if h := values.Census(); h != nil {
			h.ResultTypeRead("bakedIntersectionKeys", leg.GetResultType())
		}
		rt, isRT := leg.GetResultType().(*values.RecordType)
		if !isRT {
			return nil
		}
		if rowType == nil {
			rowType = rt
			continue
		}
		if !rowType.Equals(rt) {
			return nil
		}
	}
	baked := bakeMergeComparisonKeys(pkValues, nil, rowType)
	for _, k := range baked {
		fv, isFV := values.AsFieldValue(k)
		if !isFV || fv.ChildValue() == nil || fv.Path() == nil || fv.Path().Len() != 1 {
			return nil
		}
		ordinal, unique := uniqueUpperFieldIndex(rowType, fv.DisplayName())
		if !unique || fv.Path().Ordinals()[0] != ordinal {
			return nil
		}
	}
	return baked
}
