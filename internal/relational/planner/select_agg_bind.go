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

// aggOperandTextAST renders a rewritten operand from its paired AST node.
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
	clause := simpleTable.LimitClause()
	s := astStateOf(simpleTable)
	var q *ast.SelectQuery
	if s != nil {
		q = s.selectOf(simpleTable)
	}
	if q == nil {
		// With no authored paging, block readers own the missing-block diagnostic.
		if clause == nil {
			return limit, 0, nil
		}
		expr.ReportUnlocated(expr.WalkKindBlock, simpleTable)
		return limit, 0, errNoAST("a block")
	}
	lc, ok := q.Limit()
	if clause == nil {
		if ok {
			return limit, 0, unpaired(simpleTable)
		}
		return limit, 0, nil
	}
	if !ok {
		return limit, 0, unpaired(clause)
	}
	limitAtom := clause.GetLimit()
	if limitAtom == nil {
		return limit, 0, unpaired(clause)
	}
	limitNode := lc.Limit()
	if limitNode == nil || pairedExpr(s, limitAtom) != limitNode {
		return limit, 0, unpaired(limitAtom)
	}
	bound := s.table()
	v, err := resolveLimitAST(limitNode, bound)
	if err != nil {
		return limit, 0, err
	}
	limit = v

	// Resolve LIMIT before checking OFFSET so a malformed LIMIT still wins.
	offsetAtom, offsetNode := clause.GetOffset(), lc.Offset()
	if offsetAtom == nil {
		if offsetNode != nil {
			return limit, 0, unpaired(clause)
		}
		return limit, 0, nil
	}
	if offsetNode == nil || pairedExpr(s, offsetAtom) != offsetNode {
		return limit, 0, unpaired(offsetAtom)
	}
	offset, err = resolveLimitAST(offsetNode, bound)
	return limit, offset, err
}

// resolveLimitAST rejects invalid or unbound LIMIT/OFFSET operands instead of
// treating them as absent.
func resolveLimitAST(e ast.Expr, bindings *expr.Bindings) (int64, error) {
	if p, isParam := e.(*ast.ParamExpr); isParam {
		bound, found := bindings.BoundValue(p.Pos().Start.Offset)
		if !found {
			return 0, api.NewError(api.ErrCodeUnsupportedQuery, "a query with a planning-time unresolved LIMIT/OFFSET is not supported")
		}
		if c, isConst := bound.(*values.ConstantValue); isConst {
			// A LIMIT literal is unsigned; a negative binding must not reach the no-limit sentinel.
			if n, isInt := c.Value.(int64); isInt && n >= 0 {
				return n, nil
			}
		}
		return 0, api.NewError(api.ErrCodeSyntaxError, "LIMIT/OFFSET parameter must be a non-negative integer")
	}
	lit, ok := e.(*ast.LiteralExpr)
	if !ok {
		return 0, unpaired(e)
	}
	text := lit.NumText()
	v, perr := strconv.ParseInt(text, 10, 64)
	if perr != nil {
		return 0, api.NewErrorf(api.ErrCodeSyntaxError,
			"LIMIT/OFFSET value must be an integer literal, got %q", text)
	}
	return v, nil
}
