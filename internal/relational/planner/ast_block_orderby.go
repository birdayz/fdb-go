package planner

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/relapi"
)

// The ORDER BY keys of a block are walked over the nodes the block's AST holds at
// its ORDER BY items, paired with the contexts the planner's list holds
// (orderByItem). Only the keys are paired, not the clauses of the block: the block
// is located, and a fault in another clause is the build's to report, in its own
// order. A key that pairs with no node is the planner's own defect, and fails the
// plan.

// orderByKeys is the walker of the ORDER BY clauses and the key of each, the node
// its expression is; a clause with no expression has no key. A list with no
// expression is not located.
func (sq *selectQuery) orderByKeys(clauses []orderByClause) (astWalker, []lower.Key, error) {
	keys := make([]lower.Key, len(clauses))
	var walker astWalker
	for i, ob := range clauses {
		if ob.rawExpr == nil {
			continue
		}
		s, e, err := sq.orderByItem(ob)
		if err != nil {
			return astWalker{}, nil, err
		}
		walker = astWalker{s}
		keys[i] = lower.Key{Site: ob.rawExpr, Expr: e}
	}
	return walker, keys, nil
}

// orderByKey is the walk of the one ORDER BY clause ob, which has an expression: the
// item of a site that resolves a single key.
func (sq *selectQuery) orderByKey(r *expr.Resolver, ob orderByClause) (lower.Item, error) {
	w, keys, err := sq.orderByKeys([]orderByClause{ob})
	if err != nil {
		return lower.Item{}, err
	}
	return lower.ItemOf(w, r, keys[0]), nil
}

// orderByKeyRefusal is the error of a key that holds a scalar subquery or an EXISTS,
// nil for any other. The sort-key resolver carries no subquery planner, so either
// would resolve to nothing and sort every row as a tie.
func orderByKeyRefusal(key ast.Expr) error {
	hasSubquery := false
	walkScalarSubqueriesAST(key, func(ast.QueryExpr) { hasSubquery = true })
	if hasSubquery {
		return api.NewError(api.ErrCodeUnsupportedSort, "ORDER BY with scalar subquery is not supported")
	}
	// RFC-141 R4: EXISTS in an ORDER BY key is not a directly-handled position.
	if expr.ContainsExistsAtomAST(key) {
		return api.NewError(api.ErrCodeUnsupportedQuery, "EXISTS in an ORDER BY clause is not yet supported")
	}
	return nil
}
