package fdb

import (
	"sync"
	"sync/atomic"

	"fdb.dev/internal/fdbgo/client"
)

// RawFuture represents the low-level readiness and cancellation contract
// shared by FoundationDB futures.
type RawFuture interface {
	// BlockUntilReady blocks until the future completes or is cancelled.
	BlockUntilReady()
	// IsReady reports whether the future has completed without blocking.
	IsReady() bool
	// Cancel completes the future with operation_cancelled (1101) if it is not yet ready.
	Cancel()
}

// futureBase is the completion shared by every future: the operation or a
// Cancel publishes exactly once, and readers wait on done.
type futureBase struct {
	done chan struct{}
	once sync.Once
	err  error
}

func (f *futureBase) init() {
	f.done = make(chan struct{})
}

func (f *futureBase) finish(set func()) {
	f.once.Do(func() {
		set()
		close(f.done)
	})
}

func (f *futureBase) BlockUntilReady() {
	<-f.done
}

func (f *futureBase) IsReady() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// Cancel completes a future that is not yet ready with operation_cancelled
// (1101), as fdb_future_cancel does; the operation itself is not stopped.
func (f *futureBase) Cancel() {
	f.finish(func() { f.err = Error{Code: 1101} })
}

// runFuture resolves f from fn on its own goroutine; a Cancel may win.
func runFuture[T any](f *futureBase, val *T, fn func() (T, error)) {
	go func() {
		var v T
		var err error
		defer func() { f.finish(func() { *val, f.err = v, err }) }()
		defer recoverFuturePanic(func(e error) { err = e })
		v, err = fn()
	}()
}

// FutureByteSlice represents the asynchronous result of a function that
// returns a byte slice.
type FutureByteSlice interface {
	// Get blocks until the future is ready and returns the resulting byte slice or error.
	Get() ([]byte, error)
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet() []byte
	RawFuture
}

type futureByteSlice struct {
	futureBase
	val []byte
}

func (f *futureByteSlice) Get() ([]byte, error) {
	f.BlockUntilReady()
	return f.val, f.err
}

func (f *futureByteSlice) MustGet() []byte {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}

func newReadyFutureByteSlice(val []byte, err error) FutureByteSlice {
	f := &futureByteSlice{}
	f.init()
	f.finish(func() { f.val, f.err = val, err })
	return f
}

// startedFutureByteSlice is the future of a Get issued in the call: ready when
// the transaction answered it, else completed by a goroutine.
func startedFutureByteSlice(p *client.PendingValue) FutureByteSlice {
	if p.Ready() {
		v, err := p.Get()
		return newReadyFutureByteSlice(v, convertError(err))
	}
	return newFutureByteSlice(func() ([]byte, error) {
		v, err := p.Get()
		return v, convertError(err)
	})
}

func newFutureByteSlice(fn func() ([]byte, error)) FutureByteSlice {
	f := &futureByteSlice{}
	f.init()
	runFuture(&f.futureBase, &f.val, fn)
	return f
}

// newPendingFutureByteSlice wraps a pipelined read. Get resolves it on the
// caller's goroutine, so N Gets flush their N queued frames together; polling
// IsReady starts a background resolve instead, so it does become ready.
// A Get that is not yet ready makes one wake channel; nothing else allocates.
func newPendingFutureByteSlice(pending *client.PendingGet) FutureByteSlice {
	return &pendingFutureByteSlice{pending: pending}
}

// pendingRead is the part of *client.PendingGet a pipelined future waits on.
type pendingRead interface {
	ResolveOrAbort(abort <-chan struct{}) ([]byte, error, bool)
}

type pendingFutureByteSlice struct {
	pending pendingRead
	once    sync.Once
	ready   atomic.Bool
	polled  atomic.Bool
	val     []byte
	err     error

	wakeMu sync.Mutex
	wake   chan struct{} // closed by Cancel so blocked waiters return
	woken  bool
}

func (f *pendingFutureByteSlice) finish(val []byte, err error) {
	f.once.Do(func() {
		f.val, f.err = val, err
		f.ready.Store(true)
	})
}

// resolve may run on several goroutines: PendingGet.Resolve is memoized.
func (f *pendingFutureByteSlice) resolve() {
	if f.ready.Load() {
		return
	}
	f.wakeMu.Lock()
	if f.wake == nil {
		f.wake = make(chan struct{})
	}
	wake := f.wake
	f.wakeMu.Unlock()
	if f.ready.Load() { // a Cancel that found no channel completed first
		return
	}
	val, err, abandoned := f.pending.ResolveOrAbort(wake)
	if !abandoned {
		f.finish(val, convertError(err))
	}
}

func (f *pendingFutureByteSlice) Get() ([]byte, error) {
	f.resolve()
	return f.val, f.err
}

func (f *pendingFutureByteSlice) MustGet() []byte {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}

func (f *pendingFutureByteSlice) BlockUntilReady() { f.resolve() }

func (f *pendingFutureByteSlice) IsReady() bool {
	if f.ready.Load() {
		return true
	}
	if f.polled.CompareAndSwap(false, true) {
		go func() {
			defer recoverFuturePanic(func(e error) { f.finish(nil, e) })
			f.resolve()
		}()
	}
	return false
}

// Cancel wakes blocked waiters; the read still completes, for commit.
func (f *pendingFutureByteSlice) Cancel() {
	f.finish(nil, Error{Code: 1101})
	f.wakeMu.Lock()
	if f.wake != nil && !f.woken {
		f.woken = true
		close(f.wake)
	}
	f.wakeMu.Unlock()
}

// FutureNil represents the asynchronous result of a function that has no
// return value.
type FutureNil interface {
	// Get blocks until the future is ready and returns any error.
	Get() error
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet()
	RawFuture
}

type futureNil struct {
	futureBase
}

func (f *futureNil) Get() error {
	f.BlockUntilReady()
	return f.err
}

func (f *futureNil) MustGet() {
	if err := f.Get(); err != nil {
		panic(err)
	}
}

func newFutureNil(fn func() error) FutureNil {
	f := &futureNil{}
	f.init()
	runFuture(&f.futureBase, new(struct{}), func() (struct{}, error) { return struct{}{}, fn() })
	return f
}

// cancellableFutureNil is a FutureNil whose Cancel() completes with 1101 and runs a hook. Watch()
// uses it so that an app freeing an unneeded watch by Cancel()ing the returned future actually
// cancels the underlying watch (its context → the long-poll drains and releases its
// outstanding-watch slot). Without this the slot stays charged until the key changes.
type cancellableFutureNil struct {
	futureNil
	cancel func()
}

func (f *cancellableFutureNil) Cancel() {
	f.futureBase.Cancel() // before the hook, whose wake-up would publish its ctx error
	if f.cancel != nil {
		f.cancel()
	}
}

func newFutureNilCancel(fn func() error, cancel func()) FutureNil {
	f := &cancellableFutureNil{cancel: cancel}
	f.init()
	runFuture(&f.futureBase, new(struct{}), func() (struct{}, error) { return struct{}{}, fn() })
	return f
}

// FutureKey represents the asynchronous result of a function that returns
// a Key.
type FutureKey interface {
	// Get blocks until the future is ready and returns the resulting Key or error.
	Get() (Key, error)
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet() Key
	RawFuture
}

type futureKey struct {
	futureBase
	val Key
}

func (f *futureKey) Get() (Key, error) {
	f.BlockUntilReady()
	return f.val, f.err
}

func (f *futureKey) MustGet() Key {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}

func newReadyFutureKey(val Key, err error) FutureKey {
	f := &futureKey{}
	f.init()
	f.finish(func() { f.val, f.err = val, err })
	return f
}

func newFutureKey(fn func() (Key, error)) FutureKey {
	f := &futureKey{}
	f.init()
	runFuture(&f.futureBase, &f.val, fn)
	return f
}

// FutureInt64 represents the asynchronous result of a function that returns
// an int64.
type FutureInt64 interface {
	// Get blocks until the future is ready and returns the resulting int64 or error.
	Get() (int64, error)
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet() int64
	RawFuture
}

type futureInt64 struct {
	futureBase
	val int64
}

func (f *futureInt64) Get() (int64, error) {
	f.BlockUntilReady()
	return f.val, f.err
}

func (f *futureInt64) MustGet() int64 {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}

func newReadyFutureInt64(val int64, err error) FutureInt64 {
	f := &futureInt64{}
	f.init()
	f.finish(func() { f.val, f.err = val, err })
	return f
}

func newFutureInt64(fn func() (int64, error)) FutureInt64 {
	f := &futureInt64{}
	f.init()
	runFuture(&f.futureBase, &f.val, fn)
	return f
}

// FutureKeyArray represents the asynchronous result of a function that
// returns an array of keys.
type FutureKeyArray interface {
	// Get blocks until the future is ready and returns the resulting key slice or error.
	Get() ([]Key, error)
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet() []Key
	RawFuture
}

type futureKeyArray struct {
	futureBase
	val []Key
}

func (f *futureKeyArray) Get() ([]Key, error) {
	f.BlockUntilReady()
	return f.val, f.err
}

func (f *futureKeyArray) MustGet() []Key {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}

func newFutureKeyArray(fn func() ([]Key, error)) FutureKeyArray {
	f := &futureKeyArray{}
	f.init()
	runFuture(&f.futureBase, &f.val, fn)
	return f
}

// FutureStringSlice represents the asynchronous result of a function that
// returns a slice of strings.
type FutureStringSlice interface {
	// Get blocks until the future is ready and returns the resulting string slice or error.
	Get() ([]string, error)
	// MustGet calls Get and panics if it returns a non-nil error.
	MustGet() []string
	RawFuture
}

type futureStringSlice struct {
	futureBase
	val []string
}

func (f *futureStringSlice) Get() ([]string, error) {
	f.BlockUntilReady()
	return f.val, f.err
}

func (f *futureStringSlice) MustGet() []string {
	val, err := f.Get()
	if err != nil {
		panic(err)
	}
	return val
}
