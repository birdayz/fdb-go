package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// blockOf is the block of sql as the binder reads it.
func blockOf(t *testing.T, sql string) *binder.Block {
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
	return binder.Bind(q)
}

// whereOf is the WHERE of sql as the planner hands it over: a site, and the node
// the binder read off the block.
func whereOf(t *testing.T, sql string) Key {
	t.Helper()
	b := blockOf(t, sql)
	if b.Where == nil {
		t.Fatalf("%q has no WHERE", sql)
	}
	return Key{Site: "where", Expr: b.Where}
}

// A WHERE is walked with the entry of a WHERE, which refuses a windowed value, with
// the resolver and the site it was handed, and with no other entry.
func TestWhereWalksTheWhereEntry(t *testing.T) {
	t.Parallel()
	key := whereOf(t, "SELECT 1 FROM a WHERE a.x > 1")
	r := new(expr.Resolver)
	w := &recorder{}
	if _, err := Where(w, r, key); err != nil {
		t.Fatal(err)
	}
	if len(w.wheres) != 1 || w.wheres[0].expr != key.Expr || w.wheres[0].site != "where" || w.wheres[0].resolver != r {
		t.Errorf("WHERE walks %+v, want one of its own node at its own site with its resolver", w.wheres)
	}
	if len(w.walked) != 0 || len(w.projections) != 0 || len(w.expressions) != 0 {
		t.Errorf("walked as a predicate %d times, a projection %d, an expression %d: a WHERE has an entry of its own", len(w.walked), len(w.projections), len(w.expressions))
	}
}

// A QUALIFY that no aggregate precedes is walked as a predicate, never as a WHERE:
// it may hold the windowed value that its filter ranks by.
func TestQualifyWalksAPredicateNotAWhere(t *testing.T) {
	t.Parallel()
	b := blockOf(t, "SELECT 1 FROM a QUALIFY ROW_NUMBER() OVER (ORDER BY a.x) <= 2")
	if b.Qualify == nil {
		t.Fatal("no QUALIFY")
	}
	key := Key{Site: "qualify", Expr: b.Qualify}
	r := new(expr.Resolver)
	w := &recorder{}
	if _, err := Qualify(w, r, key); err != nil {
		t.Fatal(err)
	}
	if len(w.walked) != 1 || w.walked[0] != key.Expr || w.site != "qualify" || w.resolver != r {
		t.Errorf("QUALIFY walks %v at site %v, want its own node at its own site", w.walked, w.site)
	}
	if len(w.wheres) != 0 {
		t.Errorf("QUALIFY was walked %d times as a WHERE", len(w.wheres))
	}
}

// The walk of a WHERE is a function: one that is never called does not walk, and
// the error of the walk is the caller's.
func TestWhereWalkIsTheCallersToTake(t *testing.T) {
	t.Parallel()
	key := whereOf(t, "SELECT 1 FROM a WHERE a.x > 1")
	failed := errors.New("the walk failed")
	w := &recorder{err: failed}
	walk := WhereWalk(w, nil, key)
	if len(w.wheres) != 0 {
		t.Fatalf("%d walks before the walk was taken", len(w.wheres))
	}
	if _, err := walk(); !errors.Is(err, failed) {
		t.Errorf("the walk returned %v, want the walker's error", err)
	}
	_, _ = walk()
	if len(w.wheres) != 2 {
		t.Errorf("%d walks after taking it twice, want 2", len(w.wheres))
	}
}

// A WHERE takes the path of its shape: a scalar subquery and an IN over a query
// are the subquery path, and one beside an EXISTS makes the condition one. An
// EXISTS is plain, as is an IN over a list.
func TestWhereByTakesThePathOfItsShape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, where, want string }{
		{"a comparison", "a.x = 1", "plain"},
		{"an IN over a list", "a.x IN (1, 2)", "plain"},
		{"an EXISTS", "EXISTS (SELECT 1 FROM c WHERE c.x = a.x)", "plain"},
		{"a NOT EXISTS", "NOT EXISTS (SELECT 1 FROM c)", "plain"},
		{"a scalar subquery", "a.x = (SELECT MAX(x) FROM c)", "subquery"},
		{"an IN over a query", "a.x IN (SELECT x FROM c)", "subquery"},
		{"an EXISTS and a scalar subquery", "EXISTS (SELECT 1 FROM c) AND a.x = (SELECT MAX(x) FROM c)", "subquery"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := whereOf(t, "SELECT 1 FROM a WHERE "+tc.where)
			var taken []string
			path := func(name string) func(Walk) (predicates.QueryPredicate, error) {
				return func(walk Walk) (predicates.QueryPredicate, error) {
					taken = append(taken, name)
					return nil, nil
				}
			}
			w := &recorder{}
			if _, err := WhereBy(w, nil, key, WherePaths{Plain: path("plain"), Subquery: path("subquery")}); err != nil {
				t.Fatal(err)
			}
			if len(taken) != 1 || taken[0] != tc.want {
				t.Errorf("took %v, want only %s", taken, tc.want)
			}
			if len(w.wheres) != 0 {
				t.Error("a path that did not call its walk had the condition walked")
			}
		})
	}
}

// The walk a path is handed is the WHERE's, and its outcome is the path's to shape.
func TestWhereByHandsTheWhereWalkToThePath(t *testing.T) {
	t.Parallel()
	key := whereOf(t, "SELECT 1 FROM a WHERE a.x = 1")
	r := new(expr.Resolver)
	walkFailed, pathFailed := errors.New("the walk failed"), errors.New("the path's own error")
	w := &recorder{err: walkFailed}
	_, err := WhereBy(w, r, key, WherePaths{Plain: func(walk Walk) (predicates.QueryPredicate, error) {
		if _, err := walk(); !errors.Is(err, walkFailed) {
			t.Errorf("the walk returned %v, want the walker's error", err)
		}
		return nil, pathFailed
	}})
	if !errors.Is(err, pathFailed) {
		t.Errorf("WhereBy returned %v, want what the path returned", err)
	}
	if len(w.wheres) != 1 || w.wheres[0].expr != key.Expr || w.wheres[0].resolver != r || w.wheres[0].site != "where" {
		t.Errorf("walked %+v, want the WHERE once with its resolver and site", w.wheres)
	}
}
