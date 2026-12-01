package planner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	api "fdb.dev/internal/relational/relapi"
)

// loadInspectCorpus is every distinct query of the yamsql corpora (the Java
// suite and this repository's conformance files) and of the repository SQL
// corpus the AST parser tests use.
func loadInspectCorpus(t *testing.T) (all []string, repoStatements int) {
	t.Helper()
	seen := map[string]bool{}
	for _, sql := range loadIdentityCorpus(t) {
		seen[sql] = true
		all = append(all, sql)
	}
	dir := findRepoDir("internal/relational/ast/parse/testdata")
	if dir == "" {
		t.Fatalf("repository SQL corpus not found above the working directory")
	}
	data, err := os.ReadFile(filepath.Join(dir, "repo_sql_corpus.txt"))
	if err != nil {
		t.Fatalf("read repository SQL corpus: %v", err)
	}
	for _, chunk := range strings.Split(string(data), "\n----8<----\n") {
		if sql := strings.TrimSpace(chunk); sql != "" && !seen[sql] {
			seen[sql] = true
			all = append(all, sql)
			repoStatements++
		}
	}
	return all, repoStatements
}

// TestASTInspectorsMatchLegacyOverCorpus pins every AST inspector to its ANTLR
// counterpart, by exact equality, over the SQL corpora, and reports how many
// answers of each kind that covered.
func TestASTInspectorsMatchLegacyOverCorpus(t *testing.T) {
	t.Parallel()
	queries, repo := loadInspectCorpus(t)
	rep := newInspectReport()
	for _, sql := range queries {
		checkInspectStatement(rep, realInspectors(), sql)
	}
	t.Logf("corpus: %d distinct statements (%d only in the repository SQL corpus)", len(queries), repo)
	rep.log(t, "corpus")
	// Floors are about 70% of the measured population, so a corpus that
	// quietly thins out fails, and every inspector is compared on both answers.
	for what, want := range map[string]int{
		"exprIsBareColumnRef: true":              5000,
		"exprIsBareColumnRef: false":             15000,
		"splitColumnRef: column=true":            7000,
		"splitColumnRef: column=false":           13000,
		"splitColumnRef: qualified":              2000,
		"splitColumnRef: three or more segments": 30,
		"columnNameFromExpr: ok":                 8000,
		"columnNameFromExpr: 0A000: SELECT expression: unsupported function call ":                 600,
		"columnNameFromExpr: 0A000: SELECT expression contains a predicate, not a plain column":    600,
		"columnNameFromExpr: 0A000: SELECT expression must be a column name, got expression atom ": 10000,

		"orderByOutputAliasBinding: bare=false matches=0": 100000,
		"orderByOutputAliasBinding: bare=true matches=0":  16000,
		"orderByOutputAliasBinding: bare=true matches=1":  16000,
		"orderByOutputAliasBinding: bare=true matches=2":  5000,

		"selectListPosition: true":                                      3500,
		"selectListPosition: false":                                     17000,
		"hasPositionalOrderBy: true":                                    20,
		"hasPositionalOrderBy: false":                                   5000,
		"walkScalarSubqueries: 0 callbacks":                             20000,
		"walkScalarSubqueries: 1 callbacks":                             60,
		"walkScalarSubqueries: 2 callbacks":                             1,
		"exprReferencesColumn: true":                                    13000,
		"exprReferencesColumn: false":                                   7000,
		"harvestAggregates: 0 aggregates":                               19000,
		"harvestAggregates: 1 aggregates":                               1000,
		"harvestAggregates: 2 aggregates":                               15,
		"containsNestedAggregate: true":                                 1100,
		"containsNestedAggregate: false":                                19000,
		"hasNestedAggregateInTree: true":                                3,
		"hasNestedAggregateInTree: false":                               20000,
		"containsNestedAggregateInSelectElement: true":                  2,
		"containsNestedAggregateInSelectElement: false":                 6500,
		"checkCountStar: true":                                          290,
		"checkCountStar: false":                                         6000,
		"extractAggFunc: aggregate, aliased=true":                       180,
		"extractAggFunc: aggregate, aliased=false":                      750,
		"extractAggFunc: not an aggregate element":                      5500,
		"SelectOutputAlias: alias=true":                                 700,
		"SelectOutputAlias: alias=false":                                5800,
		"extractAwfFields: bare-column argument":                        600,
		"extractAwfFields: bare-column argument, qualified":             90,
		"extractAwfFields: expression argument":                         60,
		"extractAwfFields: no argument":                                 330,
		"extractAwfFields: DISTINCT":                                    18,
		"extractAwfFields: not classified: GROUP_CONCAT":                2,
		"aggColFromAwf: equal":                                          1100,
		"canonicalTextOf: equal":                                        20000,
		"aggOperandCanonicalText: equal":                                20000,
		"bound: aggOperandCanonicalText: equal":                         20000,
		"bound: extractAwfFields: output name carries a pool reference": 25,
		"bound: extractAwfFields: bare-column argument":                 600,
		"fragment: expressions checked":                                 4500,
		"fragment: extractAwfFields: bare-column argument":              230,
	} {
		if got := rep.hits[what]; got < want {
			t.Errorf("only %d %q answers were compared, want at least %d", got, what, want)
		}
	}
	for _, key := range []string{
		"expression context with no AST expression at its span", "aggregate with no AST call at its span", "SELECT block with no AST SelectQuery",
		"bound: expression context with no AST expression at its span",
		"fragment: expression context with no AST expression at its span",
	} {
		if n := rep.unpaired[key]; n != 0 {
			t.Errorf("%d unpaired: %s", n, key)
		}
	}
	// A fragment whose text is also a whole statement, "(SELECT ...)", is
	// paired by the bridge as that statement, so its root expression has no AST
	// expression to pair with; the same subqueries are compared inside their
	// statements. Only such roots may be unpaired (every other unpaired fragment
	// context is refused above), and they stay few.
	if n := rep.unpaired["fragment: root whose text is a whole statement"]; n > 100 {
		t.Errorf("%d fragment roots whose text is a whole statement, want at most 100", n)
	}
}

// TestASTInspectorsMatchLegacyOnHandwrittenShapes pins the shapes the corpora
// may thin out on, and the legacy quirks the AST inspectors reproduce.
func TestASTInspectorsMatchLegacyOnHandwrittenShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sql  string
		want map[string]int
	}{
		{
			"SELECT COUNT(*), COUNT(a), COUNT(DISTINCT a), COUNT(DISTINCT a, b), SUM(t.b), MIN(s.t.c), MAX(\"q\".\"x.y\"), AVG(a * 2), MAX_EVER(a), MIN_EVER(a) FROM t",
			map[string]int{
				"extractAwfFields: no argument": 1, "extractAwfFields: bare-column argument": 5, "extractAwfFields: expression argument": 1,
				"extractAwfFields: DISTINCT": 2, "extractAwfFields: bare-column argument, three or more segments": 1,
			},
		},
		{
			// A predicated argument is an expression, not the atom it tests.
			"SELECT SUM(a IS NULL), SUM(a IN (1, 2)), COUNT(a BETWEEN 1 AND 2) FROM t",
			map[string]int{"extractAwfFields: expression argument": 3},
		},
		{
			// A predicate around a whole aggregate is not an aggregate element.
			"SELECT SUM(a) IS NULL, COUNT(*) IN (0), COUNT(*) BETWEEN 1 AND 2, COUNT(*), SUM(a) FROM t",
			map[string]int{"checkCountStar: true": 1, "checkCountStar: false": 4, "extractAggFunc: not an aggregate element": 3, "extractAggFunc: aggregate, aliased=false": 2},
		},
		{
			// Only a bare integer is a position.
			"SELECT a, b FROM t ORDER BY 1 IS NULL, 2 IN (1), 2",
			map[string]int{"selectListPosition: true": 1, "hasPositionalOrderBy: true": 1},
		},
		{
			"SELECT a, b FROM t ORDER BY 1 IS NULL, b IN (1)",
			map[string]int{"selectListPosition: false": 2, "hasPositionalOrderBy: false": 1},
		},
		{
			"SELECT BIT_AND(a), STDDEV(a), VARIANCE(a) FROM t",
			map[string]int{"extractAwfFields: not classified: BIT_AND": 1, "extractAwfFields: not classified: STDDEV": 1},
		},
		{
			"SELECT ARRAY_AGG(a), ARRAY_AGG(a IGNORE NULLS LIMIT 3), ARRAY_AGG(DISTINCT a ORDER BY b, c DESC) FROM t",
			map[string]int{"arrayAggCallParts: ignore=true limit=true orderBy=0": 1, "arrayAggCallParts: ignore=false limit=false orderBy=2": 1},
		},
		{
			"SELECT a AS x, b y, c FROM t ORDER BY 2, a",
			map[string]int{"SelectOutputAlias: alias=true": 1, "SelectOutputAlias: alias=false": 2, "hasPositionalOrderBy: true": 1},
		},
		{
			"SELECT (t.*), (*), (u.*) FROM t",
			map[string]int{"SelectOutputAlias: alias=true": 3},
		},
		{
			"SELECT (*) FROM t AS q",
			map[string]int{"SelectOutputAlias: alias=true": 1},
		},
		{
			"SELECT (*) FROM (SELECT 1 AS a FROM t) AS sub",
			map[string]int{"SelectOutputAlias: alias=true": 1},
		},
		{
			"SELECT (*) FROM t, u",
			map[string]int{"SelectOutputAlias: alias=false": 1},
		},
		{
			"SELECT a FROM t ORDER BY (SELECT MAX(x) FROM u), a + (SELECT 1 FROM u) DESC, UPPER((SELECT n FROM u)), (SELECT 1 FROM u) IN (1, 2), a IN (1, (SELECT 1 FROM u)), CASE WHEN (SELECT 1 FROM u) = 1 THEN a END, ((SELECT 2 FROM u)), (a, (SELECT 3 FROM u)), [(SELECT 4 FROM u)], (SELECT 5 FROM u) + (SELECT 6 FROM u)",
			map[string]int{"walkScalarSubqueries: 2 callbacks": 1, "walkScalarSubqueries: 1 callbacks": 9},
		},
		{
			// Every position of an expression is looked in, and no nested query
			// is: only the outermost subquery of each key is reported.
			"SELECT a FROM t ORDER BY a BETWEEN (SELECT 1 FROM u) AND 5, a BETWEEN 0 AND (SELECT 2 FROM u), CAST((SELECT 3 FROM u) AS BIGINT), [1, 2][(SELECT 4 FROM u)], COALESCE(a, (SELECT 5 FROM u)), CASE a WHEN (SELECT 6 FROM u) THEN 1 ELSE (SELECT 7 FROM u) END, (SELECT (SELECT 8 FROM v) FROM u), EXISTS (SELECT (SELECT 9 FROM v) FROM u), a IN (SELECT (SELECT 10 FROM v) FROM u)",
			map[string]int{"walkScalarSubqueries: 2 callbacks": 1, "walkScalarSubqueries: 1 callbacks": 7, "walkScalarSubqueries: 0 callbacks": 3},
		},
		{
			"SELECT g, SUM(v) + 1, COUNT(*) FROM t WHERE x IN (SELECT MAX(y) FROM u) GROUP BY g HAVING SUM(v) > (SELECT COUNT(*) FROM u) AND MAX(w) > 1",
			map[string]int{"harvestAggregates: 2 aggregates": 1},
		},
		{
			"SELECT SUM(COUNT(a)) FROM t",
			map[string]int{"hasNestedAggregateInTree: true": 1},
		},
		{
			"SELECT a FROM t JOIN u USING (id, \"K\") JOIN w USING (id)",
			// Every context of the synthesized ON texts pairs and is compared:
			// two joins in three alias styles each. The two-column ON text is an
			// AND of two comparisons (3 expression contexts), the one-column text
			// a single comparison (1), so 3 x 3 + 3 x 1 = 12.
			map[string]int{"fragment: USING ON contexts paired": 12},
		},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()
			rep := newInspectReport()
			checkInspectStatement(rep, realInspectors(), tc.sql)
			rep.log(t, "handwritten")
			if rep.statements != 1 {
				t.Fatalf("statement not checked: %s", tc.sql)
			}
			for what, n := range tc.want {
				if got := rep.hits[what]; got < n {
					t.Errorf("%q: %d answers, want at least %d", what, got, n)
				}
			}
			for what, n := range rep.unpaired {
				if n != 0 && what != "fragment: root whose text is a whole statement" {
					t.Errorf("%d unpaired: %s", n, what)
				}
			}
			// A synthesized fragment the parser refuses is never paired, so
			// a USING case also requires that none was refused.
			if _, using := tc.want["fragment: USING ON contexts paired"]; using && rep.fragmentsRejected != 0 {
				t.Errorf("%d fragments rejected by the fragment parser", rep.fragmentsRejected)
			}
		})
	}
}

// TestInvalidUTF8NeverReachesTheTextInspectors pins why the AST text helpers
// return source bytes where ANTLR's rune stream would return U+FFFD for an
// invalid byte: both parser entry points refuse such text first.
func TestInvalidUTF8NeverReachesTheTextInspectors(t *testing.T) {
	t.Parallel()
	const sql = "SELECT SUM(CASE WHEN s = 'a\xffb' THEN 1 END) FROM t"
	var pc ParseCache
	_, err := pc.parseStatement(sql)
	_, ferr := parser.ParseExpression(sql[len("SELECT "):])
	for what, err := range map[string]error{"statement": err, "expression fragment": ferr} {
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.ErrCodeCharacterNotInRepertoire {
			t.Errorf("%s with an invalid byte: err = %v, want %s", what, err, api.ErrCodeCharacterNotInRepertoire)
		}
	}
}

// TestASTInspectorMutants is the mutation check: each inspector replaced by a
// plausible wrong version must make the differential fail on the shapes it
// gets wrong, and the unmutated inspectors must pass the same shapes.
func TestASTInspectorMutants(t *testing.T) {
	t.Parallel()
	shapes := []string{
		"SELECT a, t.b, s.t.c, \"x.y\", COUNT(*), SUM(t.b), SUM(a * 2), COUNT(DISTINCT a), ARRAY_AGG(a ORDER BY b) FROM t WHERE a = 1 GROUP BY 2, a ORDER BY 1",
		"SELECT a FROM t ORDER BY (SELECT 1 FROM u), a + (SELECT 2 FROM u), a IN (1, (SELECT 3 FROM u)), CASE WHEN (SELECT 4 FROM u) = 1 THEN a END, 0",
		"SELECT a FROM t ORDER BY a BETWEEN (SELECT 1 FROM u) AND 5, CAST((SELECT 2 FROM u) AS BIGINT), [1, 2][(SELECT 3 FROM u)], COALESCE(a, (SELECT 4 FROM u)), (SELECT (SELECT 5 FROM v) FROM u), EXISTS (SELECT (SELECT 6 FROM v) FROM u), a IN (SELECT (SELECT 7 FROM v) FROM u)",
		"SELECT SUM(COUNT(a)), (SELECT MAX(b) FROM u WHERE u.k = t.k) FROM t WHERE c IN (SELECT d FROM v)",
		"SELECT SUM(a IS NULL), COUNT(*) IN (0), SUM(a) IS NULL FROM t ORDER BY 1 IS NULL, 2 IN (1), 3",
	}
	run := func(ins astInspectors) int {
		rep := newInspectReport()
		for _, sql := range shapes {
			checkInspectStatement(rep, ins, sql)
		}
		return len(rep.failures)
	}
	if n := run(realInspectors()); n != 0 {
		t.Fatalf("unmutated inspectors fail %d times", n)
	}
	for name, mutate := range map[string]func(*astInspectors){
		"exprIsBareColumnRef accepts a qualified column": func(i *astInspectors) {
			i.isBare = func(e ast.Expr) bool { _, ok := e.(*ast.ColumnRefExpr); return ok }
		},
		"splitColumnRef drops the last qualifier segment": func(i *astInspectors) {
			i.split = func(e ast.Expr) (string, string, bool, []string) {
				b, q, ok, segs := splitColumnRefAST(e)
				if len(segs) > 2 {
					q = segs[0]
				}
				return b, q, ok, segs
			}
		},
		"selectListPosition accepts zero": func(i *astInspectors) {
			i.position = func(e ast.Expr) (int64, bool) {
				n, ok := selectListPositionAST(e)
				if l, isLit := e.(*ast.LiteralExpr); isLit && l.NumText() == "0" {
					return 0, true
				}
				return n, ok
			}
		},
		"walkScalarSubqueries reads the atom of a predicated expression": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				walkScalarSubqueriesAST(astAtomOf(e), cb)
			}
		},
		"walkScalarSubqueries skips an IN list": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.InExpr); return ok })
			}
		},
		"walkScalarSubqueries skips BETWEEN bounds": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.BetweenExpr); return ok })
			}
		},
		"walkScalarSubqueries skips CASE": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.CaseExpr); return ok })
			}
		},
		"walkScalarSubqueries skips CAST": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.CastExpr); return ok })
			}
		},
		"walkScalarSubqueries skips subscripts": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.SubscriptExpr); return ok })
			}
		},
		"walkScalarSubqueries skips function arguments": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				skipping(e, cb, func(n ast.Node) bool { _, ok := n.(*ast.FuncCallExpr); return ok })
			}
		},
		"walkScalarSubqueries enters a scalar subquery": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				ast.Inspect(e, func(n ast.Node) bool {
					if s, ok := n.(*ast.SubqueryExpr); ok {
						cb(s.Query())
					}
					return true
				})
			}
		},
		"walkScalarSubqueries enters an EXISTS or IN subquery": func(i *astInspectors) {
			i.walkSub = func(e ast.Expr, cb func(ast.QueryExpr)) {
				ast.Inspect(e, func(n ast.Node) bool {
					if s, ok := n.(*ast.SubqueryExpr); ok {
						cb(s.Query())
						return false
					}
					return true
				})
			}
		},
		"selectListPosition reads the atom of a predicated item": func(i *astInspectors) {
			i.position = func(e ast.Expr) (int64, bool) { return selectListPositionAST(astAtomOf(e)) }
		},
		"extractAwfFields reads the atom of a predicated argument": func(i *astInspectors) {
			i.extract = func(s astSource, f *ast.FuncCallExpr) (awfFields, bool) {
				out, ok := s.extractAwfFieldsAST(f)
				if atom, isCol := astAtomOf(out.argExpr).(*ast.ColumnRefExpr); out.argExpr != nil && isCol && atom != out.argExpr {
					out.argCol, out.argExpr = astFullIDName(atom.Name()), nil
					out.argBare, out.argQualifier, out.argQualified, out.argSegs = splitQualifiedName(atom.Name())
				}
				return out, ok
			}
		},
		"extractAwfFields loses DISTINCT": func(i *astInspectors) {
			i.extract = func(s astSource, f *ast.FuncCallExpr) (awfFields, bool) {
				out, ok := s.extractAwfFieldsAST(f)
				out.distinct = false
				return out, ok
			}
		},
		"extractAwfFields keeps the quotes of a quoted operand": func(i *astInspectors) {
			i.extract = func(s astSource, f *ast.FuncCallExpr) (awfFields, bool) {
				out, ok := s.extractAwfFieldsAST(f)
				if out.argExpr != nil {
					out.outName = out.funcName + "(" + s.toks.SourceText(out.argExpr.Pos()) + ")"
				}
				return out, ok
			}
		},
		"harvestBareColumnRefs enters subqueries": func(i *astInspectors) {
			i.harvest = func(e ast.Expr, isOuter func(ast.QualifiedName) bool) []string {
				return harvestLocalColumnRefsAST(e, isOuter)
			}
		},
		"orderByOutputAliasBinding binds a qualified key": func(i *astInspectors) {
			i.alias = func(e ast.Expr, sq *selectQuery) (bool, int) {
				_, _, _, segs := splitColumnRefAST(e)
				bare, n := orderByOutputAliasBindingAST(e, sq, nil)
				return bare || len(segs) > 1, n
			}
		},
		"orderByOutputAliasBinding counts one match for two": func(i *astInspectors) {
			i.alias = func(e ast.Expr, sq *selectQuery) (bool, int) {
				bare, n := orderByOutputAliasBindingAST(e, sq, nil)
				return bare, min(n, 1)
			}
		},
		"hasNestedAggregate counts a lone aggregate": func(i *astInspectors) { i.nested = containsAggregateAST },
	} {
		ins := realInspectors()
		mutate(&ins)
		if n := run(ins); n == 0 {
			t.Errorf("mutant %q was not detected by the differential", name)
		}
	}
}

// skipping is a scalar-subquery walk that does not look inside the nodes skip
// accepts: the shape of a walk that forgets one kind of expression.
func skipping(e ast.Expr, cb func(ast.QueryExpr), skip func(ast.Node) bool) {
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SubqueryExpr:
			cb(x.Query())
			return false
		case ast.QueryExpr:
			return false
		}
		return !skip(n)
	})
}
