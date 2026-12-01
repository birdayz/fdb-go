// Package exprshadow is the differential harness for the ANTLR to AST port of
// the expression walker (query/expr). Linked into a test binary and Install-ed,
// it observes every outermost call of the four exported walker entry points,
// finds the AST expression the call's ANTLR context corresponds to, and tallies
// the outcome, runs the AST walker on the pair and compares everything the two
// walks produced with the comparators here. A test binary links it through a
// Lane, which fails the binary on any mismatch or unpaired call and on a
// corpus that stopped reaching the walker. FuzzExprWalkers drives the same
// comparison from mutated yamsql statements.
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

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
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

// Install makes the harness observe walker calls in this process, unless the
// knob is off. It is idempotent. Call it from TestMain or an init in a
// _test.go file.
func Install() {
	if Enabled() {
		expr.SetWalkObserverForTesting(&expr.WalkObserver{Before: beforeWalk, Done: observe, DoneAST: observeAST, Aborted: observeAborted, Fallback: observeFallback, Pinned: pinnedOf})
		expr.SetBindingsObserverForTesting(&expr.BindingsObserver{Bound: bindingBound, Released: bindingReleased})
		expr.SetGuardObserverForTesting(observeGuard)
	}
}

// Lane is what a test binary linked to the harness must reach, enforced after
// its tests ran. Every lane fails on any mismatch and on any walker call that
// was not paired and compared (FloorFailures), whatever else it sets. The
// population floors below describe the lane's whole corpus, so a -test.run or
// -test.skip subset does not enforce them.
type Lane struct {
	// Name names the report artifact: Name+".txt".
	Name string
	// MinCalls is the fewest walker calls the lane's corpus makes: the floor is
	// vacuous on a lane that stopped reaching the walker. Zero requires none.
	MinCalls int
	// FamilyHits is how often every ported family must be reached by each entry
	// kind that has compared calls, except the cells in Exempt. Zero requires none.
	FamilyHits int
	// Exempt are the family cells the corpus does not carry (FamilyFloorFailuresExcept).
	Exempt []FloorExemption
	// Families, for a corpus that carries few families, names the ones each
	// entry kind must reach FamilyHits times, instead of all of them: an entry
	// kind absent from the map is not required to reach any, and a kind named
	// here must have compared calls. It replaces Exempt.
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
		msgs = append(msgs, fmt.Sprintf("%s: %d walker calls, want at least %d", l.Name, n, l.MinCalls))
	}
	if l.FamilyHits > 0 {
		fam := rep.Shadow.FamilyFloorFailuresExcept(l.FamilyHits, l.Exempt)
		if l.Families != nil {
			fam = rep.Shadow.namedFamilyFailures(l.FamilyHits, l.Families)
		}
		if fam != "" {
			msgs = append(msgs, fam)
		}
	}
	if l.Macros.MinCalls > 0 || len(l.Macros.Shapes) > 0 {
		if m := l.Macros.Failures(rep.Shadow); m != "" {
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
	expr.SetBindingsObserverForTesting(nil)
	expr.SetGuardObserverForTesting(nil)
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

// observeAST is the observer for a walk the planner made with the AST walker,
// on the AST expression it located for the call's context. The call is paired by
// construction; the locator is checked against the harness's own pairing, which
// parses the text independently, and the ANTLR walker replays the call and is
// compared with it (shadowCallAST).
func observeAST(kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, res expr.WalkResult) {
	key := cellKey{kind: kind, outcome: Paired, astKind: kindName(e)}
	mu.Lock()
	cells[key]++
	mu.Unlock()
	d := streamOf(ctx)
	if d == nil {
		return
	}
	checkLocator(kind, ctx, e, d.text)
	checkCall(ctx, e, d.text)
	shadowCallAST(kind, ctx, d.text, d.offsets(), res)
}

// shadowAborted is the mismatch kind for an AST walk of the planner that
// panicked: the planner's guard recovers the panic, so it would otherwise be
// only a missing call.
const shadowAborted = "AST walk panicked"

func observeAborted(kind expr.WalkKind, ctx antlrgen.IExpressionContext) {
	shMu.Lock()
	defer shMu.Unlock()
	shMismatch[shadowAborted]++
	if len(shExamples) < maxShadowExamples {
		shExamples = append(shExamples, fmt.Sprintf("%s: %s of %q", shadowAborted, kind, ctx.GetText()))
	}
}

// shadowLocator is the mismatch kind for a located expression that is not the
// one the harness's own pairing finds.
const shadowLocator = "locator differs from the bridge"

func checkLocator(kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, text string) {
	want, outcome := Pair(ctx)
	var err error
	switch {
	case outcome != Paired:
		err = &ShadowMismatchError{SQL: text, Clause: kind.String(), Legacy: "no AST expression: " + outcome.String(), AST: kindName(e)}
	case want.Pos() != e.Pos() || kindName(want) != kindName(e):
		err = &ShadowMismatchError{
			SQL: text, Clause: kind.String(),
			Legacy: fmt.Sprintf("%s at %v", kindName(want), want.Pos()), AST: fmt.Sprintf("%s at %v", kindName(e), e.Pos()),
		}
	default:
		return
	}
	shMu.Lock()
	defer shMu.Unlock()
	shMismatch[shadowLocator]++
	if len(shExamples) < maxShadowExamples {
		shExamples = append(shExamples, fmt.Sprintf("%s: %s", shadowLocator, err))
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
	resetGuards()
	resetFallbacks()
	resetStreams()
}
