// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// rejectWindowedValueInWhere is ExpressionVisitor.visitWhereExpr's rejection of
// a WindowedValue in the resolved expression, before the distance-rank
// comparison is lowered for planning.
func rejectWindowedValueInWhere(pred predicates.QueryPredicate) error {
	found := false
	check := func(v values.Value) {
		values.WalkValue(v, func(n values.Value) bool {
			if _, ok := n.(*values.RowNumberValue); ok {
				found = true
			}
			return !found
		})
	}
	predicates.WalkPredicate(pred, func(node predicates.QueryPredicate) bool {
		switch n := node.(type) {
		case *predicates.ComparisonPredicate:
			check(n.Operand)
			check(n.Comparison.Operand)
		case *predicates.ValuePredicate:
			check(n.Value)
		}
		return !found
	})
	if found {
		return api.NewError(api.ErrCodeWindowingError, "window functions are not allowed in WHERE")
	}
	return nil
}

// liftValueToPredicate is the predicate a bare value used as one is.
func (r *Resolver) liftValueToPredicate(v values.Value) (predicates.QueryPredicate, error) {
	// A BooleanValue converts itself (Expression.Utils.toUnderlyingPredicate):
	// a resolved condition is its predicate (an expanded macro body's
	// RelOpValue/AndOrValue/NotValue), LIKE is LikeOperatorValue.toQueryPredicate.
	if pv, ok := v.(*predicateValue); ok {
		return pv.pred, nil
	}
	if like, ok := v.(*values.LikeOperatorValue); ok {
		if pattern, ok := like.Pattern.(*values.PatternForLikeValue); ok {
			return predicates.NewComparisonPredicate(like.Probe, predicates.Comparison{
				Type: predicates.ComparisonLike, Operand: pattern,
			}), nil
		}
	}
	// Lift a bare value used as a predicate, mirroring Java's
	// Expression.Utils.toUnderlyingPredicate (Expression.java:384-399)
	// branch order. Shared by WHERE and ON (both reach here).
	//
	// 1. Concrete boolean literal TRUE/FALSE → ConstantPredicate (what
	//    the simplifier's constant-fold rules expect; a wrapped boolean
	//    would be opaque and unsimplified).
	if bv, ok := v.(*values.BooleanValue); ok && bv.Value != nil {
		if *bv.Value {
			return predicates.NewConstantPredicate(predicates.TriTrue), nil
		}
		return predicates.NewConstantPredicate(predicates.TriFalse), nil
	}
	// 2. NULL → constant (Java :384, `value instanceof NullValue`).
	//    Match the Value rather than its annotation: typed NULLs can carry a
	//    non-NULL type code too. Folded HERE, as Java's
	//    toUnderlyingPredicate returns ConstantPredicate.NULL for it.
	if _, isNull := v.(*values.NullValue); isNull {
		return predicates.NewConstantPredicate(predicates.TriUnknown), nil
	}
	switch v.Type().Code() {
	case values.TypeCodeBoolean, values.TypeCodeUnknown:
		// 4. A boolean value (column / expression) → `value = TRUE` (Java
		//    :399). This is byte-for-byte the ComparisonPredicate that
		//    `value = TRUE` builds (ResolveComparison, resolve_comparison.go), so a bare
		//    `WHERE flag` and `WHERE flag = TRUE` unify — same plan, same
		//    EXPLAIN, same semantic hash, and the SAME index match (Go's index
		//    matcher binds only *ComparisonPredicate; a bare ValuePredicate
		//    would never use a boolean index).
		//
		//    UNKNOWN is permitted (permissive-only divergence from Java's strict
		//    BOOLEAN assert): a value Go's pre-plan resolution can't type — a
		//    parameter, an expression, or a CTE/derived column whose projected
		//    type isn't propagated to the outer scope (it may legitimately be
		//    boolean, e.g. `WITH c AS (SELECT NOT flag AS x ...) ... WHERE x`).
		//    Definitively-typed columns (DOUBLE/FLOAT/BYTES) are typed by
		//    sqlTypeToCascadesType and hit the non-boolean branch below — they
		//    are NOT Unknown, so this never silently accepts a known non-boolean.
		return predicates.NewComparisonPredicate(v, predicates.Comparison{
			Type:    predicates.ComparisonEquals,
			Operand: values.NewBooleanValue(true),
		}), nil
	default:
		// 3. A definitively-typed non-boolean bare value is a type error
		//    (Java :389 asserts getTypeCode() == BOOLEAN → DATATYPE_MISMATCH).
		//    Clause-agnostic wording: this lift is shared by WHERE and ON.
		return nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
			"expected boolean expression, got type %s", v.Type())
	}
}

// flattenAnd/flattenOr collapse left-deep chains built by the
// parser. `a AND b AND c` parses as (and (and a b) c) — here we
// return [a b c] so ResolveAnd produces a single 3-child And
// rather than nested pairs, the flat conjunction Java's AndPredicate.and
// builds; no simplification rule flattens it later.
func flattenAnd(preds ...predicates.QueryPredicate) []predicates.QueryPredicate {
	var out []predicates.QueryPredicate
	for _, p := range preds {
		if and, ok := p.(*predicates.AndPredicate); ok {
			out = append(out, and.SubPredicates...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

func flattenOr(preds ...predicates.QueryPredicate) []predicates.QueryPredicate {
	var out []predicates.QueryPredicate
	for _, p := range preds {
		if or, ok := p.(*predicates.OrPredicate); ok {
			out = append(out, or.SubPredicates...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

// UnsupportedExpressionShapeError signals an expression shape the
// seed walker doesn't handle. Callers catching this can fall back
// to the existing logical-builder path (which handles the full
// surface) rather than failing at the SQL level.
type UnsupportedExpressionShapeError struct {
	Shape string
}

func (e *UnsupportedExpressionShapeError) Error() string {
	return fmt.Sprintf("expr.WalkExpression: unsupported shape: %s", e.Shape)
}
