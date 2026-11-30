package expr

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/relapi"
)

// The statement guards of windowed_aggregate_guard.go over an AST. Each walks
// the tree in source order, which is the order of the parse tree's children,
// so the first error is the same.

func isArrayAggCall(n ast.Node) (*ast.FuncCallExpr, bool) {
	f, ok := n.(*ast.FuncCallExpr)
	return f, ok && f.Kind() == ast.FuncAggregate && f.Name().Name == "ARRAY_AGG"
}

// RejectWindowedAggregateAST is RejectWindowedAggregate over an AST.
func RejectWindowedAggregateAST(node ast.Node) error {
	if err := validateArrayAggCallsAST(node); err != nil {
		return err
	}
	windowed := false
	ast.Inspect(node, func(n ast.Node) bool {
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

// validateArrayAggCallsAST is validateArrayAggCalls over an AST.
func validateArrayAggCallsAST(node ast.Node) error {
	var err error
	ast.Inspect(node, func(n ast.Node) bool {
		f, ok := isArrayAggCall(n)
		if !ok {
			return err == nil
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

// RejectArrayAggOrderByAST is RejectArrayAggOrderBy over an AST.
func RejectArrayAggOrderByAST(node ast.Node) error {
	var err error
	ast.Inspect(node, func(n ast.Node) bool {
		if f, ok := isArrayAggCall(n); ok && len(f.OrderBy()) > 0 {
			err = api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
		}
		return err == nil
	})
	return err
}
