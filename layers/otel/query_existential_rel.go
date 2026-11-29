package otel

import (
	"bytes"
	"context"
	"encoding/hex"
	"sort"

	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ---------------------------------------------------------------------------
// Trace existential
// ---------------------------------------------------------------------------

// witnessScanner scans one existential clause: it visits every witness of
// the clause inside w once, with the hex trace the witness belongs to. Span
// clauses are spanClause; logClauses and messageClauses plan the log and
// message clauses' scanners.
type witnessScanner[W any] interface {
	scanWitnesses(ctx context.Context, store *recordlayer.FDBRecordStore, w timeWindow, work *queryWork, visit func(trace string, witness W)) error
}

// spanClause scans the spans carrying one typed attribute, newest first.
type spanClause struct{ attr relAttr }

func (c spanClause) scanWitnesses(ctx context.Context, store *recordlayer.FDBRecordStore, w timeWindow, work *queryWork, visit func(string, SpanMatch)) error {
	const op = "trace existential"
	rng, _ := spanAttrRange(c.attr.prefix, w, nil)
	var pending []spanSortKey
	var pks []tuple.Tuple
	// flush verifies a batch of long-string candidates on their records.
	flush := func() error {
		held, err := holdLongStrings(store, op, []relAttr{c.attr}, pks, work)
		if err != nil {
			return err
		}
		for i, k := range pending {
			if held[i] {
				m := k.match()
				visit(m.Trace, m)
			}
		}
		pending, pks = pending[:0], pks[:0]
		return nil
	}
	var prev spanSortKey
	err := scanIndex(ctx, store, op, c.attr.q.index, rng, true, work, func(e *recordlayer.IndexEntry) (bool, error) {
		k, err := spanEntryID(op, e)
		if err != nil {
			return false, err
		}
		if !w.contains(k.start) || (bytes.Equal(k.trace, prev.trace) && bytes.Equal(k.span, prev.span)) {
			return false, nil
		}
		prev = k
		if c.attr.q.long == nil {
			m := k.match()
			visit(m.Trace, m)
			return false, nil
		}
		pending, pks = append(pending, k), append(pks, e.PrimaryKey())
		if len(pending) < loadRecordsBatch {
			return false, nil
		}
		return false, flush()
	})
	if err != nil || len(pending) == 0 {
		return err
	}
	return flush()
}

// relWitnesses are one trace's witnesses, per clause of each kind.
type relWitnesses struct {
	spans [][]SpanMatch
	logs  [][]LogMatch
	msgs  [][]MessageSpanHit
}

// traceJoin intersects clauses on trace: joined is nil until the first clause
// is unioned, then holds the traces every clause so far witnessed.
type traceJoin struct {
	spans, logs, msgs int
	joined            map[string]*relWitnesses
}

// entry is trace's witnesses in found, or nil when an earlier clause
// already excluded the trace.
func (j *traceJoin) entry(found map[string]*relWitnesses, trace string) *relWitnesses {
	if j.joined != nil && j.joined[trace] == nil {
		return nil
	}
	tw := found[trace]
	if tw == nil {
		tw = &relWitnesses{spans: make([][]SpanMatch, j.spans), logs: make([][]LogMatch, j.logs), msgs: make([][]MessageSpanHit, j.msgs)}
		found[trace] = tw
	}
	return tw
}

// join keeps the joined traces found also witnessed, with their new
// witnesses, and reports whether any remain.
func (j *traceJoin) join(found map[string]*relWitnesses) bool {
	if j.joined == nil {
		j.joined = found
		return len(found) > 0
	}
	for tr, tw := range j.joined {
		f := found[tr]
		if f == nil {
			delete(j.joined, tr)
			continue
		}
		for i, s := range f.spans {
			if s != nil {
				tw.spans[i] = s
			}
		}
		for i, l := range f.logs {
			if l != nil {
				tw.logs[i] = l
			}
		}
		for i, m := range f.msgs {
			if m != nil {
				tw.msgs[i] = m
			}
		}
	}
	return len(j.joined) > 0
}

// joinClauses unions each clause's complete term inside w, then joins it on
// trace; it reports false once no trace satisfies every clause so far.
func joinClauses[W any](ctx context.Context, store *recordlayer.FDBRecordStore, clauses []witnessScanner[W], w timeWindow, work *queryWork, j *traceJoin, slot func(*relWitnesses) [][]W) (bool, error) {
	for i, c := range clauses {
		found := map[string]*relWitnesses{}
		err := c.scanWitnesses(ctx, store, w, work, func(trace string, witness W) {
			if tw := j.entry(found, trace); tw != nil {
				s := slot(tw)
				s[i] = append(s[i], witness)
			}
		})
		if err != nil {
			return false, err
		}
		if !j.join(found) {
			return false, nil
		}
	}
	return true, nil
}

// hits orders each clause's witnesses newest first and the traces by Latest,
// the newest witness of any clause, desc, then trace desc, cut at limit.
func (j *traceJoin) hits(limit int) []TraceExistentialHit {
	out := []TraceExistentialHit{}
	for tr, tw := range j.joined {
		hit := TraceExistentialHit{Trace: tr, Latest: -1, Witnesses: tw.spans}
		for _, ws := range tw.spans {
			sort.Slice(ws, func(x, y int) bool {
				if ws[x].Start != ws[y].Start {
					return ws[x].Start > ws[y].Start
				}
				return ws[x].ID < ws[y].ID
			})
			hit.Latest = max(hit.Latest, ws[0].Start)
		}
		if len(tw.logs) > 0 {
			hit.LogWitnesses = tw.logs
		}
		for _, ls := range tw.logs {
			sort.Slice(ls, func(x, y int) bool {
				if ls[x].Time != ls[y].Time {
					return ls[x].Time > ls[y].Time
				}
				return ls[x].EventID < ls[y].EventID
			})
			hit.Latest = max(hit.Latest, ls[0].Time)
		}
		if len(tw.msgs) > 0 {
			hit.MessageWitnesses = tw.msgs
		}
		for _, ms := range tw.msgs {
			sort.Slice(ms, func(x, y int) bool {
				a, c := ms[x], ms[y]
				if a.Start != c.Start {
					return a.Start > c.Start
				}
				if a.Span != c.Span {
					return a.Span < c.Span
				}
				if a.AttributeKey != c.AttributeKey {
					return a.AttributeKey < c.AttributeKey
				}
				return a.MessageID < c.MessageID
			})
			hit.Latest = max(hit.Latest, ms[0].Start)
		}
		out = append(out, hit)
	}
	sort.Slice(out, func(x, y int) bool {
		if out[x].Latest != out[y].Latest {
			return out[x].Latest > out[y].Latest
		}
		return out[x].Trace > out[y].Trace
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// logClauses plans the existential log clauses: typed equalities (D1) over
// LOGS_<T>_ATTR, or LOGS_EVENT for intrinsic event_name, whose entries cover
// trace_id and span_id (logs_rel.go).
func (r *SpanReader) logClauses(op string, clauses []Attribute) ([]witnessScanner[LogMatch], error) {
	out := make([]witnessScanner[LogMatch], len(clauses))
	for i, a := range clauses {
		c, err := newLogClause(op, a)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}

// messageClauses plans the existential message clauses: each is a message
// full-text query (messages_query_rel.go) without limit or continuation.
func (r *SpanReader) messageClauses(op string, clauses []MessageFullTextQuery) ([]witnessScanner[MessageSpanHit], error) {
	if len(clauses) == 0 {
		return nil, nil
	}
	if r.cfg.Messages != messagesFullText {
		return nil, fail("config", op, "message clauses need the fulltext message layout")
	}
	out := make([]witnessScanner[MessageSpanHit], len(clauses))
	for i, mq := range clauses {
		if mq.Limit != 0 || len(mq.Continuation) > 0 {
			return nil, fail("config", op, "message clauses take no limit or continuation")
		}
		plan, err := newRelMessageQueryPlan(op, mq, 0)
		if err != nil {
			return nil, err
		}
		out[i] = messageClause{r: r, plan: plan}
	}
	return out, nil
}

// QueryTraceExistential returns the newest traces satisfying every clause,
// each clause witnessed by any of the trace's spans, logs or messages. Each
// clause's complete term inside the window is unioned before the join, so
// witnesses may be different spans.
func (r *SpanReader) QueryTraceExistential(ctx context.Context, q TraceExistentialQuery) (TraceExistentialResult, error) {
	const op = "trace existential"
	empty := func() TraceExistentialResult { return TraceExistentialResult{Hits: []TraceExistentialHit{}} }
	out := empty()
	n := len(q.Clauses) + len(q.LogClauses) + len(q.MessageClauses)
	if n == 0 || n > maxQueryPredicates {
		return out, failf("config", op, "expected 1..%d clauses", maxQueryPredicates)
	}
	spans := make([]witnessScanner[SpanMatch], len(q.Clauses))
	for i, a := range q.Clauses {
		attr, err := newRelAttr(op, a, "resource", "scope", "span")
		if err != nil {
			return out, err
		}
		if err := checkMessageAttributeQuery(op, a, r.cfg.Messages != messagesNone); err != nil {
			return out, err
		}
		spans[i] = spanClause{attr}
	}
	logs, err := r.logClauses(op, q.LogClauses)
	if err != nil {
		return out, err
	}
	msgs, err := r.messageClauses(op, q.MessageClauses)
	if err != nil {
		return out, err
	}
	if q.Limit < 0 {
		return out, fail("config", op, "limit must not be negative")
	}
	limit := q.Limit
	if limit == 0 {
		limit = r.cfg.K
	}
	w, err := newTimeWindow(q.TimeWindow)
	if err != nil {
		return out, err
	}
	work := newQueryWork(r.cfg)
	err = r.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		out, work = empty(), newQueryWork(r.cfg)
		var err error
		if out.ReadVersion, err = store.Context().GetReadVersion(); err != nil {
			return err
		}
		if w.empty {
			return nil
		}
		j := &traceJoin{spans: len(spans), logs: len(logs), msgs: len(msgs)}
		if ok, err := joinClauses(ctx, store, spans, w, work, j, func(tw *relWitnesses) [][]SpanMatch { return tw.spans }); err != nil || !ok {
			return err
		}
		if ok, err := joinClauses(ctx, store, logs, w, work, j, func(tw *relWitnesses) [][]LogMatch { return tw.logs }); err != nil || !ok {
			return err
		}
		if ok, err := joinClauses(ctx, store, msgs, w, work, j, func(tw *relWitnesses) [][]MessageSpanHit { return tw.msgs }); err != nil || !ok {
			return err
		}
		out.Hits = j.hits(limit)
		return nil
	})
	out.Candidates, out.Bytes = work.candidates, work.bytes
	return out, err
}

// ---------------------------------------------------------------------------
// Trace graph
// ---------------------------------------------------------------------------

// TraverseTraceGraph reads every stored span of the trace in one budgeted
// transaction and returns its observed parent adjacency and links, with the
// work it read.
func (r *SpanReader) TraverseTraceGraph(ctx context.Context, traceID string) (TraceGraph, QueryResult, error) {
	const op = "trace graph"
	var work QueryResult
	if !validIdentity(traceID, 16) {
		return TraceGraph{}, work, fail("config", op, "expected lowercase hex nonzero 16-byte trace identifier")
	}
	trace, err := hex.DecodeString(traceID)
	if err != nil {
		return TraceGraph{}, work, wrap("config", op, err)
	}
	var spans []graphSpan
	err = r.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		spans, work = nil, QueryResult{}
		w := newQueryWork(r.cfg)
		defer w.result(&work)
		return scanTraceSpans(ctx, store, op, trace, w, func(m protoreflect.Message, f spanFields) error {
			s, err := graphSpanOf(op, trace, m, f)
			if err != nil {
				return err
			}
			spans = append(spans, s)
			return nil
		})
	})
	if err != nil {
		return TraceGraph{}, work, err
	}
	return buildTraceGraph(traceID, spans), work, nil
}

// graphSpanOf decodes a SPANS record's otlp column, the single-span
// ResourceSpans the exporter stored, for the span's parent and links.
func graphSpanOf(op string, trace []byte, m protoreflect.Message, f spanFields) (graphSpan, error) {
	rs := &tracepb.ResourceSpans{}
	if err := proto.Unmarshal(m.Get(f.otlp).Bytes(), rs); err != nil {
		return graphSpan{}, typedError("corruption", op, "span otlp decode", err)
	}
	if len(rs.ScopeSpans) != 1 || len(rs.ScopeSpans[0].GetSpans()) != 1 || rs.ScopeSpans[0].Spans[0] == nil {
		return graphSpan{}, fail("corruption", op, "span otlp is not a single-span ResourceSpans")
	}
	sp := rs.ScopeSpans[0].Spans[0]
	id, start := m.Get(f.spanID).Bytes(), m.Get(f.start).Int()
	if !bytes.Equal(sp.TraceId, trace) || !bytes.Equal(sp.SpanId, id) || sp.StartTimeUnixNano != uint64(start) {
		return graphSpan{}, fail("corruption", op, "span otlp disagrees with its record")
	}
	return graphSpan{SpanMatch{Trace: hex.EncodeToString(trace), ID: hex.EncodeToString(id), Start: start}, sp}, nil
}
