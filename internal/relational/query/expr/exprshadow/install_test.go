package exprshadow

import (
	"errors"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
)

func newResolver(t *testing.T) *expr.Resolver {
	t.Helper()
	users := &semantic.StaticTable{
		TableName: semantic.ParseQualifiedName("USERS", false),
		TableColumns: []semantic.Column{
			{Id: semantic.NewUnquoted("id"), Type: "INT"},
			{Id: semantic.NewUnquoted("active"), Type: "BOOL", Nullable: true},
		},
	}
	s := semantic.NewScope(nil)
	if err := s.AddSource(semantic.ScopeSource{Table: users, Alias: semantic.NewUnquoted("u")}); err != nil {
		t.Fatal(err)
	}
	return expr.New(semantic.NewAnalyzer(semantic.NewInMemoryCatalog(users), false), s)
}

// firstExpr is the first expression context of sql: its first select item.
func firstExpr(t *testing.T, sql string) antlrgen.IExpressionContext {
	t.Helper()
	ctxs := exprContexts(parseRoot(t, sql))
	if len(ctxs) == 0 {
		t.Fatalf("no expression in %q", sql)
	}
	return ctxs[0]
}

// whereExpr is the expression of sql's WHERE clause, as the planner reads it.
func whereExpr(t *testing.T, sql string) antlrgen.IExpressionContext {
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
	visit(parseRoot(t, sql))
	if found == nil {
		t.Fatalf("no WHERE in %q", sql)
	}
	return found
}

// These tests share the process-wide observer and tallies, so none is parallel.
func withHarness(t *testing.T) {
	t.Helper()
	Reset()
	Install()
	t.Cleanup(func() {
		Uninstall()
		Reset()
	})
}

func TestInstallPairsEachEntryKind(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	if _, err := r.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = 1 AND active")); err != nil {
		t.Fatal(err)
	}
	const val = "SELECT id + 1 FROM users"
	if _, err := r.WalkExpression(firstExpr(t, val)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkExpressionForProjection(firstExpr(t, val)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkMacroBody(firstExpr(t, val)); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	for _, k := range allKinds {
		if got := rep.CountKind(k, Paired); got != 1 {
			t.Errorf("%v: %d paired calls, want 1 (nested re-entries must not be reported)\n%s", k, got, rep)
		}
	}
	if rep.Total() != 4 || rep.Count(Paired) != 4 {
		t.Errorf("total %d, paired %d, want 4 and 4", rep.Total(), rep.Count(Paired))
	}
	tallied := false
	for _, c := range rep.Cells {
		tallied = tallied || (c.Kind == expr.WalkKindPredicate && c.ASTKind == "BinaryExpr" && c.N == 1)
	}
	if !tallied {
		t.Errorf("the predicate call is not tallied under BinaryExpr:\n%s", rep)
	}
	rep.RequireFloors(t)
}

func TestInstallTalliesUnpairedCalls(t *testing.T) {
	withHarness(t)
	r := newResolver(t)

	// The legacy fragment parser ignores input after the expression; the AST
	// entry points refuse it, so the text has no AST.
	frag, err := parser.ParseExpression("id = 1 )")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkPredicate(frag); err != nil {
		t.Fatal(err)
	}
	// The walker rejects WEIGHT_STRING; the call is still observed, and the AST has no
	// lowering for it either.
	_, _ = r.WalkExpressionForProjection(firstExpr(t, "SELECT WEIGHT_STRING('a') FROM users"))

	rep := Snapshot()
	if got := rep.CountKind(expr.WalkKindPredicate, Fragment); got != 1 {
		t.Errorf("fragment calls = %d, want 1\n%s", got, rep)
	}
	if got := rep.CountKind(expr.WalkKindProjection, NoAST); got != 1 {
		t.Errorf("no-AST calls = %d, want 1\n%s", got, rep)
	}
	if rep.Count(NoSpanMatch) != 0 || rep.Count(Paired) != 0 {
		t.Errorf("unexpected pairs:\n%s", rep)
	}
	floor := rep.FloorFailures()
	if !strings.Contains(floor, "no AST entry point") || !strings.Contains(floor, "rejects as unsupported syntax") {
		t.Errorf("the floor accepted fragment and no-AST calls:\n%s", floor)
	}
}

// A fragment of either kind pairs through its own AST entry point.
func TestInstallPairsFragments(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	expression, err := parser.ParseExpression("id = 1 AND active")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkPredicate(expression); err != nil {
		t.Fatal(err)
	}
	query, err := parser.ParseView("SELECT id + 1 FROM users WHERE id = 1")
	if err != nil {
		t.Fatal(err)
	}
	ctxs := exprContexts(query)
	if len(ctxs) < 2 {
		t.Fatalf("%d expression contexts in the query fragment", len(ctxs))
	}
	if _, err := r.WalkExpression(ctxs[0]); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if rep.Total() != 2 || rep.Count(Paired) != 2 {
		t.Errorf("total %d, paired %d, want 2 and 2\n%s", rep.Total(), rep.Count(Paired), rep)
	}
	rep.RequireFloors(t)
}

// A context whose text lowers to an AST but whose span no AST expression
// has is the floor violation; the report names it.
func TestInstallTalliesNoSpanMatch(t *testing.T) {
	withHarness(t)
	const sql = "SELECT id FROM users WHERE id = 1"
	b := BridgeFor(sql)
	hollow := *b
	hollow.exprs = map[cpSpan]ast.Expr{}
	bridgeMu.Lock()
	bridgeCache[sql] = &hollow
	bridgeMu.Unlock()
	t.Cleanup(func() {
		bridgeMu.Lock()
		delete(bridgeCache, sql)
		bridgeMu.Unlock()
	})

	if _, err := newResolver(t).WalkPredicate(whereExpr(t, sql)); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if got := rep.Count(NoSpanMatch); got != 1 {
		t.Fatalf("no-span-match calls = %d, want 1\n%s", got, rep)
	}
	if ex := rep.Examples[NoSpanMatch]; len(ex) != 1 || ex[0].SQL != sql || ex[0].Context != "id=1" {
		t.Errorf("examples = %+v", ex)
	}
	if !strings.Contains(rep.FloorFailures(), "no AST expression at their span") {
		t.Error("the floor accepted an unpaired call on lowerable text")
	}
}

// A full statement the ANTLR parser accepts but ParseSQL fails to lower is its
// own failure category, not a fragment.
func TestInstallTalliesStatementThatFailsToLower(t *testing.T) {
	withHarness(t)
	const sql = "SELECT id FROM users WHERE id = 1"
	bridgeMu.Lock()
	bridgeCache[sql] = &Bridge{Text: sql, Outcome: Fragment, Err: errors.New("expression: boom"), StmtErr: errors.New("statement: boom")}
	bridgeMu.Unlock()
	t.Cleanup(func() {
		bridgeMu.Lock()
		delete(bridgeCache, sql)
		bridgeMu.Unlock()
	})

	if _, err := newResolver(t).WalkPredicate(whereExpr(t, sql)); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if rep.Count(LowerFailed) != 1 || rep.Count(Fragment) != 0 {
		t.Fatalf("lower-failed %d, fragment %d, want 1 and 0\n%s", rep.Count(LowerFailed), rep.Count(Fragment), rep)
	}
	if ex := rep.Examples[LowerFailed]; len(ex) != 1 || ex[0].Err != "statement: boom" {
		t.Errorf("examples = %+v", ex)
	}
	if !strings.Contains(rep.FloorFailures(), "fails to lower") {
		t.Error("the floor accepted a statement that does not lower")
	}
}

func TestEnabledKnob(t *testing.T) {
	// The knob's own cases run outside CI (CI forbids "off", pinned below), so
	// the test reads the same in a CI run and a local one.
	t.Setenv("CI", "")
	for env, want := range map[string]bool{"": true, "on": true, "off": false} {
		t.Setenv(envKnob, env)
		if got := Enabled(); got != want {
			t.Errorf("%s=%q: Enabled = %v, want %v", envKnob, env, got, want)
		}
	}
	for _, c := range []struct{ ci, knob, what string }{
		{"", "OFF", "a misspelled knob"},
		{"true", "off", "the knob switched off in CI"},
	} {
		t.Setenv("CI", c.ci)
		t.Setenv(envKnob, c.knob)
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", c.what)
				}
			}()
			Enabled()
		}()
	}
}

func TestInstallIgnoresNilContextAndUninstall(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	_, _ = r.WalkPredicate(nil)
	if n := Snapshot().Total(); n != 0 {
		t.Errorf("a nil context was observed (%d calls)", n)
	}
	Uninstall()
	if _, err := r.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = 1")); err != nil {
		t.Fatal(err)
	}
	if n := Snapshot().Total(); n != 0 {
		t.Errorf("a walk was observed after Uninstall (%d calls)", n)
	}
}
