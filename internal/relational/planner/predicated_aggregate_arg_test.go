package planner

import (
	"errors"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	api "fdb.dev/internal/relational/relapi"
)

// A predicate (IS, IN, BETWEEN, LIKE) changes the value of the atom it tests, so
// an aggregate argument, a SELECT element or a position carrying one is an
// expression, not the atom. These tests state the answers of the legacy
// inspectors and of their AST counterparts side by side, because the
// differential only proves the two agree.

// predAggStatement parses sql the way the differential does and returns the
// legacy contexts with a checker over the AST of the same text.
func predAggStatement(t *testing.T, sql string) (contexts, *textInfo) {
	t.Helper()
	var pc ParseCache
	st, err := pc.parseStatement(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	ti, err := newTextInfo(sql)
	if err != nil {
		t.Fatalf("AST of %q: %v", sql, err)
	}
	return collectContexts(st.root), ti
}

func TestPredicatedAggregateArgumentIsNotItsAtom(t *testing.T) {
	t.Parallel()
	const sql = "SELECT SUM(a), SUM(a IS NULL), COUNT(a IN (1, 2)), COUNT(a BETWEEN 1 AND 2), COUNT(a), COUNT(*) FROM t"
	cx, ti := predAggStatement(t, sql)
	want := []struct {
		outName string
		bare    bool // the argument is a bare column
	}{
		{"SUM(A)", true},
		{"SUM(A IS NULL)", false},
		{"COUNT(A IN(1,2))", false},
		{"COUNT(A BETWEEN 1 AND 2)", false},
		{"COUNT(A)", true},
		{"COUNT(*)", false},
	}
	if len(cx.awfs) != len(want) {
		t.Fatalf("%d aggregates, want %d", len(cx.awfs), len(want))
	}
	seen := map[string]bool{}
	for i, awf := range cx.awfs {
		_, argCol, argExpr, outName, _, _, _, _, _, ok := extractAwfFields(awf)
		if !ok {
			t.Fatalf("legacy extractAwfFields(%q) did not classify", awf.GetText())
		}
		call, isCall := mustPair(t, ti, awf).(*ast.FuncCallExpr)
		if !isCall {
			t.Fatalf("%q is not a call in the AST", awf.GetText())
		}
		got, gok := ti.src.extractAwfFieldsAST(call)
		if !gok {
			t.Fatalf("AST extractAwfFields(%q) did not classify", awf.GetText())
		}
		w := want[i]
		legacyBare := argCol != ""
		if outName != w.outName || legacyBare != w.bare || (argExpr != nil) != (!w.bare && w.outName != "COUNT(*)") {
			t.Errorf("legacy %s: name %q bare=%v expr=%v, want %q bare=%v", awf.GetText(), outName, legacyBare, argExpr != nil, w.outName, w.bare)
		}
		if got.outName != w.outName || (got.argCol != "") != w.bare {
			t.Errorf("AST %s: name %q bare=%v, want %q bare=%v", awf.GetText(), got.outName, got.argCol != "", w.outName, w.bare)
		}
		// COUNT(a) appears twice by name only when the predicated twin folds into it.
		if w.outName != "SUM(A)" && w.outName != "COUNT(A)" && w.outName != "COUNT(*)" && seen[outName] {
			t.Errorf("%q names two aggregates", outName)
		}
		seen[outName] = true
	}
}

func TestPredicatedSelectElementIsNotTheAggregate(t *testing.T) {
	t.Parallel()
	const sql = "SELECT SUM(a) IS NULL, COUNT(*) IN (0), COUNT(*) BETWEEN 1 AND 2, COUNT(*), SUM(a) FROM t"
	cx, ti := predAggStatement(t, sql)
	if len(cx.blocks) != 1 {
		t.Fatalf("%d blocks, want 1", len(cx.blocks))
	}
	q, ok := ti.br.SelectQuery(cx.blocks[0])
	if !ok {
		t.Fatal("block has no AST SelectQuery")
	}
	wantAgg := []bool{false, false, false, true, true}
	wantStar := []bool{false, false, false, true, false}
	elems := cx.blocks[0].SelectElements().AllSelectElement()
	for i, el := range elems {
		e := el.(*antlrgen.SelectExpressionElementContext)
		item := q.Items()[i].(*ast.SelectExpr)
		_, _, _, _, _, _, _, _, _, legacyAgg := extractAggFunc(e)
		_, astAgg := ti.src.extractAggFuncAST(item, q)
		if legacyAgg != wantAgg[i] || astAgg != wantAgg[i] {
			t.Errorf("%s: extractAggFunc legacy=%v AST=%v, want %v", e.GetText(), legacyAgg, astAgg, wantAgg[i])
		}
		if got, gotAST := checkCountStar(e), checkCountStarAST(item); got != wantStar[i] || gotAST != wantStar[i] {
			t.Errorf("%s: checkCountStar legacy=%v AST=%v, want %v", e.GetText(), got, gotAST, wantStar[i])
		}
	}
}

func TestOnlyABareIntegerIsASelectListPosition(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a, b, c FROM t ORDER BY 1 IS NULL, 2 IN (1), 3 BETWEEN 1 AND 2, 1 LIKE 'x', 2, c"
	cx, ti := predAggStatement(t, sql)
	order := cx.blocks[0].OrderByClause().AllOrderByExpression()
	wantPos := []int64{0, 0, 0, 0, 2, 0}
	for i, o := range order {
		e, ok := ti.br.Expr(o.Expression())
		if !ok {
			t.Fatalf("ORDER BY item %d has no AST expression", i)
		}
		legacy, lok := selectListPosition(o.Expression())
		got, gok := selectListPositionAST(e)
		if legacy != wantPos[i] || lok != (wantPos[i] != 0) || got != wantPos[i] || gok != lok {
			t.Errorf("%s: legacy (%d %v), AST (%d %v), want position %d", o.GetText(), legacy, lok, got, gok, wantPos[i])
		}
	}
	// One positional item remains, so the block still has a positional ORDER BY.
	q, _ := ti.br.SelectQuery(cx.blocks[0])
	if !hasPositionalOrderBy(cx.blocks[0]) || !hasPositionalOrderByAST(q) {
		t.Error("ORDER BY 2 is no longer positional")
	}
	cx2, ti2 := predAggStatement(t, "SELECT a, b FROM t ORDER BY 1 IS NULL, b IN (1)")
	q2, _ := ti2.br.SelectQuery(cx2.blocks[0])
	if hasPositionalOrderBy(cx2.blocks[0]) || hasPositionalOrderByAST(q2) {
		t.Error("a predicated integer made the ORDER BY positional")
	}
}

func mustPair(t *testing.T, ti *textInfo, ctx *antlrgen.AggregateWindowedFunctionContext) ast.Expr {
	t.Helper()
	e, ok := ti.br.Expr(ctx)
	if !ok {
		t.Fatalf("%q has no AST expression", ctx.GetText())
	}
	return e
}

const predAggSchema = "CREATE TABLE T (id BIGINT, a BIGINT, b BIGINT, g BIGINT, PRIMARY KEY (id))"

// TestPredicatedAggregatePlans pins the plans: the aggregate under a predicate
// is accumulated and the predicate is applied above it, and a predicated
// aggregate argument is its own accumulator beside the bare column's.
func TestPredicatedAggregatePlans(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		sql      string
		contains []string
	}{
		{"SELECT COUNT(a), COUNT(a IS NULL) FROM t", []string{"COUNT(A)#0", "COUNT(A IS NULL)#1"}},
		{"SELECT COUNT(a IS NULL), COUNT(a) FROM t", []string{"COUNT(A IS NULL)#0", "COUNT(A)#1"}},
		{"SELECT g, COUNT(a) FROM t GROUP BY g HAVING COUNT(a IS NULL) > 2", []string{"COUNT(A)#1", "PredicatesFilter("}},
		{"SELECT SUM(a) IS NULL FROM t", []string{"StreamingAgg(", "{_0: predicate}"}},
		{"SELECT COUNT(*) IN (0) FROM t", []string{"StreamingAgg(", "{_0: predicate}"}},
	} {
		plan, err := PlanQueryForTest(c.sql, predAggSchema, nil)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		for _, want := range c.contains {
			if !strings.Contains(plan, want) {
				t.Errorf("%s: plan lacks %q:\n  %s", c.sql, want, plan)
			}
		}
	}
	// A boolean has no numeric aggregate, as a string has none: Java refuses at plan time.
	for _, sql := range []string{"SELECT SUM(a IS NULL) FROM t", "SELECT MAX(a IN (1)) FROM t"} {
		_, err := PlanQueryForTest(sql, predAggSchema, nil)
		var ae *api.Error
		if !errors.As(err, &ae) || !strings.Contains(ae.Message, "unable to encapsulate aggregate operation due to type mismatch") {
			t.Errorf("%s: err = %v, want the type-mismatch refusal", sql, err)
		}
	}
}

// TestPredicatedPositionPlans pins that a predicated integer in ORDER BY and GROUP BY is
// an expression over a constant, not the position it begins with.
func TestPredicatedPositionPlans(t *testing.T) {
	t.Parallel()
	positional, err := PlanQueryForTest("SELECT a, b FROM t ORDER BY 1, b", predAggSchema, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(positional, "InMemorySort([_current.A#0 ASC, _current.B#1 ASC]") {
		t.Fatalf("the positional control no longer sorts by A then B (the test would prove nothing): %s", positional)
	}
	for _, sql := range []string{
		"SELECT a, b FROM t ORDER BY 1 IS NULL, b",
		"SELECT a FROM t ORDER BY 2 IN (1)", // position 2 would be out of range (22023)
		"SELECT g, COUNT(*) FROM t GROUP BY g ORDER BY 3 IN (1), 2",
	} {
		plan, err := PlanQueryForTest(sql, predAggSchema, nil)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		if !strings.Contains(plan, "predicate") || strings.Contains(plan, "InMemorySort([_current.A#0") {
			t.Errorf("%s: the predicated integer is not a computed sort key:\n  %s", sql, plan)
		}
	}
	// The key is a constant, so GROUP BY 1 IS NULL leaves G ungrouped.
	_, err = PlanQueryForTest("SELECT g, COUNT(*) FROM t GROUP BY 1 IS NULL", predAggSchema, nil)
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.ErrCodeGroupingError {
		t.Errorf("GROUP BY 1 IS NULL: err = %v, want a grouping error", err)
	}
	if _, err := PlanQueryForTest("SELECT COUNT(*) FROM t GROUP BY 1 IS NULL", predAggSchema, nil); err != nil {
		t.Errorf("SELECT COUNT(*) GROUP BY 1 IS NULL: %v", err)
	}
}
