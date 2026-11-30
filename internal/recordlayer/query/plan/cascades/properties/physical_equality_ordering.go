package properties

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// TupleKeyUniquenessMatchesLogicalEquality reports whether uniqueness of a raw
// FDB tuple key implies uniqueness under the engine's logical row-equality
// relation. The type vector must be authoritative and exactly aligned with the
// whole key. FLOAT/DOUBLE fail because FDB preserves distinct raw NaN
// sign/payload encodings while logical DISTINCT canonicalizes every NaN. (The
// logical row comparator does distinguish signed zero; predicate `=` is the
// operation that equates the zero signs.) Nullable components are safe here:
// a primary tuple key can contain only one raw nil value at a coordinate.
func TupleKeyUniquenessMatchesLogicalEquality(
	physicalTypes []values.Type,
	keyColumnCount int,
) bool {
	if keyColumnCount <= 0 || len(physicalTypes) != keyColumnCount {
		return false
	}
	for i := 0; i < keyColumnCount; i++ {
		if !ValueIdentityMatchesLogicalEquality(physicalTypes[i]) {
			return false
		}
	}
	return true
}

// ValueIdentityMatchesLogicalEquality reports whether the runtime's lossless
// physical identity for a value agrees with SQL row equality. It is recursive
// because ARRAY/STRUCT group keys and DISTINCT rows can contain floating values
// below the top level. Unknown/ANY types fail closed: a visible literal or Go
// carrier cannot substitute for missing authoritative metadata.
func ValueIdentityMatchesLogicalEquality(typ values.Type) bool {
	if typ == nil {
		return false
	}
	switch typed := typ.(type) {
	case *values.RecordType:
		for _, field := range typed.Fields {
			if !ValueIdentityMatchesLogicalEquality(field.FieldType) {
				return false
			}
		}
		return true
	case *values.ArrayType:
		return typed.ElementType != nil && ValueIdentityMatchesLogicalEquality(typed.ElementType)
	case *values.RelationType:
		// Relations are streams, not scalar key coordinates.
		return false
	}
	switch typ.Code() {
	case values.TypeCodeUnknown, values.TypeCodeAny,
		values.TypeCodeFloat, values.TypeCodeDouble,
		values.TypeCodeRecord, values.TypeCodeArray, values.TypeCodeRelation:
		return false
	default:
		return true
	}
}

// SecondaryUniqueKeyGloballyEnforced reports whether a secondary UNIQUE
// declaration is a true uniqueness invariant over every stored index entry.
// Under the engine's NULLS DISTINCT policy, that additionally requires
// authoritative NOT NULL metadata for every indexed key component.
// This stronger global proof is used for DISTINCT elimination and
// strict-ordering claims; point probes use ProvenFullEqualityMultiplicity,
// which can still prove individual supported probes on a nullable/floating
// unique index.
func SecondaryUniqueKeyGloballyEnforced(physicalTypes []values.Type, keyColumnCount int) bool {
	return SecondaryUniqueKeyEnforcedOnStream(physicalTypes, keyColumnCount, nil)
}

// SecondaryUniqueKeyEnforcedOnStream is the same proof restricted to ONE STREAM
// rather than to every possible one, and it is the difference between a fact
// about the catalog and a fact about the rows actually arriving.
//
// The exempt set of a UNIQUE index is the entries on which the declaration
// constrains nothing, or constrains something finer than logical row equality:
// NULL components (under NULLS DISTINCT the uniqueness check is SKIPPED, so one
// NULL prefix legitimately holds arbitrarily many entries) and raw-NaN
// components (distinct tuple encodings that the dedup key canonicalizes to one
// value). The proof a consumer needs is that the exempt set is EMPTY here.
//
// nullRejectedByStream[i] asserts that no row reaching the consumer can carry a
// NULL in key component i — established upstream by a NULL-rejecting predicate,
// never by this function. Where it is true, the component's declared nullability
// is no longer the deciding fact and the metadata clause is satisfied on this
// stream. A nil or short slice asserts nothing, which is what makes the
// zero-argument form above the strictly stronger catalog-wide question.
//
// The FLOAT/DOUBLE half is deliberately NOT overridable. A predicate that
// rejects NULL says nothing about NaN — `d IS NOT NULL` admits every NaN
// encoding — so the raw-NaN half of the exempt set survives any NULL rejection
// and TupleKeyUniquenessMatchesLogicalEquality stays absolute.
func SecondaryUniqueKeyEnforcedOnStream(
	physicalTypes []values.Type, keyColumnCount int, nullRejectedByStream []bool,
) bool {
	if !TupleKeyUniquenessMatchesLogicalEquality(physicalTypes, keyColumnCount) {
		return false
	}
	for i := 0; i < keyColumnCount; i++ {
		physicalType := physicalEqualityTypeAt(physicalTypes, i)
		if !physicalType.IsNullable() {
			continue
		}
		if i < len(nullRejectedByStream) && nullRejectedByStream[i] {
			continue
		}
		return false
	}
	return true
}

// keyOrderingCongruence answers two questions about one key coordinate, and the
// SECOND one is what a bare boolean gets wrong.
//
// Congruent says physical tuple order at this coordinate agrees with the query
// comparator for the rows the scan selects. Terminal says the agreement does
// NOT extend to the coordinates after it, so the ordering claim must stop here.
//
// Terminality exists because of the NaN tie class. Every NaN is ONE logical
// value, but it is spread over many distinct physical keys in two separate
// blocks. Within that tie class the next coordinate therefore comes back in
// NaN-PAYLOAD order rather than its own. Concretely, for an index on (v, w):
//
//	ORDER BY v, w  over rows with several NaN payloads
//	physical: nan(p1)/1 nan(p1)/2 nan(p2)/1 nan(p2)/2
//	logical:  nan/1     nan/1     nan/2     nan/2
//
// so claiming w is ordered under a NaN-relaxed v silently returns rows in the
// wrong order. The relaxation is sound FOR v and false for everything after it.
//
// This is corroborated by the binder: bindScanComparisonsToRangeSet splits
// exactly ONE coordinate, so binding a range set can never license a claim
// beyond the first non-equality coordinate.
type keyOrderingCongruence struct {
	Congruent bool
	Terminal  bool
}

// floatOrderedBounds classifies the ordered bounds on a float coordinate.
func floatOrderedBounds(cr *predicates.ComparisonRange) (hasLow, hasHigh bool) {
	if cr == nil {
		return false, false
	}
	for _, comparison := range cr.GetInequalityComparisons() {
		if comparison == nil {
			continue
		}
		switch comparison.Type {
		case predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
			hasLow = true
		case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq:
			hasHigh = true
		}
	}
	return hasLow, hasHigh
}

func keyOrderingCongruenceAt(
	cr *predicates.ComparisonRange,
	physicalType values.Type,
) keyOrderingCongruence {
	if cr != nil && cr.IsEquality() {
		component := PhysicalEqualityShapeForComponent(cr, physicalType, false)
		congruent := component.LogicalEquality &&
			!component.UnsupportedKnownNaN &&
			(component.PhysicallyFixed || component.MayFanOut || component.Unsatisfiable)
		return keyOrderingCongruence{Congruent: congruent}
	}
	if physicalEqualityTypeUnknown(physicalType) {
		return keyOrderingCongruence{}
	}
	if physicalType.Code() != values.TypeCodeFloat &&
		physicalType.Code() != values.TypeCodeDouble {
		return keyOrderingCongruence{Congruent: true}
	}
	if cr != nil && cr.IsInequality() {
		if ComparisonRangeHasUnsupportedKnownNaN(cr, physicalType) {
			return keyOrderingCongruence{}
		}
		hasLow, hasHigh := floatOrderedBounds(cr)
		switch {
		case hasLow && hasHigh:
			// A two-sided finite range contains NO NaN at all, so there is no
			// tie class and physical order agrees with logical order for this
			// coordinate AND everything after it.
			return keyOrderingCongruence{Congruent: true}
		case hasLow || hasHigh:
			// One-sided: an upper bound is one range starting at -Inf; a lower
			// bound is the numeric range followed by the negative-NaN block.
			// Both are correct FOR THIS COORDINATE only.
			return keyOrderingCongruence{Congruent: true, Terminal: true}
		default:
			// IS NOT NULL alone. The binder emits ONE raw range for it — no
			// block split — so the negative NaNs come back first. Not congruent.
			return keyOrderingCongruence{}
		}
	}
	// UNBOUND: congruent for nobody. Nothing splits the negative-NaN block off
	// the bottom of the key space, so a raw scan delivers logically-greatest
	// rows first. The scan used to split it precisely so this could be claimed;
	// that split was removed because it changed no plan anyone could measure
	// and charged four range opens to every float-suffixed scan.
	return keyOrderingCongruence{}
}

// PhysicalKeyOrderingCongruent reports whether FDB tuple order at one key
// coordinate is congruent with the query comparator for the rows selected by
// cr. It does NOT say whether the following coordinates are also ordered; use
// PhysicalOrderingPrefixLength, which honours terminality.
func PhysicalKeyOrderingCongruent(
	cr *predicates.ComparisonRange,
	physicalType values.Type,
) bool {
	return keyOrderingCongruenceAt(cr, physicalType).Congruent
}

// PhysicalOrderingPrefixEndsTerminal reports whether the usable ordering prefix
// stops because a coordinate was TERMINAL rather than because it ran out of
// key.
//
// Callers that extend an ordering PAST the key — an index scan appending its
// trimmed primary-key suffix, say — must consult this. "I used every index
// column" is not the same as "the ordering continues": a float coordinate
// relaxed through the NaN tie class is usable AND final, so a suffix appended
// after it is inside the tie and comes back in NaN-payload order.
func PhysicalOrderingPrefixEndsTerminal(
	comps []*predicates.ComparisonRange,
	physicalTypes []values.Type,
	n int,
) bool {
	for i := 0; i < n; i++ {
		physicalType := physicalEqualityTypeAt(physicalTypes, i)
		var cr *predicates.ComparisonRange
		if i < len(comps) {
			cr = comps[i]
		}
		congruence := keyOrderingCongruenceAt(cr, physicalType)
		if !congruence.Congruent {
			return false
		}
		if congruence.Terminal {
			return true
		}
	}
	return false
}

func PhysicalOrderingPrefixLength(
	comps []*predicates.ComparisonRange,
	physicalTypes []values.Type,
	n int,
) int {
	return physicalOrderingPrefixLength(comps, physicalTypes, n)
}

// physicalOrderingPrefixLength walks the key and stops at the FIRST coordinate
// that is either incongruent (excluded) or terminal (included, but nothing
// after it). Returning n whenever every coordinate is congruent is the bug this
// replaces: a coordinate congruent only through the NaN tie class orders
// itself and scrambles its successors.
func physicalOrderingPrefixLength(
	comps []*predicates.ComparisonRange,
	physicalTypes []values.Type,
	n int,
) int {
	for i := 0; i < n; i++ {
		physicalType := physicalEqualityTypeAt(physicalTypes, i)
		var cr *predicates.ComparisonRange
		if i < len(comps) {
			cr = comps[i]
		}
		congruence := keyOrderingCongruenceAt(cr, physicalType)
		if !congruence.Congruent {
			return i
		}
		if congruence.Terminal {
			return i + 1
		}
	}
	return n
}
