package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
)

// walkPredicateAST is walkPredicate over an expression that is nobody's operand:
// the whole clause, or the inside of a parenthesis.
func (r *Resolver) walkPredicateAST(e ast.Expr) (predicates.QueryPredicate, error) {
	return r.walkPredicateOperandAST(e, false)
}

// walkPredicateOperandAST is walkPredicate, told whether e is a direct operand
// of NOT, AND, OR or XOR (the ANTLR walker reads that off the parent of the
// context). A bare atom that is not an operand is nobody's function argument,
// so a one-field record in it is not flattened; an operand's and a
// parenthesised atom's is (walkPredicatedExpression).
func (r *Resolver) walkPredicateOperandAST(e ast.Expr, operand bool) (predicates.QueryPredicate, error) {
	if e == nil {
		return nil, fmt.Errorf("expr.WalkPredicate: nil context")
	}
	switch c := e.(type) {
	case *ast.UnaryExpr:
		r.hit(famLogic, posPredicate)
		child, err := r.walkPredicateOperandAST(c.Operand(), true)
		if err != nil {
			return nil, err
		}
		return r.ResolveNot(child), nil
	case *ast.BinaryExpr:
		switch {
		case isLogicOp(c.Op()):
			return r.walkLogicalAST(c, posPredicate)
		case isComparisonOp(c.Op()):
			return r.walkBinaryComparisonAST(c, posPredicate)
		}
	case *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr:
		return r.walkGrammarPredicateAST(e, posPredicate)
	case *ast.ExistsExpr:
		return r.walkExistsPredicateAST(c, posPredicate)
	case *ast.ParenExpr:
		// A parenthesised predicate: try the predicate recursion first, and fall
		// back to the value path when the inside is not predicate-shaped.
		r.hit(famParen, posPredicate)
		inner, err := r.walkPredicateAST(c.Inner())
		if err == nil {
			return inner, nil
		}
	}
	var v values.Value
	var err error
	switch e.(type) {
	case *ast.ParenExpr, *ast.RecordConstructorExpr:
		v, err = r.walkAtomAST(e)
	default:
		if operand {
			v, err = r.walkAtomAST(e)
		} else {
			v, err = r.walkAtomInnerAST(e, walkMode{pos: posPredicate})
		}
	}
	if err != nil {
		return nil, err
	}
	return r.liftValueToPredicate(v)
}

// walkNotValueAST is the NOT arm of walkExpressionInner.
func (r *Resolver) walkNotValueAST(c *ast.UnaryExpr, pos walkPos) (values.Value, error) {
	r.hit(famLogic, pos)
	// NOT EXISTS in a projection is the negation of the projected ExistsValue,
	// found structurally so that no other operand is walked twice.
	if pos.isProjection() {
		if exists := existsAtomOfAST(c.Operand()); exists != nil {
			child, err := r.walkExistsValueAST(exists, pos)
			if err != nil {
				return nil, err
			}
			return values.NewNotValue(child), nil
		}
	}
	// NOT over a bare boolean value is a NotValue, so a value set reaches
	// through it; the atom is walked once, as the predicate path would walk it.
	if atom := bareValueAtomAST(c.Operand()); atom != nil {
		v, err := r.walkAtomAST(atom)
		if err != nil {
			return nil, err
		}
		lifted, err := r.liftValueToPredicate(v)
		if err != nil {
			return nil, err
		}
		if _, isPredicate := v.(*predicateValue); !isPredicate {
			return values.NewNotValue(v), nil
		}
		return &predicateValue{pred: r.ResolveNot(lifted)}, nil
	}
	child, err := r.walkPredicateOperandAST(c.Operand(), true)
	if err != nil {
		return nil, err
	}
	return &predicateValue{pred: r.ResolveNot(child)}, nil
}

// bareValueAtomAST is bareValueAtom: e when it is an atom that is a bare value,
// and nil for a comparison, a parenthesised or record expression, and every
// expression that is not an atom.
func bareValueAtomAST(e ast.Expr) ast.Expr {
	switch x := e.(type) {
	case *ast.BinaryExpr:
		if isLogicOp(x.Op()) || isComparisonOp(x.Op()) {
			return nil
		}
		return e
	case *ast.UnaryExpr, *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr, *ast.ExistsExpr,
		*ast.ParenExpr, *ast.RecordConstructorExpr, *ast.KeywordExpr:
		return nil
	case nil:
		return nil
	}
	return e
}

// walkLogicalAST is walkLogicalExpression: a left-associative chain is
// flattened on the fly when the left side is already the same kind.
func (r *Resolver) walkLogicalAST(b *ast.BinaryExpr, pos walkPos) (predicates.QueryPredicate, error) {
	r.hit(famLogic, pos)
	left, err := r.walkPredicateOperandAST(b.Left(), true)
	if err != nil {
		return nil, err
	}
	right, err := r.walkPredicateOperandAST(b.Right(), true)
	if err != nil {
		return nil, err
	}
	switch b.Op() {
	case ast.OpAnd:
		return r.ResolveAnd(flattenAnd(left, right)...), nil
	case ast.OpOr:
		return r.ResolveOr(flattenOr(left, right)...), nil
	}
	// a XOR b is (a OR b) AND NOT (a AND b), exact under Kleene 3VL.
	or := r.ResolveOr(flattenOr(left, right)...)
	and := r.ResolveAnd(flattenAnd(left, right)...)
	return r.ResolveAnd(or, r.ResolveNot(and)), nil
}

// walkBinaryComparisonAST is walkBinaryComparison.
func (r *Resolver) walkBinaryComparisonAST(b *ast.BinaryExpr, pos walkPos) (predicates.QueryPredicate, error) {
	r.hit(famComparison, pos)
	op := comparisonTypeOfAST(b.Op())
	// The approved nullable-array read extension: a comparison between two array
	// constructors of literals, one holding a NULL, builds them with nullable
	// elements.
	mode := walkMode{pos: posOperand, allowNullArrayElements: nullableArrayLiteralComparisonAST(op, b)}
	left, err := r.walkFunctionOperandAST(b.Left(), mode)
	if err != nil {
		return nil, err
	}
	right, err := r.walkFunctionOperandAST(b.Right(), mode)
	if err != nil {
		return nil, err
	}
	return r.ResolveComparison(op, left, right)
}

func comparisonTypeOfAST(op ast.BinaryOp) predicates.ComparisonType {
	switch op {
	case ast.OpNeq:
		return predicates.ComparisonNotEquals
	case ast.OpLt:
		return predicates.ComparisonLessThan
	case ast.OpLte:
		return predicates.ComparisonLessThanOrEq
	case ast.OpGt:
		return predicates.ComparisonGreaterThan
	case ast.OpGte:
		return predicates.ComparisonGreaterThanEq
	case ast.OpIsDistinctFrom:
		return predicates.ComparisonIsDistinctFrom
	case ast.OpIsNotDistinctFrom:
		return predicates.ComparisonNotDistinctFrom
	}
	return predicates.ComparisonEquals
}
