package planner

import (
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The values of the select list are walked over the nodes the block's AST holds at
// the items, paired with the contexts the planner's list holds. Only the items are
// paired, so a fault in another clause is the build's to report, in its own order.
func TestProjectionItemsAreTheNodesTheBlockPairedWithThem(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f + 1 AS a, g, CASE WHEN f > 1 THEN 1 END, w.* FROM w WHERE f > 1")
	ctxs := sq.projectionExprs(len(sq.projItems))
	walker, keys, err := sq.itemKeys(ctxs)
	if err != nil {
		t.Fatal(err)
	}
	if sq.bound != nil {
		t.Error("the block was paired whole")
	}
	bb, err := sq.block.get()
	if err != nil {
		t.Fatal(err)
	}
	items := bb.block.Query.Items()
	computed := 0
	for i, ctx := range ctxs {
		if ctx == nil {
			if keys[i].Expr != nil || keys[i].Site != nil {
				t.Errorf("item %d has no expression, and a key %+v", i, keys[i])
			}
			continue
		}
		computed++
		var want ast.Expr
		for _, it := range items {
			if se, ok := it.(*ast.SelectExpr); ok && pairedExpr(bb.state, ctx) == se.Expr() {
				want = se.Expr()
			}
		}
		if want == nil || keys[i].Expr != want || keys[i].Site != ctx {
			t.Errorf("item %d: key %+v, want the block's node %v at its context", i, keys[i], want)
		}
		if w, ok := walker.(itemWalker); !ok || w[ctx].state != bb.state {
			t.Errorf("item %d: the walker is not the block's", i)
		}
	}
	if computed != 2 {
		t.Errorf("%d computed items, want 2", computed)
	}
}

// An expression the planner wrote itself and parsed on its own (a column a star over
// an enclosing source contributed to a grouped list) is located as the fragment it
// is: the walk is armed with the fragment's own tree, not the block's.
func TestProjectionItemOfAFragmentIsLocatedAsOne(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT w.f, COUNT(*) FROM w GROUP BY w.f")
	ac := &sq.aggCols[0]
	ac.aggFunc, ac.groupColValue, ac.groupColSegs, ac.visible = "", values.LiteralValue(int64(1)), []string{"H", "F"}, true
	if err := correlatedStarColumnsToExpressions(sq.aggCols, func([]string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	ctx := sq.aggCols[0].outExpr
	if ctx == nil {
		t.Fatal("the star column was not rewritten into an expression: the fragment was not made")
	}
	walker, keys, err := sq.itemKeys([]antlrgen.IExpressionContext{ctx})
	if err != nil {
		t.Fatal(err)
	}
	bb, err := sq.block.get()
	if err != nil {
		t.Fatal(err)
	}
	own := astStateOf(ctx)
	if own == nil || own == bb.state {
		t.Fatalf("the fragment's tree is %v, the block's is %v: it is not a tree of its own", own, bb.state)
	}
	if keys[0].Site != ctx || keys[0].Expr == nil || keys[0].Expr != own.exprOf(ctx) {
		t.Errorf("key %+v, want the fragment's own node at its context", keys[0])
	}
	if w, ok := walker.(itemWalker); !ok || w[ctx].state != own {
		t.Errorf("the walker of the fragment is not its own tree's")
	}
	if sq.bound != nil {
		t.Error("the block was paired whole")
	}
}

// An item that does not pair with the AST fails the plan: it is never walked by a
// guess, and an item with no expression is never asked for.
func TestProjectionItemThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f + 1 FROM w WHERE f > 1"
	t.Run("an expression that is no item's", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		ctx := sq.whereExpr.Expression()
		exprshadow.ExpectUnlocated(ctx)
		_, _, err := sq.itemKeys([]antlrgen.IExpressionContext{ctx})
		requireNoAST(t, "itemKeys", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		ctx := sq.projItems[0].expr
		sq.block = nil
		exprshadow.ExpectUnlocated(ctx)
		_, _, err := sq.itemKeys([]antlrgen.IExpressionContext{ctx})
		requireNoAST(t, "itemKeys", err)
		_, err = sq.projectionItem(nil, 0)
		requireNoAST(t, "projectionItem", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.itemKeys(sq.projectionExprs(len(sq.projItems)))
		requireNoAST(t, "itemKeys", err)
	})
	t.Run("a list with no expression is not located", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, "SELECT f, g FROM w")
		sq.block = nil
		_, keys, err := sq.itemKeys(sq.projectionExprs(len(sq.projItems)))
		if err != nil || len(keys) != 2 || keys[0].Expr != nil || keys[1].Expr != nil {
			t.Errorf("keys %+v, error %v, want two keys with no expression", keys, err)
		}
	})
}
