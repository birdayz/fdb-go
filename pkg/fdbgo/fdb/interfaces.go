package fdb

import (
	"context"
	"time"
)

// Transactor can execute a function that requires a Transaction.
// Both Database and Transaction implement Transactor.
type Transactor interface {
	// Transact runs the provided function inside a writable transaction.
	Transact(func(WritableTransaction) (any, error)) (any, error)
	ReadTransactor
}

// ReadTransactor can execute a function that requires a ReadTransaction.
// Database, Transaction, and Snapshot implement ReadTransactor.
type ReadTransactor interface {
	// ReadTransact runs the provided function inside a read-only transaction.
	ReadTransact(func(ReadTransaction) (any, error)) (any, error)
}

// CtxTransactor is an OPTIONAL capability: a Transactor whose retry loop, backoff,
// and reads are bounded by a caller context. Database and Tenant implement it;
// recordlayer.Run type-asserts for it and falls back to Transact otherwise (so the
// Transactor interface stays unwidened and Transaction — which has no retry loop —
// needs no meaningless TransactCtx). Per RFC-090 the dispatched commit and its
// commit_unknown_result barrier deliberately run on a DETACHED context, so the
// caller's ctx never cancels an in-flight commit. The transaction timeout and Cancel
// end the public wait; Reset additionally drops the retained native commit actor.
type CtxTransactor interface {
	// TransactCtx runs f inside a retried writable transaction bounded by ctx.
	TransactCtx(ctx context.Context, f func(WritableTransaction) (any, error)) (any, error)
}

// CtxReadTransactor is the read-side analog of CtxTransactor (bounds the read-retry
// loop + backoff by the caller context).
type CtxReadTransactor interface {
	// ReadTransactCtx runs f inside a retried read-only transaction bounded by ctx.
	ReadTransactCtx(ctx context.Context, f func(ReadTransaction) (any, error)) (any, error)
}

// MappedRangeReader is an optional serializable read capability. The pure-Go
// Transaction implements it; Snapshot and the libfdb_c backend do not.
type MappedRangeReader interface {
	// GetMappedRange performs a mapped range read over r using the given mapper specification.
	GetMappedRange(r ExactRange, mapper []byte, options RangeOptions) MappedRangeResult
}

// MappedRangeSkipReader applies an initial primary-row Skip without fetching the
// skipped records. It preserves those primary keys in the serializable conflict.
// Skip has Java's signed 32-bit domain; negative values behave like zero.
type MappedRangeSkipReader interface {
	// GetMappedRangeWithSkip performs a mapped range read after skipping skip initial primary rows.
	GetMappedRangeWithSkip(r ExactRange, mapper []byte, options RangeOptions, skip int32) MappedRangeResult
}

// ReadVersionInstantReporter is an OPTIONAL capability: a transaction that can say
// WHEN its current read version was obtained, i.e. when FDB's 5-second MVCC window
// opened for it. ok is false when no read version is held or when the version was
// supplied by the caller (SetReadVersion), whose window opened at an instant the
// client never observed.
//
// Optional, and type-asserted at the call site, for the same reason CtxTransactor is
// (RFC-109): a backend that cannot report it — the cgo escape hatch has no such
// accessor — must not be forced to fake one. A layer budgeting against the MVCC
// window falls back to its own anchor when the assertion fails, so the capability
// SHARPENS the budget where available and never gates correctness on it.
type ReadVersionInstantReporter interface {
	// ReadVersionInstant returns the time when the transaction's current read version was obtained, if known.
	ReadVersionInstant() (time.Time, bool)
}

// ReadTransaction can asynchronously read from a FoundationDB database.
// Transaction and Snapshot both satisfy ReadTransaction.
//
// GetDatabase() is intentionally OFF this interface (RFC-109): it returns the
// concrete pure-Go fdb.Database (a ~40-method handle a cgo backend cannot
// build), and nothing in the record layer calls it through the interface — same
// rationale as Watch/Locality/tenant methods staying concrete-only. It remains a
// concrete method on Transaction/Snapshot for direct-typed callers.
type ReadTransaction interface {
	// Get asynchronously reads the value associated with key, or nil if absent.
	Get(key KeyConvertible) FutureByteSlice
	// GetKey asynchronously resolves sel to a database key.
	GetKey(sel Selectable) FutureKey
	// GetRange performs a range read over r according to options.
	GetRange(r Range, options RangeOptions) RangeResult
	// GetReadVersion asynchronously returns the transaction's read version.
	GetReadVersion() FutureInt64
	// Snapshot returns a snapshot view of this transaction that omits read conflict ranges.
	Snapshot() ReadTransaction
	// GetEstimatedRangeSizeBytes asynchronously returns an estimate of the byte size of r.
	GetEstimatedRangeSizeBytes(r ExactRange) FutureInt64
	// GetRangeSplitPoints asynchronously returns suggested split keys in r for chunks of roughly chunkSize bytes.
	GetRangeSplitPoints(r ExactRange, chunkSize int64) FutureKeyArray
	// Options returns a handle for configuring options on this transaction.
	Options() TransactionOptions

	ReadTransactor
}

// WritableTransaction extends ReadTransaction with write operations.
// Only Transaction satisfies this (not Snapshot).
type WritableTransaction interface {
	ReadTransaction

	// Mutations

	// Set writes a key-value pair in the transaction.
	Set(key KeyConvertible, value []byte)
	// Clear removes key from the database.
	Clear(key KeyConvertible)
	// ClearRange removes all keys in the half-open range er.
	ClearRange(er ExactRange)

	// Atomic mutations

	// Add performs an atomic little-endian addition of param to key.
	Add(key KeyConvertible, param []byte)
	// And performs an atomic bitwise AND of param with key.
	And(key KeyConvertible, param []byte)
	// BitAnd performs an atomic bitwise AND of param with key.
	BitAnd(key KeyConvertible, param []byte)
	// Or performs an atomic bitwise OR of param with key.
	Or(key KeyConvertible, param []byte)
	// BitOr performs an atomic bitwise OR of param with key.
	BitOr(key KeyConvertible, param []byte)
	// Xor performs an atomic bitwise XOR of param with key.
	Xor(key KeyConvertible, param []byte)
	// BitXor performs an atomic bitwise XOR of param with key.
	BitXor(key KeyConvertible, param []byte)
	// Max atomically sets key to the little-endian unsigned maximum of its value and param.
	Max(key KeyConvertible, param []byte)
	// Min atomically sets key to the little-endian unsigned minimum of its value and param.
	Min(key KeyConvertible, param []byte)
	// ByteMax atomically sets key to the lexicographic maximum of its value and param.
	ByteMax(key KeyConvertible, param []byte)
	// ByteMin atomically sets key to the lexicographic minimum of its value and param.
	ByteMin(key KeyConvertible, param []byte)
	// AppendIfFits atomically appends param to key if the result fits within the value size limit.
	AppendIfFits(key KeyConvertible, param []byte)
	// CompareAndClear atomically clears key if its value equals param.
	CompareAndClear(key KeyConvertible, param []byte)
	// SetVersionstampedKey sets a key containing an incomplete versionstamp placeholder.
	SetVersionstampedKey(key KeyConvertible, param []byte)
	// SetVersionstampedValue sets a value containing an incomplete versionstamp placeholder.
	SetVersionstampedValue(key KeyConvertible, param []byte)

	// []byte fast-path overloads — avoid KeyConvertible boxing on the hot index-
	// maintenance path (RFC-109: callers invoke these through the interface, so they
	// must be on it; both backends implement them).

	// SetBytes sets a key-value pair using raw byte slices.
	SetBytes(key, value []byte)
	// ClearBytes removes key using a raw byte slice.
	ClearBytes(key []byte)
	// AddBytes performs an atomic little-endian addition using raw byte slices.
	AddBytes(key, param []byte)
	// MaxBytes performs an atomic little-endian unsigned maximum using raw byte slices.
	MaxBytes(key, param []byte)
	// MinBytes performs an atomic little-endian unsigned minimum using raw byte slices.
	MinBytes(key, param []byte)
	// AppendIfFitsBytes performs an atomic AppendIfFits using raw byte slices.
	AppendIfFitsBytes(key, param []byte)
	// CompareAndClearBytes performs an atomic CompareAndClear using raw byte slices.
	CompareAndClearBytes(key, param []byte)

	// Conflict ranges

	// AddReadConflictRange adds er as a read conflict range for the transaction.
	AddReadConflictRange(er ExactRange) error
	// AddReadConflictRangeBytes adds [begin, end) as a read conflict range using raw byte slices.
	AddReadConflictRangeBytes(begin, end []byte) error
	// AddReadConflictKey adds a read conflict on key.
	AddReadConflictKey(key KeyConvertible) error
	// AddReadConflictKeyBytes adds a read conflict on key using a raw byte slice.
	AddReadConflictKeyBytes(key []byte) error
	// AddWriteConflictRange adds er as a write conflict range for the transaction.
	AddWriteConflictRange(er ExactRange) error
	// AddWriteConflictRangeBytes adds [begin, end) as a write conflict range using raw byte slices.
	AddWriteConflictRangeBytes(begin, end []byte) error
	// AddWriteConflictKey adds a write conflict on key.
	AddWriteConflictKey(key KeyConvertible) error
	// AddWriteConflictKeyBytes adds a write conflict on key using a raw byte slice.
	AddWriteConflictKeyBytes(key []byte) error

	// Transaction lifecycle

	// Commit asynchronously commits the transaction to the cluster.
	Commit() FutureNil
	// Cancel cancels the transaction.
	Cancel()
	// Reset resets the transaction back to its initial state.
	Reset()
	// OnError handles a transaction error and returns a future that resolves after backoff if retryable.
	OnError(e Error) FutureNil
	// SetReadVersion explicitly sets the read version for the transaction.
	SetReadVersion(version int64)

	// Post-commit

	// GetCommittedVersion returns the commit version of the transaction, or -1 before a write commit or after a read-only commit (Reset and OnError preserve the last committed version).
	GetCommittedVersion() (int64, error)
	// GetVersionstamp asynchronously returns the versionstamp used by versionstamp operations in this transaction.
	GetVersionstamp() FutureKey
	// GetApproximateSize asynchronously returns the approximate transaction size so far.
	GetApproximateSize() FutureInt64
}
