package planner

// AST-native equivalents of the planner's ANTLR expression inspectors. Each one
// answers exactly what its ANTLR counterpart answers for the same text, quirks
// included; the differential tests in ast_inspect_*_test.go pin that, over the
// SQL corpora. Nothing here is called by production code yet: the planner
// cutover moves its callers onto these as each clause leaves the ANTLR
// skeleton.

import (
	"strconv"
	"strings"

	"fdb.dev/internal/relational/ast"
	api "fdb.dev/internal/relational/relapi"
)

// astShape classifies an expression the way the ANTLR grammar's expression and
// expressionAtom rules do, which the legacy inspectors branch on.
type astShape uint8

const (
	// shapeColumn is a column reference (fullColumnName atom).
	shapeColumn astShape = iota + 1
	// shapeAggregate is an aggregate call (aggregateFunctionCall atom).
	shapeAggregate
	// shapeFunction is any other function-call atom: scalar, UDF, window,
	// CASE, CAST, POSITION, SUBSTR, TRIM, EXTRACT and VALUES().
	shapeFunction
	// shapeAtom is any other expression atom: constants, parameters, subqueries,
	// constructors, subscripts and arithmetic, bitwise and comparison operators.
	shapeAtom
	// shapePredicate is an atom with a predicate: IN, BETWEEN, LIKE or IS.
	shapePredicate
	// shapeExpression is an expression that is not a predicated expression:
	// NOT, EXISTS and the logical operators.
	shapeExpression
)

// astShapeOf returns the grammar shape of e.
func astShapeOf(e ast.Expr) astShape {
	switch x := e.(type) {
	case *ast.ColumnRefExpr:
		return shapeColumn
	case *ast.FuncCallExpr:
		if x.Kind() == ast.FuncAggregate {
			return shapeAggregate
		}
		return shapeFunction
	case *ast.CaseExpr, *ast.CastExpr, *ast.PositionExpr, *ast.SubstrExpr, *ast.TrimExpr, *ast.ExtractExpr, *ast.ValuesFuncExpr:
		return shapeFunction
	case *ast.BetweenExpr, *ast.InExpr, *ast.LikeExpr, *ast.IsExpr:
		return shapePredicate
	case *ast.UnaryExpr, *ast.ExistsExpr:
		return shapeExpression
	case *ast.BinaryExpr:
		switch x.Op() {
		case ast.OpAnd, ast.OpOr, ast.OpXor:
			return shapeExpression
		}
	}
	return shapeAtom
}

// astAtomOf is the expressionAtom of a predicated expression: e itself for an
// atom, the tested operand for a predicate, and nil for an expression that has
// no atom. It is the read walkScalarSubqueries makes of a PredicatedExpression
// without looking at its predicate.
func astAtomOf(e ast.Expr) ast.Expr {
	switch x := e.(type) {
	case *ast.BetweenExpr:
		return x.Expr()
	case *ast.InExpr:
		return x.Expr()
	case *ast.LikeExpr:
		return x.Expr()
	case *ast.IsExpr:
		return x.Expr()
	}
	if astShapeOf(e) == shapeExpression {
		return nil
	}
	return e
}

// astUnpredicatedAtom is unpredicatedAtom: e when it is an expression atom
// alone, and nil for a predicate (IS, IN, BETWEEN, LIKE) or an expression with
// no atom. A predicate changes the value of the operand it tests.
func astUnpredicatedAtom(e ast.Expr) ast.Expr {
	switch astShapeOf(e) {
	case shapePredicate, shapeExpression:
		return nil
	}
	return e
}

// astFullIDName is functions.FullIdToName: the normalized segments joined by dots.
func astFullIDName(q ast.QualifiedName) string {
	return strings.Join(q.NormalizedParts(), ".")
}

// exprIsBareColumnRefAST is exprIsBareColumnRef: a plain column reference of
// exactly one identifier segment.
func exprIsBareColumnRefAST(e ast.Expr) bool {
	c, ok := e.(*ast.ColumnRefExpr)
	return ok && c.Name().Len() == 1
}

// splitColumnRefAST is splitColumnRef: the segments of a plain column
// reference, with zero values for anything else.
func splitColumnRefAST(e ast.Expr) (bare, qualifier string, qualified bool, segs []string) {
	c, ok := e.(*ast.ColumnRefExpr)
	if !ok {
		return "", "", false, nil
	}
	return splitQualifiedName(c.Name())
}

// splitQualifiedName splits the segments of a column reference the way
// splitColumnRef and extractAwfFields do; an empty name yields zero values.
func splitQualifiedName(n ast.QualifiedName) (bare, qualifier string, qualified bool, segs []string) {
	segs = n.NormalizedParts()
	if len(segs) == 0 {
		return "", "", false, nil
	}
	bare = segs[len(segs)-1]
	if len(segs) > 1 {
		qualifier = strings.Join(segs[:len(segs)-1], ".")
		qualified = true
	}
	return bare, qualifier, qualified, segs
}

// columnNameFromExprAST is columnNameFromExpr: a plain column name, or the
// output name of an aggregate. The errors carry the legacy codes and wording;
// where the legacy message names an ANTLR context type, this one names the AST
// type.
func (s astSource) columnNameFromExprAST(e ast.Expr, context string) (string, error) {
	switch astShapeOf(e) {
	case shapeExpression:
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s must be a column name, got %T", context, e)
	case shapePredicate:
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s contains a predicate, not a plain column", context)
	case shapeColumn:
		return astFullIDName(e.(*ast.ColumnRefExpr).Name()), nil
	case shapeFunction:
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s: unsupported function call %T", context, e)
	case shapeAggregate:
		f, ok := s.extractAwfFieldsAST(e.(*ast.FuncCallExpr))
		if !ok {
			return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s: unsupported aggregate function", context)
		}
		return f.outName, nil
	}
	return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s must be a column name, got expression atom %T", context, e)
}

// selectExprToColumnNameAST is selectExprToColumnName: a SELECT element's plain
// column name and its output alias.
func (s astSource) selectExprToColumnNameAST(item *ast.SelectExpr, block *ast.SelectQuery) (string, string, error) {
	colName, err := s.columnNameFromExprAST(item.Expr(), "SELECT expression")
	if err != nil {
		return "", "", err
	}
	return colName, s.selectOutputAlias(item, block), nil
}

// selectListPositionAST is selectListPosition: the positive integer literal of
// a positional GROUP BY or ORDER BY item. Only the literal alone is a position,
// so "1 IN (2, 3)" is an expression over a constant.
func selectListPositionAST(e ast.Expr) (int64, bool) {
	lit, ok := astUnpredicatedAtom(e).(*ast.LiteralExpr)
	if !ok || (lit.Kind() != ast.LitInt && lit.Kind() != ast.LitFloat) {
		return 0, false
	}
	n, err := strconv.ParseInt(lit.NumText(), 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// hasPositionalOrderByAST is hasPositionalOrderBy.
func hasPositionalOrderByAST(q *ast.SelectQuery) bool {
	for _, o := range q.OrderBy() {
		if _, ok := selectListPositionAST(o.Expr()); ok {
			return true
		}
	}
	return false
}
