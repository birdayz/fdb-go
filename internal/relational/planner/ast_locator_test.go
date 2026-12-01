package planner

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	api "fdb.dev/internal/relational/relapi"
)

func exprCtxs(n antlr.Tree) []antlrgen.IExpressionContext {
	var out []antlrgen.IExpressionContext
	if c, ok := n.(antlrgen.IExpressionContext); ok {
		out = append(out, c)
	}
	for i := range n.GetChildCount() {
		out = append(out, exprCtxs(n.GetChild(i))...)
	}
	return out
}

func queryCtxs(n antlr.Tree) []antlrgen.IQueryContext {
	var out []antlrgen.IQueryContext
	if c, ok := n.(antlrgen.IQueryContext); ok {
		out = append(out, c)
	}
	for i := range n.GetChildCount() {
		out = append(out, queryCtxs(n.GetChild(i))...)
	}
	return out
}

func parseStatementForTest(t *testing.T, sql string) antlrgen.IRootContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return root
}

// textOfNode is the source text an AST node spans.
func textOfNode(s *astState, n ast.Node) string {
	sp := n.Pos()
	return s.doc.text[sp.Start.Offset:sp.End.Offset]
}

// The expression the locator finds for a context spans exactly the context's
// text, in a statement whose text has multi-byte characters before and between
// the expressions, where a code point index and a byte offset differ.
func TestLocatorFindsTheExpressionOfAContext(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT id, amount + 1 FROM orders WHERE id = 1 AND status IN ('a', 'b') ORDER BY amount",
		"SELECT 'é€𝄞' AS \"näive\", id FROM orders WHERE name = 'ü' AND id = 1 AND (amount > 2 OR CASE WHEN id = 3 THEN true ELSE false END)",
		"SELECT * FROM orders o JOIN customers c ON o.customer_id = c.id AND c.name <> 'ß' WHERE EXISTS (SELECT 1 FROM c2 WHERE c2.k = o.id)",
	} {
		root := parseStatementForTest(t, sql)
		found := 0
		for _, ctx := range exprCtxs(root) {
			s := astStateOf(ctx)
			if s == nil {
				t.Fatalf("%s: no state for %q", sql, ctx.GetText())
			}
			e := s.exprOf(ctx)
			if e == nil {
				continue
			}
			found++
			if got, want := textOfNode(s, e), canonicalTextOf(ctx); got != want {
				t.Errorf("%s: the expression of %q spans %q", sql, want, got)
			}
		}
		// Every clause expression is found: the WHERE, the ON and each select item.
		if found == 0 || found < len(exprCtxs(root))/2 {
			t.Errorf("%s: %d of %d contexts have an expression", sql, found, len(exprCtxs(root)))
		}
	}
}

// A statement's parse tree has one state, found again from any of its contexts,
// and the AST of the statement is built once.
func TestLocatorKeepsOneStatePerTree(t *testing.T) {
	t.Parallel()
	root := parseStatementForTest(t, "SELECT a + 1 FROM t WHERE a = 2")
	ctxs := exprCtxs(root)
	first := astStateOf(ctxs[0])
	for _, ctx := range ctxs {
		if got := astStateOf(ctx); got != first {
			t.Fatalf("the context %q has a state of its own", ctx.GetText())
		}
	}
	built := first.doc.load()
	if built == nil {
		t.Fatalf("the AST of the statement was not built: %v", first.doc.err)
	}
	if again := first.doc.load(); again != built {
		t.Error("the AST was built twice")
	}
	other := astStateOf(exprCtxs(parseStatementForTest(t, "SELECT a + 1 FROM t WHERE a = 2"))[0])
	if other == first {
		t.Error("two trees share a state")
	}
	if other.doc != first.doc {
		t.Error("the same text, parsed again, built its AST again")
	}
}

// parseStatement attaches the state before any walk, with the text it holds.
func TestParseCacheAttachesTheState(t *testing.T) {
	t.Parallel()
	var c ParseCache
	st, err := c.parseStatement("SELECT a FROM t WHERE a = 1")
	if err != nil {
		t.Fatal(err)
	}
	s, ok := parser.Attachment(st.root.GetStart().GetInputStream()).(*astState)
	if !ok || s.doc.text != "SELECT a FROM t WHERE a = 1" || s.top != st.root {
		t.Fatalf("the cached statement has state %+v", s)
	}
	again, _ := c.parseStatement("SELECT a FROM t WHERE a = 1")
	if again != st || astStateOf(exprCtxs(again.root)[0]) != s {
		t.Error("a cache hit does not keep the state")
	}
}

// Fragments, which the planner synthesizes and parses on their own, locate like a
// statement does.
func TestLocatorFindsFragments(t *testing.T) {
	t.Parallel()
	ex, err := parser.ParseExpression("o.a = c.a AND o.b = c.b")
	if err != nil {
		t.Fatal(err)
	}
	s := astStateOf(ex)
	if s == nil || s.doc.kind != astExpression {
		t.Fatalf("the expression fragment has state %+v", s)
	}
	if e := s.exprOf(ex); e == nil || textOfNode(s, e) != "o.a = c.a AND o.b = c.b" {
		t.Errorf("the fragment's expression is %v", e)
	}
	q, err := parser.ParseView("SELECT a FROM t WHERE a IN (SELECT b FROM u)")
	if err != nil {
		t.Fatal(err)
	}
	qs := astStateOf(q)
	if qs == nil || qs.doc.kind != astQuery {
		t.Fatalf("the query fragment has state %+v", qs)
	}
	if n := qs.nodeOf(q); n == nil || textOfNode(qs, n) != "SELECT a FROM t WHERE a IN (SELECT b FROM u)" {
		t.Errorf("the query's node is %v", n)
	}
}

// A tree of no kind the AST parses has no state, so locating in it is an
// internal error.
func TestLocatorHasNoStateForAFunctionTree(t *testing.T) {
	t.Parallel()
	fn, err := parser.ParseFunction("CREATE FUNCTION f(a BIGINT) RETURNS BIGINT AS a + 1")
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range exprCtxs(fn) {
		if astStateOf(ctx) != nil {
			t.Errorf("the function body expression %q has a state", ctx.GetText())
		}
		s, e, err := locate(ctx)
		var apiErr *api.Error
		if s != nil || e != nil || !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
			t.Errorf("the function body expression %q was located (%v) or its error is not internal: %v", ctx.GetText(), e, err)
		}
	}
}

// The AST query of an EXISTS or a scalar subquery, which are the ones the walker
// plans, maps back to the ANTLR query context the subquery planner plans: the one
// that spans the same text. The query of an IN is not planned by the walker.
func TestLocatorMapsAnASTQueryToItsContext(t *testing.T) {
	t.Parallel()
	const sql = "SELECT 'é', id FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.k = t.id) AND id = (SELECT MAX(x) FROM v) AND id IN (SELECT y FROM w)"
	root := parseStatementForTest(t, sql)
	s := astStateOf(exprCtxs(root)[0])
	stmt := s.doc.load()
	if stmt == nil {
		t.Fatal(s.doc.err)
	}
	var queries []ast.QueryExpr
	ast.Inspect(stmt, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ExistsExpr:
			queries = append(queries, x.Query())
		case *ast.SubqueryExpr:
			queries = append(queries, x.Query())
		}
		return true
	})
	if len(queries) != 2 {
		t.Fatalf("found %d subqueries, want 2", len(queries))
	}
	for _, q := range queries {
		ctx, ok := s.queryCtx(q)
		if !ok {
			t.Fatalf("no context for the query %q", textOfNode(s, q))
		}
		if got, want := canonicalTextOf(ctx), textOfNode(s, q); got != want {
			t.Errorf("the context of %q spans %q", want, got)
		}
	}
}

// The tables in force are a stack by use, not by release: taking one out leaves
// the others in order, and the innermost is the newest still held.
func TestLocatorTablesInForce(t *testing.T) {
	t.Parallel()
	s := astStateOf(exprCtxs(parseStatementForTest(t, "SELECT 1"))[0])
	a := expr.NewBindings(nil, nil, nil)
	b := expr.NewBindings(nil, a, nil)
	if s.table() != nil {
		t.Fatal("a new statement has a table")
	}
	releaseA := s.use(a)
	releaseB := s.use(b)
	if s.table() != b {
		t.Error("the newest table is not in force")
	}
	releaseA() // out of order: the statement's own table goes first
	if s.table() != b {
		t.Error("releasing the older table changed the table in force")
	}
	releaseB()
	releaseB() // a second release does nothing
	if s.table() != nil {
		t.Error("a table stayed in force after its release")
	}
	s.use(nil)() // a nil table is no table
	if s.table() != nil {
		t.Error("a nil table is in force")
	}
}

// The AST of a text is shared by the trees of it while it is among the recent
// ones, and the sharing is bounded.
func TestLocatorSharesAndBoundsDocuments(t *testing.T) {
	first := docFor(astStatement, "SELECT 1 FROM share_bound")
	if docFor(astStatement, "SELECT 1 FROM share_bound") != first {
		t.Error("a text has two documents")
	}
	if docFor(astQuery, "SELECT 1 FROM share_bound") == first {
		t.Error("two kinds share a document")
	}
	for i := range astDocEntries + 1 {
		docFor(astStatement, fmt.Sprintf("SELECT %d FROM share_bound_%d", i, i))
	}
	if docFor(astStatement, "SELECT 1 FROM share_bound") == first {
		t.Error("the cache is not bounded: the oldest document is still there")
	}
	long := "SELECT 1 FROM t WHERE x = '" + strings.Repeat("a", parseCacheMaxText) + "'"
	one, two := docFor(astStatement, long), docFor(astStatement, long)
	if one == two {
		t.Error("a statement too long to cache has a shared document")
	}
}

// Many goroutines locate in trees of one text at once: they share the document
// and each has its own state.
func TestLocatorIsSafeUnderConcurrentUse(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a, b FROM t WHERE a = 1 AND EXISTS (SELECT 1 FROM u WHERE u.k = t.a)"
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			root, err := parser.Parse(sql)
			if err != nil {
				t.Error(err)
				return
			}
			for _, ctx := range exprCtxs(root) {
				s := astStateOf(ctx)
				if e := s.exprOf(ctx); e != nil {
					_ = s.doc.tokensOf()
				}
			}
			for _, q := range queryCtxs(root) {
				s := astStateOf(q)
				if s.nodeOf(q) == nil {
					t.Errorf("no node for the query %q", q.GetText())
				}
			}
		})
	}
	wg.Wait()
}

func whereCtxOf(t *testing.T, root antlr.Tree) antlrgen.IExpressionContext {
	t.Helper()
	var found antlrgen.IExpressionContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if w, ok := n.(antlrgen.IWhereExprContext); ok && found == nil {
			found = w.Expression()
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(root)
	if found == nil {
		t.Fatal("no WHERE clause")
	}
	return found
}

// The planner's structural EXISTS guards answer over the AST, in every position
// the statements put an EXISTS or a subquery in, and each answers both ways.
func TestExistsGuardsAnswerOverTheAST(t *testing.T) {
	t.Parallel()
	const sub = "EXISTS (SELECT 1 FROM u WHERE u.k = t.id)"
	var yes, no [3]int
	for _, c := range []struct {
		where                         string
		exists, scalarPosition, query bool
	}{
		{sub, true, false, false},
		{"NOT " + sub, true, false, false},
		{"(" + sub + ")", true, false, false},
		{"id = 1", false, false, false},
		{"id IN (1, 2)", false, false, false},
		{"id = 1 AND " + sub, true, false, false},
		{"CASE WHEN " + sub + " THEN 1 END = 1", true, true, false},
		{"(" + sub + ") = TRUE", true, true, false},
		{"id = (SELECT 1)", false, false, true},
		{"id IN (SELECT y FROM w)", false, false, true},
		// the EXISTS of a nested query is that query's own
		{"id IN (SELECT y FROM w WHERE " + sub + ")", false, false, true},
		{"id = (SELECT MAX(y) FROM w WHERE CASE WHEN " + sub + " THEN 1 END = 1)", false, false, true},
	} {
		sql := "SELECT id FROM t WHERE " + c.where
		ctx := whereCtxOf(t, parseStatementForTest(t, sql))
		for i, g := range []struct {
			name string
			got  func() (bool, error)
			want bool
		}{
			{"containsExistsAtom", func() (bool, error) { return containsExistsAtom(ctx) }, c.exists},
			{"whereExistsInScalarPosition", func() (bool, error) { return whereExistsInScalarPosition(ctx) }, c.scalarPosition},
			{"containsSubqueryAtom", func() (bool, error) { return containsSubqueryAtom(ctx) }, c.query},
		} {
			got, err := g.got()
			if err != nil || got != g.want {
				t.Errorf("%s of %q = %v, %v, want %v", g.name, c.where, got, err, g.want)
			}
			if got {
				yes[i]++
			} else {
				no[i]++
			}
		}
	}
	for i, name := range []string{"containsExistsAtom", "whereExistsInScalarPosition", "containsSubqueryAtom"} {
		if yes[i] == 0 || no[i] == 0 {
			t.Errorf("%s answered true %d times and false %d times: it proves nothing", name, yes[i], no[i])
		}
	}
}

// An INSERT … SELECT whose SELECT-body WHERE buries an EXISTS in a scalar is
// found from the INSERT, and a nested query's WHERE is not the INSERT's.
func TestAnyWhereExistsInScalarPositionOfAnInsert(t *testing.T) {
	t.Parallel()
	const sub = "EXISTS (SELECT 1 FROM v)"
	for _, c := range []struct {
		sql  string
		want bool
	}{
		{"INSERT INTO t SELECT x FROM u WHERE CASE WHEN " + sub + " THEN 1 END = 1", true},
		{"INSERT INTO t SELECT x FROM u WHERE " + sub, false},
		{"INSERT INTO t SELECT x FROM u WHERE x = 1", false},
		{"INSERT INTO t SELECT x FROM u", false},
		{"INSERT INTO t SELECT x FROM u WHERE x = (SELECT MAX(y) FROM w WHERE CASE WHEN " + sub + " THEN 1 END = 1)", false},
	} {
		var ins antlrgen.IInsertStatementContext
		var visit func(antlr.Tree)
		visit = func(n antlr.Tree) {
			if i, ok := n.(antlrgen.IInsertStatementContext); ok && ins == nil {
				ins = i
			}
			for i := range n.GetChildCount() {
				visit(n.GetChild(i))
			}
		}
		visit(parseStatementForTest(t, c.sql))
		if ins == nil {
			t.Fatalf("no INSERT in %q", c.sql)
		}
		got, err := anyWhereExistsInScalarPosition(ins)
		if err != nil || got != c.want {
			t.Errorf("anyWhereExistsInScalarPosition(%q) = %v, %v, want %v", c.sql, got, err, c.want)
		}
	}
}

// A guard over a tree the AST has no node for is an internal error, not an
// answer.
func TestGuardsOverATreeWithoutAnASTNodeFail(t *testing.T) {
	t.Parallel()
	fn, err := parser.ParseFunction("CREATE FUNCTION f(a BIGINT) RETURNS BIGINT AS a + 1")
	if err != nil {
		t.Fatal(err)
	}
	ctxs := exprCtxs(fn)
	if len(ctxs) == 0 {
		t.Fatal("no expression in the function")
	}
	ctx := ctxs[0]
	exprshadow.ExpectUnlocated(ctx)
	var apiErr *api.Error
	if _, err := containsExistsAtom(ctx); !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
		t.Errorf("containsExistsAtom: %v, want the internal error", err)
	}
	if _, err := containsSubqueryAtom(ctx); err == nil {
		t.Error("containsSubqueryAtom: no error")
	}
	if _, err := whereExistsInScalarPosition(ctx); err == nil {
		t.Error("whereExistsInScalarPosition: no error")
	}
	if _, err := anyWhereExistsInScalarPosition(ctx); err == nil {
		t.Error("anyWhereExistsInScalarPosition: no error")
	}
	if err := rejectWindowedAggregate(ctx); err == nil {
		t.Error("rejectWindowedAggregate: no error")
	}
	if err := rejectArrayAggOrderBy(ctx); err == nil {
		t.Error("rejectArrayAggOrderBy: no error")
	}
	// Every one of the six guards told the harness of the context.
	if exprshadow.Enabled() {
		if got := exprshadow.UnlocatedSeen(ctx); got != 6 {
			t.Errorf("the harness was told of the unlocated context %d times, want 6", got)
		}
	}
	// A nil tree has nothing to guard.
	if got, err := containsExistsAtom(nil); got || err != nil {
		t.Errorf("containsExistsAtom(nil) = %v, %v", got, err)
	}
	if err := rejectWindowedAggregate(nil); err != nil {
		t.Errorf("rejectWindowedAggregate(nil) = %v", err)
	}
}

// The aggregate guards reject the statements they should, and ARRAY_AGG's
// options are read off its call.
func TestAggregateGuardsOverTheAST(t *testing.T) {
	t.Parallel()
	rejectedWindowed, rejectedOrderBy := 0, 0
	for _, c := range []struct {
		sql               string
		windowed, orderBy bool
	}{
		{"SELECT SUM(x) OVER (PARTITION BY y) FROM t", true, false},
		{"SELECT ARRAY_AGG(x) OVER (PARTITION BY y) FROM t", true, false},
		{"SELECT ARRAY_AGG(DISTINCT x) FROM t", true, false},
		{"SELECT ARRAY_AGG(x ORDER BY y) FROM t", false, true},
		{"SELECT ARRAY_AGG(x) FROM t", false, false},
		{"SELECT ARRAY_AGG(x IGNORE NULLS) FROM t", false, false},
		{"SELECT x FROM t WHERE EXISTS (SELECT SUM(a) OVER (PARTITION BY b) FROM u)", true, false},
		{"INSERT INTO t SELECT SUM(a) OVER (ORDER BY b) FROM u", true, false},
		{"DELETE FROM t WHERE x IN (SELECT ARRAY_AGG(a ORDER BY b) FROM u)", false, true},
		{"SELECT x FROM t", false, false},
	} {
		root := parseStatementForTest(t, c.sql)
		windowed, orderBy := false, false
		// A DML statement is guarded as a whole, a query by itself.
		trees := []antlr.Tree{}
		for _, q := range queryCtxs(root) {
			trees = append(trees, q)
		}
		var findDML func(antlr.Tree)
		findDML = func(n antlr.Tree) {
			if d, ok := n.(antlrgen.IDmlStatementContext); ok {
				trees = append(trees, d)
				return
			}
			for i := range n.GetChildCount() {
				findDML(n.GetChild(i))
			}
		}
		findDML(root)
		for _, tree := range trees {
			if err := rejectWindowedAggregate(tree); err != nil {
				windowed = true
			}
			if err := rejectArrayAggOrderBy(tree); err != nil {
				orderBy = true
			}
		}
		if windowed != c.windowed || orderBy != c.orderBy {
			t.Errorf("%s: windowed %v, ORDER BY %v, want %v and %v", c.sql, windowed, orderBy, c.windowed, c.orderBy)
		}
		if windowed {
			rejectedWindowed++
		}
		if orderBy {
			rejectedOrderBy++
		}
	}
	if rejectedWindowed < 4 || rejectedOrderBy < 2 {
		t.Errorf("the guards rejected %d windowed and %d ORDER BY statements: the corpus does not exercise them", rejectedWindowed, rejectedOrderBy)
	}
	for _, c := range []struct {
		sql    string
		ignore bool
		limit  int
	}{
		{"SELECT ARRAY_AGG(x) FROM t", false, values.ArrayAggNoLimit},
		{"SELECT ARRAY_AGG(x IGNORE NULLS) FROM t", true, values.ArrayAggNoLimit},
		{"SELECT ARRAY_AGG(x LIMIT 3) FROM t", false, 3},
	} {
		var awf *antlrgen.AggregateWindowedFunctionContext
		var find func(antlr.Tree)
		find = func(n antlr.Tree) {
			if a, ok := n.(*antlrgen.AggregateWindowedFunctionContext); ok && awf == nil {
				awf = a
			}
			for i := range n.GetChildCount() {
				find(n.GetChild(i))
			}
		}
		find(parseStatementForTest(t, c.sql))
		ig, lim, err := arrayAggOptions(awf)
		if err != nil || ig != c.ignore || lim != c.limit {
			t.Errorf("arrayAggOptions(%q) = %v %d %v, want %v %d", awf.GetText(), ig, lim, err, c.ignore, c.limit)
		}
	}
}
