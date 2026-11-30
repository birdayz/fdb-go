package fdb

import "fdb.dev/internal/fdbgo/client"

// TransactionOptions sets options that affect a Transaction, obtained via
// ReadTransaction.Options(). It is an interface so a non-pure-Go backend can
// provide its own implementation (RFC-109): the pure-Go goTransactionOptions
// delegates to the client transaction — no-op'ing options the pure-Go client
// does not model — while the libfdb_c backend forwards each call by raw integer
// opcode (RFC-109 §"Options by raw integer"). Every option is on the interface
// precisely so the cgo backend can faithfully forward even those the pure-Go
// client ignores (e.g. SetServerRequestTracing, SetReadAheadDisable).
type TransactionOptions interface {
	// SetTimeout sets the transaction timeout in milliseconds (0 disables timeouts).
	SetTimeout(milliseconds int64) error
	// SetRetryLimit sets the maximum number of transaction retries (-1 allows unlimited retries).
	SetRetryLimit(retries int64) error
	// SetPriorityBatch requests batch scheduling priority for this transaction.
	SetPriorityBatch() error
	// SetPrioritySystemImmediate requests system-immediate scheduling priority for this transaction.
	SetPrioritySystemImmediate() error
	// SetDebugTransactionIdentifier associates a debug identifier with this transaction for logging.
	SetDebugTransactionIdentifier(id string) error
	// SetNextWriteNoWriteConflictRange omits the write conflict range for the next write mutation.
	SetNextWriteNoWriteConflictRange() error
	// SetCausalReadRisky allows reading a slightly stale version that may miss recent commits.
	SetCausalReadRisky() error
	// SetReadYourWritesDisable disables read-your-writes buffering on this transaction.
	SetReadYourWritesDisable() error
	// EnsureMutationCapacity pre-allocates mutation buffer capacity for n mutations.
	EnsureMutationCapacity(n int)
	// SetWriteConflictsDisabled disables write conflict range generation for this transaction.
	SetWriteConflictsDisabled()
	// SetAccessSystemKeys grants read and write access to the \xff system keyspace.
	SetAccessSystemKeys() error
	// SetReadSystemKeys grants read-only access to the \xff system keyspace.
	SetReadSystemKeys() error
	// SetLockAware allows the transaction to read and commit against a locked database.
	SetLockAware() error
	// SetReadLockAware allows reads against a locked database while keeping writes disallowed unless SetLockAware is also set.
	SetReadLockAware() error
	// SetLogTransaction enables client-side trace logging for this transaction (requires SetDebugTransactionIdentifier; no-op in pure Go).
	SetLogTransaction() error
	// SetTransactionLoggingEnable (deprecated) enables client-side trace logging under id (no-op in pure Go).
	SetTransactionLoggingEnable(id string) error
	// SetSizeLimit sets the maximum transaction size limit in bytes.
	SetSizeLimit(limit int64) error
	// SetMaxRetryDelay sets the maximum backoff delay in milliseconds between retries.
	SetMaxRetryDelay(ms int64) error
	// SetSnapshotRywEnable increments the snapshot read-your-writes enable counter.
	SetSnapshotRywEnable() error
	// SetSnapshotRywDisable decrements the snapshot read-your-writes enable counter.
	SetSnapshotRywDisable() error
	// SetUseGrvCache opts in to serving the read version from the database GRV cache.
	SetUseGrvCache() error
	// SetSkipGrvCache requests bypassing the database GRV cache when obtaining a read version (honored in pure Go; ignored by the libfdb_c backend).
	SetSkipGrvCache() error
	// SetAutoThrottleTag adds a tag eligible for ratekeeper auto-throttling.
	SetAutoThrottleTag(tag string) error
	// SetTag attaches a transaction tag for throttling and observability.
	SetTag(tag string) error
	// SetReportConflictingKeys records conflicting read ranges under \xff\xff/transaction/conflicting_keys/ after not_committed.
	SetReportConflictingKeys() error
	// SetSpecialKeySpaceRelaxed allows special-key-space range reads to span modules or match none.
	SetSpecialKeySpaceRelaxed() error
	// SetSpecialKeySpaceEnableWrites enables writes to the \xff\xff special key space (returns *UnsupportedOptionError in pure Go).
	SetSpecialKeySpaceEnableWrites() error
	// SetRawAccess bypasses tenant scoping so the transaction accesses the raw keyspace (returns *UnsupportedOptionError in pure Go).
	SetRawAccess() error
	// SetBypassUnreadable allows reads to bypass unreadable key ranges.
	SetBypassUnreadable() error
	// SetAutomaticIdempotency enables automatic generation of idempotency IDs for commits (returns *UnsupportedOptionError in pure Go).
	SetAutomaticIdempotency() error
	// SetDebugRetryLogging enables retry logging under the given logger name.
	SetDebugRetryLogging(loggerName string) error
	// SetIncludePortInAddress includes port numbers in locality addresses returned for this transaction.
	SetIncludePortInAddress() error
	// SetCausalReadDisable is reserved upstream (not yet implemented) and is a no-op in pure Go.
	SetCausalReadDisable() error
	// SetCausalWriteRisky allows a non-self-conflicting transaction to be committed a second time after a successful commit, in the event of a fault (no-op in pure Go).
	SetCausalWriteRisky() error
	// SetDurabilityRisky sets the deprecated durability-risky transaction option.
	SetDurabilityRisky() error
	// SetDurabilityDatacenter is reserved upstream (not yet implemented) and is a no-op in pure Go.
	SetDurabilityDatacenter() error
	// SetDurabilityDevNullIsWebScale sets the deprecated dev-null durability transaction option.
	SetDurabilityDevNullIsWebScale() error
	// SetTransactionLoggingMaxFieldLength sets the maximum field length recorded in transaction logs.
	SetTransactionLoggingMaxFieldLength(maxFieldLength int64) error
	// SetServerRequestTracing enables per-request server tracing for this transaction.
	SetServerRequestTracing() error
	// SetUsedDuringCommitProtectionDisable disables client used-during-commit detection.
	SetUsedDuringCommitProtectionDisable() error
	// SetReadAheadDisable disables read-ahead prefetching for range reads.
	SetReadAheadDisable() error
	// SetReadPriorityHigh sets storage read priority to high.
	SetReadPriorityHigh() error
	// SetReadPriorityLow sets storage read priority to low.
	SetReadPriorityLow() error
	// SetReadPriorityNormal sets storage read priority to normal.
	SetReadPriorityNormal() error
	// SetReadServerSideCacheEnable enables server-side caching of read results.
	SetReadServerSideCacheEnable() error
	// SetReadServerSideCacheDisable disables server-side caching of read results.
	SetReadServerSideCacheDisable() error
	// SetUseProvisionalProxies allows the transaction to use provisional proxies during recovery.
	SetUseProvisionalProxies() error
	// SetBypassStorageQuota allows the commit to bypass storage server quota limits (returns *UnsupportedOptionError in pure Go).
	SetBypassStorageQuota() error
	// SetInitializeNewDatabase configures the transaction for initializing a new database.
	SetInitializeNewDatabase() error
	// SetAuthorizationToken attaches an authorization token to the transaction (returns *UnsupportedOptionError in pure Go).
	SetAuthorizationToken(token string) error
	// SetSpanParent links this transaction's trace span to the serialized parent SpanContext.
	SetSpanParent(parent []byte) error
	// SetExpensiveClearCostEstimationEnable enables cost estimation for large clear ranges.
	SetExpensiveClearCostEstimationEnable() error
}

// UnsupportedOptionError is returned by the pure-Go backend for a transaction
// option that alters security / access / idempotency semantics but that the
// pure-Go client does not model. These fail LOUD instead of the old silent no-op:
// silently ignoring such an option is a migration trap — e.g. an ignored
// authorization token means the request is sent unauthenticated (auth bypass), and
// an ignored raw-access flag means a tenant-scoped read instead of the raw
// keyspace. The libfdb_c backend forwards these options normally; pure-Go callers
// that need them must use that backend. Options that fail SAFE when ignored (the
// causal/durability knobs — ignoring keeps the STRONGER guarantee) remain
// accepted-but-ignored and are documented option-by-option in OPTIONS.md. Resolves
// to FDB invalid_option (2007).
type UnsupportedOptionError struct{ Option string }

// Error describes the unsupported transaction option and why it is rejected.
func (e *UnsupportedOptionError) Error() string {
	return "fdbgo: transaction option " + e.Option + " is not supported by the pure-Go client " +
		"(silently ignoring it would change security/access semantics; use the libfdb_c backend if you need it)"
}

// FDBCode reports the FDB error code (invalid_option, 2007) so callers that map on
// the numeric code treat it like libfdb_c rejecting an option.
func (e *UnsupportedOptionError) FDBCode() int { return 2007 }

// TenantOptionError is returned when a system-key-access option (READ_SYSTEM_KEYS /
// ACCESS_SYSTEM_KEYS) is set on a tenant transaction. C++ setOption throws invalid_option (2007)
// here — "System key access implies raw access", which is incompatible with tenant scoping
// (NativeAPI.actor.cpp:7159-7171). Unlike UnsupportedOptionError, the option IS supported by the
// pure-Go client; it is just invalid in this context.
type TenantOptionError struct{ Option string }

// Error describes why the option is invalid on a tenant-scoped transaction.
func (e *TenantOptionError) Error() string {
	return "fdbgo: transaction option " + e.Option + " is not valid on a tenant transaction (invalid_option)"
}

// FDBCode reports invalid_option (2007), matching libfdb_c's throw.
func (e *TenantOptionError) FDBCode() int { return 2007 }

// goTransactionOptions is the pure-Go implementation of TransactionOptions,
// delegating to the underlying client transaction.
type goTransactionOptions struct {
	tx *transaction
}

func (o goTransactionOptions) SetTimeout(milliseconds int64) error {
	if d := o.tx.defaults; d != nil && d.pendingTimeout > 0 {
		// A skipped or invalid override cannot replace the pending inherited timeout.
		// A successful override (including zero) owns the option across later retries.
		if _, err := o.tx.inner.GetApproximateSize(); err != nil {
			return nil
		}
		o.tx.inner.SetTimeout(milliseconds)
		if _, err := o.tx.inner.GetApproximateSize(); err == nil {
			d.pendingTimeout = 0
		}
		return nil
	}
	o.tx.inner.SetTimeout(milliseconds)
	return nil
}

func (o goTransactionOptions) SetRetryLimit(retries int64) error {
	o.tx.inner.SetRetryLimit(retries)
	return nil
}

func (o goTransactionOptions) SetPriorityBatch() error {
	o.tx.inner.SetPriority(client.PriorityBatch)
	return nil
}

func (o goTransactionOptions) SetPrioritySystemImmediate() error {
	o.tx.inner.SetPriority(client.PrioritySystemImmediate)
	return nil
}

func (o goTransactionOptions) SetDebugTransactionIdentifier(_ string) error {
	return nil
}

func (o goTransactionOptions) SetNextWriteNoWriteConflictRange() error {
	o.tx.inner.SetNextWriteNoWriteConflictRange()
	return nil
}

func (o goTransactionOptions) SetCausalReadRisky() error {
	o.tx.inner.SetCausalReadRisky(true)
	return nil
}

func (o goTransactionOptions) SetReadYourWritesDisable() error {
	o.tx.inner.SetReadYourWritesDisable()
	return nil
}

func (o goTransactionOptions) EnsureMutationCapacity(n int) {
	o.tx.inner.EnsureMutationCapacity(n)
}

func (o goTransactionOptions) SetWriteConflictsDisabled() {
	o.tx.inner.SetWriteConflictsDisabled()
}

// SetAccessSystemKeys grants read AND write access to the \xff system keyspace.
// It does NOT imply lock-aware: in the C client ACCESS_SYSTEM_KEYS sets only
// rawAccess (NativeAPI.actor.cpp setOption / ReadYourWrites.actor.cpp), and
// LOCK_AWARE / READ_LOCK_AWARE are independent options. Callers that must commit
// or read against a *locked* database set SetLockAware()/SetReadLockAware()
// explicitly, exactly as a Java/CGo app does — see the tenant operations in
// database.go. (Previously this method auto-set lock-aware, diverging from C;
// that coupling is removed.)
func (o goTransactionOptions) SetAccessSystemKeys() error {
	// C++ setOption throws invalid_option when system-key access is requested on a tenant
	// transaction (NativeAPI.actor.cpp:7159-7171) — system-key access implies raw access, which
	// can't be tenant-scoped. Reject eagerly to match, before mutating any flag.
	if o.tx.inner.TenantId() != client.NoTenantID {
		return &TenantOptionError{Option: "access_system_keys"}
	}
	o.tx.inner.SetAccessSystemKeys()
	return nil
}

func (o goTransactionOptions) SetReadSystemKeys() error {
	if o.tx.inner.TenantId() != client.NoTenantID {
		return &TenantOptionError{Option: "read_system_keys"}
	}
	o.tx.inner.SetReadSystemKeys()
	return nil
}

func (o goTransactionOptions) SetLockAware() error {
	o.tx.inner.SetLockAware()
	return nil
}

// SetReadLockAware allows reads on locked databases. Unless SetLockAware was
// set first, it also makes the transaction read-only: a commit carrying writes
// fails with transaction_read_only (2023), as in libfdb_c. A later
// SetLockAware lifts the read-only state.
func (o goTransactionOptions) SetReadLockAware() error {
	o.tx.inner.SetReadLockAware()
	return nil
}

func (o goTransactionOptions) SetLogTransaction() error {
	return nil
}

func (o goTransactionOptions) SetTransactionLoggingEnable(_ string) error {
	return nil
}

// SetSizeLimit sets the transaction size limit in bytes, in [32, 10_000_000].
// Like libfdb_c, an out-of-range value returns nil here and every later
// operation fails with invalid_option_value (2006) until reset.
func (o goTransactionOptions) SetSizeLimit(limit int64) error {
	o.tx.inner.SetSizeLimit(limit)
	return nil
}

func (o goTransactionOptions) SetMaxRetryDelay(ms int64) error {
	o.tx.inner.SetMaxRetryDelay(ms)
	return nil
}

func (o goTransactionOptions) SetSnapshotRywEnable() error {
	// libfdb_c models this as a counter (enabledCount++), not a no-op: it undoes one prior
	// SetSnapshotRywDisable. RFC-061.
	o.tx.inner.SetSnapshotRYWEnable()
	return nil
}

func (o goTransactionOptions) SetSnapshotRywDisable() error {
	o.tx.inner.SetSnapshotRYWDisable()
	return nil
}

func (o goTransactionOptions) SetUseGrvCache() error {
	o.tx.inner.SetUseGrvCache()
	return nil
}

func (o goTransactionOptions) SetSkipGrvCache() error {
	o.tx.inner.SetSkipGrvCache()
	return nil
}

// SetAutoThrottleTag adds a tag eligible for ratekeeper auto-throttling. C++
// puts such a tag in BOTH the transaction tag set and the read tag set
// (NativeAPI.actor.cpp:7120-7124); the plain TAG option only sets the former.
func (o goTransactionOptions) SetAutoThrottleTag(tag string) error {
	return o.tx.inner.SetAutoThrottleTag(tag)
}

func (o goTransactionOptions) SetTag(tag string) error {
	return o.tx.inner.SetTag(tag)
}

// Tags reads back the transaction's tag set, in the order the tags were set.
//
// Deliberately NOT on the TransactionOptions interface: libfdb_c's
// fdb_transaction_set_option is write-only, so the CGo backend could not
// implement this without shadowing state the C client owns. Callers that want
// it type-assert for it, the same optional-capability pattern used elsewhere
// for pure-Go-only surface. Its purpose is to let a layer that SETS tags prove
// they landed, rather than merely proving tagging did not break anything.
func (o goTransactionOptions) Tags() []string {
	return o.tx.inner.Tags()
}

// SetReportConflictingKeys sets REPORT_CONFLICTING_KEYS: after a not_committed the read
// conflict ranges that conflicted are readable under \xff\xff/transaction/conflicting_keys/
// ("1" where a range begins, "0" where it ends), as in libfdb_c. The map survives OnError and
// Reset; the option does not (it is not persistent).
func (o goTransactionOptions) SetReportConflictingKeys() error {
	o.tx.inner.SetReportConflictingKeys()
	return nil
}

// SetSpecialKeySpaceRelaxed sets SPECIAL_KEY_SPACE_RELAXED: a special-key range read may
// span modules, or none, instead of failing with special_keys_cross_module_read (2112) /
// special_keys_no_module_found (2113) (ReadYourWrites.actor.cpp:2603-2605). The pure-Go
// client serves only \xff\xff/transaction/conflicting_keys/; a read that reaches any other
// module's data fails with unsupported_operation (2108), relaxed or not.
func (o goTransactionOptions) SetSpecialKeySpaceRelaxed() error {
	o.tx.inner.SetSpecialKeySpaceRelaxed()
	return nil
}

func (o goTransactionOptions) SetSpecialKeySpaceEnableWrites() error {
	// Fails unsafe if ignored, and the most consequential of the pair. In libfdb_c this is not
	// a permission bit but the switch that arms a TRANSLATION step: it sets
	// options.specialKeySpaceChangeConfiguration (ReadYourWrites.actor.cpp:2607-2610), which
	// makes commit run specialKeySpace->commit(ryw) (:1356) — the step that turns writes to
	// \xff\xff/management/... into the real configuration mutations they stand for. Without it
	// such a write raises special_keys_write_disabled (2114). The pure-Go client has no
	// special-key write module nor that commit step, so a silent nil tells a caller their configuration
	// change is enabled while the write is either dropped or shipped as a literal \xff\xff key
	// that means nothing — the intended cluster change silently does not happen.
	return &UnsupportedOptionError{Option: "special_key_space_enable_writes"}
}

func (o goTransactionOptions) SetRawAccess() error {
	// Fails unsafe if ignored: raw access bypasses tenant-mode scoping; a silent
	// no-op would tenant-scope a read meant for the raw keyspace. NOTE: this is
	// intentionally stricter than libfdb_c, which rejects RAW_ACCESS only when a
	// tenant is set and otherwise accepts it as a no-op (NativeAPI.actor.cpp). We
	// reject unconditionally — fail-safe and simpler; a no-tenant caller that set it
	// defensively gets a clear error rather than a silent mismatch.
	return &UnsupportedOptionError{Option: "raw_access"}
}

func (o goTransactionOptions) SetBypassUnreadable() error {
	o.tx.inner.SetBypassUnreadable(true)
	return nil
}

func (o goTransactionOptions) SetAutomaticIdempotency() error {
	// Fails unsafe if ignored: the caller expects automatic idempotency IDs so a
	// commit_unknown_result can be safely retried; the pure-Go client does not
	// generate them, so report it rather than imply a guarantee it can't keep.
	return &UnsupportedOptionError{Option: "automatic_idempotency"}
}

func (o goTransactionOptions) SetDebugRetryLogging(_ string) error {
	return nil
}

func (o goTransactionOptions) SetIncludePortInAddress() error {
	return nil
}

func (o goTransactionOptions) SetCausalReadDisable() error {
	return nil
}

func (o goTransactionOptions) SetCausalWriteRisky() error {
	return nil
}

func (o goTransactionOptions) SetDurabilityRisky() error {
	return nil
}

func (o goTransactionOptions) SetDurabilityDatacenter() error {
	return nil
}

func (o goTransactionOptions) SetDurabilityDevNullIsWebScale() error {
	return nil
}

func (o goTransactionOptions) SetTransactionLoggingMaxFieldLength(_ int64) error {
	return nil
}

func (o goTransactionOptions) SetServerRequestTracing() error {
	return nil
}

func (o goTransactionOptions) SetUsedDuringCommitProtectionDisable() error {
	return nil
}

func (o goTransactionOptions) SetReadAheadDisable() error {
	return nil
}

func (o goTransactionOptions) SetReadPriorityHigh() error {
	return nil
}

func (o goTransactionOptions) SetReadPriorityLow() error {
	return nil
}

func (o goTransactionOptions) SetReadPriorityNormal() error {
	return nil
}

func (o goTransactionOptions) SetReadServerSideCacheEnable() error {
	return nil
}

func (o goTransactionOptions) SetReadServerSideCacheDisable() error {
	return nil
}

func (o goTransactionOptions) SetUseProvisionalProxies() error {
	return nil
}

func (o goTransactionOptions) SetBypassStorageQuota() error {
	// Fails unsafe if ignored: the caller is forcing a write through a full storage quota. The
	// pure-Go client never sets FLAG_BYPASS_STORAGE_QUOTA (0x4) on the commit request
	// (commitpath.go), so a silent no-op ships the commit WITHOUT the bypass and it is rejected
	// with storage_quota_exceeded — the requested write-admission is dropped with no signal.
	// Report it, matching SetRawAccess; the libfdb_c backend forwards it.
	return &UnsupportedOptionError{Option: "bypass_storage_quota"}
}

func (o goTransactionOptions) SetInitializeNewDatabase() error {
	return nil
}

func (o goTransactionOptions) SetAuthorizationToken(_ string) error {
	// Fails unsafe if ignored: the request would be sent UNAUTHENTICATED (auth
	// bypass / wrong tenant scoping). The most dangerous silent no-op of the set.
	return &UnsupportedOptionError{Option: "authorization_token"}
}

func (o goTransactionOptions) SetSpanParent(parent []byte) error {
	// RFC-115 §4: inject a parent trace context (33-byte IncludeVersion-serialized
	// SpanContext) so this transaction's span links to the caller's trace.
	return o.tx.inner.SetSpanParent(parent)
}

func (o goTransactionOptions) SetExpensiveClearCostEstimationEnable() error {
	return nil
}

// DatabaseOptions is a handle for setting options that affect a Database.
type DatabaseOptions struct {
	db *internalDB
}

// SetLocationCacheSize sets the maximum number of entries in the location cache. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetLocationCacheSize(_ int64) error { return nil }

// SetMaxWatches caps the number of concurrently-outstanding watches for this Database; a new watch
// over the cap fails with too_many_watches (1032). Matches FDB_DB_OPTION_MAX_WATCHES (default 10000).
// An out-of-range value (< 0 or > ABSOLUTE_MAX_WATCHES=1e6) is rejected with invalid_option_value
// (2006), leaving the cap unchanged — C++ extractIntOption throws on out-of-range, not clamps.
func (o DatabaseOptions) SetMaxWatches(n int64) error {
	if o.db != nil {
		// convertError maps the internal *wire.FDBError → public fdb.Error, like every other facade
		// method, so callers' fdb.Error code handling matches the invalid_option_value (2006) path.
		return convertError(o.db.inner.SetMaxWatches(n))
	}
	return nil
}

// SetDatacenterId sets the client's datacenter locality identifier. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetDatacenterId(_ string) error { return nil }

// SetMachineId sets the client's machine locality identifier. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetMachineId(_ string) error { return nil }

// SetSnapshotRywEnable decrements the database-level snapshot read-your-writes disable counter so snapshot RYW is enabled by default when the net counter is non-positive.
func (o DatabaseOptions) SetSnapshotRywEnable() error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.snapshotRywDisableNet-- })
	}
	return nil
}

// SetSnapshotRywDisable is an honored DB default: libfdb_c disables snapshot
// read-your-writes on every new transaction, changing snapshot reads after a local write — a
// read-semantics change, not a hint. Propagate it via txDefaults rather than silently dropping it.
func (o DatabaseOptions) SetSnapshotRywDisable() error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.snapshotRywDisableNet++ })
	}
	return nil
}

// SetReadSystemKeys configures newly created transactions on this database to allow reading keys in the \xff system keyspace by default.
func (o DatabaseOptions) SetReadSystemKeys() error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.readSystemKeys = true })
	}
	return nil
}

// SetTransactionTimeout sets the default timeout in milliseconds applied to newly created transactions (0 disables timeouts).
func (o DatabaseOptions) SetTransactionTimeout(ms int64) error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.timeout = ms })
	}
	return nil
}

// SetTransactionRetryLimit sets the default maximum retry count applied to newly created transactions (-1 allows unlimited retries).
func (o DatabaseOptions) SetTransactionRetryLimit(retries int64) error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.retryLimit, d.hasRetryLimit = retries, true })
	}
	return nil
}

// SetTransactionMaxRetryDelay sets the default maximum backoff delay in milliseconds between retries for newly created transactions.
func (o DatabaseOptions) SetTransactionMaxRetryDelay(ms int64) error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.maxRetryDelay = ms })
	}
	return nil
}

// SetTransactionSizeLimit sets the default transaction size limit in bytes applied to newly created transactions.
func (o DatabaseOptions) SetTransactionSizeLimit(bytes int64) error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.sizeLimit = bytes })
	}
	return nil
}

// SetTransactionCausalReadRisky is an honored DB default (FDB C++ dev review, #331): it sets the
// GRV causal-read-risky flag on every new transaction, relaxing the read version (a read-version /
// staleness change). The per-tx SetCausalReadRisky IS honored, so the DB default must propagate too
// rather than be silently dropped (unlike causal_write_risky, whose per-tx form is a fail-safe no-op).
func (o DatabaseOptions) SetTransactionCausalReadRisky() error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.causalReadRisky = true })
	}
	return nil
}

// SetTransactionLoggingMaxFieldLength sets the default maximum field length for transaction logging. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetTransactionLoggingMaxFieldLength(_ int64) error { return nil }

// SetTransactionReportConflictingKeys sets TRANSACTION_REPORT_CONFLICTING_KEYS: every new
// transaction, and every Reset or OnError retry of one, starts with REPORT_CONFLICTING_KEYS.
func (o DatabaseOptions) SetTransactionReportConflictingKeys() error {
	if o.db != nil {
		o.db.inner.SetTransactionReportConflictingKeys()
	}
	return nil
}

// SetTransactionAutomaticIdempotency rejects the DB default like the per-transaction
// SetAutomaticIdempotency (RFC-111 P1.3): a silent default would re-open the same trap.
func (o DatabaseOptions) SetTransactionAutomaticIdempotency() error {
	return &UnsupportedOptionError{Option: "automatic_idempotency"}
}

// SetTransactionBypassUnreadable is an honored DB default: libfdb_c sets
// bypass_unreadable on every new transaction, turning accessed_unreadable failures into reads —
// observable behaviour, not a hint. Propagate it via txDefaults.
func (o DatabaseOptions) SetTransactionBypassUnreadable() error {
	if o.db != nil {
		o.db.mutateDefaults(func(d *txDefaults) { d.bypassUnreadable = true })
	}
	return nil
}

// SetTransactionIncludePortInAddress configures new transactions to include port numbers in locality addresses. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetTransactionIncludePortInAddress() error { return nil }

// SetTransactionUsedDuringCommitProtectionDisable disables used-during-commit protection on new transactions. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetTransactionUsedDuringCommitProtectionDisable() error { return nil }

// SetUseConfigDatabase enables use of the configuration database. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetUseConfigDatabase() error { return nil }

// SetTestCausalReadRisky configures a test-only causal-read-risky probability. Accepted as a no-op in the pure-Go client.
func (o DatabaseOptions) SetTestCausalReadRisky(_ int64) error { return nil }
