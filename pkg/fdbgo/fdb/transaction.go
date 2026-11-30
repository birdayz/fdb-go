package fdb

import (
	"bytes"
	"context"
	"errors"
	"time"

	"fdb.dev/internal/fdbgo/client"
	"fdb.dev/internal/fdbwire"
)

// transaction wraps client.Transaction with the API modeled on Apple's binding.
type transaction struct {
	inner    *client.Transaction
	db       Database
	ctx      context.Context
	defaults *retryTxDefaults

	// ReadTransact has no commit producer. Other wrappers bind versionstamp
	// futures directly to their client incarnation, including managed retries.
	versionstamps bool
}

// Transaction is a handle to a FoundationDB transaction.
//
// Data operations — Get, GetRange, GetKey, Set, Clear, ClearRange, Atomic,
// Commit, GetApproximateSize, and the conflict-range adders — are safe for
// concurrent use by multiple goroutines (the shared mutation/conflict buffers
// are guarded internally). Read-your-writes ordering across concurrent
// read-modify-write on the SAME key is still racy (lost update), matching the
// C binding; serialize such sequences yourself.
//
// Option setters (the Set* configuration methods, e.g. SetPriority,
// SetWriteConflictsDisabled, SetTag, SetReadVersion) and Reset() are NOT
// concurrent-safe with operations or each other — configure the transaction
// BEFORE issuing concurrent operations, and drain transaction-owned futures before
// Reset. Committed watches are independent: only their future or parent cancels them.
// This mirrors the FDB C API, where fdb_transaction_set_option is not meant to
// race the transaction's data calls.
//
// In the Apple binding, Transaction is a concrete struct with value
// receiver methods. We match this by making Transaction a struct that
// wraps a pointer to the internal state.
type Transaction struct {
	t *transaction
}

// Get returns the value associated with the specified key, or nil if the
// key does not exist. The read is performed asynchronously.
func (tr Transaction) Get(key KeyConvertible) FutureByteSlice {
	inner, ctx := tr.t.inner, tr.t.ctx
	// Try pipelined path first: send the request synchronously (no goroutine),
	// return a future backed by the reply channel. This enables true pipelining —
	// N Gets send N frames immediately, then N future.Get() calls collect responses.
	k := key.FDBKey()
	val, pending, err := inner.GetPipelined(ctx, k)
	if err != nil {
		// GetPipelined failed before any request was in flight — either
		// ErrNeedFullRYW (the key has pending atomics needing a server read +
		// merge) or a layer-2 locate/send failure (e.g. every located connection
		// dropped between getOrDial and SendFrameDeferred, surfaced as
		// all_alternatives_failed / 1006). Re-drive through StartGet, whose
		// server read does the RYW merge AND the local wrong-shard/all-alternatives retry loop.
		//
		// This MUST fall back for all of them, not just ErrNeedFullRYW: 1006 is
		// retried locally by getValue, but Transact.OnError does NOT retry 1006
		// (the read path is expected to absorb it), so surfacing it here would
		// turn a transient send failure into a failed transaction (RFC-010 #3).
		// A genuinely terminal error (e.g. key_outside_legal_range) re-fails identically in
		// StartGet, issued in the call as fdb_transaction_get is (ThreadSafeTransaction.cpp:426-434).
		return startedFutureByteSlice(inner.StartGet(ctx, k))
	}
	if pending != nil {
		// Server request in flight — future resolves when response arrives.
		return newPendingFutureByteSlice(pending)
	}
	// RYW cache hit or cleared key.
	return newReadyFutureByteSlice(val, nil)
}

// GetKey returns the key referenced by the given key selector.
func (tr Transaction) GetKey(sel Selectable) FutureKey {
	inner, ctx := tr.t.inner, tr.t.ctx
	ks := sel.FDBKeySelector()
	key := ks.Key.FDBKey() // StartGetKey takes its own copy
	// OrEqual values in our KeySelector match the C++ wire convention
	// (same as Apple Go binding). Pass directly — no inversion needed. Issued in the
	// call, like fdb_transaction_get_key: a Set after it is not visible to it (RFC-262 D6).
	p := inner.StartGetKey(ctx, client.KeySelector{Key: key, OrEqual: ks.OrEqual, Offset: int32(ks.Offset)})
	return newFutureKey(func() (Key, error) {
		k, err := p.Get()
		return Key(k), convertError(err)
	})
}

// GetRange performs a range read. The range is specified by a Range and
// options. Returns a RangeResult that can be iterated or fetched as a slice.
func (tr Transaction) GetRange(r Range, options RangeOptions) RangeResult {
	return newRangeResult(tr.t, r, options)
}

// GetReadVersion returns the read version used by this transaction.
func (tr Transaction) GetReadVersion() FutureInt64 {
	inner, ctx := tr.t.inner, tr.t.ctx
	return newFutureInt64(func() (int64, error) {
		v, err := inner.GetReadVersion(ctx)
		return v, convertError(err)
	})
}

// ReadVersionInstant implements ReadVersionInstantReporter by forwarding to the
// client transaction, which stamps the instant at each GRV. Unlike GetReadVersion
// it never triggers one: a caller asking when the MVCC window opened must not be
// the thing that opens it.
func (tr Transaction) ReadVersionInstant() (time.Time, bool) {
	return tr.t.inner.ReadVersionInstant()
}

// GetDatabase returns the Database this transaction is operating on.
func (tr Transaction) GetDatabase() Database {
	return tr.t.db
}

// GetCommittedVersion returns the version at which this transaction
// last committed, or -1 before a write commit or after a read-only commit.
// Reset and OnError preserve the last committed version.
func (tr Transaction) GetCommittedVersion() (int64, error) {
	v, err := tr.t.inner.GetCommittedVersion()
	if err != nil {
		return 0, convertError(err)
	}
	return v, nil
}

// GetVersionstamp returns the versionstamp which was used by any
// versionstamp operations in this transaction.
//
// A pre-commit future belongs to the admitted incarnation's native versionstamp
// promise, not Commit's error result. Timeout, Cancel and Reset retire a pending
// future; an already-selected result remains immutable. Managed Transact attempts
// have the same ownership. ReadTransact has no commit and returns future_not_set
// (2015). Post-commit access is also supported by Go's auto-reuse extension.
func (tr Transaction) GetVersionstamp() FutureKey {
	if !tr.t.versionstamps {
		return newReadyFutureKey(nil, Error{Code: 2015})
	}
	value, pending, err := tr.t.inner.GetVersionstampPending(tr.t.ctx)
	if pending == nil {
		return newReadyFutureKey(Key(value), convertError(err))
	}
	return newFutureKey(func() (Key, error) {
		value, err := pending.Resolve()
		return Key(value), convertError(err)
	})
}

// GetApproximateSize returns the approximate transaction size so far.
func (tr Transaction) GetApproximateSize() FutureInt64 {
	// convertError like every other facade method: the deferred-error gate
	// (client_invalid_operation / invalid_mutation_type) must surface as
	// fdb.Error, not a raw client error.
	n, err := tr.t.inner.GetApproximateSize()
	return newReadyFutureInt64(n, convertError(err))
}

// GetEstimatedRangeSizeBytes returns an estimate of the byte size of the key range.
func (tr Transaction) GetEstimatedRangeSizeBytes(r ExactRange) FutureInt64 {
	begin, end := cloneRangeKeys(r)
	return newFutureInt64(func() (int64, error) {
		v, err := tr.t.inner.GetEstimatedRangeSizeBytes(tr.t.ctx, begin, end)
		return v, convertError(err)
	})
}

// GetRangeSplitPoints suggests split points for the given key range.
func (tr Transaction) GetRangeSplitPoints(r ExactRange, chunkSize int64) FutureKeyArray {
	begin, end := cloneRangeKeys(r)
	return newFutureKeyArray(func() ([]Key, error) {
		points, err := tr.t.inner.GetRangeSplitPoints(tr.t.ctx, begin, end, chunkSize)
		if err != nil {
			return nil, convertError(err)
		}
		keys := make([]Key, len(points))
		for i, p := range points {
			keys[i] = Key(p)
		}
		return keys, nil
	})
}

// Snapshot returns a Snapshot view of this transaction.
func (tr Transaction) Snapshot() ReadTransaction {
	return Snapshot{tx: tr.t}
}

// Set sets a key-value pair in the database.
func (tr Transaction) Set(key KeyConvertible, value []byte) {
	tr.t.inner.Set(key.FDBKey(), value)
}

// SetBytes sets a key-value pair using raw byte slices. Avoids the
// KeyConvertible interface boxing allocation in the hot path.
func (tr Transaction) SetBytes(key, value []byte) {
	tr.t.inner.Set(key, value)
}

// Clear removes a key from the database.
func (tr Transaction) Clear(key KeyConvertible) {
	tr.t.inner.Clear(key.FDBKey())
}

// ClearBytes deletes a key using raw bytes. Avoids KeyConvertible boxing.
func (tr Transaction) ClearBytes(key []byte) {
	tr.t.inner.Clear(key)
}

// ClearRange removes all keys k such that begin <= k < end. The call's error is
// dropped, as the Apple API is void; inverted_range and key_outside_legal_range
// become the deferred error for later reads and Commit, as in libfdb_c.
func (tr Transaction) ClearRange(er ExactRange) {
	begin, end := er.FDBRangeKeys()
	_ = tr.t.inner.ClearRange(begin.FDBKey(), end.FDBKey())
}

// SetVersionstampedKey sets a key with an embedded incomplete versionstamp.
func (tr Transaction) SetVersionstampedKey(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutSetVersionstampedKey, key.FDBKey(), param)
}

// SetVersionstampedValue sets a value with an embedded incomplete versionstamp.
func (tr Transaction) SetVersionstampedValue(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutSetVersionstampedValue, key.FDBKey(), param)
}

// Atomic mutation methods — named to match Apple's API.

// Add performs an atomic little-endian addition of param to key.
func (tr Transaction) Add(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutAddValue, key.FDBKey(), param)
}

// AddBytes performs an atomic Add using raw byte slices. Avoids
// KeyConvertible interface boxing in the hot path.
func (tr Transaction) AddBytes(key, param []byte) {
	tr.t.inner.Atomic(client.MutAddValue, key, param)
}

// And performs an atomic bitwise AND of param with key.
func (tr Transaction) And(key KeyConvertible, param []byte) {
	// C++ ReadYourWritesTransaction::atomicOp upgrades And → AndV2 for API >= 510.
	tr.t.inner.Atomic(client.MutAndV2, key.FDBKey(), param)
}

// BitAnd performs an atomic bitwise AND of param with key.
func (tr Transaction) BitAnd(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutAndV2, key.FDBKey(), param)
}

// Or performs an atomic bitwise OR of param with key.
func (tr Transaction) Or(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutOr, key.FDBKey(), param)
}

// BitOr performs an atomic bitwise OR of param with key.
func (tr Transaction) BitOr(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutOr, key.FDBKey(), param)
}

// Xor performs an atomic bitwise XOR of param with key.
func (tr Transaction) Xor(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutXor, key.FDBKey(), param)
}

// BitXor performs an atomic bitwise XOR of param with key.
func (tr Transaction) BitXor(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutXor, key.FDBKey(), param)
}

// Max atomically sets key to the little-endian unsigned maximum of its current value and param.
func (tr Transaction) Max(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutMax, key.FDBKey(), param)
}

// Min atomically sets key to the little-endian unsigned minimum of its current value and param.
func (tr Transaction) Min(key KeyConvertible, param []byte) {
	// C++ ReadYourWritesTransaction::atomicOp upgrades Min → MinV2 for API >= 510.
	tr.t.inner.Atomic(client.MutMinV2, key.FDBKey(), param)
}

// MaxBytes performs an atomic Max using raw byte slices, avoiding KeyConvertible boxing.
func (tr Transaction) MaxBytes(key, param []byte) {
	tr.t.inner.Atomic(client.MutMax, key, param)
}

// MinBytes performs an atomic Min using raw byte slices, avoiding KeyConvertible boxing.
func (tr Transaction) MinBytes(key, param []byte) {
	tr.t.inner.Atomic(client.MutMinV2, key, param)
}

// ByteMax atomically sets key to the lexicographic maximum of its current value and param.
func (tr Transaction) ByteMax(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutByteMax, key.FDBKey(), param)
}

// ByteMin atomically sets key to the lexicographic minimum of its current value and param.
func (tr Transaction) ByteMin(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutByteMin, key.FDBKey(), param)
}

// AppendIfFits atomically appends param to key if the combined value fits within the value size limit.
func (tr Transaction) AppendIfFits(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutAppendIfFits, key.FDBKey(), param)
}

// AppendIfFitsBytes performs an atomic AppendIfFits using raw byte slices, avoiding KeyConvertible boxing.
func (tr Transaction) AppendIfFitsBytes(key, param []byte) {
	tr.t.inner.Atomic(client.MutAppendIfFits, key, param)
}

// CompareAndClear atomically clears key if its current value equals param.
func (tr Transaction) CompareAndClear(key KeyConvertible, param []byte) {
	tr.t.inner.Atomic(client.MutCompareAndClear, key.FDBKey(), param)
}

// CompareAndClearBytes performs an atomic CompareAndClear using raw byte slices, avoiding KeyConvertible boxing.
func (tr Transaction) CompareAndClearBytes(key, param []byte) {
	tr.t.inner.Atomic(client.MutCompareAndClear, key, param)
}

// Commit commits the transaction. The returned FutureNil becomes ready
// when the commit has been acknowledged by the cluster. Native completion also
// resolves this producer's versionstamp promise; pre-native rejection leaves an
// already-admitted versionstamp pending until native completion or retirement.
func (tr Transaction) Commit() FutureNil {
	pending := tr.t.inner.PrepareCommit(tr.t.ctx)
	return newFutureNil(func() error { return convertError(pending.Resolve()) })
}

// Cancel cancels the transaction. Also unblocks any pending
// GetVersionstamp() futures.
func (tr Transaction) Cancel() {
	tr.t.inner.Cancel()
}

// OnError determines whether an error is retryable. The returned FutureNil
// includes the retry delay, which starts at once; Cancel does not stop the reset.
func (tr Transaction) OnError(e Error) FutureNil {
	inner, ctx := tr.t.inner, tr.t.ctx
	return newFutureNil(func() error {
		err := inner.OnError(ctx, &wire.FDBError{Code: e.Code})
		return convertError(err)
	})
}

// Options returns a TransactionOptions handle.
func (tr Transaction) Options() TransactionOptions {
	return goTransactionOptions{tx: tr.t}
}

// SetReadVersion sets the read version for this transaction.
func (tr Transaction) SetReadVersion(version int64) {
	tr.t.inner.SetReadVersion(version)
}

// Reset resets the transaction to its initial state.
// NOT safe to call concurrently with other Transaction methods.
// Drain transaction-owned futures (Get/GetRange/Commit) first; their work uses the handle.
// Committed watch futures need not drain: they survive Reset and retain future/parent cancellation.
func (tr Transaction) Reset() {
	// Reset in place: NativeAPI cloneAndReset preserves committedVersion and
	// tenant identity while clearing user options and restoring DB defaults.
	tr.t.inner.Reset()
	tr.t.versionstamps = true
	err, pending := tr.t.db.applyTxDefaults(tr.t, true)
	if tr.t.defaults != nil {
		tr.t.defaults.err, tr.t.defaults.pendingTimeout = err, pending
	}
}

// AddReadConflictRange adds a read conflict range. As in libfdb_c it returns only inverted_range;
// key_outside_legal_range is deferred to the next operation and the commit (RFC-268).
func (tr Transaction) AddReadConflictRange(er ExactRange) error {
	begin, end := er.FDBRangeKeys()
	return convertError(tr.t.inner.AddReadConflictRange(begin.FDBKey(), end.FDBKey()))
}

// AddReadConflictRangeBytes adds a read conflict range [begin, end) using raw byte slices.
func (tr Transaction) AddReadConflictRangeBytes(begin, end []byte) error {
	return convertError(tr.t.inner.AddReadConflictRange(begin, end))
}

// AddReadConflictKey adds a read conflict on a single key. It returns nil; an illegal key
// defers key_outside_legal_range as AddReadConflictRange does.
func (tr Transaction) AddReadConflictKey(key KeyConvertible) error {
	tr.t.inner.AddReadConflictKey(key.FDBKey())
	return nil
}

// AddReadConflictKeyBytes adds a read conflict on a single key using a raw byte slice.
func (tr Transaction) AddReadConflictKeyBytes(key []byte) error {
	tr.t.inner.AddReadConflictKey(key)
	return nil
}

// AddWriteConflictRange adds a write conflict range. It returns only inverted_range;
// as with libfdb_c, a range past the maximum write key fails the next operation and
// the commit with key_outside_legal_range instead.
func (tr Transaction) AddWriteConflictRange(er ExactRange) error {
	begin, end := er.FDBRangeKeys()
	return convertError(tr.t.inner.AddWriteConflictRange(begin.FDBKey(), end.FDBKey()))
}

// AddWriteConflictRangeBytes adds a write conflict range [begin, end) using raw byte slices.
func (tr Transaction) AddWriteConflictRangeBytes(begin, end []byte) error {
	return convertError(tr.t.inner.AddWriteConflictRange(begin, end))
}

// AddWriteConflictKey adds a write conflict on a single key.
func (tr Transaction) AddWriteConflictKey(key KeyConvertible) error {
	tr.t.inner.AddWriteConflictKey(key.FDBKey())
	return nil
}

// AddWriteConflictKeyBytes adds a write conflict on a single key using a raw byte slice.
func (tr Transaction) AddWriteConflictKeyBytes(key []byte) error {
	tr.t.inner.AddWriteConflictKey(key)
	return nil
}

// Watch returns a future that becomes ready when the value associated with the
// given key changes. The watch is a long-poll to the storage server.
func (tr Transaction) Watch(key KeyConvertible) FutureNil {
	inner, ctx := tr.t.inner, tr.t.ctx
	k := bytes.Clone(key.FDBKey())
	// Capture the watched value AND the read version at the transaction's read
	// version SYNCHRONOUSLY, before returning the future. The watch fires when the
	// storage server sees a value different from this one, so both must be pinned
	// at a version BEFORE any later transaction changes the key. Doing it in the
	// future's goroutine (as before) races subsequent mutations and the
	// transaction's own postCommitReset: the value-read could land after a modify
	// (watch registered against the already-current value, never fires), and the
	// read version could be cleared to 0 by commit before the async poll sends the
	// watch. Capturing both here and threading them through keeps only the
	// long-poll asynchronous.
	value, readVersion, span, watchCtx, watchCancel, setupErr := inner.WatchSetup(ctx, k)
	// RFC-170 (#8): capture THIS incarnation's commit-completion signal synchronously (still inside the
	// user's Transact body, before the wrapper's commit). The async future below blocks on it and
	// registers the watch at the COMMITTED version, not the read version — so `Set(k,B); w=Watch(k)` stays
	// pending until the next EXTERNAL change instead of firing on the txn's own write.
	act := inner.WatchActivationFor(watchCtx)
	// Cancel() on the returned future cancels THIS watch (its scoped context → WatchPoll drains and
	// releases the outstanding-watch slot), so an app can free ONE unneeded watch without touching the
	// transaction's other watches — the base future Cancel() only completes the future, which
	// would leave the slot charged until the key changed. On a setup failure watchCancel is nil (already
	// cancelled+deregistered in WatchSetup); guard the hook.
	cancelHook := func() {}
	if watchCancel != nil {
		cancelHook = watchCancel
	}
	return newFutureNilCancel(func() error {
		if setupErr != nil {
			return convertError(setupErr)
		}
		// Block until this incarnation commits (→ committedVersion) or is abandoned/cancelled, THEN arm
		// the watch. A never-committed / reset / Cancel'd watch drains here without registering.
		watchVersion, err := inner.AwaitWatchCommit(watchCtx, act, readVersion)
		if err != nil {
			// The watch aborted before reaching WatchPoll — the only path that releases the reserved
			// outstanding-watch slot + deregisters the scoped context. Do both here, else the slot leaks
			// → too_many_watches under MAX_WATCHES in retry/cancel-heavy flows.
			inner.ReleaseWatch()
			if watchCancel != nil {
				watchCancel()
			}
			return convertError(err)
		}
		return convertError(inner.WatchPoll(watchCtx, watchCancel, k, value, watchVersion, span))
	}, cancelHook)
}

// CreateTenant creates a tenant within this transaction.
// Convenience method matching Apple binding — delegates to Database.CreateTenant.
func (tr Transaction) CreateTenant(name KeyConvertible) error {
	return tr.t.db.CreateTenant(name)
}

// DeleteTenant deletes a tenant within this transaction.
// Convenience method matching Apple binding — delegates to Database.DeleteTenant.
func (tr Transaction) DeleteTenant(name KeyConvertible) error {
	return tr.t.db.DeleteTenant(name)
}

// ListTenants lists all tenants.
// Convenience method matching Apple binding — delegates to Database.ListTenants.
func (tr Transaction) ListTenants() ([]Key, error) {
	return tr.t.db.ListTenants()
}

// LocalityGetAddressesForKey returns the addresses of storage servers that
// hold the given key. Uses the location cache, querying the cluster on miss.
func (tr Transaction) LocalityGetAddressesForKey(key KeyConvertible) FutureStringSlice {
	inner, ctx := tr.t.inner, tr.t.ctx
	k := bytes.Clone(key.FDBKey())
	return newFutureStringSlice(func() ([]string, error) {
		addrs, err := inner.GetAddressesForKey(ctx, k)
		if err != nil {
			return nil, convertError(err)
		}
		return addrs, nil
	})
}

func newFutureStringSlice(fn func() ([]string, error)) FutureStringSlice {
	f := &futureStringSlice{}
	f.init()
	runFuture(&f.futureBase, &f.val, fn)
	return f
}

// Transact implements Transactor for composability.
// Catches Error panics from MustGet() and returns them as errors,
// matching the Apple binding's panicToError recovery.
func (tr Transaction) Transact(f func(WritableTransaction) (any, error)) (r any, e error) {
	defer panicToError(&e)
	return f(tr)
}

// ReadTransact implements ReadTransactor for composability.
func (tr Transaction) ReadTransact(f func(ReadTransaction) (any, error)) (r any, e error) {
	defer panicToError(&e)
	return f(tr)
}

// WrapTransaction wraps an existing client.Transaction as an fdb.Transaction.
// This is useful when you need to pass a client.Transaction to code that
// expects the fdb facade types (e.g., the directory layer).
func WrapTransaction(tx *client.Transaction, db Database) Transaction {
	return Transaction{t: &transaction{
		inner:         tx,
		db:            db,
		ctx:           db.d.ctx,
		versionstamps: true,
	}}
}

// panicToError catches error panics and returns them as errors, unchanged, as
// the Apple binding's panicToError does. Apple's catches only fdb.Error (the C
// client produces nothing else), but the pure-Go client can surface arbitrary
// errors (network, context, etc.) via MustGet(), so we catch the full error
// interface. The retry-loop wrappers convert the result for OnError themselves
// (bodyRun.run), keeping the raw error for the caller.
func panicToError(e *error) {
	if r := recover(); r != nil {
		if err, ok := r.(error); ok {
			*e = err
		} else {
			panic(r) // re-panic non-error panics
		}
	}
}

// bodyRun is one execution of a transactional body inside the client's retry
// loop. It hands the loop the body's error with any FDB code exposed as a bare
// *wire.FDBError (what OnError recognizes) and keeps the error the body actually
// returned, so the wrapper can give it back to the caller (keepBodyError).
//
// The kept error is the LAST execution's: reset when an execution starts, set
// only when its body fails. An earlier execution's error therefore never pairs
// with a later commit failure of the same code.
type bodyRun struct {
	err error
}

// run executes body once. A panicking error is caught raw, so the kept error is
// the panic value itself, chain intact.
func (b *bodyRun) run(body func() (any, error)) (r any, e error) {
	b.err = nil
	defer func() {
		b.err = e
		e = unconvertError(e)
	}()
	defer panicToError(&e)
	return body()
}

// keepBodyError maps the client loop's terminal error for the caller. It follows
// the Apple binding's retryable (bindings/go/src/fdb/database.go:163-191 at
// 7.3.77): the attempt's own error is replaced only when OnError's error is not
// an FDB error or carries a different code. fdb_transaction_on_error almost
// always re-raises the same code, so a body error that wraps a retryable code
// reaches the caller with its chain at the retry limit, as it does through the
// Apple binding and the libfdb_c backend (libfdbc/backend.go).
func (b *bodyRun) keepBodyError(err error) error {
	var loopErr *wire.FDBError
	if b.err != nil && errors.As(err, &loopErr) {
		if code, ok := fdbErrorCode(b.err); ok && code == loopErr.Code {
			return b.err
		}
	}
	return convertError(err)
}

// fdbErrorCode returns the FDB code an error chain carries, in either form.
func fdbErrorCode(err error) (int, bool) {
	var fe Error
	if errors.As(err, &fe) {
		return fe.Code, true
	}
	var we *wire.FDBError
	if errors.As(err, &we) {
		return we.Code, true
	}
	return 0, false
}

// convertError converts a client error to an fdb.Error or public fdb error type if applicable.
func convertError(err error) error {
	if err == nil {
		return nil
	}
	var fdbErr *wire.FDBError
	if errors.As(err, &fdbErr) {
		return Error{Code: fdbErr.Code}
	}
	var limitErr *client.RangeMaterializationLimitError
	if errors.As(err, &limitErr) {
		return &RangeMaterializationLimitError{
			LimitBytes:   limitErr.LimitBytes,
			ReachedBytes: limitErr.ReachedBytes,
			Cause:        stripClientLimitError(err),
		}
	}
	return err
}

// stripClientLimitError preserves non-client errors in err's unwrap tree while
// dropping *client.RangeMaterializationLimitError so convertError never leaks it.
func stripClientLimitError(err error) error {
	if err == nil {
		return nil
	}
	var target *client.RangeMaterializationLimitError
	if !errors.As(err, &target) {
		return err
	}
	if _, ok := err.(*client.RangeMaterializationLimitError); ok {
		return nil
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, sub := range multi.Unwrap() {
			if s := stripClientLimitError(sub); s != nil {
				kept = append(kept, s)
			}
		}
		return errors.Join(kept...)
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return stripClientLimitError(single.Unwrap())
	}
	return nil
}

// unconvertError converts fdb.Error back to *wire.FDBError so the
// client retry loop (OnError) can recognize it via errors.As.
// Without this, retryable errors from Get().Get() inside Transact
// escape the retry loop because OnError sees fdb.Error (not *wire.FDBError).
func unconvertError(err error) error {
	if err == nil {
		return nil
	}
	var fdbErr Error
	if errors.As(err, &fdbErr) {
		return &wire.FDBError{Code: fdbErr.Code}
	}
	return err
}
