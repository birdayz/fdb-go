package exprshadow

import (
	"errors"
	"fmt"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
)

// The checker walks real expressions: it reaches the families of the statement.
func TestFuzzCheckerWalksTheStatement(t *testing.T) {
	withHarness(t)
	const sql = "SELECT id FROM users WHERE id = 1"
	sc := newFuzzSchema("create table users(id integer, active boolean, primary key(id))")
	if len(sc.tables) != 1 {
		t.Fatalf("schema has %d tables", len(sc.tables))
	}
	ft := newFuzzTally()
	checkFuzzInput(t, sc, sql, ft)
	if ft.walks == 0 || ft.paired == 0 {
		t.Errorf("the check walked nothing:\n%s", ft)
	}
	if ft.hitsOf("column") == 0 || ft.hitsOf("comparison") == 0 {
		t.Errorf("the walk reached no column or comparison:\n%s", ft)
	}
}

// A statement the AST rejects as unsupported syntax is not walked, and one the
// ANTLR parser rejects is not either.
func TestFuzzCheckerSkipsWhatDoesNotLower(t *testing.T) {
	withHarness(t)
	sc := newFuzzSchema("create table users(id integer, primary key(id))")
	ft := newFuzzTally()
	checkFuzzInput(t, sc, "SELECT FROM WHERE", ft)
	if ft.inputs != 1 || ft.parsed != 0 || ft.walks != 0 {
		t.Errorf("a statement ANTLR rejects was walked:\n%s", ft)
	}
}

// recordingTB records what a check reports with Errorf instead of failing.
type recordingTB struct {
	testing.TB
	errs []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// The check compares the planner's locator with the bridge: they agree on a
// paired context, a context of a tree the AST has no node for is unpaired in both,
// and a locator that finds another expression or none is reported.
func TestFuzzLocatorCheckComparesThePlannerWithTheBridge(t *testing.T) {
	const sql = "SELECT id + 1, active FROM users WHERE id = 1 AND active"
	root := parseRoot(t, sql)
	ctxs := exprContexts(root)
	if len(ctxs) < 3 {
		t.Fatalf("%d expression contexts", len(ctxs))
	}
	for _, ctx := range ctxs {
		rec := &recordingTB{TB: t}
		if _, outcome := checkLocatorAgainstBridge(rec, ctx, sql); outcome != Paired || len(rec.errs) != 0 {
			t.Errorf("%q: outcome %s, reports %v", ctx.GetText(), outcome, rec.errs)
		}
	}
	fn, err := parser.ParseFunction("CREATE FUNCTION f(a BIGINT) RETURNS BIGINT AS a + 1")
	if err != nil {
		t.Fatal(err)
	}
	fnCtxs := exprContexts(fn)
	if len(fnCtxs) == 0 {
		t.Fatal("no expression in the function")
	}
	for _, ctx := range fnCtxs {
		rec := &recordingTB{TB: t}
		if _, outcome := checkLocatorAgainstBridge(rec, ctx, sql); outcome == Paired || len(rec.errs) != 0 {
			t.Errorf("the function body %q: outcome %s, reports %v", ctx.GetText(), outcome, rec.errs)
		}
	}
	defer func(saved func(antlrgen.IExpressionContext) (ast.Expr, error)) { locate = saved }(locate)
	for name, broken := range map[string]func(antlrgen.IExpressionContext) (ast.Expr, error){
		"another expression": func(antlrgen.IExpressionContext) (ast.Expr, error) { return pairedExpr(t, ctxs[len(ctxs)-1]), nil },
		"no expression":      func(antlrgen.IExpressionContext) (ast.Expr, error) { return nil, errors.New("no AST") },
	} {
		locate = broken
		rec := &recordingTB{TB: t}
		checkLocatorAgainstBridge(rec, ctxs[0], sql)
		if len(rec.errs) != 1 {
			t.Errorf("a locator that finds %s: %d reports, want 1: %v", name, len(rec.errs), rec.errs)
		}
	}
	locate = func(antlrgen.IExpressionContext) (ast.Expr, error) { return pairedExpr(t, ctxs[0]), nil }
	rec := &recordingTB{TB: t}
	checkLocatorAgainstBridge(rec, fnCtxs[0], sql)
	if len(rec.errs) != 1 {
		t.Errorf("a locator that finds an expression the bridge has none for: %d reports, want 1: %v", len(rec.errs), rec.errs)
	}
}

// The reverse locator check finds the query context of the same span for every
// subquery the walker hands off, and reports a locator that fails, finds no
// tokens or finds another query, once per subquery.
func TestFuzzQueryHandoffCheckComparesTheReverseLocator(t *testing.T) {
	const sql = "SELECT id FROM users WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = users.id) AND id > (SELECT 1 FROM users)"
	root := parseRoot(t, sql)
	rec := &recordingTB{TB: t}
	handoffs := checkQueryHandoffs(rec, root, sql)
	if handoffs != 2 || len(rec.errs) != 0 {
		t.Fatalf("the control: %d handoffs, reports %v, want 2 and none", handoffs, rec.errs)
	}
	outer := root.Statements().AllStatement()[0].SelectStatement().Query()
	defer func(saved func(antlr.Tree, ast.QueryExpr) (antlrgen.IQueryContext, error)) { queryCtx = saved }(queryCtx)
	for name, broken := range map[string]func(antlr.Tree, ast.QueryExpr) (antlrgen.IQueryContext, error){
		"no context":      func(antlr.Tree, ast.QueryExpr) (antlrgen.IQueryContext, error) { return nil, errors.New("no query") },
		"nil context":     func(antlr.Tree, ast.QueryExpr) (antlrgen.IQueryContext, error) { return nil, nil },
		"another context": func(antlr.Tree, ast.QueryExpr) (antlrgen.IQueryContext, error) { return outer, nil },
	} {
		queryCtx = broken
		rec := &recordingTB{TB: t}
		if n := checkQueryHandoffs(rec, root, sql); n != handoffs || len(rec.errs) != handoffs {
			t.Errorf("a reverse locator with %s: %d handoffs, %d reports %v, want %d of each", name, n, len(rec.errs), rec.errs, handoffs)
		}
	}
}

// The check counts the handoffs of a lowered statement, and a statement with no
// subquery has none.
func TestFuzzCheckerCountsTheSubqueryHandoffs(t *testing.T) {
	withHarness(t)
	sc := newFuzzSchema("create table users(id integer, primary key(id))")
	ft := newFuzzTally()
	checkFuzzInput(t, sc, "SELECT id FROM users WHERE id = 1", ft)
	if ft.handoffs != 0 {
		t.Errorf("a statement with no subquery has %d handoffs", ft.handoffs)
	}
	checkFuzzInput(t, sc, "SELECT id FROM users WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = users.id)", ft)
	if ft.handoffs != 1 {
		t.Errorf("an EXISTS statement has %d handoffs, want 1:\n%s", ft.handoffs, ft)
	}
}

// Every outcome but a pairing fails the fuzz, in any statement kind that is
// planned; NoAST and Fragment are excused only for the kinds named never planned.
func TestFuzzUnpairedOutcomesFailUnlessTheKindIsNeverPlanned(t *testing.T) {
	saved := neverPlanned
	defer func() { neverPlanned = saved }()
	if len(saved) != 0 {
		t.Logf("the allowlist of never planned kinds: %v", saved)
	}
	neverPlanned = map[string]bool{"UtilityStatement": true}
	for _, c := range []struct {
		outcome Outcome
		stmt    string
		fails   bool
	}{
		{Paired, "SelectStatement", false},
		{NoAST, "SelectStatement", true},
		{Fragment, "SelectStatement", true},
		{NoSpanMatch, "SelectStatement", true},
		{LowerFailed, "SelectStatement", true},
		{NoAST, "UtilityStatement", false},
		{Fragment, "UtilityStatement", false},
		{NoSpanMatch, "UtilityStatement", true},
		{LowerFailed, "UtilityStatement", true},
	} {
		if got := unpairedFailure(c.outcome, c.stmt) != ""; got != c.fails {
			t.Errorf("%s in a %s: fails = %v, want %v", c.outcome, c.stmt, got, c.fails)
		}
	}
}

func TestFuzzStatementKinds(t *testing.T) {
	t.Parallel()
	for sql, want := range map[string]string{
		"SELECT 1":                  "SelectStatement",
		"INSERT INTO t VALUES (1)":  "DmlStatement/InsertStatement",
		"DELETE FROM t WHERE a = 1": "DmlStatement/DeleteStatement",
		"CREATE SCHEMA TEMPLATE x CREATE TABLE t(a bigint, primary key(a))": "DdlStatement/CreateSchemaTemplateStatement",
		"START TRANSACTION": "TransactionStatement",
	} {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("%q: %v", sql, err)
		}
		if got := statementKind(root); got != want {
			t.Errorf("%q: kind %q, want %q", sql, got, want)
		}
	}
}

func TestFuzzMutationIsDeterministicAndSometimesParses(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a, b + 1 FROM t WHERE a = 1 AND b IN (1, 2) OR NOT c"
	if mutateStatement(sql, 0) != sql {
		t.Error("mutation seed 0 is not the identity")
	}
	changed, parsed := 0, 0
	for seed := uint32(1); seed <= 200; seed++ {
		got := mutateStatement(sql, seed)
		if again := mutateStatement(sql, seed); again != got {
			t.Fatalf("seed %d: %q then %q", seed, got, again)
		}
		if got != sql {
			changed++
		}
		if _, err := parser.Parse(got); err == nil {
			parsed++
		}
	}
	if changed < 150 || parsed < 10 {
		t.Errorf("of 200 seeds %d changed the statement and %d still parse: the mutator is vacuous or only breaks it", changed, parsed)
	}
}

// A column of an enclosing SELECT block resolves in a subquery, a table the
// schema does not declare adds no source, and a struct column keeps its fields.
func TestFuzzScopeNestsBlocksAndSchemaKeepsStructs(t *testing.T) {
	t.Parallel()
	sc := newFuzzSchema("create type as struct s(x bigint, y string) create table t(id bigint, c s, primary key(id)) create table u(k bigint, primary key(k))")
	if len(sc.tables) != 2 {
		t.Fatalf("%d tables, want 2", len(sc.tables))
	}
	cols := sc.tables[0].Columns()
	if len(cols) != 2 || cols[1].Type != "RECORD" || len(cols[1].StructFields) != 2 {
		t.Fatalf("columns %+v", cols)
	}
	const sql = "SELECT 1 FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.k = t.id AND nope.z = 1)"
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parse.ParseSQL(sql); err != nil {
		t.Fatal(err)
	}
	var inner *semantic.Scope
	for _, ctx := range exprContexts(root) {
		if ctx.GetText() == "u.k=t.idANDnope.z=1" {
			inner = sc.scopeOf(ctx)
		}
	}
	if inner == nil {
		t.Fatal("inner WHERE not found")
	}
	r := expr.New(sc.analyzer, inner)
	for path, want := range map[string]bool{"u.k": true, "t.id": true, "t.c": true, "nope.z": false} {
		var ids []semantic.Identifier
		for _, p := range splitDots(path) {
			ids = append(ids, semantic.NewUnquoted(p))
		}
		_, err := r.ResolveIdentifierPath(ids)
		if (err == nil) != want {
			t.Errorf("%s: resolved %v, want %v (%v)", path, err == nil, want, err)
		}
	}
}

func splitDots(s string) []string {
	var out []string
	start := 0
	for i := range s {
		if s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
