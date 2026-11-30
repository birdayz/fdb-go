// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"strings"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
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
	pred, ok := expr.(*antlrgen.PredicatedExpressionContext)
	if !ok {
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s must be a column name, got %T", context, expr)
	}
	// `b IS TRUE`, `x IN (...)`, `s LIKE 'a%'`, `n BETWEEN 1 AND 10` all
	// parse as PredicatedExpression with both an atom AND a predicate.
	// These are NOT plain column references — the predicate transforms
	// the value. Force callers to take the expression-evaluation path
	// instead of treating it as a bare column lookup.
	if pred.Predicate() != nil {
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s contains a predicate, not a plain column", context)
	}
	switch a := pred.ExpressionAtom().(type) {
	case *antlrgen.FullColumnNameExpressionAtomContext:
		return functions.FullIdToName(a.FullColumnName().FullId()), nil
	case *antlrgen.FunctionCallExpressionAtomContext:
		// Aggregate function in ORDER BY / HAVING — reuse extractAwfFields
		// so the canonical output name matches what aggCols registration
		// produces (column-ref args fold via FullIdToName; bare-expression
		// args use GetText). Without sharing the helper the two sides
		// drift on case-folding and the colIdx lookup misses on shapes
		// like `ORDER BY SUM(v)`.
		agg, aggok := a.FunctionCall().(*antlrgen.AggregateFunctionCallContext)
		if !aggok {
			return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"%s: unsupported function call %T", context, a.FunctionCall())
		}
		awf, awfok := agg.AggregateWindowedFunction().(*antlrgen.AggregateWindowedFunctionContext)
		if !awfok {
			return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"%s: unsupported aggregate %T", context, agg.AggregateWindowedFunction())
		}
		_, _, _, outName, _, _, _, _, _, ok := extractAwfFields(awf)
		if !ok {
			return "", api.NewErrorf(api.ErrCodeUnsupportedOperation, "%s: unsupported aggregate function", context)
		}
		return outName, nil
	default:
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s must be a column name, got expression atom %T", context, pred.ExpressionAtom())
	}
}

// selectOutputAlias mirrors Java ExpressionVisitor.visitSelectExpressionElement:
// a trailing identifier names the SELECT output only when introduced by AS.
// FROM and GROUP BY names have separate grammar contracts.
func selectOutputAlias(e *antlrgen.SelectExpressionElementContext) string {
	if e.AS() == nil || e.Uid() == nil {
		return starRecordName(e)
	}
	return functions.NormalizeIdentifier(e.Uid().GetText())
}

// starRecordName is the name Java's visitRecordConstructor gives `(T.*)` (the
// qualifier) and `(*)` (the sole FROM source; none when there are several).
func starRecordName(e *antlrgen.SelectExpressionElementContext) string {
	p, ok := e.Expression().(*antlrgen.PredicatedExpressionContext)
	if !ok || p.Predicate() != nil {
		return ""
	}
	atom, ok := p.ExpressionAtom().(*antlrgen.RecordConstructorExpressionAtomContext)
	if !ok {
		return ""
	}
	rc, ok := atom.RecordConstructor().(*antlrgen.RecordConstructorContext)
	if !ok || rc.STAR() == nil {
		return ""
	}
	if rc.Uid() != nil {
		return functions.NormalizeIdentifier(rc.Uid().GetText())
	}
	st, _ := e.GetParent().GetParent().(*antlrgen.SimpleTableContext)
	if st == nil || st.FromClause() == nil {
		return ""
	}
	sources := st.FromClause().TableSources().AllTableSource()
	if len(sources) != 1 {
		return ""
	}
	base, ok := sources[0].(*antlrgen.TableSourceBaseContext)
	if !ok || len(base.AllJoinPart()) > 0 {
		return ""
	}
	switch item := base.TableSourceItem().(type) {
	case *antlrgen.AtomTableItemContext:
		if item.GetAlias() != nil {
			return functions.NormalizeIdentifier(item.GetAlias().GetText())
		}
		uids := item.TableName().FullId().AllUid()
		return functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
	case *antlrgen.SubqueryTableItemContext:
		return functions.NormalizeIdentifier(item.GetAlias().GetText())
	case *antlrgen.TableValuedFunctionContext:
		if item.GetAlias() != nil {
			return functions.NormalizeIdentifier(item.GetAlias().GetText())
		}
	case *antlrgen.InlineTableItemContext:
		if def, ok := item.InlineTableDefinition().(*antlrgen.InlineTableDefinitionContext); ok {
			uids := def.TableName().FullId().AllUid()
			return functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
		}
	}
	return ""
}

// selectExprToColumnName extracts a plain column name and optional alias from a
// SelectExpressionElementContext. Returns (colName, alias, error).
func selectExprToColumnName(e *antlrgen.SelectExpressionElementContext) (string, string, error) {
	colName, err := columnNameFromExpr(e.Expression(), "SELECT expression")
	if err != nil {
		return "", "", err
	}
	alias := selectOutputAlias(e)
	return colName, alias, nil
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

// harvestLocalColumnRefs walks an expression tree and returns the set of
// column names (dot-separated) referenced outside of aggregate function calls,
// less the references isOuter claims. Used by the Cascades aggregate builder's
// pre-check to detect ungrouped column references in outExpr projection
// entries (42803 vs 42703 distinction). Refs inside aggregate calls are
// correctly computed by the aggregate itself — walking into them would flag
// false positives. The GROUP BY coverage check passes outerColumnRefFilter, so
// a reference to an enclosing block's source — constant across the aggregated
// rows — is not compared by name against the block's own fields.
func harvestLocalColumnRefs(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	return harvestColumnRefsImpl(expr, isOuter)
}

// harvestBareColumnRefsOutsideSubqueries returns each column an expression
// references outside nested query blocks, as its bare LAST SEGMENT per the
// parse tree — never a dot split of the rendered name, which a delimited
// identifier containing a literal dot would corrupt. It stops at the
// nested-query-scope boundary harvestAggregates uses, where
// harvestLocalColumnRefs does not: a reference inside a subquery binds to THAT
// block, not the enclosing SELECT. (The GROUP BY validator keeps the
// non-stopping walk for a computed SELECT item: a correlated reference into the
// outer query does need the group check there.)
func harvestBareColumnRefsOutsideSubqueries(expr antlrgen.IExpressionContext) []string {
	return harvestLocalBareColumnRefsOutsideSubqueries(expr, nil)
}

// harvestLocalBareColumnRefsOutsideSubqueries is
// harvestBareColumnRefsOutsideSubqueries without the references isOuter claims
// (see harvestLocalColumnRefs). The claim is decided on the parse tree's full
// identifier, before the qualifier is dropped.
func harvestLocalBareColumnRefsOutsideSubqueries(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	if expr == nil {
		return nil
	}
	var bares []string
	seen := map[string]bool{}
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil {
			return
		}
		switch n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		}
		if fc, ok := n.(*antlrgen.FunctionCallExpressionAtomContext); ok {
			if _, isAgg := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext); isAgg {
				return
			}
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			uids := c.FullColumnName().FullId().AllUid()
			bare := functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
			if !seen[bare] {
				seen[bare] = true
				bares = append(bares, bare)
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return bares
}

func harvestColumnRefsImpl(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	if expr == nil {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil {
			return
		}
		// Don't recurse into aggregate function calls — the aggregate
		// resolves its own argument from the group's accumulator.
		if fc, ok := n.(*antlrgen.FunctionCallExpressionAtomContext); ok {
			if _, isAgg := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext); isAgg {
				return
			}
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			name := functions.FullIdToName(c.FullColumnName().FullId())
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return names
}

// harvestAggregates walks an expression tree looking for aggregate function
// calls (COUNT/SUM/MIN/MAX/AVG). Returns a synthesized aggSelectCol per
// distinct aggregate found, with outName matching the HAVING resolver's
// reconstructed lookup name ("COUNT(*)", "SUM(v)", "AVG(price)", etc.).
// Used to back HAVING-only aggregates so the aggregate pipeline runs even
// when the SELECT list contains only plain columns.
func harvestAggregates(expr antlrgen.IExpressionContext) []aggSelectCol {
	if expr == nil {
		return nil
	}
	var out []aggSelectCol
	seen := make(map[string]struct{})
	visit := func(antlr.Tree) {}
	visit = func(n antlr.Tree) {
		if n == nil {
			return
		}
		// Stop at every NESTED QUERY SCOPE: an aggregate syntactically inside a
		// subquery belongs to THAT subquery's query block, not the enclosing
		// SELECT (same scoping Java's SemanticAnalyzer applies — an aggregate
		// binds to its innermost query scope). A subquery in an expression is
		// carried by a `query` node (scalar `(SELECT …)` and EXISTS both wrap
		// one) or, when there is no `query` wrapper, by a bare
		// `queryExpressionBody` (an IN subquery: `x IN (SELECT COUNT(*) FROM e)`
		// → InPredicate → InList → queryExpressionBody). `queryExpressionBody`
		// is an ALTERNATIVE-LABELLED rule, so the concrete node is
		// *QueryTermDefaultContext / *SetQueryContext (which EMBED
		// QueryExpressionBodyContext and implement IQueryExpressionBodyContext) —
		// never a bare *QueryExpressionBodyContext — so match the INTERFACE, not
		// that concrete type. Guarding the nested query node (not per-atom types)
		// is the complete boundary and cannot be out-enumerated by a new subquery
		// atom. Without it the nested aggregate leaks into the OUTER query's
		// aggregate set — mis-promoting the outer slot (dropping it from
		// projCols) or wrongly classifying the outer query as an aggregate
		// (spurious 42803 on its non-grouped columns). Guarding *QueryContext
		// (not only the body) also truncates a subquery's own `ctes?` — a WITH
		// aggregate belongs to the CTE, not the enclosing SELECT. A real outer
		// aggregate that merely CONTAINS a subquery (`HAVING COUNT(*) IN (…)`) is
		// harvested normally — it lives OUTSIDE the subquery's query node, which
		// the pre-order walk reaches first.
		switch n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		}
		if awf, ok := n.(*antlrgen.AggregateWindowedFunctionContext); ok {
			ac, ok := aggColFromAwf(awf)
			if ok {
				if _, dup := seen[ac.outName]; !dup {
					seen[ac.outName] = struct{}{}
					out = append(out, ac)
				}
			}
			// Do not recurse into the aggregate's argument — nested
			// aggregates aren't valid SQL and the outer evaluator
			// will reject them with a clearer error anyway.
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return out
}
