// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strconv"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"github.com/antlr4-go/antlr/v4"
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
	aggCall     *antlrgen.AggregateWindowedFunctionContext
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

// selectElementAwf is the aggregate call a SELECT element consists of, or nil
// when the element is anything else, SUM(a) IS NULL and COUNT(*) IN (0) included.
func selectElementAwf(e *antlrgen.SelectExpressionElementContext) *antlrgen.AggregateWindowedFunctionContext {
	fc, ok := unpredicatedAtom(e.Expression()).(*antlrgen.FunctionCallExpressionAtomContext)
	if !ok {
		return nil
	}
	agg, ok := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext)
	if !ok {
		return nil
	}
	awf, _ := agg.AggregateWindowedFunction().(*antlrgen.AggregateWindowedFunctionContext)
	return awf
}

// checkCountStar returns true if e is a bare COUNT(*) expression.
func checkCountStar(e *antlrgen.SelectExpressionElementContext) bool {
	awf := selectElementAwf(e)
	return awf != nil && awf.COUNT() != nil && awf.STAR() != nil
}

// selectElementArrayAggOptions reads ARRAY_AGG's options and in-call ORDER BY
// items off a SELECT element extractAggFunc accepted.
func selectElementArrayAggOptions(e *antlrgen.SelectExpressionElementContext) (bool, int, []antlrgen.IExpressionContext) {
	awf := selectElementAwf(e)
	if awf == nil {
		return false, values.ArrayAggNoLimit, nil
	}
	return arrayAggCallParts(awf)
}

func arrayAggCallParts(awf *antlrgen.AggregateWindowedFunctionContext) (bool, int, []antlrgen.IExpressionContext) {
	ignore, limit, _ := arrayAggOptions(awf)
	var orderBy []antlrgen.IExpressionContext
	if ob, ok := awf.OrderByClause().(*antlrgen.OrderByClauseContext); ok && ob != nil {
		for _, item := range ob.AllOrderByExpression() {
			orderBy = append(orderBy, item.Expression())
		}
	}
	return ignore, limit, orderBy
}

// extractAggFunc attempts to parse an aggregate function (COUNT/SUM/MIN/MAX/AVG)
// from a SelectExpressionElementContext. Returns (funcName, argColName, argExpr, alias, distinct, ok).
// funcName is upper-case.
// argColName is non-empty when the argument is a bare column reference (enables the
// proto-path FD fast path). argExpr is non-nil when the argument is an arbitrary
// expression (e.g. SUM(qty*price)) — mutually exclusive with argColName.
// Both are empty/nil for COUNT(*).
//
// Shares the AggregateWindowedFunction → (funcName, argCol, argExpr, outName)
// extraction with aggColFromAwf via extractAwfFields; this wrapper adds the
// SELECT-list element unwrap + the alias-from-AS overlay.
func extractAggFunc(e *antlrgen.SelectExpressionElementContext) (funcName, argCol string, argExpr antlrgen.IExpressionContext, alias string, distinct, argQualified bool, argBare, argQualifier string, argSegs []string, ok bool) {
	awf := selectElementAwf(e)
	if awf == nil {
		return "", "", nil, "", false, false, "", "", nil, false
	}
	fn, arg, aExpr, outName, isDistinct, argQual, argBare, argQualifier, argSegs, fieldsOk := extractAwfFields(awf)
	if !fieldsOk {
		return "", "", nil, "", false, false, "", "", nil, false
	}
	// SELECT-list-only overlay: an explicit `AS alias` on the SELECT element
	// wins over the reconstructed default ("SUM(v)") as the output column
	// name.
	if alias := functions.SelectOutputAlias(e); alias != "" {
		outName = alias
	}
	return fn, arg, aExpr, outName, isDistinct, argQual, argBare, argQualifier, argSegs, true
}

// extractAwfFields classifies an AggregateWindowedFunction into the pieces
// every caller needs: the function name, the argument (bare column vs
// arbitrary expression), the DISTINCT flag, and the default output name
// used by both the SELECT-list alias path and the HAVING resolver's
// lookup name. Shared by extractAggFunc (SELECT-list aggregates) and
// aggColFromAwf (HAVING-harvested aggregates). Returns false when the
// AWF doesn't match any of the five supported aggregates.
//
// DISTINCT aggregates (`COUNT(DISTINCT col)`, `SUM(DISTINCT col)`,
// `MIN(DISTINCT col)`, `MAX(DISTINCT col)`, `AVG(DISTINCT col)`) are
// intentionally rejected via the parser path's distinct flag (caller
// raises ErrCodeUnsupportedOperation before any execution). Java refuses
// every aggregate with DISTINCT ("aggregator DISTINCT is not supported",
// 0AF00, ExpressionVisitor); Go matches by surfacing distinct=true to
// callers, which then reject.
func extractAwfFields(awf *antlrgen.AggregateWindowedFunctionContext) (funcName, argCol string, argExpr antlrgen.IExpressionContext, outName string, distinct, argQualified bool, argBare, argQualifier string, argSegs []string, ok bool) {
	distinct = awf.DISTINCT() != nil
	var argDisplay string
	resolveArg := func(fa antlrgen.IFunctionArgContext) {
		if fa == nil {
			return
		}
		expr := fa.Expression()
		// Only a column reference alone is a bare column: a predicated one
		// (`a IS NULL`) is an expression over it.
		if col, ok := unpredicatedAtom(expr).(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			fid := col.FullColumnName().FullId()
			argCol = functions.FullIdToName(fid)
			argDisplay = aggOperandColumnText(fid.AllUid())
			// Qualification and segments are PARSE-TREE truth, never a
			// dot scan of the rendered name — a delimited identifier
			// containing a literal dot ("a.b") is ONE unqualified
			// segment.
			uids := fid.AllUid()
			argQualified = len(uids) > 1
			argBare = functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
			// EVERY segment is carried, not just the leading ones joined:
			// an aggregate over a struct descent (`COUNT(a.n.sk)`) needs the
			// boundaries, and the joined form asks for a source "A.N".
			argSegs = make([]string, len(uids))
			for qi, u := range uids {
				argSegs[qi] = functions.NormalizeIdentifier(u.GetText())
			}
			if argQualified {
				argQualifier = strings.Join(argSegs[:len(uids)-1], ".")
			}
			return
		}
		argExpr = expr
	}
	switch {
	case awf.COUNT() != nil && awf.STAR() != nil:
		funcName = "COUNT"
	case awf.COUNT() != nil:
		funcName = "COUNT"
		if awf.FunctionArg() != nil {
			resolveArg(awf.FunctionArg())
		} else if awf.FunctionArgs() != nil && len(awf.FunctionArgs().AllFunctionArg()) > 0 {
			// COUNT(DISTINCT col|expr) — FunctionArgs variant
			resolveArg(awf.FunctionArgs().AllFunctionArg()[0])
		}
	case awf.SUM() != nil:
		funcName = "SUM"
		resolveArg(awf.FunctionArg())
	case awf.MIN() != nil:
		funcName = "MIN"
		resolveArg(awf.FunctionArg())
	case awf.MAX() != nil:
		funcName = "MAX"
		resolveArg(awf.FunctionArg())
	case awf.AVG() != nil:
		funcName = "AVG"
		resolveArg(awf.FunctionArg())
	case awf.MAX_EVER() != nil:
		// MAX_EVER / MIN_EVER are index-only aggregates (Java's monotone
		// extremum family): the grammar admits them beside AVG/MAX/MIN/SUM
		// (RelationalParser.g4 aggregateWindowedFunction) and the AS-SELECT
		// index generator consumes them (RFC-202 S3). As QUERY aggregates the
		// translator declines them typed (aggregateFunctionByName), matching
		// Java where an extremum query is only ever served by its index.
		funcName = "MAX_EVER"
		resolveArg(awf.FunctionArg())
	case awf.MIN_EVER() != nil:
		funcName = "MIN_EVER"
		resolveArg(awf.FunctionArg())
	case awf.BITMAP_CONSTRUCT_AGG() != nil:
		// Own grammar alternative: BITMAP_CONSTRUCT_AGG '(' functionArg ')'
		// — no ALL/DISTINCT aggregator. Index-only, like the extremum family.
		funcName = "BITMAP_CONSTRUCT_AGG"
		resolveArg(awf.FunctionArg())
	case awf.ARRAY_AGG() != nil:
		funcName = "ARRAY_AGG"
		resolveArg(awf.FunctionArg())
	default:
		return "", "", nil, "", false, false, "", "", nil, false
	}
	display := argDisplay
	if display == "" && argExpr != nil {
		display = aggOperandCanonicalText(argExpr)
	}
	if funcName == "ARRAY_AGG" {
		// Distinct options are distinct aggregates, so they name apart.
		if ignore, limit, err := arrayAggOptions(awf); err == nil {
			if ignore {
				display += " IGNORE NULLS"
			}
			if limit != values.ArrayAggNoLimit {
				display += " LIMIT " + strconv.Itoa(limit)
			}
		}
	}
	switch {
	case display == "":
		outName = funcName + "(*)"
	case distinct:
		outName = funcName + "(DISTINCT " + display + ")"
	default:
		outName = funcName + "(" + display + ")"
	}
	return funcName, argCol, argExpr, outName, distinct, argQualified, argBare, argQualifier, argSegs, true
}

// aggColFromAwf reconstructs an aggSelectCol from an AggregateWindowedFunction
// context via the shared extractAwfFields helper. Output name matches the
// HAVING resolver's lookup name and the SELECT-list default alias
// ("COUNT(*)", "SUM(v)"). Returns false for unknown aggregate shapes.
func aggColFromAwf(awf *antlrgen.AggregateWindowedFunctionContext) (aggSelectCol, bool) {
	fn, argCol, argExpr, outName, isDistinct, argQual, argBare, argQualifier, argSegs, ok := extractAwfFields(awf)
	if !ok {
		return aggSelectCol{}, false
	}
	var ignore bool
	var limit int
	var orderBy []antlrgen.IExpressionContext
	if fn == "ARRAY_AGG" {
		ignore, limit, orderBy = arrayAggCallParts(awf)
	}
	return aggSelectCol{
		aggCall:         awf,
		aggOrderBy:      orderBy,
		outName:         outName,
		aggIgnoreNulls:  ignore,
		aggLimit:        limit,
		aggFunc:         fn,
		aggArg:          argCol,
		aggExpr:         argExpr,
		aggDistinct:     isDistinct,
		aggArgQualified: argQual,
		aggArgBare:      argBare,
		aggArgQualifier: argQualifier,
		aggArgSegs:      argSegs,
	}, true
}

func containsNestedAggregateInSelectElement(e *antlrgen.SelectExpressionElementContext, argExpr antlrgen.IExpressionContext) bool {
	if argExpr != nil {
		return containsNestedAggregate(argExpr)
	}
	awf := selectElementAwf(e)
	if awf == nil {
		return false
	}
	if fa := awf.FunctionArgs(); fa != nil {
		for _, arg := range fa.AllFunctionArg() {
			if containsNestedAggregate(arg) {
				return true
			}
		}
	}
	if fa := awf.FunctionArg(); fa != nil {
		return containsNestedAggregate(fa)
	}
	return false
}

func hasNestedAggregateInTree(tree antlr.Tree) bool {
	if tree == nil {
		return false
	}
	if agg, ok := tree.(*antlrgen.AggregateFunctionCallContext); ok {
		for i := 0; i < agg.GetChildCount(); i++ {
			if containsNestedAggregate(agg.GetChild(i)) {
				return true
			}
		}
		return false
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		if hasNestedAggregateInTree(tree.GetChild(i)) {
			return true
		}
	}
	return false
}

func containsNestedAggregate(tree antlr.Tree) bool {
	if tree == nil {
		return false
	}
	if _, ok := tree.(*antlrgen.AggregateFunctionCallContext); ok {
		return true
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		if containsNestedAggregate(tree.GetChild(i)) {
			return true
		}
	}
	return false
}

// aggOperandColumnText is a bare column operand's name in the aggregate's
// display name: its segments rendered as aggOperandCanonicalText renders them,
// so a delimited segment that does not read the same bare keeps its quotes and
// COUNT("A.B") is not COUNT(a.b).
func aggOperandColumnText(uids []antlrgen.IUidContext) string {
	parts := make([]string, len(uids))
	for i, u := range uids {
		if text := u.GetText(); strings.HasPrefix(text, `"`) {
			parts[i] = ast.OperandDelimitedIdent(text)
		} else {
			parts[i] = functions.NormalizeIdentifier(text)
		}
	}
	return strings.Join(parts, ".")
}
