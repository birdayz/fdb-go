package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/query/expr"
)

// Where is the walk of a block's WHERE condition. A WHERE is walked with the entry
// that refuses a windowed value, and a QUALIFY, which has the same place in a block,
// is not (Qualify): an AST expression does not know its clause, so the clause says.
func Where(w Walker, r *expr.Resolver, where Key) (predicates.QueryPredicate, error) {
	return w.WherePredicate(r, where.Site, where.Expr)
}

// WhereWalk is Where as a Walk, for a path that decides whether and when the
// condition is walked.
func WhereWalk(w Walker, r *expr.Resolver, where Key) Walk {
	return func() (predicates.QueryPredicate, error) { return Where(w, r, where) }
}

// WherePaths is what the planner does with a WHERE condition of each shape. A path
// is handed the walk of the condition and returns the outcome, the error it ends in
// included: lower does not map errors.
type WherePaths struct {
	// Plain is a condition with no scalar subquery and no IN over a query. An
	// EXISTS is plain: the planner plans it, or walks it with no planner and takes
	// the failure.
	Plain func(walk Walk) (predicates.QueryPredicate, error)
	// Subquery is a condition with a scalar subquery or an IN over a query.
	Subquery func(walk Walk) (predicates.QueryPredicate, error)
}

// WhereBy is the walk of the WHERE condition where, by the path of its shape.
func WhereBy(w Walker, r *expr.Resolver, where Key, p WherePaths) (predicates.QueryPredicate, error) {
	walk := WhereWalk(w, r, where)
	if expr.ContainsSubqueryAtomAST(where.Expr) {
		return p.Subquery(walk)
	}
	return p.Plain(walk)
}

// Qualify is the walk of a block's QUALIFY condition that no aggregate precedes. It
// is walked as a predicate, not as a WHERE: Java's QUALIFY may hold the windowed
// value that its filter ranks by.
func Qualify(w Walker, r *expr.Resolver, qualify Key) (predicates.QueryPredicate, error) {
	return w.Predicate(r, qualify.Site, qualify.Expr)
}
