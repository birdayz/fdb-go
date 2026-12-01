package exprshadow

import (
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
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

// observedWalk walks the AST expression e of ctx with the entry point kind names,
// through Resolver.Observe as the planner does, and returns the error.
func observedWalk(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) error {
	return observedWalkOf(r, kind, ctx, e, e)
}

// observedWalkOf is observedWalk that tells the observer it walked located, which
// need not be the expression it walks.
func observedWalkOf(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, located, e ast.Expr) error {
	res := r.Observe(kind, ctx, located, func() expr.WalkResult {
		var out expr.WalkResult
		switch kind {
		case expr.WalkKindPredicate:
			out.Predicate, out.Err = r.WalkPredicateAST(e)
		case expr.WalkKindExpression:
			var v values.Value
			v, out.Err = r.WalkExpressionAST(e)
			out.Value = v
		case expr.WalkKindProjection:
			out.Value, out.Err = r.WalkExpressionForProjectionAST(e)
		default:
			out.Value, out.Err = r.WalkMacroBodyAST(e)
		}
		return out
	})
	return res.Err
}

func pairedExpr(t *testing.T, ctx antlrgen.IExpressionContext) ast.Expr {
	t.Helper()
	e, outcome := Pair(ctx)
	if outcome != Paired {
		t.Fatalf("%q does not pair: %v", ctx.GetText(), outcome)
	}
	return e
}

func TestObserveTalliesEachEntryKind(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1 AND active")
	if err := observedWalk(r, expr.WalkKindPredicate, where, pairedExpr(t, where)); err != nil {
		t.Fatal(err)
	}
	const val = "SELECT id + 1 FROM users"
	item := firstExpr(t, val)
	for _, k := range allKinds[1:] {
		if err := observedWalk(r, k, item, pairedExpr(t, item)); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	rep := Snapshot()
	for _, k := range allKinds {
		if got := rep.CountKind(k); got != 1 {
			t.Errorf("%v: %d walks, want 1\n%s", k, got, rep)
		}
	}
	if rep.Total() != 4 || rep.Walks.Walked[expr.WalkKindPredicate] != 1 {
		t.Errorf("total %d, want 4\n%s", rep.Total(), rep)
	}
	tallied := false
	for _, c := range rep.Cells {
		tallied = tallied || (c.Kind == expr.WalkKindPredicate && c.ASTKind == "BinaryExpr" && c.N == 1)
	}
	if !tallied {
		t.Errorf("the predicate walk is not tallied under BinaryExpr:\n%s", rep)
	}
	if rep.Walks.HitsOf(expr.WalkKindPredicate, "logic") == 0 || rep.Walks.HitsOf(expr.WalkKindPredicate, "comparison") == 0 {
		t.Errorf("the predicate walk reached no logic or comparison node:\n%s", rep)
	}
	rep.RequireFloors(t)
}

// A fragment of either kind pairs through its own AST entry point.
func TestObservePairsFragments(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	expression, err := parser.ParseExpression("id = 1 AND active")
	if err != nil {
		t.Fatal(err)
	}
	if err := observedWalk(r, expr.WalkKindPredicate, expression, pairedExpr(t, expression)); err != nil {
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
	if err := observedWalk(r, expr.WalkKindExpression, ctxs[0], pairedExpr(t, ctxs[0])); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if rep.Total() != 2 {
		t.Errorf("total %d, want 2\n%s", rep.Total(), rep)
	}
	rep.RequireFloors(t)
}

// A walk of an expression that is not the one the bridge finds for its context
// fails the floor, and so does a walk of a context the bridge cannot pair.
func TestObserveFailsTheFloorOnALocatorThatDisagrees(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	bin, ok := pairedExpr(t, where).(*ast.BinaryExpr)
	if !ok {
		t.Fatal("the WHERE is not a binary expression")
	}
	// The walk itself may be refused (the operand is no boolean): only the
	// locator is under test.
	_ = observedWalkOf(r, expr.WalkKindPredicate, where, bin.Left(), bin.Left())
	// The legacy fragment parser ignores input after the expression; the AST
	// entry points refuse it, so the text has no AST to pair with.
	frag, err := parser.ParseExpression("id = 1 )")
	if err != nil {
		t.Fatal(err)
	}
	_ = observedWalkOf(r, expr.WalkKindPredicate, frag, bin, bin)
	rep := Snapshot()
	if got := rep.Walks.Mismatches[walkLocator]; got != 2 {
		t.Fatalf("%d locator mismatches, want 2\n%s", got, rep)
	}
	floor := rep.FloorFailures()
	if !strings.Contains(floor, "failed the harness's checks") || !strings.Contains(floor, walkLocator) {
		t.Errorf("the floor accepted a wrong locator:\n%s", floor)
	}
}

// A walk of a site that is no expression context is a mismatch too, and a walk
// that panics is reported before the panic goes on.
func TestObserveReportsAPanickedWalkAndAForeignSite(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	e := pairedExpr(t, where)
	r.Observe(expr.WalkKindPredicate, "not a context", e, func() expr.WalkResult { return expr.WalkResult{} })
	if got := Snapshot().Walks.Mismatches[walkLocator]; got != 1 {
		t.Errorf("%d locator mismatches for a foreign site, want 1", got)
	}
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		r.Observe(expr.WalkKindPredicate, where, e, func() expr.WalkResult { panic("injected") })
	}()
	if !panicked {
		t.Error("the observed walk swallowed the panic")
	}
	if got := Snapshot().Walks.Mismatches[walkAborted]; got != 1 {
		t.Errorf("%d aborted walks reported, want 1\n%s", got, Snapshot())
	}
}

// A walk reports the bindings in force when it began: the harness tallies the
// walks that had any, and how many of their sites are statement-pool references.
func TestObserveTalliesTheBindingsInForce(t *testing.T) {
	withHarness(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1 AND active")
	e := pairedExpr(t, where)
	r := newResolver(t)
	if err := observedWalk(r, expr.WalkKindPredicate, where, e); err != nil {
		t.Fatal(err)
	}
	if rep := Snapshot(); rep.Walks.BoundWalks != 0 {
		t.Fatalf("a walk with no bindings is tallied as bound: %d", rep.Walks.BoundWalks)
	}
	table := expr.NewBindings(nil, nil, nil)
	table.Bind(expr.Binding{Offset: 31, Value: &values.ConstantValue{Value: int64(1), Typ: values.NullableLong}})
	ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), "1", values.NullableLong)
	table.Bind(expr.Binding{Offset: 36, Value: ref, Literal: &values.ConstantValue{Value: int64(2), Typ: values.NullableLong}, Position: 1})
	r.SetBindings(table)
	if err := observedWalk(r, expr.WalkKindPredicate, where, e); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	if w := rep.Walks; w.BoundWalks != 1 || w.BoundSites != 2 || w.PooledSites != 1 {
		t.Errorf("bound walks %d, sites %d, pooled %d, want 1, 2 and 1\n%s", w.BoundWalks, w.BoundSites, w.PooledSites, rep)
	}
	Reset()
	if w := Snapshot().Walks; w.BoundWalks != 0 || w.BoundSites != 0 || w.PooledSites != 0 {
		t.Errorf("Reset kept the binding tallies: %+v", w)
	}
}

// A planner context with no AST node fails the floors, though no walk follows it
// and no check of a walk sees it: the planner fails it as an internal error,
// which a best-effort path may turn into a text fallback.
func TestUnlocatedContextFailsTheFloors(t *testing.T) {
	withHarness(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	for _, kind := range []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindGuard, expr.WalkKindSubquery, expr.WalkKindBinding} {
		Reset()
		if msg := Snapshot().FloorFailures(); msg != "" {
			t.Fatalf("a clean harness fails the floors: %s", msg)
		}
		expr.ReportUnlocated(kind, where)
		rep := Snapshot()
		if got := rep.Walks.Mismatches[walkUnlocated]; got != 1 || rep.Total() != 0 {
			t.Fatalf("%s: %d unlocated reports, %d walks, want 1 and none\n%s", kind, got, rep.Total(), rep)
		}
		if msg := rep.FloorFailures(); !strings.Contains(msg, walkUnlocated) || !strings.Contains(msg, "failed the harness's checks") {
			t.Errorf("%s: the floors do not fail on an unlocated context: %q", kind, msg)
		}
		if code := (Lane{Name: "lane_test"}).Finish(0); code != 1 {
			t.Errorf("%s: a lane with an unlocated context exited %d, want 1", kind, code)
		}
	}
	Reset()
	if msg := Snapshot().FloorFailures(); msg != "" {
		t.Errorf("Reset kept the unlocated contexts: %s", msg)
	}
}

// A test that has the planner fail a context declares it, and only that site is
// excused.
func TestExpectedUnlocatedContextIsTalliedApartFromTheFloors(t *testing.T) {
	withHarness(t)
	declared := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	other := whereExpr(t, "SELECT id FROM users WHERE id = 2")
	ExpectUnlocated(declared)
	expr.ReportUnlocated(expr.WalkKindPredicate, declared)
	expr.ReportUnlocated(expr.WalkKindGuard, declared)
	if got := UnlocatedSeen(declared); got != 2 {
		t.Errorf("%d reports of the declared site, want 2", got)
	}
	if msg := Snapshot().FloorFailures(); msg != "" {
		t.Errorf("a declared site fails the floors: %s", msg)
	}
	expr.ReportUnlocated(expr.WalkKindPredicate, other)
	if got := Snapshot().Walks.Mismatches[walkUnlocated]; got != 1 {
		t.Errorf("%d unlocated failures for the undeclared site, want 1", got)
	}
	if UnlocatedSeen(other) != 0 {
		t.Error("an undeclared site was tallied as expected")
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

func TestUninstallStopsObserving(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	where := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	e := pairedExpr(t, where)
	Uninstall()
	if err := observedWalk(r, expr.WalkKindPredicate, where, e); err != nil {
		t.Fatal(err)
	}
	if n := Snapshot().Total(); n != 0 {
		t.Errorf("a walk was observed after Uninstall (%d walks)", n)
	}
}
