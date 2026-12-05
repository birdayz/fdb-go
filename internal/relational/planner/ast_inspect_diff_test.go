package planner

// Differential test of the AST-native planner inspectors (ast_inspect_*.go)
// against their ANTLR counterparts. For every statement the ANTLR parser and
// the AST both accept, each expression context, aggregate call, SELECT element
// and SELECT block is paired with its AST node through the exprshadow bridge,
// and every inspector must give the answer its ANTLR counterpart gives, by
// exact equality of strings, tuples and structs. Statements are checked in two
// ways: as parsed, and with every constant bound to a pool reference (or, for
// every fourth, to a plain value that must not be substituted), which is what
// the operand text of an aggregate reads. Expression fragments (the shape of
// the synthesized USING ON text and of the re-parsed texts) are paired through
// the bridge by their own text.

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	api "fdb.dev/internal/relational/relapi"
)

// astInspectors are the AST inspectors under test. The mutation checks swap
// one for a deliberately wrong version.
type astInspectors struct {
	isBare   func(ast.Expr) bool
	split    func(ast.Expr) (string, string, bool, []string)
	position func(ast.Expr) (int64, bool)
	walkSub  func(ast.Expr, func(ast.QueryExpr))
	extract  func(astSource, *ast.FuncCallExpr) (awfFields, bool)
	harvest  func(ast.Expr, func(ast.QualifiedName) bool) []string
	nested   func(ast.Node) bool
	alias    func(ast.Expr, *selectQuery) (bool, int)
}

func realInspectors() astInspectors {
	return astInspectors{
		isBare:   exprIsBareColumnRefAST,
		split:    splitColumnRefAST,
		position: selectListPositionAST,
		walkSub:  walkScalarSubqueriesAST,
		extract:  astSource.extractAwfFieldsAST,
		harvest:  harvestLocalBareColumnRefsOutsideSubqueriesAST,
		nested:   hasNestedAggregateAST,
		alias: func(e ast.Expr, sq *selectQuery) (bool, int) {
			return orderByOutputAliasBindingAST(e, sq, nil)
		},
	}
}

type inspectReport struct {
	statements, skipped, fragments, fragmentsRejected int
	unpaired                                          map[string]int
	hits                                              map[string]int
	seen                                              map[string]bool // fragment texts already checked
	unpairedSamples                                   []string
	failures                                          []string
}

func newInspectReport() *inspectReport {
	return &inspectReport{unpaired: map[string]int{}, hits: map[string]int{}, seen: map[string]bool{}}
}

func (r *inspectReport) hit(inspector, outcome string) { r.hits[inspector+": "+outcome]++ }

func (r *inspectReport) fail(sql, format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...)+"\n  sql: "+sql)
}

func (r *inspectReport) log(t *testing.T, name string) {
	t.Helper()
	t.Logf("%s: %d statements checked (%d skipped: rejected by a parser), %d expression fragments (%d rejected by the fragment parser)",
		name, r.statements, r.skipped, r.fragments, r.fragmentsRejected)
	for _, m := range []map[string]int{r.unpaired, r.hits} {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.Logf("%s: %s x%d", name, k, m[k])
		}
	}
	for _, s := range r.unpairedSamples {
		t.Logf("%s: unpaired sample: %s", name, s)
	}
	if n := len(r.failures); n > 0 {
		t.Fatalf("%s: %d mismatches (first %d):\n%s", name, n, min(n, 10), strings.Join(r.failures[:min(n, 10)], "\n"))
	}
}

// textInfo is everything the checks need about one exact text.
type textInfo struct {
	text string
	br   *exprshadow.Bridge
	offs []int // code point index -> byte offset
	src  astSource
}

func newTextInfo(text string) (*textInfo, error) {
	toks, err := parse.Tokenize(text)
	if err != nil {
		return nil, err
	}
	br := exprshadow.BridgeFor(text)
	if br.Root == nil {
		return nil, fmt.Errorf("no AST (%s)", br.Outcome)
	}
	return &textInfo{text: text, br: br, offs: byteOffsets(text), src: newASTSource(toks, nil)}, nil
}

// checker runs the inspector comparisons over one text.
type checker struct {
	rep   *inspectReport
	sql   string
	ti    *textInfo
	ins   astInspectors
	phase string // prefix of the counters: "", "bound: " or "fragment: "
	bound bool   // the constants are bound to pool references
	// fragRoot is a fragment's root context, and fragRootIsStatement says the
	// fragment's text is also a whole statement ("(SELECT ...)"): the bridge
	// then pairs it as that statement, so the root alone has no AST expression.
	fragRoot            antlr.Tree
	fragRootIsStatement bool
	// fragLabel, when set, also counts this fragment's paired contexts under
	// "fragment: <label> contexts paired".
	fragLabel string
}

func (c *checker) hit(inspector, outcome string) { c.rep.hit(c.phase+inspector, outcome) }

func (c *checker) fail(format string, args ...any) { c.rep.fail(c.sql, c.phase+format, args...) }

// pair returns the AST expression of ctx, checking that its span is ctx's.
func (c *checker) pair(ctx antlr.ParserRuleContext) (ast.Expr, bool) {
	e, ok := c.ti.br.Expr(ctx)
	if !ok {
		key := c.phase + "expression context with no AST expression at its span"
		if c.fragRootIsStatement && antlr.Tree(ctx) == c.fragRoot {
			key = "fragment: root whose text is a whole statement"
		}
		c.rep.unpaired[key]++
		if len(c.rep.unpairedSamples) < 12 {
			c.rep.unpairedSamples = append(c.rep.unpairedSamples, fmt.Sprintf("%q in %q", ctx.GetText(), c.sql))
		}
		return nil, false
	}
	if want := ctxByteSpan(ctx, c.ti.offs); e.Pos().Start.Offset != want.Start.Offset || e.Pos().End.Offset != want.End.Offset {
		c.fail("context %q paired with AST span %v, want %v", ctx.GetText(), e.Pos(), want)
		return nil, false
	}
	if c.fragLabel != "" {
		c.rep.hit("fragment", c.fragLabel+" contexts paired")
	}
	return e, true
}

// samePair reports whether legacy (possibly nil) and got are the same node.
func (c *checker) samePair(what string, legacy antlrgen.IExpressionContext, got ast.Expr) bool {
	if legacy == nil || got == nil {
		if legacy != nil || got != nil {
			c.fail("%s: legacy %v, AST %v", what, legacy != nil, got != nil)
			return false
		}
		return true
	}
	want, ok := c.ti.br.Expr(legacy)
	if !ok || want != got {
		c.fail("%s: legacy %q does not pair with the AST node %v", what, legacy.GetText(), got)
		return false
	}
	return true
}

func errShape(err error) string {
	if err == nil {
		return "ok"
	}
	var ae *api.Error
	if !errors.As(err, &ae) {
		return "non-api: " + err.Error()
	}
	msg := ae.Message
	if i := strings.Index(msg, "got "); i >= 0 {
		keep := ""
		if strings.HasPrefix(msg[i+4:], "expression atom ") {
			keep = "expression atom "
		}
		msg = msg[:i+4] + keep
	}
	if i := strings.Index(msg, "unsupported function call "); i >= 0 {
		msg = msg[:i+len("unsupported function call ")]
	}
	return string(ae.Code) + ": " + msg
}

func sameStrings(a, b []string) bool {
	return len(a) == len(b) && (len(a) == 0 || reflect.DeepEqual(a, b))
}

// expression runs every expression-level inspector on ctx.
func (c *checker) expression(ctx antlrgen.IExpressionContext) {
	e, ok := c.pair(ctx)
	if !ok {
		return
	}
	if !c.bound {
		c.exprShape(ctx, e)
		c.exprWalks(ctx, e)
		if want, got := canonicalTextOf(ctx), c.ti.src.canonicalText(e); want != got {
			c.fail("canonicalTextOf(%q): legacy %q, AST %q", ctx.GetText(), want, got)
		} else {
			c.hit("canonicalTextOf", "equal")
		}
	}
	if want, got := aggOperandCanonicalText(ctx), c.ti.src.operandText(e); want != got {
		c.fail("aggOperandCanonicalText(%q): legacy %q, AST %q", ctx.GetText(), want, got)
	} else {
		c.hit("aggOperandCanonicalText", "equal")
	}
}

func (c *checker) exprShape(ctx antlrgen.IExpressionContext, e ast.Expr) {
	if want, got := exprIsBareColumnRef(ctx), c.ins.isBare(e); want != got {
		c.fail("exprIsBareColumnRef(%q): legacy %v, AST %v", ctx.GetText(), want, got)
	} else {
		c.hit("exprIsBareColumnRef", strconv.FormatBool(want))
	}
	wb, wq, wqq, ws := splitColumnRef(ctx)
	gb, gq, gqq, gs := c.ins.split(e)
	if wb != gb || wq != gq || wqq != gqq || !sameStrings(ws, gs) {
		c.fail("splitColumnRef(%q): legacy (%q %q %v %q), AST (%q %q %v %q)", ctx.GetText(), wb, wq, wqq, ws, gb, gq, gqq, gs)
	} else {
		c.hit("splitColumnRef", "column="+strconv.FormatBool(len(ws) > 0))
		if wqq {
			c.hit("splitColumnRef", "qualified")
		}
		if len(ws) > 2 {
			c.hit("splitColumnRef", "three or more segments")
		}
	}
	wn, werr := legacyColumnNameFromExpr(ctx, "SELECT expression")
	gn, gerr := c.ti.src.columnNameFromExprAST(e, "SELECT expression")
	if wn != gn || errShape(werr) != errShape(gerr) {
		c.fail("legacyColumnNameFromExpr(%q): legacy (%q, %s), AST (%q, %s)", ctx.GetText(), wn, errShape(werr), gn, errShape(gerr))
	} else {
		c.hit("columnNameFromExpr", errShape(werr))
	}
	c.aliasBinding(ctx, e, wb)
	wp, wok := selectListPosition(ctx)
	gp, gok := c.ins.position(e)
	if wp != gp || wok != gok {
		c.fail("selectListPosition(%q): legacy (%d %v), AST (%d %v)", ctx.GetText(), wp, wok, gp, gok)
	} else {
		c.hit("selectListPosition", strconv.FormatBool(wok))
	}
}

// aliasBinding compares orderByOutputAliasBinding with its AST twin over output
// names that include the key's own name, once and twice, beside others, and none.
func (c *checker) aliasBinding(ctx antlrgen.IExpressionContext, e ast.Expr, name string) {
	for _, names := range [][]string{nil, {""}, {"x"}, {name}, {name, name}, {"x", name}, {name, "x", ""}} {
		slots := make([]postSortStripSlot, len(names))
		for i, n := range names {
			slots[i].sqlName = n
		}
		sq := &selectQuery{postSortStrip: slots}
		wantBare, wantMatches := orderByOutputAliasBinding(ctx, sq, nil)
		gotBare, gotMatches := c.ins.alias(e, sq)
		if wantBare != gotBare || wantMatches != gotMatches {
			c.fail("orderByOutputAliasBinding(%q, %q): legacy (%v %d), AST (%v %d)", ctx.GetText(), names, wantBare, wantMatches, gotBare, gotMatches)
			continue
		}
		c.hit("orderByOutputAliasBinding", fmt.Sprintf("bare=%v matches=%d", wantBare, min(wantMatches, 2)))
	}
}

func (c *checker) exprWalks(ctx antlrgen.IExpressionContext, e ast.Expr) {
	var want, got []ast.Span
	walkScalarSubqueries(ctx, func(q antlrgen.IQueryContext) {
		want = append(want, ctxByteSpan(q.(antlr.ParserRuleContext), c.ti.offs))
	})
	c.ins.walkSub(e, func(q ast.QueryExpr) { got = append(got, q.Pos()) })
	if !reflect.DeepEqual(spanOffsets(want), spanOffsets(got)) {
		c.fail("walkScalarSubqueries(%q): legacy %v, AST %v", ctx.GetText(), spanOffsets(want), spanOffsets(got))
	} else {
		c.hit("walkScalarSubqueries", fmt.Sprintf("%d callbacks", min(len(want), 2)))
	}

	if complete := completeScalarSubqueries(e); complete != len(want) {
		c.fail("walkScalarSubqueries(%q): %d callbacks, but %d scalar subqueries lie outside any other query", ctx.GetText(), len(want), complete)
	}

	if want, got := exprReferencesColumn(ctx), exprReferencesColumnAST(e); want != got {
		c.fail("exprReferencesColumn(%q): legacy %v, AST %v", ctx.GetText(), want, got)
	} else {
		c.hit("exprReferencesColumn", strconv.FormatBool(want))
	}
	c.harvests(ctx, e)

	if want, got := containsNestedAggregate(ctx), containsAggregateAST(e); want != got {
		c.fail("containsNestedAggregate(%q): legacy %v, AST %v", ctx.GetText(), want, got)
	} else {
		c.hit("containsNestedAggregate", strconv.FormatBool(want))
	}
	if want, got := hasNestedAggregateInTree(ctx), c.ins.nested(e); want != got {
		c.fail("hasNestedAggregateInTree(%q): legacy %v, AST %v", ctx.GetText(), want, got)
	} else {
		c.hit("hasNestedAggregateInTree", strconv.FormatBool(want))
	}
}

// completeScalarSubqueries counts the scalar subqueries of e that lie outside
// any other query, wherever they are, by a walk independent of the inspectors.
func completeScalarSubqueries(e ast.Expr) int {
	n := 0
	ast.Inspect(e, func(c ast.Node) bool {
		switch c.(type) {
		case *ast.SubqueryExpr:
			n++
			return false
		case ast.QueryExpr:
			return false
		}
		return true
	})
	return n
}

func spanOffsets(spans []ast.Span) [][2]int {
	out := make([][2]int, len(spans))
	for i, s := range spans {
		out[i] = [2]int{s.Start.Offset, s.End.Offset}
	}
	return out
}

// claims are the isOuter predicates the harvests are run with: none, any
// qualified reference, and any reference whose first segment is T.
var claims = []struct {
	name   string
	legacy func(antlrgen.IFullIdContext) bool
	ast    func(ast.QualifiedName) bool
}{
	{"no claim", nil, nil},
	{
		"qualified claimed",
		func(f antlrgen.IFullIdContext) bool { return len(f.AllUid()) > 1 },
		func(q ast.QualifiedName) bool { return q.Len() > 1 },
	},
	{
		"first segment T claimed",
		func(f antlrgen.IFullIdContext) bool {
			return functions.NormalizeIdentifier(f.AllUid()[0].GetText()) == "T"
		},
		func(q ast.QualifiedName) bool { return q.Part(0).Normalized() == "T" },
	},
}

func (c *checker) harvests(ctx antlrgen.IExpressionContext, e ast.Expr) {
	for _, cl := range claims {
		if want, got := harvestLocalColumnRefs(ctx, cl.legacy), harvestLocalColumnRefsAST(e, cl.ast); !sameStrings(want, got) {
			c.fail("harvestLocalColumnRefs(%q, %s): legacy %q, AST %q", ctx.GetText(), cl.name, want, got)
		} else {
			c.hit("harvestLocalColumnRefs", cl.name+fmt.Sprintf(", %d names", min(len(want), 2)))
		}
		if want, got := harvestLocalBareColumnRefsOutsideSubqueries(ctx, cl.legacy), c.ins.harvest(e, cl.ast); !sameStrings(want, got) {
			c.fail("harvestLocalBareColumnRefsOutsideSubqueries(%q, %s): legacy %q, AST %q", ctx.GetText(), cl.name, want, got)
		} else {
			c.hit("harvestLocalBareColumnRefsOutsideSubqueries", cl.name+fmt.Sprintf(", %d names", min(len(want), 2)))
		}
	}
	want := harvestAggregates(ctx)
	got := c.ti.src.harvestAggregatesAST(e)
	if len(want) != len(got) {
		c.fail("harvestAggregates(%q): legacy %d aggregates, AST %d", ctx.GetText(), len(want), len(got))
		return
	}
	for i := range want {
		c.sameAggCol(want[i], got[i])
	}
	c.hit("harvestAggregates", fmt.Sprintf("%d aggregates", min(len(want), 2)))
}

func (c *checker) sameAggCol(w aggSelectCol, g astAggCol) {
	if w.outName != g.outName || w.aggFunc != g.funcName || w.aggArg != g.argCol || w.aggOperand != g.argOperand || w.aggDistinct != g.distinct ||
		w.aggArgQualified != g.argQualified || w.aggArgBare != g.argBare || w.aggArgQualifier != g.argQualifier ||
		!sameStrings(w.aggArgSegs, g.argSegs) || w.aggIgnoreNulls != g.ignoreNulls || w.aggLimit != g.limit ||
		len(w.aggOrderBy) != len(g.orderBy) {
		c.fail("aggSelectCol %+v differs from the AST column %+v", w.outName, g.outName)
		return
	}
	if !c.samePair("aggregate argument of "+w.outName, w.aggExpr, g.argExpr) {
		return
	}
	for i, o := range w.aggOrderBy {
		c.samePair("ARRAY_AGG ORDER BY of "+w.outName, o, g.orderBy[i])
	}
	c.hit("aggColFromAwf", "equal")
}

// awf compares extractAwfFields with its AST form for one aggregate call.
func (c *checker) awf(ctx *antlrgen.AggregateWindowedFunctionContext) {
	e, ok := c.ti.br.Expr(ctx)
	call, isCall := e.(*ast.FuncCallExpr)
	if !ok || !isCall {
		c.rep.unpaired["aggregate with no AST call at its span"]++
		return
	}
	fn, argCol, argExpr, outName, distinct, qual, bare, qualifier, segs, wok := extractAwfFields(ctx)
	got, gok := c.ins.extract(c.ti.src, call)
	if wok != gok {
		c.fail("extractAwfFields(%q): legacy ok=%v, AST ok=%v", ctx.GetText(), wok, gok)
		return
	}
	if !wok {
		c.hit("extractAwfFields", "not classified: "+call.Name().Normalized())
		return
	}
	if fn != got.funcName || argCol != got.argCol || outName != got.outName || distinct != got.distinct ||
		qual != got.argQualified || bare != got.argBare || qualifier != got.argQualifier || !sameStrings(segs, got.argSegs) {
		c.fail("extractAwfFields(%q): legacy (%q %q %q %v %v %q %q %q), AST (%q %q %q %v %v %q %q %q)", ctx.GetText(),
			fn, argCol, outName, distinct, qual, bare, qualifier, segs,
			got.funcName, got.argCol, got.outName, got.distinct, got.argQualified, got.argBare, got.argQualifier, got.argSegs)
		return
	}
	if !c.samePair("extractAwfFields argument of "+ctx.GetText(), argExpr, got.argExpr) {
		return
	}
	switch {
	case argCol != "" && qual:
		c.hit("extractAwfFields", "bare-column argument, qualified")
	case argCol != "":
		c.hit("extractAwfFields", "bare-column argument")
	case argExpr != nil:
		c.hit("extractAwfFields", "expression argument")
	default:
		c.hit("extractAwfFields", "no argument")
	}
	if distinct {
		c.hit("extractAwfFields", "DISTINCT")
	}
	if strings.Contains(outName, "@") {
		c.hit("extractAwfFields", "output name carries a pool reference")
	}
	if len(segs) > 2 {
		c.hit("extractAwfFields", "bare-column argument, three or more segments")
	}
	if fn == "ARRAY_AGG" {
		c.arrayAgg(ctx, call)
	}
}

func (c *checker) arrayAgg(ctx *antlrgen.AggregateWindowedFunctionContext, call *ast.FuncCallExpr) {
	wi, wl, wo := arrayAggCallParts(ctx)
	gi, gl, go_ := arrayAggCallPartsAST(call)
	if wi != gi || wl != gl || len(wo) != len(go_) {
		c.fail("arrayAggCallParts(%q): legacy (%v %d %d), AST (%v %d %d)", ctx.GetText(), wi, wl, len(wo), gi, gl, len(go_))
		return
	}
	for i := range wo {
		c.samePair("ARRAY_AGG ORDER BY", wo[i], go_[i])
	}
	c.hit("arrayAggCallParts", fmt.Sprintf("ignore=%v limit=%v orderBy=%d", wi, wl >= 0 && wl != values.ArrayAggNoLimit, min(len(wo), 2)))
}

// block compares the SELECT-element and ORDER BY inspectors of one SELECT block.
func (c *checker) block(block *antlrgen.SimpleTableContext) {
	q, ok := c.ti.br.SelectQuery(block)
	if !ok {
		c.rep.unpaired["SELECT block with no AST SelectQuery"]++
		return
	}
	if want, got := hasPositionalOrderBy(block), hasPositionalOrderByAST(q); want != got {
		c.fail("hasPositionalOrderBy: legacy %v, AST %v", want, got)
	} else {
		c.hit("hasPositionalOrderBy", strconv.FormatBool(want))
	}
	if block.SelectElements() == nil {
		return
	}
	elems := block.SelectElements().AllSelectElement()
	items := q.Items()
	if len(elems) != len(items) {
		c.fail("SELECT list: legacy %d elements, AST %d items", len(elems), len(items))
		return
	}
	for i, el := range elems {
		legacy, isExpr := el.(*antlrgen.SelectExpressionElementContext)
		item, itemExpr := items[i].(*ast.SelectExpr)
		if isExpr != itemExpr {
			c.fail("SELECT element %d: legacy expression element %v, AST %v", i, isExpr, itemExpr)
			continue
		}
		if isExpr {
			c.element(legacy, item, q)
		}
	}
}

func (c *checker) element(e *antlrgen.SelectExpressionElementContext, item *ast.SelectExpr, q *ast.SelectQuery) {
	if want, got := functions.SelectOutputAlias(e), c.ti.src.selectOutputAlias(item, q); want != got {
		c.fail("SelectOutputAlias(%q): legacy %q, AST %q", e.GetText(), want, got)
	} else {
		c.hit("SelectOutputAlias", "alias="+strconv.FormatBool(want != ""))
	}
	wn, wa, werr := selectExprToColumnName(e)
	gn, ga, gerr := c.ti.src.selectExprToColumnNameAST(item, q)
	if wn != gn || wa != ga || errShape(werr) != errShape(gerr) {
		c.fail("selectExprToColumnName(%q): legacy (%q %q %s), AST (%q %q %s)", e.GetText(), wn, wa, errShape(werr), gn, ga, errShape(gerr))
	} else {
		c.hit("selectExprToColumnName", errShape(werr))
	}
	if want, got := checkCountStar(e), checkCountStarAST(item); want != got {
		c.fail("checkCountStar(%q): legacy %v, AST %v", e.GetText(), want, got)
	} else {
		c.hit("checkCountStar", strconv.FormatBool(want))
	}
	fn, argCol, argExpr, outName, distinct, qual, bare, qualifier, segs, wok := extractAggFunc(e)
	got, gok := c.ti.src.extractAggFuncAST(item, q)
	if wok != gok {
		c.fail("extractAggFunc(%q): legacy ok=%v, AST ok=%v", e.GetText(), wok, gok)
		return
	}
	if wok {
		if fn != got.funcName || argCol != got.argCol || outName != got.outName || distinct != got.distinct ||
			qual != got.argQualified || bare != got.argBare || qualifier != got.argQualifier || !sameStrings(segs, got.argSegs) {
			c.fail("extractAggFunc(%q): legacy (%q %q %q), AST (%q %q %q)", e.GetText(), fn, argCol, outName, got.funcName, got.argCol, got.outName)
			return
		}
		if !c.samePair("extractAggFunc argument of "+e.GetText(), argExpr, got.argExpr) {
			return
		}
		aliased := functions.SelectOutputAlias(e) != ""
		c.hit("extractAggFunc", "aggregate, aliased="+strconv.FormatBool(aliased))
	} else {
		c.hit("extractAggFunc", "not an aggregate element")
	}
	want := containsNestedAggregateInSelectElement(e, argExpr)
	if g := selectItemHasNestedAggregateAST(item, got.argExpr); want != g {
		c.fail("containsNestedAggregateInSelectElement(%q): legacy %v, AST %v", e.GetText(), want, g)
	} else {
		c.hit("containsNestedAggregateInSelectElement", strconv.FormatBool(want))
	}
}

// contexts collects the checked contexts of a parse tree.
type contexts struct {
	exprs  []antlrgen.IExpressionContext
	awfs   []*antlrgen.AggregateWindowedFunctionContext
	blocks []*antlrgen.SimpleTableContext
	consts []antlr.ParserRuleContext
}

func collectContexts(root antlr.Tree) contexts {
	var out contexts
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		switch x := n.(type) {
		case antlrgen.IExpressionContext:
			out.exprs = append(out.exprs, x)
		case *antlrgen.AggregateWindowedFunctionContext:
			out.awfs = append(out.awfs, x)
		case *antlrgen.SimpleTableContext:
			out.blocks = append(out.blocks, x)
		case antlrgen.IConstantContext:
			out.consts = append(out.consts, x.(antlr.ParserRuleContext))
		case *antlrgen.PreparedStatementParameterContext:
			out.consts = append(out.consts, x)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(root)
	return out
}

func (c *checker) run(cx contexts, withBlocks bool) {
	for _, ctx := range cx.exprs {
		c.expression(ctx)
	}
	for _, a := range cx.awfs {
		c.awf(a)
	}
	if withBlocks {
		for _, b := range cx.blocks {
			c.block(b)
		}
	}
}

// bindConstants binds every constant of cx to a pool reference, and every
// fourth to a plain value, in an offset table that is in force for the tree
// root is. The returned func takes it out of force.
func bindConstants(root antlr.Tree, ti *textInfo, cx contexts) (*expr.Bindings, func()) {
	table := expr.NewBindings(nil, nil, nil)
	for i, k := range cx.consts {
		var v values.Value = values.NewConstantObjectValue(relexec.QueryConstantsAlias, strconv.Itoa(i), values.NotNullInt)
		if i%4 == 3 {
			v = &values.ConstantValue{Value: int64(i), Typ: values.NotNullInt}
		}
		table.Bind(expr.Binding{Offset: ti.offs[k.GetStart().GetStart()], Value: v})
	}
	return table, useTable(root, table)
}

// checkInspectStatement runs both checks over every context of sql.
func checkInspectStatement(rep *inspectReport, ins astInspectors, sql string) {
	var pc ParseCache
	st, err := pc.parseStatement(sql)
	if err != nil {
		rep.skipped++
		return
	}
	text, ok := exprshadow.TextOf(st.root)
	if !ok {
		rep.fail(sql, "no input stream on the root context")
		return
	}
	ti, err := newTextInfo(text)
	if err != nil {
		rep.skipped++
		return
	}
	rep.statements++
	cx := collectContexts(st.root)
	c := &checker{rep: rep, sql: sql, ti: ti, ins: ins}
	c.run(cx, true)

	table, unbind := bindConstants(st.root, ti, cx)
	defer unbind()
	bound := *ti
	bound.src = newASTSource(ti.src.toks, table)
	b := &checker{rep: rep, sql: sql, ti: &bound, ins: ins, phase: "bound: ", bound: true}
	b.run(cx, true)
	checkFragments(rep, ins, sql, cx)
}

// astAtomOf is the expressionAtom of a predicated expression: e itself for an
// atom, the tested operand for a predicate, and nil for an expression that has
// no atom. Reading it instead of the whole expression is the mistake the
// mutants of the inspectors reproduce.
func astAtomOf(e ast.Expr) ast.Expr {
	switch x := e.(type) {
	case *ast.BetweenExpr:
		return x.Expr()
	case *ast.InExpr:
		return x.Expr()
	case *ast.LikeExpr:
		return x.Expr()
	case *ast.IsExpr:
		return x.Expr()
	}
	if astShapeOf(e) == shapeExpression {
		return nil
	}
	return e
}
