package planner

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The grouping check reads the nodes of HAVING and of the QUALIFY over the
// grouping's output before the build binds the block, so it pairs those two clauses
// and no other: a clause it does not read is the build's to report, in its own order.
func TestHavingNodesAreTheNodesOfTheTwoClauses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql       string
		having, qualify bool
		asQualify       bool
	}{
		{"HAVING", "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1", true, false, false},
		{"HAVING and QUALIFY", "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY f > 1", true, true, false},
		{"QUALIFY alone, after the aggregate", "SELECT f FROM w GROUP BY f QUALIFY f > 1", false, true, true},
		{"HAVING without GROUP BY", "SELECT SUM(f) FROM w HAVING SUM(g) > 1", true, false, false},
		{"neither", "SELECT f FROM w GROUP BY f", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, tc.sql)
			having, qualify, err := sq.havingNodes()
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
			switch {
			case tc.asQualify:
				if having == nil || having != b.Qualify || qualify != b.Qualify {
					t.Errorf("HAVING %v and QUALIFY %v, want the block's QUALIFY %v for both", having, qualify, b.Qualify)
				}
			case tc.having && having != b.Having || !tc.having && having != nil:
				t.Errorf("HAVING is %v, want %v", having, b.Having)
			case tc.qualify && (qualify == nil || qualify != b.Qualify) || !tc.qualify && qualify != nil:
				t.Errorf("QUALIFY is %v, want %v", qualify, b.Qualify)
			}
			if tc.having && having == nil {
				t.Error("HAVING has no node")
			}
		})
	}
}

// The ONs and the keys are no concern of the check: a block whose ON or GROUP BY the
// planner cannot pair still has its HAVING read, and is refused where the build pairs
// it, not before. The control shows the block is unpairable as mutated.
func TestHavingNodesPairNothingElse(t *testing.T) {
	t.Parallel()
	const sql = "SELECT w.f FROM w JOIN h ON w.id = h.id GROUP BY w.f HAVING SUM(w.g) > 1"
	for _, tc := range []struct {
		name   string
		mutate func(sq *selectQuery)
	}{
		{"an ON that is gone", func(sq *selectQuery) { sq.joins[0].onExpr = nil }},
		{"a key that is gone", func(sq *selectQuery) { sq.groupBy = nil }},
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
			having, _, err := sq.havingNodes()
			if err != nil || having == nil {
				t.Errorf("HAVING %v: %v", having, err)
			}
		})
	}
}

// A HAVING or QUALIFY the planner cannot pair with the AST fails the plan: it is
// never read by a guess.
func TestHavingNodesThatDoNotPairFailClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY f > 1"
	t.Run("swapped clauses", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.havingExpr, sq.qualifyAfterAggregate = sq.qualifyAfterAggregate, sq.havingExpr
		exprshadow.ExpectUnlocated(sq.havingExpr)
		_, _, err := sq.havingNodes()
		requireNoAST(t, "havingNodes", err)
	})
	t.Run("a QUALIFY that is gone", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		exprshadow.ExpectUnlocated(sq.block.ctx)
		sq.qualifyAfterAggregate = nil
		_, _, err := sq.havingNodes()
		requireNoAST(t, "havingNodes", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.havingExpr)
		_, _, err := sq.havingNodes()
		requireNoAST(t, "havingNodes", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.havingNodes()
		requireNoAST(t, "havingNodes", err)
	})
}
