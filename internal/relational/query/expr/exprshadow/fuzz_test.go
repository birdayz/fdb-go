package exprshadow

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/testutil/fuzzfloor"
)

// FuzzExprWalkers is the differential fuzz of the expression walkers. It takes a
// yamsql statement (the seeds), mutates its tokens (mutateStatement), parses
// the result with the ANTLR parser and the AST parser, and walks every
// expression context of it, in every entry kind, with the ANTLR walker. The
// harness pairs each call with its AST expression and runs the AST walker on
// it, so every walk is compared on the value or predicate, its type and explain
// text, the error (the shape of an unsupported expression by type only), the
// positional-parameter counter and the pinned constants. Any difference, any
// paired call that was not compared, any call the AST has no expression for
// although the ANTLR walker accepted it, and any panic fails the input.
//
// It needs no FDB: the tables come from the schema template of the statement's
// own file (fuzz_corpus_test.go), the subqueries are answered by a stub planner.
func FuzzExprWalkers(f *testing.F) {
	cases, schemas := loadFuzzCorpus(f)
	seeds := sampleFuzzCases(cases, fuzzSeedCount)
	for i, c := range seeds {
		f.Add(c.sql, uint16(c.schema), uint32(0))
		f.Add(c.sql, uint16(c.schema), uint32(i*7919+1))
	}
	tally := newFuzzTally()
	f.Cleanup(func() {
		Uninstall()
		Reset()
		// The floor describes the seed corpus; the workers of an active fuzz run
		// count in other processes (fuzzfloor.SuppressedFor).
		if fuzzfloor.SuppressedFor("FuzzExprWalkers") || Filtered() {
			return
		}
		if msg := tally.seedFloor(len(seeds) * 2); msg != "" {
			f.Error(msg)
		}
	})
	f.Fuzz(func(t *testing.T, sql string, schema uint16, mut uint32) {
		if len(sql) > maxFuzzSQL {
			t.Skip("too long")
		}
		checkFuzzInput(t, schemas[int(schema)%len(schemas)], mutateStatement(sql, mut), tally)
	})
}

const (
	// fuzzSeedCount is how many corpus statements seed the target, each as it
	// is and mutated; the corpus test runs all of them.
	fuzzSeedCount = 150
	maxFuzzSQL    = 4096
	// maxFuzzWalks bounds the expression contexts walked per statement.
	maxFuzzWalks = 150
)

var fuzzKinds = []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody}

// fuzzTally counts what the inputs reached, so a floor can tell a differential
// that compared from one that returned early.
type fuzzTally struct {
	mu sync.Mutex
	// inputs seen; parsed by the ANTLR parser; lowered by the AST parser too.
	inputs, parsed, lowered int
	// walks is the ANTLR walker calls made, compared those the AST walker was
	// compared on, walkErrs those the ANTLR walker refused.
	walks, compared, walkErrs int
	// unpaired is the walker calls with no AST expression, by outcome and
	// whether the ANTLR walker accepted them.
	unpaired map[string]int
	hits     map[HitCell]int
	guards   GuardTally
	// unlowered keeps the first statements the ANTLR parser accepts and the AST
	// rejects as unsupported syntax, with the reason.
	unlowered []string
}

func newFuzzTally() *fuzzTally {
	return &fuzzTally{unpaired: map[string]int{}, hits: map[HitCell]int{}}
}

func (ft *fuzzTally) hitsOf(fam string) int {
	n := 0
	for c, k := range ft.hits {
		if c.Family == fam {
			n += k
		}
	}
	return n
}

func (ft *fuzzTally) String() string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "fuzz differential: %d inputs, %d parsed, %d lowered; %d walks (%d refused by the ANTLR walker), %d compared\n",
		ft.inputs, ft.parsed, ft.lowered, ft.walks, ft.walkErrs, ft.compared)
	keys := make([]string, 0, len(ft.unpaired))
	for k := range ft.unpaired {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "  unpaired %s: %d\n", k, ft.unpaired[k])
	}
	for _, fam := range expr.PortedFamilies() {
		fmt.Fprintf(&b, "  family %-16s %d\n", fam, ft.hitsOf(fam))
	}
	fmt.Fprintf(&b, "  exists guards: %+v\n", ft.guards)
	for _, u := range ft.unlowered {
		fmt.Fprintf(&b, "  parsed by ANTLR, not lowered: %s\n", u)
	}
	return b.String()
}

// seedFloor is the failure of the floor over the seed corpus: the differential
// must have parsed and compared a good part of it.
func (ft *fuzzTally) seedFloor(inputs int) string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.inputs < inputs || ft.parsed < inputs/2 || ft.compared < inputs*2 {
		return fmt.Sprintf("the fuzz differential ran on nothing: %d inputs (want %d), %d parsed, %d compared walks", ft.inputs, inputs, ft.parsed, ft.compared)
	}
	return ""
}

// checkFuzzInput runs the differential on one statement.
func checkFuzzInput(t testing.TB, sc *fuzzSchema, sql string, ft *fuzzTally) {
	t.Helper()
	root, perr := parser.Parse(sql)
	stmt, aerr := parse.ParseSQL(sql)
	ft.mu.Lock()
	ft.inputs++
	ft.mu.Unlock()
	if perr != nil {
		if aerr == nil {
			t.Fatalf("the AST parser accepts what the ANTLR parser rejects (%v):\n%s", perr, clip(sql))
		}
		return
	}
	lowered := aerr == nil
	if !lowered {
		var u *parse.UnsupportedSyntaxError
		if !errors.As(aerr, &u) {
			t.Fatalf("lowering failed with an error that is not unsupported syntax: %v\n%s", aerr, clip(sql))
		}
	} else if stmt == nil {
		t.Fatalf("ParseSQL returned neither a statement nor an error: %q", sql)
	}
	ft.mu.Lock()
	ft.parsed++
	if lowered {
		ft.lowered++
	} else if len(ft.unlowered) < 5 {
		ft.unlowered = append(ft.unlowered, fmt.Sprintf("%v: %s", aerr, clip(sql)))
	}
	ft.mu.Unlock()

	var gt GuardTally
	if diffs := CompareExistsGuards(sql, &gt); len(diffs) > 0 {
		t.Fatalf("the EXISTS guards differ:\n%s", strings.Join(diffs, "\n"))
	}
	Reset()
	Install()
	ctxs := exprContexts(root)
	if len(ctxs) > maxFuzzWalks {
		ctxs = ctxs[:maxFuzzWalks]
	}
	for _, ctx := range ctxs {
		scope := sc.scopeOf(ctx)
		for _, kind := range fuzzKinds {
			r := expr.New(sc.analyzer, scope)
			r.SetSubqueryPlanner(&legacyPlanner{})
			b := fuzzCounters()
			err := walkLegacyKind(r, kind, ctx)
			a := fuzzCounters()
			ft.record(t, sql, ctx, kind, err, a.minus(b))
		}
	}
	rep := Snapshot()
	ft.mu.Lock()
	ft.compared += rep.Shadow.Compared[expr.WalkKindPredicate] + rep.Shadow.Compared[expr.WalkKindExpression] +
		rep.Shadow.Compared[expr.WalkKindProjection] + rep.Shadow.Compared[expr.WalkKindMacroBody]
	for c, n := range rep.Shadow.Hits {
		ft.hits[c] += n
	}
	ft.guards.add(gt)
	ft.mu.Unlock()
}

// clip is sql quoted, cut to a readable length.
func clip(sql string) string {
	if len(sql) > 400 {
		sql = sql[:400] + "..."
	}
	return fmt.Sprintf("%q", sql)
}

func (g *GuardTally) add(o GuardTally) {
	g.Statements += o.Statements
	g.Exprs += o.Exprs
	g.Unpaired += o.Unpaired
	g.ExistsTrue += o.ExistsTrue
	g.ExistsFalse += o.ExistsFalse
	g.SubqueryTrue += o.SubqueryTrue
	g.SubqueryFalse += o.SubqueryFalse
	g.ScalarPositionTrue += o.ScalarPositionTrue
	g.ScalarPositionFalse += o.ScalarPositionFalse
	g.AnyWhereTrue += o.AnyWhereTrue
	g.AnyWhereFalse += o.AnyWhereFalse
}

func walkLegacyKind(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext) (err error) {
	switch kind {
	case expr.WalkKindPredicate:
		_, err = r.WalkPredicate(ctx)
	case expr.WalkKindExpression:
		_, err = r.WalkExpression(ctx)
	case expr.WalkKindMacroBody:
		_, err = r.WalkMacroBody(ctx)
	default:
		_, err = r.WalkExpressionForProjection(ctx)
	}
	return err
}

// counters are the harness tallies a walk moves.
type counters struct {
	mismatches, skipped int
	unpaired            map[Outcome]int
}

func fuzzCounters() counters {
	c := counters{unpaired: map[Outcome]int{}}
	paired := 0
	mu.Lock()
	for k, n := range cells {
		if k.outcome == Paired {
			paired += n
		} else {
			c.unpaired[k.outcome] += n
		}
	}
	mu.Unlock()
	shMu.Lock()
	for _, n := range shMismatch {
		c.mismatches += n
	}
	for _, n := range shCompared {
		paired -= n
	}
	shMu.Unlock()
	c.skipped = paired
	return c
}

func (a counters) minus(b counters) counters {
	out := counters{mismatches: a.mismatches - b.mismatches, skipped: a.skipped - b.skipped, unpaired: map[Outcome]int{}}
	for o, n := range a.unpaired {
		if d := n - b.unpaired[o]; d != 0 {
			out.unpaired[o] = d
		}
	}
	return out
}

// record tallies one walk and fails t on a divergence.
func (ft *fuzzTally) record(t testing.TB, sql string, ctx antlr.ParserRuleContext, kind expr.WalkKind, werr error, d counters) {
	t.Helper()
	ft.mu.Lock()
	ft.walks++
	if werr != nil {
		ft.walkErrs++
	}
	for o, n := range d.unpaired {
		ft.unpaired[fmt.Sprintf("%s (legacy walk %s)", o, map[bool]string{true: "refused", false: "accepted"}[werr != nil])] += n
	}
	ft.mu.Unlock()
	if d.mismatches != 0 || d.skipped != 0 {
		t.Fatalf("%s on %q in %s: %d mismatches, %d paired calls not compared:\n%s", kind, ctx.GetText(), clip(sql), d.mismatches, d.skipped, strings.Join(Snapshot().Shadow.Examples, "\n"))
	}
	for o, n := range d.unpaired {
		if werr == nil {
			t.Fatalf("%s on %q in %s: the ANTLR walker accepted it, %d call(s) %s", kind, ctx.GetText(), clip(sql), n, o)
		}
	}
}
