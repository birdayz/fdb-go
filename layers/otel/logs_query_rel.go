package otel

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"slices"
	"sort"
	"strings"

	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/layers/otel/otelsql/otelv1pb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"
)

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

// decodeLogRow restores the LogRecord of a LOGS row from its otlp column, a
// detached envelope; the row's identity and time columns must agree with it.
func decodeLogRow(op string, r *otelv1pb.LOGS) (LogRecord, error) {
	bad := func(msg string) (LogRecord, error) { return LogRecord{}, fail("corruption", op, msg) }
	source := r.GetTIME_SOURCE()
	if source != LogTimeEvent && source != LogTimeObserved && source != LogTimeReceiver {
		return bad("unknown log time source")
	}
	effective := r.GetEFFECTIVE_NS()
	if effective < 0 {
		return bad("negative log effective time")
	}
	rl := &logspb.ResourceLogs{}
	if err := proto.Unmarshal(r.GetOTLP(), rl); err != nil {
		return LogRecord{}, typedError("corruption", op, "log otlp decode", err)
	}
	l, err := fromResourceLogs(r.GetEVENT_ID(), effective, source, rl)
	if err != nil {
		return LogRecord{}, err
	}
	if l.TraceID != hexID(r.TRACE_ID) || l.SpanID != hexID(r.SPAN_ID) {
		return bad("log row identity disagrees with its otlp")
	}
	var timed bool
	switch source {
	case LogTimeEvent:
		timed = l.Timestamp == effective && effective != 0
	case LogTimeObserved:
		timed = l.Timestamp == 0 && l.ObservedTimestamp == effective && effective != 0
	default:
		timed = l.Timestamp == 0 && l.ObservedTimestamp == 0
	}
	if !timed {
		return bad("log row effective time disagrees with its otlp")
	}
	return l, nil
}

func hexID(b []byte) string {
	if b == nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// relLogEntry is a log index entry's row identity.
type relLogEntry struct {
	eventID     string
	effective   int64
	trace, span []byte // nil when NULL
	pk          tuple.Tuple
}

// match is the entry as an existential witness.
func (e relLogEntry) match() LogMatch {
	return LogMatch{EventID: e.eventID, Trace: hexID(e.trace), Span: hexID(e.span), Time: e.effective}
}

// rowAgrees reports whether row r is the entry's.
func (e relLogEntry) rowAgrees(r *otelv1pb.LOGS) bool {
	return r.GetEVENT_ID() == e.eventID && r.GetEFFECTIVE_NS() == e.effective && bytes.Equal(r.TRACE_ID, e.trace) && bytes.Equal(r.SPAN_ID, e.span) &&
		(r.TRACE_ID == nil) == (e.trace == nil) && (r.SPAN_ID == nil) == (e.span == nil)
}

// logEntryAt reads (effective_ns, event_id, trace_id, span_id) at column col
// and validates the identities.
func logEntryAt(op string, e *recordlayer.IndexEntry, col int, order [4]int) (relLogEntry, error) {
	bad := func() (relLogEntry, error) {
		return relLogEntry{}, failf("corruption", op, "%s entry is not a log identity", e.Index.Name)
	}
	if len(e.Key) < col+4 {
		return bad()
	}
	at := func(i int) any { return e.Key[col+order[i]] }
	effective, eok := at(0).(int64)
	id, iok := at(1).(string)
	trace, tok := at(2).([]byte)
	span, sok := at(3).([]byte)
	tok = tok && len(trace) == 16 && !zeroID(trace) || at(2) == nil
	sok = sok && len(span) == 8 && !zeroID(span) || at(3) == nil
	if !eok || !iok || !tok || !sok || (trace == nil && span != nil) {
		return bad()
	}
	return relLogEntry{eventID: id, effective: effective, trace: trace, span: span, pk: e.PrimaryKey()}, nil
}

// QueryLogsByTrace returns the logs correlated to traceID in (effective
// time, event ID) order; a nonempty spanID restricts them to that span.
// Identities are case-insensitive.
func (s *relLogStore) QueryLogsByTrace(ctx context.Context, traceID, spanID string) ([]LogRecord, error) {
	const op = "log trace query"
	traceID, spanID = strings.ToLower(traceID), strings.ToLower(spanID)
	if !validIdentity(traceID, 16) || (spanID != "" && !validIdentity(spanID, 8)) {
		return []LogRecord{}, fail("config", op, "expected hex nonzero 16-byte trace and optional 8-byte span identifiers")
	}
	trace, _ := hex.DecodeString(traceID)
	prefix := tuple.Tuple{trace}
	if spanID != "" {
		span, _ := hex.DecodeString(spanID)
		prefix = append(prefix, span)
	}
	var out []LogRecord
	err := s.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		out = nil
		work := s.newWork()
		var entries []relLogEntry
		// LOGS_TRACE: (trace_id, span_id, effective_ns, event_id).
		err := scanIndex(ctx, store, op, logsTraceIndex, recordlayer.TupleRangeAllOf(prefix), false, work, func(e *recordlayer.IndexEntry) (bool, error) {
			en, err := logEntryAt(op, e, 0, [4]int{2, 3, 0, 1})
			if err != nil {
				return false, err
			}
			if !bytes.Equal(en.trace, trace) || (len(prefix) == 2 && !bytes.Equal(en.span, prefix[1].([]byte))) {
				return false, fail("corruption", op, "index returned another trace's log")
			}
			entries = append(entries, en)
			return false, nil
		})
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].effective != entries[j].effective {
				return entries[i].effective < entries[j].effective
			}
			return entries[i].eventID < entries[j].eventID
		})
		logs, err := s.loadEntries(store, op, entries, work, nil)
		out = logs
		return err
	})
	if err != nil {
		return []LogRecord{}, err
	}
	return out, nil
}

// loadEntries loads and decodes the rows of entries in order; a row that
// disagrees with its entry, or is missing, is corruption. holds, when set,
// also decides whether a row is kept (a long-string digest may collide).
func (s *relLogStore) loadEntries(store *recordlayer.FDBRecordStore, op string, entries []relLogEntry, work *queryWork, holds func(*otelv1pb.LOGS) bool) ([]LogRecord, error) {
	out := make([]LogRecord, 0, len(entries))
	pks := make([]tuple.Tuple, len(entries))
	for i, en := range entries {
		pks[i] = en.pk
	}
	err := loadRecords(store, op, pks, work, func(i int, rec *recordlayer.FDBStoredRecord[proto.Message]) error {
		row, err := logRow(op, rec)
		if err != nil {
			return err
		}
		if !entries[i].rowAgrees(row) {
			return fail("corruption", op, "log index entry disagrees with its record")
		}
		if holds != nil && !holds(row) {
			return nil
		}
		l, err := decodeLogRow(op, row)
		if err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

// logRow is a loaded LOGS row; an index entry without one is corruption.
func logRow(op string, rec *recordlayer.FDBStoredRecord[proto.Message]) (*otelv1pb.LOGS, error) {
	if rec == nil {
		return nil, failf("corruption", op, "a log index entry has no %s record", logsRecordType)
	}
	row, ok := rec.Record.(*otelv1pb.LOGS)
	if !ok {
		return nil, failf("ownership", op, "%s record is not the compiled row", logsRecordType)
	}
	return row, nil
}

// relLogAttr is a validated log attribute equality (D1) and the index entries
// that may equal it: those under prefix.
type relLogAttr struct {
	a      Attribute
	index  string
	prefix tuple.Tuple
	// long is the verbatim value of a long string, matched by digest and
	// verified on the record.
	long *string
	// none: no stored log can hold the attribute.
	none bool
}

// newRelLogAttr plans a log attribute equality over the scopes resource,
// scope, log and intrinsic (event_name, LOGS_EVENT).
func newRelLogAttr(op string, a Attribute) (relLogAttr, error) {
	if err := validateRelQueryAttribute(op, a, logAttributeScopes...); err != nil {
		return relLogAttr{}, err
	}
	if a.Scope == LogScopeIntrinsic {
		if a.Key != "event_name" || a.Type != "string" {
			return relLogAttr{a: a, none: true}, nil
		}
		if len(a.Value) > otelsql.MaxIndexedStringBytes {
			return relLogAttr{}, failf("config", op, "event names over %d bytes are not indexed", otelsql.MaxIndexedStringBytes)
		}
		return relLogAttr{a: a, index: logsEventIndex, prefix: tuple.Tuple{a.Value}}, nil
	}
	q, ok := spanAttrQuery(a)
	if !ok {
		return relLogAttr{a: a, none: true}, nil
	}
	var index string
	switch q.index {
	case spansStrAttrIndex:
		index = logsStrAttrIndex
	case spansLongStrIndex:
		index = logsLongStrIndex
	case spansIntAttrIndex:
		index = logsIntAttrIndex
	case spansDoubleAttrIndex:
		index = logsDoubleAttrIndex
	case spansBoolAttrIndex:
		index = logsBoolAttrIndex
	}
	return relLogAttr{a: a, index: index, prefix: tuple.Tuple{a.Scope, a.Key, q.value}, long: q.long}, nil
}

// entry reads an entry's row identity, after the prefix columns.
func (q relLogAttr) entry(op string, e *recordlayer.IndexEntry) (relLogEntry, error) {
	return logEntryAt(op, e, len(q.prefix), [4]int{0, 1, 2, 3})
}

// scanRange is the entries of q effective in w.
func (q relLogAttr) scanRange(w timeWindow) recordlayer.TupleRange {
	if !w.set {
		return recordlayer.TupleRangeAllOf(q.prefix)
	}
	at := func(t int64) tuple.Tuple { return append(slices.Clip(q.prefix), t) }
	return recordlayer.TupleRangeBetween(at(w.lo), at(w.hi))
}

// sameDouble is index equality on DOUBLE_VALUEs: the same bits, any NaN
// matching any NaN as every NaN is stored as otelsql.CanonicalNaN.
func sameDouble(x, y float64) bool {
	return math.Float64bits(x) == math.Float64bits(y) || math.IsNaN(x) && math.IsNaN(y)
}

// holds reports whether row r holds the attribute: what its entry claims,
// verified on the record.
func (q relLogAttr) holds(r *otelv1pb.LOGS) bool {
	a := q.a
	if q.index == logsEventIndex {
		return r.EVENT_NAME != nil && r.GetEVENT_NAME() == a.Value
	}
	is := func(scope, key string) bool { return scope == a.Scope && key == a.Key }
	switch v := q.prefix[2].(type) {
	case string:
		for _, x := range r.GetSTR_ATTRS().GetValues() {
			if is(x.GetSCOPE(), x.GetATTR_KEY()) && x.GetSTR_VALUE() == v {
				return true
			}
		}
	case []byte:
		for _, x := range r.GetLONG_STR_ATTRS().GetValues() {
			if is(x.GetSCOPE(), x.GetATTR_KEY()) && x.GetSTR_VALUE() == *q.long {
				return true
			}
		}
	case int64:
		for _, x := range r.GetINT_ATTRS().GetValues() {
			if is(x.GetSCOPE(), x.GetATTR_KEY()) && x.GetINT_VALUE() == v {
				return true
			}
		}
	case float64:
		for _, x := range r.GetDOUBLE_ATTRS().GetValues() {
			if is(x.GetSCOPE(), x.GetATTR_KEY()) && sameDouble(x.GetDOUBLE_VALUE(), v) {
				return true
			}
		}
	case bool:
		for _, x := range r.GetBOOL_ATTRS().GetValues() {
			if is(x.GetSCOPE(), x.GetATTR_KEY()) && x.GetBOOL_VALUE() == v {
				return true
			}
		}
	}
	return false
}

// QueryLogsByAttribute returns up to limit (0: K) distinct logs whose
// attribute equals a (typed, D1), correlated or not, newest first by
// effective time; equal times emit event IDs descending, index order (D3).
func (s *relLogStore) QueryLogsByAttribute(ctx context.Context, a Attribute, limit int) ([]LogRecord, error) {
	const op = "log attribute query"
	q, err := newRelLogAttr(op, a)
	if err != nil {
		return []LogRecord{}, err
	}
	if limit < 0 {
		return []LogRecord{}, fail("config", op, "limit must not be negative")
	}
	if limit == 0 {
		limit = s.cfg.K
	}
	if q.none {
		return []LogRecord{}, nil
	}
	var out []LogRecord
	err = s.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		out = []LogRecord{}
		work := s.newWork()
		seen := map[string]bool{}
		var batch []relLogEntry
		// flush loads the candidates and keeps those whose rows hold a.
		flush := func() (bool, error) {
			logs, err := s.loadEntries(store, op, batch, work, q.holds)
			if err != nil {
				return false, err
			}
			// Only a long string's digest may name a value the row lacks.
			if q.long == nil && len(logs) != len(batch) {
				return false, fail("corruption", op, "log index entry disagrees with its record")
			}
			out = append(out, logs...)
			batch = batch[:0]
			return len(out) == limit, nil
		}
		err := scanIndex(ctx, store, op, q.index, q.scanRange(timeWindow{}), true, work, func(e *recordlayer.IndexEntry) (bool, error) {
			en, err := q.entry(op, e)
			if err != nil {
				return false, err
			}
			if seen[en.eventID] {
				return false, nil
			}
			seen[en.eventID] = true
			batch = append(batch, en)
			if len(batch) < min(loadRecordsBatch, limit-len(out)) {
				return false, nil
			}
			return flush()
		})
		if err != nil || len(batch) == 0 {
			return err
		}
		_, err = flush()
		return err
	})
	if err != nil {
		return []LogRecord{}, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Existential log clauses
// ---------------------------------------------------------------------------

// logClause scans the correlated logs carrying one typed attribute, newest
// first, as an existential clause: uncorrelated logs witness no trace.
type logClause struct{ attr relLogAttr }

func newLogClause(op string, a Attribute) (logClause, error) {
	attr, err := newRelLogAttr(op, a)
	return logClause{attr}, err
}

func (c logClause) scanWitnesses(ctx context.Context, store *recordlayer.FDBRecordStore, w timeWindow, work *queryWork, visit func(string, LogMatch)) error {
	const op = "trace existential"
	if c.attr.none {
		return nil
	}
	var pending []relLogEntry
	var pks []tuple.Tuple
	// flush verifies a batch of long-string candidates on their rows.
	flush := func() error {
		err := loadRecords(store, op, pks, work, func(i int, rec *recordlayer.FDBStoredRecord[proto.Message]) error {
			row, err := logRow(op, rec)
			if err != nil {
				return err
			}
			if !pending[i].rowAgrees(row) {
				return fail("corruption", op, "log index entry disagrees with its record")
			}
			if c.attr.holds(row) {
				m := pending[i].match()
				visit(m.Trace, m)
			}
			return nil
		})
		pending, pks = pending[:0], pks[:0]
		return err
	}
	seen := map[string]bool{}
	err := scanIndex(ctx, store, op, c.attr.index, c.attr.scanRange(w), true, work, func(e *recordlayer.IndexEntry) (bool, error) {
		en, err := c.attr.entry(op, e)
		if err != nil {
			return false, err
		}
		if en.trace == nil || !w.contains(en.effective) || seen[en.eventID] {
			return false, nil
		}
		seen[en.eventID] = true
		if c.attr.long == nil {
			m := en.match()
			visit(m.Trace, m)
			return false, nil
		}
		pending, pks = append(pending, en), append(pks, en.pk)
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
