// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
)

// firstUnsafeScalarFunction returns the name of the first ScalarFunctionValue
// under v that the Cascades pipeline does not admit; found reports whether
// there is one (its name may be empty).
func firstUnsafeScalarFunction(v values.Value) (name string, found bool) {
	values.WalkValue(v, func(node values.Value) bool {
		if sf, ok := node.(*values.ScalarFunctionValue); ok {
			if !values.IsCascadesSafeScalarFunction(sf.FuncName) {
				name, found = sf.FuncName, true
				return false
			}
		}
		return true
	})
	return name, found
}

// firstUnsafeFunctionInPredicate walks p's comparison and value-predicate
// operands for an unsafe scalar function. With namedOnly an unsafe function
// with an empty name is skipped and the walk continues, so a "" result means
// none was found.
func firstUnsafeFunctionInPredicate(p predicates.QueryPredicate, namedOnly bool) (name string, found bool) {
	hit := func(v values.Value) bool {
		fn, ok := firstUnsafeScalarFunction(v)
		if !ok || (namedOnly && fn == "") {
			return false
		}
		name, found = fn, true
		return true
	}
	predicates.WalkPredicate(p, func(qp predicates.QueryPredicate) bool {
		switch pred := qp.(type) {
		case *predicates.ComparisonPredicate:
			if hit(pred.Operand) {
				return false
			}
			if pred.Comparison.Operand != nil && hit(pred.Comparison.Operand) {
				return false
			}
		case *predicates.ValuePredicate:
			if hit(pred.Value) {
				return false
			}
		}
		return true
	})
	return name, found
}

func predicateContainsUnsafeFunction(p predicates.QueryPredicate) bool {
	_, found := firstUnsafeFunctionInPredicate(p, false)
	return found
}

func findUnsafeFuncInValue(v values.Value) string {
	name, _ := firstUnsafeScalarFunction(v)
	return name
}

func findUnsafeFuncInPredicate(p predicates.QueryPredicate) string {
	name, _ := firstUnsafeFunctionInPredicate(p, true)
	return name
}

// FindUnsupportedFunction walks the logical plan tree and returns the
// name of the first ScalarFunctionValue that isn't in the supported set.
// Returns "" if all functions are supported.
func FindUnsupportedFunction(op logical.LogicalOperator) string {
	if op == nil {
		return ""
	}
	if proj, ok := op.(*logical.LogicalProject); ok {
		for _, v := range proj.ProjectedValues {
			if fn := findUnsafeFuncInValue(v); fn != "" {
				return fn
			}
		}
	}
	if f, ok := op.(*logical.LogicalFilter); ok && f.Predicate != nil {
		if fn := findUnsafeFuncInPredicate(f.Predicate); fn != "" {
			return fn
		}
	}
	if u, ok := op.(*logical.LogicalUpdate); ok {
		// UPDATE SET RHS expressions must reject unsupported functions
		// just like projections, matching the naive path.
		for _, a := range u.Sets {
			if a.Value != nil {
				if fn := findUnsafeFuncInValue(a.Value); fn != "" {
					return fn
				}
			}
		}
	}
	for _, child := range op.Children() {
		if fn := FindUnsupportedFunction(child); fn != "" {
			return fn
		}
	}
	return ""
}
