// Package exprshadow is the differential harness for the ANTLR to AST port of
// the expression walker (query/expr). Linked into a test binary and Install-ed,
// it observes every outermost call of the four exported walker entry points,
// finds the AST expression the call's ANTLR context corresponds to, and tallies
// the outcome. Later PRs add the AST walker and compare its result with the
// legacy one using the comparators here.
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
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// envKnob selects the harness for a test binary: "on" (also unset) installs
// it, "off" makes Install a no-op. Any other value panics, so a typo cannot
// silently disable the check.
const envKnob = "FDB_EXPR_SHADOW"

// Enabled reports whether the knob lets Install observe walks: it is on unless
// FDB_EXPR_SHADOW is "off". Tests that assert on the tallies skip when it is
// off, since nothing is observed. Any value other than on, off or unset panics.
func Enabled() bool {
	switch v := os.Getenv(envKnob); v {
	case "", "on":
		return true
	case "off":
		return false
	default:
		panic(fmt.Sprintf("%s=%q: want on or off", envKnob, v))
	}
}

// Install makes the harness observe walker calls in this process, unless the
// knob is off. It is idempotent. Call it from TestMain or an init in a
// _test.go file.
func Install() {
	if Enabled() {
		expr.SetWalkObserverForTesting(&expr.WalkObserver{Before: beforeWalk, Done: observe, Pinned: pinnedOf})
		expr.SetBindingsObserverForTesting(&expr.BindingsObserver{Bound: bindingBound, Released: bindingReleased})
	}
}

// Run is Wrap over m.Run, for a TestMain: os.Exit(exprshadow.Run(m, name, n)).
func Run(m *testing.M, name string, minFamilyHits int) int {
	return Wrap(name, minFamilyHits, m.Run)
}

// WrapExcept is Wrap with the family floor's exempt cells not required
// (FamilyFloorFailuresExcept).
func WrapExcept(name string, minFamilyHits int, exempt []FloorExemption, run func() int) int {
	return wrap(name, minFamilyHits, exempt, nil, run)
}

// WrapMacros is Wrap with a macro body floor: a lane whose corpus defines and
// calls macros must reach macro body walks, in the shapes the floor names.
// macros is asked after the run, and says whether the floor applies: a lane
// that could not run its corpus (no Docker) has no macro bodies to reach.
func WrapMacros(name string, minFamilyHits int, macros func() (MacroFloor, bool), run func() int) int {
	return wrap(name, minFamilyHits, nil, macros, run)
}

// Wrap installs the harness (unless the knob is off), runs the test binary's
// tests through run, and then reports: the tallies go to standard error and to
// the artifact name, and a failed floor turns a passing exit code into 1. The
// floors are FloorFailures and, when minFamilyHits is positive and the binary
// runs all its tests, every ported family reached at least that often by each
// entry kind that has compared calls.
func Wrap(name string, minFamilyHits int, run func() int) int {
	return wrap(name, minFamilyHits, nil, nil, run)
}

func wrap(name string, minFamilyHits int, exempt []FloorExemption, macros func() (MacroFloor, bool), run func() int) int {
	Install()
	code := run()
	if !Enabled() {
		return code
	}
	rep := Snapshot()
	fmt.Fprint(os.Stderr, rep.String())
	if err := rep.WriteArtifact(name); err != nil {
		fmt.Fprintf(os.Stderr, "exprshadow: write artifact: %v\n", err)
		code = max(code, 1)
	}
	msg := rep.FloorFailures()
	if minFamilyHits > 0 && !Filtered() {
		if fam := rep.Shadow.FamilyFloorFailuresExcept(minFamilyHits, exempt); fam != "" {
			msg += fam
		}
	}
	if macros != nil && !Filtered() {
		if floor, applies := macros(); applies {
			msg += floor.Failures(rep.Shadow)
		}
	}
	if msg != "" {
		fmt.Fprint(os.Stderr, msg)
		code = max(code, 1)
	}
	return code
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
	expr.SetBindingsObserverForTesting(nil)
}

// maxExamples bounds the unpaired examples kept per outcome for reports.
const maxExamples = 20

type cellKey struct {
	kind    expr.WalkKind
	outcome Outcome
	astKind string // the AST expression kind when paired, else empty
}

// Example is one unpaired walker call, kept so a floor failure names it.
type Example struct {
	Kind    expr.WalkKind
	Outcome Outcome
	// Context is the text of the ANTLR context; SQL is the text it was parsed from.
	Context, SQL string
	// Err is why the AST has no node for the text, when it has none.
	Err string
}

var (
	mu       sync.Mutex
	cells    = map[cellKey]int{}
	examples = map[Outcome][]Example{}
)

// observe is the walker observer: pair the call, tally the outcome, and for a
// paired call compare the AST walker's result with the observed one (shadow.go).
//
// The call is tallied before the AST walk runs, so a call whose AST walk or
// comparison panics stays counted as paired but never as compared: the
// skipped floor (paired calls that were not compared) then fails, even when
// the caller's guard recovers the panic and the walk vanishes from every
// other tally.
func observe(kind expr.WalkKind, ctx antlrgen.IExpressionContext, res expr.WalkResult) {
	e, outcome := Pair(ctx)
	key := cellKey{kind: kind, outcome: outcome}
	if e != nil {
		key.astKind = kindName(e)
	}
	var ex *Example
	if outcome != Paired {
		sql, _ := TextOf(ctx)
		ex = &Example{Kind: kind, Outcome: outcome, Context: ctxText(ctx), SQL: sql, Err: bridgeErr(sql, outcome)}
	}
	mu.Lock()
	cells[key]++
	if ex != nil && len(examples[outcome]) < maxExamples {
		examples[outcome] = append(examples[outcome], *ex)
	}
	mu.Unlock()
	if e != nil {
		if d := streamOf(ctx); d != nil {
			checkCall(ctx, e, d.text)
			shadowCall(kind, e, d.text, d.tokensOf(), d.offsets(), res)
		}
	}
}

// bridgeErr is the AST entry point error behind an unpaired outcome.
func bridgeErr(sql string, outcome Outcome) string {
	b := BridgeFor(sql)
	err := b.Err
	if outcome == LowerFailed {
		err = b.StmtErr
	}
	if err == nil {
		return ""
	}
	return err.Error()
}

func ctxText(ctx antlr.ParserRuleContext) string {
	if ctx == nil {
		return ""
	}
	return ctx.GetText()
}

// Reset clears the tallies.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	clear(cells)
	clear(examples)
	resetBindings()
	resetShadow()
	resetStreams()
}
