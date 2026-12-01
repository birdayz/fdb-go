package rowdiff

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr walker harness: every expression the row-diff oracles
// plan is walked by the AST walker, and the planner must locate each in the AST
// that the harness's own pairing finds.
func TestMain(m *testing.M) {
	os.Exit(exprshadow.Lane{Name: "exprshadow_rowdiff", MinCalls: 20000}.Run(m.Run))
}
