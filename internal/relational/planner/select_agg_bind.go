// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strconv"
	"sync/atomic"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
)

// The remaining aggregate-name and LIMIT readers bridge from a planner context to its AST.
// The binder itself already computes operand text and harvests calls from its AST nodes.

// aggSite names a reader whose answer the tests hold to the old parse-tree reader's.
type aggSite uint8

const (
	siteLimit aggSite = iota + 1
	siteColumnName
	siteHarvest
	siteOperand
	siteHarvestClassification
)

// aggRead carries the result of the observed site; the oracle never has to repeat a read
// to find out what the planner used. Only the fields for that site are set.
type aggRead struct {
	limit, offset  int64
	text           string
	wrapsAggregate bool
	harvested      []astAggCol
	err            error
}

// aggObserver is nil in production. It lets a test compare the result to the old reader.
var aggObserver atomic.Pointer[func(aggSite, antlr.Tree, aggRead)]

func tapAgg(site aggSite, ctx antlr.Tree, result aggRead) {
	if obs := aggObserver.Load(); obs != nil {
		(*obs)(site, ctx, result)
	}
}

// sourceAST is the text of the statement ctx's expression is in, with the AST expression ctx
// spans.
func sourceAST(kind expr.WalkKind, ctx antlrgen.IExpressionContext) (ast.Expr, astSource, error) {
	s, e, err := astLocate(kind, ctx)
	if err != nil {
		return nil, astSource{}, err
	}
	toks := s.doc.tokensOf()
	if toks == nil {
		return nil, astSource{}, errNoAST("the tokens of a block")
	}
	return e, newASTSource(toks, s.table()), nil
}

// aggOperandTextAST is aggOperandCanonicalText: the name of an aggregate's operand, with a
// constant planned as a pool reference written as @id.
func aggOperandTextAST(ctx antlrgen.IExpressionContext) (string, error) {
	e, src, err := sourceAST(expr.WalkKindBinding, ctx)
	if err != nil {
		return "", err
	}
	return src.operandText(e), nil
}

// columnNameFromCtxAST is columnNameFromExpr: a plain column name, or the output name of an
// aggregate.
func columnNameFromCtxAST(ctx antlrgen.IExpressionContext, context string) (string, error) {
	e, src, err := sourceAST(expr.WalkKindExpression, ctx)
	if err != nil {
		return "", err
	}
	return src.columnNameFromExprAST(e, context)
}

// parseLimitClauseAST is parseLimitClause: the LIMIT and OFFSET of the block, -1 and 0 when
// it has none.
func parseLimitClauseAST(simpleTable *antlrgen.SimpleTableContext) (limit, offset int64, err error) {
	limit = -1
	if simpleTable.LimitClause() == nil {
		return limit, 0, nil
	}
	s := astStateOf(simpleTable)
	var q *ast.SelectQuery
	if s != nil {
		q = s.selectOf(simpleTable)
	}
	if q == nil {
		expr.ReportUnlocated(expr.WalkKindBlock, simpleTable)
		return limit, 0, errNoAST("a block")
	}
	lc, ok := q.Limit()
	if !ok {
		return limit, 0, unpaired(simpleTable.LimitClause())
	}
	bound := s.table()
	if v, ok, e := resolveLimitAST(lc.Limit(), bound); e != nil {
		return limit, offset, e
	} else if ok {
		limit = v
	}
	if v, ok, e := resolveLimitAST(lc.Offset(), bound); e != nil {
		return limit, offset, e
	} else if ok {
		offset = v
	}
	return limit, offset, nil
}

// resolveLimitAST is resolveLimitAtom: one LIMIT or OFFSET operand as an integer. A
// parameter supplies its bound integer, and an unbound one fails here, never becoming the
// absent-limit sentinel; a literal that is not an integer is a hard 42601 syntax error.
func resolveLimitAST(e ast.Expr, bindings *expr.Bindings) (val int64, ok bool, err error) {
	if e == nil {
		return 0, false, nil
	}
	if p, isParam := e.(*ast.ParamExpr); isParam {
		bound, found := bindings.BoundValue(p.Pos().Start.Offset)
		if !found {
			return 0, false, api.NewError(api.ErrCodeUnsupportedQuery, "a query with a planning-time unresolved LIMIT/OFFSET is not supported")
		}
		if c, isConst := bound.(*values.ConstantValue); isConst {
			// A LIMIT literal is unsigned; a negative binding must not reach the no-limit sentinel.
			if n, isInt := c.Value.(int64); isInt && n >= 0 {
				return n, true, nil
			}
		}
		return 0, false, api.NewError(api.ErrCodeSyntaxError, "LIMIT/OFFSET parameter must be a non-negative integer")
	}
	lit, ok := e.(*ast.LiteralExpr)
	if !ok {
		return 0, false, unpaired(e)
	}
	text := lit.NumText()
	v, perr := strconv.ParseInt(text, 10, 64)
	if perr != nil {
		return 0, false, api.NewErrorf(api.ErrCodeSyntaxError,
			"LIMIT/OFFSET value must be an integer literal, got %q", text)
	}
	return v, true, nil
}
