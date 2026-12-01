package lower

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
)

// Key is a GROUP BY key as the planner paired it with the block's AST: the
// planner's own handle on the key's expression (the site the observer pairs with
// Expr), and the node. A key that is a plain column has no expression: the
// planner resolves it by its name.
type Key struct {
	Site any
	Expr ast.Expr
}

// KeyWalk is the walk of one key's expression.
type KeyWalk func() (values.Value, error)

// GroupKeys resolves the keys in order and returns each one's value. resolve is
// handed a key's index and the walk of its expression (nil for a key with none),
// and decides what the key resolves to: it may walk, walk twice or not walk. The
// first error ends the resolution and no value is returned: lower does not map
// errors.
func GroupKeys(w Walker, r *expr.Resolver, keys []Key, resolve func(i int, walk KeyWalk) (values.Value, error)) ([]values.Value, error) {
	out := make([]values.Value, len(keys))
	for i, k := range keys {
		var walk KeyWalk
		if k.Expr != nil {
			walk = func() (values.Value, error) { return w.Projection(r, k.Site, k.Expr) }
		}
		v, err := resolve(i, walk)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
