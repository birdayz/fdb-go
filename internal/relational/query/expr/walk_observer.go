package expr

import (
	"sync/atomic"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
)

// WalkKind names the entry point of an observed walk.
type WalkKind uint8

const (
	// WalkKindPredicate is a predicate walk.
	WalkKindPredicate WalkKind = iota + 1
	// WalkKindExpression is an expression walk.
	WalkKindExpression
	// WalkKindProjection is the walk of a SELECT item.
	WalkKindProjection
	// WalkKindMacroBody is the walk of a macro body.
	WalkKindMacroBody
	// WalkKindGuard is a structural guard the planner answers over the AST, which
	// is no walk but also needs the AST node of its tree.
	WalkKindGuard
	// WalkKindSubquery is the handoff of the query of a subquery to the planner,
	// which needs the parse tree query of the AST query.
	WalkKindSubquery
	// WalkKindBinding is the read of a bound value of a literal or a parameter,
	// which needs the statement's state.
	WalkKindBinding
	// WalkKindBlock is the location of a SELECT block's AST query, and the
	// pairing of its clauses, which need the block's AST.
	WalkKindBlock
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
	case WalkKindGuard:
		return "Guard"
	case WalkKindSubquery:
		return "SubqueryHandoff"
	case WalkKindBinding:
		return "BoundValue"
	case WalkKindBlock:
		return "Block"
	default:
		return "unknown"
	}
}

// Hit is one AST node the AST walker dispatched during an observed walk: its
// family (one of PortedFamilies, or MacroShapeFamily for a macro body's shape)
// and the position it was walked in (predicate, projection or operand; for a
// macro shape, the shape). It is test and harness API: only an observed walk
// makes hits, and the harness floors them.
type Hit struct {
	Family string
	Pos    string
}

// hit reports a dispatched node to the observed walk that traces it. A walk with
// no trace, which is every production walk, pays a nil check.
func (r *Resolver) hit(f astFamily, pos walkPos) {
	if r.trace != nil {
		r.trace(Hit{Family: string(f), Pos: pos.String()})
	}
}

func (p walkPos) String() string {
	switch p {
	case posPredicate:
		return "predicate"
	case posProjection:
		return "projection"
	case posOperand:
		return "operand"
	}
	return "unknown"
}

// WalkResult is what an observed walk returned: Predicate for WalkKindPredicate,
// Value for the others, the error, and the AST nodes the walk dispatched. Sites
// and Pooled are the statement's bindings in force when the walk began: every
// bound site, and those that are statement-pool references. Observe fills Hits,
// Sites and Pooled.
type WalkResult struct {
	Value     values.Value
	Predicate predicates.QueryPredicate
	Err       error
	Hits      []Hit
	Sites     int
	Pooled    int
}

// WalkObserver sees every walk the planner makes with the AST walker, for the
// harness in exprshadow. Site is the planner's handle of the walked
// expression, which the observer reads as the planner's own type.
type WalkObserver struct {
	// Done is told of a walk after it, with the AST expression it walked.
	Done func(kind WalkKind, site any, e ast.Expr, res WalkResult)
	// Aborted is told of a walk that panicked, which Done then never sees.
	Aborted func(kind WalkKind, site any)
	// Unlocated is told of a planner context (the walk's or the guard's kind, and
	// the parse tree as the site) that has no AST node, before the planner fails
	// it as an internal error: no walk follows, so Done never sees it.
	Unlocated func(kind WalkKind, site any)
	// Block is told of each SELECT block the planner located: the block's parse
	// tree node as the site, and the AST query it found for it.
	Block func(site any, q ast.Node)
}

var walkObserver atomic.Pointer[WalkObserver]

// SetWalkObserverForTesting installs o, or removes the observer when o is nil.
// It panics outside a test binary, so no production configuration can turn the
// hook on: a walk then costs one atomic load and a nil check, and nothing else.
func SetWalkObserverForTesting(o *WalkObserver) {
	if !testing.Testing() {
		panic("expr.SetWalkObserverForTesting called outside a test binary")
	}
	walkObserver.Store(o)
}

// ReportUnlocated tells the observer, if one is installed, that the planner found
// no AST node for site. It is the planner's call, made where it fails the context.
func ReportUnlocated(kind WalkKind, site any) {
	if o := walkObserver.Load(); o != nil && o.Unlocated != nil {
		o.Unlocated(kind, site)
	}
}

// ReportBlock tells the observer, if one is installed, that the planner located q
// as the AST query of the SELECT block site.
func ReportBlock(site any, q ast.Node) {
	if o := walkObserver.Load(); o != nil && o.Block != nil {
		o.Block(site, q)
	}
}

// Observe runs walk, the AST walk of e that the planner makes for site, and
// reports it to the observer, if one is installed. The only state it writes on
// the Resolver is the trace, which it puts back when the walk returns, also when
// it panics: a panic is the caller's to recover (the planner's guard turns it
// into an error), which would hide it from the tallies unless it is reported.
func (r *Resolver) Observe(kind WalkKind, site any, e ast.Expr, walk func() WalkResult) WalkResult {
	o := walkObserver.Load()
	if o == nil {
		return walk()
	}
	var res WalkResult
	finished := false
	defer func() {
		if !finished && o.Aborted != nil {
			o.Aborted(kind, site)
		}
	}()
	func() {
		var hits []Hit
		trace := r.trace
		r.trace = func(h Hit) { hits = append(hits, h) }
		defer func() { r.trace = trace }()
		sites, pooled := r.bindings.Counts()
		res = walk()
		res.Hits = hits
		res.Sites, res.Pooled = sites, pooled
	}()
	finished = true
	if o.Done != nil {
		o.Done(kind, site, e, res)
	}
	return res
}
