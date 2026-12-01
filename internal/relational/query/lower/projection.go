package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
)

// Item is a select item of a block as the planner paired it with the block's AST,
// and the walks a site may take of it. A select item is walked in one of two
// entries, and the site that holds it says which: the visitor's and the
// sub-build's binding of a computed item, and the projection of an aggregated
// block, walk it as an expression; the validation of the list and the build of a
// regular projection walk it as a projection. Each site keeps its own entry.
type Item struct {
	w   Walker
	r   *expr.Resolver
	key Key
}

// AbsentItemError is the walk of an item that has no expression: the planner
// resolves such an item by its name, and asks Present first.
type AbsentItemError struct{}

func (*AbsentItemError) Error() string { return "lower: the select item has no expression to walk" }

// ItemOf is the item of key, walked with w over r.
func ItemOf(w Walker, r *expr.Resolver, key Key) Item { return Item{w: w, r: r, key: key} }

// Present reports whether the item has an expression to walk.
func (it Item) Present() bool { return it.key.Expr != nil }

// AsExpression walks the item as a value.
func (it Item) AsExpression() (values.Value, error) {
	if !it.Present() {
		return nil, &AbsentItemError{}
	}
	return it.w.Expression(it.r, it.key.Site, it.key.Expr)
}

// AsProjection walks the item as a value in the select list's position.
func (it Item) AsProjection() (values.Value, error) {
	if !it.Present() {
		return nil, &AbsentItemError{}
	}
	return it.w.Projection(it.r, it.key.Site, it.key.Expr)
}

// Projection hands each of the items to each in order, whether or not it has an
// expression, and decides nothing else: each walks it as its site does, or does
// not, and returns the error that ends the loop. The first error ends it: lower
// does not map errors.
func Projection(w Walker, r *expr.Resolver, items []Key, each func(i int, item Item) error) error {
	for i, k := range items {
		if err := each(i, ItemOf(w, r, k)); err != nil {
			return err
		}
	}
	return nil
}
