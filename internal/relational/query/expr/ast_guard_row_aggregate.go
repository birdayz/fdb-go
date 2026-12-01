package expr

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/relapi"
)

// AggregateInRowClauseMessage is Java's message for an aggregate evaluated per
// row: its AggregateValue.eval refuses, with no SQLSTATE of its own (XXXXX).
const AggregateInRowClauseMessage = "unable to eval an aggregation function with eval()"

// RejectAggregateInRowClauseAST refuses an aggregate call in a clause that runs
// once per row: a WHERE, a join's ON, a DELETE or UPDATE's WHERE, and the QUALIFY
// of a block with no aggregate (an aggregated block's QUALIFY follows its
// grouping, as its HAVING does). Java plans such a statement and fails evaluating
// the aggregate on the first row, XXXXX, so it runs after the logical build and
// the planning that Java does first; Go refuses it whatever the data. An aggregate
// inside a subquery belongs to that subquery's own block, which is checked
// as a block of its own.
func RejectAggregateInRowClauseAST(node ast.Node) error {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		for _, clause := range rowClauses(n) {
			if clause != nil && containsAggregateCall(clause) {
				found = true
			}
		}
		return !found
	})
	if found {
		return api.NewError(api.ErrCodeUnknown, AggregateInRowClauseMessage)
	}
	return nil
}

// rowClauses are the per-row conditions n itself holds.
func rowClauses(n ast.Node) []ast.Expr {
	switch x := n.(type) {
	case *ast.SelectQuery:
		if aggregatedBlock(x) {
			return []ast.Expr{x.Where()}
		}
		return []ast.Expr{x.Where(), x.Qualify()}
	case *ast.JoinExpr:
		return []ast.Expr{x.On()}
	case *ast.UpdateStmt:
		return []ast.Expr{x.Where()}
	case *ast.DeleteStmt:
		return []ast.Expr{x.Where()}
	}
	return nil
}

// aggregatedBlock is whether q groups: a GROUP BY or HAVING, or an aggregate in
// its select list or ORDER BY.
func aggregatedBlock(q *ast.SelectQuery) bool {
	if len(q.GroupBy()) > 0 || q.Having() != nil {
		return true
	}
	for _, item := range q.Items() {
		if e, ok := item.(*ast.SelectExpr); ok && containsAggregateCall(e.Expr()) {
			return true
		}
	}
	for _, o := range q.OrderBy() {
		if containsAggregateCall(o.Expr()) {
			return true
		}
	}
	return false
}

// containsAggregateCall is whether e holds an aggregate call outside every
// subquery.
func containsAggregateCall(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case ast.QueryExpr:
			return false
		case *ast.FuncCallExpr:
			found = x.Kind() == ast.FuncAggregate
		}
		return !found
	})
	return found
}
