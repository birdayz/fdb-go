package binder

import (
	"slices"

	"fdb.dev/internal/relational/ast"
)

// flatten lays the FROM list out as the planner's join list. The AST folds each
// item's join parts left to right, so an item is a left-deep spine of joins over
// a base source and no join holds another on its right. The first item's base is
// the primary; its spine's rights are the first joins. Each later item is a comma
// join of its base, followed by the rights of its own spine.
func flatten(from []ast.TableExpr) (primary ast.TableExpr, joins []Join) {
	for i, item := range from {
		base, spine := unfold(item)
		if i == 0 {
			primary = base
		} else {
			joins = append(joins, Join{Right: base, Type: ast.JoinInner, Comma: true})
		}
		joins = append(joins, spine...)
	}
	return primary, joins
}

// unfold splits a FROM item into its base source and the joins over it, in
// source order.
func unfold(item ast.TableExpr) (base ast.TableExpr, joins []Join) {
	for {
		j, ok := item.(*ast.JoinExpr)
		if !ok {
			break
		}
		joins = append(joins, Join{Right: j.Right(), Type: j.Type(), Outer: j.Outer(), On: j.On(), Using: j.Using()})
		item = j.Left()
	}
	slices.Reverse(joins)
	return item, joins
}
