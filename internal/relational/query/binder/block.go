package binder

import "fdb.dev/internal/relational/ast"

// Block is one SELECT block's clauses, read off its AST.
type Block struct {
	Query *ast.SelectQuery
	// Primary is the first FROM source, nil when the block has no FROM.
	Primary ast.TableExpr
	// Joins is every further source in the planner's order: the primary's join
	// parts, then each comma-separated item followed by its own join parts.
	Joins   []Join
	Where   ast.Expr          // nil when absent
	GroupBy []ast.GroupByItem // in order
	Having  ast.Expr          // nil when absent
	Qualify ast.Expr          // nil when absent
}

// Join is one source after the primary, with the condition that joins it.
type Join struct {
	Right ast.TableExpr
	// Type is ast.JoinInner for a comma item.
	Type  ast.JoinType
	Outer bool
	// Comma is a comma-separated FROM item rather than an explicit join part.
	Comma bool
	// On is nil for a comma item, a join written with no condition (a bare CROSS
	// JOIN included), and USING. A CROSS JOIN written with an ON keeps it.
	On ast.Expr
	// Using is the USING column list, empty for every other join.
	Using []ast.Ident
}

// Bind reads the clauses of q. It is a pure function of q, and nil for a nil q.
func Bind(q *ast.SelectQuery) *Block {
	if q == nil {
		return nil
	}
	b := &Block{Query: q, Where: q.Where(), GroupBy: q.GroupBy(), Having: q.Having(), Qualify: q.Qualify()}
	b.Primary, b.Joins = flatten(q.From())
	return b
}
