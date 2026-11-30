// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package embedded implements the embedded (in-process) SQL execution engine
// for the FoundationDB relational layer.
//
// EmbeddedConnection is the Go equivalent of Java's EmbeddedRelationalConnection.
// It parses SQL, routes DDL statements through the MetadataOperationsFactory,
// and (eventually) routes DML through the query planner.
package embedded

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"fdb.dev/internal/relational/catalog"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/keyspace"
	"fdb.dev/internal/relational/planner"
	"fdb.dev/internal/relational/session"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// EmbeddedConnection is an in-process SQL connection backed by FDB.
//
// Implements driver.Conn and driver.ExecerContext so DDL statements can
// execute without a Prepare round-trip.
//
// Transaction model:
//
//	Auto-commit: every statement runs in its own FDB transactions. A DML
//	statement's is opened by beginTransaction and committed once, never
//	replayed; a DDL statement runs through fdbDB.Run(). A query's catalog
//	read, planning and first page share one transaction, which the first
//	page commits, when that page starts within statementReadMaxAge
//	(statement_read.go); any other page runs through fdbDB.Run().
//	Explicit transaction: BeginTx opens an FDB transaction; all statements in
//	the transaction share it. Commit/Rollback close it.
type EmbeddedConnection struct {
	// releaseParams undoes the current statement's parameter bindings.
	releaseParams []func()

	// sess carries the durable resource handles + session identifiers
	// (FDB database, catalog, keyspace, metadata factory, current /
	// default schema + database path). Extracted to the core/session
	// package in Phase 1b of RFC 021 so future frontends (gRPC, REPL,
	// direct in-process API without database/sql) can hold the same
	// session object.
	sess *session.Session

	closed atomic.Bool

	// execHooksCache is the connection's executor callbacks (exec_hooks.go).
	execHooksCache atomic.Pointer[relexec.Hooks]

	// plannerHooksCache is the connection's planner callbacks (planner_hooks.go).
	plannerHooksCache atomic.Pointer[planner.Hooks]

	// activeTx is non-nil when an explicit transaction is open (BeginTx called).
	// nil means auto-commit mode.
	activeTx *embeddedTx

	// stmtRead is an auto-commit QueryContext statement's shared first
	// transaction, armed for the statement by stmtReadArmed (statement_read.go).
	stmtRead      *statementRead
	stmtReadArmed bool
	// stmtReadMaxAge overrides statementReadMaxAge when positive; only tests
	// set it (connknob). It outlives ResetSession.
	stmtReadMaxAge time.Duration

	// schemaWitnesses survive ResetSession, which drops the session schema
	// cache: an auto-commit statement reuses a schema whose witness bytes the
	// catalog still holds (one parallel read) instead of loading it again
	// (a catalog store open and two dependent record loads). Keyed as the
	// session cache.
	schemaWitnesses map[string]witnessedSchema

	// parses is the connection's parse cache (parse_cache.go).
	parses planner.ParseCache

	// planCache caches Cascades physical plans. A driver installs its
	// engine-wide RelationalPlanCache (SetPlanCache), which every connection
	// it opens shares; a connection built without one lazily makes its own
	// PlanCache on its first query. DDL invalidates it.
	planCache planner.QueryPlanCache

	// offlineAllIndexesReadable plans with every index readable and no store,
	// as Java plans a stored query at warm-up (WarmStoredQueries).
	offlineAllIndexesReadable bool

	// planLogger receives one PlanGenerationInfo per Plan() call for
	// operational debuggability (RFC-034). nil = silent (the default).
	// The Go analog of Java's RelationalLoggingUtil; sampling and
	// log-level policy live in the handler, not the engine.
	planLogger PlanGenerationLogger

	// execStatsLogger receives one ExecutionStats per statement execution
	// (RFC-211) — the post-execution counterpart to planLogger. nil = silent
	// (the default). Kept a separate hook rather than a second method on
	// PlanGenerationLogger: Go has no default methods, so growing that
	// interface would break every existing implementer, and a cached plan is
	// planned once but executed many times, so the two records do not pair
	// up 1:1.
	execStatsLogger ExecutionStatsLogger

	// slowQueryThresholdMicros marks a planning call as slow when its
	// duration exceeds this many microseconds, and independently marks a
	// statement EXECUTION slow on the same threshold (RFC-211). Defaults to
	// the canonical api.OptLogSlowQueryThresholdMicros value (see New).
	slowQueryThresholdMicros int64

	// options carries the per-connection api.Options that drive
	// per-statement resource governance (RFC-106a): the scan-limit options
	// (OptExecutionScannedRowsLimit / OptExecutionScannedBytesLimit /
	// OptExecutionTimeLimit, all per-page) and OptMaxRows (statement-wide
	// returned-row cap). nil means "use option defaults" (effectively
	// unlimited — see api.DefaultOptionValues). Mirrors Java's
	// EmbeddedRelationalConnection.getOptions().
	options *api.Options
	// baseOptions is the set SetOptions installed (the connector's, from the
	// DSN); ResetSession restores it, discarding SetOption changes.
	baseOptions *api.Options

	// failOnScanLimitReached, when true, makes a leaf cursor that hits its
	// scanned-records / scanned-bytes limit return a ScanLimitReachedError
	// (SQLSTATE 54F01) instead of paginating across pages. Default false
	// (paginate; unchanged). Mirrors Java's
	// ExecuteProperties.setFailOnScanLimitReached(true). Go-local config
	// (there is no api.OptionName for it in Java's enum).
	failOnScanLimitReached bool

	// statementTimeout is a wall-clock deadline spanning the WHOLE
	// statement (all pages of one Execute). 0 = off. Go-only read-path
	// extension stored as a connection-local config rather than an
	// api.OptionName (api.OptionName mirrors Java's enum exactly; Java has
	// no such option). PER-REQUEST: one Execute is bounded; a continuation
	// resumed by a NEW request starts fresh (see relexec.CascadesPlan.Execute).
	statementTimeout time.Duration

	// maxResultBytes caps the cumulative tuple-encoded size of returned
	// rows across one statement (all pages of one Execute). 0 = off.
	// Go-only read-path extension (a non-exact egress ceiling — the
	// estimate is the cheap encoded length, not exact heap).
	maxResultBytes int64

	// readOnly makes the connection read-only for its lifetime (SetReadOnly,
	// read_only.go). It outlives ResetSession and nothing clears it.
	readOnly bool

	// Base values installed by the Engine/Connector that ResetSession restores,
	// matching baseOptions for the Go-local settings and hooks.
	baseFailOnScanLimitReached   bool
	baseStatementTimeout         time.Duration
	baseMaxResultBytes           int64
	basePlanLogger               PlanGenerationLogger
	baseExecStatsLogger          ExecutionStatsLogger
	baseSlowQueryThresholdMicros int64
}

// New returns a ready-to-use embedded connection.
func New(
	dbPath string,
	fdbDB *recordlayer.FDBDatabase,
	cat *catalog.RecordLayerStoreCatalog,
	factory api.MetadataOperationsFactory,
	ks *keyspace.RelationalKeyspace,
) *EmbeddedConnection {
	sess := session.New(fdbDB, cat, ks, factory)
	sess.DBPath = dbPath
	slowThresh := defaultSlowQueryThresholdMicros()
	return &EmbeddedConnection{
		sess:                         sess,
		slowQueryThresholdMicros:     slowThresh,
		baseSlowQueryThresholdMicros: slowThresh,
	}
}

// seriousLog reports an unexpected, must-not-be-silent event (a recovered panic) at
// ERROR level through log/slog, passing structured attributes (the panic value, the
// stack) rather than a pre-formatted string so a JSON/structured handler gets
// queryable fields. Routing through slog.Default() makes the library's diagnostics
// pluggable via the standard Go mechanism: applications call slog.SetDefault with
// their own handler (JSON, level routing, shipping to a collector) and these events
// flow there with no record-layer-specific API to learn. It stays a var so tests can
// capture it; a recovered panic is always a bug and must never be swallowed silently.
var seriousLog = func(msg string, attrs ...any) {
	slog.Default().Error(msg, attrs...)
}

// recoveredPanicError converts a panic that escaped an exported connection or
// driver entry point into a returned error. This is the Go "don't leak panics" API
// boundary (the encoding/json model): genuine internal-invariant asserts may panic
// freely below here, but at this boundary they become a generic internal error so
// one call cannot crash a shared, multi-tenant process. The panic value and the
// stack are logged SERIOUS (debug.Stack here still shows the original panic site —
// the stack is live until recover completes the unwind); the caller gets a generic
// message because the panic value may carry schema/row data. It deliberately does
// NOT re-panic by type — see TODO-production.md P0.3.
func recoveredPanicError(r any) error {
	logRecoveredPanic(r)
	return api.NewError(api.ErrCodeInternalError, "internal error")
}

// logRecoveredPanic logs a recovered panic SERIOUS, with the stack of its site.
func logRecoveredPanic(r any) {
	seriousLog("recovered panic in the embedded SQL connection",
		"panic", r, "stack", string(debug.Stack()))
}

// RecoveredPanicError is recoveredPanicError for the driver's own entry
// points (Connector.Connect).
func RecoveredPanicError(r any) error { return recoveredPanicError(r) }

// recoverInto, deferred by every exported entry point, turns a panic into
// recoveredPanicError and closes the connection, whose state is now unknown.
func (c *EmbeddedConnection) recoverInto(err *error) {
	if r := recover(); r != nil {
		*err = recoveredPanicError(r)
		c.poison()
	}
}

// poison closes the connection (IsValid false, so database/sql discards it)
// and rolls back its transaction.
func (c *EmbeddedConnection) poison() {
	c.closed.Store(true)
	if tx := c.activeTx; tx != nil {
		_ = tx.Rollback()
	}
}

// endTxOnEndedContext ends the explicit transaction when a statement failed
// with its context ended, also before any FDB call (planning checks ctx).
func (c *EmbeddedConnection) endTxOnEndedContext(ctx context.Context, err error) {
	if tx := c.activeTx; err != nil && tx != nil && ctx.Err() != nil {
		tx.abort(ctx)
	}
}

// Prepare returns a prepared statement. DDL statements have no bind parameters.
func (c *EmbeddedConnection) Prepare(query string) (driver.Stmt, error) {
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	return &embeddedStmt{conn: c, query: query}, nil
}

// newStoreBuilder is the SQL driver's one opener of a user store, so every
// store a connection opens takes the serializer the connection's options give
// at the moment it opens (Java's RecordLayerDatabase.loadStore ->
// StoreConfig.create). The catalog store is opened elsewhere and stays plain,
// as Java's is. Outside a connection, the fleet opens user stores with
// fleet.Options.Serializer, and CREATE SCHEMA's store writes no record.
func (c *EmbeddedConnection) newStoreBuilder() (*recordlayer.StoreBuilder, error) {
	serializer, err := serializerFromOptions(c.Options())
	if err != nil {
		return nil, err
	}
	return recordlayer.NewStoreBuilder().SetDatabase(c.sess.DB).SetSerializer(serializer), nil
}

// Close marks the connection as closed and rolls back any open transaction,
// which sets its terminal flag: a result set from it must not resume in a
// fresh auto-commit transaction (RFC-198 Decision 3).
func (c *EmbeddedConnection) Close() (err error) {
	defer c.recoverInto(&err)
	c.closed.Store(true)
	if tx := c.activeTx; tx != nil {
		return tx.Rollback()
	}
	return nil
}

// Begin implements driver.Conn by delegating to BeginTx with default options.
func (c *EmbeddedConnection) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx implements driver.ConnBeginTx. Opens an FDB transaction that spans
// all subsequent statements until Commit or Rollback is called. Only
// LevelDefault and LevelSerializable are accepted. ReadOnly is accepted on a
// read-only connection (SetReadOnly), which enforces it, and refused (0A000)
// on any other: database/sql forbids ignoring it and nothing enforces it there.
// ctx bounds the transaction until it ends (bindContext).
func (c *EmbeddedConnection) BeginTx(ctx context.Context, opts driver.TxOptions) (_ driver.Tx, err error) {
	defer c.recoverInto(&err)
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	if c.activeTx != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"nested transactions are not supported")
	}
	switch sql.IsolationLevel(opts.Isolation) { //nolint:exhaustive
	case sql.LevelDefault, sql.LevelSerializable:
		// FDB is always serializable — this is fine.
	default:
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"isolation level %v is not supported; use LevelDefault or LevelSerializable",
			sql.IsolationLevel(opts.Isolation))
	}
	if opts.ReadOnly && !c.readOnly {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation, "read-only transactions are not supported")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx, err := c.beginTransaction(ctx)
	if err != nil {
		return nil, err
	}
	tx.bindContext(ctx)
	return tx, nil
}

// SetDefaultSchema sets the initial schema that is restored by ResetSession.
// Called by the driver when the DSN contains ?schema=.
//
// The value is kept as given, as Java keeps it:
// RecordLayerStorageCluster.parseConnectionQueryString upper-cases the
// option's NAME and not its value, and loadSchema looks the value up
// verbatim (RecordLayerStorageCluster.java:76-124). A schema created
// unquoted is stored folded, in both engines, so ?schema=test1 does not
// reach the schema `create schema /FRL/db/test1` stored as TEST1 (measured
// against the JVM: conformance "the DSN's schema option reaches the schema
// Java's does"). Go folded the value as an SQL identifier, which reached
// schemas Java's connect refuses.
func (c *EmbeddedConnection) SetDefaultSchema(s string) {
	c.sess.DefaultSchema = s
	c.sess.Schema = s
}

// ResetSession implements driver.SessionResetter. Resets per-borrow state so
// pooled connections start clean:
//   - schema → defaultSchema (original CONNECT value)
//   - activeTx → rolled back (prevents a leaked transaction bleeding into
//     the next checkout)
//   - schemaCache → cleared (schema evolution between checkouts would
//     otherwise serve a stale descriptor)
//   - options → the set the connection was opened with (SetOptions); a
//     SetOption through Conn.Raw must not reach the next borrower
//   - statement timeout, result-byte cap, fail-on-scan-limit, plan and
//     execution-stats loggers and slow-query threshold → New's values, which
//     the connector never changes
//
// A connection left in an unknown state by a recovered panic reports
// driver.ErrBadConn, the one error database/sql discards a connection for.
func (c *EmbeddedConnection) ResetSession(_ context.Context) (err error) {
	defer func() {
		if c.closed.Load() {
			err = driver.ErrBadConn
		}
	}()
	defer c.recoverInto(&err)
	if c.closed.Load() {
		return driver.ErrBadConn
	}
	c.sess.Schema = c.sess.DefaultSchema
	if tx := c.activeTx; tx != nil {
		// We're about to release the connection back to the pool and must
		// not leak the open FDB tx; Rollback sets its terminal flag
		// (RFC-198 Decision 3).
		_ = tx.Rollback()
	}
	c.sess.ResetSchemaCache()
	// A connection's own cache is dropped with its borrow. The engine-wide
	// cache is not: its keys carry the schema, the metadata version and the
	// planner options, so the next borrower cannot be served a plan built for
	// another schema state, and clearing it here would empty every
	// connection's plans at every pool checkout.
	if c.SharedPlanCache() == nil {
		c.invalidatePlanCache()
	}
	// A SetOption or setter call made through Conn.Raw lasts for that borrow
	// only; ResetSession restores the connector/engine defaults.
	c.options = c.baseOptions
	c.failOnScanLimitReached = c.baseFailOnScanLimitReached
	c.statementTimeout = c.baseStatementTimeout
	c.maxResultBytes = c.baseMaxResultBytes
	c.planLogger = c.basePlanLogger
	c.execStatsLogger = c.baseExecStatsLogger
	c.slowQueryThresholdMicros = c.baseSlowQueryThresholdMicros
	return nil
}

// IsValid implements driver.Validator. Returns true if the connection
// is open; the FDB client is stateless so a non-closed connection is
// always usable (catalog init is lazy, not a validity condition).
func (c *EmbeddedConnection) IsValid() bool {
	return !c.closed.Load()
}

// PrepareContext implements driver.ConnPrepareContext.
func (c *EmbeddedConnection) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	return c.Prepare(query)
}

// SetSchema switches the session's schema, as Java's
// EmbeddedRelationalConnection.setSchema does (EmbeddedRelationalConnection
// .java:245-268). The name is taken as given, like the DSN's schema option: a
// schema created unquoted is named in upper case. A schema the connection's
// database does not hold is refused with UNDEFINED_SCHEMA "Schema <s> does not
// exist in <path>", leaving the session on the schema it had; the empty name
// (Java's null) clears the schema without a check. The check reads the catalog
// in the open transaction when there is one (Java's
// runIsolatedInTransactionIfPossible), in its own otherwise.
func (c *EmbeddedConnection) SetSchema(s string) (err error) {
	defer c.recoverInto(&err)
	if c.closed.Load() {
		// Java's checkOpen: "Connection is closed!", INTERNAL_ERROR.
		return api.NewError(api.ErrCodeInternalError, "Connection is closed!")
	}
	if s == "" {
		c.sess.Schema = ""
		return nil
	}
	ctx := context.Background()
	if err := c.ensureCatalogInit(ctx); err != nil {
		return err
	}
	var exists bool
	if _, err := c.runInTx(ctx, func(rctx *recordlayer.FDBRecordContext) (any, error) {
		var err error
		exists, err = c.sess.Catalog.DoesSchemaExist(catalog.NewFDBTransaction(rctx), c.sess.DBPath, s)
		return nil, err
	}); err != nil {
		return err
	}
	if !exists {
		return api.NewErrorf(api.ErrCodeUndefinedSchema, "Schema %s does not exist in %s", s, c.sess.DBPath)
	}
	c.sess.Schema = s
	return nil
}

// GetSchema returns the current schema label.
func (c *EmbeddedConnection) GetSchema() string { return c.sess.Schema }

// GetDBPath returns the current database path.
func (c *EmbeddedConnection) GetDBPath() string { return c.sess.DBPath }

// CheckNamedValue implements driver.NamedValueChecker.
func (c *EmbeddedConnection) CheckNamedValue(*driver.NamedValue) error {
	// Every value reaches parameter binding as passed, so its Go type decides
	// its SQL type (int32 is INT, int64 LONG, a slice an ARRAY, ...).
	return nil
}

// Static interface checks.
var (
	_ driver.Conn               = (*EmbeddedConnection)(nil)
	_ driver.ExecerContext      = (*EmbeddedConnection)(nil)
	_ driver.QueryerContext     = (*EmbeddedConnection)(nil)
	_ driver.Pinger             = (*EmbeddedConnection)(nil)
	_ driver.ConnBeginTx        = (*EmbeddedConnection)(nil)
	_ driver.SessionResetter    = (*EmbeddedConnection)(nil)
	_ driver.Validator          = (*EmbeddedConnection)(nil)
	_ driver.ConnPrepareContext = (*EmbeddedConnection)(nil)
	_ driver.NamedValueChecker  = (*EmbeddedConnection)(nil)
	_ driver.Tx                 = (*embeddedTx)(nil)
)
