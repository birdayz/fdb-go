package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// The planner's entry points. The planner still walks the ANTLR parse tree to
// find the expressions of a statement, so each call names the expression's
// context and its AST expression, which the planner located (planner/ast_locator.go).
// The AST walker does the walk; the context says where in the statement the
// expression is (a WHERE clause, an operand of NOT, AND or OR), which an AST
// expression does not know, and is what the differential harness replays the
// ANTLR walker on. PR11 removes the context.

// WalkPredicateOf is WalkPredicate over e, the AST expression of ctx.
func (r *Resolver) WalkPredicateOf(ctx antlrgen.IExpressionContext, e ast.Expr) (predicates.QueryPredicate, error) {
	o := walkObserver.Load()
	if o == nil || o.DoneAST == nil {
		return r.walkPredicateOf(ctx, e)
	}
	res := r.observeAST(o, WalkKindPredicate, ctx, e, func(rp *Replay) WalkResult {
		_, rp.where = ctx.GetParent().(antlrgen.IWhereExprContext)
		rp.operand = isLogicalOperand(ctx)
		p, err := r.walkPredicateOf(ctx, e)
		return WalkResult{Predicate: p, Err: err}
	})
	return res.Predicate, res.Err
}

func (r *Resolver) walkPredicateOf(ctx antlrgen.IExpressionContext, e ast.Expr) (predicates.QueryPredicate, error) {
	if _, where := ctx.GetParent().(antlrgen.IWhereExprContext); where {
		return r.WalkWherePredicateAST(e)
	}
	if isLogicalOperand(ctx) {
		return r.WalkOperandPredicateAST(e)
	}
	return r.WalkPredicateAST(e)
}

// WalkExpressionOf is WalkExpression over e, the AST expression of ctx.
func (r *Resolver) WalkExpressionOf(ctx antlrgen.IExpressionContext, e ast.Expr) (values.Value, error) {
	return r.valueOf(WalkKindExpression, ctx, e, r.WalkExpressionAST)
}

// WalkExpressionForProjectionOf is WalkExpressionForProjection over e, the AST
// expression of ctx.
func (r *Resolver) WalkExpressionForProjectionOf(ctx antlrgen.IExpressionContext, e ast.Expr) (values.Value, error) {
	return r.valueOf(WalkKindProjection, ctx, e, r.WalkExpressionForProjectionAST)
}

// WalkMacroBodyOf is WalkMacroBody over e, the AST expression of ctx.
func (r *Resolver) WalkMacroBodyOf(ctx antlrgen.IExpressionContext, e ast.Expr) (values.Value, error) {
	return r.valueOf(WalkKindMacroBody, ctx, e, r.WalkMacroBodyAST)
}

func (r *Resolver) valueOf(kind WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, walk func(ast.Expr) (values.Value, error)) (values.Value, error) {
	o := walkObserver.Load()
	if o == nil || o.DoneAST == nil {
		return walk(e)
	}
	res := r.observeAST(o, kind, ctx, e, func(*Replay) WalkResult {
		v, err := walk(e)
		return WalkResult{Value: v, Err: err}
	})
	return res.Value, res.Err
}

// SubqueryPlanner returns the callback that plans the subqueries of the ANTLR
// walker, nil when there is none.
func (r *Resolver) SubqueryPlanner() SubqueryPlanner { return r.subqueryPlanner }

// observeAST runs an AST walk of the planner and reports it to o, which replays
// the ANTLR walker on its input (Replay.RunLegacy). The only state it writes on
// the Resolver is the trace, and astSubqueryPlanner when the walk has one: they
// are put back when the walk returns, on the walking goroutine, as
// observeValue does for the ANTLR walk.
func (r *Resolver) observeAST(o *WalkObserver, kind WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr,
	walk func(*Replay) WalkResult,
) WalkResult {
	rp := o.before(r, kind, ctx)
	var res WalkResult
	finished := false
	// A panic in the walk is the caller's to recover (the planner's guard turns it
	// into an error), which hides it from the tallies unless it is reported here.
	defer func() {
		if !finished && o.Aborted != nil {
			o.Aborted(kind, ctx)
		}
	}()
	func() {
		var hits []Hit
		trace := r.trace
		r.trace = func(h Hit) { hits = append(hits, h) }
		defer func() { r.trace = trace }()
		defer r.recordASTSubqueries(rp, o)()
		res = walk(rp)
		rp.Ordinal, rp.Hits = r.nextOrdinal, hits
	}()
	finished = true
	res.Replay = rp
	o.DoneAST(kind, ctx, e, res)
	return res
}

// RunLegacy walks ctx with the ANTLR walker on the input of the observed AST
// walk, with the kind's entry point and on bindings b, which the walk pins
// into: a fork of the statement's table, so that it pins none of the statement's
// own. Its subqueries are answered from the AST walk's planner calls, matched
// to the context's by the byte span of the query in the text offsets converts.
func (p *Replay) RunLegacy(kind WalkKind, ctx antlrgen.IExpressionContext, b *Bindings, offsets *TokenOffsets) ReplayResult {
	r := &Resolver{
		analyzer: p.analyzer, scope: p.scope,
		nextOrdinal: p.ordinalBefore, macroParams: append([]macroParam(nil), p.macroParams...),
		bindings: b, funcCat: p.funcCat, suppliedFuncCat: p.funcCat,
	}
	var replayed *legacySubqueryReplay
	if p.astRecorder != nil {
		replayed = &legacySubqueryReplay{subqueryReplay{calls: p.astRecorder.calls, offsets: offsets, table: b}}
		r.subqueryPlanner = replayed
	}
	var out ReplayResult
	switch kind {
	case WalkKindPredicate:
		out.Predicate, out.Err = r.walkPredicateEntry(ctx)
	case WalkKindExpression:
		out.Value, out.Err = r.walkExpressionEntry(ctx)
	case WalkKindProjection:
		out.Value, out.Err = r.walkProjectionEntry(ctx)
	case WalkKindMacroBody:
		out.Value, out.Err = r.walkMacroBodyEntry(ctx)
	}
	out.Ordinal = r.nextOrdinal
	if replayed != nil {
		out.SubqueryMismatch = replayed.mismatch()
	}
	return out
}
