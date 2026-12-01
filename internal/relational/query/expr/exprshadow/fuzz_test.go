package exprshadow

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	antlrgen "fdb.dev/internal/relational/parser/gen"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/testutil/fuzzfloor"
)

// FuzzExprWalkers is the fuzz of the expression walker and the planner's locator.
// It takes a yamsql statement (the seeds), mutates its tokens (mutateStatement),
// parses the result with the ANTLR parser and the AST parser, and for every
// expression context of it compares the planner's own locator
// (planner.LocateForTesting) with the bridge's independent pairing, counting the
// contexts per outcome and statement kind (fuzz_locator_test.go): a context the
// bridge cannot pair fails unless its statement is of a kind the planner never
// plans. It walks the AST expression of every paired context, in every entry
// kind, through Resolver.Observe as the planner does. The AST walker must not
// panic, every walk the harness observes must be of the expression its own
// pairing finds for the context, and an AST parser that rejects what the ANTLR
// parser accepts must say that the syntax is unsupported.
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
	// maxFuzzWalks bounds the expression contexts walked per statement; the
	// locator checks every context.
	maxFuzzWalks = 150
)

var fuzzKinds = []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody}

// fuzzTally counts what the inputs reached, so a floor can tell a fuzz that
// walked from one that returned early.
type fuzzTally struct {
	mu sync.Mutex
	// inputs seen; parsed by the ANTLR parser; lowered by the AST parser too.
	inputs, parsed, lowered int
	// contexts is the expression contexts of the parsed statements, paired the
	// ones the bridge found an AST expression for (and the planner's locator
	// agreed on), outcomes all of them by how the bridge paired them; walks the
	// walks made, walkErrs those the walker refused.
	contexts, paired, walks, walkErrs int
	// handoffs is the subquery queries of the lowered statements whose reverse
	// locator was checked.
	handoffs int
	outcomes map[outcomeKey]int
	hits     map[HitCell]int
	// unlowered keeps the first statements the ANTLR parser accepts and the AST
	// rejects as unsupported syntax, with the reason.
	unlowered []string
}

func newFuzzTally() *fuzzTally {
	return &fuzzTally{hits: map[HitCell]int{}, outcomes: map[outcomeKey]int{}}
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
	fmt.Fprintf(&b, "fuzz: %d inputs, %d parsed, %d lowered; %d expression contexts, %d paired; %d walks (%d refused by the walker); %d subquery handoffs located\n",
		ft.inputs, ft.parsed, ft.lowered, ft.contexts, ft.paired, ft.walks, ft.walkErrs, ft.handoffs)
	b.WriteString(ft.outcomeSummary())
	fams := expr.PortedFamilies()
	sort.Strings(fams)
	for _, fam := range fams {
		fmt.Fprintf(&b, "  family %-18s %d\n", fam, ft.hitsOf(fam))
	}
	for _, u := range ft.unlowered {
		fmt.Fprintf(&b, "  parsed by ANTLR, not lowered: %s\n", u)
	}
	return b.String()
}

// seedFloor is the failure of the floor over the seed corpus: the fuzz must have
// parsed and walked a good part of it.
func (ft *fuzzTally) seedFloor(inputs int) string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.inputs < inputs || ft.parsed < inputs/2 || ft.walks < inputs*2 || ft.handoffs == 0 {
		return fmt.Sprintf("the fuzz ran on nothing: %d inputs (want %d), %d parsed, %d walks, %d subquery handoffs",
			ft.inputs, inputs, ft.parsed, ft.walks, ft.handoffs)
	}
	return ""
}

// stubPlanner answers the subqueries of a walk: it plans nothing, it numbers its
// calls and answers each with a fresh alias.
type stubPlanner struct{ calls int }

func (p *stubPlanner) BuildExists(ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	p.calls++
	return values.NamedCorrelationIdentifier(fmt.Sprintf("q%d", p.calls)),
		values.NewRecordType("", true, []values.Field{{Name: "X", FieldType: values.NullableInt}}), nil
}

func (p *stubPlanner) BuildScalar(ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	p.calls++
	return values.NamedCorrelationIdentifier(fmt.Sprintf("q%d", p.calls)), values.NullableInt, nil
}

// checkFuzzInput walks one statement.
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
	ctxs := exprContexts(root)
	kind := statementKind(root)
	var pairedCtxs []antlrgen.IExpressionContext
	var pairedExprs []ast.Expr
	counted := map[outcomeKey]int{}
	for _, ctx := range ctxs {
		e, outcome := checkLocatorAgainstBridge(t, ctx, sql)
		counted[outcomeKey{outcome, kind}]++
		if msg := unpairedFailure(outcome, kind); msg != "" {
			t.Errorf("an expression context the planner cannot locate: %s\n  context %q\n%s", msg, ctx.GetText(), clip(sql))
		}
		if outcome == Paired {
			pairedCtxs = append(pairedCtxs, ctx)
			pairedExprs = append(pairedExprs, e)
		}
	}
	handoffs := 0
	if lowered {
		handoffs = checkQueryHandoffs(t, root, sql)
	}
	ft.mu.Lock()
	ft.contexts += len(ctxs)
	ft.paired += len(pairedCtxs)
	ft.handoffs += handoffs
	for k, n := range counted {
		ft.outcomes[k] += n
	}
	ft.mu.Unlock()
	if t.Failed() || !lowered {
		return
	}
	if len(pairedCtxs) > maxFuzzWalks {
		pairedCtxs, pairedExprs = pairedCtxs[:maxFuzzWalks], pairedExprs[:maxFuzzWalks]
	}

	Reset()
	Install()
	walks, refused := 0, 0
	for i, ctx := range pairedCtxs {
		e := pairedExprs[i]
		scope := sc.scopeOf(ctx)
		for _, kind := range fuzzKinds {
			r := expr.New(sc.analyzer, scope)
			r.SetASTSubqueryPlanner(&stubPlanner{})
			walks++
			if err := fuzzWalk(r, kind, ctx, e); err != nil {
				refused++
			}
		}
	}
	rep := Snapshot()
	if n := rep.Walks.TotalMismatches(); n != 0 {
		t.Fatalf("%d walks failed the harness's checks on %s:\n%s", n, clip(sql), strings.Join(rep.Walks.Examples, "\n"))
	}
	ft.mu.Lock()
	ft.walks += walks
	ft.walkErrs += refused
	for c, n := range rep.Walks.Hits {
		ft.hits[c] += n
	}
	ft.mu.Unlock()
}

// fuzzWalk walks e, the AST expression of ctx, with the entry point kind names,
// through Observe, in the position the planner walks ctx in.
func fuzzWalk(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) error {
	res := r.Observe(kind, ctx, e, func() expr.WalkResult {
		var out expr.WalkResult
		switch kind {
		case expr.WalkKindPredicate:
			out.Predicate, out.Err = walkPredicateIn(r, ctx, e)
		case expr.WalkKindExpression:
			out.Value, out.Err = r.WalkExpressionAST(e)
		case expr.WalkKindMacroBody:
			out.Value, out.Err = r.WalkMacroBodyAST(e)
		default:
			out.Value, out.Err = r.WalkExpressionForProjectionAST(e)
		}
		return out
	})
	return res.Err
}

// walkPredicateIn is the predicate walk the planner makes of ctx: the expression
// of a WHERE clause may not hold a windowed value, and an operand of NOT, AND
// or OR flattens a one-field record.
func walkPredicateIn(r *expr.Resolver, ctx antlrgen.IExpressionContext, e ast.Expr) (predicates.QueryPredicate, error) {
	if _, where := ctx.GetParent().(antlrgen.IWhereExprContext); where {
		return r.WalkWherePredicateAST(e)
	}
	switch ctx.GetParent().(type) {
	case *antlrgen.NotExpressionContext, *antlrgen.LogicalExpressionContext:
		return r.WalkOperandPredicateAST(e)
	}
	return r.WalkPredicateAST(e)
}

// clip is sql quoted, cut to a readable length.
func clip(sql string) string {
	if len(sql) > 400 {
		sql = sql[:400] + "..."
	}
	return fmt.Sprintf("%q", sql)
}
