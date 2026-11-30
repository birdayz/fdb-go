package fdb

import (
	"context"
	"fmt"
	"time"

	"fdb.dev/internal/fdbgo/client"
)

// defaultBootstrapTimeout bounds the initial coordinator connection so an
// unreachable cluster fails fast instead of blocking forever (a control-plane
// footgun). It applies to bootstrap only — never to ongoing operations.
const defaultBootstrapTimeout = 60 * time.Second

// bootstrapContext returns the context for the initial coordinator connection. A
// caller-supplied deadline is respected; a deadline-less context (e.g.
// context.Background()) is bounded by defaultBootstrapTimeout so bootstrap can
// never hang forever. The returned cancel must always be called.
func bootstrapContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultBootstrapTimeout)
}

// OpenDatabase opens a connection using the specified cluster file path.
// APIVersion must have been called first. See WithTLSConfig / WithDialFunc.
//
// Bootstrap is bounded by an internal default timeout (bootstrapContext) — a place
// this client is STRICTER than libfdb_c, which waits indefinitely for the initial
// coordinator connection. Past open there is no internal bound, matching libfdb_c's
// per-transaction defaults (timeoutInSeconds=0.0, maxRetries=-1;
// ReadYourWrites.actor.cpp:2078-2082): reconnection and the transaction retry loop
// run until the cluster returns. So against a permanently down cluster a subsequent
// bare Transact (which uses context.Background()) does not return on its own — bound
// it with TransactCtx, SetTimeout, or SetRetryLimit, as you would have had to in
// libfdb_c. See the package doc at fdb.dev/pkg/fdbgo/fdb. Use OpenDatabaseFromConfig to
// pass a context for bootstrap itself.
func OpenDatabase(clusterFile string, opts ...Option) (Database, error) {
	return openDatabaseWithContext(context.Background(), clusterFile, opts...)
}

// openDatabaseWithContext opens a Database using clusterFile and bounds the
// initial coordinator bootstrap with ctx (or defaultBootstrapTimeout if ctx has
// no deadline). The returned Database uses context.Background() for ongoing
// operations.
func openDatabaseWithContext(ctx context.Context, clusterFile string, opts ...Option) (Database, error) {
	if apiVersion.Load() == 0 {
		return Database{}, Error{Code: 2200} // api_version_unset
	}
	// Bound bootstrap only. The database's long-lived context must NOT be the
	// bootstrap context (which we cancel after connect).
	bootstrapCtx, bootstrapCancel := bootstrapContext(ctx)
	defer bootstrapCancel()
	// Thread the selected API version into the client (RFC-149); the unset check
	// above guarantees it is non-zero, so the client's mandatory-set gate passes.
	db, err := client.OpenDatabase(bootstrapCtx, clusterFile, toClientOptions(opts, int(apiVersion.Load()))...)
	if err != nil {
		return Database{}, convertError(err)
	}
	// Long-lived context for the database — not the bootstrap timeout.
	return Database{d: &internalDB{inner: db, ctx: context.Background()}}, nil
}

// OpenWithConnectionString opens a connection using a cluster connection string
// (e.g., "description:id@host1:port1,host2:port2").
func OpenWithConnectionString(connStr string, opts ...Option) (Database, error) {
	cf, err := ParseClusterString(connStr)
	if err != nil {
		return Database{}, fmt.Errorf("parse connection string: %w", err)
	}
	return OpenDatabaseFromConfig(context.Background(), cf, opts...)
}

// OpenDatabaseFromConfig creates a Database from a ClusterFile.
// The provided ctx is used only for the initial bootstrap (coordinator
// connection); if it has no deadline, bootstrap is bounded by
// defaultBootstrapTimeout so an unreachable cluster fails fast instead of
// hanging forever. The Database uses context.Background() for ongoing operations.
func OpenDatabaseFromConfig(ctx context.Context, cf *ClusterFile, opts ...Option) (Database, error) {
	if apiVersion.Load() == 0 {
		return Database{}, Error{Code: 2200} // api_version_unset
	}
	bootstrapCtx, cancel := bootstrapContext(ctx)
	defer cancel()
	// Thread the selected API version into the client (RFC-149); the unset check
	// above guarantees it is non-zero, so the client's mandatory-set gate passes.
	db, err := client.OpenDatabaseFromConfig(bootstrapCtx, toClientClusterFile(cf), toClientOptions(opts, int(apiVersion.Load()))...)
	if err != nil {
		return Database{}, convertError(err)
	}
	return Database{d: &internalDB{inner: db, ctx: context.Background()}}, nil
}

// WrapDatabase wraps an existing client.Database as an fdb.Database.
// This is useful when code already has a client.Database handle and needs
// to use the fdb facade layer (e.g., for the directory layer).
func WrapDatabase(db *client.Database) Database {
	return WrapDatabaseContext(context.Background(), db)
}

// WrapDatabaseContext supplies the inherited ctx for facade reads, retry loops and snapshots.
// Explicit *Ctx calls override ctx; cancellation does not end an already-dispatched commit's wait.
func WrapDatabaseContext(ctx context.Context, db *client.Database) Database {
	return Database{d: &internalDB{inner: db, ctx: ctx}}
}

// MustOpen opens a database or panics. The dbName parameter is ignored.
func MustOpen(clusterFile string, _ []byte) Database {
	return MustOpenDatabase(clusterFile)
}

// OpenDefault opens the database of the default cluster file: FDB_CLUSTER_FILE
// when set, else ./fdb.cluster when it exists, else the platform default
// (/etc/foundationdb/fdb.cluster on Linux), as libfdb_c resolves it
// (client.LookupClusterFileName). Like Apple's binding, it is OpenDatabase("").
func OpenDefault() (Database, error) {
	return OpenDatabase("")
}

// MustOpenDefault opens the default database or panics.
func MustOpenDefault() Database {
	db, err := OpenDefault()
	if err != nil {
		panic(err)
	}
	return db
}

// MustOpenDatabase opens a database or panics.
func MustOpenDatabase(clusterFile string) Database {
	db, err := OpenDatabase(clusterFile)
	if err != nil {
		panic(err)
	}
	return db
}
