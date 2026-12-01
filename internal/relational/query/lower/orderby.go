package lower

import "fdb.dev/internal/relational/query/expr"

// OrderBy hands each of the keys of a block's ORDER BY to each, in order, whether or
// not it has an expression: a key the planner resolves by a position or a name it
// already holds has none, and asks Present first. A key is walked as an expression,
// by Item.AsExpression, and by no other entry. The first error ends the loop: lower
// does not map errors.
func OrderBy(w Walker, r *expr.Resolver, keys []Key, each func(i int, key Item) error) error {
	for i, k := range keys {
		if err := each(i, ItemOf(w, r, k)); err != nil {
			return err
		}
	}
	return nil
}
