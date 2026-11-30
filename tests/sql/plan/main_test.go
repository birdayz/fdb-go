package sqltest

import (
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/sqltest/testkit"
)

// The suite's macros are plain expressions: its macro body walks are all of
// that shape.
func TestMain(m *testing.M) {
	testkit.MainLane(m, exprshadow.Lane{MinCalls: 40000, Macros: exprshadow.MacroFloor{MinCalls: 40, Shapes: []string{expr.MacroShapePlain}}})
}
