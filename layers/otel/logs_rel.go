package otel

import (
	"bytes"
	"compress/zlib"
	"context"
	"math"
	"math/bits"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/layers/otel/otelsql/otelv1pb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Logs on a tenant store (rfcs/relational-exporter-migration.md §1.6, §3.1,
// §3.2): one LOGS row per event ID, written through the Record Layer with
// standard index maintenance and read by direct scans of the OTEL_V1 log
// indexes, each read one budgeted transaction.

// OTEL_V1 log indexes and their key columns; every entry ends with the row's
// primary key.
const (
	logsRecordType      = "LOGS"
	logsTraceIndex      = "LOGS_TRACE"         // trace_id, span_id, effective_ns, event_id
	logsTimeIndex       = "LOGS_TIME"          // effective_ns, event_id
	logsStrAttrIndex    = "LOGS_STR_ATTR"      // scope, key, value, effective_ns, event_id, trace_id, span_id
	logsLongStrIndex    = "LOGS_LONG_STR_ATTR" // scope, key, digest, effective_ns, event_id, trace_id, span_id
	logsIntAttrIndex    = "LOGS_INT_ATTR"
	logsDoubleAttrIndex = "LOGS_DOUBLE_ATTR"
	logsBoolAttrIndex   = "LOGS_BOOL_ATTR"
	logsEventIndex      = "LOGS_EVENT" // event_name, effective_ns, event_id, trace_id, span_id
)

// The write cost model (§3.1 admission). Costs are native transaction bytes:
// a set is its key three times (mutation and write conflict range) and its
// value plus 69, a clear its key four times plus 70 (relSetCost,
// relClearCost).
const (
	// relLogFixedCost is a log's share of its transaction's store header,
	// index state and existence reads.
	relLogFixedCost = 1024
	// relLogSplitBytes is the Record Layer's split record chunk size.
	relLogSplitBytes = 100_000
	// fdbMaxKeyBytes is FDB's key size limit.
	fdbMaxKeyBytes = 10_000
)

func relSetCost(key, value int) int { return 3*key + value + 69 }
func relClearCost(key int) int      { return 4*key + 70 }

// relRecordClearCost is the native cost of clearing a stored record of
// keyCount record keys, each at most rk bytes, and its version.
func relRecordClearCost(rk, keyCount int) int { return (keyCount+1)*relClearCost(rk) + 2*(2*rk) + 68 }

// relLogIndexes are the LOGS indexes in the order of the relLogTrace ..
// relLogEvent constants.
var relLogIndexes = [...]string{logsTraceIndex, logsTimeIndex, logsStrAttrIndex, logsLongStrIndex, logsIntAttrIndex, logsDoubleAttrIndex, logsBoolAttrIndex, logsEventIndex}

const (
	relLogTrace = iota
	relLogTime
	relLogStr
	relLogLongStr
	relLogInt
	relLogDouble
	relLogBool
	relLogEvent
)

// relLogStore stores and reads logs on a tenant store. ctx carries the
// Exporter's transaction policy and write limiter (withExporterTxns,
// withTxnLimiter), as the relational exporter applies them; lifecycle
// (begin, Shutdown) is the exporter's. Its methods are safe for concurrent use.
type relLogStore struct {
	store *tenantStore
	cfg   ExporterConfig
	// relTable is LOGS, its index spaces in relLogIndexes order.
	relTable
	// zlibLevel is the store serializer's deflate level when it is known,
	// else noZlib: the serialized row is then bounded by its uncompressed size.
	zlibLevel int
}

const noZlib = math.MinInt

// newRelLogStore resolves the LOGS table and indexes of store. cfg supplies
// the batching, K and query budgets, and the record compression the store's
// serializer was built from.
func newRelLogStore(store *tenantStore, cfg ExporterConfig) (*relLogStore, error) {
	table, err := newRelTable(store.ts, "log store", logsRecordType, relLogIndexes[:])
	if err != nil {
		return nil, err
	}
	s := &relLogStore{store: store, cfg: cfg, relTable: table, zlibLevel: noZlib}
	switch {
	case store.ts.Serializer == nil:
		s.zlibLevel = 0 // stored uncompressed
	case cfg.RecordCompression == "zlib-1":
		s.zlibLevel = 1
	case cfg.RecordCompression == "zlib-default":
		s.zlibLevel = recordlayer.DeflaterDefaultCompression
	}
	return s, nil
}

func (s *relLogStore) primaryKey(eventID string) tuple.Tuple { return s.key(eventID) }

func (s *relLogStore) newWork() *queryWork {
	return &queryWork{maxCandidates: s.cfg.MaxCandidates, maxBytes: s.cfg.MaxBytes}
}

// ---------------------------------------------------------------------------
// Write cost
// ---------------------------------------------------------------------------

// packedLen is the tuple encoding length of a key column.
func packedLen(v any) int {
	switch x := v.(type) {
	case nil:
		return 1
	case string:
		return 2 + len(x) + strings.Count(x, "\x00")
	case []byte:
		if x == nil {
			return 1 // a NULL column
		}
		return 2 + len(x) + bytes.Count(x, []byte{0})
	case int64:
		u := uint64(x) //nolint:gosec // the magnitude's bytes, as the tuple encoder counts them
		if x < 0 {
			u = uint64(-x) //nolint:gosec // as above; MinInt64 is 1<<63
		}
		return 1 + (bits.Len64(u)+7)/8
	case float64:
		return 9
	case bool:
		return 1
	}
	return len(tuple.Tuple{v}.Pack())
}

func packedTupleLen(t tuple.Tuple) int {
	n := 0
	for _, v := range t {
		n += packedLen(v)
	}
	return n
}

// indexKeys visits the byte length of every index key the Record Layer
// maintains for row r (OTEL_V1's LOGS indexes, the D11 NULL entries
// included) and reports the longest. Its arithmetic is the template's
// column layout; TestRelLogsRealFDB/index_key_model pins it to the store's
// entries.
func (s *relLogStore) indexKeys(r *otelv1pb.LOGS, pk tuple.Tuple, visit func(key int)) (int, error) {
	longest := 0
	emit := func(i, columns int) error {
		trimmed, err := s.index[i].idx.TrimPrimaryKey(pk)
		if err != nil {
			return err
		}
		n := s.index[i].prefix + columns + packedTupleLen(trimmed)
		longest = max(longest, n)
		visit(n)
		return nil
	}
	eff, ev := packedLen(r.GetEFFECTIVE_NS()), packedLen(r.GetEVENT_ID())
	tr, sp := packedLen(r.TRACE_ID), packedLen(r.SPAN_ID)
	tail := eff + ev + tr + sp
	var name any
	if r.EVENT_NAME != nil {
		name = r.GetEVENT_NAME()
	}
	for _, e := range []struct{ index, columns int }{{relLogTrace, tail}, {relLogTime, eff + ev}, {relLogEvent, packedLen(name) + tail}} {
		if err := emit(e.index, e.columns); err != nil {
			return 0, err
		}
	}
	attr := func(i int, scope, key string, value any) error {
		return emit(i, packedLen(scope)+packedLen(key)+packedLen(value)+tail)
	}
	for _, a := range r.GetSTR_ATTRS().GetValues() {
		if err := attr(relLogStr, a.GetSCOPE(), a.GetATTR_KEY(), a.GetSTR_VALUE()); err != nil {
			return 0, err
		}
	}
	for _, a := range r.GetLONG_STR_ATTRS().GetValues() {
		if err := attr(relLogLongStr, a.GetSCOPE(), a.GetATTR_KEY(), a.GetDIGEST()); err != nil {
			return 0, err
		}
	}
	for _, a := range r.GetINT_ATTRS().GetValues() {
		if err := attr(relLogInt, a.GetSCOPE(), a.GetATTR_KEY(), a.GetINT_VALUE()); err != nil {
			return 0, err
		}
	}
	for _, a := range r.GetDOUBLE_ATTRS().GetValues() {
		if err := attr(relLogDouble, a.GetSCOPE(), a.GetATTR_KEY(), a.GetDOUBLE_VALUE()); err != nil {
			return 0, err
		}
	}
	for _, a := range r.GetBOOL_ATTRS().GetValues() {
		if err := attr(relLogBool, a.GetSCOPE(), a.GetATTR_KEY(), a.GetBOOL_VALUE()); err != nil {
			return 0, err
		}
	}
	return longest, nil
}

// rowBytes bounds the stored bytes of r: its record type union, the
// serializer's prefix and, when exact is set and the store deflates at a known
// level, deflated as the serializer deflates it (only when that is shorter).
func (s *relLogStore) rowBytes(r *otelv1pb.LOGS, exact bool) (int, error) {
	n := proto.Size(r)
	union := 1 + protowire.SizeVarint(uint64(n)) + n //nolint:gosec // a size
	if s.zlibLevel == 0 {
		return union, nil
	}
	const prefix = 1 // the transform prefix varint
	if !exact || s.zlibLevel == noZlib || union <= 5 {
		return prefix + union, nil
	}
	data, err := proto.Marshal(&otelv1pb.RecordTypeUnion{LOGS_0: r})
	if err != nil {
		return 0, wrap("admission", "log encode", err)
	}
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, s.zlibLevel)
	if err != nil {
		return 0, wrap("admission", "log encode", err)
	}
	if _, err := w.Write(data); err != nil {
		return 0, wrap("admission", "log encode", err)
	}
	if err := w.Close(); err != nil {
		return 0, wrap("admission", "log encode", err)
	}
	if buf.Len() >= len(data)-5 {
		return prefix + len(data), nil
	}
	return prefix + 5 + buf.Len(), nil
}

// writeCost is the native cost of saving r as a new row: its record chunks
// and version, its existence read and every index entry. It reports the
// longest key too.
func (s *relLogStore) writeCost(r *otelv1pb.LOGS, pk tuple.Tuple, rowBytes int) (int, int, error) {
	rk := s.recordKeyBytes(pk)
	chunks := 1
	if rowBytes > relLogSplitBytes {
		chunks = (rowBytes + relLogSplitBytes - 1) / relLogSplitBytes
	}
	cost := relLogFixedCost + rowBytes + chunks*relSetCost(rk, 0) + relSetCost(rk, 16) + 2*rk + 24
	longest, err := s.indexKeys(r, pk, func(key int) { cost += relSetCost(key, 0) })
	return cost, max(longest, rk), err
}

// priorCost is the native cost of replacing the stored row old (keyCount
// record keys): clearing its record keys, version and every index entry.
func (s *relLogStore) priorCost(old *otelv1pb.LOGS, pk tuple.Tuple, keyCount int) (int, error) {
	cost := relRecordClearCost(s.recordKeyBytes(pk), keyCount)
	_, err := s.indexKeys(old, pk, func(key int) { cost += relClearCost(key) })
	return cost, err
}

// ---------------------------------------------------------------------------
// Export
// ---------------------------------------------------------------------------

// relPreparedLog is one admitted log: its row and its write cost, without and
// with the clears of the prior image the admission preflight read.
type relPreparedLog struct {
	eventID    string
	pk         tuple.Tuple
	row        *otelv1pb.LOGS
	correlated bool
	logical    int64
	unindexed  int64
	writeCost  int
	cost       int
}

type relLogBatch struct {
	logs []relPreparedLog
	cost int
}

// prepare applies the per-log admission rules (§1.6) and builds the row;
// receiver supplies the fallback time.
func (s *relLogStore) prepare(l LogRecord, receiver int64) (relPreparedLog, error) {
	const op = "log admission"
	if l.original != nil {
		eventID := l.EventID
		l = projectLog(l.original)
		l.EventID = eventID
	}
	if l.Timestamp < 0 || l.ObservedTimestamp < 0 {
		return relPreparedLog{}, fail("admission", op, "timestamps must not be negative")
	}
	if len(l.EventID) > maxLogEventID || !utf8.ValidString(l.EventID) {
		return relPreparedLog{}, failf("admission", op, "event ID must be valid UTF-8 of at most %d bytes", maxLogEventID)
	}
	l.TraceID, l.SpanID = strings.ToLower(l.TraceID), strings.ToLower(l.SpanID)
	if l.TraceID != "" && !validIdentity(l.TraceID, 16) {
		return relPreparedLog{}, fail("admission", op, "trace ID must be 32 hex digits and nonzero")
	}
	if l.SpanID != "" && (l.TraceID == "" || !validIdentity(l.SpanID, 8)) {
		return relPreparedLog{}, fail("admission", op, "span ID must be 16 hex digits, nonzero, with a trace ID")
	}
	switch {
	case l.Timestamp != 0:
		l.EffectiveTime, l.TimeSource = l.Timestamp, LogTimeEvent
	case l.ObservedTimestamp != 0:
		l.EffectiveTime, l.TimeSource = l.ObservedTimestamp, LogTimeObserved
	default:
		l.EffectiveTime, l.TimeSource = receiver, LogTimeReceiver
	}
	rl, err := toResourceLogs(l)
	if err != nil {
		return relPreparedLog{}, err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(rl)
	if err != nil {
		return relPreparedLog{}, wrap("admission", "log encode", err)
	}
	if len(raw) > maxLogRawBytes {
		return relPreparedLog{}, failf("admission", op, "encoded log of %d bytes exceeds %d", len(raw), maxLogRawBytes)
	}
	sl := rl.ScopeLogs[0]
	in := otelsql.Log{
		Resource: rl.Resource, ResourceSchemaURL: rl.SchemaUrl, Scope: sl.Scope, ScopeSchemaURL: sl.SchemaUrl, Log: sl.LogRecords[0],
		EventID: l.EventID, EffectiveNs: l.EffectiveTime, TimeSource: l.TimeSource, OTLP: raw,
	}
	row, err := otelsql.BuildLogCompiled(in)
	if err != nil {
		return relPreparedLog{}, wrap("admission", op, err)
	}
	p := relPreparedLog{eventID: l.EventID, pk: s.primaryKey(l.EventID), row: row, correlated: row.TRACE_ID != nil, logical: int64(len(raw)), unindexed: otelsql.LogProjection(in).Unindexed}
	if err := s.admitCost(&p); err != nil {
		return relPreparedLog{}, err
	}
	return p, nil
}

// admitCost sets p's new-image write cost and refuses it over the
// transaction budget. The uncompressed row bounds the cost; only a row over
// the budget is deflated to its exact size.
func (s *relLogStore) admitCost(p *relPreparedLog) error {
	const op = "log admission"
	for _, exact := range []bool{false, true} {
		n, err := s.rowBytes(p.row, exact)
		if err != nil {
			return err
		}
		cost, longest, err := s.writeCost(p.row, p.pk, n)
		if err != nil {
			return err
		}
		if longest > fdbMaxKeyBytes {
			return failf("admission", op, "a key of %d bytes exceeds %d", longest, fdbMaxKeyBytes)
		}
		p.writeCost, p.cost = cost, cost
		if cost <= maxLogTxnWriteBytes {
			return nil
		}
	}
	return failf("admission", op, "expanded transaction writes of %d bytes exceed %d", p.writeCost, maxLogTxnWriteBytes)
}

// admitPriors reads every log's prior image in one transaction before the
// first write and adds its clears to the log's cost, so a replacement too
// large for one transaction refuses the whole call.
func (s *relLogStore) admitPriors(ctx context.Context, items []relPreparedLog) error {
	const op = "log replacement admission"
	costs := make([]int, len(items))
	err := s.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		return s.loadPriors(store, op, items, func(i int, old *recordlayer.FDBStoredRecord[proto.Message], row *otelv1pb.LOGS) error {
			costs[i] = items[i].writeCost
			if row != nil {
				c, err := s.priorCost(row, items[i].pk, old.KeyCount)
				if err != nil {
					return err
				}
				costs[i] += c
			}
			if costs[i] > maxLogTxnWriteBytes {
				return failf("admission", op, "native transaction cost %d exceeds %d", costs[i], maxLogTxnWriteBytes)
			}
			return nil
		})
	})
	if err == nil {
		for i := range items {
			items[i].cost = costs[i]
		}
	}
	return err
}

// loadPriors loads the stored rows of items (loadStoredRows) and visits each
// (nil when absent).
func (s *relLogStore) loadPriors(store *recordlayer.FDBRecordStore, op string, items []relPreparedLog, visit func(int, *recordlayer.FDBStoredRecord[proto.Message], *otelv1pb.LOGS) error) error {
	pks := make([]tuple.Tuple, len(items))
	for i, it := range items {
		pks[i] = it.pk
	}
	return loadStoredRows(store, op, logsRecordType, pks, visit)
}

func partitionRelLogs(items []relPreparedLog, size int) []relLogBatch {
	var out []relLogBatch
	var cur relLogBatch
	for _, it := range items {
		if len(cur.logs) > 0 && (len(cur.logs) == size || cur.cost+it.cost > logBatchBudget) {
			out = append(out, cur)
			cur = relLogBatch{}
		}
		cur.logs = append(cur.logs, it)
		cur.cost += it.cost
	}
	if len(cur.logs) > 0 {
		out = append(out, cur)
	}
	return out
}

// saveBatch saves a batch's rows in one transaction; the Record Layer
// replaces a prior row atomically and retracts its index entries. The prior
// images are read again first: one grown past the transaction budget since
// admission fails the batch as an operation, after other batches may have
// committed.
func (s *relLogStore) saveBatch(ctx context.Context, batch relLogBatch) (replaced, stored int64, err error) {
	const op = "log batch"
	err = s.store.run(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		replaced, stored = 0, 0
		cost := 0
		err := s.loadPriors(store, op, batch.logs, func(i int, old *recordlayer.FDBStoredRecord[proto.Message], row *otelv1pb.LOGS) error {
			cost += batch.logs[i].writeCost
			if row == nil {
				return nil
			}
			replaced++
			c, err := s.priorCost(row, batch.logs[i].pk, old.KeyCount)
			cost += c
			return err
		})
		if err != nil {
			return err
		}
		if cost > maxLogTxnWriteBytes {
			return failf("operation", op, "prior image changed after admission: native transaction cost %d exceeds %d", cost, maxLogTxnWriteBytes)
		}
		rows := make([]proto.Message, len(batch.logs))
		for i, l := range batch.logs {
			rows[i] = l.row
		}
		saved, err := store.SaveRecordBatch(rows)
		if err != nil {
			return err
		}
		for _, r := range saved {
			stored += int64(r.ValueSize)
		}
		return ctx.Err()
	})
	return replaced, stored, err
}

// ExportLogs admits every log before any write: the per-log rules, the raw
// cap and the write cost of each new image with its prior image's clears.
// Batches then commit independently; a live budget OperationError does not
// undo committed ones. Missing EventIDs get UUIDs outside retries.
func (s *relLogStore) ExportLogs(ctx context.Context, logs []LogRecord) (LogExportStats, error) {
	const op = "log export"
	stats := LogExportStats{EventIDs: make([]string, len(logs))}
	receiver := time.Now().UnixNano()
	var items []relPreparedLog
	position := map[string]int{}
	for i, l := range logs {
		if err := ctx.Err(); err != nil {
			return stats, wrap("canceled", op, err)
		}
		stats.ReceivedLogs++
		if l.EventID == "" {
			id, err := newEventID()
			if err != nil {
				return stats, err
			}
			l.EventID = id
			stats.GeneratedIDs++
		}
		stats.EventIDs[i] = l.EventID
		p, err := s.prepare(l, receiver)
		if err != nil {
			return stats, err
		}
		if at, ok := position[p.eventID]; ok {
			stats.DuplicateLogs++
			items[at] = p
		} else {
			position[p.eventID] = len(items)
			items = append(items, p)
		}
	}
	for _, it := range items {
		stats.UnindexedAttributes += it.unindexed
	}
	if len(items) == 0 {
		return stats, nil
	}
	if err := s.admitPriors(ctx, items); err != nil {
		return stats, err
	}
	batches := partitionRelLogs(items, s.cfg.BatchSize)
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan relLogBatch)
	var mu sync.Mutex
	var firstErr error
	committed := 0
	var workers sync.WaitGroup
	for range min(s.cfg.Workers, len(batches)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for batch := range jobs {
				if workCtx.Err() != nil {
					continue
				}
				replaced, stored, err := s.saveBatch(workCtx, batch)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
				} else {
					committed++
					stats.Batches++
					stats.Replaced += replaced
					stats.StoredBytes += stored
					for _, l := range batch.logs {
						stats.Logs++
						stats.LogicalBytes += l.logical
						if l.correlated {
							stats.Correlated++
						}
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, batch := range batches {
		select {
		case <-workCtx.Done():
			break feed
		case jobs <- batch:
		}
	}
	close(jobs)
	workers.Wait()
	if firstErr != nil {
		return stats, firstErr
	}
	if committed != len(batches) {
		return stats, wrap("canceled", op, ctx.Err())
	}
	return stats, nil
}
