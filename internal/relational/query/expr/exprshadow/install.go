// Package exprshadow is the test harness of the expression walker (query/expr)
// and the planner's locator. Linked into a test binary and Install-ed, it
// observes every walk the planner makes with the AST walker, checks that the
// AST expression the planner located is the one its own pairing of the walk's
// ANTLR context finds, tallies the walks and the AST nodes they reach, and
// tallies each planner context that has no AST node, and checks that each
// SELECT block the planner locates is the one the bridge finds for the same simple
// table. A test binary links it
// through a Lane, which fails the binary when a walk was located wrongly or
// panicked, when a context could not be located, and when a corpus stopped
// reaching the walker or stopped reaching its families. FuzzExprWalkers
// compares the planner's own locator with the pairing on every expression
// context of mutated yamsql statements, and drives the AST walker over them.
//
// Pairing is keyed by the exact SQL text the context was parsed from (read from
// its input stream), not by a statement root, so contexts of rewritten or
// synthesized texts pair like any other.
//
// The package is testonly: no production binary can link it, and the observer
// hook it uses panics outside a test binary.
package exprshadow

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"

	"fdb.dev/internal/relational/query/expr"
)

// envKnob selects the harness for a test binary: "on" (also unset) installs
// it, "off" makes Install a no-op. Any other value panics, so a typo cannot
// silently disable the check.
const envKnob = "FDB_EXPR_SHADOW"

// Enabled reports whether the knob lets Install observe walks: it is on unless
// FDB_EXPR_SHADOW is "off". Tests that assert on the tallies skip when it is
// off, since nothing is observed. Any value other than on, off or unset panics,
// and so does "off" when CI is set, so a CI run cannot switch the gate off.
func Enabled() bool {
	switch v := os.Getenv(envKnob); v {
	case "", "on":
		return true
	case "off":
		if os.Getenv("CI") != "" {
			panic(fmt.Sprintf("%s=off: the harness cannot be disabled in CI", envKnob))
		}
		return false
	default:
		panic(fmt.Sprintf("%s=%q: want on or off", envKnob, v))
	}
}

// Install makes the harness observe the planner's walks in this process, unless the
// knob is off. It is idempotent. Call it from TestMain or an init in a
// _test.go file.
func Install() {
	if Enabled() {
		expr.SetWalkObserverForTesting(&expr.WalkObserver{Done: observe, Aborted: observeAborted, Unlocated: observeUnlocated, Block: observeBlock})
	}
}

// Lane is what a test binary linked to the harness must reach, enforced after
// its tests ran. Every lane fails on a walk that was located wrongly or
// panicked, and on any planner context with no AST node (FloorFailures),
// whatever else it sets. The population floors below describe the lane's whole
// corpus, so a -test.run or -test.skip subset does not enforce them.
type Lane struct {
	// Name names the report artifact: Name+".txt".
	Name string
	// MinCalls is the fewest walks the lane's corpus makes: the floor is vacuous
	// on a lane that stopped reaching the walker. Zero requires none.
	MinCalls int
	// MinBlocks is the fewest SELECT blocks the planner locates over the lane's
	// corpus (blocks with an ON, GROUP BY, aggregate or HAVING): the floor is
	// vacuous on a lane that stopped reaching them. Zero requires none.
	MinBlocks int
	// FamilyHits is how often every family must be reached by each entry kind
	// that has walks, except the cells in Exempt. Zero requires none.
	FamilyHits int
	// Exempt are the family cells the corpus does not carry (FamilyFloorFailuresExcept).
	Exempt []FloorExemption
	// Families, for a corpus that carries few families, names the ones each
	// entry kind must reach FamilyHits times, instead of all of them: an entry
	// kind absent from the map is not required to reach any, and a kind named
	// here must have walks. It replaces Exempt.
	Families map[expr.WalkKind][]string
	// Macros is the macro body floor of a lane whose corpus defines and calls
	// macros; the zero value requires none.
	Macros MacroFloor
	// Ran, when set, says whether the lane ran its corpus: a lane that could not
	// (no Docker) has no walks to floor. Nil means it always did.
	Ran func() bool
}

// Run is the TestMain body of a lane: Install, run the tests through run, and
// Finish with their exit code.
func (l Lane) Run(run func() int) int {
	Install()
	return l.Finish(run())
}

// Finish reports the tallies, to standard error and to the artifact, and
// returns code turned to 1 when a floor of the lane failed. It does nothing
// when the knob is off.
func (l Lane) Finish(code int) int {
	if !Enabled() {
		return code
	}
	rep := Snapshot()
	fmt.Fprint(os.Stderr, rep.String())
	if err := rep.WriteArtifact(l.Name); err != nil {
		fmt.Fprintf(os.Stderr, "exprshadow: write artifact: %v\n", err)
		code = max(code, 1)
	}
	msg := rep.FloorFailures()
	if !Filtered() && (l.Ran == nil || l.Ran()) {
		msg += l.populationFailures(rep)
	}
	if msg != "" {
		fmt.Fprint(os.Stderr, msg)
		code = max(code, 1)
	}
	return code
}

func (l Lane) populationFailures(rep Report) string {
	var msgs []string
	if n := rep.Total(); n < l.MinCalls {
		msgs = append(msgs, fmt.Sprintf("%s: %d walks, want at least %d", l.Name, n, l.MinCalls))
	}
	if n := rep.Walks.Blocks; n < l.MinBlocks {
		msgs = append(msgs, fmt.Sprintf("%s: %d SELECT blocks located, want at least %d", l.Name, n, l.MinBlocks))
	}
	if l.FamilyHits > 0 {
		fam := rep.Walks.FamilyFloorFailuresExcept(l.FamilyHits, l.Exempt)
		if l.Families != nil {
			fam = rep.Walks.namedFamilyFailures(l.FamilyHits, l.Families)
		}
		if fam != "" {
			msgs = append(msgs, fam)
		}
	}
	if l.Macros.MinCalls > 0 || len(l.Macros.Shapes) > 0 {
		if m := l.Macros.Failures(rep.Walks); m != "" {
			msgs = append(msgs, m)
		}
	}
	if len(msgs) == 0 {
		return ""
	}
	return strings.Join(msgs, "\n") + "\n"
}

// Filtered reports whether the test binary runs a subset of its tests
// (-test.run or -test.skip), over which a corpus floor is not meaningful.
func Filtered() bool {
	for _, name := range []string{"test.run", "test.skip"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return true
		}
	}
	return false
}

// Uninstall removes the observer. The tallies are kept until Reset.
func Uninstall() {
	expr.SetWalkObserverForTesting(nil)
}

type cellKey struct {
	kind    expr.WalkKind
	astKind string
}

var (
	mu    sync.Mutex
	cells = map[cellKey]int{}
)

// Reset clears the tallies.
func Reset() {
	mu.Lock()
	clear(cells)
	mu.Unlock()
	resetWalks()
	resetStreams()
}
