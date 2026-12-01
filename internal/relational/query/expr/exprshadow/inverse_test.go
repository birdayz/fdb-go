package exprshadow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// These tests walk with the AST walker as the planner does (WalkPredicateOf and
// its siblings) and have the harness replay the ANTLR walker on the same input.
// They share the process-wide observer and tallies, so none is parallel.

// astPlanner is the AST walker's subquery planner. It counts its calls, pins
// positions of a table as it plans, and can panic.
type astPlanner struct {
	calls   int
	table   *expr.Bindings
	pins    [][]int // positions pinned by call n+1
	panicOn int
}

func (p *astPlanner) answer(scalar bool) (values.CorrelationIdentifier, values.Type, error) {
	p.calls++
	if p.calls == p.panicOn {
		panic("injected planner panic")
	}
	if p.calls <= len(p.pins) && p.table != nil {
		for _, pos := range p.pins[p.calls-1] {
			p.table.Pin(pos)
		}
	}
	alias := values.NamedCorrelationIdentifier(fmt.Sprintf("q%d", p.calls))
	if scalar {
		return alias, values.NullableInt, nil
	}
	return alias, values.NewRecordType("", true, []values.Field{{Name: "X", FieldType: values.NullableInt}}), nil
}

func (p *astPlanner) BuildExists(ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return p.answer(false)
}

func (p *astPlanner) BuildScalar(ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return p.answer(true)
}

// walkOf walks the WHERE expression of sql with the AST walker and its AST
// expression, as the planner does.
func walkOf(t *testing.T, r *expr.Resolver, sql string) (antlrgen.IExpressionContext, error) {
	t.Helper()
	ctx := whereExpr(t, sql)
	e, outcome := Pair(ctx)
	if outcome != Paired {
		t.Fatalf("%s: %v", sql, outcome)
	}
	_, err := r.WalkPredicateOf(ctx, e)
	return ctx, err
}

func TestInverseReplaysTheANTLRWalkerAndComparesIt(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	p := &astPlanner{}
	r.SetASTSubqueryPlanner(p)
	const sql = "SELECT id FROM users WHERE (id = 1 AND active) OR NOT active OR id IN (1, 2) AND CASE WHEN active THEN 1 END = 1 AND id = (SELECT 1) AND EXISTS (SELECT 1 FROM users)"
	if _, err := walkOf(t, r, sql); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	sh := rep.Shadow
	if p.calls != 2 {
		t.Errorf("the planner was asked %d times, want 2: the replay must not plan again", p.calls)
	}
	if sh.Compared[expr.WalkKindPredicate] != 1 || sh.Matched[expr.WalkKindPredicate] != 1 || rep.Skipped() != 0 || sh.TotalMismatches() != 0 {
		t.Fatalf("compared %v matched %v skipped %d mismatches %v:\n%s", sh.Compared, sh.Matched, rep.Skipped(), sh.Mismatches, rep)
	}
	// The families come from the AST walk the planner made.
	for _, fam := range []string{"literal", "column", "logic", "comparison", "case", "exists-subquery", "is-in-between-like"} {
		if sh.HitsOf(expr.WalkKindPredicate, fam) == 0 {
			t.Errorf("family %q was not tallied", fam)
		}
	}
	if msg := rep.FloorFailures(); msg != "" {
		t.Errorf("floors: %s", msg)
	}
}

// The ANTLR walker is told that a walk was of a WHERE clause's expression, from
// the parent of the context: a windowed value is refused there and accepted in
// a select item, by both walkers.
func TestInverseTellsTheANTLRWalkerAWhereClauseFromTheParent(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	const cond = "ROW_NUMBER() OVER (ORDER BY euclidean_distance(id, id)) <= 1"
	_, err := walkOf(t, r, "SELECT id FROM users WHERE "+cond)
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeWindowingError {
		t.Fatalf("a WHERE clause gave %v, want the windowing error", err)
	}
	sel := firstExpr(t, "SELECT "+cond+" FROM users")
	e, _ := Pair(sel)
	if _, err := r.WalkPredicateOf(sel, e); err != nil {
		t.Fatalf("a select item refused a windowed value: %v", err)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 2 || sh.Matched[expr.WalkKindPredicate] != 2 || sh.TotalMismatches() != 0 {
		t.Fatalf("compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
}

// Every entry kind is observed and replayed.
func TestInverseObservesEveryEntryKind(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	ctx := firstExpr(t, "SELECT id + 1 FROM users")
	e, _ := Pair(ctx)
	if _, err := r.WalkExpressionOf(ctx, e); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkExpressionForProjectionOf(ctx, e); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WalkMacroBodyOf(ctx, e); err != nil {
		t.Fatal(err)
	}
	rep := Snapshot()
	for _, k := range []expr.WalkKind{expr.WalkKindExpression, expr.WalkKindProjection, expr.WalkKindMacroBody} {
		if rep.Shadow.Compared[k] != 1 || rep.Shadow.Matched[k] != 1 || rep.CountKind(k, Paired) != 1 {
			t.Errorf("%s: compared %d matched %d paired %d", k, rep.Shadow.Compared[k], rep.Shadow.Matched[k], rep.CountKind(k, Paired))
		}
	}
	if rep.Shadow.MacroShapeHits("plain") != 1 {
		t.Errorf("the macro body was not tallied by shape: %v", rep.Shadow.Hits)
	}
}

// A walk whose AST side reads a binding the ANTLR side does not agree with
// differs, and the harness says so: the check bites.
func TestInverseReportsAMismatch(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	root := parseRoot(t, "SELECT id FROM users WHERE id = ?")
	_, sites := siteTokens(root)
	expr.BindParameter(sites[0], constLong(1))
	t.Cleanup(func() { expr.UnbindParameter(sites[0]) })
	table := expr.NewBindings(root.GetStart().GetInputStream(), nil, nil)
	table.Bind(expr.Binding{Offset: len("SELECT id FROM users WHERE id = "), Value: constLong(2)})
	r.SetBindings(table)
	var where antlrgen.IExpressionContext
	for _, c := range exprContexts(root) {
		if _, ok := c.GetParent().(antlrgen.IWhereExprContext); ok {
			where = c
		}
	}
	e, outcome := Pair(where)
	if outcome != Paired {
		t.Fatal(outcome)
	}
	if _, err := r.WalkPredicateOf(where, e); err != nil {
		t.Fatal(err)
	}
	sh := shadowOf(t)
	if sh.Mismatches[shadowResult] != 1 || sh.Matched[expr.WalkKindPredicate] != 0 {
		t.Fatalf("a mismatch went unreported: %v\n%s", sh.Mismatches, Snapshot())
	}
	if msg := Snapshot().FloorFailures(); !strings.Contains(msg, "mismatches between the ANTLR walker and the AST walker") {
		t.Errorf("the floors do not fail on a mismatch: %q", msg)
	}
}

// An expression that is not the one at the context's span is a locator
// mismatch: the harness pairs the text itself and checks it.
func TestInverseChecksTheLocatorAgainstTheBridge(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	ctx := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	other, _ := Pair(firstExpr(t, "SELECT id FROM users WHERE id = 1"))
	if _, err := r.WalkPredicateOf(ctx, other); err != nil {
		t.Logf("walk of the wrong expression: %v", err)
	}
	if got := shadowOf(t).Mismatches[shadowLocator]; got != 1 {
		t.Fatalf("%d locator mismatches, want 1:\n%s", got, Snapshot())
	}
	// And the right one is not reported.
	Reset()
	right, _ := Pair(ctx)
	if _, err := r.WalkPredicateOf(ctx, right); err != nil {
		t.Fatal(err)
	}
	if got := shadowOf(t).Mismatches[shadowLocator]; got != 0 {
		t.Errorf("the located expression is reported: %d", got)
	}
}

// A panic in the planner's AST walk reaches the caller (the planner's guard
// recovers it into an error), and the harness reports it: it must not look like
// a missing call.
func TestInverseReportsAWalkThatPanics(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	r.SetASTSubqueryPlanner(&astPlanner{panicOn: 1})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic did not reach the caller")
			}
		}()
		_, _ = walkOf(t, r, "SELECT id FROM users WHERE EXISTS (SELECT 1 FROM users)")
	}()
	rep := Snapshot()
	if rep.Shadow.Mismatches[shadowAborted] != 1 || rep.Count(Paired) != 0 {
		t.Fatalf("aborted %d paired %d, want 1 and 0:\n%s", rep.Shadow.Mismatches[shadowAborted], rep.Count(Paired), rep)
	}
	if msg := rep.FloorFailures(); !strings.Contains(msg, "mismatches") {
		t.Errorf("the floors do not fail on a panicked walk: %q", msg)
	}
	// The walk's state is put back: a later walk of the Resolver records afresh.
	r.SetASTSubqueryPlanner(&astPlanner{})
	if _, err := walkOf(t, r, "SELECT id FROM users WHERE EXISTS (SELECT 1 FROM users)"); err != nil {
		t.Fatal(err)
	}
	if got := Snapshot().Shadow.Compared[expr.WalkKindPredicate]; got != 1 {
		t.Errorf("compared %d after the panic, want 1", got)
	}
}

// The pins of a planner call are made in the statement's table by the AST walk,
// and the ANTLR replay pins them again in its fork: the sets agree, and the
// statement's own table holds exactly what the AST walk pinned.
func TestInverseReplaysThePinsOfAPlannerCall(t *testing.T) {
	withHarness(t)
	root := parseRoot(t, "SELECT id FROM users WHERE id = (SELECT 1) AND id = (SELECT 2)")
	table := expr.NewBindings(root.GetStart().GetInputStream(), nil, nil)
	bindingBound(table, root)
	t.Cleanup(func() {
		bindMu.Lock()
		defer bindMu.Unlock()
		delete(active, table.Stream())
	})
	var where antlrgen.IExpressionContext
	for _, c := range exprContexts(root) {
		if _, ok := c.GetParent().(antlrgen.IWhereExprContext); ok {
			where = c
		}
	}
	r := newResolver(t)
	r.SetBindings(table)
	r.SetASTSubqueryPlanner(&astPlanner{table: table, pins: [][]int{{2}, {0, 1}}})
	e, _ := Pair(where)
	if _, err := r.WalkPredicateOf(where, e); err != nil {
		t.Fatal(err)
	}
	if got := table.Pinned(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("the walk pinned %v, want [0 1 2]", got)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 1 || sh.Matched[expr.WalkKindPredicate] != 1 || sh.TotalMismatches() != 0 {
		t.Errorf("compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
}

// The ANTLR replay answers the AST walk's planner calls from the record and
// says how its own differ: a context whose queries are not the AST walk's.
func TestInverseSubqueryReplayReportsACallThatDiffers(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	r.SetASTSubqueryPlanner(&astPlanner{})
	// The AST expression has two subqueries and the context one: the replay of
	// the ANTLR walk makes one call where the AST walk made two.
	ctx := whereExpr(t, "SELECT id FROM users WHERE id = (SELECT 1)")
	e := astOf(t, "SELECT id FROM users WHERE id = (SELECT 1) AND id = (SELECT 2)")
	_, _ = r.WalkPredicateOf(ctx, e)
	sh := shadowOf(t)
	if sh.Mismatches[shadowSubqueries] != 1 {
		t.Fatalf("subquery mismatches %v, want one:\n%s", sh.Mismatches, Snapshot())
	}
}

// The token table is made only when a walk reads it: a literal spelled in an
// error. The error the AST walk gives is the ANTLR walk's, with the literal as
// written.
func TestInverseMakesTheTokenTableOnlyWhenAWalkReadsIt(t *testing.T) {
	withHarness(t)
	made := 0
	arm := func(r *expr.Resolver, ctx antlrgen.IExpressionContext) {
		d := streamOf(ctx)
		r.SetTokensFunc(func() *ast.Tokens { made++; return d.tokensOf() })
	}
	r := newResolver(t)
	ok := whereExpr(t, "SELECT id FROM users WHERE id = 1")
	arm(r, ok)
	e, _ := Pair(ok)
	if _, err := r.WalkPredicateOf(ok, e); err != nil || made != 0 {
		t.Fatalf("a walk that reads no spelling made the table %d times (err %v)", made, err)
	}
	bad := whereExpr(t, "SELECT id FROM users WHERE id = X'abc'")
	arm(r, bad)
	e, _ = Pair(bad)
	_, err := r.WalkPredicateOf(bad, e)
	var invalid *expr.InvalidBinaryLiteralError
	if !errors.As(err, &invalid) || invalid.Text != "X'abc'" || made != 1 {
		t.Fatalf("error %v (made the table %d times), want the literal as written", err, made)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 2 || sh.TotalMismatches() != 0 {
		t.Errorf("compared %v mismatches %v:\n%s", sh.Compared, sh.Mismatches, Snapshot())
	}
}
