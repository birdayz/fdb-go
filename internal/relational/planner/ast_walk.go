package planner

import (
	"errors"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
	api "fdb.dev/internal/relational/relapi"
)

// The planner walks expressions with the AST walker. Each call locates the AST
// expression of its context (ast_locator.go) and arms the Resolver with what the
// walk reads: the statement's bindings, its token table and a subquery planner
// that hands an AST query back to the ANTLR planner. A context with no AST
// expression is an internal error: there is no other walker to ask.

// noASTError is the cause of errNoAST: a parse tree node the locator finds no
// AST node for.
type noASTError struct{ what string }

func (e *noASTError) Error() string { return "no AST node for " + e.what }

// errNoAST is the internal error for a parse tree node the locator finds no AST
// node for.
func errNoAST(what string) error {
	return api.WrapErrorf(&noASTError{what}, api.ErrCodeInternalError,
		"the planner has no AST node: its parse tree and the AST disagree on the text")
}

// internalWalkError is err when it is errNoAST's, and nil otherwise. A best-effort
// path that turns a failed walk into a text fallback returns it: an unlocatable
// context is the planner's own defect, never a shape to decline.
func internalWalkError(err error) error {
	var n *noASTError
	if errors.As(err, &n) {
		return err
	}
	return nil
}

// locate returns the state and the AST expression of ctx, without telling the
// observer when there is none.
func locate(ctx antlrgen.IExpressionContext) (*astState, ast.Expr, error) {
	s := astStateOf(ctx)
	if s == nil {
		return nil, nil, errNoAST("an expression")
	}
	e := s.exprOf(ctx)
	if e == nil {
		return nil, nil, errNoAST("an expression")
	}
	return s, e, nil
}

// astLocate is locate for the walk or guard of kind, which reports a context
// with no AST expression to the observer before it fails it.
func astLocate(kind expr.WalkKind, ctx antlrgen.IExpressionContext) (*astState, ast.Expr, error) {
	s, e, err := locate(ctx)
	if err != nil {
		expr.ReportUnlocated(kind, ctx)
	}
	return s, e, err
}

// arm gives r what an AST walk of the tree reads. The token table is made only
// if a walk reads it, which is for the spelling of a literal in an error.
func (s *astState) arm(r *expr.Resolver) {
	r.SetBindings(s.table())
	r.SetTokensFunc(s.doc.tokensOf)
	if a, ok := r.ASTSubqueryPlanner().(*astSubqueries); ok {
		a.state = s
	}
}

// querySubqueries plans the query of a subquery, which the planner still reads
// from its parse tree.
type querySubqueries interface {
	BuildExists(query antlrgen.IQueryContext) (alias values.CorrelationIdentifier, flowed values.Type, err error)
	BuildScalar(query antlrgen.IQueryContext) (alias values.CorrelationIdentifier, typ values.Type, err error)
}

// setSubqueryPlanner makes r plan subqueries with p, none when p is nil.
func setSubqueryPlanner(r *expr.Resolver, p querySubqueries) {
	if p == nil {
		r.SetASTSubqueryPlanner(nil)
		return
	}
	r.SetASTSubqueryPlanner(&astSubqueries{planner: p})
}

// astSubqueries is the walker's subquery planner: the ANTLR planner, asked for
// the query context of the AST query. state is the statement the walk in
// progress reads, which arm sets.
type astSubqueries struct {
	state   *astState
	planner querySubqueries
}

func (a *astSubqueries) BuildExists(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	qc, err := a.queryCtx(q)
	if err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	return a.planner.BuildExists(qc)
}

func (a *astSubqueries) BuildScalar(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	qc, err := a.queryCtx(q)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	return a.planner.BuildScalar(qc)
}

// queryCtx is the query context of q. A query with none is the planner's own
// defect, reported to the observer and failed as errNoAST, which a best-effort
// path re-raises.
func (a *astSubqueries) queryCtx(q ast.QueryExpr) (antlrgen.IQueryContext, error) {
	if a.state != nil {
		if qc, ok := a.state.queryCtx(q); ok {
			return qc, nil
		}
	}
	expr.ReportUnlocated(expr.WalkKindSubquery, q)
	return nil, errNoAST("a subquery")
}

// isLogicalOperand reports whether the expression is a direct operand of NOT,
// AND or OR.
func isLogicalOperand(e antlrgen.IExpressionContext) bool {
	switch e.GetParent().(type) {
	case *antlrgen.NotExpressionContext, *antlrgen.LogicalExpressionContext:
		return true
	}
	return false
}

// walkPredicateOf walks the AST expression e of ctx. The context says where in
// the statement the expression is, which an AST expression does not know: the
// expression of a WHERE clause may not hold a windowed value, and a direct
// operand of NOT, AND or OR flattens a one-field record in a bare atom.
func walkPredicateOf(r *expr.Resolver, ctx antlrgen.IExpressionContext, e ast.Expr) (predicates.QueryPredicate, error) {
	if _, where := ctx.GetParent().(antlrgen.IWhereExprContext); where {
		return r.WalkWherePredicateAST(e)
	}
	if isLogicalOperand(ctx) {
		return r.WalkOperandPredicateAST(e)
	}
	return r.WalkPredicateAST(e)
}

// astWalker is the lowerer's walk over the statement s belongs to: the clauses
// the binder reads off a block are walked with it, as walkPredicate walks the
// context of one. A clause's walk is armed with the statement's state and
// reported to the observer with the legacy context the clause is paired with.
type astWalker struct{ state *astState }

var _ lower.Walker = astWalker{}

func (w astWalker) Predicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	w.state.arm(r)
	res := r.Observe(expr.WalkKindPredicate, site, e, func() expr.WalkResult {
		p, err := r.WalkPredicateAST(e)
		return expr.WalkResult{Predicate: p, Err: err}
	})
	return res.Predicate, res.Err
}

func (w astWalker) WherePredicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	w.state.arm(r)
	res := r.Observe(expr.WalkKindPredicate, site, e, func() expr.WalkResult {
		p, err := r.WalkWherePredicateAST(e)
		return expr.WalkResult{Predicate: p, Err: err}
	})
	return res.Predicate, res.Err
}

func (w astWalker) Projection(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	w.state.arm(r)
	res := r.Observe(expr.WalkKindProjection, site, e, func() expr.WalkResult {
		v, err := r.WalkExpressionForProjectionAST(e)
		return expr.WalkResult{Value: v, Err: err}
	})
	return res.Value, res.Err
}

func (w astWalker) Expression(r *expr.Resolver, site any, e ast.Expr) (values.Value, error) {
	w.state.arm(r)
	res := r.Observe(expr.WalkKindExpression, site, e, func() expr.WalkResult {
		v, err := r.WalkExpressionAST(e)
		return expr.WalkResult{Value: v, Err: err}
	})
	return res.Value, res.Err
}

func walkPredicate(r *expr.Resolver, ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if ctx == nil {
		return r.WalkPredicateAST(nil)
	}
	s, e, err := astLocate(expr.WalkKindPredicate, ctx)
	if err != nil {
		return nil, err
	}
	s.arm(r)
	res := r.Observe(expr.WalkKindPredicate, ctx, e, func() expr.WalkResult {
		p, err := walkPredicateOf(r, ctx, e)
		return expr.WalkResult{Predicate: p, Err: err}
	})
	return res.Predicate, res.Err
}

// walkValue is the walk of a value over the AST expression of ctx.
func walkValue(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, walk func(ast.Expr) (values.Value, error)) (values.Value, error) {
	if ctx == nil {
		return walk(nil)
	}
	s, e, err := astLocate(kind, ctx)
	if err != nil {
		return nil, err
	}
	s.arm(r)
	res := r.Observe(kind, ctx, e, func() expr.WalkResult {
		v, err := walk(e)
		return expr.WalkResult{Value: v, Err: err}
	})
	return res.Value, res.Err
}

func walkExpression(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValue(r, expr.WalkKindExpression, ctx, r.WalkExpressionAST)
}

func walkProjection(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValue(r, expr.WalkKindProjection, ctx, r.WalkExpressionForProjectionAST)
}

func walkMacroBody(r *expr.Resolver, ctx antlrgen.IExpressionContext) (values.Value, error) {
	return walkValue(r, expr.WalkKindMacroBody, ctx, r.WalkMacroBodyAST)
}

// The structural guards, answered over the AST. A tree with no AST node is an
// internal error.

func guardNode(tree antlr.Tree) (ast.Node, error) {
	if s := astStateOfTree(tree); s != nil {
		if n := s.nodeOf(tree); n != nil {
			return n, nil
		}
	}
	expr.ReportUnlocated(expr.WalkKindGuard, tree)
	return nil, errNoAST("a guarded tree")
}

func containsExistsAtom(tree antlr.Tree) (bool, error) {
	if tree == nil {
		return false, nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return false, err
	}
	return expr.ContainsExistsAtomAST(n), nil
}

func containsSubqueryAtom(tree antlr.Tree) (bool, error) {
	if tree == nil {
		return false, nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return false, err
	}
	return expr.ContainsSubqueryAtomAST(n), nil
}

func whereExistsInScalarPosition(ctx antlrgen.IExpressionContext) (bool, error) {
	if ctx == nil {
		return false, nil
	}
	_, e, err := astLocate(expr.WalkKindGuard, ctx)
	if err != nil {
		return false, err
	}
	return expr.WhereExistsInScalarPositionAST(e), nil
}

func anyWhereExistsInScalarPosition(tree antlr.Tree) (bool, error) {
	if tree == nil {
		return false, nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return false, err
	}
	return expr.AnyWhereExistsInScalarPositionAST(n), nil
}

func rejectWindowedAggregate(tree antlr.Tree) error {
	if tree == nil {
		return nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return err
	}
	return expr.RejectWindowedAggregateAST(n)
}

// rejectAggregateInRowClause is Java's evaluation failure of an aggregate in a
// per-row clause. It runs once planning has succeeded, because Java fails on the
// first row evaluated, after every diagnostic of the plan.
func rejectAggregateInRowClause(tree antlr.Tree) error {
	if tree == nil {
		return nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return err
	}
	return expr.RejectAggregateInRowClauseAST(n)
}

func rejectArrayAggOrderBy(tree antlr.Tree) error {
	if tree == nil {
		return nil
	}
	n, err := guardNode(tree)
	if err != nil {
		return err
	}
	return expr.RejectArrayAggOrderByAST(n)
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
