package expr_test

import (
	"fmt"
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// These tests parse a statement with the ANTLR parser, as the planner does, and
// walk an expression of it with the AST walker: the helpers pair the context
// with its AST expression, and tell the walker where in the statement the
// expression is, as the planner does (planner/ast_walk.go).

// resolverLocks serializes the walks of a resolver that parallel subtests share:
// Observe writes the resolver's trace, and a resolver is walked by one goroutine
// at a time.
var resolverLocks sync.Map // *expr.Resolver -> *sync.Mutex

func observed(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, walk func() expr.WalkResult) expr.WalkResult {
	mu, _ := resolverLocks.LoadOrStore(r, new(sync.Mutex))
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	return r.Observe(kind, ctx, e, walk)
}

// astOf is the AST expression of ctx. It does not touch r: many tests walk with
// one resolver from parallel subtests.
func astOf(_ *expr.Resolver, ctx antlrgen.IExpressionContext) (ast.Expr, error) {
	e, outcome := exprshadow.Pair(ctx)
	if outcome != exprshadow.Paired {
		return nil, fmt.Errorf("no AST expression for %q: %v", ctx.GetText(), outcome)
	}
	return e, nil
}

func isWhereExpr(ctx antlrgen.IExpressionContext) bool {
	_, ok := ctx.GetParent().(antlrgen.IWhereExprContext)
	return ok
}

func isLogicalOperand(ctx antlrgen.IExpressionContext) bool {
	switch ctx.GetParent().(type) {
	case *antlrgen.NotExpressionContext, *antlrgen.LogicalExpressionContext:
		return true
	}
	return false
}

func walkPredicateCtx(r *expr.Resolver, ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if ctx == nil {
		return r.WalkPredicateAST(nil)
	}
	e, err := astOf(r, ctx)
	if err != nil {
		return nil, err
	}
	res := observed(r, expr.WalkKindPredicate, ctx, e, func() expr.WalkResult {
		var p predicates.QueryPredicate
		var err error
		switch {
		case isWhereExpr(ctx):
			p, err = r.WalkWherePredicateAST(e)
		case isLogicalOperand(ctx):
			p, err = r.WalkOperandPredicateAST(e)
		default:
			p, err = r.WalkPredicateAST(e)
		}
		return expr.WalkResult{Predicate: p, Err: err}
	})
	return res.Predicate, res.Err
}

func walkValueCtx(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, walk func(ast.Expr) (values.Value, error)) (values.Value, error) {
	if ctx == nil {
		return walk(nil)
	}
	e, err := astOf(r, ctx)
	if err != nil {
		return nil, err
	}
	res := observed(r, kind, ctx, e, func() expr.WalkResult {
		v, err := walk(e)
		return expr.WalkResult{Value: v, Err: err}
	})
	return res.Value, res.Err
}

func walkExpressionCtx(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValueCtx(r, expr.WalkKindExpression, ctx, r.WalkExpressionAST)
}

func walkExpressionForProjectionCtx(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValueCtx(r, expr.WalkKindProjection, ctx, r.WalkExpressionForProjectionAST)
}

func walkMacroBodyCtx(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValueCtx(r, expr.WalkKindMacroBody, ctx, r.WalkMacroBodyAST)
}
