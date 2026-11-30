package sqltest

import (
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/sqltest/testkit"
)

// The suite's CREATE FUNCTION macros are walked as macro bodies, in these shapes
// (it writes no XOR, EXISTS, or IN over a column, a parameter or a subquery).
func TestMain(m *testing.M) {
	testkit.MainMacros(m, exprshadow.MacroFloor{
		MinCalls: 20,
		Shapes: []string{
			expr.MacroShapePlain, expr.MacroShapeAnd, expr.MacroShapeOr, expr.MacroShapeNot, expr.MacroShapeCompare, expr.MacroShapeIsNull,
			expr.MacroShapeIsBool, expr.MacroShapeInList, expr.MacroShapeLike, expr.MacroShapeBetween, expr.MacroShapeCase, expr.MacroShapeParen,
		},
	})
}
