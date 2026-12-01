// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// aggregateOutputColumns returns a LogicalAggregate's output column schema:
// the GROUP BY keys (bare column names, VERBATIM) followed by each
// aggregate's output name (alias when present, else the aggregate text, also
// verbatim). "upper-cased" is what this said while the body below folded; the
// body stopped, and leaving the sentence would have been the same two-claims-
// in-one-file failure the fold itself was.
// Mirrors extractOutputColumns(LogicalAggregate). Phase D: group keys
// carry the INPUT leg's flowed type for the keyed column; aggregate
// calls carry Java's result type (values.JavaAggregateResultCode over
// the operand column's flowed code — COUNT→LONG, AVG→DOUBLE,
// SUM/MIN/MAX→operand). A key/operand the input layout cannot type
// stays Unknown (lazy until resolution). Returns nil if the aggregate
// has no output columns.
func (t *cascadesTranslator) aggregateOutputColumns(tc translateCtx, a *logical.LogicalAggregate) []values.Field {
	inputCols := t.legColumns(tc, a.Input)
	typeOf := func(bare string) values.Type {
		up := unicode15.ToUpperString(bare)
		var found values.Type
		matched := false
		for _, c := range inputCols {
			if unicode15.ToUpperString(c.Name) != up || c.FieldType == nil {
				continue
			}
			// A name carried by MULTIPLE input columns with CONFLICTING
			// type codes (two legs of a join both projecting `v`, one
			// INT one STRING) is ambiguous by name alone — stay Unknown
			// rather than attach the first leg's type to what may be the
			// other leg's column. Correct-or-unknown: wrong metadata is
			// the N-F4 class; Unknown is the honest lazy answer until
			// binding-aware typing (Phase D2+) keys by leg, not name.
			// `matched` is tracked separately from the type so a FIRST
			// match that is itself UnknownType still counts as seen — a
			// later typed duplicate must not overwrite it (the name stays
			// indeterminate).
			// The conflict test is CODE-ONLY, which leaves one gap worth
			// naming rather than discovering: two DELIMITED columns differing
			// only in case and sharing a type code resolve silently here, where
			// Java raises AMBIGUOUS_COLUMN. Not a wrong type — the two do share
			// it — but a missing rejection, and the fold on the line above is
			// what lets them meet at all.
			if matched && found.Code() != c.FieldType.Code() {
				return values.UnknownType
			}
			found = c.FieldType
			matched = true
		}
		if !matched {
			return values.UnknownType
		}
		return found
	}
	var fields []values.Field
	for _, k := range a.GroupKeys {
		kt := values.Type(values.UnknownType)
		if k.Bare != "" {
			kt = typeOf(k.Bare)
		}
		// VERBATIM, like every other output-naming authority. This function is
		// what legColumns and derivedOutputColumns delegate to for an aggregate
		// leg, so a fold here makes their verbatim contract false for exactly
		// one arm — and it folded the ALIAS sixty lines below a comment saying
		// an alias must not be folded. Two claims about one alias in one file.
		fields = append(fields, values.Field{Name: k.Display, FieldType: kt, Ordinal: len(fields)})
	}
	for i, call := range a.Calls {
		name := call.CanonicalName()
		if i < len(a.Aliases) && a.Aliases[i] != "" {
			name = a.Aliases[i]
		}
		ft := values.Type(values.UnknownType)
		operandCode := values.TypeCodeUnknown
		if call.Star {
			operandCode = values.TypeCodeLong // COUNT(*): operand irrelevant
		} else if call.BareColumn && call.Operand != "" {
			if ot := typeOf(call.Operand); ot != nil {
				operandCode = ot.Code()
			}
		}
		if code, ok := values.JavaAggregateResultCode(unicode15.ToUpperString(call.Func), operandCode); ok {
			// ALL aggregate outputs are declared NULLABLE — Java's
			// CountValue.getResultType() is Type.primitiveType(LONG)
			// (nullable default) even though COUNT is never null per
			// group: a null-extended outer leg can surface a NULL count,
			// so a not-null declaration would license wrong
			// simplifications.
			ft = values.NewPrimitiveType(code, true)
		}
		fields = append(fields, values.Field{Name: name, FieldType: ft, Ordinal: len(fields)})
	}
	if len(fields) == 0 {
		return nil
	}
	return fields
}

// normalizeAggOutputName folds a reference / output name to the
// WHITESPACE-insensitive key the SELECT-list-over-GROUP-BY ordinal match
// compares on: a projection references an aggregate by its canonical text
// (`SUM(UNITS * PRICE)`, spaces intact from the parse tree) while the naming
// authority renders the operand without spaces between tokens (`SUM(UNITS*PRICE)`)
// but for the separator that keeps two words apart (`COUNT(A IS NULL)`) — the
// two must match on the same normalized key or the ordinal bake silently
// misses. Removing every space also removes that separator; TODO.md records it.
//
// It is no longer CASE-insensitive, and the old doc said it was. The fold went
// with RFC-237: both sides now carry the operand's declared spelling, so a
// case-insensitive key would conflate two aggregates that differ only in a
// case-sensitive token — the collision `COUNT(CASE WHEN s='x' …)` and `…'X'…`
// produce, which is a wrong ANSWER rather than a wrong name.
func normalizeAggOutputName(s string) string {
	return strings.ReplaceAll(s, " ", "")
}

// bindPostAggregateValue resolves a structural logical draft against the real
// quantifier that owns a GroupBy output row. The logical builder records native
// ordinals but cannot publish FieldValues because no such quantifier exists at
// that layer. This is the first authority that has both halves: aggregate
// identity and the physical owner QOV.
func bindPostAggregateValue(
	v values.Value,
	agg *logical.LogicalAggregate,
	outputQOV values.Value,
) (values.Value, error) {
	if v == nil || agg == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate value has no complete native output contract")
	}
	if _, ok := values.AsQuantifiedObjectValue(outputQOV); !ok {
		return nil, api.NewError(api.ErrCodeInternalError,
			"post-aggregate value has no exact output quantifier")
	}
	var bindErr error
	bound := values.Replace(v, func(node values.Value) values.Value {
		if bindErr != nil {
			return node
		}
		replacement, err := bindPostAggregateNode(node, agg, outputQOV)
		if err != nil {
			bindErr = err
			return node
		}
		return replacement
	})
	if bindErr != nil {
		return nil, bindErr
	}
	return bound, nil
}

// bindPostAggregateNode binds one node only. Callers that already own a Value
// traversal (notably predicates.ReplaceValues) use this form so replacement
// FieldValues are not recursively interpreted as fresh source references.
func bindPostAggregateNode(
	node values.Value,
	agg *logical.LogicalAggregate,
	outputQOV values.Value,
) (values.Value, error) {
	if node == nil || agg == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate value has no complete native output contract")
	}
	outputOwner, ok := values.AsQuantifiedObjectValue(outputQOV)
	if !ok {
		return nil, api.NewError(api.ErrCodeInternalError,
			"post-aggregate value has no exact output quantifier")
	}

	ordinal := -1
	if av, isAggregate := node.(*values.AggregateValue); isAggregate {
		ordinal = aggregateValueNativeOrdinal(av, agg)
		if ordinal < 0 {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"post-aggregate expression could not bind an aggregate call to the native output row")
		}
	} else {
		first, matches := -1, 0
		for i, key := range agg.GroupKeys {
			if key.Value == nil {
				continue
			}
			if values.ValuesStructurallyEqual(node, key.Value) ||
				values.SemanticEqualsUnderAliasMap(node, key.Value, values.EmptyAliasMap()) {
				if matches == 0 {
					first = i
				}
				matches++
			}
		}
		if matches > 1 {
			return nil, api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous columns for %s", values.ColumnNameValue(agg.GroupKeys[first].Value))
		}
		if matches == 1 {
			ordinal = first
		} else if agg.CorrelatedOnlyToOuter(node) {
			// An enclosing block's value pulls up unchanged: Java's
			// Expressions.pullUp leaves a constantAliases-correlated value
			// as it is. It is bound at runtime by the outer quantifier.
			return node, nil
		} else if field, isField := values.AsFieldValue(node); isField {
			if owner, hasOwner := values.AsQuantifiedObjectValue(field.ChildValue()); hasOwner &&
				owner.Correlation() == outputOwner.Correlation() &&
				values.FlowedTypesEqual(owner, outputOwner) {
				return node, nil
			}
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"post-aggregate expression references field %q (type %v) outside the aggregate output contract",
				values.ExplainValue(node), node.Type())
		}
	}
	if ordinal < 0 {
		return node, nil
	}
	resolved, err := values.ResolveFieldOrdinals(outputQOV, []int{ordinal})
	if err != nil {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"post-aggregate native slot %d does not resolve against its owner: %v", ordinal, err)
	}
	if node.Type() == nil || resolved.Type() == nil || !node.Type().Equals(resolved.Type()) {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"post-aggregate native slot %d changes the expression type from %v to %v",
			ordinal, node.Type(), resolved.Type())
	}
	return resolved, nil
}

// adjustCountOnEmpty is Java's LogicalOperator.adjustCountOnEmpty: in an
// ungrouped query each COUNT becomes COALESCE(count, 0) (SQL 4.16.4), each
// instance once.
func adjustCountOnEmpty(v values.Value) values.Value {
	visited := map[values.Value]bool{}
	return values.Replace(v, func(node values.Value) values.Value {
		if visited[node] {
			return node
		}
		visited[node] = true
		if av, ok := node.(*values.AggregateValue); ok && (av.Op == values.AggCount || av.Op == values.AggCountStar) {
			return countOnEmpty(av)
		}
		return node
	})
}

func countOnEmpty(count values.Value) values.Value {
	args := []values.Value{count, &values.ConstantValue{Value: int64(0), Typ: values.NotNullLong}}
	typ, _ := values.ScalarFunctionResultType("COALESCE", args)
	return values.NewScalarFunctionValue("COALESCE", typ, args...)
}

func aggregateValueNativeOrdinal(av *values.AggregateValue, agg *logical.LogicalAggregate) int {
	if av == nil || agg == nil {
		return -1
	}
	for i, call := range agg.Calls {
		if av.Op == values.AggCountStar {
			if call.Star {
				return len(agg.GroupKeys) + i
			}
			continue
		}
		if call.Star || !unicode15.EqualFold(call.Func, av.Op.Symbol()) {
			continue
		}
		if i < len(agg.AggregateOperands) && agg.AggregateOperands[i] != nil &&
			values.SemanticEqualsUnderAliasMap(av.Operand, agg.AggregateOperands[i], values.EmptyAliasMap()) {
			return len(agg.GroupKeys) + i
		}
	}
	want := normalizeAggOutputName(aggregateValueOutputName(av))
	for i, call := range agg.Calls {
		if normalizeAggOutputName(call.CanonicalName()) == want {
			return len(agg.GroupKeys) + i
		}
	}
	return -1
}

func aggregateValueOutputName(av *values.AggregateValue) string {
	if av == nil {
		return ""
	}
	if av.Op == values.AggCountStar {
		return "COUNT(*)"
	}
	operand := "*"
	if av.Operand != nil {
		operand = values.ColumnNameValue(av.Operand)
		operand = strings.ReplaceAll(operand, " ", "")
		if len(operand) > 2 && operand[0] == '(' && operand[len(operand)-1] == ')' {
			operand = operand[1 : len(operand)-1]
		}
	}
	return unicode15.ToUpperString(av.Op.Symbol()) + "(" + operand + ")"
}

// underlyingGroupBy returns the GroupByExpression an expression's output row is
// produced by — the expression itself, or the one reached by peeling operators
// that PASS THE AGGREGATE OUTPUT ROW THROUGH UNCHANGED: a HAVING
// LogicalFilterExpression (filters rows, slots intact) and an ORDER-BY
// LogicalSortExpression (reorders rows but preserves each row's positional slots).
// So the SELECT projection above resolves its references against the aggregate
// output schema by ordinal even with HAVING/ORDER-BY between. nil when the
// expression is not (over) an aggregate. Peeling STOPS at any operator that
// reshapes the row (a projection), so an unrelated inner aggregate is never
// mistaken for this row's producer.
func underlyingGroupBy(expr expressions.RelationalExpression) *expressions.GroupByExpression {
	switch e := expr.(type) {
	case *expressions.GroupByExpression:
		return e
	case *expressions.LogicalFilterExpression:
		if qs := e.GetQuantifiers(); len(qs) == 1 {
			if inner := qs[0].GetRangesOver(); inner != nil {
				return underlyingGroupBy(inner.Get())
			}
		}
	case *expressions.LogicalSortExpression:
		if qs := e.GetQuantifiers(); len(qs) == 1 {
			if inner := qs[0].GetRangesOver(); inner != nil {
				return underlyingGroupBy(inner.Get())
			}
		}
	}
	return nil
}
