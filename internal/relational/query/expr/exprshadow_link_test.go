package expr_test

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr harness into this package's tests: every walk the
// tests make through Resolver.Observe is checked against the harness's own
// pairing of its context with the AST (the statement, expression or query entry
// point that takes its text). Every family is reached, in every entry kind these
// tests call, at least five times, and every shape of a macro body is walked at
// least once.
func TestMain(m *testing.M) {
	exprshadow.Install()
	os.Exit(exprshadow.Lane{
		Name: "exprshadow_expr", MinCalls: 2500, FamilyHits: 5,
		Macros: exprshadow.MacroFloor{Shapes: expr.MacroShapes()},
	}.Finish(m.Run()))
}
