package rowdiff

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr differential harness: every expression the row-diff
// oracles plan is walked by the AST walker too, and the two walkers must agree.
func TestMain(m *testing.M) {
	os.Exit(exprshadow.Lane{Name: "exprshadow_rowdiff", MinCalls: 20000}.Run(m.Run))
}
