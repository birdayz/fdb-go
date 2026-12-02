package planner

import (
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"github.com/antlr4-go/antlr/v4"
)

// The ANTLR forms of the ORDER BY key inspectors, which the planner no longer calls:
// it reads the key's AST. They stay as the oracle the AST forms are compared with
// (ast_inspect_diff_test.go, grouping_oracle_test.go).

// orderByOutputAliasBinding classifies an ORDER BY key for the
// output-alias-precedence rule: bareIdent is true only when the RAW key is
// exactly a single-segment column reference (typed walk — columnNameFromExpr
// canonicalizes aggregate calls too, so `ORDER BY SUM(K)` must NOT match a
// quoted "SUM(K)" alias and thereby suppress a genuine ambiguity inside the
// aggregate's argument, review-caught); matches counts how many projection
// output columns bind the name (a presence-only check let duplicate aliases
// K, K bypass 42702 and silently sort by whichever the alias map kept last,
// review-caught). The precedence applies only when bareIdent && matches==1.
func orderByOutputAliasBinding(rawExpr antlrgen.IExpressionContext, sq *selectQuery, resolver *expr.Resolver) (bareIdent bool, matches int) {
	_, _, _, segments := splitColumnRef(rawExpr)
	if len(segments) != 1 {
		return false, 0
	}
	_, matches = selectOutputAliasPosition(rawExpr, orderByOutputAliasNames(sq, resolver))
	return true, matches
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
