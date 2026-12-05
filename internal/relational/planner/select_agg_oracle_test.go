package planner

import (
	"bytes"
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

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
)

// The live oracle compares tapped results with the legacy parse-tree readers: LIMIT/OFFSET,
// ORDER BY names via columnNameFromExpr, SELECT-list harvests and the ungrouped-list check
// of their cached flag, and cached non-bare operands in aggColOperandText before its fallback.
// Direct AST reads do not enter these counts. The standalone AST inspector tests compare
// names, harvests and operand rendering independently; the classification and sort-slot
// tests check planner outcomes, including HAVING/ORDER BY harvests and GROUP BY alias rewrites.

// aggReaders are the readers the oracle holds to the old ones.
type aggReaders struct {
	limit      func(*antlrgen.SimpleTableContext) (int64, int64, error)
	columnName func(antlrgen.IExpressionContext, string) (string, error)
	harvest    func(antlrgen.IExpressionContext) ([]astAggCol, error)
	operand    func(antlrgen.IExpressionContext) (string, error)
}

var aggPlannerReaders = aggReaders{
	limit:      parseLimitClauseAST,
	columnName: columnNameFromCtxAST,
	harvest: func(ctx antlrgen.IExpressionContext) ([]astAggCol, error) {
		e, src, err := sourceAST(expr.WalkKindExpression, ctx)
		if err != nil {
			return nil, err
		}
		return src.harvestAggregatesAST(e), nil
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
	if lc := st.LimitClause(); lc != nil && (isLimitParameter(lc.GetLimit()) || isLimitParameter(lc.GetOffset())) {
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

func isLimitParameter(atom antlrgen.ILimitClauseAtomContext) bool {
	return atom != nil && atom.PreparedStatementParameter() != nil
}

// nameDiffers is "" when the readers agree on the name of an expression.
func (r aggReaders) nameDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	const context = "ORDER BY expression"
	want, werr := legacyColumnNameFromExpr(ctx, context)
	got, gerr := r.columnName(ctx, context)
	shapes := aggNameShapes(ctx, werr)
	// The messages name the type of the node, which is the parse tree's or the AST's.
	if d := sameOutcome(gerr, werr, false); d != "" {
		return d, shapes
	}
	if werr == nil && got != want {
		return fmt.Sprintf("name %q against %q", got, want), shapes
	}
	return "", shapes
}

// aggNameShapes counts authored shapes, not words that may occur in names or literals.
func aggNameShapes(ctx antlrgen.IExpressionContext, legacyErr error) []string {
	atom := unpredicatedAtom(ctx)
	if _, ok := atom.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
		return []string{"name: a column"}
	}
	fn, ok := atom.(*antlrgen.FunctionCallExpressionAtomContext)
	if !ok {
		return []string{"name: not a column"}
	}
	agg, ok := fn.FunctionCall().(*antlrgen.AggregateFunctionCallContext)
	if !ok {
		return []string{"name: not a column"}
	}
	call, ok := agg.AggregateWindowedFunction().(*antlrgen.AggregateWindowedFunctionContext)
	if !ok {
		return []string{"name: not a column"}
	}
	if legacyErr != nil {
		return []string{"name: an aggregate that is not classified"}
	}
	shapes := []string{"name: an aggregate"}
	arg := call.FunctionArg()
	if args := call.FunctionArgs(); arg == nil && args != nil && len(args.AllFunctionArg()) > 0 {
		arg = args.FunctionArg(0)
	}
	if arg != nil && hasAggPoolReference(arg.Expression()) {
		shapes = append(shapes, "name: an aggregate over a pool reference")
	}
	if call.ARRAY_AGG() != nil {
		// Only options that contribute to the output name enter this bucket.
		if ignore, limit, err := arrayAggOptions(call); err == nil && (ignore || limit != values.ArrayAggNoLimit) {
			shapes = append(shapes, "name: an ARRAY_AGG with options")
		}
	}
	if call.DISTINCT() != nil {
		shapes = append(shapes, "name: a DISTINCT aggregate")
	}
	return shapes
}

func hasAggPoolReference(ctx antlrgen.IExpressionContext) bool {
	if ctx == nil {
		return false
	}
	if s := astStateOf(ctx); s == nil || s.table() == nil {
		return false
	}
	var visit func(antlr.Tree) bool
	visit = func(tree antlr.Tree) bool {
		switch n := tree.(type) {
		case antlrgen.IConstantContext, *antlrgen.PreparedStatementParameterContext:
			v, _ := boundValueOf(n, n.(antlr.ParserRuleContext).GetStart())
			_, pooled := v.(*values.ConstantObjectValue)
			if pooled {
				return true
			}
		}
		for i := range tree.GetChildCount() {
			if visit(tree.GetChild(i)) {
				return true
			}
		}
		return false
	}
	return visit(ctx)
}

// harvestDiffers is "" when the readers agree on the extracted fields and order.
func (r aggReaders) harvestDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	want := harvestAggregates(ctx)
	got, err := r.harvest(ctx)
	shapes := []string{fmt.Sprintf("harvest: %d aggregates", min(len(want), 2))}
	if err != nil {
		return fmt.Sprintf("error %v", err), shapes
	}
	state := astStateOf(ctx)
	diff := harvestedFieldsDiffer(want, got, func(ctx antlr.ParserRuleContext) ast.Expr {
		if state == nil {
			return nil
		}
		return pairedExpr(state, ctx)
	})
	return diff, shapes
}

// operandDiffers is "" when the readers agree on the text of an aggregate's operand.
func (r aggReaders) operandDiffers(ctx antlrgen.IExpressionContext) (string, []string) {
	want := aggOperandCanonicalText(ctx)
	got, err := r.operand(ctx)
	shapes := []string{"operand: an expression"}
	if hasAggPoolReference(ctx) {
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
	injected   int
	shapes     map[string]int
	mismatches []string
}

var aggJudge = &aggOracle{shapes: map[string]int{}}

func installAggOracle() {
	obs := aggJudge.observe
	aggObserver.Store(&obs)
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
	case siteColumnName, siteHarvest, siteHarvestClassification, siteOperand:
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
			r.harvest = func(antlrgen.IExpressionContext) ([]astAggCol, error) { return result.harvested, result.err }
			diff, shapes = r.harvestDiffers(ctx)
		case siteOperand:
			r.operand = func(antlrgen.IExpressionContext) (string, error) { return result.text, result.err }
			diff, shapes = r.operandDiffers(ctx)
		}
	default:
		o.mu.Lock()
		defer o.mu.Unlock()
		o.mismatches = append(o.mismatches, fmt.Sprintf("unknown aggregate oracle site %d", site))
		return
	}
	injected := diff != "" && isInjectedAggPairingFault(site, tree, result.err)
	o.mu.Lock()
	defer o.mu.Unlock()
	if injected {
		o.injected++
		return
	}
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

// harvestedFieldsDiffer is shared by the live oracle and the standalone inspector.
func harvestedFieldsDiffer(want []aggSelectCol, got []astAggCol, pair func(antlr.ParserRuleContext) ast.Expr) string {
	if len(want) != len(got) {
		return fmt.Sprintf("harvested %d calls, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.call == nil || pair(w.aggCall) != g.call || w.outName != g.outName || w.aggFunc != g.funcName ||
			w.aggArg != g.argCol || w.aggOperand != g.argOperand || w.aggDistinct != g.distinct ||
			w.aggArgQualified != g.argQualified || w.aggArgBare != g.argBare || w.aggArgQualifier != g.argQualifier ||
			!slices.Equal(w.aggArgSegs, g.argSegs) || w.aggIgnoreNulls != g.ignoreNulls || w.aggLimit != g.limit ||
			!sameHarvestedExpr(w.aggExpr, g.argExpr, pair) || len(w.aggOrderBy) != len(g.orderBy) {
			return fmt.Sprintf("aggregate %d (%s): extracted fields differ", i, w.outName)
		}
		for j, e := range w.aggOrderBy {
			if !sameHarvestedExpr(e, g.orderBy[j], pair) {
				return fmt.Sprintf("aggregate %d (%s): ORDER BY operand %d differs", i, w.outName, j)
			}
		}
	}
	return ""
}

func sameHarvestedExpr(ctx antlrgen.IExpressionContext, got ast.Expr, pair func(antlr.ParserRuleContext) ast.Expr) bool {
	if ctx == nil || got == nil {
		return ctx == nil && got == nil
	}
	return pair(ctx) == got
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

type aggFloors struct {
	reads  int
	shapes map[string]int
}

// Count actual planner reads, not calls to legacy readers or standalone inspector tests.
// Each floor leaves headroom below the whole binary's observed coverage.
var aggOracleFloors = aggFloors{
	reads: 104204,
	shapes: map[string]int{
		"harvest: 0 aggregates":                     15000,
		"harvest: 1 aggregates":                     1470,
		"harvest: 2 aggregates":                     235,
		"harvest: tested a cached result":           3200,
		"limit: a block":                            60128,
		"limit: a limit":                            1578,
		"limit: a limit and an offset":              328,
		"limit: a parameter":                        474,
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
	var runFilter string
	if f := flag.Lookup("test.run"); f != nil {
		runFilter = f.Value.String()
	}
	return aggJudge.report(w, runFilter, aggOracleFloors)
}

func (o *aggOracle) report(w io.Writer, runFilter string, fl aggFloors) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	shown := map[string]bool{}
	for _, m := range o.mismatches {
		_, diff, _ := strings.Cut(m, ": ")
		if len(shown) >= 10 || shown[diff] {
			continue
		}
		shown[diff] = true
		fmt.Fprintf(w, "aggregate oracle: %s\n", m)
	}
	failed := len(o.mismatches) > 0
	fmt.Fprintf(w, "aggregate oracle: %d reads, shapes %v, %d mismatches; %d intentional pairing faults excluded\n",
		o.reads, o.shapes, len(o.mismatches), o.injected)
	if runFilter != "" {
		fmt.Fprintf(w, "aggregate oracle: population floors NOT checked (-test.run=%q narrowed the corpus)\n", runFilter)
		return failed
	}
	if o.reads == 0 {
		fmt.Fprintln(w, "aggregate oracle: empty observation population")
		failed = true
	} else if o.reads < fl.reads {
		fmt.Fprintf(w, "aggregate oracle: %d reads, want at least %d\n", o.reads, fl.reads)
		failed = true
	}
	for shape, want := range fl.shapes {
		if got := o.shapes[shape]; got < want {
			fmt.Fprintf(w, "aggregate oracle: %d of %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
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
			r.harvest = func(c antlrgen.IExpressionContext) ([]astAggCol, error) { n, e := real.harvest(c); return n[:1], e }
		},
		"another order": func(r *aggReaders) {
			r.harvest = func(c antlrgen.IExpressionContext) ([]astAggCol, error) {
				n, e := real.harvest(c)
				slices.Reverse(n)
				return n, e
			}
		},
		"a failure": func(r *aggReaders) {
			r.harvest = func(antlrgen.IExpressionContext) ([]astAggCol, error) { return nil, fmt.Errorf("x") }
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
	a := api.NewError(api.ErrCodeUnsupportedOperation, "a")
	b := api.NewError(api.ErrCodeUnsupportedOperation, "b")
	c := api.NewError(api.ErrCodeSyntaxError, "a")
	if sameOutcome(nil, nil, true) != "" || sameOutcome(a, a, true) != "" {
		t.Error("equal outcomes were reported")
	}
	if sameOutcome(a, nil, false) == "" || sameOutcome(nil, a, false) == "" {
		t.Error("an error against none was not reported")
	}
	if sameOutcome(a, b, true) == "" {
		t.Error("two messages were not told apart")
	}
	if sameOutcome(a, c, false) == "" {
		t.Error("two SQLSTATEs with the same message were not told apart")
	}
	if sameOutcome(a, b, false) != "" {
		t.Error("two errors of one code were told apart without the message")
	}
}

func TestAggOracleLimitShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		clause string
		args   []driver.NamedValue
		want   []string
	}{
		{"", nil, nil},
		{" LIMIT 0", nil, []string{"limit: a limit"}},
		{" LIMIT 1.5", nil, []string{"limit: an error"}},
		{" LIMIT ?", nil, []string{"limit: an error", "limit: a parameter"}},
		{" LIMIT $n", []driver.NamedValue{{Name: "n", Value: int64(7)}}, []string{"limit: a limit", "limit: a parameter"}},
		{" LIMIT 7 OFFSET ?n", []driver.NamedValue{{Name: "n", Value: int64(2)}}, []string{"limit: a limit and an offset", "limit: a parameter"}},
	} {
		t.Run(tc.clause, func(t *testing.T) {
			t.Parallel()
			st := parsedBlock(t, "SELECT '$n?' FROM w"+tc.clause)
			if tc.args != nil {
				release, err := bindStatementParameters(st, tc.args)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			want := append([]string{"limit: a block"}, tc.want...)
			if diff, got := aggPlannerReaders.limitDiffers(st); diff != "" || !slices.Equal(got, want) {
				t.Errorf("diff=%q, LIMIT shapes %q, want %q", diff, got, want)
			}
		})
	}
}

func TestAggOracleNameShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		order string
		want  []string
	}{
		{`"DISTINCT @pool IGNORE NULLS LIMIT 5)"`, []string{"name: a column"}},
		{"f + 1", []string{"name: not a column"}},
		{"f IS NULL", []string{"name: not a column"}},
		{"ABS(f)", []string{"name: not a column"}},
		{"STDDEV(g)", []string{"name: an aggregate that is not classified"}},
		{`ARRAY_AGG("DISTINCT @pool IGNORE NULLS LIMIT 5")`, []string{"name: an aggregate"}},
		{"ARRAY_AGG(g ORDER BY f)", []string{"name: an aggregate"}},
		{"ARRAY_AGG(g IGNORE NULLS)", []string{"name: an aggregate", "name: an ARRAY_AGG with options"}},
		{"ARRAY_AGG(g LIMIT 2)", []string{"name: an aggregate", "name: an ARRAY_AGG with options"}},
		{"COUNT(DISTINCT g)", []string{"name: an aggregate", "name: a DISTINCT aggregate"}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			t.Parallel()
			ctx := orderByExpr(t, "SELECT f FROM w GROUP BY f ORDER BY "+tc.order)
			if diff, got := aggPlannerReaders.nameDiffers(ctx); diff != "" || !slices.Equal(got, tc.want) {
				t.Errorf("diff=%q, name shapes %q, want %q", diff, got, tc.want)
			}
		})
	}
}

func TestAggOraclePoolShapes(t *testing.T) {
	t.Parallel()
	plain := &values.ConstantValue{Value: int64(7), Typ: values.NotNullInt}
	ref := &values.ConstantObjectValue{ConstantID: "test"}
	for _, tc := range []struct {
		arg  string
		bind values.Value
		pool bool
	}{
		{"'@DISTINCT IGNORE NULLS LIMIT 5'", nil, false},
		{`"@column" + 1`, plain, false},
		{"$unbound", nil, false},
		{"$ordinary", plain, false},
		{"$pooled", ref, true},
		{"1", ref, true},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			t.Parallel()
			ctx := orderByExpr(t, "SELECT f FROM w GROUP BY f ORDER BY SUM("+tc.arg+")")
			call, ok := firstOf[*antlrgen.AggregateWindowedFunctionContext](ctx)
			if !ok {
				t.Fatal("no aggregate call")
			}
			arg := call.FunctionArg().Expression()
			if tc.bind != nil {
				sites := collectContexts(arg).consts
				if len(sites) != 1 {
					t.Fatalf("got %d bindable sites, want 1", len(sites))
				}
				// These fixtures are ASCII, so the token and byte offsets coincide.
				table := expr.NewBindings(nil, nil, nil)
				table.Bind(expr.Binding{Offset: sites[0].GetStart().GetStart(), Value: tc.bind})
				defer useTable(ctx, table)()
			}
			wantName, wantOperand := []string{"name: an aggregate"}, []string{"operand: an expression"}
			if tc.pool {
				wantName = append(wantName, "name: an aggregate over a pool reference")
				wantOperand = append(wantOperand, "operand: a pool reference")
			}
			if diff, got := aggPlannerReaders.nameDiffers(ctx); diff != "" || !slices.Equal(got, wantName) {
				t.Errorf("diff=%q, name shapes %q, want %q", diff, got, wantName)
			}
			if diff, got := aggPlannerReaders.operandDiffers(arg); diff != "" || !slices.Equal(got, wantOperand) {
				t.Errorf("diff=%q, operand shapes %q, want %q", diff, got, wantOperand)
			}
		})
	}
}

func TestAggOraclePopulation(t *testing.T) {
	t.Parallel()
	fl := aggFloors{reads: 2, shapes: map[string]int{"name: a column": 1}}
	for _, tc := range []struct {
		name    string
		reads   int
		columns int
		filter  string
		want    string
		fails   bool
	}{
		{name: "empty", want: "empty observation population", fails: true},
		{name: "too few reads", reads: 1, columns: 1, want: "1 reads, want at least 2", fails: true},
		{name: "missing shape", reads: 2, want: "0 of name: a column, want at least 1", fails: true},
		{name: "enough reads", reads: 2, columns: 1, want: "0 mismatches"},
		{name: "narrowed", filter: "TestAggOraclePopulation", want: "population floors NOT checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := &aggOracle{reads: tc.reads, shapes: map[string]int{"name: a column": tc.columns}}
			var w bytes.Buffer
			if failed := o.report(&w, tc.filter, fl); failed != tc.fails || !strings.Contains(w.String(), tc.want) {
				t.Fatalf("failed=%v, report %q; want failed=%v and %q", failed, w.String(), tc.fails, tc.want)
			}
		})
	}
}

func TestAggOracleRejectsUnknownSite(t *testing.T) {
	t.Parallel()
	o := &aggOracle{}
	o.observe(aggSite(255), nil, aggRead{})
	if o.reads != 0 || len(o.shapes) != 0 || o.injected != 0 {
		t.Fatalf("unknown site contaminated the population: %d reads, %v shapes, %d injections", o.reads, o.shapes, o.injected)
	}
	var w bytes.Buffer
	if !o.report(&w, "TestAggOracleRejectsUnknownSite", aggOracleFloors) || !strings.Contains(w.String(), "unknown aggregate oracle site 255") {
		t.Errorf("narrowed report did not reject unknown site: %s", w.String())
	}
}

func TestAggOracleExcludesAnObservedPairingFault(t *testing.T) {
	t.Parallel()
	_, st, doc := privateAggBlock(t, "SELECT 1 LIMIT 5 OFFSET 2")
	if limit, offset, err := parseLimitClauseAST(st); err != nil || limit != 5 || offset != 2 {
		t.Fatalf("paired LIMIT/OFFSET: got (%d, %d, %v), want (5, 2, nil)", limit, offset, err)
	}
	span, ok := spanOfCtx(st)
	if !ok || doc.queries[span] == nil {
		t.Fatal("the SELECT block was not paired before injection")
	}
	delete(doc.queries, span)
	registerAggPairingFault(t, siteLimit, st, st)
	limit, offset, err := parseLimitClauseAST(st)
	requireNoAST(t, "observed LIMIT without a paired block", err)

	o := &aggOracle{shapes: map[string]int{}}
	o.observe(siteLimit, st, aggRead{limit: limit, offset: offset, err: err})
	if o.injected != 1 || o.reads != 0 || len(o.shapes) != 0 || len(o.mismatches) != 0 {
		t.Fatalf("injected fault observed as %d exclusions, %d reads, %v shapes, %v mismatches", o.injected, o.reads, o.shapes, o.mismatches)
	}
	var w bytes.Buffer
	fl := aggFloors{reads: 1, shapes: map[string]int{"limit: a block": 1}}
	if !o.report(&w, "", fl) || !strings.Contains(w.String(), "empty observation population") ||
		!strings.Contains(w.String(), "1 intentional pairing faults excluded") {
		t.Errorf("only an injected fault must leave the population empty: %s", w.String())
	}
}

func TestAggOracleRejectsUnregisteredPairingFault(t *testing.T) {
	t.Parallel()
	ctx := orderByExpr(t, "SELECT f FROM w ORDER BY f")
	o := &aggOracle{shapes: map[string]int{}}
	o.observe(siteColumnName, ctx, aggRead{err: errNoAST("an expression")})
	if o.injected != 0 || o.reads != 1 || len(o.mismatches) != 1 {
		t.Fatalf("unregistered fault observed as %d reads, %d injected faults, %v mismatches", o.reads, o.injected, o.mismatches)
	}
	var w bytes.Buffer
	if !o.report(&w, "TestAggOracleRejectsUnregisteredPairingFault", aggOracleFloors) {
		t.Errorf("narrowed report accepted an unregistered fault: %s", w.String())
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
