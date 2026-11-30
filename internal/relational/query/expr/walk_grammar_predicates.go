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

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// walkGrammarPredicate handles PredicateContext shapes that modify
// a preceding atom — IS [NOT] NULL today, BETWEEN / IN / LIKE in
// follow-up commits.
func (r *Resolver) walkGrammarPredicate(atom antlrgen.IExpressionAtomContext, pred antlrgen.IPredicateContext) (predicates.QueryPredicate, error) {
	if atom == nil {
		return nil, fmt.Errorf("expr.walkGrammarPredicate: nil atom")
	}
	switch p := pred.(type) {
	case *antlrgen.IsExpressionContext:
		return r.walkIsPredicate(atom, p)
	case *antlrgen.InPredicateContext:
		return r.walkInPredicate(atom, p)
	case *antlrgen.LikePredicateContext:
		return r.walkLikePredicate(atom, p)
	case *antlrgen.BetweenComparisonPredicateContext:
		return r.walkBetweenPredicate(atom, p)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("grammar Predicate %T", pred)}
}

// walkIsPredicate resolves `x IS [NOT] NULL | TRUE | FALSE`.
func (r *Resolver) walkIsPredicate(atom antlrgen.IExpressionAtomContext, p *antlrgen.IsExpressionContext) (predicates.QueryPredicate, error) {
	lhs, err := r.walkOperand(atom)
	if err != nil {
		return nil, err
	}
	switch {
	case p.NULL_LITERAL() != nil:
		if p.NOT() != nil {
			return r.ResolveIsNotNull(lhs)
		}
		return r.ResolveIsNull(lhs)
	case p.TRUE() != nil:
		return r.resolveIsBoolean(lhs, true, p.NOT() != nil)
	case p.FALSE() != nil:
		return r.resolveIsBoolean(lhs, false, p.NOT() != nil)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: "IS expression with no recognised literal"}
}

// walkInPredicate resolves `x [NOT] IN (...)`; the list forms other than a
// plain expression list are dispatched from here.
func (r *Resolver) walkInPredicate(atom antlrgen.IExpressionAtomContext, p *antlrgen.InPredicateContext) (predicates.QueryPredicate, error) {
	// `x IN (a, b, c)` via the Expressions branch of InList.
	// Subquery / parameter / single-column forms not wired yet.
	il := p.InList()
	if il == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "InPredicate with nil InList"}
	}
	ilc, ok := il.(*antlrgen.InListContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("InList ctx %T", il)}
	}
	exprs := ilc.Expressions()
	if exprs == nil {
		return r.walkInWithoutExpressions(atom, p, ilc)
	}
	ec, ok := exprs.(*antlrgen.ExpressionsContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("Expressions ctx %T", exprs)}
	}
	return r.walkInExpressionList(atom, p, ec)
}

// walkInWithoutExpressions resolves an IN list that is not an expression list:
// a subquery, a bare column reference, or a bound ARRAY parameter.
func (r *Resolver) walkInWithoutExpressions(atom antlrgen.IExpressionAtomContext, p *antlrgen.InPredicateContext, ilc *antlrgen.InListContext) (predicates.QueryPredicate, error) {
	if ilc.QueryExpressionBody() != nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "IN with subquery"}
	}
	// A bare COLUMN REFERENCE as the whole list — `b IN xs`, with NO
	// brackets. This is a distinct grammar alternative from
	// `b IN (xs)`, which is the expressions branch carrying one item.
	if fcn := ilc.FullColumnName(); fcn != nil {
		return r.resolveInAgainstColumnList(p, atom, fcn)
	}
	// `x IN ?`: the parameter is bound to an ARRAY, whose elements are
	// the list.
	if pp, ok := ilc.PreparedStatementParameter().(*antlrgen.PreparedStatementParameterContext); ok && pp != nil {
		if inPred, handled, err := r.walkInBoundArray(atom, p, pp); handled {
			return inPred, err
		}
	}
	return nil, &InColumnRefError{}
}

// walkInBoundArray resolves `x IN ?` over a bound ARRAY parameter; handled is
// false when the parameter is not bound.
func (r *Resolver) walkInBoundArray(atom antlrgen.IExpressionAtomContext, p *antlrgen.InPredicateContext, pp *antlrgen.PreparedStatementParameterContext) (predicates.QueryPredicate, bool, error) {
	bound, ok := BoundParameter(pp.GetStart())
	if !ok {
		return nil, false, nil
	}
	arr, ok := bound.(*values.ConstantValue)
	elems, isSlice := any(nil), false
	if ok {
		elems, isSlice = arr.Value.([]any)
	}
	if !isSlice {
		return nil, true, api.NewError(api.ErrCodeInvalidArgumentForFunction,
			"IN ? requires an ARRAY parameter")
	}
	lhsVal, err := r.walkOperand(atom)
	if err != nil {
		return nil, true, err
	}
	elemType := values.TypeUnknown
	if at, ok := arr.Typ.(*values.ArrayType); ok && at.ElementType != nil {
		elemType = values.WithNullability(at.ElementType, false)
	}
	list := make([]values.Value, 0, len(elems.([]any)))
	for _, el := range elems.([]any) {
		if el == nil {
			return nil, true, errNullArrayElement()
		}
		list = append(list, &values.ConstantValue{Value: el, Typ: elemType})
	}
	inPred, err := r.ResolveIn(lhsVal, list)
	if err != nil {
		return nil, true, err
	}
	if p.NOT() != nil {
		return r.ResolveNot(inPred), true, nil
	}
	return inPred, true, nil
}

// walkInExpressionList resolves `x [NOT] IN (e1, e2, ...)`.
func (r *Resolver) walkInExpressionList(atom antlrgen.IExpressionAtomContext, p *antlrgen.InPredicateContext, ec *antlrgen.ExpressionsContext) (predicates.QueryPredicate, error) {
	lhsVal, err := r.walkOperand(atom)
	if err != nil {
		return nil, err
	}
	list := make([]values.Value, 0, len(ec.AllExpression()))
	for _, e := range ec.AllExpression() {
		// An item is a function argument (operand position), so a
		// comparison is a boolean value: `d IN (3 < 4)`.
		v, err := r.walkExpressionInner(e, posOperand)
		if err != nil {
			return nil, err
		}
		// Each ITEM is a function argument on Java's side: the list becomes
		// resolveFunction("__internal_array", items…)
		// (ExpressionVisitor.java:656), which flattens single-item records
		// like every other resolveFunction call. The left operand above
		// already flattens via walkOperand; the items did not, so
		// `b IN ((10), 20)` built a one-field record for the first item and
		// died with 0AF00 "a comparison operand of complex type (record) is
		// not supported" where Java answers the same rows as `IN (10, 20)`.
		v, err = functions.FlattenRecordWithOneField(v)
		if err != nil {
			return nil, err
		}
		// A bare NULL item is Java's AstNormalizer rejection (42809); any
		// other NULL item — parenthesised, or a bound NULL — is an ARRAY
		// element that cannot be NULL (0A000).
		if IsBareNullLiteral(e) {
			return nil, &InListNullError{}
		}
		if isNullConstant(v) {
			return nil, errNullArrayElement()
		}
		list = append(list, v)
	}
	inPred, err := r.resolveInList(lhsVal, list, inListIsLiteral(ec))
	if err != nil {
		return nil, err
	}
	if p.NOT() != nil {
		return r.ResolveNot(inPred), nil
	}
	return inPred, nil
}

// walkLikePredicate resolves `x [NOT] LIKE pattern [ESCAPE e]`.
func (r *Resolver) walkLikePredicate(atom antlrgen.IExpressionAtomContext, p *antlrgen.LikePredicateContext) (predicates.QueryPredicate, error) {
	// Java's visitLikePredicate (ExpressionVisitor.java:695-710): the
	// pattern is an ordinary constant, the escape its one token decoded,
	// an absent ESCAPE a NULL escape.
	lhsVal, err := r.walkAtom(atom)
	if err != nil {
		return nil, err
	}
	patVal, err := r.walkConstant(p.GetPattern())
	if err != nil {
		return nil, err
	}
	var escText any
	if escTok := p.GetEscape(); escTok != nil {
		escText = stripStringLiteral(escTok.GetText())
	}
	escVal, err := r.ResolveConstant(escText)
	if err != nil {
		return nil, err
	}
	like, err := r.ResolveLike(lhsVal, patVal, escVal)
	if err != nil {
		return nil, err
	}
	if p.NOT() != nil {
		return r.ResolveNot(like), nil
	}
	return like, nil
}

// walkBetweenPredicate resolves `x [NOT] BETWEEN lo AND hi`.
func (r *Resolver) walkBetweenPredicate(atom antlrgen.IExpressionAtomContext, p *antlrgen.BetweenComparisonPredicateContext) (predicates.QueryPredicate, error) {
	// `x BETWEEN lo AND hi` → x >= lo AND x <= hi.
	// `x NOT BETWEEN lo AND hi` → NOT (x >= lo AND x <= hi),
	// which the NotComparisonRewrite rule will canonicalise.
	lhsVal, err := r.walkOperand(atom)
	if err != nil {
		return nil, err
	}
	loVal, err := r.walkOperand(p.GetLeft())
	if err != nil {
		return nil, err
	}
	hiVal, err := r.walkOperand(p.GetRight())
	if err != nil {
		return nil, err
	}
	lowerBound, err := r.ResolveComparison(predicates.ComparisonGreaterThanEq, lhsVal, loVal)
	if err != nil {
		return nil, err
	}
	upperBound, err := r.ResolveComparison(predicates.ComparisonLessThanOrEq, lhsVal, hiVal)
	if err != nil {
		return nil, err
	}
	between := r.ResolveAnd(lowerBound, upperBound)
	if p.NOT() != nil {
		return r.ResolveNot(between), nil
	}
	return between, nil
}

// resolveIsBoolean desugars `x IS [NOT] TRUE` and `x IS [NOT] FALSE`
// into the 2VL-correct form `(x IS NOT NULL) AND (x = literal)` (and
// NOT-wrapped for the negated form). The naive `x = TRUE` differs
// from SQL's `x IS TRUE` on NULL inputs:
//
//	NULL = TRUE  → UNKNOWN   (Kleene 3VL)
//	NULL IS TRUE → FALSE     (SQL 2VL — definite)
//
// The difference is invisible at the WHERE top level (UNKNOWN is
// treated as not-selected, same as FALSE) but diverges once the
// predicate is nested under NOT, OR, or any downstream expression
// that distinguishes UNKNOWN from FALSE. The explicit null-check
// forces the correct 2VL outcome.
func (r *Resolver) resolveIsBoolean(lhs values.Value, literal, negated bool) (predicates.QueryPredicate, error) {
	notNull, err := r.ResolveIsNotNull(lhs)
	if err != nil {
		return nil, err
	}
	eq := predicates.NewComparisonPredicate(lhs, predicates.Comparison{
		Type: predicates.ComparisonEquals, Operand: values.NewBooleanValue(literal),
	})
	isBool := r.ResolveAnd(notNull, eq)
	if negated {
		return r.ResolveNot(isBool), nil
	}
	return isBool, nil
}

// walkBinaryComparison converts `left OP right` into a
// ComparisonPredicate via ResolveComparison. Operator dispatch
// reads ComparisonOperator's terminal-token accessors — there's no
// single GetText we can rely on since `!=`, `<>`, `>=` all span
// two tokens.
func (r *Resolver) walkBinaryComparison(bc *antlrgen.BinaryComparisonPredicateContext) (predicates.QueryPredicate, error) {
	op, err := comparisonOpFromCtx(bc.ComparisonOperator())
	if err != nil {
		return nil, err
	}
	// The approved Go nullable-array READ extension: a comparison between two
	// array constructors of literals, one holding a NULL, builds them with
	// nullable elements (`[1, NULL] = [1, NULL]` is TRUE) where Java refuses
	// the NULL element. Every other NULL array element is refused.
	mode := walkMode{pos: posOperand, allowNullArrayElements: nullableArrayLiteralComparison(op, bc)}
	left, err := r.walkFunctionOperand(bc.GetLeft(), mode)
	if err != nil {
		return nil, err
	}
	right, err := r.walkFunctionOperand(bc.GetRight(), mode)
	if err != nil {
		return nil, err
	}
	return r.ResolveComparison(op, left, right)
}

func nullableArrayLiteralComparison(op predicates.ComparisonType, bc *antlrgen.BinaryComparisonPredicateContext) bool {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
		predicates.ComparisonIsDistinctFrom, predicates.ComparisonNotDistinctFrom:
	default:
		return false
	}
	sawNull := false
	for _, side := range []antlr.Tree{bc.GetLeft(), bc.GetRight()} {
		arr, ok := singleChildDescendant[*antlrgen.ArrayConstructorContext](side)
		if !ok {
			return false
		}
		exprs := arr.Expressions()
		if exprs == nil {
			continue
		}
		for _, e := range exprs.AllExpression() {
			if IsBareNullLiteral(e) {
				sawNull = true
				continue
			}
			if _, isConst := singleChildDescendant[*antlrgen.ConstantExpressionAtomContext](e); !isConst {
				return false
			}
		}
	}
	return sawNull
}

// singleChildDescendant descends through single-child nodes to a T.
func singleChildDescendant[T antlr.Tree](tree antlr.Tree) (T, bool) {
	current := tree
	for current != nil {
		if t, ok := current.(T); ok {
			return t, true
		}
		if current.GetChildCount() != 1 {
			break
		}
		current = current.GetChild(0)
	}
	var zero T
	return zero, false
}

// ComparisonOpFromCtx is the comparison a comparison operator names.
func ComparisonOpFromCtx(op antlrgen.IComparisonOperatorContext) (predicates.ComparisonType, error) {
	return comparisonOpFromCtx(op)
}

// comparisonOpFromCtx reads the terminal tokens on a
// ComparisonOperator context to identify the operator. Mirrors
// the grammar:
//
//	= | > | < | >= | <= | <> | != | IS [NOT] DISTINCT FROM
func comparisonOpFromCtx(op antlrgen.IComparisonOperatorContext) (predicates.ComparisonType, error) {
	if op == nil {
		return predicates.ComparisonEquals, fmt.Errorf("comparisonOpFromCtx: nil operator")
	}
	c, ok := op.(*antlrgen.ComparisonOperatorContext)
	if !ok {
		return predicates.ComparisonEquals, fmt.Errorf("comparisonOpFromCtx: unexpected ctx %T", op)
	}
	hasEq := c.EQUAL_SYMBOL() != nil
	hasGt := c.GREATER_SYMBOL() != nil
	hasLt := c.LESS_SYMBOL() != nil
	hasNot := c.EXCLAMATION_SYMBOL() != nil
	// Spread multi-token operators. Token order matters — the
	// grammar emits <= as '<' '=', not '=' '<'.
	if c.IS() != nil && c.DISTINCT() != nil && c.FROM() != nil {
		if c.NOT() != nil {
			return predicates.ComparisonNotDistinctFrom, nil
		}
		return predicates.ComparisonIsDistinctFrom, nil
	}
	switch {
	case hasEq && !hasGt && !hasLt && !hasNot:
		return predicates.ComparisonEquals, nil
	case hasNot && hasEq:
		return predicates.ComparisonNotEquals, nil
	case hasLt && hasGt: // <>
		return predicates.ComparisonNotEquals, nil
	case hasLt && hasEq:
		return predicates.ComparisonLessThanOrEq, nil
	case hasGt && hasEq:
		return predicates.ComparisonGreaterThanEq, nil
	case hasLt:
		return predicates.ComparisonLessThan, nil
	case hasGt:
		return predicates.ComparisonGreaterThan, nil
	}
	return predicates.ComparisonEquals, &UnsupportedExpressionShapeError{
		Shape: "ComparisonOperator: " + c.GetText(),
	}
}
