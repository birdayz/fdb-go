package planner

import (
	"slices"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/lower"
)

// blockAggregateCalls is the aggregate calls of b's own scope, in the order of the
// clauses the planner takes them from: the select list, then HAVING, QUALIFY and
// ORDER BY. A nested query's are its own.
func blockAggregateCalls(b *binder.Block) []*ast.FuncCallExpr {
	var calls []*ast.FuncCallExpr
	collect := func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if _, nested := n.(ast.QueryExpr); nested {
				return false
			}
			if f, ok := n.(*ast.FuncCallExpr); ok && f.Kind() == ast.FuncAggregate {
				calls = append(calls, f)
			}
			return true
		})
	}
	for _, it := range b.Query.Items() {
		if se, ok := it.(*ast.SelectExpr); ok {
			collect(se.Expr())
		}
	}
	collect(b.Having)
	collect(b.Qualify)
	for _, ob := range b.Query.OrderBy() {
		collect(ob.Expr())
	}
	return calls
}

// pairAggregate pairs ac, an aggregate column of the planner's list, with the call
// of calls it was taken from: the node of the call context the column recorded, of
// its function and DISTINCT-ness, whose in-call ORDER BY items are the nodes of
// ac's and whose first argument is the node of ac's argument. A column's argument
// that is a GROUP BY alias was rewritten to the key's expression, so then the
// call's argument is a column reference and ac's node is one of the keys' (isKey).
// It returns the node of the argument (nil for a column with none) and of each
// ORDER BY item. A column that pairs with no call, or with a node of another tree,
// is the planner's own defect.
func pairAggregate(s *astState, ac aggSelectCol, calls []*ast.FuncCallExpr, isKey func(ast.Expr) bool) (ast.Expr, []ast.Expr, bool) {
	if ac.aggCall == nil || astStateOf(ac.aggCall) != s {
		return nil, nil, false
	}
	c, ok := s.nodeOf(ac.aggCall).(*ast.FuncCallExpr)
	if !ok || !slices.Contains(calls, c) || c.Name().Normalized() != ac.aggFunc || c.Distinct() != ac.aggDistinct {
		return nil, nil, false
	}
	var arg ast.Expr
	if ac.aggExpr != nil {
		if arg = pairedExpr(s, ac.aggExpr); arg == nil || !argumentPairs(c, arg, isKey) {
			return nil, nil, false
		}
	}
	orderBy := make([]ast.Expr, len(ac.aggOrderBy))
	for i, ob := range ac.aggOrderBy {
		if orderBy[i] = pairedExpr(s, ob); orderBy[i] == nil {
			return nil, nil, false
		}
	}
	if !orderByPairs(c, orderBy) {
		return nil, nil, false
	}
	return arg, orderBy, true
}

// argumentPairs reports whether arg is c's first argument, or the node of a GROUP
// BY key that c's first argument, a column reference, names by its alias.
func argumentPairs(c *ast.FuncCallExpr, arg ast.Expr, isKey func(ast.Expr) bool) bool {
	if len(c.Args()) == 0 {
		return false
	}
	first := c.Args()[0].Value()
	if first == arg {
		return true
	}
	_, named := first.(*ast.ColumnRefExpr)
	return named && isKey(arg)
}

// orderByPairs reports whether orderBy are the nodes of c's in-call ORDER BY items.
func orderByPairs(c *ast.FuncCallExpr, orderBy []ast.Expr) bool {
	items := c.OrderBy()
	if len(items) != len(orderBy) {
		return false
	}
	for i, it := range items {
		if it.Expr() != orderBy[i] {
			return false
		}
	}
	return true
}

// aggColumns is the walker of sq's aggregate columns and each one's expressions,
// the nodes of the AST that the columns' contexts pair with: the argument of an
// aggregate that is not a plain column, and ARRAY_AGG's ORDER BY items. A block
// with no column that has one is not located: the planner resolves the rest by
// name. A column the block cannot be paired with is the planner's own defect, and
// fails the plan.
func (sq *selectQuery) aggColumns() (astWalker, []lower.Column, error) {
	cols := make([]lower.Column, len(sq.aggCols))
	var first antlrgen.IExpressionContext
	for _, ac := range sq.aggCols {
		if ac.aggFunc == "" {
			continue
		}
		if ac.aggExpr != nil {
			first = ac.aggExpr
			break
		}
		if len(ac.aggOrderBy) > 0 {
			first = ac.aggOrderBy[0]
			break
		}
	}
	if first == nil {
		return astWalker{}, cols, nil
	}
	if sq.block == nil {
		return astWalker{}, nil, unpaired(first)
	}
	bb := sq.bound
	if bb == nil {
		var err error
		if bb, err = sq.block.get(); err != nil {
			return astWalker{}, nil, err
		}
	}
	calls := blockAggregateCalls(bb.block)
	var keys []ast.Expr
	keysPaired := false
	isKey := func(e ast.Expr) bool {
		if !keysPaired {
			keys, _ = pairGroupBy(bb.state, sq, bb.block)
			keysPaired = true
		}
		return slices.Contains(keys, e)
	}
	for i, ac := range sq.aggCols {
		if ac.aggFunc == "" || (ac.aggExpr == nil && len(ac.aggOrderBy) == 0) {
			continue
		}
		arg, orderBy, ok := pairAggregate(bb.state, ac, calls, isKey)
		if !ok {
			if ac.aggExpr != nil {
				return astWalker{}, nil, unpaired(ac.aggExpr)
			}
			return astWalker{}, nil, unpaired(ac.aggOrderBy[0])
		}
		if ac.aggExpr != nil {
			cols[i].Operand = lower.Key{Site: ac.aggExpr, Expr: arg}
		}
		for j, ob := range ac.aggOrderBy {
			cols[i].OrderBy = append(cols[i].OrderBy, lower.Key{Site: ob, Expr: orderBy[j]})
		}
	}
	return astWalker{bb.state}, cols, nil
}
