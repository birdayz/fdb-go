// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// aggSelectCol describes one column in a GROUP BY aggregate SELECT list.
type aggSelectCol struct {
	outName string // output column name
	// aggIgnoreNulls and aggLimit are ARRAY_AGG's options; aggOrderBy its
	// in-call ORDER BY items, resolved and then refused.
	aggIgnoreNulls bool
	aggLimit       int
	aggOrderBy     []antlrgen.IExpressionContext
	// selectOrdinal is the immutable one-based position of a visible item in
	// the SQL SELECT list. Internal aggregates harvested from HAVING, ORDER BY,
	// or a wrapping expression keep zero. Reclassification may reorder
	// aggSelectCol storage, but it must never rewrite this identity.
	selectOrdinal int
	// Exactly one of groupCol / aggFunc / outExpr is set (non-visible entries
	// harvested from HAVING/ORDER BY always have aggFunc set).
	groupCol      string       // plain group-by column reference
	groupColValue values.Value // bound source identity retained from star expansion
	// outputAliased records authored SELECT AS provenance for every visible
	// item, including aggregates and computed grouping keys. outName may be
	// an internal accumulator key; its spelling cannot establish a SQL name.
	// Hidden HAVING/ORDER BY accumulators never carry an authored output alias.
	outputAliased bool
	// outputInheritedName is the original direct SELECT reference's name.
	// Group-key rebasing changes execution coordinates, not this identity;
	// computed expressions and aggregate calls leave it empty.
	outputInheritedName string
	// groupColBare: the structural bare name of groupCol (parse-tree/derived
	// at set time) — consumers never dot-split groupCol.
	groupColBare string
	// groupColQualifier/groupColQualified: parse-tree qualification of the
	// groupCol reference (FullId segment count), for the scope validation
	// that rejects an AMBIGUOUS bare re-read (42702) instead of last-wins
	// binding one leg's key. Empty/false for expression-redirected entries.
	groupColQualifier string
	groupColQualified bool
	// groupColSegs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). It is what RESOLUTION consumes; qualifier is a rendering and
	// cannot express where one segment ends and the next begins.
	groupColSegs []string
	aggFunc      string // COUNT/SUM/MIN/MAX/AVG
	aggArg       string // argument column name — set only when arg is a bare column; used for the proto-path FD fast path. Empty for COUNT(*) and for expression args.
	// aggExpr is the IExpressionContext of the aggregate's argument when it is not a bare
	// column reference (e.g. SUM(qty*price), AVG(CASE ... END)). Evaluated per input row.
	// nil for bare-column args and for COUNT(*).
	aggExpr antlrgen.IExpressionContext
	// aggCall is the aggregate call the column was taken from: what the block's AST
	// node of the call is found by, whatever the column's argument was rewritten to
	// (a GROUP BY alias becomes the key's expression). nil for a column no call of
	// the statement made (the COUNT(*) a GROUP BY demotes).
	aggCall *antlrgen.AggregateWindowedFunctionContext
	// aggOperand is the name of aggExpr in the aggregate's output name (SUM(<here>)), with a
	// constant planned as a pool reference written as @id. Empty when aggExpr is nil.
	aggOperand  string
	aggDistinct bool // true when COUNT(DISTINCT col)
	// aggArgQualified/aggArgBare: parse-tree qualification and LAST SEGMENT
	// of the bare-column arg (FullId) — never a dot scan of the rendered
	// name, which a delimited identifier containing a literal dot would
	// false-positive.
	aggArgQualified bool
	aggArgBare      string
	aggArgQualifier string
	// aggArgSegs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). It is what RESOLUTION consumes; qualifier is a rendering and
	// cannot express where one segment ends and the next begins.
	aggArgSegs []string
	// visible is true when the aggregate appears in the user's SELECT list.
	// Non-visible entries are harvested from HAVING or ORDER BY — they
	// contribute to accumulation/evaluation but are excluded from (or
	// stripped after) the projected output.
	visible bool
	// outExpr is a post-aggregation expression that references aggregate
	// outputs and/or group-by columns. Evaluated at emit time against a
	// rowMap that already contains all aggCols values. Used for SELECT-list
	// shapes like `SUM(a) + SUM(b)` or `COALESCE(SUM(v), 0)`. When set,
	// aggFunc / groupCol are empty and the row's value comes from evaluating
	// outExpr rather than reading an aggregator slot.
	outExpr antlrgen.IExpressionContext
	// selectExprHasAggregate records whether the authored SELECT expression wraps an
	// aggregate of this block. It excludes hidden ORDER BY outputs and nested queries.
	selectExprHasAggregate bool
}

// unpredicatedAtom is the expression atom of e when e is that atom alone. A
// predicate (IS, IN, BETWEEN, LIKE) changes the value of the atom it tests, so
// a predicated expression is not the atom and yields nil.
func unpredicatedAtom(e antlrgen.IExpressionContext) antlrgen.IExpressionAtomContext {
	pred, ok := e.(*antlrgen.PredicatedExpressionContext)
	if !ok || pred.Predicate() != nil {
		return nil
	}
	return pred.ExpressionAtom()
}
