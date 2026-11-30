package expr_test

import (
	"fmt"
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr differential harness into this package's tests: every
// walker call the tests make is paired with the AST (most of these tests parse
// expression fragments, which tally as unpaired-fragment until PR1). The
// pairing floor is checked after the run.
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
	os.Exit(code)
}
