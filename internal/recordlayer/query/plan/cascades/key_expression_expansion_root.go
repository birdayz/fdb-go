// Portions derived from FoundationDB Record Layer (
// KeyExpressionExpansionVisitor.java, KeyExpression.java, ProtoUtils.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// keyExpressionColumnSize is KeyExpression.getColumnSize for the shapes the
// expansion visits.
func keyExpressionColumnSize(expression *metadatapb.KeyExpression) (int, error) {
	if keyExpressionShapeCount(expression) != 1 {
		return 0, unsupportedKeyExpansion("key expression has no single shape")
	}
	switch {
	case expression.Field != nil, expression.Function != nil, expression.Version != nil,
		expression.Value != nil, expression.RecordTypeKey != nil:
		return 1, nil
	case expression.Nesting != nil:
		return keyExpressionColumnSize(expression.Nesting.GetChild())
	case expression.Then != nil:
		size := 0
		for _, child := range expression.Then.GetChild() {
			childSize, err := keyExpressionColumnSize(child)
			if err != nil {
				return 0, err
			}
			size += childSize
		}
		return size, nil
	case expression.List != nil:
		return len(expression.List.GetChild()), nil
	case expression.Empty != nil:
		return 0, nil
	case expression.KeyWithValue != nil:
		return int(expression.KeyWithValue.GetSplitPoint()), nil
	default:
		return 0, unsupportedKeyExpansion("no column size for this key expression")
	}
}

// valueIndexExpansion is what expanding a value index produces
// (ValueIndexExpansionVisitor.expand): the candidate graph and the Values of
// the entry's key and value columns over the base quantifier.
type valueIndexExpansion struct {
	traversal     *Traversal
	base          values.QuantifiedObjectValue
	keyValues     []values.Value
	keyColumns    []keyExpansionColumn
	keyDuplicates []bool
	valueValues   []values.Value
	valueColumns  []keyExpansionColumn
}

// splitKeyWithValue unwraps a KeyWithValue root into its inner key and split
// point; any other root has none (-1).
func splitKeyWithValue(root *metadatapb.KeyExpression) (*metadatapb.KeyExpression, int) {
	if root != nil && keyExpressionShapeCount(root) == 1 && root.KeyWithValue != nil {
		return root.KeyWithValue.GetInnerKey(), int(root.KeyWithValue.GetSplitPoint())
	}
	return root, -1
}

func checkAllAliasesTaken(registry *keyExpansionRegistry) error {
	if registry.nextAlias != len(registry.aliases) {
		return unsupportedKeyExpansion("key has %d placeholders for %d sargable aliases",
			registry.nextAlias, len(registry.aliases))
	}
	return nil
}

// describeValueIndexRoot walks a value index's columns without a base (see
// keyExpansionState.describe): their names, functions, paths and fan-out,
// in key and value order. The traversal and Values are nil.
func describeValueIndexRoot(candidate MatchCandidate, root *metadatapb.KeyExpression) (*valueIndexExpansion, error) {
	inner, splitPoint := splitKeyWithValue(root)
	registry := &keyExpansionRegistry{aliases: candidate.GetSargableAliases()}
	if _, err := expandKeyExpression(inner, keyExpansionState{
		reg:        registry,
		splitPoint: splitPoint,
		selectStar: true,
		describe:   true,
	}); err != nil {
		return nil, err
	}
	if err := checkAllAliasesTaken(registry); err != nil {
		return nil, err
	}
	return &valueIndexExpansion{
		keyColumns:    registry.keyColumns,
		keyDuplicates: registry.keyDuplicates,
		valueColumns:  registry.valueColumns,
	}, nil
}

// expandValueIndexRoot is ValueIndexExpansionVisitor.expand over a value
// index's root: the base scan, the key and value columns of a KeyWithValue
// split, and a sparse index's predicate. The primary key stays out of the
// sargable surface (GetPKColumnNames).
func expandValueIndexRoot(
	candidate MatchCandidate,
	root *metadatapb.KeyExpression,
	predicateProto *metadatapb.Predicate,
) (*valueIndexExpansion, error) {
	baseType, ok := candidateBaseType(candidate)
	if !ok {
		return nil, unsupportedKeyExpansion("candidate has no exact base type")
	}
	scan, err := expressions.NewFullUnorderedScanExpression(candidate.GetRecordTypes(), baseType)
	if err != nil {
		return nil, err
	}
	baseQuantifier := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	baseObject, err := baseQuantifier.RequireFlowedObjectValue()
	if err != nil {
		return nil, err
	}

	inner, splitPoint := splitKeyWithValue(root)
	registry := &keyExpansionRegistry{aliases: candidate.GetSargableAliases()}
	keyExpansion, err := expandKeyExpression(inner, keyExpansionState{
		reg:        registry,
		base:       baseQuantifier,
		splitPoint: splitPoint,
		selectStar: true,
	})
	if err != nil {
		return nil, err
	}
	if err := checkAllAliasesTaken(registry); err != nil {
		return nil, err
	}

	quantifiers := append([]expressions.Quantifier{baseQuantifier}, keyExpansion.GetQuantifiers()...)
	preds := append([]predicates.QueryPredicate(nil), keyExpansion.GetPredicates()...)
	if predicateProto != nil {
		converted, err := indexPredicateToQueryPredicate(predicateProto, baseObject)
		if err != nil {
			return nil, err
		}
		if !predicates.IsTautology(converted) {
			preds = append(preds, converted)
		}
	}
	complete := NewGraphExpansion(nil, preds, quantifiers, keyExpansion.GetPlaceholders())
	selectExpression, err := complete.Seal().BuildSelectWithResultValue(baseObject)
	if err != nil {
		return nil, err
	}
	matchableSort, err := expressions.NewMatchableSortExpressionFromExpr(
		candidate.GetSargableAliases(), false, selectExpression)
	if err != nil {
		return nil, err
	}
	return &valueIndexExpansion{
		traversal:     NewTraversal(expressions.InitialOf(matchableSort)),
		base:          baseObject,
		keyValues:     registry.keyValues,
		keyColumns:    registry.keyColumns,
		keyDuplicates: registry.keyDuplicates,
		valueValues:   registry.valueValues,
		valueColumns:  registry.valueColumns,
	}, nil
}

// DescribeAggregateIndexKey walks an aggregate index's whole key the way
// AggregateIndexExpansionVisitor.constructBaseExpansion expands it (the
// grouping columns are its keys, the grouped column its value), without a
// base: the full field path of each grouping and grouped column. The aggregate
// candidate identifies its columns by these paths, so a column that is not a
// scalar field path (a function, a version, a fan-out or concatenated field)
// is unsupported.
func DescribeAggregateIndexKey(wholeKey *metadatapb.KeyExpression, groupingCount int) (grouping, grouped [][]string, err error) {
	registry := &keyExpansionRegistry{aliases: make([]values.CorrelationIdentifier, groupingCount)}
	if _, err := expandKeyExpression(wholeKey, keyExpansionState{
		reg:        registry,
		splitPoint: groupingCount,
		selectStar: true,
		describe:   true,
	}); err != nil {
		return nil, nil, err
	}
	if err := checkAllAliasesTaken(registry); err != nil {
		return nil, nil, err
	}
	paths := func(columns []keyExpansionColumn) ([][]string, error) {
		out := make([][]string, len(columns))
		for i, column := range columns {
			if column.path == nil || column.function != "" || column.concatenate || column.fanOut ||
				column.name == values.PseudoFieldRowVersion {
				return nil, unsupportedKeyExpansion("aggregate column %d is not a scalar field path", i)
			}
			out[i] = column.path
		}
		return out, nil
	}
	if grouping, err = paths(registry.keyColumns); err != nil {
		return nil, nil, err
	}
	if grouped, err = paths(registry.valueColumns); err != nil {
		return nil, nil, err
	}
	return grouping, grouped, nil
}

// pathColumnsRootKeyExpression spells a list of scalar field paths as the key
// expression they are: a SCALAR field, nested under its SCALAR parents.
func pathColumnsRootKeyExpression(paths [][]string) *metadatapb.KeyExpression {
	children := make([]*metadatapb.KeyExpression, len(paths))
	for i, path := range paths {
		key := flatColumnField(path[len(path)-1], metadatapb.Field_SCALAR)
		for j := len(path) - 2; j >= 0; j-- {
			parent := storedFieldName(path[j])
			key = &metadatapb.KeyExpression{Nesting: &metadatapb.Nesting{
				Parent: &metadatapb.Field{FieldName: &parent, FanType: metadatapb.Field_SCALAR.Enum()},
				Child:  key,
			}}
		}
		children[i] = key
	}
	return &metadatapb.KeyExpression{Then: &metadatapb.Then{Child: children}}
}

// flatColumnsRootKeyExpression spells a list of top-level columns as the key
// expression they are: one SCALAR field per column, with a CARDINALITY or
// order function where the column carries one.
func flatColumnsRootKeyExpression(columns, functions []string) *metadatapb.KeyExpression {
	children := make([]*metadatapb.KeyExpression, len(columns))
	for i, column := range columns {
		function := ""
		if i < len(functions) {
			function = functions[i]
		}
		switch {
		case function == FunctionKindCardinality:
			children[i] = &metadatapb.KeyExpression{Function: &metadatapb.Function{
				Name:      &function,
				Arguments: flatColumnField(column, metadatapb.Field_CONCATENATE),
			}}
		case function != "":
			children[i] = &metadatapb.KeyExpression{Function: &metadatapb.Function{
				Name:      &function,
				Arguments: flatColumnField(column, metadatapb.Field_SCALAR),
			}}
		default:
			children[i] = flatColumnField(column, metadatapb.Field_SCALAR)
		}
	}
	return &metadatapb.KeyExpression{Then: &metadatapb.Then{Child: children}}
}

func flatColumnField(name string, fanType metadatapb.Field_FanType) *metadatapb.KeyExpression {
	stored := storedFieldName(name)
	return &metadatapb.KeyExpression{Field: &metadatapb.Field{FieldName: &stored, FanType: fanType.Enum()}}
}

// layoutFieldPath is a key expression's STORED field path in the names the row
// layouts carry: values.FieldNameForProtoField decodes every descriptor name,
// and Java's KeyExpressionExpansionVisitor reads
// ProtoUtils.toUserIdentifier(getFieldName()) (KeyExpressionExpansionVisitor.java:130,
// :301). Candidates hold layout names; key expressions hold stored ones.
func layoutFieldPath(path []string) []string {
	if path == nil {
		return nil
	}
	out := make([]string, len(path))
	for i, segment := range path {
		out[i] = protoname.ToUserIdentifier(segment)
	}
	return out
}

// storedFieldName re-encodes a candidate's layout name for a key expression
// spelled from it (flatColumnsRootKeyExpression, pathColumnsRootKeyExpression),
// whose expansion decodes it again (resolveKeyFieldPath). A name the encoding
// rejects (one starting with "$" or "__1") is left as it is; its decode then
// misses and the candidate declines.
func storedFieldName(name string) string {
	if stored, err := protoname.ToProtoBufCompliantName(name); err == nil {
		return stored
	}
	return name
}

// resolveUpperFieldPath resolves a metadata field path against the record the
// base flows, each step by its unique case-insensitive name; nil when a step
// does not resolve.
func resolveUpperFieldPath(base values.QuantifiedObjectValue, path []string) values.Value {
	record, _ := base.FlowedType().(*values.RecordType)
	ordinals, ok := resolveUpperOrdinalPath(record, path)
	if !ok {
		return nil
	}
	resolved, err := values.ResolveFieldOrdinals(base, ordinals)
	if err != nil {
		return nil
	}
	return resolved
}
