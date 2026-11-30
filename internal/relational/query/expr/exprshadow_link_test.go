package expr_test

import (
	"fmt"
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr differential harness into this package's tests: every
// walker call the tests make is paired with the AST, through the statement,
// expression or query entry point that takes its text. The pairing floor is
// checked after the run.
func TestMain(m *testing.M) {
	exprshadow.Install()
	code := m.Run()
	rep := exprshadow.Snapshot()
	fmt.Fprint(os.Stderr, rep.String())
	if err := rep.WriteArtifact("exprshadow_expr"); err != nil {
		fmt.Fprintf(os.Stderr, "exprshadow: write artifact: %v\n", err)
		code = 1
	}
	if msg := rep.FloorFailures(); msg != "" {
		fmt.Fprint(os.Stderr, msg)
		code = 1
	}
	// Every ported family is walked by the AST walker, in every entry kind these
	// tests call, at least minFamilyHits times. A -test.run subset has no floor.
	const minFamilyHits = 5
	if msg := rep.Shadow.FamilyFloorFailures(minFamilyHits); msg != "" && !exprshadow.Filtered() {
		fmt.Fprint(os.Stderr, msg)
		code = 1
	}
	// Every shape of a macro body is walked at least once, and as often by the
	// macro body tests as they have snippets of it.
	if msg := rep.Shadow.MacroShapeFloorFailures(1, expr.MacroShapes()); msg != "" && exprshadow.Enabled() && !exprshadow.Filtered() {
		fmt.Fprint(os.Stderr, msg)
		code = 1
	}
	os.Exit(code)
}
