package exprshadow

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/query/expr"
)

// MacroShapeHits is how often macro body walks reached shape, one of
// expr.MacroShapes.
func (r WalkReport) MacroShapeHits(shape string) int {
	return r.Hits[HitCell{expr.WalkKindMacroBody, expr.MacroShapeFamily, shape}]
}

// MacroShapeFloorFailures describes each of the given macro body shapes that
// macro body walks reached fewer than minHits times, over the shapes a lane's
// corpus must carry. A macro body walk is floored by shape, not by family: a
// body of one shape cannot reach every family.
func (r WalkReport) MacroShapeFloorFailures(minHits int, shapes []string) string {
	var msgs []string
	for _, s := range shapes {
		if n := r.MacroShapeHits(s); n < minHits {
			msgs = append(msgs, fmt.Sprintf("%s: macro shape %q reached %d times in %d walks, want at least %d",
				expr.WalkKindMacroBody, s, n, r.Walked[expr.WalkKindMacroBody], minHits))
		}
	}
	return strings.Join(msgs, "\n")
}

// MacroFloor is the macro body floor of a lane whose corpus defines and calls
// macros: at least MinCalls macro body walks, and each of Shapes reached. Shapes
// the corpus does not write are left out, and the expr package's own tests walk
// every shape.
type MacroFloor struct {
	MinCalls int
	Shapes   []string
}

// Failures describes how r falls short of the floor, or is empty.
func (f MacroFloor) Failures(r WalkReport) string {
	var msgs []string
	if n := r.Walked[expr.WalkKindMacroBody]; n < f.MinCalls {
		msgs = append(msgs, fmt.Sprintf("%s: %d walks, want at least %d", expr.WalkKindMacroBody, n, f.MinCalls))
	}
	if msg := r.MacroShapeFloorFailures(1, f.Shapes); msg != "" {
		msgs = append(msgs, msg)
	}
	return strings.Join(msgs, "\n")
}

func (r WalkReport) macroShapeString() string {
	var b strings.Builder
	b.WriteString("macro body shapes reached by walks:\n")
	for _, s := range expr.MacroShapes() {
		fmt.Fprintf(&b, "  %-30s %7d\n", s, r.MacroShapeHits(s))
	}
	return b.String()
}
