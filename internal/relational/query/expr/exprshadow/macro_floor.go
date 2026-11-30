package exprshadow

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/query/expr"
)

// MacroShapeHits is how often compared macro body calls reached shape, one of
// expr.MacroShapes.
func (r ShadowReport) MacroShapeHits(shape string) int {
	return r.Hits[HitCell{expr.WalkKindMacroBody, expr.MacroShapeFamily, shape}]
}

// MacroShapeFloorFailures describes each of the given macro body shapes that
// compared macro body calls reached fewer than minHits times, over the shapes
// a lane's corpus must carry. A macro body call is compared by shape, not by
// family: a body of one shape cannot reach every family.
func (r ShadowReport) MacroShapeFloorFailures(minHits int, shapes []string) string {
	var msgs []string
	for _, s := range shapes {
		if n := r.MacroShapeHits(s); n < minHits {
			msgs = append(msgs, fmt.Sprintf("%s: macro shape %q reached %d times in %d compared calls, want at least %d",
				expr.WalkKindMacroBody, s, n, r.Compared[expr.WalkKindMacroBody], minHits))
		}
	}
	return strings.Join(msgs, "\n")
}

// MacroFloor is the macro body floor of a lane whose corpus defines and calls
// macros: at least MinCalls compared macro body calls, and each of Shapes
// reached. Shapes the corpus does not write are left out, and the expr
// package's own tests walk every shape.
type MacroFloor struct {
	MinCalls int
	Shapes   []string
}

// Failures describes how r falls short of the floor, or is empty.
func (f MacroFloor) Failures(r ShadowReport) string {
	var msgs []string
	if n := r.Compared[expr.WalkKindMacroBody]; n < f.MinCalls {
		msgs = append(msgs, fmt.Sprintf("%s: %d compared calls, want at least %d", expr.WalkKindMacroBody, n, f.MinCalls))
	}
	if msg := r.MacroShapeFloorFailures(1, f.Shapes); msg != "" {
		msgs = append(msgs, msg)
	}
	return strings.Join(msgs, "\n")
}

func (r ShadowReport) macroShapeString() string {
	var b strings.Builder
	b.WriteString("macro body shapes reached by compared calls:\n")
	for _, s := range expr.MacroShapes() {
		fmt.Fprintf(&b, "  %-30s %7d\n", s, r.MacroShapeHits(s))
	}
	return b.String()
}

// Skipped is the number of paired calls the AST walker did not compare, which
// must be none.
func (r Report) Skipped() int {
	n := 0
	for _, k := range allKinds {
		n += r.CountKind(k, Paired) - r.Shadow.Compared[k]
	}
	return n
}

// skippedFloorFailure fails when a paired call was not compared: the AST walker
// walks every node kind, so every paired call is compared, and a call that
// was not shows up here. A call is tallied as paired before its AST walk runs
// (observe), so a panic in the AST walk or the comparison, which the
// planner's guards may recover, leaves it paired but not compared.
func (r Report) skippedFloorFailure() string {
	var msgs []string
	for _, k := range allKinds {
		if n := r.CountKind(k, Paired) - r.Shadow.Compared[k]; n != 0 {
			msgs = append(msgs, fmt.Sprintf("%s: %d paired calls, %d compared (skipped %d, want 0)", k, r.CountKind(k, Paired), r.Shadow.Compared[k], n))
		}
	}
	return strings.Join(msgs, "\n")
}
