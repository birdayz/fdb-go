package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// walkGrammarPredicateAST is walkGrammarPredicate: IS, IN, LIKE and BETWEEN,
// the grammar's predicates, which modify the atom before them. pos is the
// position of the walk that reached the node, for the hit tally only.
func (r *Resolver) walkGrammarPredicateAST(e ast.Expr, pos walkPos) (predicates.QueryPredicate, error) {
	r.hit(famPredicate, pos)
	switch p := e.(type) {
	case *ast.IsExpr:
		return r.walkIsAST(p)
	case *ast.InExpr:
		return r.walkInAST(p)
	case *ast.LikeExpr:
		return r.walkLikeAST(p)
	case *ast.BetweenExpr:
		return r.walkBetweenAST(p)
	}
	return nil, unsupportedShape(e)
}

// walkOperandAST is walkOperand.
func (r *Resolver) walkOperandAST(atom ast.Expr) (values.Value, error) {
	return r.walkFunctionOperandAST(atom, walkMode{pos: posOperand})
}

// walkIsAST is walkIsPredicate.
func (r *Resolver) walkIsAST(p *ast.IsExpr) (predicates.QueryPredicate, error) {
	lhs, err := r.walkOperandAST(p.Expr())
	if err != nil {
		return nil, err
	}
	switch p.Test() {
	case ast.IsNull:
		if p.Not() {
			return r.ResolveIsNotNull(lhs)
		}
		return r.ResolveIsNull(lhs)
	case ast.IsTrue:
		return r.resolveIsBoolean(lhs, true, p.Not())
	case ast.IsFalse:
		return r.resolveIsBoolean(lhs, false, p.Not())
	}
	return nil, &UnsupportedExpressionShapeError{Shape: "IS expression with no recognised literal"}
}

// walkInAST is walkInPredicate: the four list forms of the grammar.
func (r *Resolver) walkInAST(p *ast.InExpr) (predicates.QueryPredicate, error) {
	switch {
	case len(p.List()) > 0:
		return r.walkInExpressionListAST(p)
	case p.Query() != nil:
		return nil, &UnsupportedExpressionShapeError{Shape: "IN with subquery"}
	case p.Column() != nil:
		return r.walkInAgainstColumnListAST(p)
	case p.Param() != nil:
		if inPred, handled, err := r.walkInBoundArrayAST(p); handled {
			return inPred, err
		}
	}
	return nil, &InColumnRefError{}
}

// walkInAgainstColumnListAST is resolveInAgainstColumnList.
func (r *Resolver) walkInAgainstColumnListAST(p *ast.InExpr) (predicates.QueryPredicate, error) {
	lhsVal, err := r.walkOperandAST(p.Expr())
	if err != nil {
		return nil, err
	}
	listVal, err := r.walkColumnRefAST(p.Column())
	if err != nil {
		return nil, err
	}
	return r.resolveInAgainstColumn(p.Not(), lhsVal, listVal)
}

// walkInBoundArrayAST is walkInBoundArray; handled is false when the parameter
// is not bound.
func (r *Resolver) walkInBoundArrayAST(p *ast.InExpr) (predicates.QueryPredicate, bool, error) {
	bound, ok := r.boundAt(p.Param())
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
	lhsVal, err := r.walkOperandAST(p.Expr())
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
	if p.Not() {
		return r.ResolveNot(inPred), true, nil
	}
	return inPred, true, nil
}

// walkInExpressionListAST is walkInExpressionList.
func (r *Resolver) walkInExpressionListAST(p *ast.InExpr) (predicates.QueryPredicate, error) {
	lhsVal, err := r.walkOperandAST(p.Expr())
	if err != nil {
		return nil, err
	}
	items := p.List()
	list := make([]values.Value, 0, len(items))
	literal := true
	for _, e := range items {
		// An item is a function argument (operand position), so a comparison is a
		// boolean value, and a one-field record flattens like the left operand.
		v, err := r.walkExpressionInnerAST(e, posOperand)
		if err != nil {
			return nil, err
		}
		v, err = functions.FlattenRecordWithOneField(v)
		if err != nil {
			return nil, err
		}
		if isBareNullLiteralAST(e) {
			return nil, &InListNullError{}
		}
		if isNullConstant(v) {
			return nil, errNullArrayElement()
		}
		if _, isLit := e.(*ast.LiteralExpr); !isLit {
			literal = false
		}
		list = append(list, v)
	}
	inPred, err := r.resolveInList(lhsVal, list, literal)
	if err != nil {
		return nil, err
	}
	if p.Not() {
		return r.ResolveNot(inPred), nil
	}
	return inPred, nil
}

// walkLikeAST is walkLikePredicate: the pattern is a constant and the escape
// its one token, decoded, an absent ESCAPE a NULL escape.
func (r *Resolver) walkLikeAST(p *ast.LikeExpr) (predicates.QueryPredicate, error) {
	lhsVal, err := r.walkAtomAST(p.Expr())
	if err != nil {
		return nil, err
	}
	pattern, ok := p.Pattern().(*ast.LiteralExpr)
	if !ok {
		return nil, unsupportedShape(p.Pattern())
	}
	patVal, err := r.walkLiteralAST(pattern)
	if err != nil {
		return nil, err
	}
	var escText any
	if p.HasEscape() {
		escText = p.Escape()
	}
	escVal, err := r.ResolveConstant(escText)
	if err != nil {
		return nil, err
	}
	like, err := r.ResolveLike(lhsVal, patVal, escVal)
	if err != nil {
		return nil, err
	}
	if p.Not() {
		return r.ResolveNot(like), nil
	}
	return like, nil
}

// walkBetweenAST is walkBetweenPredicate: x >= lo AND x <= hi.
func (r *Resolver) walkBetweenAST(p *ast.BetweenExpr) (predicates.QueryPredicate, error) {
	lhsVal, err := r.walkOperandAST(p.Expr())
	if err != nil {
		return nil, err
	}
	loVal, err := r.walkOperandAST(p.Low())
	if err != nil {
		return nil, err
	}
	hiVal, err := r.walkOperandAST(p.High())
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
	if p.Not() {
		return r.ResolveNot(between), nil
	}
	return between, nil
}

// isBareNullLiteralAST is IsBareNullLiteral: a NULL token itself, not NOT NULL,
// a parenthesised NULL or a cast of one.
func isBareNullLiteralAST(e ast.Expr) bool {
	l, ok := e.(*ast.LiteralExpr)
	return ok && l.Kind() == ast.LitNull && !l.NotNull()
}

// nullableArrayLiteralComparisonAST is nullableArrayLiteralComparison: both
// sides are array constructors of literals, one holding a bare NULL. A
// parenthesised side is not one (the ANTLR walker descends single-child nodes
// only, and a parenthesis has three).
func nullableArrayLiteralComparisonAST(op predicates.ComparisonType, b *ast.BinaryExpr) bool {
	switch op {
	case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
		predicates.ComparisonIsDistinctFrom, predicates.ComparisonNotDistinctFrom:
	default:
		return false
	}
	sawNull := false
	for _, side := range []ast.Expr{b.Left(), b.Right()} {
		arr, ok := side.(*ast.ArrayConstructorExpr)
		if !ok {
			return false
		}
		for _, e := range arr.Elements() {
			if isBareNullLiteralAST(e) {
				sawNull = true
				continue
			}
			if _, isConst := e.(*ast.LiteralExpr); !isConst {
				return false
			}
		}
	}
	return sawNull
}
