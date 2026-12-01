package explaindiff_test

import (
	"testing"

	"fdb.dev/internal/relational/conformance/explaindiff"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// unreachedFamilies are the cells of the family floor this corpus cannot fill:
// none of its walks of that entry kind carries the node (no walk has a
// subscript at all, none an ARRAY constructor in a WHERE, none a record or an
// aggregate in a projection, and none a window function or a vector distance;
// the only window text in the corpus is refused before the walker). Each is
// dropped (the floor fails when it is stale) once the corpus reaches it.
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

// TestExprShadowChecksWalksOverYamsqlCorpus plans the whole yamsql corpus
// through the real planner with the expr harness installed, and requires every
// walk to be of the AST expression the harness's own pairing finds for its
// context, and none to panic.
//
// It is not parallel: the harness's observer and tallies are process-wide, and
// the parallel tests of this package are paused while a sequential one runs.
func TestExprShadowChecksWalksOverYamsqlCorpus(t *testing.T) {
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
	// a missing walk, so it is refused here, with the harness installed.
	for _, e := range entries {
		if e.Panicked() {
			t.Errorf("planning with the harness installed PANICKED on %s\n  sql: %s\n  %s", e.Key(), e.SQL, e.Plan)
		}
	}
	rep := exprshadow.Snapshot()
	rep.Dump(t, "exprshadow_yamsql_planner")
	rep.RequireFloors(t)
	// The control of the bound corpus below: this one binds no literal to a
	// statement-pool reference.
	if w := rep.Walks; w.PooledSites != 0 {
		t.Errorf("%d pooled sites in the plain corpus", w.PooledSites)
	}

	// The floor is vacuous if the corpus stops reaching the walker. The walk
	// count is not a fixed number, so the minimum sits well below the observed
	// total and only catches a collapse. A recovered panic, which would also
	// lower the count, is refused above.
	const minWalks = 6000
	if rep.Total() < minWalks {
		t.Errorf("%d walks, want at least %d", rep.Total(), minWalks)
	}
	for _, k := range []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection} {
		if rep.CountKind(k) == 0 {
			t.Errorf("no %v walk over the corpus", k)
		}
	}
	// The walker reaches every family in every entry kind the corpus calls.
	if msg := rep.Walks.FamilyFloorFailuresExcept(1, unreachedFamilies); msg != "" {
		t.Errorf("%s", msg)
	}
}

// TestExprShadowChecksWalksOverBoundYamsqlCorpus plans the yamsql corpus as
// production does, with its literals and parameters bound to statement-pool
// references, under the same checks.
//
// Not parallel, for the reason of the test above.
func TestExprShadowChecksWalksOverBoundYamsqlCorpus(t *testing.T) {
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
	// The floor is vacuous unless the corpus reaches the walker.
	const minWalks = 6000
	if rep.Total() < minWalks {
		t.Errorf("%d walks, want at least %d", rep.Total(), minWalks)
	}
	// And vacuous as a test of binding unless the walks read bound sites: most
	// walks hold a table, and nearly every site in it is a statement-pool
	// reference, which is what this corpus binds that the plain one does not.
	const minBoundWalks, minPooledSites = 3500, 5500
	if w := rep.Walks; w.BoundWalks < minBoundWalks || w.PooledSites < minPooledSites {
		t.Errorf("%d walks held bindings (%d sites, %d pooled), want at least %d walks and %d pooled sites",
			w.BoundWalks, w.BoundSites, w.PooledSites, minBoundWalks, minPooledSites)
	}
}
