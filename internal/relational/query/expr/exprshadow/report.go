package exprshadow

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr"
)

// Cell is one tally: how many calls of an entry kind had an outcome, and for
// paired calls which AST expression kind they paired with.
type Cell struct {
	Kind    expr.WalkKind
	Outcome Outcome
	ASTKind string
	N       int
}

// Report is a snapshot of the tallies.
type Report struct {
	Cells    []Cell
	Examples map[Outcome][]Example
}

// Snapshot returns the tallies so far.
func Snapshot() Report {
	mu.Lock()
	defer mu.Unlock()
	r := Report{Examples: map[Outcome][]Example{}}
	for k, n := range cells {
		r.Cells = append(r.Cells, Cell{Kind: k.kind, Outcome: k.outcome, ASTKind: k.astKind, N: n})
	}
	slices.SortFunc(r.Cells, func(a, b Cell) int {
		if a.Kind != b.Kind {
			return int(a.Kind) - int(b.Kind)
		}
		if a.Outcome != b.Outcome {
			return int(a.Outcome) - int(b.Outcome)
		}
		return strings.Compare(a.ASTKind, b.ASTKind)
	})
	for o, ex := range examples {
		r.Examples[o] = slices.Clone(ex)
	}
	return r
}

// Count returns the number of calls with outcome, summed over every entry kind
// and AST expression kind.
func (r Report) Count(outcome Outcome) int {
	n := 0
	for _, c := range r.Cells {
		if c.Outcome == outcome {
			n += c.N
		}
	}
	return n
}

// CountKind is Count for one entry kind.
func (r Report) CountKind(kind expr.WalkKind, outcome Outcome) int {
	n := 0
	for _, c := range r.Cells {
		if c.Kind == kind && c.Outcome == outcome {
			n += c.N
		}
	}
	return n
}

// Total returns the number of observed calls.
func (r Report) Total() int {
	n := 0
	for _, c := range r.Cells {
		n += c.N
	}
	return n
}

var allOutcomes = []Outcome{Paired, NoAST, Fragment, NoSpanMatch}

var allKinds = []expr.WalkKind{
	expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody,
}

// Summary renders the walker calls per entry kind and outcome.
func (r Report) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exprshadow: %d walker calls\n", r.Total())
	fmt.Fprintf(&b, "%-30s", "entry kind")
	for _, o := range allOutcomes {
		fmt.Fprintf(&b, " %24s", o)
	}
	b.WriteByte('\n')
	for _, k := range allKinds {
		fmt.Fprintf(&b, "%-30s", k)
		for _, o := range allOutcomes {
			fmt.Fprintf(&b, " %24d", r.CountKind(k, o))
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%-30s", "all")
	for _, o := range allOutcomes {
		fmt.Fprintf(&b, " %24d", r.Count(o))
	}
	b.WriteByte('\n')
	return b.String()
}

// String renders the Summary, the paired calls per entry kind and AST
// expression kind, and the unpaired examples.
func (r Report) String() string {
	var b strings.Builder
	b.WriteString(r.Summary())
	b.WriteString("paired, per entry kind and AST expression kind:\n")
	for _, c := range r.Cells {
		if c.Outcome == Paired {
			fmt.Fprintf(&b, "  %-30s %-28s %d\n", c.Kind, c.ASTKind, c.N)
		}
	}
	for _, o := range allOutcomes[1:] {
		for _, ex := range r.Examples[o] {
			fmt.Fprintf(&b, "%s example (%s): context %q in %q\n", o, ex.Kind, ex.Context, ex.SQL)
		}
	}
	return b.String()
}

// WriteArtifact writes the report as name+".txt" in the test runner's outputs
// directory (Bazel's TEST_UNDECLARED_OUTPUTS_DIR), where it is kept as a test
// artifact. It does nothing when the runner provides none.
func (r Report) WriteArtifact(name string) error {
	dir := os.Getenv("TEST_UNDECLARED_OUTPUTS_DIR")
	if dir == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(dir, name+".txt"), []byte(r.String()), 0o644)
}

// Dump logs the report to t and writes it as an artifact named name.
func (r Report) Dump(t testing.TB, name string) {
	t.Helper()
	t.Log("\n" + r.String())
	if err := r.WriteArtifact(name); err != nil {
		t.Errorf("write report artifact: %v", err)
	}
}

// FloorFailures describes every floor the report violates, or is empty. The
// floor: each call on text that lowers to an AST pairs, so no call has
// NoSpanMatch. Fragment and no-AST calls are reported, not bounded: fragments
// become pairs in PR1, and no-AST is the AST's unsupported-syntax set.
func (r Report) FloorFailures() string {
	if n := r.Count(NoSpanMatch); n != 0 {
		return fmt.Sprintf("%d walker calls on text that lowers to an AST have no AST expression at their span:\n%s", n, r)
	}
	return ""
}

// RequireFloors fails t when FloorFailures is not empty.
func (r Report) RequireFloors(t testing.TB) {
	t.Helper()
	if msg := r.FloorFailures(); msg != "" {
		t.Error(msg)
	}
}
