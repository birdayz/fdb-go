package explaindiff_test

import (
	"testing"

	"fdb.dev/internal/relational/conformance/explaindiff"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// TestExprShadowPairsWalkerCallsOverYamsqlCorpus plans the whole yamsql corpus
// through the real planner with the expr differential harness installed, and
// requires every walker call to pair with an AST expression: no call may be on
// text the AST rejects, on a fragment no entry point takes, or without an AST
// expression at its span.
//
// It is not parallel: the harness's observer and tallies are process-wide, and
// the parallel tests of this package are paused while a sequential one runs.
func TestExprShadowPairsWalkerCallsOverYamsqlCorpus(t *testing.T) {
	if !exprshadow.Enabled() {
		t.Skip("FDB_EXPR_SHADOW=off: the harness observes nothing")
	}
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

	// The floor is vacuous if the corpus stops reaching the walker, and every
	// call must pair: no fragment, no unsupported syntax, no unlowered statement.
	const minCalls = 7000
	if rep.Total() < minCalls || rep.Count(exprshadow.Paired) != rep.Total() {
		t.Errorf("%d walker calls, %d paired; want at least %d, all paired", rep.Total(), rep.Count(exprshadow.Paired), minCalls)
	}
	for _, o := range []exprshadow.Outcome{exprshadow.NoAST, exprshadow.Fragment, exprshadow.NoSpanMatch, exprshadow.LowerFailed} {
		if n := rep.Count(o); n != 0 {
			t.Errorf("%d calls are %s", n, o)
		}
	}
	for _, k := range []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection} {
		if rep.CountKind(k, exprshadow.Paired) == 0 {
			t.Errorf("no %v call paired over the corpus", k)
		}
	}
}
