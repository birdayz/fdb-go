package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
)

// Walker is the planner's AST walk. It arms the Resolver with what the walk
// reads (the statement's bindings and tokens, and a planner for its subqueries)
// and reports the walk to the observer. site is the planner's own handle on the
// clause, which the observer pairs with its AST.
type Walker interface {
	// Predicate walks e as a predicate: a JOIN ON, HAVING or QUALIFY condition.
	Predicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error)
	// WherePredicate walks e as the predicate of a WHERE clause, which may not hold
	// a windowed value.
	WherePredicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error)
	// Projection walks e as a value in the select list's position: a GROUP BY key.
	Projection(r *expr.Resolver, site any, e ast.Expr) (values.Value, error)
	// Expression walks e as a value: an aggregate's argument.
	Expression(r *expr.Resolver, site any, e ast.Expr) (values.Value, error)
}

// Walk is the walk of a clause, which the path that is handed it makes, or does
// not.
type Walk func() (predicates.QueryPredicate, error)

// OnPaths is what the planner does with a JOIN ON condition of each shape. A path
// is handed the walk of the condition and returns the outcome, the error it
// ends in included: lower does not map errors.
type OnPaths struct {
	// Plain is a condition with no subquery.
	Plain func(walk Walk) (predicates.QueryPredicate, error)
	// Exists is a condition that holds an EXISTS at its own level. It wins over
	// Subquery: the planner plans the EXISTS and rejects a subquery beside it by
	// the walk.
	Exists func(walk Walk) (predicates.QueryPredicate, error)
	// Subquery is a condition with a scalar subquery or an IN over a query, and
	// no EXISTS.
	Subquery func(walk Walk) (predicates.QueryPredicate, error)
}

// JoinOn is the walk of the ON condition on, a predicate, by the path of its
// shape.
func JoinOn(w Walker, r *expr.Resolver, site any, on ast.Expr, p OnPaths) (predicates.QueryPredicate, error) {
	walk := func() (predicates.QueryPredicate, error) { return w.Predicate(r, site, on) }
	switch {
	case expr.ContainsExistsAtomAST(on):
		return p.Exists(walk)
	case expr.ContainsSubqueryAtomAST(on):
		return p.Subquery(walk)
	}
	return p.Plain(walk)
}
