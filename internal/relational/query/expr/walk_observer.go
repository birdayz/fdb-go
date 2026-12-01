package expr

import (
	"sync/atomic"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// WalkKind names the exported entry point of an observed walk.
type WalkKind uint8

const (
	// WalkKindPredicate is Resolver.WalkPredicate.
	WalkKindPredicate WalkKind = iota + 1
	// WalkKindExpression is Resolver.WalkExpression.
	WalkKindExpression
	// WalkKindProjection is Resolver.WalkExpressionForProjection.
	WalkKindProjection
	// WalkKindMacroBody is Resolver.WalkMacroBody.
	WalkKindMacroBody
)

func (k WalkKind) String() string {
	switch k {
	case WalkKindPredicate:
		return "WalkPredicate"
	case WalkKindExpression:
		return "WalkExpression"
	case WalkKindProjection:
		return "WalkExpressionForProjection"
	case WalkKindMacroBody:
		return "WalkMacroBody"
	default:
		return "unknown"
	}
}

// WalkResult is what a walk returned: Predicate for WalkKindPredicate, Value
// for the others, and the error. Replay is set on the result Done receives.
type WalkResult struct {
	Value     values.Value
	Predicate predicates.QueryPredicate
	Err       error
	Replay    *Replay
}

// WalkObserver sees every call of the exported entry points, for the
// differential harness in exprshadow. The walker recurses through the
// unexported walk*Entry functions, never the exported ones, so only calls from
// outside the walk are reported; a walk of a nil context is not reported. The
// only state an observed walk writes on its Resolver is subqueryPlanner, and
// only when it has one: it is wrapped in a recorder when the walk starts and
// put back when the walk returns (also when it panics), on the walking
// goroutine. That is no new hazard: a walk may write the Resolver's
// positional-parameter counter, so a Resolver with a planner is walked by one
// goroutine at a time, and Replay reads none of it. Walks of other Resolvers,
// such as a subquery planner's, are reported when they finish.
//
// Before, when set, runs before the walk and returns state that Done finds in
// res.Replay.State. Done runs after the walk, on the walking goroutine, and
// must not change the result; res.Replay lets it run the AST walker on the
// input of the walk. While the walk runs, the Resolver's subquery planner is
// wrapped in a recorder, which Replay.Run replays to the AST walker.
//
// Pinned, when set, returns the positions the statement's bindings table has
// pinned, for the state Before returned. A planner call pins the constants of the
// query it plans as it goes, and the AST walk that replays the call plans nothing,
// so the recorder notes what each call pins and the replay pins it again.
//
// The planner walks with the AST walker (Resolver.WalkPredicateOf and its
// siblings). DoneAST, when set, is told of each such walk, after it, with the
// AST expression it walked; res.Replay then runs the ANTLR walker on the same
// input (Replay.RunLegacy) to compare. The walk is the same one Before and
// Pinned see, with its subquery planner (the AST walker's) recorded the same way.
type WalkObserver struct {
	Before  func(kind WalkKind, ctx antlrgen.IExpressionContext) any
	Done    func(kind WalkKind, ctx antlrgen.IExpressionContext, res WalkResult)
	DoneAST func(kind WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, res WalkResult)
	// Aborted is told of an AST walk that panicked, which DoneAST then never sees.
	Aborted func(kind WalkKind, ctx antlrgen.IExpressionContext)
	// Fallback is told of a planner walk whose context has no AST expression,
	// which the planner hands to the ANTLR walker (planner/ast_walk.go). The
	// ANTLR walk is then reported to Done like any other, so without this the
	// fallback would count as an ordinary paired call.
	Fallback func(kind WalkKind, ctx antlrgen.IExpressionContext)
	Pinned   func(state any) []int
}

func (o *WalkObserver) before(r *Resolver, kind WalkKind, ctx antlrgen.IExpressionContext) *Replay {
	var state any
	if o.Before != nil {
		state = o.Before(kind, ctx)
	}
	return r.beginReplay(state)
}

var walkObserver atomic.Pointer[WalkObserver]

// SetWalkObserverForTesting installs o, or removes the observer when o is nil.
// It panics outside a test binary, so no production configuration can turn the
// hook on: the walk then costs one atomic load and a nil check, and nothing
// else.
func SetWalkObserverForTesting(o *WalkObserver) {
	if !testing.Testing() {
		panic("expr.SetWalkObserverForTesting called outside a test binary")
	}
	walkObserver.Store(o)
}

// ObserveFallback reports that the planner walks ctx with the ANTLR walker
// because it has no AST expression. It costs one atomic load without an
// observer.
func ObserveFallback(kind WalkKind, ctx antlrgen.IExpressionContext) {
	if o := walkObserver.Load(); o != nil && o.Fallback != nil {
		o.Fallback(kind, ctx)
	}
}

// observeValue runs walk and reports it to o.
func (r *Resolver) observeValue(o *WalkObserver, kind WalkKind, ctx antlrgen.IExpressionContext,
	walk func(antlrgen.IExpressionContext) (values.Value, error),
) (values.Value, error) {
	if ctx == nil {
		return walk(ctx)
	}
	rp := o.before(r, kind, ctx)
	v, err := func() (values.Value, error) {
		defer r.recordSubqueries(rp, o)()
		return walk(ctx)
	}()
	rp.Ordinal = r.nextOrdinal
	o.Done(kind, ctx, WalkResult{Value: v, Err: err, Replay: rp})
	return v, err
}

// observePredicate is observeValue for WalkPredicate.
func (r *Resolver) observePredicate(o *WalkObserver, ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if ctx == nil {
		return r.walkPredicateEntry(ctx)
	}
	rp := o.before(r, WalkKindPredicate, ctx)
	_, rp.where = ctx.GetParent().(antlrgen.IWhereExprContext)
	rp.operand = isLogicalOperand(ctx)
	p, err := func() (predicates.QueryPredicate, error) {
		defer r.recordSubqueries(rp, o)()
		return r.walkPredicateEntry(ctx)
	}()
	rp.Ordinal = r.nextOrdinal
	o.Done(WalkKindPredicate, ctx, WalkResult{Predicate: p, Err: err, Replay: rp})
	return p, err
}
