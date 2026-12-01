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
	// Bindings is the binding replay: the token-keyed and the offset-keyed
	// bindings compared (bindings.go).
	Bindings BindingReport
	// Shadow is the AST walker's comparison with the ANTLR walker (shadow.go).
	Shadow ShadowReport
	// Guards is the planner's structural guard calls, compared (guard_calls.go).
	Guards GuardReport
	// Fallbacks is the planner walks that fell back to the ANTLR walker for
	// want of an AST expression, by entry kind (fallback.go); a floor.
	Fallbacks        map[expr.WalkKind]int
	FallbackExamples []string
}

// Snapshot returns the tallies so far.
func Snapshot() Report {
	mu.Lock()
	defer mu.Unlock()
	r := Report{Examples: map[Outcome][]Example{}, Bindings: bindingSnapshot(), Shadow: shadowSnapshot(), Guards: guardSnapshot()}
	r.Fallbacks, r.FallbackExamples = fallbackSnapshot()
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

var allOutcomes = []Outcome{Paired, NoAST, Fragment, NoSpanMatch, LowerFailed}

var allKinds = []expr.WalkKind{
	expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody,
}

// Summary renders the walker calls per entry kind and outcome.
func (r Report) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exprshadow: %d walker calls\n", r.Total())
	fmt.Fprintf(&b, "%-30s", "entry kind")
	for _, o := range allOutcomes {
		fmt.Fprintf(&b, " %30s", o)
	}
	b.WriteByte('\n')
	for _, k := range allKinds {
		fmt.Fprintf(&b, "%-30s", k)
		for _, o := range allOutcomes {
			fmt.Fprintf(&b, " %30d", r.CountKind(k, o))
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "%-30s", "all")
	for _, o := range allOutcomes {
		fmt.Fprintf(&b, " %30d", r.Count(o))
	}
	b.WriteByte('\n')
	return b.String()
}

func (r Report) pairedByKind() map[expr.WalkKind]int {
	out := map[expr.WalkKind]int{}
	for _, k := range allKinds {
		out[k] = r.CountKind(k, Paired)
	}
	return out
}

// String renders the Summary, the paired calls per entry kind and AST
// expression kind, and the unpaired examples.
func (r Report) String() string {
	var b strings.Builder
	b.WriteString(r.Summary())
	b.WriteString(r.Bindings.String())
	b.WriteString(r.Shadow.String(r.pairedByKind()))
	b.WriteString(r.Guards.String())
	b.WriteString("paired, per entry kind and AST expression kind:\n")
	for _, c := range r.Cells {
		if c.Outcome == Paired {
			fmt.Fprintf(&b, "  %-30s %-28s %d\n", c.Kind, c.ASTKind, c.N)
		}
	}
	for _, o := range allOutcomes[1:] {
		for _, ex := range r.Examples[o] {
			fmt.Fprintf(&b, "%s example (%s): context %q in %q", o, ex.Kind, ex.Context, ex.SQL)
			if ex.Err != "" {
				fmt.Fprintf(&b, " (AST: %s)", strings.SplitN(ex.Err, "\n", 2)[0])
			}
			b.WriteByte('\n')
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
// floor: every walker call pairs with an AST expression. So no call may have
// NoSpanMatch (its text lowers but no expression has its span), NoAST (the AST
// does not model its text), Fragment (no AST entry point takes its fragment) or
// LowerFailed (ParseSQL fails on a full statement). It also fails on any
// mismatch between the ANTLR walker and the AST walker.
func (r Report) FloorFailures() string {
	var msgs []string
	if n := r.Count(NoSpanMatch); n != 0 {
		msgs = append(msgs, fmt.Sprintf("%d walker calls on text that lowers to an AST have no AST expression at their span", n))
	}
	if n := r.Count(NoAST); n != 0 {
		msgs = append(msgs, fmt.Sprintf("%d walker calls are on text the AST rejects as unsupported syntax", n))
	}
	if n := r.Count(Fragment); n != 0 {
		msgs = append(msgs, fmt.Sprintf("%d walker calls are on a fragment no AST entry point (expression, query) takes", n))
	}
	if n := r.Count(LowerFailed); n != 0 {
		msgs = append(msgs, fmt.Sprintf("%d walker calls are on a full statement that ParseSQL fails to lower (not as unsupported syntax)", n))
	}
	if msg := r.Bindings.floorFailure(); msg != "" {
		msgs = append(msgs, msg)
	}
	if msg := r.Shadow.floorFailure(); msg != "" {
		msgs = append(msgs, msg)
	}
	if msg := r.Guards.floorFailure(); msg != "" {
		msgs = append(msgs, msg)
	}
	if msg := r.fallbackFloorFailure(); msg != "" {
		msgs = append(msgs, msg)
	}
	if msg := r.skippedFloorFailure(); msg != "" {
		msgs = append(msgs, msg)
	}
	if len(msgs) == 0 {
		return ""
	}
	return strings.Join(msgs, "\n") + ":\n" + r.String()
}

// RequireFloors fails t when FloorFailures is not empty.
func (r Report) RequireFloors(t testing.TB) {
	t.Helper()
	if msg := r.FloorFailures(); msg != "" {
		t.Error(msg)
	}
}
