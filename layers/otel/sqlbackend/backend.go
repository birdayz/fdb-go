// Package sqlbackend is otelbench's relational backend: the fixture corpus in
// OTEL_V1 tenant schema stores.
//
// Ingest writes the stores' records directly through the Record Layer
// ("direct"; compiled rows in batch save mode go through otel.SpanWriter, the
// Exporter's span writer) or through SQL INSERT ("insert"). Queries run as SQL
// through the driver (QuerySQL) or through otel.SpanReader, the Exporter's
// reader under otel's default transaction policy (QueryDirect); results are
// checked against the same independent oracle as the other backends.
package sqlbackend

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"fdb.dev/internal/relational/keyspace"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/layers/otel"
	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/relational/sqldriver"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// Ingest modes.
const (
	IngestDirect = "direct"
	IngestInsert = "insert"
)

// Query modes.
const (
	// QuerySQL runs every query as SQL through the driver.
	QuerySQL = "sql"
	// QueryDirect runs the fixture's queries through otel.SpanReader: Record
	// Layer scans of the same OTEL_V1 indexes SQL plans, one transaction per
	// query. SQL remains the path for everything else (joins, ad hoc).
	QueryDirect = "direct"
)

// Row representations of direct ingest.
const (
	// RowsCompiled saves the compiled OTEL_V1 types (otelv1pb).
	RowsCompiled = "compiled"
	// RowsDynamic saves dynamic messages of the catalog's descriptor.
	RowsDynamic = "dynamic"
)

// DefaultPageRows is the default SQL page bound (EXECUTION_SCANNED_ROWS_LIMIT):
// a SELECT page otherwise reads every matching row before the first is
// returned, though the top-K queries stop after K distinct traces.
const DefaultPageRows = 256

// Options select the backend's ingest and query paths.
type Options struct {
	Ingest   string // IngestDirect (default) or IngestInsert
	Query    string // QuerySQL (default) or QueryDirect
	PageRows int    // SQL scanned rows per page; 0 is DefaultPageRows, negative unbounded
	// Rows is direct ingest's row representation: RowsCompiled (default) or
	// RowsDynamic.
	Rows string
	// PinnedConn runs every SQL query on one *sql.Conn instead of the pool.
	// database/sql resets a pooled connection's session (and with it the
	// cached schema) at every checkout; a pinned one keeps it, so its
	// statements skip the catalog read and see schema changes only when
	// the session is reset.
	PinnedConn bool
}

// queryer is *sql.DB or a pinned *sql.Conn.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// domain is the relational domain of the runs' databases: /OTELBENCH/R_<RUN>.
const domain = "OTELBENCH"

// Backend implements otel.Backend and otel.IntrinsicBackend over OTEL_V1.
type Backend struct {
	cfg    otel.Config
	opts   Options
	raw    fdb.Database
	engine *sqldriver.Engine
	db     *recordlayer.FDBDatabase
	dbPath string
	query  *sql.DB // schema of cfg.Tenant
	q      queryer // query, or its pinned connection
	pinned *sql.Conn
	reader *otel.SpanReader // the direct query path's
	// writeSer is the direct saves' serializer (nil: uncompressed); readSer
	// is the relational engine's, which reads uncompressed and zlib records.
	writeSer, readSer *recordlayer.TransformedRecordSerializer
	lastWork          otel.QueryResult
	explained         map[string]bool // with OTELBENCH_SQL_EXPLAIN, the query texts already explained
	// With OTELBENCH_SQL_RPCS, the client counters at the first query; Close
	// reports the FDB requests per query since (a diagnostic).
	rpcStart *fdb.MetricsSnapshot
	queries  int64

	// spanWrite and save write one ingest batch (SpanWriter.Write,
	// saveBatch); tests replace them to fail a batch after or instead of its
	// commits.
	spanWrite func(*otel.SpanWriter, context.Context, []*tracepb.ResourceSpans) (otel.ExportStats, error)
	save      func(context.Context, *otelsql.TenantStore, *batch) error
}

// Open opens the run's relational database; Ingest creates it.
func Open(ctx context.Context, c otel.Config, cluster string, opts Options) (*Backend, error) {
	return openWithObserver(ctx, c, cluster, opts, nil)
}

func openWithObserver(ctx context.Context, c otel.Config, cluster string, opts Options, onEngine func(*sqldriver.Engine, fdb.Database)) (*Backend, error) {
	c.Backend = "sql"
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if opts.Ingest == "" {
		opts.Ingest = IngestDirect
	}
	if opts.Ingest != IngestDirect && opts.Ingest != IngestInsert {
		return nil, otel.NewError("config", "sqlbackend open", fmt.Sprintf("ingest mode must be %s or %s", IngestDirect, IngestInsert), nil)
	}
	if opts.Query == "" {
		opts.Query = QuerySQL
	}
	if opts.Query != QuerySQL && opts.Query != QueryDirect {
		return nil, otel.NewError("config", "sqlbackend open", fmt.Sprintf("query mode must be %s or %s", QuerySQL, QueryDirect), nil)
	}
	if opts.PageRows == 0 {
		opts.PageRows = DefaultPageRows
	}
	if opts.Rows == "" {
		opts.Rows = RowsCompiled
	}
	if opts.Rows != RowsCompiled && opts.Rows != RowsDynamic {
		return nil, otel.NewError("config", "sqlbackend open", fmt.Sprintf("rows must be %s or %s", RowsCompiled, RowsDynamic), nil)
	}
	// Direct saves write --record-compression (Java-readable zlib or none,
	// both of which SQL reads); SQL INSERT always writes the engine's own
	// zlib-default records.
	writeSer, err := otel.RecordSerializer(c.RecordCompression)
	if err != nil {
		return nil, err
	}
	if opts.Ingest == IngestInsert && c.RecordCompression != "" && c.RecordCompression != "none" && c.RecordCompression != "zlib-default" {
		return nil, otel.NewError("config", "sqlbackend open", "SQL INSERT writes zlib-default records; --record-compression must be none or zlib-default", nil)
	}
	// Only the SpanWriter (compiled direct batch saves) coalesces index
	// write conflicts.
	if c.BulkIndexConflicts && (opts.Ingest != IngestDirect || opts.Rows != RowsCompiled) {
		return nil, otel.NewError("config", "sqlbackend open", "--bulk-index-conflicts requires direct ingest of compiled rows", nil)
	}
	readSer, err := otel.RecordSerializer("zlib-default")
	if err != nil {
		return nil, err
	}
	if cluster == "" {
		return nil, otel.NewError("config", "sqlbackend open", "explicit owned FDB cluster file required", nil)
	}
	if err := fdb.APIVersion(730); err != nil {
		return nil, err
	}
	// otelsql.CreateTenant / OpenTenantStore still validate database paths via
	// keyspace.ToDatabasePath (process domain registry).
	keyspace.RegisterDomainIfNotExists(domain)
	cf, err := fdb.ParseClusterFile(cluster)
	if err != nil {
		return nil, err
	}
	raw, err := fdb.OpenDatabaseFromConfig(ctx, cf)
	if err != nil {
		return nil, err
	}
	b := &Backend{
		cfg: c, opts: opts, raw: raw, db: recordlayer.NewFDBDatabase(raw),
		dbPath:   "/" + domain + "/R_" + strings.ToUpper(c.Run),
		writeSer: writeSer, readSer: readSer,
		spanWrite: (*otel.SpanWriter).Write,
	}
	b.save = b.saveBatch
	// The SQL engine runs over the same FDB client handle, configured as the
	// driver configures the database it opens itself, so one set of client
	// counters covers every request (OTELBENCH_SQL_RPCS).
	driverDB := recordlayer.NewFDBDatabase(raw)
	driverDB.SetStoreStateCache(recordlayer.NewMetaDataVersionStampStoreStateCache())
	engine, err := sqldriver.NewEngine(sqldriver.EngineConfig{
		Domains:           []string{domain},
		Limits:            sqldriver.UnboundedJavaCompatLimits(),
		DisableStoreTimer: true,
	}, sqldriver.WithDatabase(driverDB))
	if err != nil {
		raw.Close()
		return nil, err
	}
	b.engine = engine
	if onEngine != nil {
		onEngine(b.engine, b.raw)
	}
	var qOpts []sqldriver.ConnOption
	if opts.PageRows > 0 {
		qOpts = append(qOpts, sqldriver.WithResourceLimits(&sqldriver.ResourceLimits{ScannedRowsLimit: int64(opts.PageRows)}))
	}
	if b.query, err = b.openDB(tenantSchema(c.Tenant), qOpts...); err != nil {
		_ = b.engine.Close()
		raw.Close()
		return nil, err
	}
	b.q = b.query
	if opts.PinnedConn {
		if b.pinned, err = b.query.Conn(ctx); err != nil {
			b.query.Close()
			_ = b.engine.Close()
			raw.Close()
			return nil, err
		}
		b.q = b.pinned
	}
	return b, nil
}

func tenantSchema(tenant int) string { return "T" + strconv.Itoa(tenant) }

// effectiveCompression is the record format ingest writes.
func (b *Backend) effectiveCompression() string {
	if b.opts.Ingest == IngestInsert {
		return "zlib-default"
	}
	if b.cfg.RecordCompression == "" {
		return "none"
	}
	return b.cfg.RecordCompression
}

func (b *Backend) openDB(schema string, extra ...sqldriver.ConnOption) (*sql.DB, error) {
	var opts []sqldriver.ConnOption
	if schema != "" {
		opts = append(opts, sqldriver.WithSchema(schema))
	}
	opts = append(opts, extra...)
	return b.engine.OpenDB(b.dbPath, opts...)
}

func (b *Backend) Close() {
	if b.rpcStart != nil {
		m, n := b.raw.Metrics(), b.queries
		if n == 0 {
			n = 1
		}
		per := func(after, before int64) float64 { return float64(after-before) / float64(n) }
		fmt.Fprintf(os.Stderr, "OTELBENCH_SQL_RPCS queries=%d per query: grv=%.2f get_range=%.2f get_value=%.2f commits=%.2f\n", b.queries,
			per(m.TransactionReadVersionsCompleted, b.rpcStart.TransactionReadVersionsCompleted),
			per(m.TransactionGetRangeRequests, b.rpcStart.TransactionGetRangeRequests),
			per(m.ReadLatency.Count, b.rpcStart.ReadLatency.Count),
			per(m.TransactionsCommitStarted, b.rpcStart.TransactionsCommitStarted))
	}
	if b.pinned != nil {
		b.pinned.Close()
	}
	b.query.Close()
	_ = b.engine.Close()
	b.raw.Close()
}

func (b *Backend) LastQueryWork() otel.QueryResult { return b.lastWork }

// countQuery counts a query for the OTELBENCH_SQL_RPCS report.
func (b *Backend) countQuery() {
	if b.rpcStart == nil && os.Getenv("OTELBENCH_SQL_RPCS") != "" {
		m := b.raw.Metrics()
		b.rpcStart = &m
	}
	b.queries++
}

// explain writes the plan of each distinct query text to stderr once when
// OTELBENCH_SQL_EXPLAIN is set; a diagnostic, outside the measured results.
func (b *Backend) explain(ctx context.Context, q string, args ...any) {
	if os.Getenv("OTELBENCH_SQL_EXPLAIN") == "" || b.explained[q] {
		return
	}
	if b.explained == nil {
		b.explained = map[string]bool{}
	}
	b.explained[q] = true
	var plan string
	if err := b.q.QueryRowContext(ctx, "EXPLAIN "+q, args...).Scan(&plan); err != nil {
		fmt.Fprintf(os.Stderr, "EXPLAIN %s: %v\n", q, err)
		return
	}
	fmt.Fprintf(os.Stderr, "EXPLAIN %s\n  %s\n", q, plan)
}

// create makes the template (once per cluster), the run's database (which must
// not exist) and one schema per tenant. The template is stored under its
// revision's name: a shared benchmark cluster may hold OTEL_V1 as another
// revision defined it.
func (b *Backend) create(ctx context.Context) error {
	setup, err := b.openDB("")
	if err != nil {
		return err
	}
	defer setup.Close()
	var apiErr *api.Error
	template := otelsql.RevisionTemplateName()
	if err := otelsql.CreateTemplateNamed(ctx, setup, template); err != nil && (!errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeDuplicateSchemaTemplate) {
		return err
	}
	if _, err := setup.ExecContext(ctx, `CREATE DATABASE "`+b.dbPath+`"`); err != nil {
		if errors.As(err, &apiErr) && apiErr.Code == api.ErrCodeDatabaseAlreadyExists {
			return otel.NewError("ownership", "sqlbackend ingest", "run already exists; choose a fresh namespace or drop it", nil)
		}
		return err
	}
	for t := 0; t < b.cfg.Tenants; t++ {
		if err := otelsql.CreateTenantWithTemplate(ctx, setup, b.dbPath, tenantSchema(t), template); err != nil {
			return err
		}
	}
	return nil
}
