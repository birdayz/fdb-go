package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
)

// The values of a block's select list are walked over the AST expressions of the
// block: each item's context is paired with its node (outputExpr), or, for an
// expression the planner wrote itself and parsed on its own (a column a star over an
// enclosing source contributed), located as the fragment it is. An item is walked in
// the entry its site names (lower.Item), not the entry its position in the parse
// tree would have chosen.

// itemWalker walks each key with the walker of the tree its node is in: the
// block's, or a fragment's own. The site of a key is its legacy context.
type itemWalker map[any]astWalker

var _ lower.Walker = itemWalker(nil)

func (w itemWalker) Predicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	return w[site].Predicate(r, site, e)
}

func (w itemWalker) WherePredicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	return w[site].WherePredicate(r, site, e)
}

func (w itemWalker) Projection(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	return w[site].Projection(r, site, e)
}

func (w itemWalker) Expression(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	return w[site].Expression(r, site, e)
}

// itemKeys is the walker of the select-list expressions ctxs and the key of each, the
// node of the AST its context pairs with; an item with no expression (nil) has no key.
// Only the items are paired, not the clauses of the block: the block is located, and
// a fault in another clause is the build's to report, in its own order. An
// expression that pairs with no node is the planner's own defect, and fails the plan.
func (sq *selectQuery) itemKeys(ctxs []antlrgen.IExpressionContext) (lower.Walker, []lower.Key, error) {
	keys := make([]lower.Key, len(ctxs))
	walker := itemWalker{}
	for i, ctx := range ctxs {
		if ctx == nil {
			continue
		}
		s, e, err := sq.outputItem(ctx)
		if err != nil {
			return nil, nil, err
		}
		walker[ctx] = astWalker{s}
		keys[i] = lower.Key{Site: ctx, Expr: e}
	}
	return walker, keys, nil
}

// projectionItem is the walk of sq.projItems[i], which has an expression: the item
// of a site that binds one slot of the list.
func (sq *selectQuery) projectionItem(r *expr.Resolver, i int) (lower.Item, error) {
	w, keys, err := sq.itemKeys([]antlrgen.IExpressionContext{sq.projItems[i].expr})
	if err != nil {
		return lower.Item{}, err
	}
	return lower.ItemOf(w, r, keys[0]), nil
}

// projectionExprs are the expressions of the first n items of sq's select list, nil
// for an item that has none.
func (sq *selectQuery) projectionExprs(n int) []antlrgen.IExpressionContext {
	ctxs := make([]antlrgen.IExpressionContext, min(n, len(sq.projItems)))
	for i := range ctxs {
		ctxs[i] = sq.projItems[i].expr
	}
	return ctxs
}
