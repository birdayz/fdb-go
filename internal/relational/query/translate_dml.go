// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) translateInsert(tc translateCtx, ins *logical.LogicalInsert) expressions.RelationalExpression {
	var innerRef *expressions.Reference
	switch {
	case ins.Source != nil:
		// INSERT … SELECT: the source plan produces the rows.
		innerRef = t.translateRef(tc, ins.Source)
		if innerRef == nil {
			return nil
		}
	case ins.ValuesArray != nil:
		// INSERT … VALUES: explode the literal array of records into a
		// stream, matching Java (ExplodeExpression over the array Value).
		explode, err := expressions.NewExplodeExpression(ins.ValuesArray)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"INSERT VALUES has no exact element row type: %v", err))
			return nil
		}
		innerRef = expressions.InitialOf(explode)
	}
	if innerRef == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"INSERT has no exact source row"))
		return nil
	}
	var q expressions.Quantifier
	q = expressions.ForEachQuantifier(innerRef)
	targetFields := t.tableColumns(ins.Table)
	if len(targetFields) == 0 {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUndefinedTable,
			"INSERT target %q has no exact catalog row type", ins.Table))
		return nil
	}
	insert, err := expressions.NewInsertExpression(q, t.storageName(ins.Table), &values.RecordType{Fields: targetFields})
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"INSERT has no exact result row: %v", err))
		return nil
	}
	return insert
}

func (t *cascadesTranslator) translateUpdate(tc translateCtx, upd *logical.LogicalUpdate) expressions.RelationalExpression {
	var innerRef *expressions.Reference
	if upd.Input != nil {
		innerRef = t.translateRef(tc, upd.Input)
		if innerRef == nil {
			return nil
		}
	}
	if innerRef == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"UPDATE has no exact input row"))
		return nil
	}
	q := expressions.ForEachQuantifier(innerRef)
	targetFields := t.tableColumns(upd.Target)
	if len(targetFields) == 0 {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUndefinedTable,
			"UPDATE target %q has no exact catalog row type", upd.Target))
		return nil
	}
	// Each SET column was resolved once, by the catalog-aware builder, to a
	// field path in the same descriptor tableColumns reads; the transform
	// carries its ordinals and names. The column the path starts at must be
	// the one tableColumns has at that ordinal: an assignment never resolved
	// (no path) or resolved against another descriptor is refused, never
	// written to whatever field its ordinal happens to name.
	transforms := make([]expressions.UpdateTransform, len(upd.Sets))
	for i, a := range upd.Sets {
		newVal := a.Value
		if newVal == nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"UPDATE assignment %q has no resolved exact Value", a.Column))
			return nil
		}
		if len(a.FieldOrdinals) == 0 || len(a.FieldOrdinals) != len(a.FieldNames) ||
			a.FieldOrdinals[0] < 0 || a.FieldOrdinals[0] >= len(targetFields) ||
			targetFields[a.FieldOrdinals[0]].Name != a.FieldNames[0] {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"UPDATE assignment %q has no resolved target column", a.Column))
			return nil
		}
		transforms[i] = expressions.UpdateTransform{
			FieldOrdinals: slices.Clone(a.FieldOrdinals),
			FieldNames:    slices.Clone(a.FieldNames),
			NewValue:      newVal,
		}
	}
	// The target is the stored record-type name (Java's QueryVisitor sets
	// targetRecordType from getStorageName()); the SET values read the target
	// row through the SQL name their scope was built under (RFC-238 §7c).
	update, err := expressions.NewUpdateExpression(q, t.storageName(upd.Target), &values.RecordType{Fields: targetFields}, transforms)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"UPDATE has no exact result row: %v", err))
		return nil
	}
	return update.WithTargetAlias(values.NamedCorrelationIdentifier(upd.Target))
}

func (t *cascadesTranslator) translateDelete(tc translateCtx, del *logical.LogicalDelete) expressions.RelationalExpression {
	var innerRef *expressions.Reference
	if del.Input != nil {
		innerRef = t.translateRef(tc, del.Input)
		if innerRef == nil {
			return nil
		}
	}
	if innerRef == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"DELETE has no exact input row"))
		return nil
	}
	deleteExpr, err := expressions.NewDeleteExpression(expressions.ForEachQuantifier(innerRef), t.storageName(del.Target))
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"DELETE has no exact result row: %v", err))
		return nil
	}
	return deleteExpr
}
