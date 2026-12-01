package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/expr"
)

// columnsOf is the aggregate columns of sql as the planner hands them over: a
// site per expression, and the nodes the binder read off the block's calls; none
// for a call whose argument is a column or a star.
func columnsOf(t *testing.T, sql string) []Column {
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
	var cols []Column
	site := 0
	next := func() int { site++; return site }
	for _, item := range q.Items() {
		f, ok := item.(*ast.SelectExpr).Expr().(*ast.FuncCallExpr)
		if !ok {
			t.Fatalf("%q has a select item that is no call", sql)
		}
		var c Column
		if args := f.Args(); len(args) > 0 {
			if _, plain := args[0].Value().(*ast.ColumnRefExpr); !plain {
				c.Operand = Key{Site: next(), Expr: args[0].Value()}
			}
		}
		for _, ob := range f.OrderBy() {
			c.OrderBy = append(c.OrderBy, Key{Site: next(), Expr: ob.Expr()})
		}
		cols = append(cols, c)
	}
	return cols
}

// Each column is resolved in order, with the walk of its argument and of its
// ORDER BY items, none for a column that has no expression.
func TestAggregateOperandsHandsEachColumnItsWalks(t *testing.T) {
	t.Parallel()
	cols := columnsOf(t, "SELECT SUM(x + 1), COUNT(*), MAX(y), ARRAY_AGG(z ORDER BY a, b + 1), MIN(w * 2) FROM t")
	if len(cols) != 5 || cols[0].Operand.Expr == nil || cols[1].Operand.Expr != nil || cols[2].Operand.Expr != nil ||
		cols[3].Operand.Expr != nil || len(cols[3].OrderBy) != 2 || cols[4].Operand.Expr == nil {
		t.Fatalf("the columns are %+v", cols)
	}
	r := new(expr.Resolver)
	w := &recorder{}
	var order []int
	err := AggregateOperands(w, r, cols, func(i int, operand OperandWalk, orderBy []OperandWalk) error {
		order = append(order, i)
		if (operand == nil) != (cols[i].Operand.Expr == nil) || len(orderBy) != len(cols[i].OrderBy) {
			t.Errorf("column %d: operand walk is nil: %v, orderBy walks: %d", i, operand == nil, len(orderBy))
		}
		if operand != nil {
			if _, err := operand(); err != nil {
				return err
			}
		}
		for _, walk := range orderBy {
			if _, err := walk(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 5 || order[0] != 0 || order[4] != 4 {
		t.Errorf("resolved the columns in the order %v", order)
	}
	// SUM's argument, then ARRAY_AGG's two ORDER BY items, then MIN's argument.
	want := []ast.Expr{cols[0].Operand.Expr, cols[3].OrderBy[0].Expr, cols[3].OrderBy[1].Expr, cols[4].Operand.Expr}
	sites := []any{cols[0].Operand.Site, cols[3].OrderBy[0].Site, cols[3].OrderBy[1].Site, cols[4].Operand.Site}
	if len(w.expressions) != len(want) {
		t.Fatalf("%d expressions walked, want %d", len(w.expressions), len(want))
	}
	for i, e := range w.expressions {
		if e.resolver != r || e.expr != want[i] || e.site != sites[i] {
			t.Errorf("walk %d: %v at site %v with resolver %p, want its own node at site %v with %p", i, e.expr, e.site, e.resolver, sites[i], r)
		}
	}
	if len(w.projections) != 0 {
		t.Errorf("%d projections walked: an aggregate's argument is walked as an expression", len(w.projections))
	}
}

// A walk is the planner's to take: one it never takes is not taken, and the order
// of the walks within a column is its own.
func TestAggregateOperandsWalkIsTheResolversToTake(t *testing.T) {
	t.Parallel()
	cols := columnsOf(t, "SELECT ARRAY_AGG(z + 1 ORDER BY a + 1, b + 1) FROM t")
	w := &recorder{}
	err := AggregateOperands(w, nil, cols, func(_ int, operand OperandWalk, orderBy []OperandWalk) error {
		_, _ = orderBy[1]()
		_, _ = orderBy[0]()
		_, _ = orderBy[1]()
		return nil
	})
	if err != nil || len(w.expressions) != 3 {
		t.Fatalf("%d walks, %v", len(w.expressions), err)
	}
	if w.expressions[0].expr != cols[0].OrderBy[1].Expr || w.expressions[1].expr != cols[0].OrderBy[0].Expr || w.expressions[2].expr != cols[0].OrderBy[1].Expr {
		t.Error("the walks are not the ones taken, in the order taken: the argument is walked though it never was")
	}
}

// The first error ends the resolution: the columns after it are not handed over.
func TestAggregateOperandsStopAtTheFirstError(t *testing.T) {
	t.Parallel()
	cols := columnsOf(t, "SELECT SUM(a + 1), SUM(b + 1), SUM(c + 1) FROM t")
	walkFailed, eachFailed := errors.New("the walk failed"), errors.New("the resolver failed")
	for _, tc := range []struct {
		name    string
		walkErr error
		ownErr  error
		want    error
	}{
		{"the walk fails", walkFailed, nil, walkFailed},
		{"the resolver fails", nil, eachFailed, eachFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := &recorder{}
			if tc.walkErr != nil {
				w.expressionErrAt, w.expressionErr = 2, tc.walkErr
			}
			resolved := 0
			err := AggregateOperands(w, nil, cols, func(i int, operand OperandWalk, _ []OperandWalk) error {
				resolved++
				if tc.ownErr != nil && i == 1 {
					return tc.ownErr
				}
				_, err := operand()
				return err
			})
			if !errors.Is(err, tc.want) || resolved != 2 {
				t.Errorf("returned %v after %d columns, want %v after 2", err, resolved, tc.want)
			}
		})
	}
}

// No columns resolve to nothing, and never reach the walker.
func TestAggregateOperandsWithNoColumns(t *testing.T) {
	t.Parallel()
	w := &recorder{}
	err := AggregateOperands(w, nil, nil, func(int, OperandWalk, []OperandWalk) error {
		t.Error("a column was resolved")
		return nil
	})
	if err != nil || len(w.expressions) != 0 {
		t.Errorf("returned %v after %d walks", err, len(w.expressions))
	}
	var _ values.Value // the walker returns values
}
