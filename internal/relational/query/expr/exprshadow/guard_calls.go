package exprshadow

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/antlr4-go/antlr/v4"
)

// The planner answers the structural guards (ContainsExistsAtom,
// WhereExistsInScalarPosition, RejectWindowedAggregate, RejectArrayAggOrderBy,
// ArrayAggOptions) over the AST. Under the harness each call runs the ANTLR guard
// too, and the two answers are compared. A call whose input has no AST node is
// answered by the ANTLR guard alone: it is unpaired, and a floor.

// GuardCount is the tally of one guard.
type GuardCount struct {
	// Paired calls compared the AST guard with the ANTLR one, Unpaired calls had
	// no AST node. Mismatched is the paired calls whose answers differ.
	Paired, Unpaired, Mismatched int
	// Positive is the paired calls that answered true or an error: a guard that
	// never does proves nothing.
	Positive int
}

// GuardReport tallies the guard calls by guard name.
type GuardReport struct {
	Guards   map[string]GuardCount
	Examples []string
}

var (
	guardMu       sync.Mutex
	guardTallies  = map[string]GuardCount{}
	guardExamples []string
)

const maxGuardExamples = 20

// quietAnswers are the answers a guard gives to an input it has nothing to say
// about: false, no error, and ARRAY_AGG's defaults (no IGNORE NULLS, no limit).
var quietAnswers = []string{"false", "<no error>", "[false 0 <no error>]", "[false -1 <no error>]"}

func resetGuards() {
	guardMu.Lock()
	defer guardMu.Unlock()
	clear(guardTallies)
	guardExamples = nil
}

func guardSnapshot() GuardReport {
	guardMu.Lock()
	defer guardMu.Unlock()
	return GuardReport{Guards: maps.Clone(guardTallies), Examples: slices.Clone(guardExamples)}
}

// observeGuard is the guard observer.
func observeGuard(name string, tree antlr.Tree, paired bool, got, legacy any) {
	g, l := guardKey(got), guardKey(legacy)
	guardMu.Lock()
	defer guardMu.Unlock()
	c := guardTallies[name]
	switch {
	case !paired:
		c.Unpaired++
		if len(guardExamples) < maxGuardExamples {
			guardExamples = append(guardExamples, fmt.Sprintf("%s: no AST node for %q", name, textOf(tree)))
		}
	case g != l:
		c.Mismatched++
		if len(guardExamples) < maxGuardExamples {
			guardExamples = append(guardExamples, fmt.Sprintf("%s on %q: AST %s, ANTLR %s", name, textOf(tree), g, l))
		}
	}
	if paired {
		c.Paired++
		if !slices.Contains(quietAnswers, g) {
			c.Positive++
		}
	}
	guardTallies[name] = c
}

func textOf(tree antlr.Tree) string {
	if ctx, ok := tree.(antlr.ParserRuleContext); ok {
		return ctx.GetText()
	}
	return fmt.Sprintf("%T", tree)
}

// guardKey renders a guard's answer: a bool, an error (by errorKey) or a list of
// them.
func guardKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "<no error>"
	case error:
		return errorKey(x)
	case []any:
		parts := make([]string, len(x))
		for i, p := range x {
			parts[i] = guardKey(p)
		}
		return "[" + strings.Join(parts, " ") + "]"
	default:
		return fmt.Sprint(x)
	}
}

// Total is the guard calls of every guard.
func (r GuardReport) Total() int {
	n := 0
	for _, c := range r.Guards {
		n += c.Paired + c.Unpaired
	}
	return n
}

func (r GuardReport) String() string {
	var b strings.Builder
	b.WriteString("guard calls (paired / unpaired / mismatched / positive):\n")
	for _, name := range slices.Sorted(maps.Keys(r.Guards)) {
		c := r.Guards[name]
		fmt.Fprintf(&b, "  %-30s %7d %7d %7d %7d\n", name, c.Paired, c.Unpaired, c.Mismatched, c.Positive)
	}
	for _, ex := range r.Examples {
		fmt.Fprintf(&b, "  example: %s\n", ex)
	}
	return b.String()
}

// floorFailure is every guard call that was not paired or whose answers differ.
func (r GuardReport) floorFailure() string {
	var msgs []string
	for _, name := range slices.Sorted(maps.Keys(r.Guards)) {
		c := r.Guards[name]
		if c.Unpaired != 0 {
			msgs = append(msgs, fmt.Sprintf("%d %s calls have no AST node and were answered by the ANTLR guard", c.Unpaired, name))
		}
		if c.Mismatched != 0 {
			msgs = append(msgs, fmt.Sprintf("%d %s calls differ between the ANTLR guard and the AST guard", c.Mismatched, name))
		}
	}
	return strings.Join(msgs, "\n")
}
