package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
)

// whereCondition is the expression of sq's WHERE, nil when it has none.
func (sq *selectQuery) whereCondition() antlrgen.IExpressionContext {
	if sq.whereExpr == nil {
		return nil
	}
	return sq.whereExpr.Expression()
}

// pairWhere checks that sq's WHERE pairs with the node of b at WHERE.
func pairWhere(s *astState, sq *selectQuery, b *binder.Block) error {
	return pairCondition(s, sq, sq.whereCondition(), b.Where)
}

// pairCondition checks that the condition of a clause pairs with the node at that
// clause: both absent, or both present and the node the context spans.
func pairCondition(s *astState, sq *selectQuery, ctx antlrgen.IExpressionContext, node ast.Expr) error {
	if (ctx == nil) != (node == nil) {
		return unpaired(sq.block.ctx)
	}
	if ctx != nil && pairedExpr(s, ctx) != node {
		return unpaired(ctx)
	}
	return nil
}

// conditionKey is the walker of the condition ctx of one clause of sq and the key
// of its node, which node reads off the block. Only this clause is paired, as
// groupKeys pairs only the keys: the fault check of a failed build walks the WHERE
// before the clauses after it, and a fault in another clause is the build's to
// report, in its own order. A clause with no condition has no key. A block that
// cannot be paired is the planner's own defect, and fails the plan.
func (sq *selectQuery) conditionKey(ctx antlrgen.IExpressionContext, node func(*binder.Block) ast.Expr) (astWalker, lower.Key, error) {
	if ctx == nil {
		return astWalker{}, lower.Key{}, nil
	}
	bb, err := sq.locatedBlock(ctx)
	if err != nil {
		return astWalker{}, lower.Key{}, err
	}
	n := node(bb.block)
	if err := pairCondition(bb.state, sq, ctx, n); err != nil {
		return astWalker{}, lower.Key{}, err
	}
	return astWalker{bb.state}, lower.Key{Site: ctx, Expr: n}, nil
}

// whereKey is the walker of sq's WHERE and its key.
func (sq *selectQuery) whereKey() (astWalker, lower.Key, error) {
	return sq.conditionKey(sq.whereCondition(), func(b *binder.Block) ast.Expr { return b.Where })
}

// qualifyKey is the walker of the QUALIFY of sq that no aggregate precedes, and its
// key. An aggregated block keeps its QUALIFY in its HAVING clauses.
func (sq *selectQuery) qualifyKey() (astWalker, lower.Key, error) {
	return sq.conditionKey(sq.qualifyExpr, func(b *binder.Block) ast.Expr { return b.Qualify })
}

// walkWhere walks sq's WHERE with resolver.
func (sq *selectQuery) walkWhere(resolver *expr.Resolver) (predicates.QueryPredicate, error) {
	walker, key, err := sq.whereKey()
	if err != nil {
		return nil, err
	}
	return lower.Where(walker, resolver, key)
}
