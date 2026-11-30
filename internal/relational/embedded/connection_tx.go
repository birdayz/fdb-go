// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"sync/atomic"

	"fdb.dev/pkg/recordlayer/metadatapb"

	fdb "fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"

	"fdb.dev/internal/relational/exceptionutil"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// embeddedTx is the driver.Tx returned by BeginTx. It holds the open FDB
// record context for the duration of the explicit transaction.
type embeddedTx struct {
	conn *EmbeddedConnection
	rctx *recordlayer.FDBRecordContext

	// terminated records that this transaction has ENDED: by Commit, by
	// Rollback (which Close, ResetSession and a poisoned connection go
	// through), or by abort when a context ended it. It exists because a
	// result set (paginatingRows) outlives the Execute that made it: pages are
	// fetched from Next after QueryContext returned, so a SELECT whose
	// transaction ended mid-iteration would otherwise resume reading in a
	// fresh auto-commit transaction — silently, at a different read version,
	// right after its reads were made transactional. An asserted boundary,
	// never a silent fallback (RFC-198 Decision 3).
	//
	// The flag lives on the transaction, not the connection: the connection
	// outlives the transaction and is reused from the pool, so a
	// connection-level flag would be cleared by the next BeginTx and a stale
	// paginatingRows would see it cleared and resume. The flag has to live on
	// the object whose death it records. It is the ONE lifecycle every
	// transaction-scoped object dies on (result sets here; the schema-cache
	// binding and the per-transaction store follow the same flag).
	terminated atomic.Bool

	// abortCause is why a context ended the transaction (abort); nil when it
	// ended through a door.
	abortCause atomic.Pointer[error]

	// detachCtx stops the BeginTx context binding (bindContext) and waits for
	// an abort it already started; nil when nothing is bound.
	detachCtx func()

	// uncancelled records that an abort's Cancel did not return (it panicked).
	uncancelled atomic.Bool

	// scanState is the TRANSACTION-scoped scanned-records/scanned-bytes/time
	// counter set (RFC-198 Decision 5). Minted lazily on first use through
	// NewScanLimiterStateIn(env) — the seamed constructor — and shared by
	// every page of every statement in this transaction, so N pages get one
	// budget against FDB's 5-second wall instead of N fresh 4s budgets. Its
	// time anchor is re-anchored to the client's read-version instant at each
	// page preflight (paginatingRows.preflightTxBudget); the counters are
	// Java's transaction-scoped ExecuteState by another name
	// (ExecuteProperties.java Builder copies the state reference, and
	// newExecuteProperties runs once per transaction). Auto-commit statements
	// never see this field: each of their pages builds its own fresh state,
	// the first in the statement's shared planning transaction when it has one
	// (statement_read.go), the others in transactions of their own.
	//
	// NOT to be confused with paginatingRows.execState (RFC-130's memory byte
	// budget), which deliberately stays STATEMENT-scoped: a memory budget is a
	// property of one statement's buffering operators, and sharing it across a
	// transaction would make the third statement fail for memory the first two
	// released.
	scanState *recordlayer.ScanLimiterState

	// tempFunctions are this transaction's CREATE TEMPORARY FUNCTIONs,
	// dropped with it; tempMD is the schema metadata with them added.
	tempFunctions []*metadatapb.PUserDefinedFunction
	tempMD        *recordlayer.RecordMetaData
	tempBase      *recordlayer.RecordMetaData

	// schemaCache is the TRANSACTION-scoped catalog cache (RFC-198 Decision
	// 8b). While this transaction is open, catalog resolution consults THIS
	// map and never the session cache in either direction: a session-cache hit
	// populated by an earlier transaction (or an auto-commit statement) would
	// hand back metadata from a different read version with no FDB read and no
	// conflict range — the plan-at-snapshot-A / rows-at-snapshot-B skew whose
	// failure mode is zero rows with no error. A miss here reads the catalog
	// INSIDE the transaction, which both pins the schema to the transaction's
	// snapshot and adds the read conflict range that makes a concurrent DDL
	// conflict this transaction with 40001 — the accepted, correct cost.
	// Java's shape: RecordLayerSchema caches per transaction and drops the
	// binding via a transaction close listener (RecordLayerSchema.java:98-108);
	// here the map simply dies with the embeddedTx — one lifecycle for every
	// transaction-scoped object.
	schemaCache map[string]api.Schema

	// stores is the TRANSACTION-scoped record-store cache (RFC-198 Decision
	// 10), keyed by store subspace. Every page of every statement in this
	// transaction reuses one open store per subspace instead of rebuilding it
	// per page.
	//
	// Per-page rebuilding is free in auto-commit — each page after the first is
	// its own transaction and the store must be rebuilt anyway (the first
	// reuses the planner's, statement_read.go) — and stops being free
	// the moment pages share one transaction: each Open() reads the store
	// header, so an N-page in-transaction SELECT would spend N header reads
	// out of the same 5-second window the query itself is competing for. The
	// cost would land on the scarcest resource this RFC introduces.
	//
	// Java caches the store too (RecordLayerSchema.loadStore:99-107), but only
	// for the duration of ONE statement: AbstractEmbeddedStatement.java:82
	// loads the schema in a try-with-resources and RecordLayerSchema.close()
	// (:90-91) nulls currentStore when the statement ends. So reuse across the
	// pages of one statement is Java's shape; reuse across statements in one
	// transaction, which is what this map does, is a Go extension beyond Java.
	//
	// It is sound because the store carries no statement-scoped state —
	// context, metadata, subspace, store header, index states and the
	// per-transaction index maintainer cache are all transaction-scoped facts —
	// so widening the cache from statement to transaction changes lifetime,
	// not semantics.
	//
	// One lifecycle, as everywhere else here: the map dies with the
	// embeddedTx, and no page can reach it after the terminal flag is set
	// because runInCapturedTx refuses the transaction first. It is ALSO
	// dropped by invalidateSchemaCache, because a DDL issued inside an
	// explicit transaction auto-commits in its own transaction (Decision 8f)
	// and would otherwise leave this store holding metadata its own DDL
	// replaced for the rest of the transaction. That drop is LOAD-BEARING and
	// not defence in depth: it is exactly the cross-statement reuse above that
	// opens the window, since Java rebuilds the store at the next statement
	// and so cannot reach the stale-metadata state at all.
	stores map[string]*recordlayer.FDBRecordStore
}

// storeIn returns the record store for ss inside rctx, reusing this
// transaction's open store when there is one (RFC-198 Decision 10). tx == nil
// is auto-commit: a store opened in the statement's shared transaction is kept
// there, so the first page reuses the store planning opened
// (statement_read.go); each later page runs its own transaction and opens
// the store afresh.
func (c *EmbeddedConnection) storeIn(rctx *recordlayer.FDBRecordContext, tx *embeddedTx, ss subspace.Subspace) (*recordlayer.FDBRecordStore, error) {
	if tx != nil {
		if store, ok := tx.stores[string(ss.Bytes())]; ok {
			return store, nil
		}
	} else if store := c.statementStore(rctx, ss); store != nil {
		// The statement's shared transaction: the planner's open serves the
		// first page, as a transaction's open serves its pages.
		return store, nil
	}
	builder, err := c.newStoreBuilder()
	if err != nil {
		return nil, err
	}
	store, err := builder.
		SetContext(rctx).
		SetSubspace(ss).
		SetMetaDataProvider(c.cachedMetaData()).
		// Revalidation must observe FDB, not a database-level state-cache
		// entry that can outlive a non-cacheable store's state transition.
		//
		// It belongs HERE rather than at the call site now that every store is
		// opened through this one function: the transaction-scoped reuse above
		// is a different lifetime question (one store per subspace per
		// transaction, dying with the transaction) and does not answer this one.
		// Reusing a store whose state was read through the database-level cache
		// would carry that staleness across every page of the transaction.
		SetStoreStateCache(recordlayer.PassThroughStoreStateCache()).
		Open()
	if err != nil {
		return nil, err
	}
	// No background merger runs for embedded relational, so a GUARDIANN
	// vector index pays down its deferred maintenance in the writing
	// transaction (Java BackingRecordStore.load).
	store.GetIndexDeferredMaintenanceControl().SetAutoMergeDuringCommit(true)
	if tx != nil {
		if tx.stores == nil {
			tx.stores = make(map[string]*recordlayer.FDBRecordStore)
		}
		tx.stores[string(ss.Bytes())] = store
	} else {
		c.rememberStatementStore(rctx, ss, store)
	}
	return store, nil
}

// scanStateIn returns the transaction-scoped ScanLimiterState, minting it on
// first use through the seamed constructor so the sim clock governs the anchor
// and every elapsed measurement.
func (tx *embeddedTx) scanStateIn(env *recordlayer.Env) *recordlayer.ScanLimiterState {
	if tx.scanState == nil {
		tx.scanState = recordlayer.NewScanLimiterStateIn(env)
	}
	return tx.scanState
}

// terminate marks the transaction ended. Idempotent.
func (tx *embeddedTx) terminate() { tx.terminated.Store(true) }

// abort ends the transaction because ctx ended: cancelling it is the only way
// to fail an FDB call in flight (DIVERGENCES.md, RFC-272). Goroutine-safe; the
// Rollback that follows releases it from the connection.
func (tx *embeddedTx) abort(ctx context.Context) {
	cause := exceptionutil.ContextCancellationError(ctx)
	tx.abortCause.CompareAndSwap(nil, &cause)
	tx.terminate()
	if tx.rctx != nil { // the warm-up's planning-only transaction has none
		// Set until Cancel returns, so a Cancel that panicked is retried when
		// the transaction is released (retryCancel).
		tx.uncancelled.Store(true)
		tx.rctx.Cancel()
		tx.uncancelled.Store(false)
	}
}

// abortOnContextGoroutine is abort on an AfterFunc goroutine, outside every
// recoverInto: a panic closes the connection atomically (activeTx is not ours).
func (tx *embeddedTx) abortOnContextGoroutine(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			logRecoveredPanic(r)
			tx.conn.closed.Store(true)
		}
	}()
	tx.abort(ctx)
}

// retryCancel cancels the FDB transaction when an abort's Cancel panicked; a
// call in flight on it still ends only with its own FDB error.
func (tx *embeddedTx) retryCancel() {
	if tx.uncancelled.Swap(false) {
		tx.rctx.Cancel()
	}
}

// endedError is the 25F01 a statement or Commit on an ended transaction gets.
func (tx *embeddedTx) endedError() error {
	if cause := tx.abortCause.Load(); cause != nil {
		return api.WrapError(api.ErrCodeTransactionInactive,
			"transaction has ended: a context ended while the transaction was open", *cause)
	}
	return api.NewError(api.ErrCodeTransactionInactive,
		"transaction has ended: it was committed, rolled back or closed")
}

// bindContext ends the transaction when ctx ends (database/sql's BeginTx
// contract), so a statement blocked in FDB cannot hold up its rollback.
func (tx *embeddedTx) bindContext(ctx context.Context) {
	if ctx.Done() == nil {
		return
	}
	stop := afterContext(ctx, func() { tx.abortOnContextGoroutine(ctx) })
	tx.detachCtx = func() { stop() }
}

// afterContext runs f when ctx ends. Call stop once: it detaches f, waits
// for an f already running, and reports whether f ran.
func afterContext(ctx context.Context, f func()) (stop func() bool) {
	done := make(chan struct{})
	stopAfter := context.AfterFunc(ctx, func() {
		defer close(done)
		f()
	})
	return func() bool {
		if stopAfter() {
			return false
		}
		<-done
		return true
	}
}

// detachContext undoes bindContext, waiting for an abort already running.
func (tx *embeddedTx) detachContext() {
	if detach := tx.detachCtx; detach != nil {
		tx.detachCtx = nil
		detach()
	}
}

// runBound runs fn with ctx bound to the transaction: if ctx ends first, the
// transaction is aborted and the call returns ctx's error.
func (tx *embeddedTx) runBound(ctx context.Context, fn func(*recordlayer.FDBRecordContext) (any, error)) (result any, err error) {
	stop := afterContext(ctx, func() { tx.abortOnContextGoroutine(ctx) })
	defer func() {
		if stop() {
			result, err = nil, ctx.Err()
		}
	}()
	result, err = fn(tx.rctx)
	if err != nil && tx.terminated.Load() {
		// The BeginTx context or a door ended the transaction while fn ran.
		return nil, tx.endedError()
	}
	return result, err
}

// release detaches the transaction from its connection, unless a newer
// transaction has replaced it there: a stale handle must not end that one.
func (tx *embeddedTx) release() {
	if tx.conn.activeTx == tx {
		tx.conn.activeTx = nil
	}
}

// Commit runs pre-commit hooks, flushes version mutations, commits the FDB
// transaction, runs post-commit hooks, and releases it from the connection.
// The transaction is terminal whether or not the commit succeeded: an
// explicit transaction never retries (there is no OnError loop on this path —
// the driver does not hold the statements it would have to replay), so a
// failed commit leaves a dead handle, not a resumable one. A transaction that
// has already ended is not committed again (25F01). On a read-only connection
// Commit cancels the transaction instead and succeeds: nothing it wrote, such
// as a store-header upgrade made while opening a store, persists.
func (tx *embeddedTx) Commit() (err error) {
	defer func() {
		tx.terminate()
		tx.release()
	}()
	// Before the release above, so a panic's poison still finds and cancels
	// this transaction.
	defer tx.conn.recoverInto(&err)
	// A dispatched commit's outcome must not be replaced by a context error,
	// so the BeginTx binding goes first.
	tx.detachContext()
	if tx.terminated.Load() {
		tx.retryCancel()
		return tx.endedError()
	}
	if tx.conn.readOnly {
		tx.rctx.Cancel()
		return nil
	}
	return relexec.TranslateFDBError(tx.rctx.CommitWithHooks())
}

// Rollback cancels the FDB transaction and releases it from the connection. An
// ended transaction is only released, or cancelled again if its abort's Cancel panicked.
func (tx *embeddedTx) Rollback() (err error) {
	defer tx.conn.recoverInto(&err)
	tx.detachContext()
	ended := tx.terminated.Swap(true)
	tx.release()
	if !ended && tx.rctx != nil { // the warm-up's planning-only transaction has none
		tx.rctx.Cancel()
	}
	tx.retryCancel()
	return nil
}

// runInTx executes fn inside the open explicit transaction (if one exists),
// as runInCapturedTx does with no explicit transaction otherwise.
// In explicit-transaction mode, fn errors propagate without retry.
func (c *EmbeddedConnection) runInTx(ctx context.Context, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
	return c.runInCapturedTx(ctx, c.activeTx, c.Options(), fn)
}

// runInCapturedTx executes fn inside tx when one was captured. When tx is nil
// (auto-commit: no transaction was ever open), fn joins the armed auto-commit
// statement's shared transaction (statement_read.go) when it has one, and is
// not committed here: the statement's first page or its end commits it.
// Otherwise fn runs in a new auto-commit transaction via fdbDB.Run. A captured
// transaction that has since ended is an ERROR (25F01), never a silent
// fallback to a fresh transaction: the caller captured the transaction
// precisely because its reads belong to it, and resuming them at a different
// read version would splice one logical result set across two snapshots with
// no error (RFC-198 Decision 3). One policy for every route — the
// paginating SELECT/DML page loop and the system-table reads come through
// here; an auto-commit statement's first page tries its shared transaction
// first (runPage, runFirstPage).
//
// In explicit-transaction mode fn errors propagate WITHOUT retry: a retry
// would have to re-run the whole transaction, and the driver does not hold the
// statements the application has not issued yet. A statement whose context
// has ended or ends while fn runs ends the transaction (runBound).
//
// opts are the options of the statement the work belongs to; an auto-commit
// transaction is configured from them (transactionConfigurer) on every attempt.
func (c *EmbeddedConnection) runInCapturedTx(ctx context.Context, tx *embeddedTx, opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
	if tx != nil {
		if tx.terminated.Load() {
			return nil, tx.endedError()
		}
		if err := ctx.Err(); err != nil {
			tx.abort(ctx)
			return nil, err
		}
		return tx.runBound(ctx, fn)
	}
	if result, err, ok := c.runStatementRead(ctx, opts, fn); ok {
		return result, err
	}
	return c.runner(opts).Run(ctx, fn)
}

// transactionConfigurer is Java's RecordLayerTransactionManager building each
// connection transaction's FDBRecordContextConfig from the connection options.
func transactionConfigurer(opts *api.Options) recordlayer.TransactionConfigurer {
	return func(o fdb.TransactionOptions) error {
		// Tags reach the cluster's ratekeeper only if set before the first read.
		if tags, ok := opts.Get(api.OptTransactionTags).([]string); ok {
			for _, tag := range tags {
				if err := o.SetTag(tag); err != nil {
					return err
				}
			}
		}
		// FDBRecordContext: -1 (DEFAULT_TR_TIMEOUT_MILLIS) inherits the database's
		// timeout, 0 disables it, and a positive value is the transaction's own.
		if ms := api.OptInt64(opts, api.OptTransactionTimeout, -1); ms != -1 {
			if err := o.SetTimeout(ms); err != nil {
				return err
			}
		}
		return nil
	}
}

// configuredRunner runs auto-commit work for a statement, so its transactions
// carry the connection's timeout and tags like the statement's own. A
// read-only connection's runner cancels each transaction instead of committing
// it (runCancelled).
type configuredRunner struct {
	db       *recordlayer.FDBDatabase
	opts     *api.Options
	readOnly bool
}

// runner is the connection's configuredRunner for work under opts.
func (c *EmbeddedConnection) runner(opts *api.Options) configuredRunner {
	return configuredRunner{db: c.sess.DB, opts: opts, readOnly: c.readOnly}
}

func (r configuredRunner) Run(ctx context.Context, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
	if r.readOnly {
		return runCancelled(ctx, r.db, configured(r.opts, fn))
	}
	return r.db.Run(ctx, configured(r.opts, fn))
}

func (r configuredRunner) RunRead(ctx context.Context, fn func(fdb.ReadTransaction) (any, error)) (any, error) {
	configure := transactionConfigurer(r.opts)
	return r.db.RunRead(ctx, func(rtx fdb.ReadTransaction) (any, error) {
		if err := configure(rtx.Options()); err != nil {
			return nil, err
		}
		return fn(rtx)
	})
}

// configured wraps a DB.Run body so each attempt's fresh transaction is
// configured before the body reads.
func configured(opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) func(*recordlayer.FDBRecordContext) (any, error) {
	configure := transactionConfigurer(opts)
	return func(rctx *recordlayer.FDBRecordContext) (any, error) {
		if err := rctx.Configure(configure); err != nil {
			return nil, err
		}
		return fn(rctx)
	}
}

// beginTransaction opens a transaction and makes it the connection's active
// one; its record context carries ctx.
func (c *EmbeddedConnection) beginTransaction(ctx context.Context) (*embeddedTx, error) {
	// CreateWritableTransaction (not CreateTransaction) so explicit SQL transactions
	// (database/sql BeginTx → COMMIT) work on ANY backend, including the libfdb_c
	// escape hatch. BeginTx spans multiple driver calls, so it needs a long-lived
	// handle and cannot use the closure-based Run gold path; the backend-agnostic
	// interface form is what keeps it from being silently pure-Go-only.
	fdbTx, err := c.sess.DB.CreateWritableTransaction()
	if err != nil {
		return nil, err
	}
	fdbTx.Options().SetReadSystemKeys()
	// NewRecordContext, not NewFDBRecordContext: it threads every piece of
	// per-database state the record layer expects a context to inherit — the DST
	// env AND the StoreTimer — so an explicit BeginTx transaction is instrumented
	// on exactly the same terms as an autocommit statement (which goes through
	// FDBDatabase.Run and inherits the timer there). Naming the fields one by one
	// here is what previously left this path running with env==nil.
	rctx := c.sess.DB.NewRecordContextIn(ctx, fdbTx)
	if err := rctx.Configure(transactionConfigurer(c.Options())); err != nil {
		fdbTx.Cancel()
		return nil, err
	}
	tx := &embeddedTx{conn: c, rctx: rctx}
	c.activeTx = tx
	return tx, nil
}
