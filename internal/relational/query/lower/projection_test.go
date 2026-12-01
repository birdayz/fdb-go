package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// selectKeys is the select items of sql as the planner hands them over: a site per
// item, and the expression of an item that has one (a star has none).
func selectKeys(t *testing.T, sql string) []Key {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	q := stmt.(*ast.SelectStmt).Query().(*ast.SelectQuery)
	var keys []Key
	for i, it := range binder.Bind(q).Query.Items() {
		k := Key{Site: i}
		if se, ok := it.(*ast.SelectExpr); ok {
			k.Expr = se.Expr()
		}
		keys = append(keys, k)
	}
	return keys
}

// Each item is handed over in order, a star beside the others as an item with no
// expression, and an item is walked by the entry its site calls: the two entries
// are not interchangeable and one walk is one entry.
func TestProjectionHandsEachItemOverAndKeepsTheEntryOfItsSite(t *testing.T) {
	t.Parallel()
	keys := selectKeys(t, "SELECT a + 1, *, b, c + 2 FROM t")
	if len(keys) != 4 || keys[0].Expr == nil || keys[1].Expr != nil || keys[2].Expr == nil || keys[3].Expr == nil {
		t.Fatalf("the keys are %+v, want an expression, a star, an expression, an expression", keys)
	}
	r := new(expr.Resolver)
	w := &recorder{}
	var order []int
	err := Projection(w, r, keys, func(i int, it Item) error {
		order = append(order, i)
		if it.Present() != (keys[i].Expr != nil) {
			t.Errorf("item %d: present is %v, its expression is nil: %v", i, it.Present(), keys[i].Expr == nil)
		}
		switch i {
		case 0, 3:
			_, err := it.AsExpression()
			return err
		case 2:
			_, err := it.AsProjection()
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 4 || order[0] != 0 || order[1] != 1 || order[2] != 2 || order[3] != 3 {
		t.Errorf("handed over the items in the order %v", order)
	}
	if len(w.expressions) != 2 || len(w.projections) != 1 {
		t.Fatalf("%d expression walks and %d projection walks, want 2 and 1", len(w.expressions), len(w.projections))
	}
	for n, i := range []int{0, 3} {
		got := w.expressions[n]
		if got.resolver != r || got.site != keys[i].Site || got.expr != keys[i].Expr {
			t.Errorf("item %d: walked %v at site %v, want its own node at site %v", i, got.expr, got.site, keys[i].Site)
		}
	}
	if got := w.projections[0]; got.resolver != r || got.site != keys[2].Site || got.expr != keys[2].Expr {
		t.Errorf("item 2: walked %v at site %v, want its own node at site %v", got.expr, got.site, keys[2].Site)
	}
}

// An item with no expression is not walked: asking for the walk is the planner's
// own defect, and is told so, in either entry, and never reaches the walker.
func TestProjectionAbsentItemIsNeverWalked(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	it := ItemOf(w, nil, Key{Site: "star"})
	if it.Present() {
		t.Fatal("an item with no expression is present")
	}
	var absent *AbsentItemError
	if _, err := it.AsExpression(); !errors.As(err, &absent) {
		t.Errorf("AsExpression returned %v, want an AbsentItemError", err)
	}
	if _, err := it.AsProjection(); !errors.As(err, &absent) {
		t.Errorf("AsProjection returned %v, want an AbsentItemError", err)
	}
	if len(w.expressions)+len(w.projections) != 0 {
		t.Errorf("an item with no expression reached the walker")
	}
}

// The first error ends the loop: the items after it are not handed over. A walk's
// own error is the site's to read, and comes back as it is.
func TestProjectionStopsAtTheFirstError(t *testing.T) {
	t.Parallel()
	keys := selectKeys(t, "SELECT a + 1, b + 2, c + 3 FROM t")
	boom := errors.New("the walk failed")
	w := &recorder{expressionErrAt: 2, expressionErr: boom}
	handed := 0
	err := Projection(w, nil, keys, func(_ int, it Item) error {
		handed++
		_, err := it.AsExpression()
		return err
	})
	if !errors.Is(err, boom) || handed != 2 {
		t.Errorf("returned %v after handing over %d items, want %v after 2", err, handed, boom)
	}
}

// A site may walk an item twice, or not at all, or in the entry it likes: nothing
// else is decided for it.
func TestProjectionWalkIsTheSitesToTake(t *testing.T) {
	t.Parallel()
	keys := selectKeys(t, "SELECT a + 1, b + 2 FROM t")
	w := &recorder{}
	err := Projection(w, nil, keys, func(i int, it Item) error {
		if i == 0 {
			if _, err := it.AsProjection(); err != nil {
				return err
			}
			_, err := it.AsExpression()
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.projections) != 1 || len(w.expressions) != 1 || w.projections[0].expr != keys[0].Expr || w.expressions[0].expr != keys[0].Expr {
		t.Errorf("walked %d projections and %d expressions, want the first item's once in each entry", len(w.projections), len(w.expressions))
	}
}

// No items are handed over and never reach the walker.
func TestProjectionWithNoItems(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	if err := Projection(w, nil, nil, func(int, Item) error {
		t.Error("an item was handed over")
		return nil
	}); err != nil || len(w.projections)+len(w.expressions) != 0 {
		t.Errorf("returned %v after %d walks", err, len(w.projections)+len(w.expressions))
	}
}
