package planner

import (
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The clauses of a block are classified from the items of the block's AST, each paired with
// the context of the parse tree the planner's lists carry. An item that does not pair (a
// clause of another tree, a clause with another number of items, a context the AST has no
// node of) is the planner's own defect and fails the plan, never a classification of
// whatever the text says.
func TestClauseItemsPairWithTheirBlock(t *testing.T) {
	t.Parallel()
	block := func(sql string, expectUnlocated bool) *antlrgen.SimpleTableContext {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		attachStatementAST(root, sql)
		if expectUnlocated {
			var visit func(antlr.Tree)
			visit = func(n antlr.Tree) {
				exprshadow.ExpectUnlocated(n)
				for i := range n.GetChildCount() {
					visit(n.GetChild(i))
				}
			}
			visit(root)
		}
		return simpleTablesOf(root)[0]
	}
	const sql = "SELECT f FROM w GROUP BY f, g ORDER BY f, g"
	a := block(sql, false)
	st := &selectClassifier{block: newBlockRef(a)}
	if items, _, err := st.orderByItems(a.OrderByClause()); err != nil || len(items) != 2 {
		t.Fatalf("the block's own ORDER BY: %d items, %v", len(items), err)
	}
	if items, _, err := st.groupByItems(a.GroupByClause()); err != nil || len(items) != 2 {
		t.Fatalf("the block's own GROUP BY: %d items, %v", len(items), err)
	}
	other, short := block(sql, true), block("SELECT f FROM w GROUP BY f ORDER BY f", true)
	for name, c := range map[string]*antlrgen.SimpleTableContext{"another tree": other, "another number of items": short} {
		_, _, err := st.orderByItems(c.OrderByClause())
		requireNoAST(t, name+", ORDER BY", err)
		_, _, err = st.groupByItems(c.GroupByClause())
		requireNoAST(t, name+", GROUP BY", err)
	}
	// A context with no node in the AST of its statement.
	root := parseWithoutAST(t, sql, "SELECT 1")
	orphan := simpleTablesOf(root)[0]
	_, _, err := st.nodeOf(orphan.OrderByClause().AllOrderByExpression()[0].Expression())
	requireNoAST(t, "a context with no node", err)
}
