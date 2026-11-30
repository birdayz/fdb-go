package expr

import (
	"sync/atomic"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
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
// for the others, and the error.
type WalkResult struct {
	Value     values.Value
	Predicate predicates.QueryPredicate
	Err       error
}

// WalkObserver sees every outermost walk through the exported entry points,
// for the differential harness in exprshadow. A walk reached from inside
// another walk of the same Resolver (the walker re-enters its own entry
// points) is not reported, nor is a walk of a nil context. Walks of other
// Resolvers, such as a subquery planner's, are reported when they finish.
//
// Done runs after the walk, on the walking goroutine, and must not change the
// result. Fields that must run before the walk (a snapshot of the Resolver's
// ordinal counter, a recorder around the subquery planner) are added here
// next to Done by the PR that needs them.
type WalkObserver struct {
	Done func(kind WalkKind, ctx antlrgen.IExpressionContext, res WalkResult)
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

// observeValue runs walk and reports it to o unless this Resolver is already
// inside an observed walk.
func (r *Resolver) observeValue(o *WalkObserver, kind WalkKind, ctx antlrgen.IExpressionContext,
	walk func(antlrgen.IExpressionContext) (values.Value, error),
) (values.Value, error) {
	if r.observing || ctx == nil {
		return walk(ctx)
	}
	r.observing = true
	defer func() { r.observing = false }()
	v, err := walk(ctx)
	o.Done(kind, ctx, WalkResult{Value: v, Err: err})
	return v, err
}

// observePredicate is observeValue for WalkPredicate.
func (r *Resolver) observePredicate(o *WalkObserver, ctx antlrgen.IExpressionContext) (predicates.QueryPredicate, error) {
	if r.observing || ctx == nil {
		return r.walkPredicateEntry(ctx)
	}
	r.observing = true
	defer func() { r.observing = false }()
	p, err := r.walkPredicateEntry(ctx)
	o.Done(WalkKindPredicate, ctx, WalkResult{Predicate: p, Err: err})
	return p, err
}
