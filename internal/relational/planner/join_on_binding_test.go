package planner

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// A join's ON is walked over the node the binder read off the block when the
// clause is paired with its context, and over its own fragment when the planner
// wrote it (a USING join's).
func TestJoinOnIsTheNodeTheBlockPairedWithIt(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT 1 FROM a JOIN b ON a.i = b.i JOIN c USING (i) LEFT JOIN d ON d.i = a.i, e")
	if len(sq.joins) != 4 {
		t.Fatalf("%d joins, want 4", len(sq.joins))
	}
	if err := sq.pairClauses(); err != nil {
		t.Fatal(err)
	}
	bound := sq.bound
	if bound == nil || len(bound.block.Joins) != 4 {
		t.Fatalf("the block is not bound: %+v", bound)
	}
	for i, using := range []bool{false, true, false, false} {
		w, site, on, err := sq.joinOn(i)
		if sq.joins[i].onExpr == nil {
			continue // a comma item has no condition: joinOn is asked for the joins that have one
		}
		if err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
		if site != sq.joins[i].onExpr {
			t.Errorf("join %d: the site is not its ON context", i)
		}
		walker, ok := w.(astWalker)
		if !ok {
			t.Fatalf("join %d: the walker is a %T", i, w)
		}
		if using {
			if bound.block.Joins[i].On != nil || len(bound.block.Joins[i].Using) == 0 {
				t.Errorf("join %d: the block holds a condition for a USING join", i)
			}
			if st := astStateOf(sq.joins[i].onExpr); walker.state != st || on != st.exprOf(sq.joins[i].onExpr) {
				t.Errorf("join %d: a USING join's ON is not its own fragment's", i)
			}
			continue
		}
		if walker.state != bound.state || on != bound.block.Joins[i].On || on == nil {
			t.Errorf("join %d: the ON is not the node the block paired with its context", i)
		}
	}
	// Asking again does not pair again: the block stays the one it was.
	if err := sq.pairClauses(); err != nil || sq.bound != bound {
		t.Errorf("a bound block was paired again: %v", err)
	}
}

// An ON the planner cannot pair with the AST fails the plan: it is never dropped,
// which would be a cross product, and the fault check of the ONs reports it too.
func TestJoinOnThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT 1 FROM a JOIN b ON a.i = b.i JOIN c ON c.i = a.i"
	t.Run("swapped conditions", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.joins[0].onExpr, sq.joins[1].onExpr = sq.joins[1].onExpr, sq.joins[0].onExpr
		exprshadow.ExpectUnlocated(sq.joins[0].onExpr)
		exprshadow.ExpectUnlocated(sq.joins[1].onExpr)
		_, _, _, err := sq.joinOn(0)
		requireNoAST(t, "joinOn", err)
		requireNoAST(t, "the fault check", onClauseFault(nil, sq, 0, errNoAST("a build failure")))
		if sq.bound != nil {
			t.Error("a block that failed to pair is bound")
		}
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.joins[0].onExpr)
		_, _, _, err := sq.joinOn(0)
		requireNoAST(t, "joinOn", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, _, err = sq.joinOn(1)
		requireNoAST(t, "joinOn", err)
	})
}
