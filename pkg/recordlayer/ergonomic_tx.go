package recordlayer

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"

	"fdb.dev/pkg/fdbgo/fdb"
)

// ErrReadOnlyTransaction is returned when a write or write-conflict operation
// is attempted inside a Read transaction.
var ErrReadOnlyTransaction = errors.New("recordlayer: write attempted inside Read transaction")

// Transact executes fn inside a read-write transaction with automatic retries
// and returns its typed result. If db is nil, fn is nil, or fn returns an error,
// the zero value of T and the error are returned.
func Transact[T any](ctx context.Context, db *FDBDatabase, fn func(*FDBRecordContext) (T, error)) (T, error) {
	var zero T
	if db == nil {
		return zero, fmt.Errorf("recordlayer: database must not be nil")
	}
	if fn == nil {
		return zero, fmt.Errorf("recordlayer: transaction callback must not be nil")
	}
	raw, err := db.Run(ctx, func(rctx *FDBRecordContext) (any, error) {
		return fn(rctx)
	})
	if err != nil {
		return zero, err
	}
	if raw == nil {
		return zero, nil
	}
	val, ok := raw.(T)
	if !ok {
		return zero, fmt.Errorf("recordlayer: unexpected transaction result type %T", raw)
	}
	return val, nil
}

// Read executes fn inside a read-only transaction with automatic retries and
// returns its typed result. The provided FDBRecordContext is backed by a
// read-only transaction with no commit round-trip; attempting a write or
// write-conflict operation records ErrReadOnlyTransaction without panicking and
// causes Read to return ErrReadOnlyTransaction.
func Read[T any](ctx context.Context, db *FDBDatabase, fn func(*FDBRecordContext) (T, error)) (T, error) {
	var zero T
	if db == nil {
		return zero, fmt.Errorf("recordlayer: database must not be nil")
	}
	if fn == nil {
		return zero, fmt.Errorf("recordlayer: read callback must not be nil")
	}
	raw, err := db.RunRead(ctx, func(rtx fdb.ReadTransaction) (any, error) {
		rctx, writeErr := newReadOnlyRecordContext(ctx, db, rtx)
		res, fnErr := fn(rctx)
		if ptr := writeErr.Load(); ptr != nil && *ptr != nil {
			if fnErr == nil || errors.Is(fnErr, *ptr) {
				if fnErr != nil {
					return nil, fnErr
				}
				return nil, *ptr
			}
			return nil, errors.Join(*ptr, fnErr)
		}
		return res, fnErr
	})
	if err != nil {
		return zero, err
	}
	if raw == nil {
		return zero, nil
	}
	val, ok := raw.(T)
	if !ok {
		return zero, fmt.Errorf("recordlayer: unexpected read result type %T", raw)
	}
	return val, nil
}

// Page holds a bounded or exhausted slice of cursor items along with pagination
// metadata for resuming the scan.
type Page[T any] struct {
	// Items contains the items collected from the cursor for this page.
	Items []T
	// Continuation holds the serialized continuation token to resume after Items,
	// or nil when the cursor reached the end of its source.
	Continuation []byte
	// HasMore reports whether the cursor stopped before exhausting all items.
	// Because CollectPage does not look ahead past limit, HasMore is true when
	// exactly limit items were returned with a non-end continuation, so the
	// next page may be empty if the source ended at that boundary.
	HasMore bool
	// NoNextReason describes why the cursor stopped producing items.
	NoNextReason NoNextReason
}

// CollectPage drains up to limit items from cursor (or until the cursor stops
// when limit <= 0), captures the continuation and NoNextReason, and closes
// cursor before returning.
func CollectPage[T any](ctx context.Context, cursor RecordCursor[T], limit int) (Page[T], error) {
	if cursor == nil {
		return Page[T]{}, fmt.Errorf("recordlayer: cursor must not be nil")
	}
	defer func() { _ = cursor.Close() }()

	if ctx == nil {
		ctx = context.Background()
	}

	var items []T
	var lastResult RecordCursorResult[T]
	hasLast := false

	for limit <= 0 || len(items) < limit {
		if err := ctx.Err(); err != nil {
			return Page[T]{}, err
		}
		result, err := cursor.OnNext(ctx)
		if err != nil {
			return Page[T]{}, err
		}
		if !result.HasNext() {
			return finalizeStoppedPage(items, result)
		}
		items = append(items, result.GetValue())
		lastResult = result
		hasLast = true
	}

	cont := lastResult.GetContinuation()
	if !hasLast || cont == nil || cont.IsEnd() {
		return Page[T]{
			Items:        items,
			NoNextReason: ReturnLimitReached,
		}, nil
	}
	contBytes, err := cont.ToBytes()
	if err != nil {
		return Page[T]{}, err
	}
	return Page[T]{
		Items:        items,
		Continuation: contBytes,
		HasMore:      true,
		NoNextReason: ReturnLimitReached,
	}, nil
}

func finalizeStoppedPage[T any](items []T, result RecordCursorResult[T]) (Page[T], error) {
	reason := result.GetNoNextReason()
	hasMore := reason != SourceExhausted
	cont := result.GetContinuation()
	if cont == nil || cont.IsEnd() {
		return Page[T]{
			Items:        items,
			HasMore:      hasMore,
			NoNextReason: reason,
		}, nil
	}
	contBytes, err := cont.ToBytes()
	if err != nil {
		return Page[T]{}, err
	}
	return Page[T]{
		Items:        items,
		Continuation: contBytes,
		HasMore:      hasMore,
		NoNextReason: reason,
	}, nil
}

// Seq returns a Go range-over-func iterator yielding (item, nil) for each
// element in cursor and closing cursor on exit (including early break). If an
// error or out-of-band truncation occurs, it yields (zero, err) once and stops.
// It is the context-first companion to Seq2(cursor, ctx).
func Seq[T any](ctx context.Context, cursor RecordCursor[T]) iter.Seq2[T, error] {
	if cursor == nil {
		return func(yield func(T, error) bool) {
			var zero T
			yield(zero, fmt.Errorf("recordlayer: cursor must not be nil"))
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return Seq2(cursor, ctx)
}

func newReadOnlyRecordContext(ctx context.Context, db *FDBDatabase, rtx fdb.ReadTransaction) (*FDBRecordContext, *atomic.Pointer[error]) {
	if ctx == nil {
		ctx = context.Background()
	}
	wrappedTx, writeErr := wrapReadOnlyTx(rtx)
	rc := db.NewRecordContextIn(ctx, wrappedTx)
	rc.transactionID = nextTransactionID.Add(1)
	rc.routeOwned = true
	return rc, writeErr
}

func wrapReadOnlyTx(rtx fdb.ReadTransaction) (fdb.WritableTransaction, *atomic.Pointer[error]) {
	writeErr := &atomic.Pointer[error]{}
	base := readOnlyTxAdapter{
		ReadTransaction: rtx,
		writeErr:        writeErr,
	}
	mr, hasMR := rtx.(fdb.MappedRangeReader)
	mrs, hasMRS := rtx.(fdb.MappedRangeSkipReader)
	rvi, hasRVI := rtx.(fdb.ReadVersionInstantReporter)
	switch {
	case hasMR && hasMRS && hasRVI:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeReader
			fdb.MappedRangeSkipReader
			fdb.ReadVersionInstantReporter
		}{base, mr, mrs, rvi}, writeErr
	case hasMR && hasMRS:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeReader
			fdb.MappedRangeSkipReader
		}{base, mr, mrs}, writeErr
	case hasMR && hasRVI:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeReader
			fdb.ReadVersionInstantReporter
		}{base, mr, rvi}, writeErr
	case hasMRS && hasRVI:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeSkipReader
			fdb.ReadVersionInstantReporter
		}{base, mrs, rvi}, writeErr
	case hasMR:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeReader
		}{base, mr}, writeErr
	case hasMRS:
		return struct {
			readOnlyTxAdapter
			fdb.MappedRangeSkipReader
		}{base, mrs}, writeErr
	case hasRVI:
		return struct {
			readOnlyTxAdapter
			fdb.ReadVersionInstantReporter
		}{base, rvi}, writeErr
	default:
		return base, writeErr
	}
}

type readOnlyTxAdapter struct {
	fdb.ReadTransaction
	writeErr *atomic.Pointer[error]
}

func (a readOnlyTxAdapter) recordWrite() {
	if a.writeErr != nil {
		err := ErrReadOnlyTransaction
		a.writeErr.CompareAndSwap(nil, &err)
	}
}

func (a readOnlyTxAdapter) Set(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) Clear(fdb.KeyConvertible)                          { a.recordWrite() }
func (a readOnlyTxAdapter) ClearRange(fdb.ExactRange)                         { a.recordWrite() }
func (a readOnlyTxAdapter) Add(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) And(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) BitAnd(fdb.KeyConvertible, []byte)                 { a.recordWrite() }
func (a readOnlyTxAdapter) Or(fdb.KeyConvertible, []byte)                     { a.recordWrite() }
func (a readOnlyTxAdapter) BitOr(fdb.KeyConvertible, []byte)                  { a.recordWrite() }
func (a readOnlyTxAdapter) Xor(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) BitXor(fdb.KeyConvertible, []byte)                 { a.recordWrite() }
func (a readOnlyTxAdapter) Max(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) Min(fdb.KeyConvertible, []byte)                    { a.recordWrite() }
func (a readOnlyTxAdapter) ByteMax(fdb.KeyConvertible, []byte)                { a.recordWrite() }
func (a readOnlyTxAdapter) ByteMin(fdb.KeyConvertible, []byte)                { a.recordWrite() }
func (a readOnlyTxAdapter) AppendIfFits(fdb.KeyConvertible, []byte)           { a.recordWrite() }
func (a readOnlyTxAdapter) CompareAndClear(fdb.KeyConvertible, []byte)        { a.recordWrite() }
func (a readOnlyTxAdapter) SetVersionstampedKey(fdb.KeyConvertible, []byte)   { a.recordWrite() }
func (a readOnlyTxAdapter) SetVersionstampedValue(fdb.KeyConvertible, []byte) { a.recordWrite() }
func (a readOnlyTxAdapter) SetBytes([]byte, []byte)                           { a.recordWrite() }
func (a readOnlyTxAdapter) ClearBytes([]byte)                                 { a.recordWrite() }
func (a readOnlyTxAdapter) AddBytes([]byte, []byte)                           { a.recordWrite() }
func (a readOnlyTxAdapter) MaxBytes([]byte, []byte)                           { a.recordWrite() }
func (a readOnlyTxAdapter) MinBytes([]byte, []byte)                           { a.recordWrite() }
func (a readOnlyTxAdapter) AppendIfFitsBytes([]byte, []byte)                  { a.recordWrite() }
func (a readOnlyTxAdapter) CompareAndClearBytes([]byte, []byte)               { a.recordWrite() }

func (a readOnlyTxAdapter) AddReadConflictRange(er fdb.ExactRange) error {
	if wt, ok := a.ReadTransaction.(fdb.WritableTransaction); ok {
		return wt.AddReadConflictRange(er)
	}
	return nil
}

func (a readOnlyTxAdapter) AddReadConflictRangeBytes(begin, end []byte) error {
	if wt, ok := a.ReadTransaction.(fdb.WritableTransaction); ok {
		return wt.AddReadConflictRangeBytes(begin, end)
	}
	return nil
}

func (a readOnlyTxAdapter) AddReadConflictKey(key fdb.KeyConvertible) error {
	if wt, ok := a.ReadTransaction.(fdb.WritableTransaction); ok {
		return wt.AddReadConflictKey(key)
	}
	return nil
}

func (a readOnlyTxAdapter) AddReadConflictKeyBytes(key []byte) error {
	if wt, ok := a.ReadTransaction.(fdb.WritableTransaction); ok {
		return wt.AddReadConflictKeyBytes(key)
	}
	return nil
}

func (a readOnlyTxAdapter) AddWriteConflictRange(fdb.ExactRange) error {
	a.recordWrite()
	return ErrReadOnlyTransaction
}

func (a readOnlyTxAdapter) AddWriteConflictRangeBytes([]byte, []byte) error {
	a.recordWrite()
	return ErrReadOnlyTransaction
}

func (a readOnlyTxAdapter) AddWriteConflictKey(fdb.KeyConvertible) error {
	a.recordWrite()
	return ErrReadOnlyTransaction
}

func (a readOnlyTxAdapter) AddWriteConflictKeyBytes([]byte) error {
	a.recordWrite()
	return ErrReadOnlyTransaction
}

func (a readOnlyTxAdapter) Commit() fdb.FutureNil {
	a.recordWrite()
	return readOnlyFutureNil{}
}

func (a readOnlyTxAdapter) Cancel()                         {}
func (a readOnlyTxAdapter) Reset()                          {}
func (a readOnlyTxAdapter) OnError(fdb.Error) fdb.FutureNil { return readOnlyFutureNil{} }
func (a readOnlyTxAdapter) SetReadVersion(int64)            {}
func (a readOnlyTxAdapter) GetCommittedVersion() (int64, error) {
	return 0, ErrReadOnlyTransaction
}

func (a readOnlyTxAdapter) GetVersionstamp() fdb.FutureKey {
	return readOnlyFutureKey{}
}

func (a readOnlyTxAdapter) GetApproximateSize() fdb.FutureInt64 {
	return readOnlyFutureInt64{}
}

type readOnlyFutureNil struct{}

func (readOnlyFutureNil) Get() error       { return ErrReadOnlyTransaction }
func (readOnlyFutureNil) MustGet()         { panic(ErrReadOnlyTransaction) }
func (readOnlyFutureNil) BlockUntilReady() {}
func (readOnlyFutureNil) IsReady() bool    { return true }
func (readOnlyFutureNil) Cancel()          {}
func (readOnlyFutureNil) GetWithContext(context.Context) error {
	return ErrReadOnlyTransaction
}

type readOnlyFutureKey struct{}

func (readOnlyFutureKey) Get() (fdb.Key, error) { return nil, ErrReadOnlyTransaction }
func (readOnlyFutureKey) MustGet() fdb.Key      { panic(ErrReadOnlyTransaction) }
func (readOnlyFutureKey) BlockUntilReady()      {}
func (readOnlyFutureKey) IsReady() bool         { return true }
func (readOnlyFutureKey) Cancel()               {}
func (readOnlyFutureKey) GetWithContext(context.Context) (fdb.Key, error) {
	return nil, ErrReadOnlyTransaction
}

type readOnlyFutureInt64 struct{}

func (readOnlyFutureInt64) Get() (int64, error) { return 0, ErrReadOnlyTransaction }
func (readOnlyFutureInt64) MustGet() int64      { panic(ErrReadOnlyTransaction) }
func (readOnlyFutureInt64) BlockUntilReady()    {}
func (readOnlyFutureInt64) IsReady() bool       { return true }
func (readOnlyFutureInt64) Cancel()             {}
func (readOnlyFutureInt64) GetWithContext(context.Context) (int64, error) {
	return 0, ErrReadOnlyTransaction
}
