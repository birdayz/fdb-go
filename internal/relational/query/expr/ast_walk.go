package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
)

// The AST walker is the port of the ANTLR walker (walk*.go) to ast.Expr. It
// runs on the same Resolver and reuses the semantic core (resolve_*.go,
// predicateValue, liftValueToPredicate), and it reproduces the ANTLR walker's
// evaluation order, positions and errors, which the differential harness in
// exprshadow compares call by call. A node kind it does not walk yet fails with
// a *NotPortedError, never with a guess.

// WalkPredicateAST is WalkPredicate over an AST expression that is not the
// expression of a WHERE clause.
func (r *Resolver) WalkPredicateAST(e ast.Expr) (predicates.QueryPredicate, error) {
	return r.walkPredicateAST(e)
}

// WalkWherePredicateAST is WalkPredicate over the expression of a WHERE clause.
// The ANTLR walker knows that position from the parent of the context; an AST
// expression has no parent, so the caller says. A WHERE expression may not hold
// a windowed value.
func (r *Resolver) WalkWherePredicateAST(e ast.Expr) (predicates.QueryPredicate, error) {
	pred, err := r.walkPredicateAST(e)
	if err != nil || e == nil {
		return pred, err
	}
	if err := rejectWindowedValueInWhere(pred); err != nil {
		return nil, err
	}
	return pred, nil
}

// WalkExpressionAST is WalkExpression over an AST expression.
func (r *Resolver) WalkExpressionAST(e ast.Expr) (values.Value, error) {
	return r.walkExpressionInnerAST(e, posPredicate)
}

// WalkExpressionForProjectionAST is WalkExpressionForProjection over an AST
// expression.
func (r *Resolver) WalkExpressionForProjectionAST(e ast.Expr) (values.Value, error) {
	return r.walkExpressionInnerAST(e, posProjection)
}

// astFamily groups the AST expression kinds by the PR that ports them.
type astFamily string

// The families of the AST expression kinds. The families up to famVectorDistance
// are walked; every other family fails with a *NotPortedError that names it.
const (
	famLiteral    astFamily = "literal"
	famParam      astFamily = "param"
	famColumn     astFamily = "column"
	famParen      astFamily = "paren"
	famLogic      astFamily = "logic"
	famComparison astFamily = "comparison"

	famPredicate  astFamily = "is-in-between-like"
	famArithmetic astFamily = "arithmetic-bitwise"
	famArray      astFamily = "array"
	famSubscript  astFamily = "subscript"
	famRecord     astFamily = "record"
	famFunction   astFamily = "function"
	famCast       astFamily = "cast"
	famAggregate  astFamily = "aggregate"

	// User-defined calls (which include named arguments, the SQL-function
	// argument, macros, CARDINALITY and the text search functions, all spelled
	// as a bare-name call), window functions and the vector distance functions
	// each have a family of their own so that the harness tallies them apart.
	famUserFunction   astFamily = "user-function"
	famWindow         astFamily = "window"
	famVectorDistance astFamily = "vector-distance"

	famCase     astFamily = "case"
	famSubquery astFamily = "exists-subquery"
	famKeyword  astFamily = "keyword"
)

// PortedFamilies names the families the AST walker walks.
func PortedFamilies() []string {
	return []string{
		string(famLiteral), string(famParam), string(famColumn), string(famParen), string(famLogic), string(famComparison),
		string(famPredicate), string(famArithmetic), string(famArray), string(famSubscript), string(famRecord),
		string(famFunction), string(famCast), string(famAggregate),
		string(famUserFunction), string(famWindow), string(famVectorDistance),
	}
}

// NotPortedError reports a node kind the AST walker does not walk yet. The
// differential harness tallies it per family as skipped, never as a pass.
type NotPortedError struct {
	// Family is the family of the node kind, Node its Go type.
	Family string
	Node   string
}

func (e *NotPortedError) Error() string {
	return fmt.Sprintf("expr AST walker: %s (%s) is not ported yet", e.Family, e.Node)
}

func notPorted(f astFamily, n ast.Node) error {
	return &NotPortedError{Family: string(f), Node: fmt.Sprintf("%T", n)}
}

// exprFamily is the dispatch table of the AST walker: the family of every AST
// expression kind. A BinaryExpr is classified by its operator.
func exprFamily(e ast.Expr) astFamily {
	switch x := e.(type) {
	case *ast.LiteralExpr:
		return famLiteral
	case *ast.ParamExpr:
		return famParam
	case *ast.ColumnRefExpr:
		return famColumn
	case *ast.ParenExpr:
		return famParen
	case *ast.UnaryExpr:
		return famLogic
	case *ast.BinaryExpr:
		switch {
		case isLogicOp(x.Op()):
			return famLogic
		case isComparisonOp(x.Op()):
			return famComparison
		}
		return famArithmetic
	case *ast.BetweenExpr, *ast.InExpr, *ast.LikeExpr, *ast.IsExpr:
		return famPredicate
	case *ast.ExistsExpr, *ast.SubqueryExpr:
		return famSubquery
	case *ast.CaseExpr:
		return famCase
	case *ast.CastExpr:
		return famCast
	case *ast.FuncCallExpr:
		return funcCallFamily(x)
	case *ast.PositionExpr, *ast.SubstrExpr, *ast.TrimExpr, *ast.ExtractExpr, *ast.ValuesFuncExpr:
		return famFunction
	case *ast.RecordConstructorExpr:
		return famRecord
	case *ast.ArrayConstructorExpr:
		return famArray
	case *ast.SubscriptExpr:
		return famSubscript
	case *ast.KeywordExpr:
		return famKeyword
	}
	return ""
}

// funcCallFamily classifies a call by the grammar alternative it was written as
// and, for a built-in, its name.
func funcCallFamily(f *ast.FuncCallExpr) astFamily {
	switch f.Kind() {
	case ast.FuncAggregate:
		return famAggregate
	case ast.FuncUserDefined:
		return famUserFunction
	case ast.FuncWindow:
		return famWindow
	case ast.FuncBuiltin:
		if _, distance := distanceOperatorForFunc(f.Name().Name); distance {
			return famVectorDistance
		}
	}
	return famFunction
}

func isLogicOp(op ast.BinaryOp) bool {
	return op == ast.OpAnd || op == ast.OpOr || op == ast.OpXor
}

func isComparisonOp(op ast.BinaryOp) bool {
	switch op {
	case ast.OpEq, ast.OpNeq, ast.OpLt, ast.OpLte, ast.OpGt, ast.OpGte,
		ast.OpIsDistinctFrom, ast.OpIsNotDistinctFrom:
		return true
	}
	return false
}

// unsupportedShape is the error for a node that has no place at that point of
// the grammar; the ANTLR walker names the context type, here the AST type.
func unsupportedShape(n ast.Node) error {
	return &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", n)}
}

func (r *Resolver) walkExpressionInnerAST(e ast.Expr, pos walkPos) (values.Value, error) {
	if e == nil {
		return nil, fmt.Errorf("expr.WalkExpression: nil context")
	}
	// An EXISTS below a projection is rejected before anything else is walked
	// (walkExpressionInner); the AST walker does not walk EXISTS yet, and walking
	// the operands first could report another error in its place.
	if pos.isProjection() && containsExistsAST(e) {
		return nil, notPorted(famSubquery, e)
	}
	if b, ok := e.(*ast.BinaryExpr); ok && isLogicOp(b.Op()) {
		pred, err := r.walkLogicalAST(b, pos)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	}
	switch c := e.(type) {
	case *ast.UnaryExpr:
		return r.walkNotValueAST(c, pos)
	case *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr:
		pred, err := r.walkGrammarPredicateAST(c, pos)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	case *ast.ExistsExpr:
		return nil, notPorted(famSubquery, e)
	}
	// The caller's position is propagated, not reset, so that (x) resolves as x.
	return r.walkAtomInnerAST(e, walkMode{pos: pos})
}

// containsExistsAST is ContainsExistsAtom: an EXISTS at this query level, not
// inside a scalar or IN subquery.
func containsExistsAST(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ExistsExpr:
			found = true
		case *ast.SubqueryExpr:
			return false
		case *ast.InExpr:
			if x.Query() != nil {
				found = found || (x.Expr() != nil && containsExistsAST(x.Expr()))
				return false
			}
		}
		return !found
	})
	return found
}

// walkAtomAST is walkAtom: an atom in a boolean context, where a comparison is
// a predicate and not a value.
func (r *Resolver) walkAtomAST(atom ast.Expr) (values.Value, error) {
	return r.walkFunctionOperandAST(atom, walkMode{pos: posPredicate})
}

// walkFunctionOperandAST is walkFunctionOperand.
func (r *Resolver) walkFunctionOperandAST(atom ast.Expr, mode walkMode) (values.Value, error) {
	v, err := r.walkAtomInnerAST(atom, mode)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v), nil
}

// walkAtomInnerAST is walkAtomInner: it dispatches an atom's kind in the
// caller's mode.
func (r *Resolver) walkAtomInnerAST(atom ast.Expr, mode walkMode) (values.Value, error) {
	pos := mode.pos
	if atom == nil {
		return nil, fmt.Errorf("expr.walkAtom: nil atom")
	}
	if b, ok := atom.(*ast.BinaryExpr); ok && isComparisonOp(b.Op()) && pos.allowsComparisons() {
		pred, err := r.walkBinaryComparisonAST(b, pos)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	}
	switch a := atom.(type) {
	case *ast.ColumnRefExpr:
		r.hit(famColumn, pos)
		return r.walkColumnRefAST(a)
	case *ast.LiteralExpr:
		r.hit(famLiteral, pos)
		return r.walkLiteralAST(a)
	case *ast.ParenExpr:
		return r.walkParenValueAST(a, pos)
	case *ast.ParamExpr:
		r.hit(famParam, pos)
		return r.walkParamAST(a)
	case *ast.BinaryExpr:
		if isLogicOp(a.Op()) || isComparisonOp(a.Op()) {
			// A comparison where the position takes none, or a logical operator
			// below the atom level: no atom of the ANTLR grammar.
			return nil, unsupportedShape(a)
		}
		return r.walkBinaryAtomAST(a, pos)
	case *ast.CastExpr, *ast.FuncCallExpr, *ast.PositionExpr, *ast.SubstrExpr, *ast.TrimExpr, *ast.ExtractExpr, *ast.ValuesFuncExpr:
		return r.walkFunctionCallAST(a, pos)
	case *ast.ArrayConstructorExpr:
		return r.walkArrayConstructorAST(a, mode)
	case *ast.SubscriptExpr:
		return r.walkSubscriptAST(a, pos)
	case *ast.RecordConstructorExpr:
		return r.walkRecordConstructorAST(a, pos)
	case *ast.UnaryExpr, *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr, *ast.ExistsExpr, *ast.KeywordExpr:
		return nil, unsupportedShape(a)
	}
	if fam := exprFamily(atom); fam != "" {
		return nil, notPorted(fam, atom)
	}
	return nil, unsupportedShape(atom)
}
