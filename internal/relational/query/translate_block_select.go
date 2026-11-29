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
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) exactSelectWithJoinType(
	result values.Value,
	quantifiers []expressions.Quantifier,
	queryPredicates []predicates.QueryPredicate,
	sourceAliases []string,
	joinType expressions.JoinType,
) expressions.RelationalExpression {
	selectExpr, err := expressions.NewSelectExpressionWithJoinType(
		result, quantifiers, queryPredicates, sourceAliases, joinType)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"select has no exact result row: %v", err))
		return nil
	}
	return selectExpr
}

func (t *cascadesTranslator) exactSelectWithAliases(
	result values.Value,
	quantifiers []expressions.Quantifier,
	queryPredicates []predicates.QueryPredicate,
	sourceAliases []string,
) expressions.RelationalExpression {
	selectExpr, err := expressions.NewSelectExpressionWithAliases(
		result, quantifiers, queryPredicates, sourceAliases)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"select has no exact result row: %v", err))
		return nil
	}
	return selectExpr
}

func (t *cascadesTranslator) exactFilter(
	queryPredicates []predicates.QueryPredicate,
	inner expressions.Quantifier,
) expressions.RelationalExpression {
	filter, err := expressions.NewLogicalFilterExpression(queryPredicates, inner)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"filter has no exact flowed result row: %v", err))
		return nil
	}
	return filter
}

// blockSelectOf states a SELECT list as Java's query block does
// (LogicalOperator.generateSimpleSelect): one SelectExpression owning the
// block's FROM quantifiers and WHERE predicates, whose result value is the
// projected row. Go builds the WHERE as a filter and a join as its own select
// below the list; both fold in here when the list reads what they own.
func (t *cascadesTranslator) blockSelectOf(result values.Value, inner expressions.Quantifier) expressions.RelationalExpression {
	if sorted, ok := t.sortedBlock(result, inner); ok {
		return sorted
	}
	return t.foldedBlock(result, inner)
}

// sortedBlock states an ORDER BY as Java's generateSelect does: the sort ranges
// over the block's Select, its keys pulled up onto the Select's result
// (OrderByExpression.pullUp). A key the SELECT list does not project is
// appended to the block, and one more Select above the sort drops it again.
func (t *cascadesTranslator) sortedBlock(result values.Value, inner expressions.Quantifier) (expressions.RelationalExpression, bool) {
	ref := inner.GetRangesOver()
	if ref == nil || len(ref.AllMembers()) != 1 {
		return nil, false
	}
	sort, ok := ref.Get().(*expressions.LogicalSortExpression)
	if !ok || sort.IsUnsorted() {
		return nil, false
	}
	list, ok := result.(*values.RecordConstructorValue)
	if !ok {
		return nil, false
	}
	// The list reads the sort's row through inner; the same row is from's.
	// The translation is by exact edge (alias and row type), since inner may
	// share its alias with a source the list reads below it.
	from := sort.GetInner()
	innerRow, err := inner.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, "ORDER BY block input has no exact row: %v", err))
		return nil, true
	}
	fromRow, err := from.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, "ORDER BY sort input has no exact row: %v", err))
		return nil, true
	}
	// The keys join the list before the block folds, so both are stated in
	// the folded block's terms (a key reading the input row by ordinal and an
	// item reading the source through it become the same read). A key equal
	// to a list item sorts by that item; any other key stays as a column.
	keys := sort.GetSortKeys()
	fields := make([]values.RecordConstructorField, 0, len(list.Fields)+len(keys))
	for _, f := range list.Fields {
		rebased, rebaseErr := values.TranslateDeclaredEdgeRoot(f.Value, innerRow, fromRow)
		if rebaseErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"ORDER BY block column %q cannot be stated over the sort's input: %v", f.Name, rebaseErr))
			return nil, true
		}
		fields = append(fields, values.RecordConstructorField{Name: f.Name, Value: rebased})
	}
	for _, k := range keys {
		fields = append(fields, values.RecordConstructorField{Name: values.OrdinalFieldName(len(fields)), Value: k.Value})
	}
	folded, ok := t.foldedBlock(values.NewRecordConstructorValue(fields...), from).(*expressions.SelectExpression)
	if !ok || folded == nil {
		return nil, true
	}
	foldedRow, ok := folded.GetResultValue().(*values.RecordConstructorValue)
	if !ok || len(foldedRow.Fields) != len(fields) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery, "ORDER BY block folded to a different row"))
		return nil, true
	}
	kept := slices.Clone(foldedRow.Fields[:len(list.Fields)])
	keyOrdinals := make([]int, len(keys))
	for i := range keys {
		key := foldedRow.Fields[len(list.Fields)+i]
		keyOrdinals[i] = -1
		for j := range list.Fields {
			if values.SemanticEqualsUnderAliasMap(key.Value, kept[j].Value, values.EmptyAliasMap()) {
				keyOrdinals[i] = j
				break
			}
		}
		if keyOrdinals[i] < 0 {
			keyOrdinals[i] = len(kept)
			kept = append(kept, values.RecordConstructorField{Name: values.OrdinalFieldName(len(kept)), Value: key.Value})
		}
	}
	block, err := folded.WithTranslatedValues(values.NewRecordConstructorValue(kept...), folded.GetQuantifiers(), folded.GetPredicates())
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, "ORDER BY block has no exact row: %v", err))
		return nil, true
	}
	blockQ := expressions.ForEachQuantifier(expressions.InitialOf(block))
	blockRow, err := blockQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, "ORDER BY block has no exact row: %v", err))
		return nil, true
	}
	pulledKeys := make([]expressions.SortKey, len(keyOrdinals))
	for i, k := range keys {
		pulled, pullErr := values.ResolveFieldOrdinals(blockRow, []int{keyOrdinals[i]})
		if pullErr != nil {
			t.setTranslateErr(pullErr)
			return nil, true
		}
		pulledKeys[i] = expressions.SortKey{Value: pulled, Reverse: k.Reverse, NullsFirst: k.NullsFirst}
	}
	sorted := t.exactSort(pulledKeys, blockQ)
	if sorted == nil || len(kept) == len(list.Fields) {
		return sorted, true
	}
	if t.orderBySorts == nil {
		t.orderBySorts = map[*expressions.LogicalSortExpression]bool{}
	}
	t.orderBySorts[sorted.(*expressions.LogicalSortExpression)] = true
	sortQ := expressions.ForEachQuantifier(expressions.InitialOf(sorted))
	sortRow, err := sortQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery, "ORDER BY sort has no exact row: %v", err))
		return nil, true
	}
	output := make([]values.RecordConstructorField, len(list.Fields))
	for i, f := range list.Fields {
		column, colErr := values.ResolveFieldOrdinals(sortRow, []int{i})
		if colErr != nil {
			t.setTranslateErr(colErr)
			return nil, true
		}
		output[i] = values.RecordConstructorField{Name: f.Name, Value: column}
	}
	return t.foldedBlock(values.NewRecordConstructorValue(output...), sortQ), true
}

// foldedBlock is the block Select publishing result over inner, folded with the
// filter or join Select it owns.
func (t *cascadesTranslator) foldedBlock(result values.Value, inner expressions.Quantifier) expressions.RelationalExpression {
	sel, err := foldBlock(result, inner, t.scopeBodies())
	if err != nil {
		// A projected EXISTS whose existential this block does not own leaves
		// that read unbound; name the RFC-141 shape rather than the read.
		if unfolded, selErr := expressions.NewSelectExpression(result, []expressions.Quantifier{inner}, nil); selErr == nil {
			if existsErr := CheckProjectedExistsFolded(expressions.InitialOf(unfolded)); existsErr != nil {
				t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error()))
				return nil
			}
		}
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"query block has no exact result row: %v", err))
		return nil
	}
	return sel
}

// blockResult is the row a SELECT list publishes: each slot named by its frozen
// output name when one is given, else by its alias or its own name.
func (t *cascadesTranslator) blockResult(projected []values.Value, aliases, outputNames []string) values.Value {
	result, err := values.ProjectionResultValueForOutputSchema(projected, aliases, outputNames)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"query block has no exact result row: %v", err))
		return nil
	}
	return result
}

// blockOf is the query block publishing projected over inner.
func (t *cascadesTranslator) blockOf(projected []values.Value, aliases, outputNames []string, inner expressions.Quantifier) expressions.RelationalExpression {
	result := t.blockResult(projected, aliases, outputNames)
	if result == nil {
		return nil
	}
	return t.blockSelectOf(result, inner)
}

func exactLogicalProjectionOutputNames(p *logical.LogicalProject, projected []values.Value) ([]string, error) {
	if p == nil || len(projected) != len(p.Projections) {
		return nil, fmt.Errorf("logical projection has %d labels for %d translated slots", len(p.Projections), len(projected))
	}
	fields := make([]values.RecordConstructorField, len(projected))
	for i, projectedValue := range projected {
		name := exactLogicalProjectionSlotName(p, i, projectedValue)
		fields[i] = values.RecordConstructorField{Name: name, Value: projectedValue}
	}
	resultValue := values.NewRecordConstructorValue(fields...)
	names := make([]string, len(resultValue.Fields))
	for i := range resultValue.Fields {
		names[i] = resultValue.Fields[i].Name
	}
	return names, nil
}

// isColumnOrRowReference reports a SELECT item named after what it reads: a
// column or a whole row.
func isColumnOrRowReference(v values.Value) bool {
	if _, isColumn := values.AsFieldValue(v); isColumn {
		return true
	}
	_, isRow := values.AsQuantifiedObjectValue(v)
	return isRow
}

// exactLogicalProjectionSlotName is shared by logical row publication and
// Cascades projection construction. Published aliases and Value slot names,
// not the executor keys in Projections, determine the physical row.
func exactLogicalProjectionSlotName(p *logical.LogicalProject, i int, projectedValue values.Value) string {
	alias := ""
	if i < len(p.Aliases) {
		alias = p.Aliases[i]
	}
	// values.ProjectionSlotName is this rule; it is named there so the
	// consumer that re-derives the natural schema (the former column derivation)
	// cannot drift from it.
	if alias == "" && !isColumnOrRowReference(projectedValue) {
		// Java leaves a computed item unnamed and its record type names the
		// field by position (Type.Record.normalizeFields).
		return values.OrdinalFieldName(i)
	}
	name := values.ProjectionSlotName(projectedValue, alias)
	if alias == "" {
		// A COLUMN REFERENCE takes the DISPLAY name. The dotted rendering
		// (`A.W.X`) is an internal slot key that disambiguates two members of
		// one struct root inside a projection; it is not a name any scope
		// outside this projection knows. A derived table's columns ARE such a
		// scope: `(SELECT A.B, C AS Q, W.X FROM …) AS u` registers U(B, Q, X),
		// because that is what `u.x` and `WHERE b < 8` resolve against, and
		// Java agrees — its plan for this query reads
		// `MAP (_.B AS B, _.C AS Q, _.W.X AS X)`.
		//
		// Publishing the dotted key here made the two authorities disagree
		// about the SAME row: the scope minted U as RECORD(B,Q,X) while the
		// plan flowed RECORD(B,Q,A.W.X). Nothing compared them as long as
		// every U-rooted value happened to be rewritten away before execution,
		// so the disagreement sat latent and surfaced only once the producer
		// bridge stopped resolving unowned roots by name — as a runtime
		// `edge lookup U: read as RECORD(B:INT,Q:DOUBLE,X:INT), declared
		// RECORD(B:INT,Q:DOUBLE,A.W.X:INT)` on valid SQL.
		//
		// This is the same rule extractOutputProjectionNames applies to a
		// recursive CTE's output columns, for the same reason and after the
		// same symptom.
		// An exact scalar leg is represented by its whole QOV. Its Value
		// display name identifies the leg (VAL/ARR1), not necessarily the
		// SQL item projected from it (UNNEST AT "AT"). Only the captured
		// parse-tree reference may override that name: punctuation in the
		// rendered expression cannot distinguish a qualified A.B from the
		// one-segment quoted identifier "A.B".
		if values.QuantifierFlowsAScalarRow(projectedValue) {
			if ref := projectionRefAt(p, i); ref.Present {
				// splitColumnRef already applied SQL identifier semantics:
				// unquoted names are folded, while quoted names retain their
				// authored case. Folding again here changes a quoted scalar
				// UNNEST output label ("val" -> VAL) even though the projection
				// reference is the output-name authority.
				name = ref.Bare
			}
		}
	}
	if name == "" {
		name = values.OrdinalFieldName(i)
	}
	return name
}

func (t *cascadesTranslator) exactProjectionForLogicalProject(
	projected []values.Value,
	p *logical.LogicalProject,
	inner expressions.Quantifier,
) expressions.RelationalExpression {
	outputNames, err := exactLogicalProjectionOutputNames(p, projected)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"projection has no exact logical output schema: %v", err))
		return nil
	}
	return t.blockOf(projected, p.Aliases, outputNames, inner)
}
