package exprshadow

import (
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr"
)

func laneReport(compared map[expr.WalkKind]int, hits map[HitCell]int, total int) Report {
	return Report{
		Cells:  []Cell{{Kind: expr.WalkKindPredicate, Outcome: Paired, ASTKind: "BinaryExpr", N: total}},
		Shadow: ShadowReport{Compared: compared, Hits: hits},
	}
}

// Each population floor of a lane fails on its own, and a lane with none set
// fails nothing.
func TestLanePopulationFloors(t *testing.T) {
	t.Parallel()
	pred := expr.WalkKindPredicate
	rep := laneReport(map[expr.WalkKind]int{pred: 10}, map[HitCell]int{{pred, "literal", "predicate"}: 10, {pred, "column", "predicate"}: 3}, 10)
	for _, tc := range []struct {
		name string
		lane Lane
		want string // a substring of the failure, or empty for none
	}{
		{"no floors", Lane{Name: "x"}, ""},
		{"calls reached", Lane{Name: "x", MinCalls: 10}, ""},
		{"calls collapsed", Lane{Name: "x", MinCalls: 11}, "10 walker calls, want at least 11"},
		{"named families reached", Lane{Name: "x", FamilyHits: 3, Families: map[expr.WalkKind][]string{pred: {"literal", "column"}}}, ""},
		{"named family short", Lane{Name: "x", FamilyHits: 4, Families: map[expr.WalkKind][]string{pred: {"literal", "column"}}}, `family "column" reached 3 times`},
		{"named family unknown", Lane{Name: "x", FamilyHits: 1, Families: map[expr.WalkKind][]string{pred: {"no-such-family"}}}, `"no-such-family" reached 0`},
		{"named kind not called", Lane{Name: "x", FamilyHits: 1, Families: map[expr.WalkKind][]string{expr.WalkKindProjection: {"literal"}}}, "WalkExpressionForProjection: family"},
		{"every family, exempt cells excused", Lane{Name: "x", FamilyHits: 1, Exempt: allCellsBut(pred, "literal", "column")}, ""},
		{"every family, one not excused", Lane{Name: "x", FamilyHits: 1, Exempt: allCellsBut(pred, "literal")}, `family "column"`},
		{"stale exemption", Lane{Name: "x", FamilyHits: 1, Exempt: append(allCellsBut(pred, "literal", "column"), FloorExemption{pred, "literal"})}, "exemption is stale"},
		{"macro floor", Lane{Name: "x", Macros: MacroFloor{MinCalls: 1}}, "WalkMacroBody: 0 compared calls, want at least 1"},
	} {
		got := tc.lane.populationFailures(rep)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: failures %q, want %q", tc.name, got, tc.want)
		}
	}
}

func allCellsBut(kind expr.WalkKind, reached ...string) []FloorExemption {
	var out []FloorExemption
	for _, fam := range expr.PortedFamilies() {
		keep := false
		for _, r := range reached {
			keep = keep || r == fam
		}
		if !keep {
			out = append(out, FloorExemption{kind, fam})
		}
	}
	return out
}

// A lane that could not run its corpus has no population to floor, and one that
// did and reached nothing fails.
func TestLaneFinishRanAndFailedExitCodes(t *testing.T) {
	withHarness(t)
	if Filtered() {
		t.Skip("a -test.run subset has no population floor")
	}
	ran := false
	lane := Lane{Name: "lane_test", MinCalls: 1, Ran: func() bool { return ran }}
	if code := lane.Finish(0); code != 0 {
		t.Errorf("a lane that did not run its corpus exited %d", code)
	}
	ran = true
	if code := lane.Finish(0); code != 1 {
		t.Errorf("a lane that ran and made no walker call exited %d, want 1", code)
	}
	if code := (Lane{Name: "lane_test"}).Finish(3); code != 3 {
		t.Errorf("a lane with no floors changed the exit code 3 to %d", code)
	}
	if _, err := newResolver(t).WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = 1")); err != nil {
		t.Fatal(err)
	}
	if code := lane.Finish(0); code != 0 {
		t.Errorf("a lane that reached the walker exited %d", code)
	}
}

// A mismatch fails every lane, whatever floors it sets.
func TestLaneFinishFailsOnAMismatch(t *testing.T) {
	withHarness(t)
	shMu.Lock()
	shMismatch[shadowResult]++
	shMu.Unlock()
	if code := (Lane{Name: "lane_test"}).Finish(0); code != 1 {
		t.Errorf("a lane with a mismatch exited %d, want 1", code)
	}
}

// The knob cannot switch the gate off under CI.
func TestKnobOffPanicsInCI(t *testing.T) {
	t.Setenv(envKnob, "off")
	t.Setenv("CI", "")
	if Enabled() {
		t.Error("the knob off did not disable the harness outside CI")
	}
	t.Setenv("CI", "true")
	defer func() {
		if recover() == nil {
			t.Error("FDB_EXPR_SHADOW=off did not panic in CI")
		}
	}()
	Enabled()
}
