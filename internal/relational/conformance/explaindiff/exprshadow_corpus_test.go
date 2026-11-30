package explaindiff_test

import (
	"testing"

	"fdb.dev/internal/relational/conformance/explaindiff"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestExprShadowPairsWalkerCallsOverYamsqlCorpus plans the whole yamsql corpus
// through the real planner with the expr differential harness installed, and
// requires every walker call on text that lowers to an AST to pair with an AST
// expression. Fragment and no-AST calls are logged, not bounded.
//
// It is not parallel: the harness's observer and tallies are process-wide, and
// the parallel tests of this package are paused while a sequential one runs.
func TestExprShadowPairsWalkerCallsOverYamsqlCorpus(t *testing.T) {
	exprshadow.Reset()
	exprshadow.Install()
	t.Cleanup(func() {
		exprshadow.Uninstall()
		exprshadow.Reset()
	})

	if _, _, err := explaindiff.Collect(corpusDir); err != nil {
		t.Fatalf("collect corpus: %v", err)
	}
	rep := exprshadow.Snapshot()
	rep.Dump(t, "exprshadow_yamsql_planner")
	rep.RequireFloors(t)

	// The floor is vacuous if the corpus stops reaching the walker.
	if rep.Total() < 5000 || rep.Count(exprshadow.Paired) < 5000 {
		t.Errorf("only %d walker calls, %d paired; the corpus no longer exercises the walker", rep.Total(), rep.Count(exprshadow.Paired))
	}
	for _, k := range []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection} {
		if rep.CountKind(k, exprshadow.Paired) == 0 {
			t.Errorf("no %v call paired over the corpus", k)
		}
	}
}
