package planner

import (
	"fdb.dev/internal/relational/ast"
)

// walkScalarSubqueriesAST is walkScalarSubqueries: it calls cb for every scalar
// subquery reachable through the shapes the legacy walk understands, in the
// order it reaches them. Like the legacy walk it looks inside logical and
// arithmetic operators, NOT, parentheses and record and array constructors,
// the operand a predicate tests, and scalar and user-defined function
// arguments (unnamed ones before named ones); it does not look inside IN lists,
// BETWEEN bounds, CASE, CAST, subscripts, aggregates or any other function.
func walkScalarSubqueriesAST(e ast.Expr, cb func(ast.QueryExpr)) {
	switch x := e.(type) {
	case *ast.SubqueryExpr:
		cb(x.Query())
	case *ast.BinaryExpr:
		walkScalarSubqueriesAST(x.Left(), cb)
		walkScalarSubqueriesAST(x.Right(), cb)
	case *ast.UnaryExpr:
		walkScalarSubqueriesAST(x.Operand(), cb)
	case *ast.ParenExpr:
		walkScalarSubqueriesAST(x.Inner(), cb)
	case *ast.BetweenExpr, *ast.InExpr, *ast.LikeExpr, *ast.IsExpr:
		walkScalarSubqueriesAST(astAtomOf(e), cb)
	case *ast.RecordConstructorExpr:
		for _, f := range x.Fields() {
			walkScalarSubqueriesAST(f.Expr(), cb)
		}
	case *ast.ArrayConstructorExpr:
		for _, el := range x.Elements() {
			walkScalarSubqueriesAST(el, cb)
		}
	case *ast.FuncCallExpr:
		walkScalarSubqueryArgsAST(x, cb)
	}
}

func walkScalarSubqueryArgsAST(f *ast.FuncCallExpr, cb func(ast.QueryExpr)) {
	switch f.Kind() {
	case ast.FuncBuiltin:
		for _, a := range f.Args() {
			walkScalarSubqueriesAST(a.Value(), cb)
		}
	case ast.FuncUserDefined:
		args := f.Args()
		for _, named := range []bool{false, true} {
			for _, a := range args {
				if _, isNamed := a.Name(); isNamed == named {
					walkScalarSubqueriesAST(a.Value(), cb)
				}
			}
		}
	}
}

// walkColumnRefsAST calls visit for each column reference of the subtree that
// the legacy fullColumnName atom walks reach, in source order. descend decides
// whether to enter a node's children (nil descends everywhere). The column of
// an "x IN col" is not an atom in the grammar and is not reported.
func walkColumnRefsAST(e ast.Expr, descend func(ast.Node) bool, visit func(*ast.ColumnRefExpr)) {
	inColumns := map[*ast.ColumnRefExpr]bool{}
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.InExpr:
			if c := x.Column(); c != nil {
				inColumns[c] = true
			}
		case *ast.ColumnRefExpr:
			if !inColumns[x] {
				visit(x)
			}
			return false
		}
		return descend == nil || descend(n)
	})
}

// exprReferencesColumnAST is exprReferencesColumn.
func exprReferencesColumnAST(e ast.Expr) bool {
	found := false
	walkColumnRefsAST(e, func(ast.Node) bool { return !found }, func(*ast.ColumnRefExpr) { found = true })
	return found
}

// isAggregateCall reports whether n is an aggregate call.
func isAggregateCall(n ast.Node) bool {
	f, ok := n.(*ast.FuncCallExpr)
	return ok && f.Kind() == ast.FuncAggregate
}

// harvestLocalColumnRefsAST is harvestLocalColumnRefs (harvestColumnRefsImpl):
// the distinct names of the columns referenced outside aggregate calls, less
// the references isOuter claims.
func harvestLocalColumnRefsAST(e ast.Expr, isOuter func(ast.QualifiedName) bool) []string {
	var names []string
	seen := map[string]bool{}
	walkColumnRefsAST(e, func(n ast.Node) bool { return !isAggregateCall(n) }, func(c *ast.ColumnRefExpr) {
		if isOuter != nil && isOuter(c.Name()) {
			return
		}
		if name := astFullIDName(c.Name()); !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	})
	return names
}

// harvestLocalBareColumnRefsOutsideSubqueriesAST is
// harvestLocalBareColumnRefsOutsideSubqueries: the distinct last segments of
// the columns referenced outside aggregate calls and nested queries, less the
// references isOuter claims.
func harvestLocalBareColumnRefsOutsideSubqueriesAST(e ast.Expr, isOuter func(ast.QualifiedName) bool) []string {
	var bares []string
	seen := map[string]bool{}
	descend := func(n ast.Node) bool {
		_, isQuery := n.(ast.QueryExpr)
		return !isQuery && !isAggregateCall(n)
	}
	walkColumnRefsAST(e, descend, func(c *ast.ColumnRefExpr) {
		if isOuter != nil && isOuter(c.Name()) {
			return
		}
		if bare := c.Name().Last().Normalized(); !seen[bare] {
			seen[bare] = true
			bares = append(bares, bare)
		}
	})
	return bares
}

// harvestAggregatesAST is harvestAggregates: one column per distinct aggregate
// output name found in e's own query scope, in source order. It does not enter
// a nested query or an aggregate's arguments.
func (s astSource) harvestAggregatesAST(e ast.Expr) []astAggCol {
	var out []astAggCol
	seen := map[string]struct{}{}
	ast.Inspect(e, func(n ast.Node) bool {
		if _, isQuery := n.(ast.QueryExpr); isQuery {
			return false
		}
		f, ok := n.(*ast.FuncCallExpr)
		if !ok || f.Kind() != ast.FuncAggregate {
			return true
		}
		if col, ok := s.aggColFromCallAST(f); ok {
			if _, dup := seen[col.outName]; !dup {
				seen[col.outName] = struct{}{}
				out = append(out, col)
			}
		}
		return false
	})
	return out
}
