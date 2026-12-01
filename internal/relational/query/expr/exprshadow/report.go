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

// Cell is one tally: how many walks of an entry kind were of an AST expression
// of a kind.
type Cell struct {
	Kind    expr.WalkKind
	ASTKind string
	N       int
}

// Report is a snapshot of the tallies.
type Report struct {
	Cells []Cell
	// Walks is the checks of the walks and the nodes they reached (walks.go).
	Walks WalkReport
}

// Snapshot returns the tallies so far.
func Snapshot() Report {
	mu.Lock()
	r := Report{}
	for k, n := range cells {
		r.Cells = append(r.Cells, Cell{Kind: k.kind, ASTKind: k.astKind, N: n})
	}
	mu.Unlock()
	r.Walks = walkSnapshot()
	slices.SortFunc(r.Cells, func(a, b Cell) int {
		if a.Kind != b.Kind {
			return int(a.Kind) - int(b.Kind)
		}
		return strings.Compare(a.ASTKind, b.ASTKind)
	})
	return r
}

// CountKind returns the number of walks of an entry kind.
func (r Report) CountKind(kind expr.WalkKind) int {
	n := 0
	for _, c := range r.Cells {
		if c.Kind == kind {
			n += c.N
		}
	}
	return n
}

// Total returns the number of observed walks.
func (r Report) Total() int {
	n := 0
	for _, c := range r.Cells {
		n += c.N
	}
	return n
}

var allKinds = []expr.WalkKind{
	expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody,
}

// Summary renders the walks per entry kind.
func (r Report) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exprshadow: %d walks\n", r.Total())
	for _, k := range allKinds {
		fmt.Fprintf(&b, "  %-30s %d\n", k, r.CountKind(k))
	}
	return b.String()
}

// String renders the Summary, the walks per entry kind and AST expression kind,
// and the walk report.
func (r Report) String() string {
	var b strings.Builder
	b.WriteString(r.Summary())
	b.WriteString("walked, per entry kind and AST expression kind:\n")
	for _, c := range r.Cells {
		fmt.Fprintf(&b, "  %-30s %-28s %d\n", c.Kind, c.ASTKind, c.N)
	}
	b.WriteString(r.Walks.String())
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
// floor: every walk of the planner is of the AST expression the harness's own
// pairing finds for its context, and none panics.
func (r Report) FloorFailures() string {
	if msg := r.Walks.floorFailure(); msg != "" {
		return msg + ":\n" + r.String()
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
