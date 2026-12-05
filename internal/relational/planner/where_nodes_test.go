package planner

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The WHERE and the QUALIFY of a block that no aggregate precedes are read off the
// AST at the clause, before the build binds the block, so each pairs that clause
// and no other: a fault in another clause is the build's to report, in its own order.
func TestWhereAndQualifyKeysAreTheNodesOfTheirClauses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql       string
		where, qualify  bool
		qualifyAsHaving bool
	}{
		{"WHERE", "SELECT id FROM w WHERE f > 1", true, false, false},
		{"QUALIFY", "SELECT id FROM w QUALIFY f > 1", false, true, false},
		{"WHERE and QUALIFY", "SELECT id FROM w WHERE g > 1 QUALIFY f > 1", true, true, false},
		{"WHERE of an aggregated block", "SELECT f FROM w WHERE g > 1 GROUP BY f HAVING COUNT(*) > 1", true, false, false},
		{"a QUALIFY after the aggregate is a HAVING's", "SELECT f FROM w WHERE g > 1 GROUP BY f QUALIFY f > 1", true, false, true},
		{"a join", "SELECT w.id FROM w JOIN h ON w.id = h.id WHERE h.f > 1", true, false, false},
		{"EXISTS", "SELECT id FROM w WHERE EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", true, false, false},
		{"neither", "SELECT id FROM w", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, tc.sql)
			_, where, err := sq.whereKey()
			if err != nil {
				t.Fatal(err)
			}
			_, qualify, err := sq.qualifyKey()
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
			b := bb.block
			if tc.where && (where.Expr == nil || where.Expr != b.Where || where.Site != sq.whereExpr.Expression()) ||
				!tc.where && where.Expr != nil {
				t.Errorf("WHERE key is %+v, want the block's %v at the context's site: %v", where, b.Where, tc.where)
			}
			if tc.qualify && (qualify.Expr == nil || qualify.Expr != b.Qualify || qualify.Site != sq.qualifyExpr) ||
				!tc.qualify && qualify.Expr != nil {
				t.Errorf("QUALIFY key is %+v, want the block's %v: %v", qualify, b.Qualify, tc.qualify)
			}
			if tc.qualifyAsHaving && (sq.qualifyExpr != nil || b.Qualify == nil) {
				t.Errorf("the QUALIFY after an aggregate is the planner's HAVING: qualifyExpr %v, block QUALIFY %v", sq.qualifyExpr, b.Qualify)
			}
		})
	}
}

// The ONs, the keys and HAVING are no concern of the WHERE: a block whose ON or
// GROUP BY the planner cannot pair still has its WHERE read, and is refused where
// the build pairs it, not before. The control shows the block is unpairable as mutated.
func TestWhereKeyPairsNothingElse(t *testing.T) {
	t.Parallel()
	const sql = "SELECT w.f FROM w JOIN h ON w.id = h.id WHERE w.g > 1 GROUP BY w.f HAVING SUM(w.g) > 1"
	for _, tc := range []struct {
		name   string
		mutate func(sq *selectQuery)
	}{
		{"an ON that is gone", func(sq *selectQuery) { sq.joins[0].onExpr = nil }},
		{"a key that is gone", func(sq *selectQuery) { sq.groupBy = nil }},
		{"a HAVING that is gone", func(sq *selectQuery) { sq.havingExpr = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, sql)
			tc.mutate(sq)
			exprshadow.ExpectUnlocated(sq.block.ctx)
			if err := sq.pairClauses(); err == nil {
				t.Fatal("the mutated block pairs whole: the mutation did not apply")
			}
			if sq.bound != nil {
				t.Fatal("a block that did not pair is bound")
			}
			_, where, err := sq.whereKey()
			if err != nil || where.Expr == nil {
				t.Errorf("WHERE %v: %v", where.Expr, err)
			}
		})
	}
}

// A WHERE or QUALIFY the planner cannot pair with the AST fails the plan: it is
// never read by a guess, and the pairing of the whole block holds the WHERE to it too.
func TestWhereThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT id FROM w WHERE f > 1 QUALIFY g > 1"
	t.Run("the WHERE of another statement", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		_, other := classifiedBlock(t, "SELECT id FROM w WHERE f > 1 QUALIFY g > 1")
		exprshadow.ExpectUnlocated(other.whereExpr.Expression())
		sq.whereExpr = other.whereExpr
		_, _, err := sq.whereKey()
		requireNoAST(t, "whereKey", err)
		requireNoAST(t, "pairClauses", sq.pairClauses())
	})
	t.Run("a WHERE that is gone", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		exprshadow.ExpectUnlocated(sq.block.ctx)
		sq.whereExpr = nil
		requireNoAST(t, "pairClauses", sq.pairClauses())
	})
	t.Run("a WHERE that was never there", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, "SELECT id FROM w QUALIFY g > 1")
		_, other := classifiedBlock(t, sql)
		exprshadow.ExpectUnlocated(sq.block.ctx)
		sq.whereExpr = other.whereExpr
		_, _, err := sq.whereKey()
		requireNoAST(t, "whereKey", err)
	})
	t.Run("a QUALIFY of another statement", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		_, other := classifiedBlock(t, sql)
		exprshadow.ExpectUnlocated(other.qualifyExpr)
		sq.qualifyExpr = other.qualifyExpr
		_, _, err := sq.qualifyKey()
		requireNoAST(t, "qualifyKey", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.whereExpr.Expression())
		exprshadow.ExpectUnlocated(sq.qualifyExpr)
		_, _, err := sq.whereKey()
		requireNoAST(t, "whereKey", err)
		_, _, err = sq.qualifyKey()
		requireNoAST(t, "qualifyKey", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.whereKey()
		requireNoAST(t, "whereKey", err)
	})
}
