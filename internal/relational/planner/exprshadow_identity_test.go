package planner

// Self-test of the expr walker harness (query/expr/exprshadow). The harness pairs
// an ANTLR context with an AST expression by the text the context was parsed
// from. For every clause the AST walker reads, the context the planner's builders
// walk must pair with the very AST node the AST holds at that clause, and the AST
// must agree with the planner's parse-tree extraction helpers on what the clause
// says.

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	api "fdb.dev/internal/relational/relapi"
)

// identityReport tallies what the identity check covered and why it set nodes aside.
type identityReport struct {
	statements int // parsed by both parsers
	blocks     int // SELECT blocks (SimpleTableContext) examined
	checked    map[string]int
	excluded   map[string]int
	skipped    map[string]int
	failures   []string
}

func newIdentityReport() *identityReport {
	return &identityReport{checked: map[string]int{}, excluded: map[string]int{}, skipped: map[string]int{}}
}

func (r *identityReport) fail(sql, format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...)+"\n  sql: "+sql)
}

func (r *identityReport) log(t *testing.T, name string) {
	t.Helper()
	t.Logf("%s: %d statements parsed by both parsers, %d SELECT blocks", name, r.statements, r.blocks)
	for _, m := range []struct {
		label string
		m     map[string]int
	}{{"checked", r.checked}, {"excluded", r.excluded}, {"statement skipped", r.skipped}} {
		keys := make([]string, 0, len(m.m))
		for k := range m.m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.Logf("%s: %s: %s x%d", name, m.label, k, m.m[k])
		}
	}
	if n := len(r.failures); n > 0 {
		t.Fatalf("%s: %d identity failures (first %d):\n%s", name, n, min(n, 10), strings.Join(r.failures[:min(n, 10)], "\n"))
	}
}

// checkIdentityStatement runs the identity check over every SELECT block of sql.
func checkIdentityStatement(rep *identityReport, sql string) {
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		rep.skipped["rejected by the ANTLR parser"]++
		return
	}
	text, ok := exprshadow.TextOf(st.root)
	if !ok {
		rep.fail(sql, "no input stream on the root context")
		return
	}
	br := exprshadow.BridgeFor(text)
	if br.Root == nil {
		rep.skipped["no AST ("+br.Outcome.String()+")"]++
		return
	}
	rep.statements++
	for _, block := range simpleTableContexts(st.root) {
		rep.blocks++
		q, ok := br.SelectQuery(block)
		if !ok {
			rep.fail(sql, "no AST SelectQuery pairs with the SELECT block %q", block.GetText())
			continue
		}
		b := &blockCheck{rep: rep, sql: sql, br: br, block: block, q: q}
		b.classify()
		b.joins()
		b.groupBy()
		b.having()
		b.aggregates()
	}
}

func simpleTableContexts(root antlrgen.IRootContext) []*antlrgen.SimpleTableContext {
	var out []*antlrgen.SimpleTableContext
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if st, ok := n.(*antlrgen.SimpleTableContext); ok {
			out = append(out, st)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(root)
	return out
}

// blockCheck compares one SELECT block's AST clauses with the legacy contexts.
type blockCheck struct {
	rep    *identityReport
	sql    string
	br     *exprshadow.Bridge
	block  *antlrgen.SimpleTableContext
	q      *ast.SelectQuery
	cls    *selectClassification
	clsErr error
}

// classify runs the legacy classifier without a catalog; a SELECT * under
// GROUP BY needs the star expander and is refused.
func (b *blockCheck) classify() {
	defer func() {
		if r := recover(); r != nil {
			b.clsErr = fmt.Errorf("panic: %v", r)
		}
	}()
	b.cls, b.clsErr = classifySelectElements(b.block, nil)
}

func (b *blockCheck) clsUnavailable() bool {
	if b.clsErr == nil {
		return false
	}
	var ae *api.Error
	reason := "classifySelectElements fails without a catalog"
	if errors.As(b.clsErr, &ae) {
		reason += " (" + string(ae.Code) + ")"
	}
	b.rep.excluded[reason+": cls-based checks"]++
	return true
}

// same records that the context the legacy builders walk pairs with astExpr,
// the node the AST holds at that clause.
func (b *blockCheck) same(kind string, astExpr ast.Expr, legacy antlr.ParserRuleContext) {
	if astExpr == nil || legacy == nil {
		b.rep.fail(b.sql, "%s: AST expression %v, legacy context %v", kind, astExpr, legacy)
		return
	}
	got, ok := b.br.Expr(legacy)
	if !ok || got != astExpr {
		b.rep.fail(b.sql, "%s: legacy context %q pairs with %v (found %v), want the AST node at %v (%s)",
			kind, legacy.GetText(), got, ok, astExpr.Pos(), ast.Format(astExpr))
		return
	}
	b.rep.checked[kind]++
}

// joins checks every JOIN ... ON expression against fromSource's joins.
func (b *blockCheck) joins() {
	fs, err := parseFromSource(b.block)
	if err != nil {
		b.rep.excluded["legacy parseFromSource rejects the FROM clause"]++
		return
	}
	var legacy []antlrgen.IExpressionContext
	legacyUsing := 0
	for _, j := range fs.joins {
		switch {
		case j.usingHiddenCols != nil || len(j.usingColTexts) > 0:
			legacyUsing++
		case j.onExpr != nil:
			legacy = append(legacy, j.onExpr)
		}
	}
	var ons []ast.Expr
	astUsing := 0
	for _, from := range b.q.From() {
		ast.Inspect(from, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectQuery:
				return false
			case *ast.JoinExpr:
				if x.On() != nil {
					ons = append(ons, x.On())
				}
				if len(x.Using()) > 0 {
					astUsing++
				}
			}
			return true
		})
	}
	if astUsing != legacyUsing {
		b.rep.fail(b.sql, "USING joins: AST has %d, legacy %d", astUsing, legacyUsing)
	}
	if astUsing > 0 {
		b.rep.excluded["JOIN USING: legacy ON is synthesized text parsed again (pairs by text from PR1)"] += astUsing
	}
	if len(ons) != len(legacy) {
		b.rep.fail(b.sql, "JOIN ON: AST has %d, legacy %d", len(ons), len(legacy))
		return
	}
	sort.SliceStable(ons, func(i, j int) bool { return ons[i].Pos().Start.Offset < ons[j].Pos().Start.Offset })
	for i, on := range ons {
		b.same("JOIN ON expression", on, legacy[i])
	}
}

// columnParts is the SQL-normalized segments of a plain column reference, or
// nil when e is not one.
func columnParts(e ast.Expr) []string {
	if c, ok := e.(*ast.ColumnRefExpr); ok {
		return c.Name().NormalizedParts()
	}
	return nil
}

func (b *blockCheck) groupBy() {
	items := b.q.GroupBy()
	var legacy []antlrgen.IGroupByItemContext
	if gc := b.block.GroupByClause(); gc != nil {
		legacy = gc.AllGroupByItem()
	}
	if len(items) != len(legacy) {
		b.rep.fail(b.sql, "GROUP BY: AST has %d items, ANTLR %d", len(items), len(legacy))
		return
	}
	for i, item := range items {
		b.same("GROUP BY item expression", item.Expr(), legacy[i].Expression())
	}
	if len(items) == 0 || b.clsUnavailable() || len(b.cls.groupBy) != len(items) {
		return
	}
	for i, item := range items {
		key := b.cls.groupBy[i]
		switch {
		case isIntegerLiteral(item.Expr()):
			b.rep.excluded["GROUP BY N: legacy key is rebuilt from the SELECT slot (stays legacy until P3F.7)"]++
		case key.expr != nil && key.expr == legacy[i].Expression():
			b.same("GROUP BY item == cls.groupBy[i].expr", item.Expr(), key.expr)
		case key.expr != nil:
			b.rep.excluded["GROUP BY alias rewritten to the SELECT-list expression (stays legacy until P3F.7)"]++
		default:
			parts := columnParts(item.Expr())
			if len(parts) == 0 || parts[len(parts)-1] != key.bare || (len(parts) > 1) != key.qualified ||
				!slices.Equal(parts, key.segs) || (key.qualified && strings.Join(parts[:len(parts)-1], ".") != key.qualifier) {
				b.rep.fail(b.sql, "GROUP BY bare column %s: AST segments %v disagree with cls.groupBy[%d] (bare %q qualifier %q segs %v)",
					ast.Format(item.Expr()), parts, i, key.bare, key.qualifier, key.segs)
				continue
			}
			b.rep.checked["GROUP BY bare column == cls.groupBy[i] fields"]++
		}
	}
}

func isIntegerLiteral(e ast.Expr) bool {
	l, ok := e.(*ast.LiteralExpr)
	return ok && l.Kind() == ast.LitInt
}

func (b *blockCheck) having() {
	h := b.q.Having()
	if h == nil {
		return
	}
	hc := b.block.HavingClause()
	if hc == nil {
		b.rep.fail(b.sql, "AST has HAVING, ANTLR none")
		return
	}
	b.same("HAVING expression", h, hc.GetHavingExpr())
	if b.clsUnavailable() {
		return
	}
	if b.cls.havingIsQualify {
		b.rep.excluded["HAVING absent, cls.havingExpr is the QUALIFY"]++
		return
	}
	b.same("HAVING == cls.havingExpr", h, b.cls.havingExpr)
}

// aggregates pairs each legacy aggregate call with the AST aggregate at its
// span and checks the argument the legacy extraction reads.
func (b *blockCheck) aggregates() {
	var calls []*ast.FuncCallExpr
	collect := func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectQuery:
			return false
		case *ast.FuncCallExpr:
			if x.Kind() == ast.FuncAggregate {
				calls = append(calls, x)
			}
		}
		return true
	}
	for _, it := range b.q.Items() {
		ast.Inspect(it, collect)
	}
	for _, e := range []ast.Expr{b.q.Having(), b.q.Qualify()} {
		if e != nil {
			ast.Inspect(e, collect)
		}
	}
	for _, o := range b.q.OrderBy() {
		ast.Inspect(o, collect)
	}
	top := map[*ast.FuncCallExpr]bool{}
	for i, call := range calls {
		if nestedInAggregate(calls, i) {
			b.rep.excluded["aggregate inside another aggregate's argument: legacy rejects nested aggregates"]++
			continue
		}
		top[call] = true
	}
	for _, awf := range aggregateContexts(b.block) {
		e, ok := b.br.Expr(awf)
		call, isCall := e.(*ast.FuncCallExpr)
		if !ok || !isCall || !top[call] {
			b.rep.fail(b.sql, "legacy aggregate %q pairs with no top-level AST aggregate (%v)", awf.GetText(), e)
			continue
		}
		delete(top, call)
		b.aggregateArgs(call, awf)
	}
	for call := range top {
		b.rep.fail(b.sql, "AST aggregate %s has no legacy aggregate at its span", ast.Format(call))
	}
}

// nestedInAggregate reports whether calls[i] lies inside another call's span.
func nestedInAggregate(calls []*ast.FuncCallExpr, i int) bool {
	in := calls[i].Pos()
	for j, outer := range calls {
		if j != i && outer.Pos().Start.Offset <= in.Start.Offset && in.End.Offset <= outer.Pos().End.Offset {
			return true
		}
	}
	return false
}

func (b *blockCheck) aggregateArgs(call *ast.FuncCallExpr, awf *antlrgen.AggregateWindowedFunctionContext) {
	funcName, argCol, argExpr, _, distinct, argQualified, argBare, argQualifier, argSegs, ok := extractAwfFields(awf)
	if !ok {
		b.rep.excluded["aggregate extractAwfFields does not classify (not one of the supported aggregates)"]++
		return
	}
	if funcName != call.Name().Normalized() || distinct != call.Distinct() {
		b.rep.fail(b.sql, "aggregate %s: extractAwfFields says %s distinct=%v", ast.Format(call), funcName, distinct)
		return
	}
	b.rep.checked["aggregate name and DISTINCT == extractAwfFields"]++
	if call.Star() {
		b.rep.checked["aggregate COUNT(*) (no argument)"]++
		return
	}
	args := call.Args()
	legacyArg := awfArgExpression(awf)
	if len(args) == 0 || legacyArg == nil {
		b.rep.fail(b.sql, "aggregate %s: AST has %d args, legacy argument %v", ast.Format(call), len(args), legacyArg != nil)
		return
	}
	arg := args[0].Value()
	b.same("aggregate argument expression", arg, legacyArg)
	if argExpr != nil {
		b.same("aggregate argument == aggCol.aggExpr", arg, argExpr)
	} else if argCol != "" {
		// A bare column argument: extractAwfFields reads it from the parse tree
		// as segments, and the AST must carry the same segments.
		parts := columnParts(arg)
		if len(parts) == 0 || parts[len(parts)-1] != argBare || (len(parts) > 1) != argQualified ||
			!slices.Equal(parts, argSegs) || (argQualified && strings.Join(parts[:len(parts)-1], ".") != argQualifier) {
			b.rep.fail(b.sql, "aggregate %s: AST argument segments %v disagree with extractAwfFields (bare %q qualifier %q segs %v)",
				ast.Format(call), parts, argBare, argQualifier, argSegs)
			return
		}
		b.rep.checked["aggregate bare-column argument == extractAwfFields segments"]++
	}
	if call.Name().Normalized() == "ARRAY_AGG" {
		_, _, legacyOrder := arrayAggCallParts(awf)
		order := call.OrderBy()
		if len(order) != len(legacyOrder) {
			b.rep.fail(b.sql, "ARRAY_AGG ORDER BY: AST has %d items, legacy %d", len(order), len(legacyOrder))
			return
		}
		for i, o := range order {
			b.same("ARRAY_AGG ORDER BY expression == aggCol.aggOrderBy[i]", o.Expr(), legacyOrder[i])
		}
	}
}

// awfArgExpression is the argument context extractAwfFields reads.
func awfArgExpression(awf *antlrgen.AggregateWindowedFunctionContext) antlrgen.IExpressionContext {
	if fa := awf.FunctionArg(); fa != nil {
		return fa.Expression()
	}
	if fas := awf.FunctionArgs(); fas != nil && len(fas.AllFunctionArg()) > 0 {
		return fas.AllFunctionArg()[0].Expression()
	}
	return nil
}

// aggregateContexts returns the aggregate calls of block's own query scope,
// stopping at nested queries as harvestAggregates does.
func aggregateContexts(block *antlrgen.SimpleTableContext) []*antlrgen.AggregateWindowedFunctionContext {
	var out []*antlrgen.AggregateWindowedFunctionContext
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		switch x := n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		case *antlrgen.AggregateWindowedFunctionContext:
			out = append(out, x)
			return
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	for i := range block.GetChildCount() {
		visit(block.GetChild(i))
	}
	return out
}
