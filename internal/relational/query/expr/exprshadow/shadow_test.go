package exprshadow

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// These tests share the process-wide observer and tallies, so none is parallel.

func shadowOf(t *testing.T) ShadowReport {
	t.Helper()
	return Snapshot().Shadow
}

func TestShadowMatchesAPortedWalkAndTalliesItsFamilies(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	r.SetSubqueryPlanner(&legacyPlanner{})
	if _, err := r.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE (id = 1 AND active) OR NOT active OR id IN (1, 2) AND [1, 2][0] + 1 = 3 AND (id, 2) IS NULL AND CAST(id AS BIGINT) = abs(id) AND COUNT(*) = 1 AND cardinality([1]) = 1 AND euclidean_distance(id, id) = 1 AND CASE WHEN active THEN 1 END = 1 AND EXISTS (SELECT 1 FROM users)")); err != nil {
		t.Fatal(err)
	}
	// A windowed value is refused in a WHERE clause only, so it walks in the
	// select item of another statement.
	if _, err := r.WalkPredicate(firstExpr(t, "SELECT ROW_NUMBER() OVER (PARTITION BY id ORDER BY euclidean_distance(id, id)) <= 1 FROM users")); err != nil {
		t.Fatal(err)
	}
	sh := shadowOf(t)
	if sh.Compared[expr.WalkKindPredicate] != 2 || sh.Matched[expr.WalkKindPredicate] != 2 || sh.SkippedTotal() != 0 || sh.TotalMismatches() != 0 {
		t.Fatalf("compared %v matched %v skipped %d mismatches %v:\n%s", sh.Compared, sh.Matched, sh.SkippedTotal(), sh.Mismatches, Snapshot())
	}
	for _, fam := range expr.PortedFamilies() {
		want := 1
		if fam == "param" {
			want = 0
		}
		if got := sh.HitsOf(expr.WalkKindPredicate, fam); (got > 0) != (want > 0) {
			t.Errorf("family %q reached %d times", fam, got)
		}
	}
}

// The replay is told that a walk was of a WHERE clause's expression, as the
// ANTLR walker reads it off the parent of the context: a windowed value is
// refused there and accepted in a select item, on both sides.
func TestShadowTellsTheASTWalkerAWhereClauseFromTheParent(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	const cond = "ROW_NUMBER() OVER (ORDER BY euclidean_distance(id, id)) <= 1"
	_, err := r.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE "+cond))
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeWindowingError {
		t.Fatalf("the ANTLR walk of a WHERE clause gave %v, want the windowing error", err)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 1 || sh.Matched[expr.WalkKindPredicate] != 1 || sh.TotalMismatches() != 0 {
		t.Fatalf("the WHERE walk: compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
	if _, err := r.WalkPredicate(firstExpr(t, "SELECT "+cond+" FROM users")); err != nil {
		t.Fatalf("a select item refused a windowed value: %v", err)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 2 || sh.Matched[expr.WalkKindPredicate] != 2 || sh.TotalMismatches() != 0 {
		t.Fatalf("the select walk: compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
}

// The macro body walk is the one the AST walker has no entry point for yet.
func TestShadowTalliesAnUnportedWalkAsSkippedNeverMatched(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	if _, err := r.WalkMacroBody(firstExpr(t, "SELECT id + 1 FROM users")); err != nil {
		t.Fatal(err)
	}
	sh := shadowOf(t)
	if sh.Compared[expr.WalkKindMacroBody] != 0 || sh.Matched[expr.WalkKindMacroBody] != 0 {
		t.Errorf("an unported walk was counted: compared %v matched %v", sh.Compared, sh.Matched)
	}
	if sh.Skipped[SkipCell{expr.WalkKindMacroBody, "macro-body"}] != 1 || sh.SkippedTotal() != 1 {
		t.Errorf("skipped %v, want one macro-body", sh.Skipped)
	}
	if msg := Snapshot().FloorFailures(); msg != "" {
		t.Errorf("a skipped call failed the floors: %s", msg)
	}
}

// A walk whose ANTLR side reads a binding the AST side cannot see differs, and
// the harness says so: the check bites.
func TestShadowReportsAMismatch(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	// Bind the literal 1 by token only: the AST walk reads no table for it.
	root := parseRoot(t, "SELECT id FROM users WHERE id = 1")
	_, sites := siteTokens(root)
	expr.BindParameter(sites[0], constLong(7))
	t.Cleanup(func() { expr.UnbindParameter(sites[0]) })
	var where antlrgen.IExpressionContext
	for _, c := range exprContexts(root) {
		if _, ok := c.GetParent().(antlrgen.IWhereExprContext); ok {
			where = c
		}
	}
	if _, err := r.WalkPredicate(where); err != nil {
		t.Fatal(err)
	}
	sh := shadowOf(t)
	if sh.TotalMismatches() == 0 || sh.Matched[expr.WalkKindPredicate] != 0 || len(sh.Examples) == 0 {
		t.Fatalf("a mismatch went unreported: %v\n%s", sh.Mismatches, Snapshot())
	}
	if msg := Snapshot().FloorFailures(); !strings.Contains(msg, "mismatches between the ANTLR walker and the AST walker") {
		t.Errorf("the floors do not fail on a mismatch: %q", msg)
	}
}

func TestShadowComparesEveryArm(t *testing.T) {
	st := &shadowState{table: expr.NewBindings(nil, nil, nil), pinned: nil}
	fork := st.table.Fork(nil)
	eq := func() (expr.WalkResult, expr.ReplayResult) {
		l := expr.WalkResult{Value: constInt(1), Replay: &expr.Replay{Ordinal: 2}}
		return l, expr.ReplayResult{WalkResult: expr.WalkResult{Value: constInt(1)}, Ordinal: 2}
	}
	kindsOf := func(found []foundMismatch) []string {
		var out []string
		for _, m := range found {
			out = append(out, m.kind)
		}
		slices.Sort(out)
		return out
	}
	l, g := eq()
	if found := compareWalk(expr.WalkKindExpression, "sql", l, g, st, fork); len(found) != 0 {
		t.Fatalf("equal walks differ: %v", kindsOf(found))
	}
	cases := []struct {
		name   string
		mutate func(*expr.WalkResult, *expr.ReplayResult)
		want   []string
	}{
		{"value", func(_ *expr.WalkResult, g *expr.ReplayResult) { g.Value = constInt(2) }, []string{shadowExplain, shadowResult}},
		// Structural equality and the explain text ignore the width of a literal; only the type check sees it.
		{"type", func(_ *expr.WalkResult, g *expr.ReplayResult) { g.Value = constLong(1) }, []string{shadowType}},
		{"error on one side", func(_ *expr.WalkResult, g *expr.ReplayResult) { g.Err = errors.New("boom") }, []string{shadowError}},
		{"error text", func(l *expr.WalkResult, g *expr.ReplayResult) {
			l.Err, g.Err = errors.New("a"), errors.New("b")
		}, []string{shadowError}},
		{"counter", func(_ *expr.WalkResult, g *expr.ReplayResult) { g.Ordinal = 3 }, []string{shadowOrdinal}},
		{"subquery calls", func(_ *expr.WalkResult, g *expr.ReplayResult) { g.SubqueryMismatch = "one call too many" }, []string{shadowSubqueries}},
	}
	for _, c := range cases {
		l, g := eq()
		c.mutate(&l, &g)
		if got := kindsOf(compareWalk(expr.WalkKindExpression, "sql", l, g, st, fork)); !slices.Equal(got, c.want) {
			t.Errorf("%s: mismatches %v, want %v", c.name, got, c.want)
		}
	}
	// Equal errors compare equal, and the shape of an unsupported expression is
	// not part of the comparison.
	l, g = eq()
	l.Err = &expr.UnsupportedExpressionShapeError{Shape: "antlr"}
	g.Err = &expr.UnsupportedExpressionShapeError{Shape: "ast"}
	if found := compareWalk(expr.WalkKindExpression, "sql", l, g, st, fork); len(found) != 0 {
		t.Errorf("shape compared: %v", kindsOf(found))
	}
	// The pinned sets of the table and of its fork.
	l, g = eq()
	st.table.Bind(expr.Binding{Offset: 0, Value: poolConst("p"), Literal: constInt(1), Position: 4})
	st.table.Pin(4)
	if got := kindsOf(compareWalk(expr.WalkKindExpression, "sql", l, g, st, fork)); !slices.Equal(got, []string{shadowPins}) {
		t.Errorf("pins: %v", got)
	}
}

func poolConst(id string) *values.ConstantObjectValue {
	return values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), id, values.NotNullInt)
}

func TestFamilyFloorNeedsEveryPortedFamilyInEveryComparedKind(t *testing.T) {
	var rep ShadowReport
	if msg := rep.FamilyFloorFailures(5); msg != "" {
		t.Errorf("an empty report fails: %s", msg)
	}
	rep = ShadowReport{
		Compared: map[expr.WalkKind]int{expr.WalkKindPredicate: 3},
		Hits:     map[HitCell]int{},
	}
	for _, fam := range expr.PortedFamilies() {
		rep.Hits[HitCell{expr.WalkKindPredicate, fam, "predicate"}] = 5
	}
	if msg := rep.FamilyFloorFailures(5); msg != "" {
		t.Errorf("every family at the floor failed: %s", msg)
	}
	rep.Hits[HitCell{expr.WalkKindPredicate, "paren", "predicate"}] = 4
	if msg := rep.FamilyFloorFailures(5); !strings.Contains(msg, `family "paren" reached 4 times`) || strings.Count(msg, "\n") != 0 {
		t.Errorf("one family under the floor: %q", msg)
	}
	// An entry kind with no compared call is not required to reach anything.
	rep.Compared = map[expr.WalkKind]int{expr.WalkKindProjection: 0}
	if msg := rep.FamilyFloorFailures(5); msg != "" {
		t.Errorf("an uncalled entry kind fails: %s", msg)
	}
}

func TestFamilyFloorExemptionsExcuseAnEmptyCellAndFailWhenStale(t *testing.T) {
	rep := ShadowReport{Compared: map[expr.WalkKind]int{expr.WalkKindPredicate: 3}, Hits: map[HitCell]int{}}
	for _, fam := range expr.PortedFamilies() {
		rep.Hits[HitCell{expr.WalkKindPredicate, fam, "predicate"}] = 1
	}
	rep.Hits[HitCell{expr.WalkKindPredicate, "array", "predicate"}] = 0
	array := []FloorExemption{{expr.WalkKindPredicate, "array"}}
	if msg := rep.FamilyFloorFailuresExcept(1, nil); !strings.Contains(msg, `family "array" reached 0 times`) {
		t.Errorf("an empty cell passed without an exemption: %q", msg)
	}
	if msg := rep.FamilyFloorFailuresExcept(1, array); msg != "" {
		t.Errorf("an exempt empty cell failed: %q", msg)
	}
	// The exemption names one cell: another empty cell still fails.
	rep.Hits[HitCell{expr.WalkKindPredicate, "record", "predicate"}] = 0
	if msg := rep.FamilyFloorFailuresExcept(1, array); !strings.Contains(msg, `family "record" reached 0 times`) || strings.Contains(msg, "array") {
		t.Errorf("an exemption excused another cell: %q", msg)
	}
	rep.Hits[HitCell{expr.WalkKindPredicate, "record", "predicate"}] = 1
	rep.Hits[HitCell{expr.WalkKindPredicate, "array", "predicate"}] = 1
	if msg := rep.FamilyFloorFailuresExcept(1, array); !strings.Contains(msg, "exemption is stale") {
		t.Errorf("a satisfied exemption did not fail: %q", msg)
	}
}
