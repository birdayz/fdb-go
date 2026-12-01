package planner

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

func simpleTablesOf(tree antlr.Tree) []*antlrgen.SimpleTableContext {
	var out []*antlrgen.SimpleTableContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if st, ok := n.(*antlrgen.SimpleTableContext); ok {
			out = append(out, st)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(tree)
	return out
}

// pairingTally is what a corpus pairing run covered.
type pairingTally struct {
	statements, noAST, blocks, notExtracted, notBound, bound int
	// Of the bound blocks.
	onJoins, commaJoins, outerJoins, usingJoins         int
	groupKeys, exprKeys, selectItemKeys, bareKeys       int
	having, qualifyAsHaving, qualifyAfter, qualifyPlain int
	aggregates, nonASCII, nested                        int
	failures                                            []string
}

func (p *pairingTally) String() string {
	counts := *p
	counts.failures = nil
	return fmt.Sprintf("%+v", counts)
}

// pairStatement runs every SELECT block of sql through the planner's classifier
// and the pairing, as the planner's two build sites do.
func (p *pairingTally) pairStatement(sql string) {
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		return
	}
	if docFor(astStatement, sql).load() == nil {
		p.noAST++
		return
	}
	p.statements++
	text, _ := exprshadow.TextOf(st.root)
	br := exprshadow.BridgeFor(text)
	ascii := utf8.RuneCountInString(sql) == len(sql)
	for _, block := range simpleTablesOf(st.root) {
		p.blocks++
		sq, err := extractFromSimpleTable(block)
		if err != nil {
			p.notExtracted++
			continue
		}
		if !needsBinding(sq) {
			p.notBound++
			continue
		}
		if err := bindBlock(sq); err != nil {
			p.failures = append(p.failures, fmt.Sprintf("%v\n  block: %s\n  sql: %s", err, block.GetText(), sql))
			continue
		}
		want, ok := br.SelectQuery(block)
		if !ok || sq.bound == nil || sq.bound.block.Query.Pos() != want.Pos() {
			p.failures = append(p.failures, "the bound block is not the bridge's: "+sql)
			continue
		}
		p.bound++
		p.tally(sq, ascii)
		if len(simpleTablesOf(st.root)) > 1 {
			p.nested++
		}
	}
}

func (p *pairingTally) tally(sq *selectQuery, ascii bool) {
	for _, j := range sq.joins {
		switch {
		case len(j.usingColTexts) > 0:
			p.usingJoins++
		case j.onExpr != nil:
			p.onJoins++
		}
		if j.fromComma {
			p.commaJoins++
		}
		if j.joinType != joinTypeInner {
			p.outerJoins++
		}
	}
	for i, k := range sq.groupBy {
		p.groupKeys++
		switch {
		case k.expr == nil:
			p.bareKeys++
		case sq.bound.state.exprOf(k.expr) == sq.bound.block.GroupBy[i].Expr():
			p.exprKeys++
		default:
			p.selectItemKeys++
		}
	}
	switch {
	case sq.havingIsQualify:
		p.qualifyAsHaving++
	case sq.havingExpr != nil:
		p.having++
	}
	if sq.qualifyAfterAggregate != nil {
		p.qualifyAfter++
	}
	if sq.qualifyExpr != nil {
		p.qualifyPlain++
	}
	if len(sq.aggCols) > 0 {
		p.aggregates++
	}
	if !ascii {
		p.nonASCII++
	}
}

// Every SELECT block the planner classifies pairs with its AST, over the yamsql
// corpora and the repository SQL corpus: each block with an ON, GROUP BY, aggregate
// or HAVING is located, bound and paired, and none fails.
func TestBlockPairsOverTheSQLCorpora(t *testing.T) {
	t.Parallel()
	all, repo := loadInspectCorpus(t)
	for _, c := range []struct {
		name    string
		sqls    []string
		minimum pairingTally
	}{
		// The floors are about 70% of the measured population (5975 statements and
		// 1197 bound blocks over the yamsql corpora, 472 and 101 over the repository
		// corpus), so a corpus that thins out fails.
		{"yamsql", all[:len(all)-repo], pairingTally{
			statements: 4000, bound: 800, onJoins: 140, commaJoins: 55, outerJoins: 70, usingJoins: 1,
			groupKeys: 550, exprKeys: 25, selectItemKeys: 2, bareKeys: 500, having: 90, qualifyAsHaving: 1,
			qualifyPlain: 2, aggregates: 700, nested: 190,
		}},
		{"repository SQL corpus", all[len(all)-repo:], pairingTally{
			statements: 330, bound: 70, onJoins: 25, commaJoins: 3, outerJoins: 10, groupKeys: 40,
			exprKeys: 8, bareKeys: 30, having: 12, qualifyAsHaving: 1, qualifyAfter: 1, aggregates: 50, nested: 25,
		}},
		// The shapes the corpora are thin on: non-ASCII text, positional and
		// alias keys over expressions, USING beside ON, QUALIFY after HAVING.
		{"handwritten", handwrittenPairing, pairingTally{
			statements: 6, bound: 6, onJoins: 3, usingJoins: 1, groupKeys: 5, exprKeys: 1, selectItemKeys: 2, bareKeys: 2,
			having: 3, qualifyAfter: 1, aggregates: 5, nonASCII: 3,
		}},
	} {
		var tally pairingTally
		for _, sql := range c.sqls {
			tally.pairStatement(sql)
		}
		t.Logf("%s: %d queries: %s", c.name, len(c.sqls), &tally)
		if n := len(tally.failures); n > 0 {
			t.Errorf("%s: %d blocks failed to pair (first %d):\n%s", c.name, n, min(n, 5), strings.Join(tally.failures[:min(n, 5)], "\n"))
		}
		floor := c.minimum
		for _, f := range []struct {
			what      string
			got, want int
		}{
			{"statements", tally.statements, floor.statements},
			{"bound blocks", tally.bound, floor.bound},
			{"ON joins", tally.onJoins, floor.onJoins},
			{"GROUP BY keys", tally.groupKeys, floor.groupKeys},
			{"HAVING", tally.having, floor.having},
			{"aggregated blocks", tally.aggregates, floor.aggregates},
			{"non-ASCII blocks", tally.nonASCII, floor.nonASCII},
			{"comma joins", tally.commaJoins, floor.commaJoins},
			{"outer joins", tally.outerJoins, floor.outerJoins},
			{"USING joins", tally.usingJoins, floor.usingJoins},
			{"expression keys", tally.exprKeys, floor.exprKeys},
			{"bare keys", tally.bareKeys, floor.bareKeys},
			{"SELECT-item keys", tally.selectItemKeys, floor.selectItemKeys},
			{"QUALIFY as HAVING", tally.qualifyAsHaving, floor.qualifyAsHaving},
			{"QUALIFY after HAVING", tally.qualifyAfter, floor.qualifyAfter},
			{"plain QUALIFY", tally.qualifyPlain, floor.qualifyPlain},
			{"nested blocks", tally.nested, floor.nested},
		} {
			if f.got < f.want {
				t.Errorf("%s: only %d %s paired, want at least %d: the corpus population is too small to be meaningful", c.name, f.got, f.what, f.want)
			}
		}
	}
}

var handwrittenPairing = []string{
	"SELECT 'héllo😀' AS s, COUNT(\"é\") FROM \"tä\" JOIN \"ü\" ON \"tä\".\"é\" = \"ü\".\"ß\" WHERE \"tä\".n = '日本語' GROUP BY \"é\" HAVING SUM(\"é\" * 2) > 3",
	"SELECT \"é\" + 1 AS \"ü\", COUNT(*) FROM \"tä\" GROUP BY \"é\" + 1 HAVING COUNT(*) > 1",
	"SELECT a + 1, COUNT(*) AS \"ñ\" FROM t JOIN u ON t.i = u.i GROUP BY 1",
	"SELECT v / 10 AS bucket, COUNT(*) FROM t GROUP BY bucket",
	"SELECT * FROM t JOIN u USING (id) JOIN w ON u.k = w.k",
	"SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1 QUALIFY ROW_NUMBER() OVER (ORDER BY a) <= 2",
}

// expectAllUnlocated declares the nodes of tree, and the contexts of sq's
// clauses, as expected to be reported unlocated.
func expectAllUnlocated(tree antlr.Tree, sq *selectQuery) {
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		exprshadow.ExpectUnlocated(n)
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(tree)
	for _, j := range sq.joins {
		if j.onExpr != nil {
			exprshadow.ExpectUnlocated(j.onExpr)
		}
	}
}

func classifiedBlock(t *testing.T, sql string) (*antlrgen.SimpleTableContext, *selectQuery) {
	t.Helper()
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	tables := simpleTablesOf(st.root)
	sq, err := extractFromSimpleTable(tables[0])
	if err != nil {
		t.Fatalf("extract %q: %v", sql, err)
	}
	return tables[0], sq
}

// Swapping two entries of a legacy list, dropping one, or changing what it says,
// makes the pairing fail closed: the control passes, the mutation is applied, and
// the failure is the internal no-AST error.
func TestPairBlockFailsOnAMutatedLegacyList(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		mutate    func(sq *selectQuery, block *antlrgen.SimpleTableContext) bool // reports whether it changed anything
	}{
		{"swapped joins", "SELECT * FROM a JOIN b ON a.x = b.x JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.joins[0].onExpr
			sq.joins[0], sq.joins[1] = sq.joins[1], sq.joins[0]
			return sq.joins[0].onExpr != before
		}},
		{"dropped join", "SELECT * FROM a JOIN b ON a.x = b.x JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			n := len(sq.joins)
			sq.joins = sq.joins[:1]
			return len(sq.joins) != n
		}},
		{"a join type changed", "SELECT * FROM a LEFT JOIN b ON a.x = b.x", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.joins[0].joinType
			sq.joins[0].joinType = joinTypeInner
			return sq.joins[0].joinType != before
		}},
		{"a comma item made a join part", "SELECT * FROM a, b JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.joins[0].fromComma
			sq.joins[0].fromComma = false
			return before
		}},
		{"an ON from the wrong join", "SELECT * FROM a JOIN b ON a.x = b.x JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.joins[1].onExpr
			sq.joins[1].onExpr = sq.joins[0].onExpr
			return sq.joins[1].onExpr != before
		}},
		{"a USING list dropped", "SELECT * FROM a JOIN b USING (x, y) JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			n := len(sq.joins[0].usingColTexts)
			sq.joins[0].usingColTexts = sq.joins[0].usingColTexts[:1]
			return len(sq.joins[0].usingColTexts) != n
		}},
		{"a USING join made an ON", "SELECT * FROM a JOIN b USING (x) JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			n := len(sq.joins[0].usingColTexts)
			sq.joins[0].usingColTexts = nil
			return n > 0
		}},
		{"an ON dropped", "SELECT * FROM a JOIN b ON a.x = b.x JOIN c ON b.y = c.y", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			had := sq.joins[0].onExpr != nil
			sq.joins[0].onExpr = nil
			return had
		}},
		{"swapped expression keys", "SELECT a + 1, b * 2, COUNT(*) FROM t GROUP BY a + 1, b * 2", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.groupBy[0].expr
			sq.groupBy[0], sq.groupBy[1] = sq.groupBy[1], sq.groupBy[0]
			return sq.groupBy[0].expr != before && before != nil && sq.groupBy[0].expr != nil
		}},
		{"swapped bare keys", "SELECT a, b, COUNT(*) FROM t GROUP BY a, b", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.groupBy[0].bare
			sq.groupBy[0], sq.groupBy[1] = sq.groupBy[1], sq.groupBy[0]
			return sq.groupBy[0].bare != before && sq.groupBy[0].expr == nil
		}},
		{"a key dropped", "SELECT a, b, COUNT(*) FROM t GROUP BY a, b", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			n := len(sq.groupBy)
			sq.groupBy = sq.groupBy[:1]
			return len(sq.groupBy) != n
		}},
		{"HAVING dropped", "SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			had := sq.havingExpr != nil
			sq.havingExpr = nil
			return had
		}},
		{"HAVING made a QUALIFY", "SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1", func(sq *selectQuery, _ *antlrgen.SimpleTableContext) bool {
			before := sq.havingIsQualify
			sq.havingIsQualify = true
			return !before
		}},
		{"HAVING from the select list", "SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1", func(sq *selectQuery, block *antlrgen.SimpleTableContext) bool {
			before := sq.havingExpr
			item, ok := block.SelectElements().AllSelectElement()[0].(*antlrgen.SelectExpressionElementContext)
			sq.havingExpr = item.Expression()
			return ok && sq.havingExpr != before
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, control := classifiedBlock(t, tc.sql)
			if err := bindBlock(control); err != nil {
				t.Fatalf("the control block does not pair: %v", err)
			}
			block, sq := classifiedBlock(t, tc.sql)
			if !tc.mutate(sq, block) {
				t.Fatal("the mutation did not change the legacy list")
			}
			expectAllUnlocated(block, sq)
			requireNoAST(t, "mutated", bindBlock(sq))
			if sq.bound != nil {
				t.Error("a block that failed to pair is bound")
			}
		})
	}
}

// A block the AST has no query for, or a clause the block does not span, is
// reported to the harness and fails as the internal no-AST error; a block with
// nothing to bind never asks.
func TestUnlocatedBlockFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a, COUNT(*) FROM t JOIN u ON t.id = u.id GROUP BY a"
	for _, tc := range []struct{ name, astText string }{
		{"another statement", "SELECT 1"},
		{"a block of another span", "SELECT a, COUNT(*) FROM t JOIN u ON t.id = u.id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := parseWithoutAST(t, sql, tc.astText)
			block := simpleTablesOf(root)[0]
			sq, err := extractFromSimpleTable(block)
			if err != nil {
				t.Fatal(err)
			}
			if !needsBinding(sq) {
				t.Fatal("the block needs no binding")
			}
			requireNoAST(t, "bind", bindBlock(sq))
			if sq.bound != nil {
				t.Error("an unlocated block is bound")
			}
			if exprshadow.Enabled() && exprshadow.UnlocatedSeen(block) != 1 {
				t.Errorf("%d reports of the block to the harness, want 1", exprshadow.UnlocatedSeen(block))
			}
			// The failure is the block's, once located: asking again says the same.
			requireNoAST(t, "bind again", bindBlock(sq))
			if _, err := sq.block.get(); err == nil {
				t.Error("the block located on a second ask")
			}
		})
	}
	t.Run("no tokens", func(t *testing.T) {
		t.Parallel()
		ctx := antlrgen.NewSimpleTableContext(nil, antlrgen.NewEmptyQueryTermContext())
		exprshadow.ExpectUnlocated(ctx)
		if _, err := newBlockRef(ctx).get(); internalWalkError(err) == nil {
			t.Errorf("a context with no tokens located: %v", err)
		}
	})
	t.Run("nothing to bind", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, "SELECT order_id FROM Order", "SELECT 1")
		sq, err := extractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		if needsBinding(sq) {
			t.Fatal("a block with no ON, GROUP BY, aggregate or HAVING needs binding")
		}
		if _, err := NewPlanVisitor(buildTestMetaData(t)).VisitQuery(root.Statements().AllStatement()[0].SelectStatement().Query()); err != nil {
			t.Errorf("a block with nothing to bind asked for its AST: %v", err)
		}
		if sq.block == nil || sq.block.bound != nil || sq.block.err != nil {
			t.Error("a block with nothing to bind was located")
		}
	})
	t.Run("no classification", func(t *testing.T) {
		t.Parallel()
		sq := &selectQuery{selectClassification: selectClassification{groupBy: []groupKeyRef{{bare: "A"}}}}
		if !needsBinding(sq) || bindBlock(sq) != nil {
			t.Error("a selectQuery no classification made is bound or refused")
		}
	})
}

func TestNeedsBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sql  string
		want bool
	}{
		{"SELECT a FROM t", false},
		{"SELECT a FROM t WHERE a > 1", false},
		{"SELECT COUNT(*) FROM t", false},
		{"SELECT a FROM t, u", false},
		{"SELECT a FROM t JOIN u", false},
		{"SELECT a FROM t JOIN u USING (id)", false},
		{"SELECT a FROM t JOIN u ON t.id = u.id", true},
		{"SELECT a FROM t JOIN u USING (id) JOIN w ON u.k = w.k", true},
		{"SELECT SUM(a) FROM t", true},
		{"SELECT a FROM t GROUP BY a", true},
		{"SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1", true},
	} {
		_, sq := classifiedBlock(t, tc.sql)
		if got := needsBinding(sq); got != tc.want {
			t.Errorf("%q: needsBinding = %v, want %v", tc.sql, got, tc.want)
		}
	}
}

// Blocks of a tree that is not a statement of the parse cache: a view, a SQL
// function's expansion, an expression-less RETURNING graft, and a USING join the
// planner retargets, all pair through the state of their own text.
func TestBlockPairsSynthesizedTrees(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	const body = "SELECT o.price, COUNT(*) AS n FROM Order o JOIN Customer c ON o.price = c.price GROUP BY o.price HAVING COUNT(*) > 0"

	pairAll := func(t *testing.T, tree antlr.Tree, wantBlocks int) {
		t.Helper()
		tables := simpleTablesOf(tree)
		if len(tables) != wantBlocks {
			t.Fatalf("%d blocks, want %d", len(tables), wantBlocks)
		}
		for _, st := range tables {
			sq, err := extractFromSimpleTable(st)
			if err != nil {
				t.Fatal(err)
			}
			if err := bindBlock(sq); err != nil {
				t.Errorf("%q: %v", st.GetText(), err)
			}
			if sq.bound == nil || sq.bound.block.Query == nil {
				t.Errorf("%q is not bound", st.GetText())
			}
		}
	}

	t.Run("view", func(t *testing.T) {
		t.Parallel()
		view, err := parser.ParseView(body)
		if err != nil {
			t.Fatal(err)
		}
		pairAll(t, view, 1)
		if s := astStateOf(simpleTablesOf(view)[0]); s == nil || s.doc.kind != astQuery {
			t.Errorf("a view is not read through a query document: %v", s)
		}
	})
	t.Run("SQL function", func(t *testing.T) {
		t.Parallel()
		fn, err := parseSQLFunction("CREATE FUNCTION f() AS " + body)
		if err != nil {
			t.Fatal(err)
		}
		if err := compileSQLFunction(fn, md, defaultEmbeddedTemplate); err != nil {
			t.Fatalf("the function does not compile: %v", err)
		}
		q, err := parseQueryWithFunctions("SELECT * FROM ("+fn.body+") AS F", metaDataFunctions(md))
		if err != nil {
			t.Fatal(err)
		}
		pairAll(t, q, 2)
	})
	t.Run("expanded function text", func(t *testing.T) {
		t.Parallel()
		fn, err := parseSQLFunction("CREATE FUNCTION f(IN lo BIGINT) AS SELECT o.price, COUNT(*) AS n FROM Order o JOIN Customer c ON o.price = c.price WHERE o.order_id > lo GROUP BY o.price")
		if err != nil {
			t.Fatal(err)
		}
		calls, err := parser.ParseView("SELECT * FROM f(5) AS F")
		if err != nil {
			t.Fatal(err)
		}
		tf, ok := collectTableFunctionCalls(calls)[0].TableFunction().(*antlrgen.TableFunctionContext)
		if !ok {
			t.Fatal("no table function call")
		}
		call, err := fn.invocation(tf, "F", 1)
		if err != nil {
			t.Fatal(err)
		}
		q, err := parser.ParseView("SELECT F.price FROM " + call)
		if err != nil {
			t.Fatalf("expanded text %q: %v", call, err)
		}
		pairAll(t, q, 4)
	})
	t.Run("DML RETURNING", func(t *testing.T) {
		t.Parallel()
		q, err := parser.ParseView(`SELECT 1 FROM "` + dmlReturningSource + `"`)
		if err != nil {
			t.Fatal(err)
		}
		root, err := parser.Parse("SELECT a, b FROM t")
		if err != nil {
			t.Fatal(err)
		}
		elements := simpleTablesOf(root)[0].SelectElements()
		if err := graftSelectElements(q, elements); err != nil {
			t.Fatal(err)
		}
		pairAll(t, q, 1)
		sq, err := extractFromSimpleTable(simpleTablesOf(q)[0])
		if err != nil {
			t.Fatal(err)
		}
		if needsBinding(sq) {
			t.Error("a RETURNING block needs binding")
		}
	})
	t.Run("USING retarget", func(t *testing.T) {
		t.Parallel()
		for _, sql := range []string{
			"SELECT o.price, COUNT(*) FROM Order o JOIN Customer c USING (price) GROUP BY o.price",
			"SELECT o.price FROM Order o JOIN Customer c USING (price) JOIN Customer d ON c.price = d.price",
		} {
			root, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			attachStatementAST(root, sql)
			q := root.Statements().AllStatement()[0].SelectStatement().Query()
			if _, err := NewPlanVisitor(md).VisitQuery(q); err != nil {
				t.Errorf("%q does not plan: %v", sql, err)
			}
		}
	})
	t.Run("USING beside ON", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, "SELECT * FROM t JOIN u USING (id, k) JOIN w ON u.k = w.k")
		if err := bindBlock(sq); err != nil {
			t.Fatal(err)
		}
		if len(sq.joins) != 2 || len(sq.joins[0].usingColTexts) != 2 || sq.joins[1].onExpr == nil {
			t.Errorf("the block is not the USING-beside-ON shape: %+v", sq.joins)
		}
	})
	t.Run("non-ASCII", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, "SELECT 'héllo😀' AS s, COUNT(\"é\") FROM \"tä\" JOIN \"ü\" ON \"tä\".\"é\" = \"ü\".\"ß\" WHERE \"tä\".n = '日本語' GROUP BY \"é\" HAVING SUM(\"é\" * 2) > 3")
		if err := bindBlock(sq); err != nil {
			t.Fatal(err)
		}
		if got := ast.Format(sq.bound.block.Having); !strings.Contains(got, "SUM") {
			t.Errorf("HAVING = %s", got)
		}
	})
}

// The locator finds the block of every simple table of a statement: under WITH,
// parentheses, a set operation and a derived table, each at its own span.
func TestSelectOfLocatesEveryBlock(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT a FROM t",
		"WITH c AS (SELECT a FROM t GROUP BY a) SELECT a FROM c",
		"SELECT a FROM t UNION ALL SELECT b FROM u JOIN w ON u.i = w.i",
		"(SELECT a FROM t) UNION SELECT 'é' FROM u",
		"SELECT x FROM (SELECT a AS x FROM t GROUP BY a) q WHERE x IN (SELECT b FROM u HAVING COUNT(*) > 1)",
	} {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		attachStatementAST(root, sql)
		tables := simpleTablesOf(root)
		seen := map[*ast.SelectQuery]bool{}
		for _, st := range tables {
			b, err := BlockForTesting(st)
			if err != nil {
				t.Errorf("%q: block %q: %v", sql, st.GetText(), err)
				continue
			}
			if seen[b.Query] {
				t.Errorf("%q: two blocks locate the same query", sql)
			}
			seen[b.Query] = true
			text, _ := exprshadow.TextOf(st)
			sp := b.Query.Pos()
			if utf8.RuneCountInString(text[:sp.Start.Offset]) != st.GetStart().GetStart() ||
				utf8.RuneCountInString(text[:sp.End.Offset]) != st.GetStop().GetStop()+1 {
				t.Errorf("%q: the located query spans [%d,%d), the block %d..%d", sql, sp.Start.Offset, sp.End.Offset, st.GetStart().GetStart(), st.GetStop().GetStop()+1)
			}
		}
		if len(tables) < 1 || len(seen) != len(tables) {
			t.Errorf("%q: %d blocks, %d located", sql, len(tables), len(seen))
		}
	}
}
