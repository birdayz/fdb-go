package planner

import (
	"database/sql/driver"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// The readers of an aggregate that the planner asks of a context of the parse tree (the
// text of an aggregate's operand, the name an ORDER BY aggregate has, whether an expression
// wraps an aggregate, a block's LIMIT and OFFSET) used to read the tree; they read its AST
// now (select_agg_bind.go). The old readers are kept in the tests (select_agg_legacy_test.go
// and the legacy functions of the aggregate extraction): every site of the planner tells
// aggObserver of the context it reads, in every test of this package, and the oracle reads
// the context both ways and requires the same answer.

// aggReaders are the readers the oracle holds to the old ones.
type aggReaders struct {
	limit      func(*antlrgen.SimpleTableContext) (int64, int64, error)
	columnName func(antlrgen.IExpressionContext, string) (string, error)
	harvest    func(antlrgen.IExpressionContext) ([]string, error)
	operand    func(antlrgen.IExpressionContext) (string, error)
}

var aggPlannerReaders = aggReaders{
	limit:      parseLimitClauseAST,
	columnName: columnNameFromCtxAST,
	harvest: func(ctx antlrgen.IExpressionContext) ([]string, error) {
		e, src, err := sourceAST(expr.WalkKindExpression, ctx)
		if err != nil {
			return nil, err
		}
		return harvestedNames(src.harvestAggregatesAST(e)), nil
	},
	operand: aggOperandTextAST,
}

// sameOutcome is "" when two errors are both none or have the same SQLSTATE; withMessage
// also requires the same message.
func sameOutcome(got, want error, withMessage bool) string {
	if (got == nil) != (want == nil) {
		return fmt.Sprintf("error %v against %v", got, want)
	}
	if got == nil {
		return ""
	}
	gc, gm := outcomeOf(got)
	wc, wm := outcomeOf(want)
	if gc != wc || (withMessage && gm != wm) {
		return fmt.Sprintf("error %s %q against %s %q", gc, gm, wc, wm)
	}
	return ""
}

// limitDiffers is "" when the readers agree on the block's LIMIT and OFFSET, and the shapes
// the old reader found.
func (r aggReaders) limitDiffers(st *antlrgen.SimpleTableContext) (string, []string) {
	wl, wo, werr := legacyParseLimitClause(st)
	gl, goff, gerr := r.limit(st)
	shapes := []string{"limit: a block"}
	switch {
	case werr != nil:
		shapes = append(shapes, "limit: an error")
	case wl >= 0 && wo > 0:
		shapes = append(shapes, "limit: a limit and an offset")
	case wl >= 0:
		shapes = append(shapes, "limit: a limit")
	}
	if st.LimitClause() != nil && strings.Contains(st.LimitClause().GetText(), "?") {
		shapes = append(shapes, "limit: a parameter")
	}
	if d := sameOutcome(gerr, werr, true); d != "" {
		return d, shapes
	}
	if gl != wl || goff != wo {
		return fmt.Sprintf("limit %d offset %d against %d, %d", gl, goff, wl, wo), shapes
	}
	return "", shapes
}

// nameDiffers is "" when the readers agree on the name of an expression.
func (r aggReaders) nameDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	const context = "ORDER BY expression"
	want, werr := legacyColumnNameFromExpr(ctx, context)
	got, gerr := r.columnName(ctx, context)
	var shapes []string
	switch {
	case werr != nil && strings.Contains(werr.Error(), "unsupported aggregate function"):
		shapes = append(shapes, "name: an aggregate that is not classified")
	case werr != nil:
		shapes = append(shapes, "name: not a column")
	case strings.HasSuffix(want, ")"):
		shapes = append(shapes, "name: an aggregate")
		if strings.Contains(want, "@") {
			shapes = append(shapes, "name: an aggregate over a pool reference")
		}
		if strings.Contains(want, "IGNORE NULLS") || strings.Contains(want, " LIMIT ") {
			shapes = append(shapes, "name: an ARRAY_AGG with options")
		}
		if strings.Contains(want, "DISTINCT") {
			shapes = append(shapes, "name: a DISTINCT aggregate")
		}
	default:
		shapes = append(shapes, "name: a column")
	}
	// The messages name the type of the node, which is the parse tree's or the AST's.
	if d := sameOutcome(gerr, werr, false); d != "" {
		return d, shapes
	}
	if werr == nil && got != want {
		return fmt.Sprintf("name %q against %q", got, want), shapes
	}
	return "", shapes
}

// harvestDiffers is "" when the readers agree on the aggregates an expression wraps.
func (r aggReaders) harvestDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	var want []string
	for _, ac := range harvestAggregates(ctx) {
		want = append(want, ac.outName)
	}
	got, err := r.harvest(ctx)
	shapes := []string{fmt.Sprintf("harvest: %d aggregates", min(len(want), 2))}
	if err != nil {
		return fmt.Sprintf("error %v", err), shapes
	}
	if !slices.Equal(got, want) {
		return fmt.Sprintf("aggregates %q against %q", got, want), shapes
	}
	return "", shapes
}

// operandDiffers is "" when the readers agree on the text of an aggregate's operand.
func (r aggReaders) operandDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	want := aggOperandCanonicalText(ctx)
	got, err := r.operand(ctx)
	shapes := []string{"operand: an expression"}
	if strings.Contains(want, "@") {
		shapes = append(shapes, "operand: a pool reference")
	}
	if err != nil {
		return fmt.Sprintf("error %v", err), shapes
	}
	if got != want {
		return fmt.Sprintf("operand %q against %q", got, want), shapes
	}
	return "", shapes
}

type aggOracle struct {
	mu         sync.Mutex
	reads      int
	shapes     map[string]int
	mismatches []string
}

var aggJudge = &aggOracle{shapes: map[string]int{}}

func installAggOracle() {
	obs := aggJudge.observe
	aggObserver.Store(&obs)
}

func harvestedNames(cols []astAggCol) []string {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.outName
	}
	return names
}

func (o *aggOracle) observe(site aggSite, tree antlr.Tree, result aggRead) {
	var diff string
	var shapes []string
	var text string
	var r aggReaders
	switch site {
	case siteLimit:
		st := tree.(*antlrgen.SimpleTableContext)
		text = canonicalTextOf(st.LimitClause())
		r.limit = func(*antlrgen.SimpleTableContext) (int64, int64, error) {
			return result.limit, result.offset, result.err
		}
		diff, shapes = r.limitDiffers(st)
	default:
		ctx := tree.(antlrgen.IExpressionContext)
		text = canonicalTextOf(ctx)
		switch site {
		case siteColumnName:
			r.columnName = func(antlrgen.IExpressionContext, string) (string, error) { return result.text, result.err }
			diff, shapes = r.nameDiffers(ctx)
		case siteHarvest:
			diff = wrappedAggregateDiffers(ctx, result.wrapsAggregate)
			shapes = []string{"harvest: tested a cached result"}
		case siteHarvestClassification:
			r.harvest = func(antlrgen.IExpressionContext) ([]string, error) { return harvestedNames(result.harvested), nil }
			diff, shapes = r.harvestDiffers(ctx)
			if diff == "" {
				diff = harvestedFieldsDiffer(ctx, result.harvested)
			}
		case siteOperand:
			r.operand = func(antlrgen.IExpressionContext) (string, error) { return result.text, result.err }
			diff, shapes = r.operandDiffers(ctx)
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reads++
	for _, shape := range shapes {
		o.shapes[shape]++
	}
	if diff != "" {
		o.mismatches = append(o.mismatches, fmt.Sprintf("%s: %s (in %s)", text, diff, rootText(tree)))
	}
}

func wrappedAggregateDiffers(ctx antlrgen.IExpressionContext, got bool) string {
	if want := len(harvestAggregates(ctx)) > 0; got != want {
		return fmt.Sprintf("wraps an aggregate: got %v, want %v", got, want)
	}
	return ""
}

// harvestedFieldsDiffer checks the actual classifying read beyond names and ordering.
func harvestedFieldsDiffer(ctx antlrgen.IExpressionContext, got []astAggCol) string {
	want := harvestAggregates(ctx)
	if len(want) != len(got) {
		return fmt.Sprintf("harvested %d calls, want %d", len(got), len(want))
	}
	state := astStateOf(ctx)
	if len(want) > 0 && state == nil {
		return "the expressions have no AST state"
	}
	for i, w := range want {
		g := got[i]
		var arg ast.Expr
		if w.aggExpr != nil {
			arg = pairedExpr(state, w.aggExpr)
		}
		if state.exprOf(w.aggCall) != g.call || w.outName != g.outName || w.aggFunc != g.funcName ||
			w.aggArg != g.argCol || w.aggOperand != g.argOperand || w.aggDistinct != g.distinct ||
			w.aggArgQualified != g.argQualified || w.aggArgBare != g.argBare || w.aggArgQualifier != g.argQualifier ||
			!slices.Equal(w.aggArgSegs, g.argSegs) || w.aggIgnoreNulls != g.ignoreNulls || w.aggLimit != g.limit ||
			arg != g.argExpr || len(w.aggOrderBy) != len(g.orderBy) {
			return fmt.Sprintf("aggregate %d (%s): extracted fields differ", i, w.outName)
		}
		for j, e := range w.aggOrderBy {
			if pairedExpr(state, e) != g.orderBy[j] {
				return fmt.Sprintf("aggregate %d (%s): ORDER BY operand %d differs", i, w.outName, j)
			}
		}
	}
	return ""
}

// rootText is the text of the tree tree is in, shortened.
func rootText(tree antlr.Tree) string {
	for p := tree.GetParent(); p != nil; p = tree.GetParent() {
		tree = p
	}
	text := canonicalTextOf(tree)
	if len(text) > 200 {
		text = text[:200] + "..."
	}
	return text
}

// Count actual planner reads, not calls to legacy readers or standalone inspector tests.
// Each floor leaves headroom below the whole binary's observed coverage.
var aggOracleFloors = struct {
	reads  int
	shapes map[string]int
}{
	reads: 150000,
	shapes: map[string]int{
		"harvest: 0 aggregates":                     15000,
		"harvest: 1 aggregates":                     1470,
		"harvest: 2 aggregates":                     235,
		"harvest: tested a cached result":           3200,
		"limit: a block":                            105000,
		"limit: a limit":                            2900,
		"limit: a limit and an offset":              600,
		"limit: a parameter":                        820,
		"limit: an error":                           550,
		"name: a DISTINCT aggregate":                80,
		"name: a column":                            9300,
		"name: an ARRAY_AGG with options":           110,
		"name: an aggregate":                        5400,
		"name: an aggregate over a pool reference":  470,
		"name: an aggregate that is not classified": 55,
		"name: not a column":                        3000,
		"operand: a pool reference":                 1250,
		"operand: an expression":                    5500,
	},
}

// assertAggOracle reports where the oracle and the readers parted, and, when the whole
// suite ran, whether the oracle judged every kind of read.
func assertAggOracle(w io.Writer) bool {
	aggJudge.mu.Lock()
	defer aggJudge.mu.Unlock()
	shown := map[string]bool{}
	for _, m := range aggJudge.mismatches {
		_, diff, _ := strings.Cut(m, ": ")
		if len(shown) >= 10 || shown[diff] {
			continue
		}
		shown[diff] = true
		fmt.Fprintf(w, "aggregate oracle: %s\n", m)
	}
	failed := len(aggJudge.mismatches) > 0
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "aggregate oracle: population floors NOT checked (-test.run=%q narrowed the corpus); %d reads, %d mismatches\n",
			f.Value.String(), aggJudge.reads, len(aggJudge.mismatches))
		return failed
	}
	fl := aggOracleFloors
	if aggJudge.reads < fl.reads {
		fmt.Fprintf(w, "aggregate oracle: %d reads, want at least %d\n", aggJudge.reads, fl.reads)
		failed = true
	}
	for shape, want := range fl.shapes {
		if got := aggJudge.shapes[shape]; got < want {
			fmt.Fprintf(w, "aggregate oracle: %d of %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
	fmt.Fprintf(w, "aggregate oracle: %d reads, shapes %v, %d mismatches\n", aggJudge.reads, aggJudge.shapes, len(aggJudge.mismatches))
	return failed
}

// firstOf is the first node of type T of the tree, in source order.
func firstOf[T antlr.Tree](tree antlr.Tree) (T, bool) {
	if t, ok := tree.(T); ok {
		return t, true
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		if t, ok := firstOf[T](tree.GetChild(i)); ok {
			return t, true
		}
	}
	var zero T
	return zero, false
}

func parsedBlock(t *testing.T, sql string) *antlrgen.SimpleTableContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	st, ok := firstOf[*antlrgen.SimpleTableContext](root)
	if !ok {
		t.Fatalf("%s: no block", sql)
	}
	return st
}

// orderByExpr is the expression of the first ORDER BY item of sql.
func orderByExpr(t *testing.T, sql string) antlrgen.IExpressionContext {
	t.Helper()
	ob := parsedBlock(t, sql).OrderByClause()
	if ob == nil {
		t.Fatalf("%s: no ORDER BY", sql)
	}
	return ob.AllOrderByExpression()[0].Expression()
}

// The oracle is no vacuous comparison: a reader that reads another LIMIT, name, aggregate
// or operand, or fails, is reported, and the real readers are not.
func TestAggOracleSeesADisagreement(t *testing.T) {
	t.Parallel()
	real := aggPlannerReaders

	limitSQL := "SELECT f FROM w LIMIT 5 OFFSET 2"
	st := parsedBlock(t, limitSQL)
	if d, _ := real.limitDiffers(st); d != "" {
		t.Fatalf("the real reader was reported as a disagreement: %s", d)
	}
	bad := "SELECT f FROM w LIMIT 1.5"
	badSt := parsedBlock(t, bad)
	if d, _ := real.limitDiffers(badSt); d != "" {
		t.Fatalf("the real reader was reported on a fault: %s", d)
	}
	for name, mutate := range map[string]func(r *aggReaders){
		"another limit": func(r *aggReaders) {
			r.limit = func(s *antlrgen.SimpleTableContext) (int64, int64, error) {
				l, o, e := real.limit(s)
				return l + 1, o, e
			}
		},
		"another offset": func(r *aggReaders) {
			r.limit = func(s *antlrgen.SimpleTableContext) (int64, int64, error) { l, _, e := real.limit(s); return l, 0, e }
		},
		"a failure": func(r *aggReaders) {
			r.limit = func(*antlrgen.SimpleTableContext) (int64, int64, error) { return -1, 0, fmt.Errorf("x") }
		},
	} {
		r := real
		mutate(&r)
		if d, _ := r.limitDiffers(st); d == "" {
			t.Errorf("%s was not reported", name)
		}
	}
	r := real
	r.limit = func(*antlrgen.SimpleTableContext) (int64, int64, error) { return -1, 0, nil }
	if d, _ := r.limitDiffers(badSt); d == "" {
		t.Error("a LIMIT that read as none, where the old reader failed, was not reported")
	}

	agg := orderByExpr(t, "SELECT f FROM w GROUP BY f ORDER BY SUM(g + 1)")
	if d, shapes := real.nameDiffers(agg); d != "" || !slices.Contains(shapes, "name: an aggregate") {
		t.Fatalf("the real reader: %q, %v", d, shapes)
	}
	for name, mutate := range map[string]func(r *aggReaders){
		"another name": func(r *aggReaders) {
			r.columnName = func(c antlrgen.IExpressionContext, s string) (string, error) { return "SUM(G)", nil }
		},
		"a failure": func(r *aggReaders) {
			r.columnName = func(antlrgen.IExpressionContext, string) (string, error) { return "", fmt.Errorf("x") }
		},
	} {
		r := real
		mutate(&r)
		if d, _ := r.nameDiffers(agg); d == "" {
			t.Errorf("%s was not reported", name)
		}
	}

	wrapped := orderByExpr(t, "SELECT f FROM w GROUP BY f ORDER BY SUM(g) + COUNT(*)")
	if d, shapes := real.harvestDiffers(wrapped); d != "" || !slices.Contains(shapes, "harvest: 2 aggregates") {
		t.Fatalf("the real reader: %q, %v", d, shapes)
	}
	for name, mutate := range map[string]func(r *aggReaders){
		"a dropped aggregate": func(r *aggReaders) {
			r.harvest = func(c antlrgen.IExpressionContext) ([]string, error) { n, e := real.harvest(c); return n[:1], e }
		},
		"another order": func(r *aggReaders) {
			r.harvest = func(c antlrgen.IExpressionContext) ([]string, error) {
				n, e := real.harvest(c)
				slices.Reverse(n)
				return n, e
			}
		},
		"a failure": func(r *aggReaders) {
			r.harvest = func(antlrgen.IExpressionContext) ([]string, error) { return nil, fmt.Errorf("x") }
		},
	} {
		r := real
		mutate(&r)
		if d, _ := r.harvestDiffers(wrapped); d == "" {
			t.Errorf("%s was not reported", name)
		}
	}

	awf, ok := firstOf[*antlrgen.AggregateWindowedFunctionContext](parsedBlock(t, "SELECT SUM(g + 1) FROM w"))
	if !ok {
		t.Fatal("no aggregate")
	}
	operand := awf.FunctionArg().Expression()
	if d, _ := real.operandDiffers(operand); d != "" {
		t.Fatalf("the real reader was reported as a disagreement: %s", d)
	}
	for name, mutate := range map[string]func(r *aggReaders){
		"another text": func(r *aggReaders) {
			r.operand = func(c antlrgen.IExpressionContext) (string, error) { s, e := real.operand(c); return s + " ", e }
		},
		"a failure": func(r *aggReaders) {
			r.operand = func(antlrgen.IExpressionContext) (string, error) { return "", fmt.Errorf("x") }
		},
	} {
		r := real
		mutate(&r)
		if d, _ := r.operandDiffers(operand); d == "" {
			t.Errorf("%s was not reported", name)
		}
	}
}

// Both binding sites must use byte offsets, including after non-ASCII text, and a bad
// OFFSET cannot discard the already-resolved LIMIT in the reader's answer.
func TestAggregateLimitReadsBoundAtoms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		offset   any
		want     int64
		wantCode string
	}{
		{"nonnegative", int64(2), 2, ""},
		{"negative", int64(-1), 0, "42601"},
		{"not an integer", "2", 0, "42601"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := parsedBlock(t, "SELECT 'café' FROM w LIMIT ? OFFSET ?")
			release, err := bindStatementParameters(st, []driver.NamedValue{{Ordinal: 1, Value: int64(7)}, {Ordinal: 2, Value: tc.offset}})
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			lim, off, err := parseLimitClause(st)
			if code, _ := outcomeOf(err); lim != 7 || off != tc.want || code != tc.wantCode {
				t.Errorf("LIMIT/OFFSET = (%d, %d, %s), want (7, %d, %s)", lim, off, code, tc.want, tc.wantCode)
			}
		})
	}
}

func TestAggOracleObservesActualHarvest(t *testing.T) {
	t.Parallel()
	ctx := orderByExpr(t, "SELECT f FROM w GROUP BY f ORDER BY COUNT(*) + ARRAY_AGG(g IGNORE NULLS ORDER BY f LIMIT 2)")
	e, src, err := sourceAST(expr.WalkKindExpression, ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := src.harvestAggregatesAST(e)
	if len(got) != 2 || !got[1].ignoreNulls || got[1].limit != 2 || len(got[1].orderBy) != 1 {
		t.Fatalf("harvest did not exercise the ARRAY_AGG options: %+v", got)
	}
	o := &aggOracle{shapes: map[string]int{}}
	o.observe(siteHarvestClassification, ctx, aggRead{harvested: got})
	o.observe(siteHarvest, ctx, aggRead{wrapsAggregate: true})
	if len(o.mismatches) != 0 {
		t.Fatalf("the real read was reported: %v", o.mismatches)
	}
	got[1].ignoreNulls = false
	o.observe(siteHarvestClassification, ctx, aggRead{harvested: got})
	o.observe(siteHarvest, ctx, aggRead{wrapsAggregate: false})
	if len(o.mismatches) != 2 {
		t.Errorf("mutations to harvested options and the cached decision: %v", o.mismatches)
	}
}

// Two errors agree when both are none or have the code; with another code, or one of them
// none, they do not.
func TestAggOracleComparesErrors(t *testing.T) {
	t.Parallel()
	a, b := fmt.Errorf("a"), fmt.Errorf("b")
	if sameOutcome(nil, nil, true) != "" || sameOutcome(a, a, true) != "" {
		t.Error("equal outcomes were reported")
	}
	if sameOutcome(a, nil, false) == "" || sameOutcome(nil, a, false) == "" {
		t.Error("an error against none was not reported")
	}
	if sameOutcome(a, b, true) == "" {
		t.Error("two messages were not told apart")
	}
	if sameOutcome(a, b, false) != "" {
		t.Error("two errors of one code were told apart without the message")
	}
}

// The oracle is the tests': the planner reads the observer only at its sites, so it is never
// stored, swapped or read anywhere else.
func TestOnlyTheAggregateReadersReadTheObserver(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatalf("read planner sources: %v", err)
	}
	var uses []observerUse
	files := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := fs.ReadFile(plannerSources, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		files++
		found, err := scanUsesOf("aggObserver", e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		uses = append(uses, found...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	want := []observerUse{
		{"select_agg_bind.go", "<package>", "decl"},
		{"select_agg_bind.go", "tapAgg", "Load"},
	}
	if !slices.Equal(sortedUses(uses), sortedUses(want)) {
		t.Errorf("production source uses aggObserver as %v, want only %v", uses, want)
	}
}
