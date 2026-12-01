package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
)

// Column is an aggregate column's argument as the planner paired it with the
// block's AST: the node of the argument, none for a column or star argument,
// which the planner resolves by name; and, for ARRAY_AGG, the nodes of its
// in-call ORDER BY, which the planner resolves and then refuses.
type Column struct {
	Operand Key
	OrderBy []Key
}

// OperandWalk is the walk of one expression of an aggregate column.
type OperandWalk func() (values.Value, error)

// AggregateOperands resolves the columns' operands in order. each is handed a
// column's index, the walk of its argument (nil for a column with none) and the
// walks of its in-call ORDER BY keys, and decides what the column resolves to: it
// may walk or not, and in any order. The first error ends the resolution: lower
// does not map errors.
func AggregateOperands(w Walker, r *expr.Resolver, cols []Column, each func(i int, operand OperandWalk, orderBy []OperandWalk) error) error {
	for i, c := range cols {
		var operand OperandWalk
		if c.Operand.Expr != nil {
			operand = walkOf(w, r, c.Operand.Site, c.Operand.Expr)
		}
		orderBy := make([]OperandWalk, len(c.OrderBy))
		for j, k := range c.OrderBy {
			orderBy[j] = walkOf(w, r, k.Site, k.Expr)
		}
		if err := each(i, operand, orderBy); err != nil {
			return err
		}
	}
	return nil
}

// walkOf is the walk of e as an expression, a value in an aggregate's argument
// position.
func walkOf(w Walker, r *expr.Resolver, site any, e ast.Expr) OperandWalk {
	return func() (values.Value, error) { return w.Expression(r, site, e) }
}
