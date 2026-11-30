package exprshadow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// legacyPlanner is the subquery planner of the ANTLR walk. It counts its calls,
// fails the ones it is told to, and runs a hook on the first, which is how a
// test makes the planner re-enter the walker.
type legacyPlanner struct {
	mu      sync.Mutex
	calls   []string
	fail    map[int]error
	onFirst func()
}

func (p *legacyPlanner) answer(kind string, q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	p.mu.Lock()
	p.calls = append(p.calls, fmt.Sprintf("%s@%d", kind, q.GetStart().GetStart()))
	n := len(p.calls)
	p.mu.Unlock()
	if n == 1 && p.onFirst != nil {
		p.onFirst()
	}
	if err := p.fail[n]; err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	alias := values.NamedCorrelationIdentifier(fmt.Sprintf("q%d", n))
	if kind == "scalar" {
		return alias, values.NullableInt, nil
	}
	return alias, values.NewRecordType("", true, []values.Field{{Name: "X", FieldType: values.NullableInt}}), nil
}

func (p *legacyPlanner) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return p.answer("exists", q)
}

func (p *legacyPlanner) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return p.answer("scalar", q)
}

func (p *legacyPlanner) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

const twoSubqueries = "SELECT id FROM users WHERE id = (SELECT 1) AND EXISTS (SELECT 1 FROM users)"

// The AST walk replays the planner's calls and does not plan again: the planner
// sees each query once, and the two walks still agree, errors included.
func TestShadowReplaysSubqueriesWithoutPlanningThemAgain(t *testing.T) {
	withHarness(t)
	failure := errors.New("the planner failed")
	for _, c := range []struct {
		name  string
		fail  map[int]error
		calls int
	}{
		{"both answered", nil, 2},
		{"the second fails", map[int]error{2: failure}, 2},
		{"the first fails and stops the walk", map[int]error{1: failure}, 1},
	} {
		Reset()
		r := newResolver(t)
		p := &legacyPlanner{fail: c.fail}
		r.SetSubqueryPlanner(p)
		_, err := r.WalkPredicate(whereExpr(t, twoSubqueries))
		if (err != nil) != (c.fail != nil) {
			t.Fatalf("%s: the ANTLR walk gave %v", c.name, err)
		}
		if got := p.count(); got != c.calls {
			t.Errorf("%s: the planner was called %d times %v, want %d", c.name, got, p.calls, c.calls)
		}
		if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 1 || sh.Matched[expr.WalkKindPredicate] != 1 || sh.TotalMismatches() != 0 || Snapshot().Skipped() != 0 {
			t.Errorf("%s: compared %v matched %v skipped %d mismatches %v:\n%s", c.name, sh.Compared, sh.Matched, Snapshot().Skipped(), sh.Mismatches, Snapshot())
		}
		if sh := shadowOf(t); sh.HitsOf(expr.WalkKindPredicate, "exists-subquery") == 0 {
			t.Errorf("%s: the AST walk reached no subquery", c.name)
		}
	}
}

// A walk made from inside a planner call, on the same Resolver, is observed on
// its own and does not add its calls to the walk that made the planner call; a
// planner installed or removed during the walk is not put back over.
func TestShadowRecorderLetsAPlannerReenterAndReplaceItself(t *testing.T) {
	withHarness(t)
	r := newResolver(t)
	p := &legacyPlanner{}
	inner := whereExpr(t, "SELECT id FROM users WHERE (SELECT 1) = id")
	var innerErr error
	p.onFirst = func() { _, innerErr = r.WalkPredicate(inner) }
	r.SetSubqueryPlanner(p)
	if _, err := r.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = (SELECT 1)")); err != nil || innerErr != nil {
		t.Fatalf("walks: %v, inner %v", err, innerErr)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 2 || sh.Matched[expr.WalkKindPredicate] != 2 || sh.TotalMismatches() != 0 {
		t.Errorf("compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
	if p.count() != 2 {
		t.Errorf("the planner was called %d times, want 2", p.count())
	}

	// The planner takes itself off during the walk, as a clause's planner does
	// when it finishes: the walk after it has none.
	r2 := newResolver(t)
	p2 := &legacyPlanner{}
	p2.onFirst = func() { r2.SetSubqueryPlanner(nil) }
	r2.SetSubqueryPlanner(p2)
	if _, err := r2.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = (SELECT 1)")); err != nil {
		t.Fatal(err)
	}
	_, err := r2.WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = (SELECT 1)"))
	var shape *expr.UnsupportedExpressionShapeError
	if !errors.As(err, &shape) || !strings.Contains(shape.Shape, "no SubqueryPlanner") {
		t.Errorf("the planner came back after the walk: %v", err)
	}
	if sh := shadowOf(t); sh.TotalMismatches() != 0 {
		t.Errorf("mismatches %v:\n%s", sh.Mismatches, Snapshot())
	}
}

// replayOf walks sql's WHERE with the planner and returns what the observer
// handed to Done, with the offsets of the stream.
func replayOf(t *testing.T, sql string) (expr.WalkResult, *expr.TokenOffsets) {
	t.Helper()
	var res expr.WalkResult
	expr.SetWalkObserverForTesting(&expr.WalkObserver{Done: func(_ expr.WalkKind, _ antlrgen.IExpressionContext, r expr.WalkResult) { res = r }})
	t.Cleanup(func() { expr.SetWalkObserverForTesting(nil) })
	r := newResolver(t)
	r.SetSubqueryPlanner(&legacyPlanner{})
	ctx := whereExpr(t, sql)
	if _, err := r.WalkPredicate(ctx); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	expr.SetWalkObserverForTesting(nil)
	return res, streamOf(ctx).offsets()
}

func astOf(t *testing.T, sql string) ast.Expr {
	t.Helper()
	e, outcome := Pair(whereExpr(t, sql))
	if outcome != Paired {
		t.Fatalf("%s: %v", sql, outcome)
	}
	return e
}

// The replay says how an AST walk's planner calls differ from the observed
// walk's, which the harness reports as a mismatch: a call too many or too few,
// of the other kind, or for the query somewhere else in the text.
func TestReplayReportsAnASTWalkWhoseSubqueryCallsDiffer(t *testing.T) {
	const recorded = "SELECT id FROM users WHERE id = (SELECT 1)"
	res, offsets := replayOf(t, recorded)
	if res.Replay == nil {
		t.Fatal("the observer got no replay")
	}
	run := func(sql string, off *expr.TokenOffsets) expr.ReplayResult {
		return res.Replay.Run(expr.WalkKindPredicate, astOf(t, sql), nil, nil, off)
	}
	if got := run(recorded, offsets); got.SubqueryMismatch != "" || got.Err != nil {
		t.Errorf("the same text: mismatch %q, error %v", got.SubqueryMismatch, got.Err)
	}
	if got := run(recorded, nil); got.SubqueryMismatch != "" {
		t.Errorf("matching by order alone: %q", got.SubqueryMismatch)
	}
	for _, c := range []struct{ name, sql, want string }{
		{"too many", "SELECT id FROM users WHERE id = (SELECT 1) AND id = (SELECT 2)", "AST call #2 is BuildScalar, but the walk made 1 calls"},
		{"too few", "SELECT id FROM users WHERE id = 1", "made 0 of the walk's 1 planner calls"},
		{"of the other kind", "SELECT id FROM users WHERE EXISTS (SELECT 1 FROM users)", "AST call #1 is BuildExists, the walk's was BuildScalar"},
		{"of another query", "SELECT id FROM users WHERE  id = (SELECT 1)", "is of the query at bytes"},
	} {
		got := run(c.sql, offsets)
		if !strings.Contains(got.SubqueryMismatch, c.want) {
			t.Errorf("%s: mismatch %q, want it to contain %q", c.name, got.SubqueryMismatch, c.want)
		}
	}
}

// Walks of many goroutines, each with its own Resolver and planner, record and
// replay their own calls. The recorder is per walk and nothing of it is shared.
func TestShadowRecordsSubqueriesOfConcurrentWalks(t *testing.T) {
	withHarness(t)
	const workers, walks = 8, 25
	resolvers := make([]*expr.Resolver, workers)
	ctxs := make([][]antlrgen.IExpressionContext, workers)
	planners := make([]*legacyPlanner, workers)
	for i := range workers {
		resolvers[i], planners[i] = newResolver(t), &legacyPlanner{}
		resolvers[i].SetSubqueryPlanner(planners[i])
		for range walks {
			ctxs[i] = append(ctxs[i], whereExpr(t, twoSubqueries))
		}
	}
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, ctx := range ctxs[i] {
				if _, err := resolvers[i].WalkPredicate(ctx); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	for i, p := range planners {
		if p.count() != 2*walks {
			t.Errorf("worker %d: %d planner calls, want %d", i, p.count(), 2*walks)
		}
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != workers*walks || sh.Matched[expr.WalkKindPredicate] != workers*walks || sh.TotalMismatches() != 0 {
		t.Errorf("compared %v matched %v mismatches %v", sh.Compared, sh.Matched, sh.Mismatches)
	}
}

// A planner call pins the constants of the query it plans, and the AST walk that
// replays the call plans nothing, so the replay pins them again: the pinned set
// after the walk is the same on both sides.
func TestShadowReplaysThePinsOfAPlannerCall(t *testing.T) {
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
	p := &legacyPlanner{}
	// The first call pins position 2, the second positions 0 and 1.
	p.onFirst = func() { table.Pin(2) }
	r.SetSubqueryPlanner(&pinningPlanner{legacyPlanner: p, table: table})
	if _, err := r.WalkPredicate(where); err != nil {
		t.Fatal(err)
	}
	if got := table.Pinned(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("the walk pinned %v, want [0 1 2]", got)
	}
	if sh := shadowOf(t); sh.Compared[expr.WalkKindPredicate] != 1 || sh.Matched[expr.WalkKindPredicate] != 1 || sh.TotalMismatches() != 0 {
		t.Errorf("compared %v matched %v mismatches %v:\n%s", sh.Compared, sh.Matched, sh.Mismatches, Snapshot())
	}
}

// pinningPlanner pins positions in a table as the second call plans.
type pinningPlanner struct {
	*legacyPlanner
	table *expr.Bindings
}

func (p *pinningPlanner) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	alias, typ, err := p.legacyPlanner.BuildScalar(q)
	if p.count() == 2 {
		p.table.Pin(0)
		p.table.Pin(1)
	}
	return alias, typ, err
}
