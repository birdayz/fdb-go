package embedded

import (
	"context"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/planner"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// The planner's diagnostic and statistics types are part of this package's API;
// the planner (internal/relational/planner) owns their definitions.
type (
	// PlanCacheEvent is planner.PlanCacheEvent.
	PlanCacheEvent = planner.PlanCacheEvent
	// PlanGenerationInfo is planner.PlanGenerationInfo.
	PlanGenerationInfo = planner.PlanGenerationInfo
	// PlanGenerationLogger is planner.PlanGenerationLogger.
	PlanGenerationLogger = planner.PlanGenerationLogger
	// RelationalPlanCache is planner.RelationalPlanCache.
	RelationalPlanCache = planner.RelationalPlanCache
	// StatisticsStatus is planner.StatisticsStatus.
	StatisticsStatus = planner.StatisticsStatus
	// StatisticsRefusal is planner.StatisticsRefusal.
	StatisticsRefusal = planner.StatisticsRefusal
)

// MaxLoggedSQLLength bounds the SQL text a PlanGenerationInfo carries.
const MaxLoggedSQLLength = planner.MaxLoggedSQLLength

// How the plan cache participated in a Plan() call.
const (
	PlanCacheInconclusive = planner.PlanCacheInconclusive
	PlanCacheSkip         = planner.PlanCacheSkip
	PlanCacheHit          = planner.PlanCacheHit
	PlanCacheMiss         = planner.PlanCacheMiss
)

// Why collected statistics were not used.
const (
	StatisticsOK                 = planner.StatisticsOK
	StatisticsNotCollected       = planner.StatisticsNotCollected
	StatisticsReadFailed         = planner.StatisticsReadFailed
	StatisticsVersionUnavailable = planner.StatisticsVersionUnavailable
	StatisticsStampedInFuture    = planner.StatisticsStampedInFuture
	StatisticsExpired            = planner.StatisticsExpired
	StatisticsIncomplete         = planner.StatisticsIncomplete
	StatisticsEmptySchema        = planner.StatisticsEmptySchema
	StatisticsSyntheticTypes     = planner.StatisticsSyntheticTypes
	StatisticsTorn               = planner.StatisticsTorn
	StatisticsAmbiguousNames     = planner.StatisticsAmbiguousNames
)

// plannerHooks is the connection state the planner (internal/relational/planner)
// reads and the work it delegates back here. It is built once per connection;
// every hook reads the connection's state at call time.
func (c *EmbeddedConnection) plannerHooks() *planner.Hooks {
	if h := c.plannerHooksCache.Load(); h != nil {
		return h
	}
	h := &planner.Hooks{
		Options:                   c.Options,
		Session:                   func() *session.Session { return c.sess },
		ReadOnly:                  func() bool { return c.readOnly },
		InTransaction:             func() bool { return c.activeTx != nil },
		OfflineAllIndexesReadable: func() bool { return c.offlineAllIndexesReadable },
		CachedMetaData:            c.cachedMetaData,
		CachedSchemaTemplate:      c.cachedSchemaTemplate,
		EnsureMetaData:            c.ensureMetaData,
		CachedLoadSchema:          c.cachedLoadSchema,
		ParseCache:                func() *planner.ParseCache { return &c.parses },
		AddReleaseParams:          func(release func()) { c.releaseParams = append(c.releaseParams, release) },
		PlanCache: func() planner.QueryPlanCache {
			if c.planCache == nil {
				c.planCache = planner.NewPlanCache(256)
			}
			return c.planCache
		},
		PlanCacheComponent:       func() (string, bool) { return c.activeTx.planCacheComponent() },
		PlanLogger:               func() planner.PlanGenerationLogger { return c.planLogger },
		SlowQueryThresholdMicros: func() int64 { return c.slowQueryThresholdMicros },
		StatementNow:             c.statementNow,
		ExecHooks:                c.execHooks,
		ExecStatement: func(ctx context.Context, stmt antlrgen.IStatementContext) (int64, error) {
			return c.execStatement(ctx, stmt)
		},
		RunInTx: c.runInTx,
		RunInCapturedTx: func(ctx context.Context, opts *api.Options, fn func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
			return c.runInCapturedTx(ctx, c.activeTx, opts, fn)
		},
		StoreIn: func(rctx *recordlayer.FDBRecordContext, ss subspace.Subspace) (*recordlayer.FDBRecordStore, error) {
			return c.storeIn(rctx, c.activeTx, ss)
		},
		SessionSchemaSubspace: c.sessionSchemaSubspace,
		Runner:                func(opts *api.Options) recordlayer.ReadRunner { return c.runner(opts) },
		StatisticsLocation:    c.statisticsLocation,
	}
	if !c.plannerHooksCache.CompareAndSwap(nil, h) {
		return c.plannerHooksCache.Load()
	}
	return h
}

// newGenerator is the planner's generator for this connection.
func (c *EmbeddedConnection) newGenerator() *planner.Generator {
	return planner.NewGenerator(c.plannerHooks())
}

// NewExplainOnlyGenerator constructs a Generator suitable for capturing
// Plan.Explain() output without executing. The returned Generator is
// backed by a zero-value EmbeddedConnection — Plan.Execute on the
// returned plans is unsupported (no FDB, no catalog, no session
// state). Used by the plan-equivalence harness (RFC-022 section 4.-1) to
// produce plan trees for diffing against Java's planner output.
//
// Catalog-aware predicate trees (buildLogicalPlanFor*WithCatalog
// paths) require non-nil RecordMetaData; this constructor always
// produces text-only logical plans. Use NewExplainOnlyGeneratorWithSchema
// to unlock the catalog-aware branch.
func NewExplainOnlyGenerator() query.Generator {
	return (&EmbeddedConnection{}).newGenerator()
}

// NewExplainOnlyGeneratorWithSchema is the catalog-aware companion to
// NewExplainOnlyGenerator. It parses the supplied CREATE SCHEMA
// TEMPLATE DDL into an in-memory RecordLayerSchemaTemplate (no FDB
// write), wraps it in an api.Schema bound to a synthetic database +
// schema, and seeds the connection's SchemaCache. Subsequent
// statements planned through the returned Generator route through the
// buildLogicalPlanFor*WithCatalog paths so WHERE clauses appear as
// real cascades.predicates.QueryPredicate trees in the Explain output.
//
// schemaDDL must contain exactly one CREATE SCHEMA TEMPLATE
// statement. Multiple-statement DDL or any non-CREATE-SCHEMA-TEMPLATE
// shape returns an error — callers should isolate the schema DDL from
// the SELECT/DML they intend to plan.
func NewExplainOnlyGeneratorWithSchema(schemaDDL string) (query.Generator, error) {
	tmpl, err := planner.BuildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		return nil, err
	}
	const dbPath = "/FRL/explain"
	const schemaName = "s"
	sess := &session.Session{
		DBPath: dbPath,
		Schema: schemaName,
		SchemaCache: map[string]api.Schema{
			session.SchemaCacheKey(dbPath, schemaName): tmpl.GenerateSchema(dbPath, schemaName),
		},
	}
	return (&EmbeddedConnection{sess: sess}).newGenerator(), nil
}
