package planner

import (
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// A GROUP BY key with an expression is walked over the node of the AST its legacy
// context spans: the item's own expression, or the SELECT item's for a key that
// names a position or an alias, which is why the keys are paired and not read off
// the GROUP BY. A key that is a plain column has none.
func TestGroupKeysAreTheNodesTheBlockPairedWithThem(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f + g AS x, f * 2, g, COUNT(*) FROM w GROUP BY x, 2, g, h + 1, 1")
	if len(sq.groupBy) != 5 {
		t.Fatalf("%d keys, want 5", len(sq.groupBy))
	}
	walker, keys, err := sq.groupKeys(len(sq.groupBy))
	if err != nil {
		t.Fatal(err)
	}
	if sq.block.bound == nil || walker.state != sq.block.bound.state {
		t.Fatal("the walker is not the statement's the block was located in")
	}
	q := sq.block.bound.block.Query
	item := func(i int) ast.Expr { return q.Items()[i].(*ast.SelectExpr).Expr() }
	for i, want := range []ast.Expr{
		item(0),                                // the alias x names the first item
		item(1),                                // position 2
		nil,                                    // a plain column
		sq.block.bound.block.GroupBy[3].Expr(), // the item's own expression
		item(0),                                // position 1
	} {
		if keys[i].Expr != want {
			t.Errorf("key %d is %v, want %v", i, keys[i].Expr, want)
		}
		if (keys[i].Site == nil) != (want == nil) || want != nil && keys[i].Site != sq.groupBy[i].expr {
			t.Errorf("key %d: the site is %v, want its legacy context", i, keys[i].Site)
		}
	}
	// More keys than the block has leave the rest with none.
	if _, keys, err := sq.groupKeys(7); err != nil || len(keys) != 7 || keys[5].Expr != nil || keys[6].Expr != nil {
		t.Errorf("seven keys: %v %v", keys, err)
	}
}

// A block whose keys are all plain columns is not located: the planner resolves
// them by name, and a block that needs no AST for its keys never asks for one.
func TestGroupKeysOfPlainColumnsLocateNothing(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f, g, COUNT(*) FROM w GROUP BY f, g")
	_, keys, err := sq.groupKeys(3)
	if err != nil || len(keys) != 3 {
		t.Fatalf("%v %v", keys, err)
	}
	for i, k := range keys {
		if k.Expr != nil || k.Site != nil {
			t.Errorf("key %d has an expression", i)
		}
	}
	if sq.block.bound != nil {
		t.Error("a block with no expression key was located")
	}
}

// A key the planner cannot pair with the AST fails the plan: it is never resolved
// by a guess.
func TestGroupKeyThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT COUNT(*) FROM w GROUP BY f + g, f * 2"
	t.Run("swapped keys", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.groupBy[0], sq.groupBy[1] = sq.groupBy[1], sq.groupBy[0]
		exprshadow.ExpectUnlocated(sq.groupBy[0].expr)
		_, _, err := sq.groupKeys(2)
		requireNoAST(t, "groupKeys", err)
	})
	t.Run("a key too many", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.groupBy = append(sq.groupBy, sq.groupBy[0])
		exprshadow.ExpectUnlocated(sq.block.ctx)
		_, _, err := sq.groupKeys(3)
		requireNoAST(t, "groupKeys", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.groupBy[0].expr)
		_, _, err := sq.groupKeys(2)
		requireNoAST(t, "groupKeys", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := extractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.groupKeys(2)
		requireNoAST(t, "groupKeys", err)
	})
}
