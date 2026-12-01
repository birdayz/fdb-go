package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// onOf is the ON condition of the first join of sql, bound as the planner reads it.
func onOf(t *testing.T, sql string) ast.Expr {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	sel, ok := stmt.(*ast.SelectStmt)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT", sql, stmt)
	}
	q, ok := sel.Query().(*ast.SelectQuery)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT block", sql, sel.Query())
	}
	b := binder.Bind(q)
	if len(b.Joins) == 0 || b.Joins[0].On == nil {
		t.Fatalf("%q has no ON condition", sql)
	}
	return b.Joins[0].On
}

// recorder is a Walker that records what it was asked to walk.
type recorder struct {
	resolver *expr.Resolver
	site     any
	walked   []ast.Expr
	err      error

	// Projection walks: every one is recorded and returns value, the one at
	// index projectionErrAt (1-based, 0 for none) returns projectionErr instead.
	projections     []recordedProjection
	value           values.Value
	projectionErrAt int
	projectionErr   error

	// Where walks: recorded, and they return err.
	wheres []recordedProjection

	// Expression walks: recorded the same way, the one at expressionErrAt
	// returns expressionErr instead.
	expressions     []recordedProjection
	expressionErrAt int
	expressionErr   error
}

func (w *recorder) Expression(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	if w.value == nil {
		w.value = values.LiteralValue(int64(len(w.projections) + 1))
	}
	w.expressions = append(w.expressions, recordedProjection{r, site, e})
	if len(w.expressions) == w.expressionErrAt {
		return nil, w.expressionErr
	}
	return w.value, nil
}

func (w *recorder) Projection(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	if w.value == nil {
		w.value = values.LiteralValue(int64(len(w.projections) + 1))
	}
	w.projections = append(w.projections, recordedProjection{r, site, e})
	if len(w.projections) == w.projectionErrAt {
		return nil, w.projectionErr
	}
	return w.value, nil
}

func (w *recorder) Predicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	w.resolver, w.site = r, site
	w.walked = append(w.walked, e)
	return nil, w.err
}

func (w *recorder) WherePredicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	w.wheres = append(w.wheres, recordedProjection{r, site, e})
	return nil, w.err
}

// A condition takes the path of its shape: an EXISTS at its own level wins over a
// subquery beside it, a scalar subquery and an IN over a query are the subquery
// path, and an IN over a list, or an EXISTS in a subquery of its own, are plain.
func TestJoinOnTakesThePathOfItsShape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, on, want string }{
		{"a comparison", "a.x = b.x", "plain"},
		{"an IN over a list", "a.x IN (1, 2)", "plain"},
		{"an EXISTS", "EXISTS (SELECT 1 FROM c WHERE c.x = a.x)", "exists"},
		{"a conjunct with an EXISTS", "a.x = b.x AND EXISTS (SELECT 1 FROM c)", "exists"},
		{"a NOT EXISTS", "NOT EXISTS (SELECT 1 FROM c)", "exists"},
		{"a scalar subquery", "a.x = (SELECT MAX(x) FROM c)", "subquery"},
		{"an IN over a query", "a.x IN (SELECT x FROM c)", "subquery"},
		{"an EXISTS and a scalar subquery", "EXISTS (SELECT 1 FROM c) AND a.x = (SELECT MAX(x) FROM c)", "exists"},
		{"an EXISTS inside a scalar subquery only", "a.x = (SELECT MAX(x) FROM c WHERE EXISTS (SELECT 1 FROM d))", "subquery"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			on := onOf(t, "SELECT 1 FROM a JOIN b ON "+tc.on)
			var taken []string
			path := func(name string) func(Walk) (predicates.QueryPredicate, error) {
				return func(walk Walk) (predicates.QueryPredicate, error) {
					taken = append(taken, name)
					return nil, nil
				}
			}
			w := &recorder{}
			if _, err := JoinOn(w, nil, "site", on, OnPaths{Plain: path("plain"), Exists: path("exists"), Subquery: path("subquery")}); err != nil {
				t.Fatal(err)
			}
			if len(taken) != 1 || taken[0] != tc.want {
				t.Errorf("took %v, want only %s", taken, tc.want)
			}
			if len(w.walked) != 0 {
				t.Error("a path that did not call its walk had the condition walked")
			}
		})
	}
}

// The walk a path is handed walks the condition with the resolver and site it was
// given, and its outcome is the path's to shape.
func TestJoinOnHandsTheWalkToThePath(t *testing.T) {
	t.Parallel()
	on := onOf(t, "SELECT 1 FROM a JOIN b ON a.x = b.x")
	r := new(expr.Resolver)
	walkFailed := errors.New("the walk failed")
	pathFailed := errors.New("the path's own error")

	w := &recorder{err: walkFailed}
	_, err := JoinOn(w, r, "the site", on, OnPaths{Plain: func(walk Walk) (predicates.QueryPredicate, error) {
		if _, err := walk(); !errors.Is(err, walkFailed) {
			t.Errorf("the walk returned %v, want the walker's error", err)
		}
		return nil, pathFailed
	}})
	if !errors.Is(err, pathFailed) {
		t.Errorf("JoinOn returned %v, want what the path returned", err)
	}
	if len(w.walked) != 1 || w.walked[0] != on || w.resolver != r || w.site != "the site" {
		t.Errorf("walked %v with resolver %p and site %v, want %v once with %p and \"the site\"", w.walked, w.resolver, w.site, on, r)
	}

	// A path may walk twice or not at all: the walk is a function, not a result.
	w = &recorder{}
	if _, err := JoinOn(w, r, nil, on, OnPaths{Plain: func(walk Walk) (predicates.QueryPredicate, error) {
		_, _ = walk()
		return walk()
	}}); err != nil {
		t.Fatal(err)
	}
	if len(w.walked) != 2 {
		t.Errorf("walked %d times, want 2", len(w.walked))
	}
}
