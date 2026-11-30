package explaindiff_test

import (
	"testing"

	"fdb.dev/internal/relational/conformance/explaindiff"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// unreachedFamilies are the cells of the family floor this corpus cannot fill:
// none of its walker calls of that entry kind carries the node (no call has a
// subscript at all, none an ARRAY constructor in a WHERE, none a record or an
// aggregate in a projection, and none a window function or a vector distance:
// the legacy walker enters neither anywhere in the corpus, and the only window
// text in it is refused before the walker). None is hidden under a node the AST
// walker skips: the cells that waited for the functions to be ported are
// filled now. Each is dropped (the floor fails when it is stale) once the
// corpus reaches it.
var unreachedFamilies = []exprshadow.FloorExemption{
	{Kind: expr.WalkKindPredicate, Family: "array"},
	{Kind: expr.WalkKindPredicate, Family: "subscript"},
	{Kind: expr.WalkKindExpression, Family: "subscript"},
	{Kind: expr.WalkKindProjection, Family: "subscript"},
	{Kind: expr.WalkKindProjection, Family: "record"},
	{Kind: expr.WalkKindProjection, Family: "aggregate"},
	{Kind: expr.WalkKindPredicate, Family: "window"},
	{Kind: expr.WalkKindExpression, Family: "window"},
	{Kind: expr.WalkKindProjection, Family: "window"},
	{Kind: expr.WalkKindPredicate, Family: "vector-distance"},
	{Kind: expr.WalkKindExpression, Family: "vector-distance"},
	{Kind: expr.WalkKindProjection, Family: "vector-distance"},
}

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

	entries, _, err := explaindiff.Collect(corpusDir)
	if err != nil {
		t.Fatalf("collect corpus: %v", err)
	}
	// A panic in the harness or the AST walker would be recovered by the
	// planner's guard and leave the statement half walked: it surfaces only as
	// a missing walker call, so it is refused here, with the harness installed.
	for _, e := range entries {
		if e.Panicked() {
			t.Errorf("planning with the harness installed PANICKED on %s\n  sql: %s\n  %s", e.Key(), e.SQL, e.Plan)
		}
	}
	rep := exprshadow.Snapshot()
	rep.Dump(t, "exprshadow_yamsql_planner")
	rep.RequireFloors(t)

	// The floor is vacuous if the corpus stops reaching the walker, and every
	// call must pair: no fragment, no unsupported syntax, no unlowered statement.
	// The call count is not a fixed number (observed totals range from 6,988
	// to about 7,250; the cause of the variation is not established), so the
	// minimum sits well below them and only catches a collapse. A recovered
	// panic, which would also lower the count, is refused above.
	const minCalls = 6000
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

	// The AST walker walks every ported family in every entry kind the corpus calls,
	// and the comparison is not vacuous: most calls it could compare, it did.
	if msg := rep.Shadow.FamilyFloorFailuresExcept(1, unreachedFamilies); msg != "" {
		t.Errorf("%s", msg)
	}
	const minMatched = 2000
	sh := rep.Shadow
	matched := sh.Matched[expr.WalkKindPredicate] + sh.Matched[expr.WalkKindExpression] + sh.Matched[expr.WalkKindProjection]
	if matched < minMatched || sh.TotalMismatches() != 0 {
		t.Errorf("%d walker calls matched the AST walker, %d mismatched (%v); want at least %d matched, none mismatched", matched, sh.TotalMismatches(), sh.Mismatches, minMatched)
	}
}

// TestExprShadowBindingReplayOverBoundYamsqlCorpus plans the yamsql corpus as
// production does, with its literals and parameters bound to statement-pool
// references, and requires the token-keyed and the offset-keyed bindings to
// agree at every site the walker and the statements reach: no mismatch, no
// bound token without an entry, no entry without a bound token.
//
// Not parallel, for the reason of the test above.
func TestExprShadowBindingReplayOverBoundYamsqlCorpus(t *testing.T) {
	if !exprshadow.Enabled() {
		t.Skip("FDB_EXPR_SHADOW=off: the harness observes nothing")
	}
	exprshadow.Reset()
	exprshadow.Install()
	t.Cleanup(func() {
		exprshadow.Uninstall()
		exprshadow.Reset()
	})

	if _, _, err := explaindiff.CollectBoundLiterals(corpusDir); err != nil {
		t.Fatalf("collect corpus: %v", err)
	}
	rep := exprshadow.Snapshot()
	rep.Dump(t, "exprshadow_yamsql_bound")
	rep.RequireFloors(t)
	b := rep.Bindings
	t.Logf("%s", b)
	if b.Total() != 0 {
		t.Errorf("%d binding mismatches", b.Total())
	}
	// The floor is vacuous unless the corpus binds: literals as pool
	// references, parameters, and walker calls over both.
	const minPooled, minStatements, minCalls = 1000, 500, 1000
	if b.Pooled < minPooled || b.Statements < minStatements || b.Calls < minCalls || b.Bound <= b.Pooled || b.Entries < minPooled {
		t.Errorf("replay population too small: %d calls, %d bound sites (%d pooled), %d statements, %d entries; want at least %d pooled, %d statements, %d calls",
			b.Calls, b.Bound, b.Pooled, b.Statements, b.Entries, minPooled, minStatements, minCalls)
	}
}
