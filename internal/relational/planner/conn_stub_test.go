package planner

import (
	"context"
	"errors"
	"testing"
	"time"

	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/metadata"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// stubConn is the DB-less connection state the planner tests plan against: no
// session database, no transaction and an empty schema cache. It stands for the
// connection the embedded engine's hooks wrap.
type stubConn struct {
	sess                     *session.Session
	md                       *recordlayer.RecordMetaData
	offlineAllIndexes        bool
	options                  *api.Options
	planCache                QueryPlanCache
	planLogger               PlanGenerationLogger
	slowQueryThresholdMicros int64
	parses                   ParseCache
	releaseParams            []func()
	execHooks                *relexec.Hooks
}

var errStubNoDatabase = errors.New("stub connection: no database")

// defaultSlowQueryThresholdMicros is the connection's default slow-query
// threshold, from the options package.
func defaultSlowQueryThresholdMicros() int64 {
	if v, ok := api.DefaultOptionValues()[api.OptLogSlowQueryThresholdMicros].(int64); ok {
		return v
	}
	return 0
}

func (c *stubConn) opts() *api.Options {
	if c.options == nil {
		return api.NoOptions()
	}
	return c.options
}

func (c *stubConn) hooks() *Hooks {
	c.execHooks = &relexec.Hooks{
		Options:         c.opts,
		ExecStatsLogger: func() relexec.ExecutionStatsLogger { return nil },
	}
	return &Hooks{
		Options:                   c.opts,
		Session:                   func() *session.Session { return c.sess },
		ReadOnly:                  func() bool { return false },
		InTransaction:             func() bool { return false },
		OfflineAllIndexesReadable: func() bool { return c.offlineAllIndexes },
		CachedMetaData:            func() *recordlayer.RecordMetaData { return c.md },
		CachedSchemaTemplate:      func() *metadata.RecordLayerSchemaTemplate { return nil },
		EnsureMetaData:            func(context.Context) error { return nil },
		CachedLoadSchema: func(context.Context, api.Transaction, string, string) (api.Schema, error) {
			return nil, errStubNoDatabase
		},
		ParseCache:         func() *ParseCache { return &c.parses },
		AddReleaseParams:   func(release func()) { c.releaseParams = append(c.releaseParams, release) },
		PlanCacheComponent: func() (string, bool) { return "", true },
		PlanCache: func() QueryPlanCache {
			if c.planCache == nil {
				c.planCache = NewPlanCache(256)
			}
			return c.planCache
		},
		PlanLogger:               func() PlanGenerationLogger { return c.planLogger },
		SlowQueryThresholdMicros: func() int64 { return c.slowQueryThresholdMicros },
		StatementNow:             c.statementNow,
		ExecHooks:                func() *relexec.Hooks { return c.execHooks },
		ExecStatement: func(context.Context, antlrgen.IStatementContext) (int64, error) {
			return 0, errStubNoDatabase
		},
		RunInTx: func(context.Context, func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
			return nil, errStubNoDatabase
		},
		RunInCapturedTx: func(context.Context, *api.Options, func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
			return nil, errStubNoDatabase
		},
		StoreIn: func(*recordlayer.FDBRecordContext, subspace.Subspace) (*recordlayer.FDBRecordStore, error) {
			return nil, errStubNoDatabase
		},
		SessionSchemaSubspace: func(context.Context) (subspace.Subspace, error) { return nil, errStubNoDatabase },
		Runner:                func(*api.Options) recordlayer.ReadRunner { return nil },
		StatisticsLocation: func(context.Context) (recordlayer.StatisticsSubspace, subspace.Subspace, error) {
			return recordlayer.StatisticsSubspace{}, nil, errStubNoDatabase
		},
	}
}

// failOnIOHooks is the stub's hooks with every hook that reaches the database
// failing the test when called, for paths whose verdict must cost no I/O.
func (c *stubConn) failOnIOHooks(t *testing.T) *Hooks {
	t.Helper()
	h := c.hooks()
	h.CachedLoadSchema = func(context.Context, api.Transaction, string, string) (api.Schema, error) {
		t.Helper()
		t.Fatal("CachedLoadSchema called: the path did I/O")
		return nil, nil
	}
	h.ExecStatement = func(context.Context, antlrgen.IStatementContext) (int64, error) {
		t.Helper()
		t.Fatal("ExecStatement called: the path did I/O")
		return 0, nil
	}
	h.RunInTx = func(context.Context, func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
		t.Helper()
		t.Fatal("RunInTx called: the path did I/O")
		return nil, nil
	}
	h.RunInCapturedTx = func(context.Context, *api.Options, func(*recordlayer.FDBRecordContext) (any, error)) (any, error) {
		t.Helper()
		t.Fatal("RunInCapturedTx called: the path did I/O")
		return nil, nil
	}
	h.StoreIn = func(*recordlayer.FDBRecordContext, subspace.Subspace) (*recordlayer.FDBRecordStore, error) {
		t.Helper()
		t.Fatal("StoreIn called: the path did I/O")
		return nil, nil
	}
	h.SessionSchemaSubspace = func(context.Context) (subspace.Subspace, error) {
		t.Helper()
		t.Fatal("SessionSchemaSubspace called: the path did I/O")
		return nil, nil
	}
	h.Runner = func(*api.Options) recordlayer.ReadRunner {
		t.Helper()
		t.Fatal("Runner called: the path opened a read transaction")
		return nil
	}
	h.StatisticsLocation = func(context.Context) (recordlayer.StatisticsSubspace, subspace.Subspace, error) {
		t.Helper()
		t.Fatal("StatisticsLocation called: the path went looking for the statistics")
		return recordlayer.StatisticsSubspace{}, nil, nil
	}
	return h
}

// newStubGenerator is the generator planning for c.
func newStubGenerator(c *stubConn) *Generator { return NewGenerator(c.hooks()) }

// statementNow is the statement-stable instant: the session's, or the wall clock
// without a session.
func (c *stubConn) statementNow() time.Time {
	if c.sess == nil {
		return time.Now().UTC()
	}
	return c.sess.StatementNow()
}

// setOptionsForTest replaces the options the generator's connection reports.
func (g *Generator) setOptionsForTest(o *api.Options) {
	g.h.Options = func() *api.Options { return o }
}
