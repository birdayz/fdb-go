package exprshadow

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// A planner walk whose context has no AST expression falls back to the ANTLR
// walker. That walk reaches the observer as an ordinary paired and compared
// call, so the fallback is tallied apart and is a floor: the AST walker must be
// what the planner runs on every corpus.

var (
	fallbackMu       sync.Mutex
	fallbackTallies  = map[expr.WalkKind]int{}
	fallbackExamples []string
)

func observeFallback(kind expr.WalkKind, ctx antlrgen.IExpressionContext) {
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	fallbackTallies[kind]++
	if len(fallbackExamples) < maxExamples {
		fallbackExamples = append(fallbackExamples, fmt.Sprintf("%s: %s", kind, ctxText(ctx)))
	}
}

func fallbackSnapshot() (map[expr.WalkKind]int, []string) {
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	return maps.Clone(fallbackTallies), slices.Clone(fallbackExamples)
}

func resetFallbacks() {
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	fallbackTallies = map[expr.WalkKind]int{}
	fallbackExamples = nil
}

// fallbackFloorFailure fails on any planner walk that fell back to the ANTLR
// walker.
func (r Report) fallbackFloorFailure() string {
	n := 0
	for _, c := range r.Fallbacks {
		n += c
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d planner walks fell back to the ANTLR walker (no AST expression): %v\n  %s",
		n, r.Fallbacks, strings.Join(r.FallbackExamples, "\n  "))
}
