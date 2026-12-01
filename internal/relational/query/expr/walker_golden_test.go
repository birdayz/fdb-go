package expr_test

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

var updateWalkerGolden = flag.Bool("update", false, "rewrite testdata/walker_snippets.golden and testdata/walker_guards.golden from the AST walker and the AST guards (run via `bazelisk run //internal/relational/query/expr:expr_test -- -update`, then review the diff: every changed line is a change of what the walker answers)")

const (
	walkerSnippetsGolden = "testdata/walker_snippets.golden"
	walkerGuardsGolden   = "testdata/walker_guards.golden"
)

// checkGolden compares got with the golden file at path, or rewrites it under -update.
func checkGolden(t *testing.T, path, got string) {
	t.Helper()
	if *updateWalkerGolden {
		dst := path
		if ws := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); ws != "" {
			dst = filepath.Join(ws, "internal/relational/query/expr", path)
		}
		if err := os.WriteFile(dst, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewrote %s (%d bytes)", dst, len(got))
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no golden file (%v): run the test with -update", err)
	}
	if string(want) == got {
		return
	}
	wl, gl := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	n := 0
	for i := 0; i < max(len(wl), len(gl)) && n < 10; i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			n++
			t.Errorf("%s line %d differs:\n  golden: %s\n  walker: %s", path, i+1, w, g)
		}
	}
	t.Errorf("%s: %d lines in the golden, %d walked (run with -update to rewrite, and review the diff)", path, len(wl), len(gl))
}

// goldenAllFail and goldenAllWalk are the sets whose snippets all fail, or all
// walk, by design.
var (
	goldenAllFail = map[string]bool{
		// A call of a function that does not exist never walks.
		"pr5b/user-function": true,
		// With no subquery planner every subquery declines as a shape.
		"pr6/subquery-where-no-planner": true, "pr6/subquery-item-no-planner": true, "pr6/no-planner-declines": true,
		// A macro body cannot hold an EXISTS, and a malformed bytes literal never walks.
		"pr7/exists": true, "bytes-literal/with-tokens": true, "bytes-literal/no-tokens": true,
	}
	goldenAllWalk = map[string]bool{}
)

// goldenASTWalker is the AST walker as a goldenWalker.
func goldenASTWalker() goldenWalker {
	return goldenWalker{
		snippet: func(t *testing.T, set goldenSet, fail map[int]error, r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) goldenWalk {
			f := &fakeSubqueries{fail: fail}
			if set.planner {
				r.SetASTSubqueryPlanner(astPlanner{f})
			}
			o := walkAST(r, kind, e, isWhereExpr(ctx))
			return goldenWalk{pred: o.p, val: o.v, err: o.err, calls: f.calls}
		},
		bound: func(t *testing.T, c goldenBinding, r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) goldenWalk {
			table := expr.NewBindings(nil, nil, nil)
			offsets := siteOffsets(e)
			sites := c.sites(len(offsets))
			for i, off := range offsets {
				site := sites[i]
				if site.pooled {
					ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), fmt.Sprint(i), site.value.Type())
					table.Bind(expr.Binding{Offset: off, Value: ref, Literal: site.value, Position: i})
				} else {
					table.Bind(expr.Binding{Offset: off, Value: site.value})
				}
			}
			r.SetBindings(table)
			o := walkAST(r, kind, e, isWhereExpr(ctx))
			return goldenWalk{pred: o.p, val: o.v, err: o.err, pinned: append([]int{}, table.Pinned()...)}
		},
	}
}

// goldenASTGuards are the structural guards over the AST.
func goldenASTGuards() goldenGuards {
	return goldenGuards{
		exists:         func(_ antlrgen.IExpressionContext, e ast.Expr) bool { return expr.ContainsExistsAtomAST(e) },
		subquery:       func(_ antlrgen.IExpressionContext, e ast.Expr) bool { return expr.ContainsSubqueryAtomAST(e) },
		scalarPosition: func(_ antlrgen.IExpressionContext, e ast.Expr) bool { return expr.WhereExistsInScalarPositionAST(e) },
		anyWhere:       func(_ antlrgen.IRootContext, stmt ast.Node) bool { return expr.AnyWhereExistsInScalarPositionAST(stmt) },
		windowed:       func(_ antlrgen.IRootContext, stmt ast.Node) error { return expr.RejectWindowedAggregateAST(stmt) },
		orderBy:        func(_ antlrgen.IRootContext, stmt ast.Node) error { return expr.RejectArrayAggOrderByAST(stmt) },
		arrayAgg: func(_ *antlrgen.AggregateWindowedFunctionContext, call *ast.FuncCallExpr) (bool, int, error) {
			return expr.ArrayAggOptionsAST(call)
		},
	}
}

// The AST walker answers every snippet of the corpus as the ANTLR walker did when
// both existed: the golden file is the ANTLR walker's rendering of them, proven
// byte for byte against the AST walker's, and this pins it. The floors keep the
// corpus from being walked vacuously: every set must reach the walker and both
// ways of answering it.
func TestASTWalkerAnswersTheSnippetsAsTheGoldenFileSays(t *testing.T) {
	got, tally := renderSnippets(t, goldenASTWalker())
	checkGolden(t, walkerSnippetsGolden, got)
	t.Logf("%d snippets, %d walks", tally.snippets, strings.Count(got, "\n"))
	var ok, failed int
	for _, set := range goldenSets() {
		t.Logf("set %-44s %5d walks, %5d ok, %5d failed", set.name, tally.walks[set.name], tally.ok[set.name], tally.failed[set.name])
		ok += tally.ok[set.name]
		failed += tally.failed[set.name]
		if tally.walks[set.name] == 0 {
			t.Errorf("set %s was not walked", set.name)
		}
		// A snippet that fails alike for an unrelated reason proves nothing: each set
		// walks and fails, except the ones that cannot (a call of a function that does
		// not exist never walks; every shape of the planner failures walks or declines).
		if (tally.ok[set.name] == 0 && !goldenAllFail[set.name]) || (tally.failed[set.name] == 0 && !goldenAllWalk[set.name]) {
			t.Errorf("set %s: %d walks ok, %d failed", set.name, tally.ok[set.name], tally.failed[set.name])
		}
	}
	if tally.snippets < 2200 || ok < 2600 || failed < 3500 || tally.walks["bindings"] != 30+4+10 {
		t.Errorf("the corpus is too small to mean anything: %d snippets, %d ok, %d failed, %d binding walks", tally.snippets, ok, failed, tally.walks["bindings"])
	}
}

// The AST guards answer every guard statement as the golden file says.
func TestASTGuardsAnswerTheGuardStatementsAsTheGoldenFileSays(t *testing.T) {
	got, tally := renderGuards(t, goldenASTGuards())
	checkGolden(t, walkerGuardsGolden, got)
	t.Logf("%+v", tally)
	// Every arm of every guard answered both ways, so that the answers are not
	// the answers of a constant.
	if n := len(goldenGuardStatements()); n < 570 {
		t.Errorf("%d guard statements generated", n)
	}
	if tally.unpaired != 0 || tally.statements < 540 || tally.exprs < 3000 ||
		tally.exists[0] < 2200 || tally.exists[1] < 800 || tally.subquery[0] < 2700 || tally.subquery[1] < 300 ||
		tally.scalarPosition[0] < 2800 || tally.scalarPosition[1] < 180 || tally.anyWhere[0] < 470 || tally.anyWhere[1] < 65 ||
		tally.windowedErrors < 30 || tally.orderByErrors < 10 || tally.optionErrors != 4 || tally.optionLimits != 5 {
		t.Errorf("the statements reach the guards too rarely: %+v", tally)
	}
}
