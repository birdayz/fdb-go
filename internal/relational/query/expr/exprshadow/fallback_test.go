package exprshadow

import (
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr"
)

// A planner walk that falls back to the ANTLR walker is tallied apart and fails
// the floors, though its ANTLR walk is an ordinary paired and compared call.
func TestFallbackWalkFailsTheFloors(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	ctx := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	expr.ObserveFallback(expr.WalkKindPredicate, ctx)
	if _, err := r.WalkPredicate(ctx); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if rep.Fallbacks[expr.WalkKindPredicate] != 1 || len(rep.FallbackExamples) != 1 {
		t.Fatalf("fallbacks %v, examples %v", rep.Fallbacks, rep.FallbackExamples)
	}
	if rep.Count(Paired) != 1 || rep.Shadow.TotalMismatches() != 0 {
		t.Fatalf("the ANTLR walk is not an ordinary paired call: paired %d, mismatches %d", rep.Count(Paired), rep.Shadow.TotalMismatches())
	}
	if msg := rep.FloorFailures(); !strings.Contains(msg, "fell back to the ANTLR walker") {
		t.Errorf("the floors do not fail on a fallback walk: %q", msg)
	}
	Reset()
	if rep := Snapshot(); len(rep.Fallbacks) != 0 || rep.FloorFailures() != "" {
		t.Errorf("Reset kept the fallbacks: %v", rep.Fallbacks)
	}
}
