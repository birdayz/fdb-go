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

// subqueryCall is one call an observed walk made to its SubqueryPlanner, with
// the answer.
type subqueryCall struct {
	// Scalar is a BuildScalar call, else BuildExists.
	Scalar bool
	// Query is the query of the call to the ANTLR planner, ASTQuery of a call to
	// the AST walker's: whichever walk was observed.
	Query    antlrgen.IQueryContext
	ASTQuery ast.QueryExpr
	Alias    values.CorrelationIdentifier
	// Type is the flowed type of an EXISTS, or the column type of a scalar
	// subquery.
	Type values.Type
	Err  error
	// Pins are the positions the call pinned in the statement's bindings table.
	Pins []int
}

func (c subqueryCall) name() string {
	if c.Scalar {
		return "BuildScalar"
	}
	return "BuildExists"
}

// subqueryRecorder wraps the SubqueryPlanner of the observed Resolver for the
// length of the walk and keeps its calls.
type subqueryRecorder struct {
	inner SubqueryPlanner
	calls []subqueryCall
	// pinned reads the statement's pinned set; nil when there is no table.
	pinned func() []int
}

func (s *subqueryRecorder) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	before := s.pins()
	alias, typ, err := s.inner.BuildExists(q)
	s.calls = append(s.calls, subqueryCall{Query: q, Alias: alias, Type: typ, Err: err, Pins: s.newPins(before)})
	return alias, typ, err
}

func (s *subqueryRecorder) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	before := s.pins()
	alias, typ, err := s.inner.BuildScalar(q)
	s.calls = append(s.calls, subqueryCall{Scalar: true, Query: q, Alias: alias, Type: typ, Err: err, Pins: s.newPins(before)})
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
	calls   []subqueryCall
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
	return s.takeCall(scalar, "AST", func(want subqueryCall) string {
		if s.offsets == nil || q == nil {
			return ""
		}
		start, end := s.ctxSpan(want.Query)
		if sp := q.Pos(); sp.Start.Offset != start || sp.End.Offset != end {
			return fmt.Sprintf("AST call #%d (%s) is of the query at bytes [%d, %d), the walk's at [%d, %d)",
				s.next, want.name(), sp.Start.Offset, sp.End.Offset, start, end)
		}
		return ""
	})
}

// ctxSpan is the byte span of an ANTLR query in the text the replay converts.
func (s *subqueryReplay) ctxSpan(q antlrgen.IQueryContext) (start, end int) {
	start, end = s.offsets.TokenOffset(q.GetStart()), -1
	if stop := q.GetStop(); stop != nil {
		end = s.offsets.ByteOffset(stop.GetStop() + 1)
	}
	return start, end
}

// takeCall answers the next recorded call. who names the walk the replay runs
// ("AST" or "ANTLR"); checkSpan, when it returns text, is how the call differs
// from the recorded one in the query it is of.
func (s *subqueryReplay) takeCall(scalar bool, who string, checkSpan func(want subqueryCall) string) (values.CorrelationIdentifier, values.Type, error) {
	got := subqueryCall{Scalar: scalar}
	if s.next >= len(s.calls) {
		return s.diverge("%s call #%d is %s, but the walk made %d calls", who, s.next+1, got.name(), len(s.calls))
	}
	want := s.calls[s.next]
	s.next++
	if want.Scalar != scalar {
		return s.diverge("%s call #%d is %s, the walk's was %s", who, s.next, got.name(), want.name())
	}
	if msg := checkSpan(want); msg != "" {
		return s.diverge("%s", msg)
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

// astSubqueryRecorder is subqueryRecorder for the AST walker's planner.
type astSubqueryRecorder struct {
	inner  ASTSubqueryPlanner
	calls  []subqueryCall
	pinned func() []int
}

func (s *astSubqueryRecorder) BuildExists(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return s.record(false, q, s.inner.BuildExists)
}

func (s *astSubqueryRecorder) BuildScalar(q ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error) {
	return s.record(true, q, s.inner.BuildScalar)
}

func (s *astSubqueryRecorder) record(scalar bool, q ast.QueryExpr, build func(ast.QueryExpr) (values.CorrelationIdentifier, values.Type, error)) (values.CorrelationIdentifier, values.Type, error) {
	var before []int
	if s.pinned != nil {
		before = s.pinned()
	}
	alias, typ, err := build(q)
	call := subqueryCall{Scalar: scalar, ASTQuery: q, Alias: alias, Type: typ, Err: err}
	if s.pinned != nil {
		for _, p := range s.pinned() {
			if !slices.Contains(before, p) {
				call.Pins = append(call.Pins, p)
			}
		}
	}
	s.calls = append(s.calls, call)
	return alias, typ, err
}

// recordASTSubqueries is recordSubqueries for the AST walker's planner.
func (r *Resolver) recordASTSubqueries(rp *Replay, o *WalkObserver) (restore func()) {
	saved := r.astSubqueryPlanner
	if saved == nil {
		return func() {}
	}
	inner := saved
	if outer, ok := saved.(*astSubqueryRecorder); ok {
		inner = outer.inner
	}
	rec := &astSubqueryRecorder{inner: inner}
	if o.Pinned != nil {
		rec.pinned = func() []int { return o.Pinned(rp.State) }
	}
	rp.astRecorder = rec
	r.astSubqueryPlanner = rec
	return func() {
		if r.astSubqueryPlanner == ASTSubqueryPlanner(rec) {
			r.astSubqueryPlanner = saved
		}
	}
}

// legacySubqueryReplay is the SubqueryPlanner of a replay of the ANTLR walker:
// it answers each call with the AST walk's recorded one at the same place.
type legacySubqueryReplay struct{ subqueryReplay }

func (s *legacySubqueryReplay) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return s.take(false, q)
}

func (s *legacySubqueryReplay) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return s.take(true, q)
}

func (s *legacySubqueryReplay) take(scalar bool, q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	return s.takeCall(scalar, "ANTLR", func(want subqueryCall) string {
		if s.offsets == nil || q == nil || want.ASTQuery == nil {
			return ""
		}
		start, end := s.ctxSpan(q)
		if sp := want.ASTQuery.Pos(); sp.Start.Offset != start || sp.End.Offset != end {
			return fmt.Sprintf("ANTLR call #%d (%s) is of the query at bytes [%d, %d), the walk's at [%d, %d)",
				s.next, want.name(), start, end, sp.Start.Offset, sp.End.Offset)
		}
		return ""
	})
}
