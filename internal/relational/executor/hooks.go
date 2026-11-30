package relexec

import (
	"context"
	"time"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// Tx is a transaction a statement runs in: the application's explicit
// transaction or the one a DML statement owns. A result set captures it when the
// statement executes and runs every page on it.
type Tx interface {
	Commit() error
	Rollback() error
	// Abort ends the transaction because ctx ended.
	Abort(ctx context.Context)
	// ScanStateIn is the transaction-scoped scan limiter state, minted on first
	// use against env.
	ScanStateIn(env *recordlayer.Env) *recordlayer.ScanLimiterState
	// BindContext makes ctx's end abort the transaction; DetachContext releases
	// that binding.
	BindContext(ctx context.Context)
	DetachContext()
}

// Hooks is the connection state the statement executor reads and the work it
// delegates back to the connection. The connection lives in the embedded
// engine, which imports this package, so the executor reaches it through these
// callbacks instead of importing it. Every field must be set. Each is read at
// the point the executor needs it, never cached, so a later change of the
// connection's state is observed as it was before the extraction.
type Hooks struct {
	// Options is the connection's option set.
	Options func() *api.Options
	// FailOnScanLimitReached, StatementTimeout and MaxResultBytes are the
	// connection's Go-local resource limits.
	FailOnScanLimitReached func() bool
	StatementTimeout       func() time.Duration
	MaxResultBytes         func() int64
	// StatementNow is the statement-stable CURRENT_TIMESTAMP-family instant.
	StatementNow func() time.Time
	// Env is the simulation environment of the connection's database; nil is
	// production (the wall clock).
	Env func() *recordlayer.Env
	// ExecStatsLogger is the installed execution-stats logger, nil when none;
	// SlowQueryThresholdMicros is the connection's slow-query threshold.
	ExecStatsLogger          func() ExecutionStatsLogger
	SlowQueryThresholdMicros func() int64

	// ActiveTx is the connection's explicit transaction, nil when there is none.
	ActiveTx func() Tx
	// BeginTransaction opens a transaction and makes it the connection's active
	// one.
	BeginTransaction func(ctx context.Context) (Tx, error)
	// SessionSchemaSubspace is the subspace of the session's schema.
	SessionSchemaSubspace func(ctx context.Context) (subspace.Subspace, error)
	// EnsureMetaData loads the session schema's metadata when it is not cached.
	EnsureMetaData func(ctx context.Context) error
	// RunPage runs one page's work in tx, or in the statement's auto-commit
	// transaction when tx is nil, configured from opts.
	RunPage func(ctx context.Context, tx Tx, opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error)
	// StoreIn is the record store for ss inside rctx, reused across the pages of
	// tx.
	StoreIn func(rctx *recordlayer.FDBRecordContext, tx Tx, ss subspace.Subspace) (*recordlayer.FDBRecordStore, error)

	// RecoverInto is the connection's panic boundary. The executor defers it
	// directly, so it must be the connection's recover-ing method itself and not
	// a closure that calls it.
	RecoverInto func(err *error)
}
