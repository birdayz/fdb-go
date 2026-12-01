package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// orderKeys is the ORDER BY keys of sql as the planner hands them over: a site per
// item and the expression of the item.
func orderKeys(t *testing.T, sql string) []Key {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	q := stmt.(*ast.SelectStmt).Query().(*ast.SelectQuery)
	var keys []Key
	for i, it := range binder.Bind(q).Query.OrderBy() {
		keys = append(keys, Key{Site: i, Expr: it.Expr()})
	}
	return keys
}

// Each key is handed over in order, one with no expression (the planner holds none
// for it) beside the others, and a key is walked as an expression and as nothing
// else: the walker is asked for the key's own node, at its own site, by one entry.
func TestOrderByHandsEachKeyOverAndWalksItAsAnExpression(t *testing.T) {
	t.Parallel()
	keys := orderKeys(t, "SELECT a FROM t ORDER BY a + 1, 2, b DESC NULLS LAST")
	if len(keys) != 3 || keys[0].Expr == nil || keys[1].Expr == nil || keys[2].Expr == nil {
		t.Fatalf("the keys are %+v, want three expressions", keys)
	}
	keys[1].Expr = nil
	r := new(expr.Resolver)
	w := &recorder{}
	var order []int
	err := OrderBy(w, r, keys, func(i int, it Item) error {
		order = append(order, i)
		if it.Present() != (keys[i].Expr != nil) {
			t.Errorf("key %d: present is %v, its expression is nil: %v", i, it.Present(), keys[i].Expr == nil)
		}
		if !it.Present() {
			return nil
		}
		_, err := it.AsExpression()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 3 || order[0] != 0 || order[1] != 1 || order[2] != 2 {
		t.Errorf("handed over the keys in the order %v", order)
	}
	if len(w.expressions) != 2 || len(w.projections)+len(w.wheres)+len(w.walked) != 0 {
		t.Fatalf("%d expression walks and %d others, want 2 and none", len(w.expressions), len(w.projections)+len(w.wheres)+len(w.walked))
	}
	for n, i := range []int{0, 2} {
		got := w.expressions[n]
		if got.resolver != r || got.site != keys[i].Site || got.expr != keys[i].Expr {
			t.Errorf("key %d: walked %v at site %v, want its own node at site %v", i, got.expr, got.site, keys[i].Site)
		}
	}
}

// A key with no expression is never walked: asking for the walk is the planner's own
// defect, and is told so.
func TestOrderByKeyWithNoExpressionIsNeverWalked(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	err := OrderBy(w, nil, []Key{{Site: "position"}}, func(_ int, it Item) error {
		_, err := it.AsExpression()
		return err
	})
	var absent *AbsentItemError
	if !errors.As(err, &absent) || len(w.expressions) != 0 {
		t.Errorf("returned %v after %d walks, want an AbsentItemError and none", err, len(w.expressions))
	}
}

// The first error ends the loop: the keys after it are not handed over. A walk's own
// error is the site's to read, and comes back as it is.
func TestOrderByStopsAtTheFirstError(t *testing.T) {
	t.Parallel()
	keys := orderKeys(t, "SELECT a FROM t ORDER BY a, b, c")
	boom := errors.New("the walk failed")
	w := &recorder{expressionErrAt: 2, expressionErr: boom}
	handed := 0
	err := OrderBy(w, nil, keys, func(_ int, it Item) error {
		handed++
		_, err := it.AsExpression()
		return err
	})
	if !errors.Is(err, boom) || handed != 2 {
		t.Errorf("returned %v after handing over %d keys, want %v after 2", err, handed, boom)
	}
}

// No keys are handed over and never reach the walker.
func TestOrderByWithNoKeys(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	if err := OrderBy(w, nil, nil, func(int, Item) error {
		t.Error("a key was handed over")
		return nil
	}); err != nil || len(w.expressions) != 0 {
		t.Errorf("returned %v after %d walks", err, len(w.expressions))
	}
}
