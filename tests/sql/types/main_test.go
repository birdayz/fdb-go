package sqltest

import (
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/sqltest/testkit"
)

// The suite reaches every ported family in each entry kind it calls, except the cells below: it writes no subscript, window or vector distance, and no aggregate in an expression or a projection.
func TestMain(m *testing.M) {
	testkit.MainLane(m, exprshadow.Lane{
		MinCalls: 3500, FamilyHits: 1,
		Exempt: []exprshadow.FloorExemption{
			{Kind: expr.WalkKindPredicate, Family: "subscript"},
			{Kind: expr.WalkKindExpression, Family: "subscript"},
			{Kind: expr.WalkKindExpression, Family: "aggregate"},
			{Kind: expr.WalkKindExpression, Family: "window"},
			{Kind: expr.WalkKindExpression, Family: "vector-distance"},
			{Kind: expr.WalkKindProjection, Family: "subscript"},
			{Kind: expr.WalkKindProjection, Family: "aggregate"},
			{Kind: expr.WalkKindProjection, Family: "window"},
			{Kind: expr.WalkKindProjection, Family: "vector-distance"},
		},
	})
}
