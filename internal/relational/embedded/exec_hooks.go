package embedded

import (
	"context"
	"time"

	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// Execution stats and scalar subqueries are part of this package's API; the
// statement executor owns their definitions.
type (
	// ExecutionStats is relexec.ExecutionStats.
	ExecutionStats = relexec.ExecutionStats
	// ExecutionStatsLogger is relexec.ExecutionStatsLogger.
	ExecutionStatsLogger = relexec.ExecutionStatsLogger
	// PlannedScalarSubquery is relexec.PlannedScalarSubquery.
	PlannedScalarSubquery = relexec.PlannedScalarSubquery

	// cascadesPlan is the executable plan this package plans into.
	cascadesPlan = relexec.CascadesPlan
)

// execHooks is the connection state the statement executor
// (internal/relational/executor) reads and the work it delegates back here. It
// is built once per connection; every hook reads the connection's state at call
// time.
func (c *EmbeddedConnection) execHooks() *relexec.Hooks {
	if h := c.execHooksCache.Load(); h != nil {
		return h
	}
	h := &relexec.Hooks{
		Options:                  c.Options,
		FailOnScanLimitReached:   func() bool { return c.failOnScanLimitReached },
		StatementTimeout:         func() time.Duration { return c.statementTimeout },
		MaxResultBytes:           func() int64 { return c.maxResultBytes },
		StatementNow:             c.statementNow,
		Env:                      c.execEnv,
		ExecStatsLogger:          func() relexec.ExecutionStatsLogger { return c.execStatsLogger },
		SlowQueryThresholdMicros: func() int64 { return c.slowQueryThresholdMicros },
		ActiveTx: func() relexec.Tx {
			if c.activeTx == nil {
				return nil
			}
			return c.activeTx
		},
		BeginTransaction: func(ctx context.Context) (relexec.Tx, error) {
			tx, err := c.beginTransaction(ctx)
			if err != nil {
				return nil, err
			}
			return tx, nil
		},
		SessionSchemaSubspace: c.sessionSchemaSubspace,
		EnsureMetaData:        c.ensureMetaData,
		RunPage: func(ctx context.Context, tx relexec.Tx, opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
			etx, _ := tx.(*embeddedTx)
			return c.runPage(ctx, etx, opts, fn)
		},
		StoreIn: func(rctx *recordlayer.FDBRecordContext, tx relexec.Tx, ss subspace.Subspace) (*recordlayer.FDBRecordStore, error) {
			etx, _ := tx.(*embeddedTx)
			return c.storeIn(rctx, etx, ss)
		},
		RecoverInto: c.recoverInto,
	}
	if !c.execHooksCache.CompareAndSwap(nil, h) {
		return c.execHooksCache.Load()
	}
	return h
}

// execEnv is the simulation environment of the connection's database; nil
// without a session or database, which is production (the wall clock).
func (c *EmbeddedConnection) execEnv() *recordlayer.Env {
	if c.sess == nil || c.sess.DB == nil {
		return nil
	}
	return c.sess.DB.Env()
}

// execLogSQL returns the canonical query text for an execution record, or ""
// when execution logging is disabled. Gating here is what keeps the disabled
// path free of the substring allocation canonicalTextOf performs.
func (c *EmbeddedConnection) execLogSQL(parseCtx any) string {
	if c == nil || c.execStatsLogger == nil {
		return ""
	}
	return canonicalTextOf(parseCtx)
}

// The executor drives a transaction through relexec.Tx.

func (tx *embeddedTx) Abort(ctx context.Context) { tx.abort(ctx) }

func (tx *embeddedTx) ScanStateIn(env *recordlayer.Env) *recordlayer.ScanLimiterState {
	return tx.scanStateIn(env)
}

func (tx *embeddedTx) BindContext(ctx context.Context) { tx.bindContext(ctx) }

func (tx *embeddedTx) DetachContext() { tx.detachContext() }

var _ relexec.Tx = (*embeddedTx)(nil)
