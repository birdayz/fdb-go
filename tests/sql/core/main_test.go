package sqltest

import (
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/sqltest/testkit"
)

// The suite reaches every ported family in each entry kind it calls, except the
// cells below (no subscript, window or vector distance, no record in a predicate,
// no array in an expression, no aggregate in a projection). Its CREATE FUNCTION
// macros are walked as macro bodies, in these shapes (it writes no XOR, EXISTS,
// or IN over a column, a parameter or a subquery).
func TestMain(m *testing.M) {
	testkit.MainLane(m, exprshadow.Lane{
		MinCalls: 20000, MinBlocks: 50, FamilyHits: 1,
		Exempt: []exprshadow.FloorExemption{
			{Kind: expr.WalkKindPredicate, Family: "subscript"},
			{Kind: expr.WalkKindPredicate, Family: "record"},
			{Kind: expr.WalkKindExpression, Family: "array"},
			{Kind: expr.WalkKindExpression, Family: "subscript"},
			{Kind: expr.WalkKindExpression, Family: "window"},
			{Kind: expr.WalkKindExpression, Family: "vector-distance"},
			{Kind: expr.WalkKindProjection, Family: "subscript"},
			{Kind: expr.WalkKindProjection, Family: "aggregate"},
			{Kind: expr.WalkKindProjection, Family: "window"},
			{Kind: expr.WalkKindProjection, Family: "vector-distance"},
		},
		Macros: exprshadow.MacroFloor{
			MinCalls: 20,
			Shapes: []string{
				expr.MacroShapePlain, expr.MacroShapeAnd, expr.MacroShapeOr, expr.MacroShapeNot, expr.MacroShapeCompare, expr.MacroShapeIsNull,
				expr.MacroShapeIsBool, expr.MacroShapeInList, expr.MacroShapeLike, expr.MacroShapeBetween, expr.MacroShapeCase, expr.MacroShapeParen,
			},
		},
	})
}
