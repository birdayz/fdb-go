// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// RelOpValue.java, SqlFunctionCatalogImpl.java, UserDefinedMacroFunction.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// swappedComparison is RelOpValue.swapBinaryComparisonOperator.
var swappedComparison = map[predicates.ComparisonType]predicates.ComparisonType{
	predicates.ComparisonEquals: predicates.ComparisonEquals, predicates.ComparisonNotEquals: predicates.ComparisonNotEquals,
	predicates.ComparisonIsDistinctFrom: predicates.ComparisonIsDistinctFrom, predicates.ComparisonNotDistinctFrom: predicates.ComparisonNotDistinctFrom,
	predicates.ComparisonLessThan: predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThan: predicates.ComparisonLessThan,
	predicates.ComparisonLessThanOrEq: predicates.ComparisonGreaterThanEq, predicates.ComparisonGreaterThanEq: predicates.ComparisonLessThanOrEq,
}

// relOpComparisons are the predicate comparisons Java builds as a RelOpValue
// (SqlFunctionCatalogImpl: =, <>, <, <=, >, >=, IS [NOT] NULL, IS [NOT]
// DISTINCT FROM).
var relOpComparisons = func() map[predicates.ComparisonType]values.RelOpComparison {
	m := map[predicates.ComparisonType]values.RelOpComparison{}
	for v, p := range predicates.RelOpComparisonType {
		m[p] = v
	}
	return m
}()

func relOp(comparison values.RelOpComparison, left, right values.Value) (values.Value, error) {
	var v values.Value
	var err error
	if right == nil {
		v, err = values.NewUnaryRelOpValue(comparison, left)
	} else {
		v, err = values.NewBinaryRelOpValue(comparison, left, right)
	}
	var relErr *values.RelOpError
	if errors.As(err, &relErr) {
		if relErr.Complex {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "a comparison operand of complex type (record) is not supported")
		}
		return nil, api.NewError(api.ErrCodeDatatypeMismatch, "The operands of a comparison operator are not compatible.")
	}
	return v, err
}

func incompatible(err error) error {
	return api.NewError(api.ErrCodeDatatypeMismatch, err.Error())
}

func macroUnsupported(shape string) error {
	return api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s cannot be persisted in a function body", shape)
}

// lowerMacroBody is the expanded body as Go resolves the same expression
// written inline: each RelOpValue, AndOrValue, NotValue, InOpValue and CASE
// becomes what the resolver builds for its text, so a macro plans and
// evaluates exactly as its body would.
func (r *Resolver) lowerMacroBody(v values.Value) (values.Value, error) {
	if v == nil {
		return nil, nil
	}
	if _, ok := v.(*predicateValue); ok {
		return v, nil
	}
	children := v.Children()
	lowered := make([]values.Value, len(children))
	changed := false
	for i, child := range children {
		c, err := r.lowerMacroBody(child)
		if err != nil {
			return nil, err
		}
		lowered[i] = c
		changed = changed || c != child
	}
	switch vv := v.(type) {
	case *values.BinaryRelOpValue:
		op, left, right := predicates.RelOpComparisonType[vv.Comparison], lowered[0], lowered[1]
		// RelOpValue.toQueryPredicate puts the correlated operand on the left
		// (swapBinaryComparisonOperator): `2 <= x` compares x.
		if len(values.GetCorrelatedToOfValue(left)) == 0 && len(values.GetCorrelatedToOfValue(right)) > 0 {
			op, left, right = swappedComparison[op], right, left
		}
		pred, err := r.ResolveComparison(op, left, right)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	case *values.UnaryRelOpValue:
		var pred predicates.QueryPredicate
		var err error
		if vv.Comparison == values.RelOpIsNull {
			pred, err = r.ResolveIsNull(lowered[0])
		} else {
			pred, err = r.ResolveIsNotNull(lowered[0])
		}
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	case *values.AndOrValue:
		left, err := r.conditionOf(lowered[0])
		if err != nil {
			return nil, err
		}
		right, err := r.conditionOf(lowered[1])
		if err != nil {
			return nil, err
		}
		if vv.Op == values.AndOrOr {
			return &predicateValue{pred: r.ResolveOr(flattenOr(left, right)...)}, nil
		}
		return &predicateValue{pred: r.ResolveAnd(flattenAnd(left, right)...)}, nil
	case *values.NotValue:
		if pv, ok := lowered[0].(*predicateValue); ok {
			return &predicateValue{pred: r.ResolveNot(pv.pred)}, nil
		}
	case *values.InOpValue:
		if items, literal, ok := inListItems(lowered[1]); ok {
			pred, err := r.resolveInList(unpromoted(lowered[0]), items, literal)
			if err != nil {
				return nil, err
			}
			return &predicateValue{pred: pred}, nil
		}
	case *values.LikeOperatorValue:
		if pattern, ok := lowered[1].(*values.PatternForLikeValue); ok {
			pred, err := r.ResolveLike(lowered[0], pattern.PatternChild, pattern.EscapeChild)
			if err != nil {
				return nil, err
			}
			return &predicateValue{pred: pred}, nil
		}
	case values.TautologicalValue:
		return values.NewBooleanValue(true), nil
	case *values.ConditionSelectorValue:
		// walkCaseCondition: a condition is the predicate it resolves to.
		for i, impl := range lowered {
			if _, isPred := impl.(*predicateValue); isPred {
				continue
			}
			if b, isBool := impl.(*values.BooleanValue); isBool && i == len(lowered)-1 && b.Value != nil && *b.Value {
				if _, wasElse := vv.Implications[i].(values.TautologicalValue); wasElse {
					continue
				}
			}
			pred, err := r.liftValueToPredicate(impl)
			if err != nil {
				return nil, err
			}
			lowered[i] = &predicateValue{pred: pred}
			changed = true
		}
		return values.NewConditionSelectorValue(lowered), nil
	case *values.PickValue:
		// walkCaseFunctionCall types the branches as written.
		alternatives := make([]values.Value, len(lowered)-1)
		for i, alt := range lowered[1:] {
			alternatives[i] = unpromoted(alt)
		}
		typ := caseResultType(alternatives)
		return values.NewPickValue(lowered[0], promoteTemporalBranches(alternatives, typ), typ), nil
	case *values.ConstantValue:
		if vv.Value == nil && vv.Typ != nil && vv.Typ.Code() == values.TypeCodeNull {
			return values.NewNullValue(vv.Typ), nil
		}
	}
	if !changed {
		return v, nil
	}
	return values.WithChildrenChecked(v, lowered)
}

// inListItems are the items of an IN list built by `__internal_array`, as
// written: the resolver injects its own promotions.
func inListItems(list values.Value) ([]values.Value, bool, bool) {
	arr, ok := unpromoted(list).(*values.ArrayConstructorValue)
	if !ok {
		return nil, false, false
	}
	items := make([]values.Value, len(arr.Elements))
	literal := true
	for i, e := range arr.Elements {
		items[i] = unpromoted(e)
		switch items[i].(type) {
		case *values.ConstantValue, *values.BooleanValue:
		default:
			literal = false
		}
	}
	return items, literal, true
}

func unpromoted(v values.Value) values.Value {
	if p, ok := v.(*values.PromoteValue); ok {
		return p.Child
	}
	return v
}

// conditionOf is a lowered operand of AND/OR as a predicate.
func (r *Resolver) conditionOf(v values.Value) (predicates.QueryPredicate, error) {
	if pv, ok := v.(*predicateValue); ok {
		return pv.pred, nil
	}
	return r.liftValueToPredicate(v)
}
