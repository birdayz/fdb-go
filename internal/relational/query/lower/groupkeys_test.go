package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// keysOf is the GROUP BY keys of sql as the planner hands them over: a site per
// key, and the expression the binder read off the block, none for a plain column.
func keysOf(t *testing.T, sql string) []Key {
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
	var keys []Key
	for i, item := range binder.Bind(q).GroupBy {
		k := Key{Site: i}
		if _, plain := item.Expr().(*ast.ColumnRefExpr); !plain {
			k.Expr = item.Expr()
		}
		keys = append(keys, k)
	}
	return keys
}

// recordedProjection is a Projection walk the recorder was asked for.
type recordedProjection struct {
	resolver *expr.Resolver
	site     any
	expr     ast.Expr
}

// Each key is resolved in order, with the walk of its expression, or none when it
// has no expression; the values come back where the keys were.
func TestGroupKeysHandsEachKeyItsWalk(t *testing.T) {
	t.Parallel()
	keys := keysOf(t, "SELECT 1 FROM a GROUP BY x, y + 1, z, (w)")
	if len(keys) != 4 || keys[0].Expr != nil || keys[1].Expr == nil || keys[2].Expr != nil || keys[3].Expr == nil {
		t.Fatalf("the keys are %+v, want a column, an expression, a column, an expression", keys)
	}
	r := new(expr.Resolver)
	w := &recorder{}
	var order []int
	got, err := GroupKeys(w, r, keys, func(i int, walk KeyWalk) (values.Value, error) {
		order = append(order, i)
		if (walk == nil) != (keys[i].Expr == nil) {
			t.Errorf("key %d: walk is nil: %v, but its expression is nil: %v", i, walk == nil, keys[i].Expr == nil)
		}
		if walk == nil {
			return nil, nil
		}
		return walk()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 4 || order[0] != 0 || order[1] != 1 || order[2] != 2 || order[3] != 3 {
		t.Errorf("resolved the keys in the order %v", order)
	}
	if len(got) != 4 || got[0] != nil || got[2] != nil || got[1] != w.value || got[3] != w.value {
		t.Errorf("the values are %v, want a walk's value at the expressions' places only", got)
	}
	if len(w.projections) != 2 {
		t.Fatalf("%d projections walked, want 2", len(w.projections))
	}
	for n, i := range []int{1, 3} {
		p := w.projections[n]
		if p.resolver != r || p.site != keys[i].Site || p.expr != keys[i].Expr {
			t.Errorf("key %d: walked %v at site %v with resolver %p, want its own node at site %v with %p", i, p.expr, p.site, p.resolver, keys[i].Site, r)
		}
	}
}

// A key's walk is the planner's to take: a key it never walks is not, one it walks
// twice is, and a key's resolution that is not its walk's is the one returned.
func TestGroupKeysWalkIsTheResolversToTake(t *testing.T) {
	t.Parallel()
	keys := keysOf(t, "SELECT 1 FROM a GROUP BY y + 1, z + 2")
	w := &recorder{}
	own := values.LiteralValue(int64(7))
	got, err := GroupKeys(w, nil, keys, func(i int, walk KeyWalk) (values.Value, error) {
		if i == 0 {
			_, _ = walk()
			return walk()
		}
		return own, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.projections) != 2 || w.projections[0].expr != keys[0].Expr || w.projections[1].expr != keys[0].Expr {
		t.Errorf("walked %d times, want the first key's expression twice and the second's not at all", len(w.projections))
	}
	if got[0] != w.value || got[1] != own {
		t.Errorf("the values are %v, want the first walk's and the resolver's own", got)
	}
}

// The first error ends the resolution: the keys after it are not handed over, and
// the values so far are not returned.
func TestGroupKeysStopsAtTheFirstError(t *testing.T) {
	t.Parallel()
	keys := keysOf(t, "SELECT 1 FROM a GROUP BY y + 1, z + 2, w + 3")
	for _, tc := range []struct {
		name    string
		walkErr error
		ownErr  error
		want    error
		resolve int
	}{
		{"the walk fails", errors.New("the walk failed"), nil, nil, 2},
		{"the resolver fails", nil, errors.New("the resolver failed"), nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &recorder{}
			if tc.walkErr != nil {
				w.projectionErrAt, w.projectionErr = 2, tc.walkErr
			}
			resolved := 0
			got, err := GroupKeys(w, nil, keys, func(i int, walk KeyWalk) (values.Value, error) {
				resolved++
				if tc.ownErr != nil && i == 1 {
					return nil, tc.ownErr
				}
				return walk()
			})
			want := tc.walkErr
			if want == nil {
				want = tc.ownErr
			}
			if !errors.Is(err, want) || got != nil {
				t.Errorf("returned %v and %v, want no values and %v", got, err, want)
			}
			if resolved != tc.resolve {
				t.Errorf("%d keys resolved, want %d", resolved, tc.resolve)
			}
		})
	}
}

// No keys resolve to no values, and never reach the walker.
func TestGroupKeysWithNoKeys(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	got, err := GroupKeys(w, nil, nil, func(int, KeyWalk) (values.Value, error) {
		t.Error("a key was resolved")
		return nil, nil
	})
	if err != nil || len(got) != 0 || len(w.projections) != 0 {
		t.Errorf("returned %v and %v after %d walks", got, err, len(w.projections))
	}
}
