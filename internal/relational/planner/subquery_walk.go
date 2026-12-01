package planner

import (
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
	"github.com/antlr4-go/antlr/v4"
)

// Shared parse-tree walkers used by the Cascades planner (plan_visitor.go,
// logical_predicate.go) for recursive-CTE self-reference detection and
// ORDER-BY scalar-subquery rejection. Kept after RFC-145 removed the legacy
// embedded interpreter — these are not executor code, they are tree-shape
// classifiers the planner relies on.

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

// walkScalarSubqueries calls cb for every scalar subquery atom of the parse
// tree, wherever it sits: inside any operator, predicate, function, CASE, CAST,
// subscript or constructor, in source order. A scalar subquery, an EXISTS and an
// IN subquery each open their own query scope, so the walk does not look inside
// them; the subquery's own clauses are that query's concern. Used by the
// Cascades planner to reject scalar subqueries in ORDER BY keys, whose sort-key
// resolver carries no subquery planner.
func walkScalarSubqueries(tree antlr.Tree, cb func(antlrgen.IQueryContext)) {
	switch t := tree.(type) {
	case nil:
		return
	case *antlrgen.SubqueryExpressionAtomContext:
		cb(t.Query())
		return
	case *antlrgen.ExistsExpressionAtomContext:
		return
	case *antlrgen.InListContext:
		if t.QueryExpressionBody() != nil {
			return
		}
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		walkScalarSubqueries(tree.GetChild(i), cb)
	}
}
