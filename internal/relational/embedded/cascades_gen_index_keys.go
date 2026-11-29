// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/unicode15"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// indexColumnFunctionTags flattens a key expression into per-column function
// tags, parallel to KeyExpression.FieldNames(). A *CardinalityFunctionKeyExpression
// contributes one cardinality-tagged column (its argument's single field name);
// every other atomic key contributes a "" (plain) tag per field name it
// produces. Composite keys concatenate their children's tags, mirroring
// FieldNames()'s flattening so the two slices stay index-aligned.
func indexColumnFunctionTags(expr recordlayer.KeyExpression) []string {
	switch e := expr.(type) {
	case *recordlayer.CardinalityFunctionKeyExpression:
		n := e.ColumnSize()
		if n == 0 {
			n = 1
		}
		tags := make([]string, n)
		tags[0] = cascades.FunctionKindCardinality
		return tags
	case *recordlayer.FunctionKeyExpression:
		// A function key column is tagged with the function whose Value the
		// candidate's expansion builds (FunctionKeyExpression.toValue): an
		// order function's ToOrderedBytesValue, a long-arithmetic function's
		// ArithmeticValue. Any other function, an application's of the same
		// name included, stays "" and the candidate declines the mismatch.
		if _, isOrder := cascades.OrderFunctionDirection(e.Name()); isOrder ||
			recordlayer.IsLongArithmeticFunction(e.Name()) {
			return []string{e.Name()}
		}
		return []string{""}
	case *recordlayer.KeyWithValueExpression:
		// Tags stay parallel to IndexColumnNames — the KEY part only.
		tags := indexColumnFunctionTags(e.InnerKey())
		if e.SplitPoint() <= len(tags) {
			return tags[:e.SplitPoint()]
		}
		return tags
	case *recordlayer.CompositeKeyExpression:
		var tags []string
		for _, child := range e.SubKeyExpressions() {
			tags = append(tags, indexColumnFunctionTags(child)...)
		}
		return tags
	default:
		// A nesting parent contributes a path segment but no tuple column,
		// so ColumnSize — not FieldNames length — is the parallel-list
		// authority.
		columnSize := expr.ColumnSize()
		if columnSize == 0 {
			return []string{""}
		}
		return make([]string, columnSize)
	}
}

// indexTrimmableKeyColumnNames are the key columns that are top-level fields:
// the only ones a primary-key field equals, as Index.TrimPrimaryKey compares
// key expressions (a nested S.X, CARDINALITY(X) or a version is not field X).
func indexTrimmableKeyColumnNames(expression *metadatapb.KeyExpression) []string {
	var names []string
	for _, name := range indexKeyColumnFields(expression) {
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// indexKeyColumnFields is one entry per key column: the top-level field it is,
// or "" for any other column.
func indexKeyColumnFields(expression *metadatapb.KeyExpression) []string {
	switch {
	case expression == nil:
		return nil
	case expression.Field != nil:
		return []string{expression.Field.GetFieldName()}
	case expression.Then != nil:
		var names []string
		for _, child := range expression.Then.GetChild() {
			names = append(names, indexKeyColumnFields(child)...)
		}
		return names
	case expression.KeyWithValue != nil:
		names := indexKeyColumnFields(expression.KeyWithValue.GetInnerKey())
		if split := int(expression.KeyWithValue.GetSplitPoint()); split >= 0 && split < len(names) {
			return names[:split]
		}
		return names
	default:
		key, err := recordlayer.KeyExpressionFromProto(expression)
		if err != nil || key == nil {
			return []string{""}
		}
		return make([]string, key.ColumnSize())
	}
}

func indexKeyColumnNames(expression *metadatapb.KeyExpression) ([]string, bool) {
	if expression == nil {
		return nil, false
	}
	switch {
	case expression.Field != nil:
		if expression.Field.FieldName == nil {
			return nil, false
		}
		return []string{expression.Field.GetFieldName()}, true
	case expression.Then != nil:
		var names []string
		for _, child := range expression.Then.GetChild() {
			childNames, ok := indexKeyColumnNames(child)
			if !ok {
				return nil, false
			}
			names = append(names, childNames...)
		}
		return names, true
	case expression.Nesting != nil:
		// The NullableArrayWrapper hop is storage-only: field(X).nest(
		// field("values", FAN_OUT/CONCATENATE)) is the stored spelling of the
		// wrapped nullable array column X — the LOGICAL key column is X, not
		// "values" (Java collapses the hop in
		// KeyExpressionExpansionVisitor via NullableArrayTypeUtils.matchArrayWrapper).
		if p := expression.Nesting.GetParent(); p != nil && p.GetFanType() == metadatapb.Field_SCALAR {
			if cf := expression.Nesting.GetChild().GetField(); cf != nil &&
				cf.GetFieldName() == values.WrappedArrayValuesFieldName &&
				(cf.GetFanType() == metadatapb.Field_FAN_OUT || cf.GetFanType() == metadatapb.Field_CONCATENATE) {
				return []string{p.GetFieldName()}, true
			}
		}
		return indexKeyColumnNames(expression.Nesting.GetChild())
	case expression.Function != nil:
		// One column, named by the field its single argument reads.
		return []string{cascades.FunctionKeyColumnName(expression.Function)}, true
	case expression.Grouping != nil:
		return indexKeyColumnNames(expression.Grouping.GetWholeKey())
	case expression.KeyWithValue != nil:
		// Only the KEY part of a covering (KeyWithValue) root names key
		// columns: the split point is the key/value boundary
		// (KeyWithValueExpression.getColumnSize() returns it, and Java's
		// expansion visits the inner key under exactly that split —
		// ValueIndexExpansionVisitor.java:109-115). Recursing without the
		// truncation reported every VALUE column as a key column, which is
		// the wrong-column-set defect RFC-202 D10(a) names: sargable aliases
		// and scan-prefix positions past the split would address entry
		// columns that live in the FDB VALUE, not the key.
		names, ok := indexKeyColumnNames(expression.KeyWithValue.GetInnerKey())
		if !ok {
			return nil, false
		}
		split := int(expression.KeyWithValue.GetSplitPoint())
		if split < 0 || split > len(names) {
			return nil, false
		}
		return names[:split], true
	case expression.Version != nil:
		// A VERSION index's version key column IS the __ROW_VERSION
		// pseudo-column of the (extended) base record type — Java's
		// VersionKeyExpression.toValue resolves it as
		// FieldValue.ofFieldName(base, PseudoField.ROW_VERSION.getFieldName())
		// (VersionKeyExpression.java:119-121), so the match candidate's
		// column list carries the pseudo-field name at the key's version
		// position and stays parallel to ColumnSize.
		return []string{values.PseudoFieldRowVersion}, true
	case expression.Dimensions != nil:
		return indexKeyColumnNames(expression.Dimensions.GetWholeKey())
	case expression.List != nil:
		var names []string
		for _, child := range expression.List.GetChild() {
			childNames, ok := indexKeyColumnNames(child)
			if !ok {
				return nil, false
			}
			names = append(names, childNames...)
		}
		return names, true
	// Version is NOT listed here: it has its own arm above, which names the
	// __ROW_VERSION pseudo-column rather than leaving the coordinate unbound.
	case expression.Value != nil, expression.RecordTypeKey != nil:
		// Implicit components still occupy a physical coordinate. An empty
		// display name deliberately leaves their alias unbound, preventing a
		// later field from being shifted into this key position.
		return []string{""}, true
	case expression.Split != nil:
		return make([]string, int(expression.Split.GetSplitSize())), true
	case expression.Empty != nil:
		return nil, true
	default:
		return nil, false
	}
}

// primaryCandidateKeyComponents returns the physical coordinates the current
// flat primary-candidate model can represent semantically: top-level scalar
// fields, optionally after the leading RecordTypeKey supplied by executeScan.
// Nested/function/literal/version coordinates cannot be expressed as the
// candidate's bare FieldValues, so the whole candidate is declined rather than
// matching a different top-level field or shifting a later coordinate.
func primaryCandidateKeyComponents(rt *recordlayer.RecordType) ([]string, []values.Type) {
	names, leadingRecordTypeKey, ok := coveredPrimaryKeyColumns(rt)
	if !ok {
		return nil, nil
	}
	types := physicalKeyComponentTypes(rt.PrimaryKey, []*recordlayer.RecordType{rt})
	if leadingRecordTypeKey {
		if len(names) == 0 || len(types) == 0 {
			return nil, nil
		}
		types = types[1:]
	}
	if len(names) != len(types) {
		return nil, nil
	}
	return append([]string(nil), names...), append([]values.Type(nil), types...)
}

// commonCoveredPrimaryKeyColumns proves that every supplied record type has
// the same coordinate-safe visible primary-key tail and the same leading
// RecordTypeKey topology. Value and vector candidates share this authority;
// neither may reconstruct coverage from FieldNames, which loses hidden tuple
// coordinates and can shift a later field onto the wrong physical value.
func commonCoveredPrimaryKeyColumns(
	recordTypes []*recordlayer.RecordType,
) ([]string, bool, bool) {
	if len(recordTypes) == 0 {
		return nil, false, false
	}
	common, leadingRecordTypeKey, ok := coveredPrimaryKeyColumns(recordTypes[0])
	if !ok {
		return nil, false, false
	}
	for _, rt := range recordTypes[1:] {
		other, otherLeadingRecordTypeKey, otherOK := coveredPrimaryKeyColumns(rt)
		if !otherOK || otherLeadingRecordTypeKey != leadingRecordTypeKey ||
			len(other) != len(common) {
			return nil, false, false
		}
		for i := range other {
			if !unicode15.EqualFold(other[i], common[i]) {
				return nil, false, false
			}
		}
	}
	return append([]string(nil), common...), leadingRecordTypeKey, true
}

// coveredPrimaryKeyColumns recognizes the only PK topologies the current flat
// coverage representation can map without losing tuple coordinates: scalar
// top-level fields, optionally after one leading RecordTypeKey. The boolean
// reports that prefix so ordering can distinguish a constant single-type
// coordinate from a varying shared-index partition.
func coveredPrimaryKeyColumns(rt *recordlayer.RecordType) ([]string, bool, bool) {
	if rt == nil || rt.PrimaryKey == nil {
		return nil, false, false
	}
	expression := rt.PrimaryKey.ToKeyExpression()
	if expression == nil {
		return nil, false, false
	}
	var components []*metadatapb.KeyExpression
	var flattenThen func(*metadatapb.KeyExpression) bool
	flattenThen = func(current *metadatapb.KeyExpression) bool {
		if current == nil {
			return false
		}
		if current.Then == nil {
			components = append(components, current)
			return true
		}
		for _, child := range current.Then.GetChild() {
			if !flattenThen(child) {
				return false
			}
		}
		return true
	}
	if !flattenThen(expression) || len(components) == 0 ||
		len(components) != rt.PrimaryKey.ColumnSize() {
		return nil, false, false
	}
	leadingRecordTypeKey := components[0].RecordTypeKey != nil
	start := 0
	if leadingRecordTypeKey {
		start = 1
	}
	if start == len(components) {
		return nil, false, false
	}
	columns := make([]string, 0, len(components)-start)
	for _, component := range components[start:] {
		if component.Field == nil || component.Field.FieldName == nil ||
			component.Field.GetFanType() != metadatapb.Field_SCALAR {
			return nil, false, false
		}
		columns = append(columns, recordlayer.ToUserIdentifier(component.Field.GetFieldName()))
	}
	return columns, leadingRecordTypeKey, true
}
