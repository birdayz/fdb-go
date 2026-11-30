// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) translateUnion(tc translateCtx, u *logical.LogicalUnion) expressions.RelationalExpression {
	branches := make([]expressions.RelationalExpression, 0, len(u.Inputs))
	branchRefs := make([]*expressions.Reference, 0, len(u.Inputs))
	for _, branch := range u.Inputs {
		ref := t.translateRef(tc, branch)
		if ref == nil {
			return nil
		}
		branches = append(branches, ref.Get())
		branchRefs = append(branchRefs, ref)
	}
	if u.Distinct {
		return nil
	}
	commonRow, normalize, err := exactUnionResultRow(branches)
	if err != nil {
		t.setTranslateErr(err)
		return nil
	}
	if normalize {
		for i, branchRef := range branchRefs {
			branches[i] = t.normalizeUnionLeg(branchRef, commonRow)
			if branches[i] == nil {
				return nil
			}
			branchRefs[i] = expressions.InitialOf(branches[i])
		}
	}
	quantifiers := make([]expressions.Quantifier, len(branchRefs))
	for i, branchRef := range branchRefs {
		quantifiers[i] = expressions.ForEachQuantifier(branchRef)
	}
	union, err := expressions.NewLogicalUnionExpression(quantifiers)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"UNION inputs have no exact common result row: %v", err))
		return nil
	}
	return union
}

// exactUnionResultRow derives the one exact positional row every physical
// UNION leg must publish. SQL takes output names from the first leg and folds
// each column's type through Type.maximumType; branch-local names never
// participate in compatibility. normalize is false only when every translated
// leg already publishes the same exact row, preserving the existing no-op
// shape for the common same-schema case.
func exactUnionResultRow(
	branches []expressions.RelationalExpression,
) (*values.RecordType, bool, error) {
	if len(branches) == 0 {
		return nil, false, api.NewError(api.ErrCodeUnsupportedQuery,
			"UNION has no input branches")
	}
	records := make([]*values.RecordType, len(branches))
	for i, branch := range branches {
		if branch == nil || branch.GetResultValue() == nil {
			return nil, false, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"UNION branch %d has no exact result Value", i)
		}
		record, ok := branch.GetResultValue().Type().(*values.RecordType)
		if !ok {
			return nil, false, api.NewErrorf(api.ErrCodeUnionIncompatibleColumns,
				"UNION branch %d result is not a record row", i)
		}
		records[i] = record
	}
	return commonUnionResultRow(records)
}

func promotedLogicalUnionResultType(branches []values.Type) (values.Type, error) {
	records := make([]*values.RecordType, len(branches))
	for i, branch := range branches {
		record, ok := branch.(*values.RecordType)
		if !ok || record == nil {
			return nil, api.NewErrorf(api.ErrCodeUnionIncompatibleColumns,
				"UNION branch %d result is not a record row", i)
		}
		records[i] = record
	}
	row, _, err := commonUnionResultRow(records)
	if err != nil {
		return nil, err
	}
	return row, nil
}

// commonUnionResultRow is the positional output contract shared by bound-tree
// metadata and relational UNION normalization. It never changes an input row.
func commonUnionResultRow(records []*values.RecordType) (*values.RecordType, bool, error) {
	if len(records) == 0 {
		return nil, false, api.NewError(api.ErrCodeUnsupportedQuery, "UNION has no input branches")
	}
	width := len(records[0].Fields)
	for i := 1; i < len(records); i++ {
		if len(records[i].Fields) != width {
			return nil, false, api.NewError(api.ErrCodeUnionIncorrectColumnCount,
				"UNION legs do not have the same number of columns")
		}
	}

	fields := make([]values.Field, width)
	for ordinal := 0; ordinal < width; ordinal++ {
		common := records[0].Fields[ordinal].FieldType
		for branch := 1; branch < len(records); branch++ {
			common = values.MaximumType(common, records[branch].Fields[ordinal].FieldType)
			if common == nil {
				return nil, false, api.NewErrorf(api.ErrCodeUnionIncompatibleColumns,
					"UNION column %d has incompatible branch types", ordinal+1)
			}
		}
		name := records[0].Fields[ordinal].Name
		if name == "" {
			name = values.OrdinalFieldName(ordinal)
		}
		fields[ordinal] = values.Field{Name: name, Ordinal: ordinal, FieldType: common}
	}
	commonRow := &values.RecordType{Fields: fields}
	aligned := true
	for _, record := range records {
		if !record.Equals(commonRow) {
			aligned = false
			break
		}
	}
	if aligned {
		return commonRow, false, nil
	}
	// The normalization projection uses unique physical field names. Derive
	// the same private row contract here; repeated SQL labels remain in
	// ExactLogicalOutputLabels and are never replaced by these datum keys.
	names := make([]string, len(fields))
	for i, field := range fields {
		names[i] = field.Name
	}
	for i, name := range values.DedupFieldNames(names) {
		fields[i].Name = name
	}
	return commonRow, true, nil
}

// normalizeUnionLeg re-emits one branch by exact ordinal under the UNION's
// shared row contract. No display name is resolved here: branch-local aliases
// are permitted to disagree, and the flowed row is the sole slot authority.
func (t *cascadesTranslator) normalizeUnionLeg(
	legRef *expressions.Reference,
	commonRow *values.RecordType,
) expressions.RelationalExpression {
	q := expressions.ForEachQuantifier(legRef)
	row, err := q.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"UNION leg has no exact flowed row: %v", err))
		return nil
	}
	projected := make([]values.Value, len(commonRow.Fields))
	outputNames := make([]string, len(commonRow.Fields))
	for i, field := range commonRow.Fields {
		resolved, resolveErr := values.ResolveFieldOrdinals(row, []int{i})
		if resolveErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"UNION output slot %d does not resolve: %v", i, resolveErr))
			return nil
		}
		projected[i], err = exactUnionSlotValue(resolved, field.FieldType)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnionIncompatibleColumns,
				"UNION output slot %d cannot adopt the common type: %v", i, err))
			return nil
		}
		outputNames[i] = field.Name
	}
	result := t.blockResult(projected, nil, outputNames)
	if result == nil {
		return nil
	}
	if !result.Type().Equals(commonRow) {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"UNION leg normalization produced %s, want %s", result.Type(), commonRow))
		return nil
	}
	return t.blockSelectOf(result, q)
}

// exactUnionSlotValue injects the implicit promotion to a UNION column's
// maximum type, including the target's nullability (PromoteValue.getResultType).
func exactUnionSlotValue(value values.Value, target values.Type) (values.Value, error) {
	if value == nil || target == nil {
		return nil, fmt.Errorf("source Value or target type is nil")
	}
	result := value
	if !result.Type().Equals(target) {
		if maximum := values.MaximumType(result.Type(), target); maximum == nil || !maximum.Equals(target) {
			return nil, fmt.Errorf("source type %s is not promotable to %s", result.Type(), target)
		}
		return values.NewPromoteValueChecked(result, target)
	}
	return result, nil
}

func (t *cascadesTranslator) translateDistinct(tc translateCtx, d *logical.LogicalDistinct) expressions.RelationalExpression {
	innerRef := t.translateRef(tc, d.Input)
	if innerRef == nil {
		return nil
	}
	distinct, err := expressions.NewLogicalDistinctExpression(
		t.namedQuantifier(sourceBinding(d.Input), innerRef),
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"DISTINCT input has no exact flowed result row: %v", err))
		return nil
	}
	return distinct
}
