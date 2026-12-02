package planner

import (
	"slices"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// The grouping check reads a block's HAVING, QUALIFY, GROUP BY keys, ORDER BY
// items and select list as AST expressions. Each is the node the planner's list
// pairs with the context it holds (ast_block.go): a context that is not a node of
// the block's own clauses, or that the AST has no node for, is the planner's own
// defect and fails the plan.

// havingNodes is the node of sq's HAVING and of the QUALIFY that is resolved over
// the grouping's output: an aggregated block with no HAVING keeps its QUALIFY as its
// havingExpr, so then both are the one node. The check runs before the build binds
// the block, so only these two clauses are paired, as groupKeys pairs only the keys:
// a fault in another clause is the build's to report, in its own order.
func (sq *selectQuery) havingNodes() (having, qualify ast.Expr, err error) {
	bb, err := sq.locatedBlock(sq.havingExpr)
	if err != nil {
		return nil, nil, err
	}
	if err := pairHaving(bb.state, sq, bb.block); err != nil {
		return nil, nil, err
	}
	b := bb.block
	switch {
	case sq.havingIsQualify:
		return b.Qualify, b.Qualify, nil
	case sq.qualifyAfterAggregate != nil:
		return b.Having, b.Qualify, nil
	}
	return b.Having, nil, nil
}

// qualifyOverGrouping is the node of the QUALIFY resolved over the grouping's
// output, nil when there is none: that of an aggregated block (havingNodes), or the
// plain QUALIFY of a block with no GROUP BY whose aggregates all belong to its HAVING
// or ORDER BY, which is one group (isUngroupedAggregate) and is judged as its GROUP BY
// twin's is. Only that clause is paired.
func (sq *selectQuery) qualifyOverGrouping() (ast.Expr, error) {
	if sq.qualifyAfterAggregate != nil || sq.havingIsQualify {
		_, qualify, err := sq.havingNodes()
		return qualify, err
	}
	if sq.qualifyExpr == nil || !sq.isUngroupedAggregate() {
		return nil, nil
	}
	_, key, err := sq.qualifyKey()
	return key.Expr, err
}

// orderByExpr is the node of the ORDER BY item ob, which is one of the items of
// the block's query.
func (sq *selectQuery) orderByExpr(ob orderByClause) (ast.Expr, error) {
	_, e, err := sq.orderByItem(ob)
	return e, err
}

// orderByItem is orderByExpr and the state of the tree its node is in.
func (sq *selectQuery) orderByItem(ob orderByClause) (*astState, ast.Expr, error) {
	bb, err := sq.locatedBlock(ob.rawExpr)
	if err != nil {
		return nil, nil, err
	}
	node := pairedExpr(bb.state, ob.rawExpr)
	if node == nil || !slices.ContainsFunc(bb.block.Query.OrderBy(), func(it ast.OrderByItem) bool { return it.Expr() == node }) {
		return nil, nil, unpaired(ob.rawExpr)
	}
	return bb.state, node, nil
}

// outputExpr is the node of the expression ctx of an aggregate column that is
// none of the block's aggregates: the select item or GROUP BY key it was taken
// from. One the planner built from text of its own (a fragment, parsed on its
// own) is located as a fragment.
func (sq *selectQuery) outputExpr(ctx antlrgen.IExpressionContext) (ast.Expr, error) {
	_, e, err := sq.outputItem(ctx)
	return e, err
}

// outputItem is outputExpr and the state of the tree its node is in: the block's,
// or a fragment's own.
func (sq *selectQuery) outputItem(ctx antlrgen.IExpressionContext) (*astState, ast.Expr, error) {
	bb, err := sq.locatedBlock(ctx)
	if err != nil {
		return nil, nil, err
	}
	if astStateOf(ctx) != bb.state {
		s, e, err := locate(ctx)
		if err != nil {
			return nil, nil, unpaired(ctx)
		}
		return s, e, nil
	}
	node := pairedExpr(bb.state, ctx)
	if node == nil || !slices.Contains(blockExprRoots(bb.block.Query), node) {
		return nil, nil, unpaired(ctx)
	}
	return bb.state, node, nil
}

// blockExprRoots are the expressions of q's select list, GROUP BY and ORDER BY.
func blockExprRoots(q *ast.SelectQuery) []ast.Expr {
	var roots []ast.Expr
	for _, it := range q.Items() {
		if se, ok := it.(*ast.SelectExpr); ok {
			roots = append(roots, se.Expr())
		}
	}
	for _, g := range q.GroupBy() {
		roots = append(roots, g.Expr())
	}
	for _, o := range q.OrderBy() {
		roots = append(roots, o.Expr())
	}
	return roots
}

// locatedBlock is sq's block, located but not paired. A selectQuery with no block
// is the planner's own defect.
func (sq *selectQuery) locatedBlock(site any) (*boundBlock, error) {
	if sq.block == nil {
		return nil, unpaired(site)
	}
	if sq.bound != nil {
		return sq.bound, nil
	}
	return sq.block.get()
}

// outerColumnNameFilter is outerColumnSegsFilter over the name of a column
// reference of the AST.
func outerColumnNameFilter(sq *selectQuery, resolver *expr.Resolver) func(ast.QualifiedName) bool {
	isOuter := outerColumnSegsFilter(sq, resolver)
	if isOuter == nil {
		return nil
	}
	return func(n ast.QualifiedName) bool { return isOuter(n.NormalizedParts()) }
}
