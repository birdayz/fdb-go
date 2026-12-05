package planner

import (
	"strconv"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// The parse-tree readers of an aggregate's name and of a block's LIMIT, which the planner no
// longer calls: it reads the AST (select_agg_bind.go). They stay as the oracle the AST forms
// are compared with (select_agg_oracle_test.go).

// legacyResolveLimitAtom resolves one LIMIT/OFFSET atom to an integer. A decimalLiteral
// that is not a valid integer (0.0, 0L) is a hard 42601 syntax error. A bound driver
// parameter supplies its integer; an unbound one fails here, never becoming the
// absent-limit/zero-offset sentinel on another builder path.
func legacyResolveLimitAtom(atom antlrgen.ILimitClauseAtomContext) (val int64, ok bool, err error) {
	if atom == nil {
		return 0, false, nil
	}
	if pp, isParam := atom.PreparedStatementParameter().(*antlrgen.PreparedStatementParameterContext); isParam && pp != nil {
		if bound, ok := boundValueOf(pp, pp.GetStart()); ok {
			if c, isConst := bound.(*values.ConstantValue); isConst {
				// A LIMIT literal is unsigned; a negative binding must not
				// reach the no-limit sentinel.
				if n, isInt := c.Value.(int64); isInt && n >= 0 {
					return n, true, nil
				}
			}
			return 0, false, api.NewError(api.ErrCodeSyntaxError, "LIMIT/OFFSET parameter must be a non-negative integer")
		}
		return 0, false, api.NewError(api.ErrCodeUnsupportedQuery, "a query with a planning-time unresolved LIMIT/OFFSET is not supported")
	}
	text := atom.GetText()
	v, perr := strconv.ParseInt(text, 10, 64)
	if perr != nil {
		return 0, false, api.NewErrorf(api.ErrCodeSyntaxError,
			"LIMIT/OFFSET value must be an integer literal, got %q", text)
	}
	return v, true, nil
}

// legacyParseLimitClause reads the LIMIT/OFFSET values from simpleTable's clause: -1 and 0
// when absent.
func legacyParseLimitClause(simpleTable *antlrgen.SimpleTableContext) (limit, offset int64, err error) {
	limit = -1
	limitClauseCtx := simpleTable.LimitClause()
	if limitClauseCtx == nil {
		return limit, offset, nil
	}
	if v, ok, e := legacyResolveLimitAtom(limitClauseCtx.GetLimit()); e != nil {
		return limit, offset, e
	} else if ok {
		limit = v
	}
	if v, ok, e := legacyResolveLimitAtom(limitClauseCtx.GetOffset()); e != nil {
		return limit, offset, e
	} else if ok {
		offset = v
	}
	return limit, offset, nil
}

// legacyColumnNameFromExpr extracts a plain column name (or aggregate output name like
// "COUNT(*)") from an IExpressionContext. context is used in error messages.
func legacyColumnNameFromExpr(expr antlrgen.IExpressionContext, context string) (string, error) {
	pred, ok := expr.(*antlrgen.PredicatedExpressionContext)
	if !ok {
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s must be a column name, got %T", context, expr)
	}
	// `b IS TRUE`, `x IN (...)`, `s LIKE 'a%'`, `n BETWEEN 1 AND 10` all parse as
	// PredicatedExpression with both an atom AND a predicate: not plain column references.
	if pred.Predicate() != nil {
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s contains a predicate, not a plain column", context)
	}
	switch a := pred.ExpressionAtom().(type) {
	case *antlrgen.FullColumnNameExpressionAtomContext:
		return functions.FullIdToName(a.FullColumnName().FullId()), nil
	case *antlrgen.FunctionCallExpressionAtomContext:
		// Aggregate function in ORDER BY / HAVING: the canonical output name is the one
		// the aggregate columns are registered under.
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

// boundValueOf returns the value bound at tok, a token of the tree the statement
// binds: the innermost table in force finds it by the token's byte offset.
func boundValueOf(tree antlr.Tree, tok antlr.Token) (values.Value, bool) {
	s := astStateOfTree(tree)
	if s == nil {
		// A tree with no state cannot be bound to anything: reported, and read as
		// unbound as before.
		expr.ReportUnlocated(expr.WalkKindBinding, tree)
		return nil, false
	}
	t := s.table()
	if t == nil {
		return nil, false
	}
	s.mu.Lock()
	off := s.offsets.of(tok)
	s.mu.Unlock()
	if off < 0 {
		return nil, false
	}
	return t.BoundValue(int(off))
}

// arrayAggOptions reads ARRAY_AGG's null treatment (default RESPECT) and
// in-call LIMIT, a literal in [0, Integer.MAX_VALUE].
func arrayAggOptions(awf *antlrgen.AggregateWindowedFunctionContext) (ignoreNulls bool, limit int, err error) {
	limit = values.ArrayAggNoLimit
	if nt, ok := awf.NullTreatmentClause().(*antlrgen.NullTreatmentClauseContext); ok && nt != nil {
		ignoreNulls = nt.IGNORE() != nil
	}
	if lc, ok := awf.AggregateLimitClause().(*antlrgen.AggregateLimitClauseContext); ok && lc != nil {
		if limit, err = expr.ArrayAggLimit(lc.GetLimit().GetText()); err != nil {
			return false, 0, err
		}
	}
	return ignoreNulls, limit, nil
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
		aggOperand:      aggOperandCanonicalText(argExpr),
		aggDistinct:     isDistinct,
		aggArgQualified: argQual,
		aggArgBare:      argBare,
		aggArgQualifier: argQualifier,
		aggArgSegs:      argSegs,
	}, true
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

// aggOperandCanonicalText renders an aggregate's non-bare-column argument into
// the operand segment of that aggregate's public output-column name
// (`SUM(<here>)`). It is the SOLE mint for that segment.
//
// It exists because canonicalTextOf is the wrong tool for a NAME. That helper
// returns the raw source slice, which carries the user's spelling — quotes,
// case and whitespace — and the two repairs applied downstream then destroyed
// the one part of the spelling that is load-bearing. `SUM("qty" * "price")`
// against a table whose columns really are named `qty` and `price` labelled the
// column `SUM("QTY"*"PRICE")`: quotes around names that contain none, and the
// case of both columns folded away. The same query's GROUP BY key labelled
// `qty`, verbatim, in the same row — two naming authorities over one table
// disagreeing about what its columns are called.
//
// So the operand is rendered ONCE, here, at the parse boundary. Every token is
// upper-cased — which is exactly what the downstream fold did, and is why an
// unquoted operand's label does not move — EXCEPT a delimited identifier, which
// contributes its inner text verbatim and without its quotes, because that text
// IS the name. Whitespace is dropped, matching the space-strip this replaces.
//
// Both properties matter and only together: upper-casing alone would keep the
// quotes, and stripping the quotes alone would still fold `"qty"` to `QTY`.
//
// Adjacent tokens that would read as one token once joined get a space between
// them (ast.OperandPiecesFuse): `a IS NULL` is `A IS NULL`, not the text of a
// column named `aisnull`, and the name is how a HAVING/ORDER BY aggregate finds
// the SELECT aggregate it repeats.
func aggOperandCanonicalText(ctx antlr.Tree) string {
	if ctx == nil {
		return ""
	}
	var b strings.Builder
	write := func(s string) {
		if ast.OperandPiecesFuse(b.String(), s) {
			b.WriteByte(' ')
		}
		b.WriteString(s)
	}
	var walk func(t antlr.Tree)
	walk = func(t antlr.Tree) {
		// A literal planned as a pool reference names it, so a reused plan's
		// operand text matches fresh planning of another value.
		switch n := t.(type) {
		case antlrgen.IConstantContext, *antlrgen.PreparedStatementParameterContext:
			if bound, ok := boundValueOf(n, n.(antlr.ParserRuleContext).GetStart()); ok {
				if ref, isRef := bound.(*values.ConstantObjectValue); isRef {
					write("@" + ref.ConstantID)
					return
				}
			}
		}
		if tn, ok := t.(antlr.TerminalNode); ok {
			sym := tn.GetSymbol()
			if sym == nil || sym.GetTokenType() == antlr.TokenEOF {
				return
			}
			switch sym.GetTokenType() {
			case antlrgen.RelationalParserDOUBLE_QUOTE_ID:
				write(ast.OperandDelimitedIdent(sym.GetText()))
				return
			}
			// Only a keyword, punctuation or unquoted identifier folds — the
			// plan-cache text's rule. A literal (string, B64, hex, number) is
			// DATA: the executor keys aggregate slots by this name, so
			// `COUNT(CASE WHEN s='x' …)` and `… s='X' …` must stay distinct.
			if foldsInCacheText(sym.GetTokenType()) {
				write(unicode15.ToUpperString(sym.GetText()))
			} else {
				write(sym.GetText())
			}
			return
		}
		for i := 0; i < t.GetChildCount(); i++ {
			walk(t.GetChild(i))
		}
	}
	walk(ctx)
	return b.String()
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
		// projItems) or wrongly classifying the outer query as an aggregate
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
