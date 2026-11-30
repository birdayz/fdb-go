// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, MatchIntermediateRule.java,
// MatchCandidate.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import "fdb.dev/internal/recordlayer/query/plan/cascades/values"

// comparandIndependentOfSource reports whether comparand can be bound into a scan
// range over the matched source — i.e. it is evaluable WITHOUT a row of that source.
// It is independent iff:
//   - its correlation set is non-empty and EXCLUDES
//     sourceAlias — a pure OUTER correlation (the valid join-probe comparand,
//     `a = outer.fk`); or
//   - it references no column at all — a constant/literal (`a = 5`).
//
// It is NOT independent (→ leave the predicate residual) when it reads the matched
// source's own row: directly or via a merge RC (correlation includes sourceAlias),
// or as a FLAT FieldValue whose source correlation has been elided (a bare column
// of the scanned row, the `b = a` self-comparison case → circular range → 0 rows).
func comparandIndependentOfSource(comparand values.Value, sourceAlias values.CorrelationIdentifier) bool {
	if comparand == nil {
		// A unary comparison (IS [NOT] NULL) binds a null-range with no comparand —
		// nothing to evaluate against a source row, so no circular range is possible.
		return true
	}
	cc := values.GetCorrelatedToOfValue(comparand)
	if _, ofSource := cc[sourceAlias]; ofSource {
		return false
	}
	if len(cc) > 0 {
		return true // correlated only to OTHER alias(es) → outer, independently evaluable
	}
	// Empty correlation: independent only if it reads no column — a constant. A bare
	// FieldValue (a source column with its correlation elided) is NOT independent.
	readsColumn := false
	values.WalkValue(comparand, func(node values.Value) bool {
		if _, ok := values.AsFieldValue(node); ok {
			readsColumn = true
			return false
		}
		return true
	})
	return !readsColumn
}

// expressionMatchesPlaceholder is Java's semanticEquals of a query expression
// and a candidate key Value under the matched quantifiers' correspondence
// (source alias to the candidate's base): an expression index key such as
// ArithmeticValue(bitand, D, 1). Its literals compare by value, which is sound
// because the plan cache keys on the literal text (value_equivalence.go).
func expressionMatchesPlaceholder(queryValue, placeholderValue values.Value, sourceAlias values.CorrelationIdentifier) bool {
	if queryValue == nil || placeholderValue == nil {
		return false
	}
	if _, isField := values.AsFieldValue(placeholderValue); isField || len(placeholderValue.Children()) == 0 {
		return false
	}
	roots := values.GetCorrelatedToOfValue(placeholderValue)
	if len(roots) != 1 {
		return false
	}
	var candidateBase values.CorrelationIdentifier
	for root := range roots {
		candidateBase = root
	}
	aliases, err := values.NewAliasMap([]values.AliasPair{{Source: sourceAlias, Target: candidateBase}})
	if err != nil {
		return false
	}
	return values.SemanticEqualsUnderAliasMap(queryValue, placeholderValue, aliases)
}

// valuesMatchColumn reports whether a query column operand and a candidate
// placeholder value denote the same column. Column identity routes through the
// match-domain name-path comparison (values.ColumnNamePathsEqual): the full
// accessor path, not the leaf name, so a nested `addr.city` never binds a
// same-leaf-named top-level `city` index. The comparison is
// representation-agnostic — a resolver-baked query ref matches a lazy candidate
// over the same column (the candidate is name-based by construction; the query
// side may be baked) — and alias-invariant at the root, which is why the
// alias-map bridge the pre-name-path design needed is unnecessary. The caller's
// outer-correlation guard has already established both operands are over the
// matched source. CardinalityValue is a transparent wrapper handled by the same
// primitive; a complex non-column value (arithmetic, cast, …) that is not a
// distance key matches only by exact structural equality.
func valuesMatchColumn(queryValue, placeholderValue values.Value) bool {
	if queryValue == nil || placeholderValue == nil {
		return false
	}

	// A primitive fanout element is the whole flowed object of the Explode
	// quantifier, not a FieldValue beneath it. The query and candidate use
	// different correlation identities, so structural equality cannot prove
	// the match and AccessorNamePath correctly has no field path to compare.
	// At this call site bindOrientedComparison has already proved that the query
	// QOV belongs to the matched source; the candidate QOV is the placeholder's
	// own flowed element. Both-QOV is therefore the scalar-element analogue of
	// equal accessor paths. Never broaden one-QOV/one-FieldValue.
	if _, queryIsObject := values.AsQuantifiedObjectValue(queryValue); queryIsObject {
		if _, placeholderIsObject := values.AsQuantifiedObjectValue(placeholderValue); !placeholderIsObject {
			return false
		}
		// The whole-object equivalence is only valid for concrete primitive
		// query elements. Stored-record candidate row types intentionally keep
		// descriptor fields UNKNOWN, so the candidate Explode QOV can remain
		// UNKNOWN even though the FAN_OUT AST proves that this whole-object
		// placeholder is an element key. Do not accept an UNKNOWN query value:
		// unlike the candidate shape, it carries no proof that the compared
		// whole object is scalar.
		if queryValue.Type() == nil ||
			!queryValue.Type().Code().IsPrimitive() ||
			placeholderValue.Type() == nil {
			return false
		}
		placeholderCode := placeholderValue.Type().Code()
		return placeholderCode.IsPrimitive() ||
			placeholderCode == values.TypeCodeUnknown
	}
	// Fast path / complex-expression path: exact structural equality (same
	// representation and aliases — arithmetic, casts, expression-index keys the
	// name-path primitive does not model).
	if values.ValuesStructurallyEqual(queryValue, placeholderValue) {
		return true
	}
	// Vector K-NN distance key: same metric class + same partition/argument
	// column paths.
	if distanceRowNumberValuesMatch(queryValue, placeholderValue) {
		return true
	}
	// Column identity across the mixed baked/lazy representation and any nested
	// accessor path — the wrong-column bind the leaf-name compare produced.
	return values.ColumnNamePathsEqual(queryValue, placeholderValue)
}

// distanceRowNumberValuesMatch reports whether a and b are the same
// distance-row-number metric class with matching partition + argument column
// accessor paths (alias-invariant at the root).
func distanceRowNumberValuesMatch(a, b values.Value) bool {
	ma, wa, oka := distanceRowNumberWindowed(a)
	mb, wb, okb := distanceRowNumberWindowed(b)
	if !oka || !okb || ma != mb {
		return false
	}
	return columnPathListsMatch(wa.PartitioningValues, wb.PartitioningValues) &&
		columnPathListsMatch(wa.ArgumentValues, wb.ArgumentValues)
}

// distanceRowNumberWindowed returns a metric tag + the embedded WindowedValue
// for the distance-row-number value variants, or ok=false otherwise.
func distanceRowNumberWindowed(v values.Value) (string, *values.WindowedValue, bool) {
	switch t := v.(type) {
	case *values.EuclideanDistanceRowNumberValue:
		return "euclidean", &t.WindowedValue, true
	case *values.EuclideanSquareDistanceRowNumberValue:
		return "euclidean_square", &t.WindowedValue, true
	case *values.CosineDistanceRowNumberValue:
		return "cosine", &t.WindowedValue, true
	case *values.DotProductDistanceRowNumberValue:
		return "dot_product", &t.WindowedValue, true
	default:
		return "", nil, false
	}
}

// columnPathListsMatch reports whether two column-value lists are positionally
// equal by accessor name path — the path-aware replacement for a leaf-name list
// compare, so a nested partition/argument column is not conflated with a
// same-leaf-named top-level one.
func columnPathListsMatch(a, b []values.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !values.ColumnNamePathsEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}
