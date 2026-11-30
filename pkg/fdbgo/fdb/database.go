package fdb

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"fdb.dev/internal/fdbgo/client"
)

// internalDB wraps client.Database with a context for async operations.
type internalDB struct {
	inner *client.Database
	ctx   context.Context

	// txDefaults is an immutable snapshot of facade-owned fields, published atomically.
	// Native-owned conflict reporting is separate and can observe another default generation.
	//
	// This is NOT thread confinement: in C++ (7.3.77) both fdb_database_set_option
	// and fdb_database_create_transaction run on the CALLER's thread. The C shim
	// passes straight through (bindings/c/fdb_c.cpp:611-617, :631-635);
	// ThreadSafeDatabase::setOption validates and mutates isConfigDB caller-side and
	// only DEFERS the DatabaseContext::setOption body via onMainThreadVoid
	// (ThreadSafeTransaction.cpp:63-85), and createTransaction is entirely caller-side
	// (:58-61).
	//
	// Coherence comes from a narrower mechanism, and it is the one worth porting:
	// the deferred bodies are queued SAME-PRIORITY FIFO onto the network thread (the
	// no-ordering warning at ThreadHelper.actor.h:69-70 is scoped to DIFFERING
	// priorities; ThreadSafeTransaction.cpp:369 states the ordering guarantee), and
	// the whole default list is bulk-copied in ONE non-yielding callback — the RYW
	// constructor's std::copy of getTransactionDefaults()
	// (ReadYourWrites.actor.cpp:1550-1557), which is not an ACTOR and so cannot yield
	// mid-body. A transaction therefore sees the option list as it stood at one
	// instant.
	//
	// Go has no equivalent: any goroutine may set a DB option while another starts a
	// transaction. Publishing a whole snapshot (rather than per-field atomics) is what
	// reproduces that bulk-copy property — a transaction must not pick up the new
	// timeout alongside the old size limit. Readers take one Load; they never hold
	// a lock across the callouts into the client that apply the options.
	//
	// Note this is a property of the single-version path only. C++'s multi-version
	// client is itself racy here: MultiVersionDatabase::createTransaction copies
	// dbState->transactionDefaultOptions BY VALUE with optionLock NOT held
	// (MultiVersionTransaction.actor.cpp:2122-2126) while setOption mutates it under
	// that lock (:2129, :2143). Go implements no multi-version client, so there is
	// nothing to reproduce or work around — but "libfdb_c is immune" is not a claim
	// this code can rest on.
	//
	// nil means "nothing ever set" and reads as the zero txDefaults.
	txDefaults atomic.Pointer[txDefaults]
	// txDefaultsMu serializes the read-modify-write in the setters (the snapshot-RYW
	// net counter is cumulative, so last-write-wins would lose increments).
	txDefaultsMu sync.Mutex
}

// defaults returns the current immutable snapshot of facade-owned transaction defaults.
// Native-owned conflict reporting is not part of this snapshot.
func (d *internalDB) defaults() txDefaults {
	if p := d.txDefaults.Load(); p != nil {
		return *p
	}
	return txDefaults{}
}

// mutateDefaults applies fn to a COPY of the current defaults and publishes the
// result atomically, so a concurrent defaults() reader sees either the whole old
// snapshot or the whole new one — never a half-applied option.
func (d *internalDB) mutateDefaults(fn func(*txDefaults)) {
	d.txDefaultsMu.Lock()
	defer d.txDefaultsMu.Unlock()
	next := d.defaults()
	fn(&next)
	d.txDefaults.Store(&next)
}

// Database is a handle to a FoundationDB database.
// Database is safe for concurrent use by multiple goroutines.
type Database struct {
	d *internalDB
}

// DialFunc overrides the dialer used for every connection (matches net.Dialer.DialContext).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Close closes the database connection, satisfying [io.Closer].
func (db Database) Close() error {
	if db.d != nil && db.d.inner != nil {
		return db.d.inner.Close()
	}
	return nil
}

// CreateTransaction copies database option defaults; reads inherit context.Background() for ordinarily
// opened databases, or WrapDatabaseContext's ctx. TransactCtx/ReadTransactCtx provide explicit bounds.
func (db Database) CreateTransaction() (Transaction, error) {
	tx := db.d.inner.CreateTransaction()
	t := &transaction{
		inner:         tx,
		db:            db,
		ctx:           db.d.ctx,
		versionstamps: true,
	}
	// Apply DB-level option defaults to manually-created transactions too, exactly
	// like the Transact* paths. C++ copies the database transaction defaults into
	// every transaction at construction (ReadYourWrites.actor.cpp); skipping this
	// left a manual CreateTransaction/OnError loop unbounded even when the caller
	// had set SetTransactionTimeout/SetTransactionRetryLimit on the database.
	db.applyTxDefaults(t, true)
	return Transaction{t: t}, nil
}

// Options returns a DatabaseOptions handle for setting database-level defaults.
func (db Database) Options() DatabaseOptions {
	return DatabaseOptions{db: db.d}
}

// SetHedgeEnabled enables budget-funded speculative read requests (default on).
// Disabled, no read hedges; lone replies still accrue budget (RFC-281).
func (db Database) SetHedgeEnabled(enabled bool) {
	db.d.inner.SetHedgeEnabled(enabled)
}

// HedgeEnabled returns whether speculative second requests are active.
func (db Database) HedgeEnabled() bool {
	return db.d.inner.HedgeEnabled()
}

// InvalidateGRVCache forces the next transaction to fetch a fresh read version
// from the GRV proxy instead of using the cached version. Use after external
// writes (e.g., from a Java conformance server) to ensure Go reads see them.
func (db Database) InvalidateGRVCache() {
	db.d.inner.InvalidateGRVCache()
}

// Tenant operations.

// OpenTenant opens a tenant by name. Reads the tenant ID from the system
// key name index (\xff/tenant/nameIndex/<name>).
func (db Database) OpenTenant(name KeyConvertible) (Tenant, error) {
	tenantName := name.FDBKey()
	if len(tenantName) == 0 || tenantName[0] == 0xff {
		return Tenant{}, errTenantInvalid
	}
	var tenantId int64
	_, err := db.Transact(func(trw WritableTransaction) (any, error) {
		tr := trw.(Transaction) // tenant ops are pure-Go only (out of RFC-109 escape-hatch scope)
		tr.Options().SetReadSystemKeys()
		tr.Options().SetReadLockAware() // C++ tryGetTenant: READ_SYSTEM_KEYS + READ_LOCK_AWARE
		var err error
		tenantId, err = openTenantInternal(tr, tenantName)
		return nil, err
	})
	if err != nil {
		return Tenant{}, err
	}
	return Tenant{db: db, tenantId: tenantId}, nil
}

// OpenTenantById opens a tenant by its numeric ID. All operations on the
// returned Tenant are scoped to the tenant's key space. The caller is
// responsible for ensuring the tenant ID is valid.
func (db Database) OpenTenantById(id int64) Tenant {
	return Tenant{db: db, tenantId: id}
}

// CreateTenant creates a new tenant. Writes to system keys (\xff/tenant/*)
// matching C++ TenantAPI::createTenantTransaction.
func (db Database) CreateTenant(name KeyConvertible) error {
	_, err := db.Transact(func(trw WritableTransaction) (any, error) {
		tr := trw.(Transaction) // tenant ops are pure-Go only (out of RFC-109 escape-hatch scope)
		tr.Options().SetAccessSystemKeys()
		tr.Options().SetLockAware() // C++ createTenant: ACCESS_SYSTEM_KEYS + LOCK_AWARE
		_, err := createTenantInternal(tr, name.FDBKey())
		return nil, err
	})
	return err
}

// DeleteTenant deletes a tenant. Writes to system keys (\xff/tenant/*).
func (db Database) DeleteTenant(name KeyConvertible) error {
	_, err := db.Transact(func(trw WritableTransaction) (any, error) {
		tr := trw.(Transaction) // tenant ops are pure-Go only (out of RFC-109 escape-hatch scope)
		tr.Options().SetAccessSystemKeys()
		tr.Options().SetLockAware() // C++ deleteTenant: ACCESS_SYSTEM_KEYS + LOCK_AWARE
		return nil, deleteTenantInternal(tr, name.FDBKey())
	})
	return err
}

// ListTenants lists all tenants by scanning the name index.
func (db Database) ListTenants() ([]Key, error) {
	result, err := db.Transact(func(trw WritableTransaction) (any, error) {
		tr := trw.(Transaction) // tenant ops are pure-Go only (out of RFC-109 escape-hatch scope)
		tr.Options().SetReadSystemKeys()
		tr.Options().SetLockAware() // C++ listTenants: READ_SYSTEM_KEYS + LOCK_AWARE
		return listTenantsInternal(tr)
	})
	if err != nil {
		return nil, err
	}
	return result.([]Key), nil
}

// GetClientStatus returns a JSON blob with client connection status.
// Provides basic connectivity info — not the full FDB status JSON.
func (db Database) GetClientStatus() ([]byte, error) {
	info := db.d.inner.GetDBInfo()
	if info == nil {
		return []byte(`{"connected":false}`), nil
	}
	return fmt.Appendf(
		nil,
		`{"connected":true,"grv_proxies":%d,"commit_proxies":%d}`,
		len(info.GRVProxies), len(info.CommitProxies),
	), nil
}

// LocalityGetBoundaryKeys returns shard boundary keys within the given range.
//
// It honors readVersion (RFC-111 P1.6): boundary keys live in the
// \xFF/keyServers/<key> system range, and reading that range AT the supplied read
// version yields MVCC-consistent boundaries — pinning the result to a snapshot
// rather than returning whatever the location cache holds now. readVersion == 0
// means "use a fresh read version" (a normal GRV). This is a 1:1 port of the Apple
// binding's LocalityGetBoundaryKeys.
func (db Database) LocalityGetBoundaryKeys(r ExactRange, limit int, readVersion int64) ([]Key, error) {
	tr, err := db.CreateTransaction()
	if err != nil {
		return nil, err
	}
	if readVersion != 0 {
		tr.SetReadVersion(readVersion)
	}
	// System keys + lock-aware so a locked database still serves the boundary read,
	// matching the Apple binding.
	if err := tr.Options().SetReadSystemKeys(); err != nil {
		return nil, err
	}
	if err := tr.Options().SetLockAware(); err != nil {
		return nil, err
	}

	bk, ek := r.FDBRangeKeys()
	prefix := []byte("\xFF/keyServers/")
	ffer := KeyRange{
		Begin: Key(append(append([]byte(nil), prefix...), bk.FDBKey()...)),
		End:   Key(append(append([]byte(nil), prefix...), ek.FDBKey()...)),
	}

	kvs, err := tr.Snapshot().GetRange(ffer, RangeOptions{Limit: limit}).GetSliceWithError()
	if err != nil {
		return nil, err
	}

	size := len(kvs)
	// Clamp only for a POSITIVE limit: limit <= 0 means "unlimited" (matching the
	// range-read path), so a negative sentinel must not drive size negative and
	// panic make([]Key, size). (The Apple binding's `limit != 0` form
	// panics here on a negative limit; we don't.)
	if limit > 0 && limit < size {
		size = limit
	}
	boundaries := make([]Key, size)
	for i := 0; i < size; i++ {
		boundaries[i] = kvs[i].Key[len(prefix):] // strip the \xFF/keyServers/ prefix
	}
	return boundaries, nil
}

// RebootWorker is not yet implemented.
func (db Database) RebootWorker(_ string, _ bool, _ int) error {
	return errNotSupported
}
