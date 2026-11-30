package expr

import "fdb.dev/internal/relational/ast"

// The structural EXISTS guards of walk_subquery.go over an AST. Each follows its
// parse-tree twin node for node, so they agree on every tree. An IN is a
// boundary in every form, not only with a subquery: the parse tree's InList is
// one, and holds the value list too. ast.Inspect prunes only a node's children
// when the callback returns false and still visits its later siblings, so a
// callback that has its answer returns false at once.

// existsAtomOfAST is existsAtomOf: e when it is an EXISTS, or one under any
// number of parentheses, and nil otherwise.
func existsAtomOfAST(e ast.Expr) *ast.ExistsExpr {
	switch c := e.(type) {
	case *ast.ExistsExpr:
		return c
	case *ast.ParenExpr:
		return existsAtomOfAST(c.Inner())
	}
	return nil
}

// isDirectlyFoldableProjectedExistsAST is isDirectlyFoldableProjectedExists.
func isDirectlyFoldableProjectedExistsAST(e ast.Expr) bool {
	switch c := e.(type) {
	case *ast.ExistsExpr:
		return true
	case *ast.UnaryExpr:
		return existsAtomOfAST(c.Operand()) != nil
	case *ast.ParenExpr:
		return existsAtomOfAST(c) != nil
	}
	return false
}

// ContainsExistsAtomAST is ContainsExistsAtom over an AST: whether n contains
// an EXISTS at the current query level, which a scalar subquery and the list or
// subquery of an IN are not part of.
func ContainsExistsAtomAST(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(x ast.Node) bool {
		if found {
			return false
		}
		switch c := x.(type) {
		case *ast.ExistsExpr:
			found = true
			return false
		case *ast.SubqueryExpr:
			return false
		case *ast.InExpr:
			found = c.Expr() != nil && ContainsExistsAtomAST(c.Expr())
			return false
		}
		return true
	})
	return found
}

// ContainsSubqueryAtomAST is ContainsSubqueryAtom over an AST: whether n
// contains a scalar subquery or an IN over a subquery. Neither is descended
// into, and an EXISTS and an IN over a value list are.
func ContainsSubqueryAtomAST(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(x ast.Node) bool {
		if found {
			return false
		}
		switch c := x.(type) {
		case *ast.SubqueryExpr:
			found = true
		case *ast.InExpr:
			found = c.Query() != nil
		}
		return !found
	})
	return found
}

// WhereExistsInScalarPositionAST is WhereExistsInScalarPosition over the
// expression of a WHERE clause: whether an EXISTS is buried in a scalar
// expression rather than reached through AND, OR, NOT and parentheses alone.
func WhereExistsInScalarPositionAST(e ast.Expr) bool {
	if e == nil {
		return false
	}
	if existsAtomOfAST(e) != nil {
		return false
	}
	switch c := e.(type) {
	case *ast.BinaryExpr:
		if isLogicOp(c.Op()) {
			return WhereExistsInScalarPositionAST(c.Left()) || WhereExistsInScalarPositionAST(c.Right())
		}
	case *ast.UnaryExpr:
		return WhereExistsInScalarPositionAST(c.Operand())
	case *ast.ParenExpr:
		return WhereExistsInScalarPositionAST(c.Inner())
	}
	return ContainsExistsAtomAST(e)
}

// AnyWhereExistsInScalarPositionAST is AnyWhereExistsInScalarPosition over an
// AST: whether any WHERE clause under n has an EXISTS in scalar position. A
// scalar subquery and the list or subquery of an IN have their own WHERE
// clauses, which are not n's; the left operand of an IN is. n itself is
// descended into, except that an IN as n is read as its left operand alone.
func AnyWhereExistsInScalarPositionAST(n ast.Node) bool {
	if n == nil {
		return false
	}
	var where ast.Expr
	switch c := n.(type) {
	case *ast.SelectQuery:
		where = c.Where()
	case *ast.UpdateStmt:
		where = c.Where()
	case *ast.DeleteStmt:
		where = c.Where()
	case *ast.InExpr:
		return c.Expr() != nil && AnyWhereExistsInScalarPositionAST(c.Expr())
	}
	if where != nil && WhereExistsInScalarPositionAST(where) {
		return true
	}
	for _, child := range ast.Children(n) {
		if _, nested := child.(*ast.SubqueryExpr); nested {
			continue
		}
		if AnyWhereExistsInScalarPositionAST(child) {
			return true
		}
	}
	return false
}
