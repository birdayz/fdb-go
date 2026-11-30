package expr_test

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
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// plannerCall is one call to a subquery planner: its kind and where the query
// starts, which both parsers measure the same way in ASCII text.
type plannerCall struct {
	scalar bool
	start  int
}

// fakeSubqueries is the subquery planner of both walkers: it numbers its calls,
// answers the n-th with alias qn, and fails the ones it is told to. It plans
// nothing, so a walk that makes the same calls gets the same answers.
type fakeSubqueries struct {
	calls []plannerCall
	fail  map[int]error
}

func (f *fakeSubqueries) answer(scalar bool, start int) (values.CorrelationIdentifier, values.Type, error) {
	f.calls = append(f.calls, plannerCall{scalar, start})
	n := len(f.calls)
	if err := f.fail[n]; err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	alias := values.NamedCorrelationIdentifier(fmt.Sprintf("q%d", n))
	if scalar {
		return alias, values.NullableInt, nil
	}
	return alias, values.NewRecordType("", true, []values.Field{{Name: "X", FieldType: values.NullableInt}}), nil
}

type legacyPlanner struct{ f *fakeSubqueries }

func (p legacyPlanner) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return p.f.answer(false, q.GetStart().GetStart())
}

func (p legacyPlanner) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return p.f.answer(true, q.GetStart().GetStart())
}

type astPlanner struct{ f *fakeSubqueries }

func (p astPlanner) BuildExists(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return p.f.answer(false, q.Pos().Start.Offset)
}

func (p astPlanner) BuildScalar(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return p.f.answer(true, q.Pos().Start.Offset)
}

// subqueryRun is one entry kind's walk of a snippet by both walkers.
type subqueryRun struct {
	kind  expr.WalkKind
	out   walkOutcome
	calls []plannerCall
}

// subqueryBoth walks the expression of a statement, which parse finds, with
// each entry kind by both walkers, each with a planner that fails the calls of
// fail, or with none, and requires the same calls in the same order on top of
// what walkBoth compares.
func subqueryBoth(t *testing.T, sql string, parse func(*testing.T, string) antlrgen.IExpressionContext, fail map[int]error, planners bool) []subqueryRun {
	t.Helper()
	var runs []subqueryRun
	for _, kind := range walkKinds {
		a, s := buildFunctionScope(t)
		r, rAST := expr.New(a, s), expr.New(a, s)
		fl, fa := &fakeSubqueries{fail: fail}, &fakeSubqueries{fail: fail}
		if planners {
			r.SetSubqueryPlanner(legacyPlanner{fl})
			rAST.SetASTSubqueryPlanner(astPlanner{fa})
		}
		ctx := parse(t, sql)
		e, outcome := exprshadow.Pair(ctx)
		if outcome != exprshadow.Paired {
			t.Fatalf("%s: the call does not pair: %v", sql, outcome)
		}
		rAST.SetTokens(mustTokens(t, sql))
		out, np := walkBoth(t, kind, ctx, e, r, rAST)
		if np != nil {
			t.Errorf("%s (%s): the AST walker stopped at %s", sql, kind, np.Family)
		}
		if !slices.Equal(fl.calls, fa.calls) {
			t.Errorf("%s (%s): the ANTLR walker called the planner %v, the AST walker %v", sql, kind, fl.calls, fa.calls)
		}
		runs = append(runs, subqueryRun{kind, out, fl.calls})
	}
	return runs
}

func whereOf(where string) (string, func(*testing.T, string) antlrgen.IExpressionContext) {
	return "SELECT * FROM users u WHERE " + where, parseFirstWhereExpr
}

func itemOf(item string) (string, func(*testing.T, string) antlrgen.IExpressionContext) {
	return "SELECT " + item + " FROM users u", parseFirstSelectExpr
}

const existsSQL = "EXISTS (SELECT 1 FROM users u2 WHERE u2.id = u.id)"

// subqueryTally is what a list of snippets reached, so that a list that fails
// alike for one reason, or never reaches the planner, is not vacuous.
type subqueryTally struct {
	mu                        sync.Mutex
	walks, ok, nested, called int
	planner, noPlanner        int
}

func (s *subqueryTally) add(runs []subqueryRun, planners bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range runs {
		s.walks++
		var nested *expr.NestedExistsProjectionError
		var shape *expr.UnsupportedExpressionShapeError
		switch {
		case r.out.err == nil:
			s.ok++
		case errors.As(r.out.err, &nested):
			s.nested++
		case errors.As(r.out.err, &shape) && strings.Contains(shape.Shape, "no SubqueryPlanner"):
			s.noPlanner++
		}
		if len(r.calls) > 0 {
			s.called++
		}
	}
}

// CASE, both forms, walks to what the ANTLR walker's does in every position:
// the conditions as predicates first and as values second, the arms as function
// arguments (which flatten a one-field record), the mixed types and the errors.
func TestASTWalkerMatchesTheANTLRWalkerOnCase(t *testing.T) {
	t.Parallel()
	cases := []string{
		// searched: shapes
		"CASE WHEN active THEN 1 ELSE 2 END = 1", "CASE WHEN active THEN 1 END = 1", "CASE WHEN id = 1 THEN 'a' WHEN id = 2 THEN 'b' ELSE 'c' END = name",
		"CASE WHEN id = 1 AND active THEN 1 ELSE 0 END = 1", "CASE WHEN id = 1 OR NOT active THEN 1 ELSE 0 END = 1", "CASE WHEN active XOR (id = 2) THEN 1 END = 1",
		// a parenthesised compound condition is a grouping, not a record
		"CASE WHEN (id = 1 AND active) THEN 1 ELSE 0 END = 1", "CASE WHEN (id = 1) THEN 1 END = 1", "CASE WHEN (active) THEN 1 END = 1", "CASE WHEN ((active)) THEN 1 END = 1",
		"CASE WHEN (NOT active) THEN 1 END = 1", "CASE WHEN NOT (active) THEN 1 END = 1",
		// a comparison is a legal consequent
		"CASE WHEN active THEN id > 3 ELSE FALSE END", "CASE WHEN active THEN id > 3 ELSE id < 1 END = TRUE", "CASE WHEN active THEN (id > 3) END",
		// a one-field record flattens in an arm, a longer one does not
		"CASE WHEN active THEN (5) ELSE 6 END = 5", "CASE WHEN active THEN (5) ELSE (6) END = 5", "CASE WHEN active THEN 5 ELSE (6) END = 5",
		"CASE WHEN active THEN (5, 6) ELSE (7, 8) END = (5, 6)", "CASE WHEN active THEN (id) END = 1", "CASE WHEN active THEN ((id)) ELSE ((1)) END = 1",
		"CASE WHEN active THEN [(id)] END = [(id)]",
		// the condition must be a boolean: an answer, not a decline
		"CASE WHEN 1 THEN 'p' ELSE 'q' END = 'p'", "CASE WHEN id THEN 1 END = 1", "CASE WHEN name THEN 1 END = 1", "CASE WHEN 'x' THEN 1 END = 1",
		"CASE WHEN id + 1 THEN 1 END = 1", "CASE WHEN 1.5 THEN 1 END = 1", "CASE WHEN NULL THEN 1 ELSE 2 END = 2", "CASE WHEN TRUE THEN 1 END = 1",
		"CASE WHEN active THEN 1 WHEN 2 THEN 2 END = 1", "CASE WHEN CAST(NULL AS BOOLEAN) THEN 1 ELSE 2 END = 2", "CASE WHEN CAST(id AS STRING) THEN 1 END = 1",
		// errors, and which comes first
		"CASE WHEN nosuch THEN 1 END = 1", "CASE WHEN active THEN nosuch END = 1", "CASE WHEN active THEN 1 ELSE nosuch END = 1", "CASE WHEN nosuch THEN nosuch2 ELSE nosuch3 END = 1",
		"CASE WHEN active THEN nosuch WHEN nosuch2 THEN 1 END = 1", "CASE WHEN id = nosuch THEN 1 END = 1", "CASE WHEN nosuch = 1 AND active THEN 1 END = 1",
		"CASE WHEN active THEN 1 END = nosuch",
		// parameters, in source order, and walked twice when the condition falls back
		"CASE WHEN ? THEN ? ELSE ? END = ?", "CASE WHEN id = ? THEN ? WHEN id = ? THEN ? ELSE ? END = ?", "CASE WHEN ? AND nosuch THEN ? END = ?",
		"CASE WHEN (? = id) AND (? = id) THEN ? END = ?", "CASE WHEN active THEN ?foo ELSE ?bar END = ?foo", "CASE WHEN ? THEN 1 END = ?",
		// mixed types
		"CASE WHEN active THEN 1 ELSE 'a' END = 1", "CASE WHEN active THEN 1 WHEN (id = 2) THEN 2.5 ELSE 3 END = 1", "CASE WHEN active THEN 1 WHEN (id = 2) THEN 2L ELSE 3 END = 1",
		"CASE WHEN active THEN NULL ELSE 1 END IS NULL", "CASE WHEN active THEN NULL END IS NULL", "CASE WHEN active THEN TRUE ELSE 1 END", "CASE WHEN active THEN [1] ELSE [2, 3] END = [1]",
		"CASE WHEN active THEN id ELSE name END = 1", "CASE WHEN active THEN 1.5 ELSE 1 END = 1", "CASE WHEN active THEN f ELSE big END = 1", "CASE WHEN active THEN 'a' ELSE NULL END = 'a'",
		"CASE WHEN active THEN NULL ELSE NULL END IS NULL", "CASE WHEN active THEN [1] ELSE [1.5] END = [1]", "CASE WHEN active THEN (1, 2) ELSE (1, 'a') END = (1, 2)",
		"CASE WHEN active THEN dt ELSE ts END = ts", "CASE WHEN active THEN ts ELSE dt END = ts", "CASE WHEN active THEN dt ELSE dt END = dt", "CASE WHEN active THEN dt ELSE 'x' END = dt",
		"CASE WHEN active THEN dt WHEN (id = 2) THEN ts ELSE dt END = ts",
		// nesting
		"CASE WHEN CASE WHEN active THEN TRUE ELSE FALSE END THEN 1 ELSE 2 END = 1", "CASE WHEN active THEN CASE WHEN (id = 2) THEN 1 ELSE 2 END ELSE 3 END = 1",
		"CASE WHEN active THEN 1 END = CASE WHEN (id = 2) THEN 1 END", "CASE WHEN CASE id WHEN 1 THEN TRUE END THEN 1 END = 1", "CASE id WHEN CASE WHEN active THEN 1 END THEN 1 END = 1",
		// as a predicate, and in each operand position
		"CASE WHEN active THEN TRUE ELSE FALSE END", "NOT CASE WHEN active THEN TRUE END", "CASE WHEN active THEN TRUE END AND (id = 2)", "(CASE WHEN active THEN TRUE END)",
		"(id = 2) OR CASE WHEN active THEN TRUE END", "CASE WHEN active THEN 1 END", "NOT CASE WHEN active THEN 1 END", "(CASE WHEN active THEN 1 END)", "[CASE WHEN active THEN TRUE END]",
		"id IN (CASE WHEN active THEN 1 END, 2)", "CASE WHEN active THEN 1 END IN (1, 2)", "CASE WHEN active THEN 1 END BETWEEN 0 AND 2", "id BETWEEN CASE WHEN active THEN 1 END AND 2",
		"CASE WHEN active THEN 1 END IS NULL", "CASE WHEN active THEN TRUE END IS TRUE", "CASE WHEN active THEN 1 END + 1 = 2", "CASE WHEN active THEN name END LIKE 'a'",
		"[CASE WHEN active THEN 1 END] = [1]", "[1, 2][CASE WHEN active THEN 1 END] = 1", "abs(CASE WHEN active THEN 1 END) = 1", "coalesce(CASE WHEN active THEN 1 END, 2) = 1",
		"CAST(CASE WHEN active THEN 1 END AS STRING) = '1'", "(CASE WHEN active THEN 1 END, 2) = (1, 2)", "id = 1 AND CASE WHEN active THEN TRUE END",
		// simple form
		"CASE id WHEN 1 THEN 'a' WHEN 2 THEN 'b' ELSE 'c' END = name", "CASE id WHEN 1 THEN 'a' END = name", "CASE (id) WHEN (1) THEN (5) ELSE (6) END = 5",
		"CASE id WHEN 'x' THEN 1 END = 1", "CASE nosuch WHEN 1 THEN 1 END = 1", "CASE id WHEN nosuch THEN 1 END = 1", "CASE id WHEN 1 THEN nosuch END = 1",
		"CASE id WHEN 1 THEN 2 ELSE nosuch END = 1", "CASE id WHEN 1 THEN id > 3 ELSE FALSE END", "CASE ? WHEN ? THEN ? ELSE ? END = ?", "CASE id WHEN ? THEN ? WHEN ? THEN ? END = ?",
		"CASE active WHEN TRUE THEN 1 ELSE 2 END = 1", "CASE id WHEN id > 1 THEN 1 END = 1", "CASE id > 1 WHEN TRUE THEN 1 END = 1", "CASE NULL WHEN NULL THEN 1 ELSE 2 END = 2",
		"CASE id WHEN 1 THEN (5, 6) ELSE (7, 8) END = (5, 6)", "CASE id WHEN 1 THEN 1 ELSE 'a' END = 1", "CASE id WHEN 1 THEN (id) ELSE 2 END = 1", "CASE (id, 1) WHEN (1, 1) THEN 1 END = 1",
		"CASE id WHEN 1 THEN dt ELSE ts END = ts", "CASE dt WHEN ts THEN 1 END = 1", "CASE name WHEN 'a' THEN 1 WHEN 2 THEN 2 END = 1", "CASE [id] WHEN [1] THEN 1 END = 1",
		"CASE id WHEN 1 THEN 1 END", "CASE id WHEN 1 THEN TRUE END", "NOT CASE id WHEN 1 THEN TRUE END", "CASE active WHEN TRUE THEN TRUE END AND (id = 2)",
	}
	var tally subqueryTally
	for _, c := range cases {
		t.Run(c, func(t *testing.T) {
			t.Parallel()
			sql, parse := whereOf(temporal(c))
			tally.add(subqueryBoth(t, sql, parse, nil, false), false)
			sql, parse = itemOf(temporal(c))
			tally.add(subqueryBoth(t, sql, parse, nil, false), false)
		})
	}
	t.Cleanup(func() {
		// The comparison is vacuous if the snippets fail alike.
		t.Logf("%d CASE walks: %d walked, %d failed", tally.walks, tally.ok, tally.walks-tally.ok)
		if tally.walks != 6*len(cases) || tally.ok < 300 || tally.walks-tally.ok < 300 {
			t.Errorf("%d walks, %d ok: want 6 per snippet, at least 300 walking and 300 failing", tally.walks, tally.ok)
		}
	})
}

// A mixed-type CASE is typed by the common type of its arms, which a CASE of
// incompatible ones does not have, and the AST walker types it the same
// (walkBoth requires it; this pins the types so that the comparison is not of
// two equally wrong answers).
func TestASTWalkerCaseResultTypes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ item, want string }{
		{"CASE WHEN active THEN 1 ELSE 2 END", "INT"},
		{"CASE WHEN active THEN id WHEN id = 2 THEN f ELSE 3 END", "FLOAT"},
		{"CASE WHEN active THEN 1 ELSE 'a' END", "UNKNOWN"},
		{"CASE WHEN active THEN NULL END", "NULL"},
		{"CASE id WHEN 1 THEN 'a' ELSE 'b' END", "STRING"},
	} {
		sql, parse := itemOf(c.item)
		got := subqueryBoth(t, sql, parse, nil, false)[1]
		if got.out.err != nil {
			t.Errorf("%s: %v", c.item, got.out.err)
			continue
		}
		if typ := strings.ToUpper(got.out.v.Type().String()); !strings.Contains(typ, c.want) {
			t.Errorf("%s: type %s, want %s", c.item, typ, c.want)
		}
	}
}

// EXISTS and scalar subqueries walk to what the ANTLR walker's do, call the
// planner as often, in the same order and for the same queries, and fail the
// same ways, in every position: the foldable shapes of a projection, the nested
// EXISTS it rejects, and the predicate position that takes them all.
func TestASTWalkerMatchesTheANTLRWalkerOnSubqueries(t *testing.T) {
	t.Parallel()
	const sub = existsSQL
	where := []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "NOT NOT " + sub, "((" + sub + "))", "NOT ((" + sub + "))", "NOT NOT NOT " + sub,
		"active AND " + sub, sub + " OR active", sub + " AND " + sub, "NOT " + sub + " AND NOT " + sub, sub + " XOR active", "(active AND " + sub + ") OR (id = 2)",
		"nosuch AND " + sub, sub + " AND nosuch", "id = ? AND " + sub + " AND id = ?",
		// buried in a scalar position
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1", "(" + sub + ") = TRUE", "(" + sub + ") IS NULL", "(" + sub + ") IS NOT TRUE", "NOT (" + sub + ") IS NULL",
		"CASE " + sub + " WHEN TRUE THEN 1 END = 1", "CASE WHEN active THEN " + sub + " END", "[" + sub + "]", "(" + sub + ", 1) = (TRUE, 1)", "coalesce(" + sub + ", TRUE)",
		"id IN (1, " + sub + ")", "(" + sub + ") IN (TRUE)", "(" + sub + ") BETWEEN FALSE AND TRUE", "abs(" + sub + ")",
		// scalar subqueries
		"id = (SELECT 1)", "(SELECT 1) = id", "(SELECT MAX(id) FROM users) > 5", "(SELECT 1) + 1 = 2", "abs((SELECT 1)) = 1", "(SELECT 1)", "((SELECT 1))",
		"NOT (SELECT 1)", "(SELECT 1) AND active", "id = (SELECT 1) AND id = (SELECT 2)", "id = (SELECT 1) OR " + sub, "id IN (1, (SELECT 1))", "(SELECT 1) IN (1, 2)",
		"[(SELECT 1)] = [1]", "(SELECT 1, 2) = (1, 2)", "coalesce((SELECT 1), 2) = 1", "CASE WHEN (SELECT 1) THEN 1 END = 1", "CASE WHEN id = (SELECT 1) THEN 1 END = 1",
		"CASE WHEN id = 1 THEN (SELECT 1) ELSE (SELECT 2) END = 1", "(SELECT 1) IS NULL", "(SELECT 1) BETWEEN 0 AND 2", "(SELECT (SELECT 1)) = 1", "(SELECT 1 FROM users u3 WHERE " + sub + ") = 1",
		"id = (SELECT 1 FROM users u3 WHERE u3.id IN (SELECT 1)) AND " + sub, "nosuch = (SELECT 1)", "(SELECT 1) = nosuch", "id = ? AND id = (SELECT ?)",
		// IN over a subquery is not walked here: the planner handles it, as the ANTLR walker declines it
		"id IN (SELECT id FROM users)", "id NOT IN (SELECT 1)", "nosuch IN (SELECT 1)", "id IN (SELECT 1) AND " + sub, sub + " AND id IN (SELECT 1)",
		"(id, name) IN (SELECT id, name FROM users)",
		// the condition of a CASE is walked twice when the predicate walk declines
		"CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", "CASE WHEN nosuch AND " + sub + " THEN 1 END = 1", "CASE WHEN (SELECT 1) = id AND nosuch THEN 1 END = 1",
		"CASE WHEN ? AND " + sub + " AND nosuch THEN 1 END = ?", "CASE WHEN " + sub + " THEN " + sub + " ELSE " + sub + " END", "CASE WHEN " + sub + " THEN (SELECT 1) END = 1",
		"CASE WHEN id = (SELECT 1) AND " + sub + " THEN 1 END = 1", "CASE WHEN 1 AND " + sub + " THEN 1 END = 1",
	}
	projection := []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "((" + sub + "))", "NOT ((" + sub + "))", "(((" + sub + ")))",
		"NOT NOT " + sub, "active AND " + sub, sub + " AND active", "CASE WHEN " + sub + " THEN 1 ELSE 0 END", "(" + sub + ") = TRUE", "(" + sub + ") IS NULL",
		"coalesce(" + sub + ", TRUE)", "[" + sub + "]", "(" + sub + ", 1)", "CASE WHEN active THEN " + sub + " END", "nosuch AND " + sub, "(" + sub + " AND active)",
		"id IN (1, " + sub + ")", "(" + sub + ") IN (TRUE)", "id IN (SELECT id FROM users)", "(SELECT 1)", "(SELECT 1) + 1", "id = (SELECT 1)",
		"(SELECT MAX(id) FROM users) > 5", "CASE WHEN id = (SELECT 1) THEN 1 END", "(SELECT 1) IN (1, 2)", "((SELECT 1))", "(SELECT (SELECT 1))",
		"id = (SELECT 1) AND " + sub, "(SELECT 1 FROM users u3 WHERE " + sub + ")", "(SELECT 1 FROM users u3 WHERE " + sub + ") = 1", "(SELECT 1 FROM users u3 WHERE u3.id IN (SELECT 1)) = 1",
		"ABS((SELECT 1))", "CASE (SELECT 1) WHEN 1 THEN 2 END", "CASE WHEN active THEN (SELECT 1) ELSE 2 END",
	}
	var with, without subqueryTally
	for _, c := range where {
		t.Run("WHERE "+c, func(t *testing.T) {
			t.Parallel()
			sql, parse := whereOf(c)
			with.add(subqueryBoth(t, sql, parse, nil, true), true)
			without.add(subqueryBoth(t, sql, parse, nil, false), false)
		})
	}
	for _, c := range projection {
		t.Run("SELECT "+c, func(t *testing.T) {
			t.Parallel()
			sql, parse := itemOf(c)
			with.add(subqueryBoth(t, sql, parse, nil, true), true)
			without.add(subqueryBoth(t, sql, parse, nil, false), false)
		})
	}
	t.Cleanup(func() {
		t.Logf("with a planner: %+v; without: %+v", &subqueryTallyView{with.walks, with.ok, with.nested, with.called, with.noPlanner}, &subqueryTallyView{without.walks, without.ok, without.nested, without.called, without.noPlanner})
		if with.called < 150 || with.nested < 25 || with.ok < 120 {
			t.Errorf("with a planner: %d walks reached it, %d were nested EXISTS, %d walked: want 150, 25 and 120", with.called, with.nested, with.ok)
		}
		if without.called != 0 || without.noPlanner < 100 {
			t.Errorf("without a planner: %d calls, %d refusals: want none and 100", without.called, without.noPlanner)
		}
	})
}

type subqueryTallyView struct{ walks, ok, nested, called, noPlanner int }

// The projection foldable shapes (a bare EXISTS, its NOT, its parentheses)
// walk to an ExistsValue, and a NESTED EXISTS is rejected before anything else
// is walked, whatever else is wrong with the expression.
func TestASTWalkerRejectsANestedExistsInAProjection(t *testing.T) {
	t.Parallel()
	const sub = existsSQL
	for _, c := range []struct {
		item   string
		nested bool
	}{
		{sub, false},
		{"NOT " + sub, false},
		{"(" + sub + ")", false},
		{"NOT (" + sub + ")", false},
		{"((" + sub + "))", false},
		{"NOT ((" + sub + "))", false},
		{"NOT NOT " + sub, true},
		{sub + " AND active", true},
		{"active AND " + sub, true},
		{"CASE WHEN " + sub + " THEN 1 ELSE 0 END", true},
		{"(" + sub + ") = TRUE", true},
		{"(" + sub + ") IS NULL", true},
		{"coalesce(" + sub + ", TRUE)", true},
		{"nosuch AND " + sub, true},
		{sub + " AND nosuch", true},
		{"nosuch = 1 AND " + sub, true},
		{"CASE WHEN nosuch THEN " + sub + " END", true},
		// below a scalar subquery or an IN the EXISTS is another query's, and the IN list is no query level at all
		{"(SELECT 1 FROM users u3 WHERE " + sub + ") = 1", false},
		{"id IN (1, " + sub + ")", false},
		{"id IN (SELECT 1 FROM users u3 WHERE " + sub + ")", false},
	} {
		sql, parse := itemOf(c.item)
		runs := subqueryBoth(t, sql, parse, nil, true)
		proj := runs[2]
		var nested *expr.NestedExistsProjectionError
		if got := errors.As(proj.out.err, &nested); got != c.nested {
			t.Errorf("SELECT %s: nested EXISTS error %v (%v), want %v", c.item, got, proj.out.err, c.nested)
		}
		if c.nested && len(proj.calls) != 0 {
			t.Errorf("SELECT %s: the planner was called %d times before the rejection", c.item, len(proj.calls))
		}
		// The other positions walk it: only the projection rejects.
		if c.nested && errors.As(runs[1].out.err, &nested) {
			t.Errorf("SELECT %s: the expression walk rejected it", c.item)
		}
	}
}

// A planner's error comes back as it is, the calls stop at it, and a walk that
// calls the planner twice (the condition of a CASE whose predicate walk fails)
// calls it twice in the AST walker too and reports the first walk's error, or
// none when the second walk succeeds.
func TestASTWalkerReplaysSubqueryErrors(t *testing.T) {
	t.Parallel()
	errFirst, errSecond := errors.New("first planner failure"), errors.New("second planner failure")
	const sub = existsSQL
	for _, c := range []struct {
		name  string
		where string
		fail  map[int]error
		want  error  // the planner's error the walk returns
		text  string // else the text of the walk's own error; both empty: the walk succeeds
		calls int
	}{
		{"exists", sub, map[int]error{1: errFirst}, errFirst, "", 1},
		{"scalar", "id = (SELECT 1)", map[int]error{1: errFirst}, errFirst, "", 1},
		{"second of two", "id = (SELECT 1) AND " + sub, map[int]error{2: errSecond}, errSecond, "", 2},
		{"first of two stops the walk", "id = (SELECT 1) AND " + sub, map[int]error{1: errFirst, 2: errSecond}, errFirst, "", 1},
		{"after the failure nothing is walked", "id = (SELECT 1) AND nosuch AND " + sub, map[int]error{1: errFirst}, errFirst, "", 1},
		{"CASE condition falls back and calls again", "CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", nil, nil, "NOSUCH", 2},
		{"CASE condition, first call fails", "CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", map[int]error{1: errFirst}, errFirst, "", 2},
		{"CASE condition, second call fails, the first error stands", "CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", map[int]error{2: errSecond}, nil, "NOSUCH", 2},
		// the predicate walk declines the failed call, and the value walk that follows succeeds
		{"CASE condition that is a scalar subquery, the failure is dropped", "CASE WHEN (SELECT 1) THEN 1 END = 1", map[int]error{1: errFirst}, nil, "", 2},
		{"CASE arm", "CASE WHEN active THEN (SELECT 1) END = 1", map[int]error{1: errFirst}, errFirst, "", 1},
		{"no failure", sub + " AND id = (SELECT 1)", nil, nil, "", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sql, parse := whereOf(c.where)
			// The expectations are of the predicate walk, which takes every shape here;
			// the other entry kinds are compared with the ANTLR walker's all the same.
			run := subqueryBoth(t, sql, parse, c.fail, true)[0]
			if len(run.calls) != c.calls {
				t.Errorf("%s: %d planner calls %v, want %d", run.kind, len(run.calls), run.calls, c.calls)
			}
			switch {
			case c.want != nil && !errors.Is(run.out.err, c.want):
				t.Errorf("%s: error %v, want %v", run.kind, run.out.err, c.want)
			case c.text != "" && (run.out.err == nil || !strings.Contains(run.out.err.Error(), c.text)):
				t.Errorf("%s: error %v, want one with %q", run.kind, run.out.err, c.text)
			case c.want == nil && c.text == "" && run.out.err != nil:
				t.Errorf("%s: error %v, want none", run.kind, run.out.err)
			}
		})
	}
}

// With no planner a subquery declines as a shape, as the ANTLR walker's does.
func TestASTWalkerSubqueryWithoutAPlannerDeclines(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ where, want string }{
		{existsSQL, "EXISTS (no SubqueryPlanner)"},
		{"id = (SELECT 1)", "scalar subquery (no SubqueryPlanner)"},
		{"NOT " + existsSQL, "EXISTS (no SubqueryPlanner)"},
	} {
		sql, parse := whereOf(c.where)
		run := subqueryBoth(t, sql, parse, nil, false)[0]
		var shape *expr.UnsupportedExpressionShapeError
		if !errors.As(run.out.err, &shape) || shape.Shape != c.want {
			t.Errorf("%s of %q: %v, want the shape %q", run.kind, c.where, run.out.err, c.want)
		}
	}
}

// A subquery's alias and type reach the value as the planner returned them.
func TestASTWalkerSubqueryValuesCarryThePlannersAnswer(t *testing.T) {
	t.Parallel()
	a, s := buildFunctionScope(t)
	for _, item := range []string{"(SELECT 1)", existsSQL, "NOT " + existsSQL} {
		sql, parse := itemOf(item)
		e, _ := exprshadow.Pair(parse(t, sql))
		f := &fakeSubqueries{}
		r := expr.New(a, s)
		r.SetASTSubqueryPlanner(astPlanner{f})
		v, err := r.WalkExpressionForProjectionAST(e)
		if err != nil {
			t.Fatalf("%s: %v", item, err)
		}
		if _, ok := values.GetCorrelatedToOfValue(v)[values.NamedCorrelationIdentifier("q1")]; !ok {
			t.Errorf("%s: %s is not correlated to the planner's alias q1", item, values.ExplainValue(v))
		}
		if sq, ok := v.(*values.ScalarSubqueryValue); ok && sq.Type() != values.NullableInt {
			t.Errorf("%s: the scalar subquery has type %v, not the planner's", item, sq.Type())
		}
		if len(f.calls) != 1 {
			t.Errorf("%s: %d planner calls", item, len(f.calls))
		}
	}
}
