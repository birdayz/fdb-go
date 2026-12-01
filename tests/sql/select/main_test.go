package sqltest

import (
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/sqltest/testkit"
)

// The suite reaches every ported family in each entry kind it calls, except the cells below: it binds no parameter in a predicate or expression, writes no record in a predicate, no cast in a predicate or expression, and no user function, window or vector distance.
func TestMain(m *testing.M) {
	testkit.MainLane(m, exprshadow.Lane{
		MinCalls: 6000, MinBlocks: 115, FamilyHits: 1,
		Exempt: []exprshadow.FloorExemption{
			{Kind: expr.WalkKindPredicate, Family: "param"},
			{Kind: expr.WalkKindPredicate, Family: "record"},
			{Kind: expr.WalkKindPredicate, Family: "cast"},
			{Kind: expr.WalkKindPredicate, Family: "user-function"},
			{Kind: expr.WalkKindPredicate, Family: "window"},
			{Kind: expr.WalkKindPredicate, Family: "vector-distance"},
			{Kind: expr.WalkKindExpression, Family: "param"},
			{Kind: expr.WalkKindExpression, Family: "cast"},
			{Kind: expr.WalkKindExpression, Family: "user-function"},
			{Kind: expr.WalkKindExpression, Family: "window"},
			{Kind: expr.WalkKindExpression, Family: "vector-distance"},
			{Kind: expr.WalkKindProjection, Family: "aggregate"},
			{Kind: expr.WalkKindProjection, Family: "user-function"},
			{Kind: expr.WalkKindProjection, Family: "window"},
			{Kind: expr.WalkKindProjection, Family: "vector-distance"},
		},
	})
}
