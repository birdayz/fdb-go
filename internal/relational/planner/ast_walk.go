package planner

import (
	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
)

// The planner walks expressions with the AST walker. Each call locates the AST
// expression of its context (ast_locator.go) and arms the Resolver with what the
// AST walk reads: the statement's bindings, its token table and a subquery
// planner that hands an AST query back to the ANTLR planner. A context with no
// AST expression, which the corpora never produce, is walked by the ANTLR
// walker, so that no statement the AST cannot yet render stops planning; the
// harness counts every such fallback and fails its floors on any.

// astLocate returns the state and the AST expression of ctx, nil when ctx has
// none.
func astLocate(ctx antlrgen.IExpressionContext) (*astState, ast.Expr) {
	if ctx == nil {
		return nil, nil
	}
	s := astStateOf(ctx)
	if s == nil {
		return nil, nil
	}
	return s, s.exprOf(ctx)
}

// arm gives r what an AST walk of the tree reads. The token table is made only
// if a walk reads it, which is for the spelling of a literal in an error.
func (s *astState) arm(r *expr.Resolver) {
	r.SetBindings(s.table())
	r.SetTokensFunc(s.doc.tokensOf)
	if legacy := r.SubqueryPlanner(); legacy != nil {
		r.SetASTSubqueryPlanner(&astSubqueries{state: s, legacy: legacy})
	} else {
		r.SetASTSubqueryPlanner(nil)
	}
}

// astSubqueries is the AST walker's subquery planner: the ANTLR planner, asked
// for the query context of the AST query.
type astSubqueries struct {
	state  *astState
	legacy expr.SubqueryPlanner
}

func (a *astSubqueries) BuildExists(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	qc, err := a.queryCtx(q)
	if err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	return a.legacy.BuildExists(qc)
}

func (a *astSubqueries) BuildScalar(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	qc, err := a.queryCtx(q)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	return a.legacy.BuildScalar(qc)
}

func (a *astSubqueries) queryCtx(q ast.QueryExpr) (antlrgen.IQueryContext, error) {
	if qc, ok := a.state.queryCtx(q); ok {
		return qc, nil
	}
	return nil, api.NewError(api.ErrCodeInternalError, "a subquery of the AST has no parse tree")
}

func walkPredicate(r *expr.Resolver, ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	s, e := astLocate(ctx)
	if e == nil {
		expr.ObserveFallback(expr.WalkKindPredicate, ctx)
		return r.WalkPredicate(ctx)
	}
	s.arm(r)
	return r.WalkPredicateOf(ctx, e)
}

func walkExpression(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	s, e := astLocate(ctx)
	if e == nil {
		expr.ObserveFallback(expr.WalkKindExpression, ctx)
		return r.WalkExpression(ctx)
	}
	s.arm(r)
	return r.WalkExpressionOf(ctx, e)
}

func walkProjection(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	s, e := astLocate(ctx)
	if e == nil {
		expr.ObserveFallback(expr.WalkKindProjection, ctx)
		return r.WalkExpressionForProjection(ctx)
	}
	s.arm(r)
	return r.WalkExpressionForProjectionOf(ctx, e)
}

func walkMacroBody(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	s, e := astLocate(ctx)
	if e == nil {
		expr.ObserveFallback(expr.WalkKindMacroBody, ctx)
		return r.WalkMacroBody(ctx)
	}
	s.arm(r)
	return r.WalkMacroBodyOf(ctx, e)
}

// The structural guards, answered over the AST where the tree has one. Under a
// test observer the ANTLR guard runs too and the two are compared.

func guardNode(tree antlr.Tree) ast.Node {
	if tree == nil {
		return nil
	}
	if s := astStateOfTree(tree); s != nil {
		return s.nodeOf(tree)
	}
	return nil
}

func containsExistsAtom(tree antlr.Tree) bool {
	n := guardNode(tree)
	if n == nil {
		got := expr.ContainsExistsAtom(tree)
		expr.ObserveGuard("ContainsExistsAtom", tree, false, got, func() any { return got })
		return got
	}
	got := expr.ContainsExistsAtomAST(n)
	expr.ObserveGuard("ContainsExistsAtom", tree, true, got, func() any { return expr.ContainsExistsAtom(tree) })
	return got
}

func whereExistsInScalarPosition(ctx antlrgen.IExpressionContext) bool {
	_, e := astLocate(ctx)
	if e == nil {
		got := expr.WhereExistsInScalarPosition(ctx)
		expr.ObserveGuard("WhereExistsInScalarPosition", ctx, false, got, func() any { return got })
		return got
	}
	got := expr.WhereExistsInScalarPositionAST(e)
	expr.ObserveGuard("WhereExistsInScalarPosition", ctx, true, got, func() any { return expr.WhereExistsInScalarPosition(ctx) })
	return got
}

func rejectWindowedAggregate(tree antlr.Tree) error {
	n := guardNode(tree)
	if n == nil {
		got := expr.RejectWindowedAggregate(tree)
		expr.ObserveGuard("RejectWindowedAggregate", tree, false, got, func() any { return got })
		return got
	}
	got := expr.RejectWindowedAggregateAST(n)
	expr.ObserveGuard("RejectWindowedAggregate", tree, true, got, func() any { return expr.RejectWindowedAggregate(tree) })
	return got
}

func rejectArrayAggOrderBy(tree antlr.Tree) error {
	n := guardNode(tree)
	if n == nil {
		got := expr.RejectArrayAggOrderBy(tree)
		expr.ObserveGuard("RejectArrayAggOrderBy", tree, false, got, func() any { return got })
		return got
	}
	got := expr.RejectArrayAggOrderByAST(n)
	expr.ObserveGuard("RejectArrayAggOrderBy", tree, true, got, func() any { return expr.RejectArrayAggOrderBy(tree) })
	return got
}

// arrayAggOptions is expr.ArrayAggOptions of an ARRAY_AGG call.
func arrayAggOptions(awf *antlrgen.AggregateWindowedFunctionContext) (ignoreNulls bool, limit int, err error) {
	answer := func(ignore bool, limit int, err error) any { return []any{ignore, limit, err} }
	f, _ := guardNode(awf).(*ast.FuncCallExpr)
	if f == nil {
		ignoreNulls, limit, err = expr.ArrayAggOptions(awf)
		expr.ObserveGuard("ArrayAggOptions", awf, false, answer(ignoreNulls, limit, err), func() any { return answer(ignoreNulls, limit, err) })
		return ignoreNulls, limit, err
	}
	ignoreNulls, limit, err = expr.ArrayAggOptionsAST(f)
	expr.ObserveGuard("ArrayAggOptions", awf, true, answer(ignoreNulls, limit, err), func() any { return answer(expr.ArrayAggOptions(awf)) })
	return ignoreNulls, limit, err
}
