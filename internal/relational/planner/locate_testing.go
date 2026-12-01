package planner

import (
	"testing"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// LocateForTesting is the AST expression the planner's own locator finds for ctx,
// the lookup every walk of the planner makes, or the error it fails the walk with.
// It does not tell the walk observer of a context with no expression. It panics
// outside a test binary.
func LocateForTesting(ctx antlrgen.IExpressionContext) (ast.Expr, error) {
	if !testing.Testing() {
		panic("planner.LocateForTesting called outside a test binary")
	}
	_, e, err := locate(ctx)
	return e, err
}
