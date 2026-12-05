package planner

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// HAVING and the QUALIFY that follows the aggregate are walked over the nodes of
// the AST their legacy contexts span. An aggregated block with no HAVING keeps its
// QUALIFY as its HAVING, and its node is the block's QUALIFY; with both, the
// QUALIFY is the block's second.
func TestHavingClausesAreTheNodesTheBlockPairedWithThem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql         string
		having, qualifies bool
		asQualify         bool
	}{
		{"HAVING", "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1", true, false, false},
		{"HAVING and QUALIFY", "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY f > 1", true, true, false},
		{"QUALIFY alone", "SELECT f FROM w GROUP BY f QUALIFY f > 1", true, false, true},
		{"HAVING without GROUP BY", "SELECT SUM(f) FROM w HAVING SUM(g) > 1", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, tc.sql)
			walker, having, qualify, err := sq.havingClauses()
			if err != nil {
				t.Fatal(err)
			}
			b := sq.bound.block
			if walker.state != sq.bound.state || having.Site != sq.havingExpr {
				t.Errorf("the walker is not the block's, or the site is %v, not the legacy HAVING", having.Site)
			}
			wantHaving := b.Having
			if tc.asQualify {
				wantHaving = b.Qualify
			}
			if having.Expr == nil || having.Expr != wantHaving {
				t.Errorf("HAVING is %v, want %v", having.Expr, wantHaving)
			}
			if tc.qualifies {
				if qualify.Expr != b.Qualify || qualify.Expr == nil || qualify.Site != sq.qualifyAfterAggregate {
					t.Errorf("QUALIFY is %v at %v, want the block's at its legacy context", qualify.Expr, qualify.Site)
				}
			} else if qualify.Expr != nil || qualify.Site != nil {
				t.Errorf("QUALIFY is %v, want none", qualify.Expr)
			}
		})
	}
}

// A HAVING or QUALIFY the planner cannot pair with the AST fails the plan: it is
// never walked by a guess.
func TestHavingThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY f > 1"
	t.Run("swapped clauses", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.havingExpr, sq.qualifyAfterAggregate = sq.qualifyAfterAggregate, sq.havingExpr
		exprshadow.ExpectUnlocated(sq.havingExpr)
		_, _, _, err := sq.havingClauses()
		requireNoAST(t, "havingClauses", err)
	})
	t.Run("a QUALIFY that is gone", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		exprshadow.ExpectUnlocated(sq.block.ctx)
		sq.qualifyAfterAggregate = nil
		_, _, _, err := sq.havingClauses()
		requireNoAST(t, "havingClauses", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.havingExpr)
		_, _, _, err := sq.havingClauses()
		requireNoAST(t, "havingClauses", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, _, err = sq.havingClauses()
		requireNoAST(t, "havingClauses", err)
	})
}
