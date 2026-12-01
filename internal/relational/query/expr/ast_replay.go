package expr

import (
	"fmt"
	"slices"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/semantic"
)

// Hit is one AST node the AST walker dispatched during a replay: its family and
// the position it was walked in.
type Hit struct {
	Family string
	Pos    string
}

// hit reports a dispatched node to the replay that traces the walk. A walk with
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

// Replay is what the differential harness needs to run the AST walker on the
// input of one observed ANTLR walk: the state of the Resolver before it. The
// replay runs on a fresh Resolver over the same analyzer and scope, with the
// positional-parameter counter and the macro parameters the walk started from,
// so the observed Resolver is never touched. The function catalog is the one
// the constructor supplied (an immutable field): the observed Resolver builds
// funcCat lazily, and reading it here would race with that build when tests
// share one Resolver across parallel subtests. When none was supplied the
// replay builds the defaults on demand, as the observed Resolver does.
type Replay struct {
	// State is what WalkObserver.Before returned for the walk.
	State any
	// Ordinal is the Resolver's positional-parameter counter after the walk.
	Ordinal int

	analyzer      *semantic.Analyzer
	scope         *semantic.Scope
	ordinalBefore int
	macroParams   []macroParam
	funcCat       *semantic.FunctionCatalog
	// where is that the observed predicate walk was of a WHERE clause's
	// expression.
	where bool
	// operand is that it was of a direct operand of NOT, AND, OR or XOR.
	operand bool
	// recorder holds the subquery planner calls of the observed walk, nil when
	// it had no planner.
	recorder *subqueryRecorder
	// astRecorder is recorder for an observed AST walk.
	astRecorder *astSubqueryRecorder
	// Hits is the AST nodes an observed AST walk dispatched.
	Hits []Hit
}

// beginReplay snapshots r before a walk.
func (r *Resolver) beginReplay(state any) *Replay {
	return &Replay{
		State: state, analyzer: r.analyzer, scope: r.scope,
		ordinalBefore: r.nextOrdinal, macroParams: slices.Clone(r.macroParams),
		funcCat: r.suppliedFuncCat,
	}
}

// ReplayResult is an AST walk's WalkResult, the counter after it, and the nodes
// it dispatched.
type ReplayResult struct {
	WalkResult
	Ordinal int
	Hits    []Hit
	// SubqueryMismatch is how the AST walk's subquery planner calls differ from
	// the observed walk's, empty when they are the same calls in the same order.
	SubqueryMismatch string
}

// Run walks e, the AST expression of the observed call, with the entry point
// that kind names, on bindings b and the token table of its text. Its subqueries are answered from the observed walk's planner calls, matched
// to the AST's by the byte span of the query in the text offsets converts; with
// no converter they are matched by order alone.
func (p *Replay) Run(kind WalkKind, e ast.Expr, b *Bindings, tokens *ast.Tokens, offsets *TokenOffsets) ReplayResult {
	r := &Resolver{
		analyzer: p.analyzer, scope: p.scope,
		nextOrdinal: p.ordinalBefore, macroParams: slices.Clone(p.macroParams),
		bindings: b, tokens: tokens, funcCat: p.funcCat, suppliedFuncCat: p.funcCat,
	}
	var replayed *subqueryReplay
	if p.recorder != nil {
		replayed = &subqueryReplay{calls: p.recorder.calls, offsets: offsets, table: b}
		r.astSubqueryPlanner = replayed
	}
	var out ReplayResult
	r.trace = func(h Hit) { out.Hits = append(out.Hits, h) }
	switch kind {
	case WalkKindPredicate:
		switch {
		case p.where:
			out.Predicate, out.Err = r.WalkWherePredicateAST(e)
		case p.operand:
			out.Predicate, out.Err = r.WalkOperandPredicateAST(e)
		default:
			out.Predicate, out.Err = r.WalkPredicateAST(e)
		}
	case WalkKindExpression:
		out.Value, out.Err = r.WalkExpressionAST(e)
	case WalkKindProjection:
		out.Value, out.Err = r.WalkExpressionForProjectionAST(e)
	case WalkKindMacroBody:
		out.Value, out.Err = r.WalkMacroBodyAST(e)
	default:
		out.Err = fmt.Errorf("expr replay: unknown walk kind %v", kind)
	}
	out.Ordinal = r.nextOrdinal
	if replayed != nil {
		out.SubqueryMismatch = replayed.mismatch()
	}
	return out
}
