package expr_test

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr differential harness into this package's tests: every
// walker call the tests make is paired with the AST, through the statement,
// expression or query entry point that takes its text, and walked by the AST
// walker too. Every ported family is reached, in every entry kind these tests
// call, at least five times, and every shape of a macro body is walked at least
// once, and as often by the macro body tests as they have snippets of it.
func TestMain(m *testing.M) {
	exprshadow.Install()
	os.Exit(exprshadow.Lane{
		Name: "exprshadow_expr", MinCalls: 10000, FamilyHits: 5,
		Macros: exprshadow.MacroFloor{Shapes: expr.MacroShapes()},
	}.Finish(m.Run()))
}
