// otelbench is an immutable synthetic-span experiment, not an OTLP receiver.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"fdb.dev/layers/otel"
	"fdb.dev/layers/otel/collector"
	"fdb.dev/layers/otel/sqlbackend"
)

// runCollectorBenchmark is the collector-bench entry point; tests replace it.
var runCollectorBenchmark = func(ctx context.Context, cfg collector.CollectorBenchConfig, ingestStart func()) (collector.CollectorBenchReport, error) {
	return collector.RunBenchmark(collector.WithBenchmarkIngestStart(ctx, ingestStart), cfg)
}

// backendOpener opens c's backend; sql holds the --sql-* flags.
type backendOpener func(ctx context.Context, c otel.Config, cluster, chURL string, sql sqlbackend.Options) (otel.Backend, error)

func openBackend(ctx context.Context, c otel.Config, cluster, chURL string, sql sqlbackend.Options) (otel.Backend, error) {
	if c.Backend == "sql" {
		return sqlbackend.Open(ctx, c, cluster, sql)
	}
	return otel.OpenCHContext(ctx, c, chURL, c.Backend == "ch-attrs")
}

func execute(args []string, stdout, stderr io.Writer, open backendOpener) int {
	return executeContext(context.Background(), args, stdout, stderr, open)
}

type benchCLI struct {
	c              otel.Config
	profiling      profileFlags
	sqlOptions     sqlbackend.Options
	bench          collector.CollectorBenchConfig
	backend        string
	mode           string
	cluster        string
	chURL          string
	output         string
	suite          string
	revision       string
	confirm        bool
	timeout        time.Duration
	collectorBench bool
}

func registerBenchFlags(stderr io.Writer) (*flag.FlagSet, *benchCLI) {
	flags := flag.NewFlagSet("otelbench", flag.ContinueOnError)
	flags.SetOutput(stderr)
	cli := &benchCLI{
		c:          otel.DefaultConfig(),
		sqlOptions: sqlbackend.Options{Ingest: sqlbackend.IngestDirect, Query: sqlbackend.QuerySQL, Rows: sqlbackend.RowsCompiled, PageRows: sqlbackend.DefaultPageRows},
		bench:      collector.DefaultCollectorBenchConfig(),
	}
	cli.profiling.register(flags)
	flags.StringVar(&cli.backend, "backend", "", "required: sql, ch-map, or ch-attrs")
	flags.StringVar(&cli.sqlOptions.Ingest, "sql-ingest", cli.sqlOptions.Ingest, "sql backend ingest: direct (Record Layer saves into the OTEL_V1 schema stores) or insert (SQL INSERT)")
	flags.StringVar(&cli.sqlOptions.Query, "sql-query", cli.sqlOptions.Query, "sql backend queries: sql (through the SQL driver) or direct (Record Layer scans of the same OTEL_V1 indexes)")
	flags.StringVar(&cli.sqlOptions.Rows, "sql-rows", cli.sqlOptions.Rows, "sql backend direct ingest rows: compiled (otelv1pb types) or dynamic (dynamic messages of the catalog descriptor)")
	flags.BoolVar(&cli.sqlOptions.PinnedConn, "sql-pinned-conn", cli.sqlOptions.PinnedConn, "sql backend: run SQL queries on one pinned connection, keeping its session schema cache (no per-statement catalog read)")
	flags.IntVar(&cli.sqlOptions.PageRows, "sql-page-rows", cli.sqlOptions.PageRows, "sql backend: scanned rows per SQL page (EXECUTION_SCANNED_ROWS_LIMIT); negative is unbounded")
	flags.StringVar(&cli.mode, "mode", "", "required: ingest, query, audit, drop, or collector-bench (drives otel.Exporter; takes no --backend)")
	flags.StringVar(&cli.c.Run, "run", "", "required fresh owned namespace [a-z0-9_]{8,48}; no destructive default")
	flags.Uint64Var(&cli.c.Seed, "seed", cli.c.Seed, "deterministic corpus seed")
	flags.IntVar(&cli.c.Count, "count", cli.c.Count, "unique synthetic span population")
	flags.IntVar(&cli.c.Tenants, "tenants", cli.c.Tenants, "tenant population")
	flags.IntVar(&cli.c.Attributes, "attrs", cli.c.Attributes, "scoped typed attributes per span, 4..128")
	flags.IntVar(&cli.c.MatchEvery, "match-every", cli.c.MatchEvery, "matching traces every N traces within each tenant; two spans per trace")
	flags.IntVar(&cli.c.Batch, "batch", cli.c.Batch, "sql maximum spans per transaction, 1..64; byte guards also apply")
	flags.StringVar(&cli.c.SaveMode, "save-mode", cli.c.SaveMode, "sql direct save mode: serial, pipelined, or batch (batch is the Exporter's SpanWriter)")
	flags.StringVar(&cli.c.RecordCompression, "record-compression", cli.c.RecordCompression, "sql Record Layer primary storage: none, zlib-1, or zlib-default; Java- and SQL-readable")
	flags.BoolVar(&cli.c.BulkIndexConflicts, "bulk-index-conflicts", cli.c.BulkIndexConflicts, "sql compiled direct batch saves (the Exporter's SpanWriter) conservatively coalesce index write-conflict ranges; read conflicts unchanged")
	flags.IntVar(&cli.c.Workers, "workers", cli.c.Workers, "sql ingest workers, 1..8")
	flags.IntVar(&cli.c.CHBatch, "ch-batch", cli.c.CHBatch, "CH offline bulk insert row cap; separately reported, not matched live ack batching")
	flags.IntVar(&cli.c.CHBatchBytes, "ch-batch-bytes", cli.c.CHBatchBytes, "CH offline bulk insert byte cap, at most 64MiB")
	flags.IntVar(&cli.c.CHIndexGranularity, "ch-index-granularity", cli.c.CHIndexGranularity, "fresh-table MergeTree index granularity, 1..8192")
	flags.IntVar(&cli.c.Tenant, "tenant", cli.c.Tenant, "query tenant ordinal")
	flags.IntVar(&cli.c.K, "k", cli.c.K, "newest K DISTINCT traces, time DESC then trace ID DESC")
	flags.IntVar(&cli.c.Iterations, "iterations", cli.c.Iterations, "query sample count; raw samples retained")
	flags.IntVar(&cli.c.MaxCandidates, "max-candidates", cli.c.MaxCandidates, "sql consumed candidates / CH max_rows_to_read; failures are not partial answers")
	flags.Int64Var(&cli.c.MaxBytes, "max-bytes", cli.c.MaxBytes, "sql consumed KV logical-byte / CH max_bytes_to_read budget")
	flags.StringVar(&cli.c.Order, "order", cli.c.Order, "ClickHouse: trace (complete candidate topK) or time (ordered distinct frontier); one layout per run")
	flags.StringVar(&cli.suite, "suite", "selective", "selective (varying predicates), mixed (also common resource term), rare (one hot predicate), trace, span (standalone span ID), time (intrinsic half-open range), genai (typed/scoped attributes), all (trace, span, genai, time)")
	flags.StringVar(&cli.cluster, "cluster-file", "", "explicit owned FDB cluster file; CLI never launches containers")
	flags.StringVar(&cli.chURL, "ch-url", "", "explicit owned ClickHouse HTTP endpoint")
	flags.StringVar(&cli.c.CHQueryTransport, "ch-query-transport", cli.c.CHQueryTransport, "ClickHouse query transport: http or native")
	flags.StringVar(&cli.c.CHNativeAddr, "ch-native-addr", cli.c.CHNativeAddr, "explicit loopback host:port required for native ClickHouse queries; no DSN or credentials")
	flags.StringVar(&cli.output, "output", "-", "JSON evidence path, created exclusively; - writes stdout")
	flags.StringVar(&cli.revision, "revision", "unrecorded", "actual source revision for evidence receipt")
	flags.DurationVar(&cli.timeout, "timeout", 10*time.Minute, "whole-command context deadline")
	flags.BoolVar(&cli.confirm, "confirm-drop", false, "required with drop; ClickHouse also checks the run's owner manifest, sql drops the run's database")
	flags.IntVar(&cli.bench.Conversations, "conversations", cli.bench.Conversations, "collector-bench: synthetic multi-turn GenAI conversations, one trace each; ignored with --duration")
	flags.IntVar(&cli.bench.TurnsPerConversation, "turns", cli.bench.TurnsPerConversation, "collector-bench: turns per conversation; one span per turn, each turn the parent of the next")
	flags.IntVar(&cli.bench.Producers, "producers", cli.bench.Producers, "collector-bench: concurrent ConsumeTraces callers")
	flags.DurationVar(&cli.bench.Duration, "duration", cli.bench.Duration, "collector-bench: sustained ingest duration, at most 1h (e.g. 10m); 0 ingests the fixed --conversations corpus")
	flags.DurationVar(&cli.bench.ReportInterval, "report-interval", cli.bench.ReportInterval, "collector-bench: time-series window length")
	flags.DurationVar(&cli.bench.Warmup, "warmup", cli.bench.Warmup, "collector-bench: initial load excluded from the steady-state rate; must be shorter than --duration")
	flags.IntVar(&cli.bench.QueryWorkers, "query-workers", cli.bench.QueryWorkers, "collector-bench: goroutines running verified queries against committed data during ingest")
	flags.IntVar(&cli.bench.NumConsumers, "consumers", cli.bench.NumConsumers, "collector-bench: sending_queue.num_consumers export workers")
	flags.BoolVar(&cli.bench.EnableMessageDeltas, "enable-message-deltas", cli.bench.EnableMessageDeltas, "collector-bench: content-addressed GenAI message delta storage")
	flags.BoolVar(&cli.bench.EnableMessageFullText, "enable-message-fts", cli.bench.EnableMessageFullText, "collector-bench: GenAI message full-text index and fts_* query classes")
	flags.BoolVar(&cli.bench.QueryOnly, "query-only", false, "collector-bench: skip ingest and audit; run the post-ingest queries on --run, which must hold the --conversations corpus, reporting every iteration")
	flags.BoolVar(&cli.bench.QuerySamples, "query-samples", false, "collector-bench: report every post-ingest query iteration (implied by --query-only)")
	flags.StringVar(&cli.bench.QueryClasses, "query-classes", "", "collector-bench: comma-separated query classes to run (default all)")
	return flags, cli
}

func validateBenchCLI(flags *flag.FlagSet, cli *benchCLI, stderr io.Writer) bool {
	// collector-bench drives otel.Exporter, so no backend applies.
	cli.collectorBench = cli.mode == "collector-bench" && cli.backend == ""
	// The --sql-* flags shape the sql backend's paths only.
	var sqlFlags []string
	flags.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "sql-") {
			sqlFlags = append(sqlFlags, "--"+f.Name)
		}
	})
	if len(sqlFlags) > 0 && (cli.collectorBench || cli.backend != "sql") {
		fmt.Fprintf(stderr, "%s apply to the sql backend only\n", strings.Join(sqlFlags, ", "))
		return false
	}
	if !cli.collectorBench {
		cli.c.Backend = cli.backend
		if err := cli.c.Validate(); err != nil {
			fmt.Fprintln(stderr, err)
			return false
		}
		ordered := false
		flags.Visit(func(f *flag.Flag) { ordered = ordered || f.Name == "order" })
		if ordered && cli.backend == "sql" {
			fmt.Fprintln(stderr, "--order applies to the ClickHouse backends only; the sql backend has one time order")
			return false
		}
	}
	if flags.NArg() != 0 || cli.timeout <= 0 || (cli.mode != "ingest" && cli.mode != "query" && cli.mode != "audit" && cli.mode != "drop" && !cli.collectorBench) || !cli.collectorBench && cli.backend != "sql" && cli.backend != "ch-map" && cli.backend != "ch-attrs" {
		fmt.Fprintln(stderr, "explicit valid backend/mode required; see -help")
		return false
	}
	if err := otel.ValidateQuerySuite(cli.c, cli.suite); err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	if cli.mode == "drop" && !cli.confirm {
		fmt.Fprintln(stderr, "drop requires --confirm-drop")
		return false
	}
	if err := cli.profiling.validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	if cli.collectorBench {
		return configureCollectorBench(flags, cli, stderr)
	}
	return true
}

func configureCollectorBench(flags *flag.FlagSet, cli *benchCLI, stderr io.Writer) bool {
	var err error
	if cli.bench, err = collectorBenchConfig(flags, cli.bench, cli.c, cli.cluster, cli.revision); err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	if err := cli.bench.Validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	if cli.timeout, err = collectorBenchTimeout(flags, cli.timeout, cli.bench.Duration); err != nil {
		fmt.Fprintln(stderr, err)
		return false
	}
	// By default the profiles cover the steady phase.
	explicit := false
	flags.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "profile-start" })
	if !explicit && !cli.bench.QueryOnly {
		cli.profiling.start = cli.bench.Warmup
	}
	return true
}

func runBackendCommand(ctx context.Context, cli *benchCLI, open backendOpener, writer io.Writer, file *os.File, stderr io.Writer) int {
	e := otel.NewEvidence(cli.c, cli.backend, cli.mode, cli.suite, cli.revision)
	started := time.Now()
	b, err := open(ctx, cli.c, cli.cluster, cli.chURL, cli.sqlOptions)
	if err == nil {
		defer b.Close()
		switch cli.mode {
		case "ingest":
			e.Stats, err = b.Ingest(ctx)
		case "query":
			err = otel.MeasureQueries(ctx, b, cli.c, cli.suite, &e)
		case "audit":
			e.Stats, err = b.Audit(ctx)
			if err == nil {
				err = otel.AuditQueries(ctx, b, cli.c)
			}
		case "drop":
			err = b.Drop(ctx)
		}
	}
	if cli.mode != "query" {
		e.Elapsed = time.Since(started).Nanoseconds()
	}
	if err != nil {
		e.Error = err.Error()
	}
	enc := json.NewEncoder(writer)
	enc.SetIndent("", "  ")
	if encodeErr := enc.Encode(e); encodeErr != nil {
		fmt.Fprintln(stderr, encodeErr)
		return 1
	}
	if file != nil {
		if syncErr := file.Sync(); syncErr != nil {
			fmt.Fprintln(stderr, syncErr)
			return 1
		}
	}
	if err != nil {
		return 1
	}
	return 0
}

func executeContext(parent context.Context, args []string, stdout, stderr io.Writer, open backendOpener) (code int) {
	flags, cli := registerBenchFlags(stderr)
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if !validateBenchCLI(flags, cli, stderr) {
		return 2
	}
	var prof *profiler
	if cli.profiling.enabled() {
		var err error
		if prof, err = newProfiler(cli.profiling); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	var writer io.Writer = stdout
	var file *os.File
	if cli.output != "-" {
		var err error
		file, err = os.OpenFile(cli.output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if prof != nil {
				prof.abort()
			}
			fmt.Fprintln(stderr, err)
			return 2
		}
		defer file.Close()
		writer = file
	}
	if prof != nil {
		if !cli.collectorBench {
			prof.begin()
		}
		// The run's report is written either way; a profiling failure only
		// changes the exit status.
		defer func() {
			if err := prof.close(); err != nil {
				fmt.Fprintln(stderr, "profiling:", err)
				if code == 0 {
					code = 1
				}
			}
		}()
	}
	ctx, cancel := context.WithTimeout(parent, cli.timeout)
	defer cancel()
	if cli.collectorBench {
		ingestStart := func() {}
		if prof != nil {
			ingestStart = prof.begin
		}
		return writeCollectorBench(ctx, cli.bench, writer, file, stderr, ingestStart)
	}
	return runBackendCommand(ctx, cli, open, writer, file, stderr)
}

// collectorBenchConfig applies the shared flags that were set explicitly;
// unset ones keep the collector-bench defaults, which differ from ingest's.
// The shared flags it has no setting for are refused: ClickHouse's order
// (D2), and the corpus, query, backend and drop flags. So is an explicit
// zero, which the defaults would replace; bench.Validate bounds the rest.
func collectorBenchConfig(flags *flag.FlagSet, bench collector.CollectorBenchConfig, c otel.Config, cluster, revision string) (collector.CollectorBenchConfig, error) {
	bench.ClusterFile, bench.Run, bench.Revision = cluster, c.Run, revision
	var err error
	flags.Visit(func(f *flag.Flag) {
		zero := false
		switch f.Name {
		case "seed":
			bench.Seed, zero = c.Seed, c.Seed == 0
		case "tenant":
			bench.Tenant = c.Tenant
		case "record-compression":
			bench.RecordCompression, zero = c.RecordCompression, c.RecordCompression == ""
		case "order":
			err = fmt.Errorf("--order applies to the ClickHouse backends only; the Exporter has one time order")
		case "count", "tenants", "attrs", "match-every", "save-mode", "bulk-index-conflicts", "k", "max-candidates", "max-bytes", "suite",
			"ch-url", "ch-batch", "ch-batch-bytes", "ch-index-granularity", "ch-query-transport", "ch-native-addr", "confirm-drop":
			err = fmt.Errorf("--%s does not apply to collector-bench, which drives otel.Exporter", f.Name)
		case "iterations":
			bench.QueryIterations, zero = c.Iterations, c.Iterations == 0
		case "batch":
			bench.ExporterBatchSize, zero = c.Batch, c.Batch == 0
		case "workers":
			bench.ExporterWorkers, zero = c.Workers, c.Workers == 0
		}
		if zero {
			err = fmt.Errorf("--%s=%s would run with collector-bench's default", f.Name, f.Value)
		}
	})
	return bench, err
}

// collectorBenchDrain is the default allowance beyond --duration for the final
// flush, the fidelity audit and the post-ingest query phase.
const collectorBenchDrain = 10 * time.Minute

// collectorBenchTimeout extends the default deadline to cover a sustained run;
// an explicit --timeout must exceed --duration.
func collectorBenchTimeout(flags *flag.FlagSet, timeout, duration time.Duration) (time.Duration, error) {
	explicit := false
	flags.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "timeout" })
	if !explicit {
		return max(timeout, duration+collectorBenchDrain), nil
	}
	if duration > 0 && timeout <= duration {
		return 0, fmt.Errorf("--timeout %s must exceed --duration %s", timeout, duration)
	}
	return timeout, nil
}

func writeCollectorBench(ctx context.Context, bench collector.CollectorBenchConfig, writer io.Writer, file *os.File, stderr io.Writer, ingestStart func()) int {
	report, err := runCollectorBenchmark(ctx, bench, ingestStart)
	if err != nil && report.Error == "" {
		report.Error = err.Error()
	}
	enc := json.NewEncoder(writer)
	enc.SetIndent("", "  ")
	if encodeErr := enc.Encode(report); encodeErr != nil {
		fmt.Fprintln(stderr, encodeErr)
		return 1
	}
	if file != nil {
		if syncErr := file.Sync(); syncErr != nil {
			fmt.Fprintln(stderr, syncErr)
			return 1
		}
	}
	if err != nil {
		return 1
	}
	return 0
}

func main() { os.Exit(execute(os.Args[1:], os.Stdout, os.Stderr, openBackend)) }
