package exprshadow

import (
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/planner"
	"fdb.dev/internal/relational/query/expr"
)

func simpleTables(n antlr.Tree) []*antlrgen.SimpleTableContext {
	var out []*antlrgen.SimpleTableContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if st, ok := n.(*antlrgen.SimpleTableContext); ok {
			out = append(out, st)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(n)
	return out
}

// The planner's block is the one the bridge finds for the same simple table, in
// a statement and in a fragment, and with a non-ASCII text before it.
func TestObserveBlockPairsWithTheBridge(t *testing.T) {
	withHarness(t)
	n := 0
	for _, sql := range []string{
		"SELECT a, COUNT(*) FROM t JOIN u ON t.id = u.id GROUP BY a",
		"SELECT 'héllo😀' FROM t WHERE x IN (SELECT y FROM u GROUP BY y)",
		"WITH c AS (SELECT a FROM t GROUP BY a) SELECT a FROM c",
	} {
		for _, st := range simpleTables(parseRoot(t, sql)) {
			b, err := planner.BlockForTesting(st)
			if err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
			expr.ReportBlock(st, b.Query)
			n++
		}
	}
	view, err := parser.ParseView("SELECT a FROM t GROUP BY a")
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range simpleTables(view) {
		b, err := planner.BlockForTesting(st)
		if err != nil {
			t.Fatal(err)
		}
		expr.ReportBlock(st, b.Query)
		n++
	}
	rep := Snapshot()
	if n != 6 || rep.Walks.Blocks != n {
		t.Errorf("%d blocks reported, the harness tallied %d, want 6", n, rep.Walks.Blocks)
	}
	if !strings.Contains(rep.String(), "SELECT blocks located: 6") {
		t.Errorf("the report does not state the blocks:\n%s", rep)
	}
	rep.RequireFloors(t)
}

// A block that is not the bridge's for its simple table, a block of a text the
// bridge has no AST for, and a site that is no simple table all fail the floor.
func TestObserveBlockFailsTheFloorOnALocatorThatDisagrees(t *testing.T) {
	withHarness(t)
	sts := simpleTables(parseRoot(t, "SELECT a FROM t GROUP BY a"))
	other := simpleTables(parseRoot(t, "SELECT b, c FROM u GROUP BY b, c"))
	wrong, err := planner.BlockForTesting(other[0])
	if err != nil {
		t.Fatal(err)
	}
	expr.ReportBlock(sts[0], wrong.Query)
	// The legacy fragment parser ignores input after the query; the AST entry
	// points refuse it, so the text has no AST to pair with.
	frag, err := parser.ParseView("SELECT a FROM t GROUP BY a )")
	if err != nil {
		t.Fatal(err)
	}
	expr.ReportBlock(simpleTables(frag)[0], wrong.Query)
	expr.ReportBlock("not a simple table", wrong.Query)
	rep := Snapshot()
	if got := rep.Walks.Mismatches[walkBlock]; got != 3 {
		t.Fatalf("%d block mismatches, want 3\n%s", got, rep)
	}
	if floor := rep.FloorFailures(); !strings.Contains(floor, walkBlock) {
		t.Errorf("the floor accepted a wrong block:\n%s", floor)
	}
}

// A block the planner cannot locate is reported as an unlocated context, which
// is a floor of every lane unless a test declared it.
func TestUnlocatedBlockFailsTheFloorsUnlessDeclared(t *testing.T) {
	withHarness(t)
	st := simpleTables(parseRoot(t, "SELECT a FROM t GROUP BY a"))[0]
	expr.ReportUnlocated(expr.WalkKindBlock, st)
	if got := Snapshot().Walks.Mismatches[walkUnlocated]; got != 1 {
		t.Fatalf("%d unlocated reports, want 1", got)
	}
	Reset()
	ExpectUnlocated(st)
	expr.ReportUnlocated(expr.WalkKindBlock, st)
	if msg := Snapshot().FloorFailures(); msg != "" || UnlocatedSeen(st) != 1 {
		t.Errorf("a declared block fails the floors (%q) or was not tallied (%d)", msg, UnlocatedSeen(st))
	}
}

func TestLaneMinBlocksFloor(t *testing.T) {
	t.Parallel()
	rep := Report{Walks: WalkReport{Blocks: 7}}
	for _, tc := range []struct {
		min  int
		want string
	}{{0, ""}, {7, ""}, {8, "7 SELECT blocks located, want at least 8"}} {
		got := (Lane{Name: "x", MinBlocks: tc.min}).populationFailures(rep)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("MinBlocks %d: failures %q, want %q", tc.min, got, tc.want)
		}
	}
}
