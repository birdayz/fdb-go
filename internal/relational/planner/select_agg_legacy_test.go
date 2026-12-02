package planner

import (
	"strconv"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	api "fdb.dev/internal/relational/relapi"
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
