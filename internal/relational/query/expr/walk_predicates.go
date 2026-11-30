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
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// WalkPredicate is the dual of WalkExpression — returns a cascades
// QueryPredicate for an expression that's semantically boolean.
// Handles:
//
//   - LogicalExpression: `a AND b`, `a OR b` → And/Or predicate.
//     NOT is a grammar-level unary-expression, handled separately.
//   - PredicatedExpression with BinaryComparisonPredicate atom →
//     ComparisonPredicate.
//   - PredicatedExpression with a plain value atom → ValuePredicate
//     (bare boolean column like `WHERE flag`).
//
// Other shapes (BETWEEN, IN, LIKE, IS NULL via grammar's Predicate
// node; NOT; XOR) return UnsupportedExpressionShapeError.
func (r *Resolver) WalkPredicate(ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if o := walkObserver.Load(); o != nil {
		return r.observePredicate(o, ctx)
	}
	return r.walkPredicateEntry(ctx)
}

func (r *Resolver) walkPredicateEntry(ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	pred, err := r.walkPredicate(ctx)
	if err != nil || ctx == nil {
		return pred, err
	}
	if _, where := ctx.GetParent().(antlrgen.IWhereExprContext); !where {
		return pred, nil
	}
	if err := rejectWindowedValueInWhere(pred); err != nil {
		return nil, err
	}
	return pred, nil
}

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

func (r *Resolver) walkPredicate(ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if ctx == nil {
		return nil, fmt.Errorf("expr.WalkPredicate: nil context")
	}
	switch c := ctx.(type) {
	case *antlrgen.PredicatedExpressionContext:
		return r.walkPredicatedExpression(c)
	case *antlrgen.LogicalExpressionContext:
		return r.walkLogicalExpression(c)
	case *antlrgen.NotExpressionContext:
		child, err := r.walkPredicateEntry(c.Expression())
		if err != nil {
			return nil, err
		}
		return r.ResolveNot(child), nil
	case *antlrgen.ExistsExpressionAtomContext:
		return r.walkExistsPredicate(c)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", ctx)}
}

// walkPredicatedExpression handles the leaf case — a bare value or
// a BinaryComparisonPredicate atom, plus grammar Predicate shapes
// (IS NULL / IS NOT NULL) that modify the preceding atom.
func (r *Resolver) walkPredicatedExpression(pred *antlrgen.PredicatedExpressionContext) (predicates.QueryPredicate, error) {
	if p := pred.Predicate(); p != nil {
		return r.walkGrammarPredicate(pred.ExpressionAtom(), p)
	}
	atom := pred.ExpressionAtom()
	if bc, ok := atom.(*antlrgen.BinaryComparisonPredicateContext); ok {
		return r.walkBinaryComparison(bc)
	}
	// Parenthesised predicate: `(cond)` surfaces as a RecordConstructor
	// atom with one unnamed child. Try the predicate-form recursion
	// first; if it turns out not to be predicate-shaped (just a bare
	// paren-wrapped value), fall through to the value path.
	if rc, ok := atom.(*antlrgen.RecordConstructorExpressionAtomContext); ok {
		if inner, err := r.unwrapParenPredicate(rc.RecordConstructor()); err == nil {
			return inner, nil
		}
		// Otherwise fall through — rc might be a bare paren-wrapped
		// value (unusual in WHERE but legal syntactically).
	}
	// The WHOLE clause being a bare atom makes it nobody's function argument, so
	// a one-field record inside it is not flattened: `WHERE [(id)]` is Java's
	// 42804 "expected boolean expression", not the 22000 a flattened argument
	// raises. The operand of NOT / AND / OR is an argument (resolveFunction), and
	// a parenthesised atom is the Go-only condition read of `(cond)`
	// (DIVERGENCES.md, "Parenthesized WHERE condition"), so both flatten.
	var v values.Value
	var err error
	if _, paren := atom.(*antlrgen.RecordConstructorExpressionAtomContext); paren || isLogicalOperand(pred) {
		v, err = r.walkAtom(atom)
	} else {
		v, err = r.walkAtomInner(atom, walkMode{pos: posPredicate})
	}
	if err != nil {
		return nil, err
	}
	return r.liftValueToPredicate(v)
}

// isLogicalOperand reports whether the expression is a direct operand of NOT,
// AND or OR.
func isLogicalOperand(e antlrgen.IExpressionContext) bool {
	switch e.GetParent().(type) {
	case *antlrgen.NotExpressionContext, *antlrgen.LogicalExpressionContext:
		return true
	}
	return false
}

// bareValueAtom returns the atom of an expression that is a bare value -- no
// grammar predicate, not a comparison, not a parenthesised expression -- and
// nil for any other shape. walkPredicatedExpression walks such an atom with
// walkAtomInner and lifts it (liftValueToPredicate), unless it is the operand of
// NOT, AND or OR (walkAtom, which flattens a one-field record), so a caller
// holding one can walk it once and decide between the value and the predicate.
func bareValueAtom(expr antlrgen.IExpressionContext) antlrgen.IExpressionAtomContext {
	pe, ok := expr.(*antlrgen.PredicatedExpressionContext)
	if !ok || pe.Predicate() != nil {
		return nil
	}
	switch atom := pe.ExpressionAtom().(type) {
	case *antlrgen.BinaryComparisonPredicateContext, *antlrgen.RecordConstructorExpressionAtomContext:
		return nil
	default:
		return atom
	}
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

// unwrapParenPredicate recurses WalkPredicate on a single-element
// parenthesised expression. Returns error if the RecordConstructor
// shape isn't a simple paren-wrap (multi-element, named field,
// OfType clause).
func (r *Resolver) unwrapParenPredicate(rc antlrgen.IRecordConstructorContext) (predicates.QueryPredicate, error) {
	if rc == nil {
		return nil, fmt.Errorf("unwrapParenPredicate: nil")
	}
	rcc, ok := rc.(*antlrgen.RecordConstructorContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("RecordConstructor ctx %T", rc)}
	}
	exprs := rcc.AllExpressionWithOptionalName()
	if len(exprs) != 1 || rcc.OfTypeClause() != nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor not a 1-elem paren-wrap"}
	}
	ewon, ok := exprs[0].(*antlrgen.ExpressionWithOptionalNameContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("ExpressionWithOptionalName ctx %T", exprs[0])}
	}
	if ewon.Uid() != nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor with named field"}
	}
	return r.walkPredicateEntry(ewon.Expression())
}

// walkLogicalExpression builds a cascades And/Or predicate from a
// LogicalExpression (`a AND b` / `a OR b`). Left-associative chains
// in the grammar mean `a AND b AND c` nests as `(a AND b) AND c`;
// we flatten on the fly when the LHS is already the same kind.
func (r *Resolver) walkLogicalExpression(le *antlrgen.LogicalExpressionContext) (predicates.QueryPredicate, error) {
	op := le.LogicalOperator()
	if op == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "LogicalExpression with nil operator"}
	}
	lo, ok := op.(*antlrgen.LogicalOperatorContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("LogicalOperator ctx %T", op)}
	}
	exprs := le.AllExpression()
	if len(exprs) != 2 {
		return nil, &UnsupportedExpressionShapeError{
			Shape: fmt.Sprintf("LogicalExpression with %d children; expected 2", len(exprs)),
		}
	}
	left, err := r.walkPredicateEntry(exprs[0])
	if err != nil {
		return nil, err
	}
	right, err := r.walkPredicateEntry(exprs[1])
	if err != nil {
		return nil, err
	}
	switch {
	case lo.AND() != nil || len(lo.AllBIT_AND_OP()) == 2:
		return r.ResolveAnd(flattenAnd(left, right)...), nil
	case lo.OR() != nil || len(lo.AllBIT_OR_OP()) == 2:
		return r.ResolveOr(flattenOr(left, right)...), nil
	case lo.XOR() != nil:
		// Desugar `a XOR b` → `(a OR b) AND NOT (a AND b)`.
		// This is exact under Kleene 3VL: both sides evaluate to
		// UNKNOWN iff either input is UNKNOWN, which is the expected
		// behaviour for NULL XOR x.
		or := r.ResolveOr(flattenOr(left, right)...)
		and := r.ResolveAnd(flattenAnd(left, right)...)
		return r.ResolveAnd(or, r.ResolveNot(and)), nil
	}
	return nil, &UnsupportedExpressionShapeError{Shape: "LogicalOperator: " + lo.GetText()}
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

// UnsupportedExpressionShapeError signals a parse-tree shape the
// seed walker doesn't handle. Callers catching this can fall back
// to the existing logical-builder path (which handles the full
// surface) rather than failing at the SQL level.
type UnsupportedExpressionShapeError struct {
	Shape string
}

func (e *UnsupportedExpressionShapeError) Error() string {
	return fmt.Sprintf("expr.WalkExpression: unsupported shape: %s", e.Shape)
}

// unwrapParenExpression returns the inner IExpressionContext of a single-element
// unnamed parenthesized RecordConstructor `(<expr>)`, or nil for any other atom
// shape. The boolean-context analog of existsAtomInExpressionAtom's unwrap,
// reused by WhereExistsInScalarPosition to descend through `( ... )` wrappers.
func unwrapParenExpression(atom antlrgen.IExpressionAtomContext) antlrgen.IExpressionContext {
	rc, ok := atom.(*antlrgen.RecordConstructorExpressionAtomContext)
	if !ok {
		return nil
	}
	rcc, ok := rc.RecordConstructor().(*antlrgen.RecordConstructorContext)
	if !ok || rcc.OfTypeClause() != nil {
		return nil
	}
	exprs := rcc.AllExpressionWithOptionalName()
	if len(exprs) != 1 {
		return nil
	}
	ewon, ok := exprs[0].(*antlrgen.ExpressionWithOptionalNameContext)
	if !ok || ewon.Uid() != nil {
		return nil
	}
	return ewon.Expression()
}
