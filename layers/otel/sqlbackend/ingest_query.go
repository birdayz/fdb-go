package sqlbackend

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"fdb.dev/layers/otel"
	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/relational/sqldriver"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

type batch struct {
	tenant  int
	spans   []otel.Span
	records []proto.Message
	// rss are the spans' OTLP for the Exporter's write path (otel.SpanWriter).
	rss []*tracepb.ResourceSpans
	// sizes are the spans' logical bytes.
	sizes    []int64
	estimate int
}

// Ingest writes every fixture span into its tenant's store, one transaction
// per batch of at most Batch spans of one tenant (the SpanWriter may commit
// a batch in several). Rows, logical bytes and committed_batches count
// committed spans and transactions only, also when ingest fails.
func (b *Backend) Ingest(ctx context.Context) (otel.Statistics, error) {
	if err := b.create(ctx); err != nil {
		return otel.Statistics{}, err
	}
	compiled := b.opts.Ingest == IngestDirect && b.opts.Rows != RowsDynamic
	// Compiled batch saves are the Exporter's write path, so otelbench
	// measures production code: rows, admission, prefetch, bulk index
	// conflicts, the size guard and the exporter's transaction policy.
	production := compiled && b.cfg.SaveMode == "batch"
	r := &ingestRun{
		b:          b,
		compiled:   compiled,
		production: production,
		stores:     make([]*otelsql.TenantStore, b.cfg.Tenants),
		rows:       make([]*otelsql.SpanRows, b.cfg.Tenants),
		inserts:    make([]*sql.DB, b.cfg.Tenants),
		writers:    make([]*otel.SpanWriter, b.cfg.Tenants),
	}
	defer r.closeInserts()
	if err := r.open(ctx); err != nil {
		return otel.Statistics{}, err
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.cancel = cancel
	jobs := make(chan *batch, b.cfg.Workers)
	var wg sync.WaitGroup
	for w := 0; w < b.cfg.Workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.work(workCtx, jobs)
		}()
	}
	produceErr := r.produce(workCtx, jobs)
	close(jobs)
	wg.Wait()
	stats := r.statistics()
	if produceErr != nil {
		return stats, produceErr
	}
	if r.firstErr != nil {
		return stats, r.firstErr
	}
	if r.count != int64(b.cfg.Count) {
		return stats, otel.NewError("operation", "sqlbackend ingest", "incomplete source population", nil)
	}
	return stats, ctx.Err()
}

// ingestRun is the state Ingest shares with its batch workers and producer.
type ingestRun struct {
	b          *Backend
	compiled   bool
	production bool
	cancel     context.CancelFunc
	stores     []*otelsql.TenantStore
	rows       []*otelsql.SpanRows
	inserts    []*sql.DB
	writers    []*otel.SpanWriter

	mu                      sync.Mutex
	firstErr                error
	count, batches, logical int64
}

// open opens every tenant's store, row builder and (per the ingest mode)
// SpanWriter or insert connection.
func (r *ingestRun) open(ctx context.Context) error {
	b := r.b
	for t := range r.stores {
		var err error
		open := otelsql.OpenTenantStore
		if r.compiled {
			open = otelsql.OpenTenantStoreCompiled
		}
		if r.stores[t], err = open(ctx, b.db, b.dbPath, tenantSchema(t), b.writeSer); err != nil {
			return err
		}
		if r.rows[t], err = otelsql.NewSpanRows(r.stores[t].MetaData); err != nil {
			return err
		}
		if r.production {
			r.writers[t] = otel.NewSpanWriter(b.db, r.stores[t], otel.SpanWriterOptions{
				BatchSize: b.cfg.Batch, Workers: 1, BulkIndexConflicts: b.cfg.BulkIndexConflicts,
				TransactionTimeout: otel.DefaultExporterConfig().TransactionTimeout,
			})
		}
		if b.opts.Ingest == IngestInsert {
			if r.inserts[t], err = b.openDB(tenantSchema(t)); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeInserts closes the opened insert connections, last opened first.
func (r *ingestRun) closeInserts() {
	for t := len(r.inserts) - 1; t >= 0; t-- {
		if r.inserts[t] != nil {
			r.inserts[t].Close()
		}
	}
}

// work commits batches from jobs and folds their outcome into the run.
func (r *ingestRun) work(workCtx context.Context, jobs <-chan *batch) {
	for bt := range jobs {
		done, txns, err := r.commit(workCtx, bt)
		r.mu.Lock()
		if err != nil && r.firstErr == nil {
			r.firstErr = err
			r.cancel()
		}
		r.count += done
		r.batches += txns
		for _, n := range bt.sizes[:done] {
			r.logical += n
		}
		r.mu.Unlock()
	}
}

// commit writes one batch by the ingest mode; done and txns are its
// committed spans and transactions.
func (r *ingestRun) commit(workCtx context.Context, bt *batch) (done, txns int64, err error) {
	b := r.b
	// done and txns are the batch's committed spans and
	// transactions. The SpanWriter commits its own partition of
	// the batch in order on one worker, so a failed Write's
	// committed spans are a prefix; the other saves commit the
	// batch in one transaction or not at all.
	switch {
	case b.opts.Ingest == IngestInsert:
		err = b.insertBatch(workCtx, r.inserts[bt.tenant], bt)
	case r.production:
		var st otel.ExportStats
		st, err = b.spanWrite(r.writers[bt.tenant], workCtx, bt.rss)
		done, txns = st.Spans, st.Batches
	default:
		err = b.save(workCtx, r.stores[bt.tenant], bt)
	}
	if err == nil && !r.production {
		done, txns = int64(len(bt.spans)), 1
	}
	return done, txns, err
}

// send queues bt for the workers; it reports false once workCtx is done.
func (r *ingestRun) send(workCtx context.Context, jobs chan<- *batch, bt *batch) bool {
	select {
	case jobs <- bt:
		return true
	case <-workCtx.Done():
		return false
	}
}

// produce generates the fixture spans into per-tenant batches and sends them
// to jobs; it returns the first generation error.
func (r *ingestRun) produce(workCtx context.Context, jobs chan<- *batch) error {
	b := r.b
	var produceErr error
	pending := make([]*batch, b.cfg.Tenants)
produce:
	for i := 0; i < b.cfg.Count; i++ {
		s := otel.Generate(b.cfg, i)
		cost := 2048
		for _, a := range s.Attributes {
			cost += 2 * (len(a.Key) + len(a.Value) + 256)
		}
		bt := pending[s.Tenant]
		if bt != nil && (len(bt.spans) == b.cfg.Batch || bt.estimate+cost > 300000) {
			if !r.send(workCtx, jobs, bt) {
				break produce
			}
			bt = nil
		}
		if bt == nil {
			bt = &batch{tenant: s.Tenant}
			pending[s.Tenant] = bt
		}
		wire, err := json.Marshal(s)
		if err != nil {
			produceErr = err
			break
		}
		bt.spans = append(bt.spans, s)
		bt.sizes = append(bt.sizes, int64(len(wire)))
		bt.estimate += cost
		if r.production {
			rs, _, err := otel.FixtureOTLP(s)
			if err != nil {
				produceErr = err
				break
			}
			bt.rss = append(bt.rss, rs)
		} else if b.opts.Ingest == IngestDirect {
			m, err := buildRow(r.rows[s.Tenant], r.compiled, s)
			if err != nil {
				produceErr = err
				break
			}
			bt.records = append(bt.records, m)
		}
	}
	for _, bt := range pending {
		if bt != nil && len(bt.spans) > 0 && produceErr == nil && !r.send(workCtx, jobs, bt) {
			break
		}
	}
	return produceErr
}

// statistics reports the committed rows, logical bytes and batches.
func (r *ingestRun) statistics() otel.Statistics {
	b := r.b
	return otel.Statistics{Rows: r.count, Attributes: r.count * int64(b.cfg.Attributes), LogicalPayloadBytes: r.logical, Details: map[string]string{
		"ingest":             "OTEL_V1 tenant schema stores; " + b.opts.Ingest,
		"write_path":         map[bool]string{true: "otel.SpanWriter", false: "sqlbackend"}[r.production],
		"committed_batches":  strconv.FormatInt(r.batches, 10),
		"save_mode":          b.cfg.SaveMode,
		"workers":            strconv.Itoa(b.cfg.Workers),
		"record_compression": b.effectiveCompression(),
	}}
}

func buildRow(r *otelsql.SpanRows, compiled bool, s otel.Span) (proto.Message, error) {
	rs, wire, err := otel.FixtureOTLP(s)
	if err != nil {
		return nil, err
	}
	ss := rs.ScopeSpans[0]
	span := otelsql.Span{Resource: rs.Resource, ResourceSchemaURL: rs.SchemaUrl, Scope: ss.Scope, ScopeSchemaURL: ss.SchemaUrl, Span: ss.Spans[0], OTLP: wire}
	if compiled {
		return otelsql.BuildCompiled(span)
	}
	return r.Build(span)
}

func (b *Backend) saveBatch(ctx context.Context, ts *otelsql.TenantStore, bt *batch) error {
	_, err := b.db.Run(ctx, func(rc *recordlayer.FDBRecordContext) (any, error) {
		builder := ts.Builder(rc)
		var prefetch *recordlayer.RecordBatchPrefetch
		if b.cfg.SaveMode == "batch" {
			prefetch = builder.PrefetchRecordBatch(bt.records)
		}
		store, err := builder.Open()
		if err != nil {
			return nil, err
		}
		if prefetch != nil {
			if err := prefetch.Wait(); err != nil {
				return nil, err
			}
		}
		switch b.cfg.SaveMode {
		case "batch":
			_, err = store.SaveRecordBatch(bt.records)
		case "pipelined":
			_, err = store.SaveRecordsPipelined(bt.records, recordlayer.RecordExistenceCheckNone)
		default:
			for _, m := range bt.records {
				if _, err = store.SaveRecord(m); err != nil {
					break
				}
			}
		}
		return nil, err
	})
	return err
}

// insertBatch is one multi-row INSERT of the batch, columns as buildRow sets them.
func (b *Backend) insertBatch(ctx context.Context, db *sql.DB, bt *batch) error {
	var sb strings.Builder
	sb.WriteString("INSERT INTO spans (trace_id, span_id, flags, name, kind, start_ns, end_ns, scope_name, scope_version, " +
		"resource_schema_url, scope_schema_url, dropped_attributes, dropped_events, dropped_links, str_attrs, int_attrs, otlp) VALUES ")
	for i, s := range bt.spans {
		_, wire, err := otel.FixtureOTLP(s)
		if err != nil {
			return err
		}
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "(X'%s', X'%s', 0, 'immutable-fixture', 0, %d, %d, 'otelbench', '2', 'otelbench-resource-v2', 'otelbench-scope-v2', 0, 0, 0, ",
			s.Trace, s.ID, s.Start, s.Start+1000)
		var strs, ints []string
		for _, a := range s.Attributes {
			switch a.Type {
			case "string":
				strs = append(strs, fmt.Sprintf("(%s, %s, %s)", quote(a.Scope), quote(a.Key), quote(a.Value)))
			case "int":
				ints = append(ints, fmt.Sprintf("(%s, %s, %s)", quote(a.Scope), quote(a.Key), a.Value))
			}
		}
		sb.WriteString(arrayLiteral(strs))
		sb.WriteString(", ")
		sb.WriteString(arrayLiteral(ints))
		sb.WriteString(", X'")
		sb.WriteString(hex.EncodeToString(wire))
		sb.WriteString("')")
	}
	_, err := db.ExecContext(ctx, sb.String())
	return err
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func arrayLiteral(elems []string) string {
	if len(elems) == 0 {
		return "NULL"
	}
	return "[" + strings.Join(elems, ", ") + "]"
}

const (
	// attrQuery and timeQuery are top-K bases: topTraces appends the keyset
	// bound, the newest-first order and the batch LIMIT.
	attrQuery = "SELECT s.trace_id, s.start_ns FROM spans AS s WHERE EXISTS (SELECT 1 FROM s.%s AS a " +
		"WHERE a.scope = ? AND a.attr_key = ? AND a.%s = ?)"
	traceQuery = "SELECT span_id, start_ns FROM spans WHERE trace_id = ?"
	spanQuery  = "SELECT trace_id, span_id, start_ns FROM spans WHERE span_id = ?"
	timeQuery  = "SELECT s.trace_id, s.start_ns FROM spans AS s WHERE s.start_ns >= ? AND s.start_ns < ?"
)

// Query returns the newest K distinct traces with a span carrying a.
func (b *Backend) Query(ctx context.Context, a otel.Attribute) (otel.QueryResult, error) {
	b.countQuery()
	if b.opts.Query == QueryDirect {
		return b.directQuery(ctx, a)
	}
	var q string
	var v any
	switch a.Type {
	case "string":
		if len(a.Value) > otelsql.MaxIndexedStringBytes {
			return otel.QueryResult{}, otel.NewError("config", "sqlbackend query", "long string attributes are not supported by the fixture", nil)
		}
		q, v = fmt.Sprintf(attrQuery, "str_attrs", "str_value"), a.Value
	case "int":
		n, err := strconv.ParseInt(a.Value, 10, 64)
		if err != nil {
			// No stored integer equals a non-integer literal.
			return otel.QueryResult{Hits: []otel.Hit{}}, nil
		}
		q, v = fmt.Sprintf(attrQuery, "int_attrs", "int_value"), n
	default:
		return otel.QueryResult{Hits: []otel.Hit{}}, nil
	}
	return b.topTraces(ctx, q, a.Scope, a.Key, v)
}

// Time returns the newest K distinct traces with a span starting in r.
func (b *Backend) Time(ctx context.Context, r otel.TimeRange) (otel.QueryResult, error) {
	b.countQuery()
	if err := r.Validate(); err != nil {
		return otel.QueryResult{}, err
	}
	if b.opts.Query == QueryDirect {
		return b.directTime(ctx, r)
	}
	return b.topTraces(ctx, timeQuery, r.Start, r.End)
}

// topTraces reads base's rows newest-first (start desc, then index order) and
// keeps each trace's first, until K distinct traces. It reads in batches of
// K, 2K, 4K, ... rows: a statement's page is read whole before its first row is
// returned, and a top-K reader usually needs far fewer rows than an unbounded
// page. A later batch resumes at the last start read, inclusive (rows sharing
// it are read again; their traces are already seen), and a batch whose rows
// all share that start doubles the next one, so every batch advances.
func (b *Backend) topTraces(ctx context.Context, base string, args ...any) (otel.QueryResult, error) {
	out := otel.QueryResult{Hits: []otel.Hit{}}
	seen := map[string]bool{}
	limit := b.cfg.K
	var upper *int64
	for {
		q, qargs := base, args
		if upper != nil {
			q, qargs = base+" AND s.start_ns <= ?", append(append([]any(nil), args...), *upper)
		}
		q += " ORDER BY s.start_ns DESC LIMIT " + strconv.Itoa(limit)
		if upper == nil {
			b.explain(ctx, q, qargs...)
		}
		n, last, err := b.topBatch(ctx, q, qargs, seen, &out)
		if err != nil || len(out.Hits) == b.cfg.K || n < limit {
			b.lastWork = out
			return out, err
		}
		if out.Candidates > b.cfg.MaxCandidates {
			b.lastWork = out
			return out, otel.NewError("budget", "sqlbackend query", fmt.Sprintf("top-K read %d candidates, budget %d", out.Candidates, b.cfg.MaxCandidates), nil)
		}
		upper = &last
		limit *= 2
	}
}

// topBatch reads one batch into out; n is its row count and last the start
// of its last row.
func (b *Backend) topBatch(ctx context.Context, q string, args []any, seen map[string]bool, out *otel.QueryResult) (n int, last int64, err error) {
	rs, err := b.q.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, 0, err
	}
	defer rs.Close()
	for len(out.Hits) < b.cfg.K && rs.Next() {
		var trace []byte
		if err := rs.Scan(&trace, &last); err != nil {
			return n, last, err
		}
		n++
		out.Candidates++
		out.Bytes += int64(len(trace) + 8)
		t := hex.EncodeToString(trace)
		if !seen[t] {
			seen[t] = true
			out.Hits = append(out.Hits, otel.Hit{Trace: t, Latest: last})
		}
	}
	return n, last, rs.Err()
}

// Trace returns a trace's spans by (start, span).
func (b *Backend) Trace(ctx context.Context, trace string) ([]otel.SpanHit, error) {
	b.countQuery()
	if b.opts.Query == QueryDirect {
		return b.directTrace(ctx, trace)
	}
	id, err := hex.DecodeString(trace)
	if err != nil {
		return nil, err
	}
	b.explain(ctx, traceQuery, id)
	rs, err := b.q.QueryContext(ctx, traceQuery, id)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []otel.SpanHit{}
	work := otel.QueryResult{}
	for rs.Next() {
		var span []byte
		var start int64
		if err := rs.Scan(&span, &start); err != nil {
			return nil, err
		}
		work.Candidates++
		work.Bytes += int64(len(span) + 8)
		out = append(out, otel.SpanHit{ID: hex.EncodeToString(span), Start: start})
	}
	sortSpanHits(out)
	b.lastWork = work
	return out, rs.Err()
}

// sortSpanHits orders a trace's spans by (start, span), as the oracle does.
func sortSpanHits(out []otel.SpanHit) {
	sort.Slice(out, func(i, j int) bool {
		return out[i].Start < out[j].Start || (out[i].Start == out[j].Start && out[i].ID < out[j].ID)
	})
}

// Span returns every span with the identity.
func (b *Backend) Span(ctx context.Context, span string) ([]otel.SpanMatch, error) {
	b.countQuery()
	if b.opts.Query == QueryDirect {
		return b.directSpan(ctx, span)
	}
	id, err := hex.DecodeString(span)
	if err != nil {
		return nil, err
	}
	b.explain(ctx, spanQuery, id)
	rs, err := b.q.QueryContext(ctx, spanQuery, id)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []otel.SpanMatch{}
	work := otel.QueryResult{}
	for rs.Next() {
		var trace, sp []byte
		var start int64
		if err := rs.Scan(&trace, &sp, &start); err != nil {
			return nil, err
		}
		work.Candidates++
		work.Bytes += int64(len(trace) + len(sp) + 8)
		out = append(out, otel.SpanMatch{Trace: hex.EncodeToString(trace), ID: hex.EncodeToString(sp), Start: start})
	}
	b.lastWork = work
	return out, rs.Err()
}

// Audit counts each tenant's rows.
func (b *Backend) Audit(ctx context.Context) (otel.Statistics, error) {
	stats := otel.Statistics{Structures: map[string]otel.Size{}, Details: map[string]string{"storage": "FDB logical KV bytes of the tenant schema stores; catalog, replication/logs/engine compression excluded"}}
	for t := 0; t < b.cfg.Tenants; t++ {
		db, err := b.openDB(tenantSchema(t))
		if err != nil {
			return stats, err
		}
		var n int64
		err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM spans").Scan(&n)
		db.Close()
		if err != nil {
			return stats, err
		}
		stats.Rows += n
		ts, err := otelsql.OpenTenantStore(ctx, b.db, b.dbPath, tenantSchema(t), nil)
		if err != nil {
			return stats, err
		}
		if err := b.sizeStore(ctx, ts, stats.Structures); err != nil {
			return stats, err
		}
	}
	if stats.Rows != int64(b.cfg.Count) {
		return stats, otel.NewError("audit", "sqlbackend audit", fmt.Sprintf("audit found %d rows, want %d", stats.Rows, b.cfg.Count), nil)
	}
	stats.Attributes = stats.Rows * int64(b.cfg.Attributes)
	return stats, nil
}

// sizeStore adds a store's KV sizes to out by structure: "records", each
// index by name, other store subspaces by key, and "owned_total".
func (b *Backend) sizeStore(ctx context.Context, ts *otelsql.TenantStore, out map[string]otel.Size) error {
	begin, end := ts.Subspace.FDBRangeKeys()
	lo, hi := begin.FDBKey(), end.FDBKey()
	var prev []byte
	const page = 2000
	for {
		var rows []fdb.KeyValue
		_, err := b.db.Run(ctx, func(rc *recordlayer.FDBRecordContext) (any, error) {
			var err error
			rows, err = rc.ReadTransaction(true).GetRange(fdb.KeyRange{Begin: lo, End: hi}, fdb.RangeOptions{Limit: page}).GetSliceWithError()
			return nil, err
		})
		if err != nil {
			return err
		}
		for _, kv := range rows {
			name := "other"
			if tup, err := ts.Subspace.Unpack(kv.Key); err == nil && len(tup) > 0 {
				switch k := tup[0].(type) {
				case int64:
					switch {
					case k == recordlayer.RecordKey:
						name = "records"
					case k == recordlayer.IndexKey && len(tup) > 1:
						name = fmt.Sprint(tup[1])
					default:
						name = "store_" + strconv.FormatInt(k, 10)
					}
				}
			}
			for _, n := range []string{name, "owned_total"} {
				s := out[n]
				s.AddKV(prev, kv.Key, kv.Value)
				out[n] = s
			}
			prev = kv.Key
		}
		if len(rows) < page {
			return nil
		}
		lo = append(append(fdb.Key(nil), rows[len(rows)-1].Key...), 0)
	}
}

// Drop removes the run's database.
func (b *Backend) Drop(ctx context.Context) error {
	cat, err := b.engine.OpenDB("/__SYS", sqldriver.WithSchema("CATALOG"))
	if err != nil {
		return err
	}
	defer cat.Close()
	_, err = cat.ExecContext(ctx, `DROP DATABASE "`+b.dbPath+`"`)
	return err
}

var _ interface {
	otel.Backend
	otel.IntrinsicBackend
} = (*Backend)(nil)
