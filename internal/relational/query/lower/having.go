package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
)

// Having is the walk of a block's HAVING condition and, after it, of the QUALIFY
// that follows the aggregate (none has no expression), the two conjoined. having is
// the clause the planner reads as HAVING: a block with no HAVING of its own reads
// its QUALIFY there. rejectExists says that having is a HAVING proper: an EXISTS in
// it is no expression of the grouping keys and the aggregates, so once it has
// resolved Having returns the EXISTS-bearing condition instead of a predicate, and
// the QUALIFY is not walked. The first error ends the walk: lower does not map
// errors.
func Having(w Walker, r *expr.Resolver, having, qualify Key, rejectExists bool) (pred predicates.QueryPredicate, exists ast.Expr, err error) {
	pred, err = w.Predicate(r, having.Site, having.Expr)
	if err != nil {
		return nil, nil, err
	}
	if rejectExists && expr.ContainsExistsAtomAST(having.Expr) {
		return nil, having.Expr, nil
	}
	if qualify.Expr == nil {
		return pred, nil, nil
	}
	after, err := w.Predicate(r, qualify.Site, qualify.Expr)
	if err != nil {
		return nil, nil, err
	}
	return predicates.NewAnd(pred, after), nil, nil
}
