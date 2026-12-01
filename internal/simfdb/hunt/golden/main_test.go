package golden

import (
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// goldenShadowLane is what the golden corpus must reach in the expr walker
// harness: every expression it plans is walked by the AST walker, located as the
// harness's own pairing finds it. The corpus is small and writes no macro, so it
// is floored on the families it does carry, in the entry kinds it calls them.
var goldenShadowLane = exprshadow.Lane{
	Name: "exprshadow_golden", MinCalls: 400, MinBlocks: 65, FamilyHits: 1,
	Families: map[expr.WalkKind][]string{
		expr.WalkKindPredicate:  {"literal", "column", "logic", "comparison", "is-in-between-like", "aggregate", "exists-subquery"},
		expr.WalkKindExpression: {"literal", "column", "paren", "arithmetic-bitwise", "cast", "exists-subquery"},
		expr.WalkKindProjection: {"literal", "column", "paren", "arithmetic-bitwise", "cast", "exists-subquery"},
	},
}

func TestMain(m *testing.M) { os.Exit(goldenShadowLane.Run(m.Run)) }
