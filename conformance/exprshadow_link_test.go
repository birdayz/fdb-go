//go:build bazelrunfiles

package conformance_test

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr walker harness into the Java conformance suites that
// plan SQL in Go: every expression they plan is walked by the AST walker, and the
// planner must locate each in the AST that the harness's own pairing finds. A
// suite that reaches the walker not at all fails, so a target that stops
// planning SQL is noticed.
func TestMain(m *testing.M) {
	os.Exit(exprshadow.Lane{Name: "exprshadow_conformance", MinCalls: 3000}.Run(m.Run))
}
