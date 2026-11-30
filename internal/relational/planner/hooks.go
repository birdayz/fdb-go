package planner

import (
	"context"
	"time"

	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/metadata"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// PlannedScalarSubquery and cascadesPlan are the executor's: the planner plans
// into the executable plan the statement executor runs.
type (
	// PlannedScalarSubquery is relexec.PlannedScalarSubquery.
	PlannedScalarSubquery = relexec.PlannedScalarSubquery

	cascadesPlan = relexec.CascadesPlan
)

// Hooks is the connection state the planner reads and the work it delegates
// back to the connection. The connection lives in the embedded engine, which
// imports this package, so the planner reaches it through these callbacks
// instead of importing it. Every field must be set. Each is read at the point
// the planner needs it, so a later change of the connection's state is
// observed as it was before the extraction; the one exception is NewGenerator,
// which captures PlanCache() once at construction.
type Hooks struct {
	// Options is the connection's option set.
	Options func() *api.Options
	// Session is the connection's session; nil without one (explain-only
	// planning).
	Session func() *session.Session
	// ReadOnly reports a read-only connection.
	ReadOnly func() bool
	// InTransaction reports an explicit transaction is open.
	InTransaction func() bool
	// OfflineAllIndexesReadable plans with every index readable and no store, as
	// a stored-query warm-up does.
	OfflineAllIndexesReadable func() bool

	// CachedMetaData is the metadata of the session schema when it is cached,
	// nil otherwise; CachedSchemaTemplate is its schema template.
	CachedMetaData       func() *recordlayer.RecordMetaData
	CachedSchemaTemplate func() *metadata.RecordLayerSchemaTemplate
	// EnsureMetaData loads the session schema's metadata when it is not cached.
	EnsureMetaData func(ctx context.Context) error
	// CachedLoadSchema is the schema of (dbPath, schemaName), through the
	// session's or the active transaction's schema cache.
	CachedLoadSchema func(ctx context.Context, txn api.Transaction, dbPath, schemaName string) (api.Schema, error)

	// ParseCache is the connection's parse cache.
	ParseCache func() *ParseCache
	// AddReleaseParams registers the undo of the statement's parameter bindings.
	AddReleaseParams func(release func())
	// PlanCache is the cache the connection plans through; the connection
	// makes its own when none was installed.
	PlanCache func() QueryPlanCache
	// PlanCacheComponent is the active transaction's temporary functions as a
	// plan-cache key component; ok is false when they cannot be keyed.
	PlanCacheComponent func() (component string, ok bool)
	// PlanLogger is the installed plan-generation logger, nil when none;
	// SlowQueryThresholdMicros is the connection's slow-query threshold.
	PlanLogger               func() PlanGenerationLogger
	SlowQueryThresholdMicros func() int64
	// StatementNow is the statement-stable CURRENT_TIMESTAMP-family instant.
	StatementNow func() time.Time

	// ExecHooks are the statement executor's hooks a plan carries.
	ExecHooks func() *relexec.Hooks
	// ExecStatement runs a DDL or transaction statement.
	ExecStatement func(ctx context.Context, stmt antlrgen.IStatementContext) (int64, error)

	// RunInTx runs fn in the explicit transaction, or the statement's
	// auto-commit transaction; RunInCapturedTx is RunInTx under opts.
	RunInTx         func(ctx context.Context, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error)
	RunInCapturedTx func(ctx context.Context, opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error)
	// StoreIn is the record store for ss inside rctx, reused across the pages of
	// the explicit transaction.
	StoreIn func(rctx *recordlayer.FDBRecordContext, ss subspace.Subspace) (*recordlayer.FDBRecordStore, error)
	// SessionSchemaSubspace is the subspace of the session's schema.
	SessionSchemaSubspace func(ctx context.Context) (subspace.Subspace, error)
	// Runner runs snapshot reads under opts.
	Runner func(opts *api.Options) recordlayer.ReadRunner
	// StatisticsLocation is where this schema's collected statistics and its
	// store live.
	StatisticsLocation func(ctx context.Context) (recordlayer.StatisticsSubspace, subspace.Subspace, error)
}
