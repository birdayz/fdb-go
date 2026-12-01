package planner

import (
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// An aggregate whose argument names a GROUP BY alias (MAX(x), for GROUP BY f + 1 AS x)
// was rewritten to the key's expression, so its column pairs with the call whose
// argument is a column reference, and the reference must name the alias of that very
// key: any other pairing of a column reference with a key's node is the planner's own
// defect.
func TestAggregateArgumentNamesTheAliasOfItsKey(t *testing.T) {
	t.Parallel()
	const sql = "SELECT MAX(x), MIN(y) FROM w GROUP BY f + 1 AS x, g + 1 AS y"
	alias := func(it ast.GroupByItem, name string, has bool) ast.GroupByItem {
		p := ast.GroupByItemParams{Expr: it.Expr(), HasAlias: has, Order: it.Order(), Span: it.Pos()}
		if has {
			p.Alias = ast.NewIdent(name, false)
		}
		return ast.NewGroupByItem(p)
	}
	for _, tc := range []struct {
		name   string
		mutate func(items []ast.GroupByItem)
	}{
		{"the aliases swapped", func(items []ast.GroupByItem) {
			items[0], items[1] = alias(items[0], items[1].Alias().Normalized(), true), alias(items[1], items[0].Alias().Normalized(), true)
		}},
		{"a key renamed", func(items []ast.GroupByItem) { items[0] = alias(items[0], "Q", true) }},
		{"a key unnamed", func(items []ast.GroupByItem) { items[1] = alias(items[1], "", false) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, sql)
			bb, err := sq.block.get()
			if err != nil {
				t.Fatal(err)
			}
			items := bb.block.GroupBy
			if len(items) != 2 || items[0].Alias().Normalized() != "X" || items[1].Alias().Normalized() != "Y" {
				t.Fatalf("the keys are %v, want x and y", items)
			}
			// The control: the block as it is pairs both columns with their calls.
			walker, cols, err := sq.aggColumns()
			if err != nil || walker.state == nil || cols[0].Operand.Expr == nil || cols[1].Operand.Expr == nil {
				t.Fatalf("the control block does not pair: %v %v", cols, err)
			}
			before := []string{items[0].Alias().Normalized(), items[1].Alias().Normalized()}
			tc.mutate(items)
			if items[0].Alias().Normalized() == before[0] && items[1].HasAlias() && items[1].Alias().Normalized() == before[1] {
				t.Fatal("the mutation did not apply")
			}
			exprshadow.ExpectUnlocated(sq.aggCols[0].aggExpr)
			exprshadow.ExpectUnlocated(sq.aggCols[1].aggExpr)
			_, _, err = sq.aggColumns()
			requireNoAST(t, "aggColumns", err)
		})
	}
}

// A key's alias is the one the classifier maps to it: case-folded, one part. The
// reference of another case names the key; a quoted alias is its own spelling.
func TestAggregateArgumentNamesAnAliasInAnyCase(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT MAX(xx) FROM w GROUP BY f + 1 AS Xx",
		"SELECT MAX(XX) FROM w GROUP BY f + 1 AS xx",
		"SELECT MAX(\"XX\") FROM w GROUP BY f + 1 AS xx",
		"SELECT MAX(xx), SUM(yy) FROM w GROUP BY f + 1 AS xx, g * 2 AS yy",
		"SELECT MAX(yy), SUM(xx) FROM w GROUP BY f + 1 AS xx, g * 2 AS yy",
		"SELECT MAX(xx) FROM w GROUP BY 2 + f AS xx",
	} {
		_, sq := classifiedBlock(t, sql)
		_, cols, err := sq.aggColumns()
		if err != nil {
			t.Errorf("%s: %v", sql, err)
			continue
		}
		if cols[0].Operand.Expr == nil {
			t.Errorf("%s: the first column has no operand", sql)
		}
	}
}
