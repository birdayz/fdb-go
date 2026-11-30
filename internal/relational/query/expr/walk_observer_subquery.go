package expr

import (
	"fmt"
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// The subquery calls of an observed walk. The ANTLR walker plans a subquery by
// calling its SubqueryPlanner, which has side effects and mints aliases, so the
// AST walker never plans one: it replays what the observed walk's planner
// answered, and the calls it makes must be the observed ones in the same order.
// Everything here runs on the walking goroutine and is reached only when an
// observer is installed.

// SubqueryCall is one call an observed walk made to its SubqueryPlanner, with
// the answer.
type SubqueryCall struct {
	// Scalar is a BuildScalar call, else BuildExists.
	Scalar bool
	Query  antlrgen.IQueryContext
	Alias  values.CorrelationIdentifier
	// Type is the flowed type of an EXISTS, or the column type of a scalar
	// subquery.
	Type values.Type
	Err  error
	// Pins are the positions the call pinned in the statement's bindings table.
	Pins []int
}

func (c SubqueryCall) name() string {
	if c.Scalar {
		return "BuildScalar"
	}
	return "BuildExists"
}

// subqueryRecorder wraps the SubqueryPlanner of the observed Resolver for the
// length of the walk and keeps its calls.
type subqueryRecorder struct {
	inner SubqueryPlanner
	calls []SubqueryCall
	// pinned reads the statement's pinned set; nil when there is no table.
	pinned func() []int
}

func (s *subqueryRecorder) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	before := s.pins()
	alias, typ, err := s.inner.BuildExists(q)
	s.calls = append(s.calls, SubqueryCall{Query: q, Alias: alias, Type: typ, Err: err, Pins: s.newPins(before)})
	return alias, typ, err
}

func (s *subqueryRecorder) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	before := s.pins()
	alias, typ, err := s.inner.BuildScalar(q)
	s.calls = append(s.calls, SubqueryCall{Scalar: true, Query: q, Alias: alias, Type: typ, Err: err, Pins: s.newPins(before)})
	return alias, typ, err
}

func (s *subqueryRecorder) pins() []int {
	if s.pinned == nil {
		return nil
	}
	return s.pinned()
}

// newPins is what the pinned set holds now and did not hold before.
func (s *subqueryRecorder) newPins(before []int) []int {
	var added []int
	for _, p := range s.pins() {
		if !slices.Contains(before, p) {
			added = append(added, p)
		}
	}
	return added
}

// recordSubqueries puts a recorder around r's SubqueryPlanner, if it has one,
// and returns the function that takes it off. A walk of the same Resolver made
// from inside a planner call is observed on its own, and records the planner
// underneath. A planner installed meanwhile is left as it is.
func (r *Resolver) recordSubqueries(rp *Replay, o *WalkObserver) (restore func()) {
	saved := r.subqueryPlanner
	if saved == nil {
		return func() {}
	}
	inner := saved
	if outer, ok := saved.(*subqueryRecorder); ok {
		inner = outer.inner
	}
	rec := &subqueryRecorder{inner: inner}
	if o.Pinned != nil {
		rec.pinned = func() []int { return o.Pinned(rp.State) }
	}
	rp.recorder = rec
	r.subqueryPlanner = rec
	return func() {
		if r.subqueryPlanner == SubqueryPlanner(rec) {
			r.subqueryPlanner = saved
		}
	}
}

// subqueryReplay is the ASTSubqueryPlanner of a replay: it answers each call
// with the recorded one at the same place in the sequence, and notes the first
// way the AST walk's calls differ from the recorded ones.
type subqueryReplay struct {
	calls   []SubqueryCall
	offsets *TokenOffsets
	// table is the bindings the replay pins into, as the calls did; nil for none.
	table *Bindings
	next  int
	diff  string
}

func (s *subqueryReplay) BuildExists(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return s.take(false, q)
}

func (s *subqueryReplay) BuildScalar(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return s.take(true, q)
}

func (s *subqueryReplay) take(scalar bool, q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	got := SubqueryCall{Scalar: scalar}
	if s.next >= len(s.calls) {
		return s.diverge("AST call #%d is %s, but the walk made %d calls", s.next+1, got.name(), len(s.calls))
	}
	want := s.calls[s.next]
	s.next++
	if want.Scalar != scalar {
		return s.diverge("AST call #%d is %s, the walk's was %s", s.next, got.name(), want.name())
	}
	if s.offsets != nil && q != nil {
		start, end := s.offsets.TokenOffset(want.Query.GetStart()), -1
		if stop := want.Query.GetStop(); stop != nil {
			end = s.offsets.ByteOffset(stop.GetStop() + 1)
		}
		if sp := q.Pos(); sp.Start.Offset != start || sp.End.Offset != end {
			return s.diverge("AST call #%d (%s) is of the query at bytes [%d, %d), the walk's at [%d, %d)",
				s.next, got.name(), sp.Start.Offset, sp.End.Offset, start, end)
		}
	}
	if s.table != nil {
		for _, p := range want.Pins {
			s.table.Pin(p)
		}
	}
	return want.Alias, want.Type, want.Err
}

func (s *subqueryReplay) diverge(format string, args ...any) (values.CorrelationIdentifier, values.Type, error) {
	if s.diff == "" {
		s.diff = fmt.Sprintf(format, args...)
	}
	return values.CorrelationIdentifier{}, nil, fmt.Errorf("subquery replay: %s", s.diff)
}

// mismatch is how the AST walk's calls differ from the recorded ones: the first
// call that is not the recorded one, or the recorded calls it did not make.
func (s *subqueryReplay) mismatch() string {
	if s.diff == "" && s.next < len(s.calls) {
		return fmt.Sprintf("the AST walk made %d of the walk's %d planner calls", s.next, len(s.calls))
	}
	return s.diff
}
