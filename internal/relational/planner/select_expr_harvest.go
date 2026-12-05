// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strings"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"github.com/antlr4-go/antlr/v4"
)

// exprIsBareColumnRef reports whether expr is a plain column reference
// with exactly ONE identifier segment — the only shape SQL binds to an
// output alias. Everything else (qualified `d.x`, aggregate or computed
// expressions whose canonical rendering may collide with a delimited
// alias) must never alias-bind. The decision comes from the parse tree,
// never from the JOINED name text — a delimited identifier can itself
// contain a dot or parentheses (`AS "x.y"`, `AS "SUM(S)"`), and after
// FullIdToName strips the quotes the spellings are indistinguishable.
func exprIsBareColumnRef(expr antlrgen.IExpressionContext) bool {
	pred, ok := expr.(*antlrgen.PredicatedExpressionContext)
	if !ok || pred.Predicate() != nil {
		return false
	}
	a, ok := pred.ExpressionAtom().(*antlrgen.FullColumnNameExpressionAtomContext)
	if !ok {
		return false
	}
	return len(a.FullColumnName().FullId().AllUid()) == 1
}

// splitColumnRef reads the parse-tree segments of a plain column-reference
// expression: bare = last FullId segment, qualifier = the joined leading
// segments, qualified = segment count > 1, segs = EVERY segment in order.
// Zero values when expr is not a plain column reference (the caller has
// already classified it via columnNameFromExpr).
//
// `segs` is the resolution-grade carrier and `qualifier` is only a rendering.
// Joining the leading segments loses the boundary between them, so a
// three-segment reference `a.n.sk` arrives at the scope as a lookup for a
// source or struct column literally named "A.N" — which exists nowhere, and
// the reference dies as UNDEFINED_COLUMN even though every segment resolves.
// Callers that RESOLVE must pass segs; callers that only display may keep
// using qualifier.
func splitColumnRef(expr antlrgen.IExpressionContext) (bare, qualifier string, qualified bool, segs []string) {
	pred, ok := expr.(*antlrgen.PredicatedExpressionContext)
	if !ok || pred.Predicate() != nil {
		return "", "", false, nil
	}
	atom, ok := pred.ExpressionAtom().(*antlrgen.FullColumnNameExpressionAtomContext)
	if !ok {
		return "", "", false, nil
	}
	uids := atom.FullColumnName().FullId().AllUid()
	parts := make([]string, len(uids))
	for i, u := range uids {
		// NormalizeIdentifier folds unquoted segments and preserves
		// quoted ones — the SQL binding semantics — but DISCARDS the
		// per-segment quoted flag, so downstream cannot tell `"ID"`
		// (quoted upper) from `id` (folded). Both bind the same column
		// today; the flag must be carried (semantic.Identifier per
		// segment) no later than WS-N Phase D, where case-faithful
		// registrations make the distinction observable.
		parts[i] = functions.NormalizeIdentifier(u.GetText())
	}
	if len(parts) == 0 {
		return "", "", false, nil
	}
	bare = parts[len(parts)-1]
	if len(parts) > 1 {
		qualifier = strings.Join(parts[:len(parts)-1], ".")
		qualified = true
	}
	return bare, qualifier, qualified, parts
}

// columnNameFromExpr extracts a plain column name (or aggregate output name like
// "COUNT(*)") from an IExpressionContext.
// context is used in error messages (e.g. "SELECT expression", "ORDER BY expression").
func columnNameFromExpr(expr antlrgen.IExpressionContext, context string) (string, error) {
	name, err := columnNameFromCtxAST(expr, context)
	tapAgg(siteColumnName, expr, aggRead{text: name, err: err})
	return name, err
}

// exprReferencesColumn reports whether the expression tree contains any
// FullColumnName references. Used to distinguish constant expressions
// (SELECT 1, SUM(v) FROM t) from column-bearing expressions (SELECT grp,
// SUM(v) FROM t GROUP BY grp) in the mixed-aggregate classification —
// constants don't need to be group-by references and route through the
// outExpr path instead.
func exprReferencesColumn(expr antlrgen.IExpressionContext) bool {
	if expr == nil {
		return false
	}
	found := false
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil || found {
			return
		}
		if _, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			found = true
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return found
}
