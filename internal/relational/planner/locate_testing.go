package planner

import (
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/binder"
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

// BlockForTesting is the block the planner's own locator finds for st, the
// lookup every build of a block with an ON, GROUP BY, aggregate or HAVING makes,
// or the error it fails the build with. It does not tell the walk observer of a
// block with none. It panics outside a test binary.
func BlockForTesting(st *antlrgen.SimpleTableContext) (*binder.Block, error) {
	if !testing.Testing() {
		panic("planner.BlockForTesting called outside a test binary")
	}
	if s := astStateOf(st); s != nil {
		if q := s.selectOf(st); q != nil {
			return binder.Bind(q), nil
		}
	}
	return nil, errNoAST("a block")
}

// HandedOffQueriesForTesting is the AST queries of the planner's AST of the tree
// root is in that the walker hands to the subquery planner: the query of each
// EXISTS and each scalar subquery. It panics outside a test binary.
func HandedOffQueriesForTesting(root antlr.Tree) ([]ast.QueryExpr, error) {
	if !testing.Testing() {
		panic("planner.HandedOffQueriesForTesting called outside a test binary")
	}
	s := astStateOfTree(root)
	if s == nil {
		return nil, errNoAST("a statement")
	}
	node := s.doc.load()
	if node == nil {
		return nil, s.doc.err
	}
	var out []ast.QueryExpr
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ExistsExpr:
			out = append(out, x.Query())
		case *ast.SubqueryExpr:
			out = append(out, x.Query())
		}
		return true
	})
	return out, nil
}

// QueryCtxForTesting is the query context the planner's reverse locator finds in
// the tree root is in for q, an AST query of the planner's AST of that tree (one
// HandedOffQueriesForTesting returns), the lookup every subquery handoff makes,
// or the error it fails the handoff with. It does not tell the walk observer of
// a query with no context. It panics outside a test binary.
func QueryCtxForTesting(root antlr.Tree, q ast.QueryExpr) (antlrgen.IQueryContext, error) {
	if !testing.Testing() {
		panic("planner.QueryCtxForTesting called outside a test binary")
	}
	if s := astStateOfTree(root); s != nil {
		if qc, ok := s.queryCtx(q); ok {
			return qc, nil
		}
	}
	return nil, errNoAST("a subquery")
}
