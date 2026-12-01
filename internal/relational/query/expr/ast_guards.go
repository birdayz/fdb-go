package expr

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/relapi"
)

// The statement guards over an AST. Each walks the tree in source order, so the
// first error is the one in source order. ast.Inspect prunes only a node's children
// when the callback returns false and still visits its later siblings, so each
// callback stops at the top once it has a result: a later call must not
// replace the first one's outcome.

func isArrayAggCall(n ast.Node) (*ast.FuncCallExpr, bool) {
	f, ok := n.(*ast.FuncCallExpr)
	return f, ok && f.Kind() == ast.FuncAggregate && f.Name().Name == "ARRAY_AGG"
}

// RejectWindowedAggregateAST is the front-end pre-pass every surface that lowers a
// statement into a logical plan must run. The OVER clause is destroyed by lowering,
// so a surface that forgets the check cannot recover the distinction later: it can
// only produce a silently wrong plan.
func RejectWindowedAggregateAST(node ast.Node) error {
	if err := validateArrayAggCallsAST(node); err != nil {
		return err
	}
	windowed := false
	ast.Inspect(node, func(n ast.Node) bool {
		if windowed {
			return false
		}
		if f, ok := n.(*ast.FuncCallExpr); ok && f.Kind() == ast.FuncAggregate {
			if _, over := f.Over(); over {
				windowed = true
			}
		}
		return !windowed
	})
	if windowed {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"windowed aggregate (aggregate function with an OVER clause) is not supported")
	}
	return nil
}

// validateArrayAggCallsAST applies Java's visitAggregateWindowedFunction checks that precede argument resolution: aggregator, OVER, LIMIT.
func validateArrayAggCallsAST(node ast.Node) error {
	var err error
	ast.Inspect(node, func(n ast.Node) bool {
		if err != nil {
			return false
		}
		f, ok := isArrayAggCall(n)
		if !ok {
			return true
		}
		switch {
		case f.Distinct():
			err = api.NewError(api.ErrCodeUnsupportedQuery, "aggregator DISTINCT is not supported")
		default:
			if _, over := f.Over(); over {
				err = api.NewError(api.ErrCodeUnsupportedQuery, "an OVER clause is not supported for ARRAY_AGG()")
			} else {
				_, _, err = ArrayAggOptionsAST(f)
			}
		}
		return err == nil
	})
	return err
}

// RejectArrayAggOrderByAST runs after the logical build, because Java resolves the arguments before refusing an in-call ORDER BY.
func RejectArrayAggOrderByAST(node ast.Node) error {
	var err error
	ast.Inspect(node, func(n ast.Node) bool {
		if err != nil {
			return false
		}
		if f, ok := isArrayAggCall(n); ok && len(f.OrderBy()) > 0 {
			err = api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
		}
		return err == nil
	})
	return err
}
