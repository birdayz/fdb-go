package golden

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestMain links the expr differential harness: every expression the golden
// corpus plans is walked by the AST walker too, and the two must agree.
func TestMain(m *testing.M) { os.Exit(exprshadow.Run(m, "exprshadow_golden", 0)) }
