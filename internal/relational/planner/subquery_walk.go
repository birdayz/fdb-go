package planner

import (
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
	"github.com/antlr4-go/antlr/v4"
)

// Shared parse-tree walker used by the Cascades planner (plan_visitor.go,
// logical_predicate.go) for recursive-CTE self-reference detection. Kept after
// RFC-145 removed the legacy embedded interpreter — it is not executor code, it
// is a tree-shape classifier the planner relies on.

// containsTableRef reports whether the parse subtree references a
// table with the given uppercase name. Used by the recursive-CTE
// detection in plan_visitor.go to decide whether a CTE body actually
// self-references — the RECURSIVE keyword is a scope enabler (matches
// Postgres), so a non-self-referencing body is evaluated on the
// non-recursive path.
func containsTableRef(tree antlr.Tree, upperName string) bool {
	if tree == nil {
		return false
	}
	if tn, ok := tree.(antlrgen.ITableNameContext); ok {
		if unicode15.ToUpperString(functions.FullIdToName(tn.FullId())) == upperName {
			return true
		}
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		if containsTableRef(tree.GetChild(i), upperName) {
			return true
		}
	}
	return false
}
