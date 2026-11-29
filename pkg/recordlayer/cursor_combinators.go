// Portions derived from FoundationDB Record Layer (RecordCursor.java,
// OrElseCursor.java, ConcatCursor.java, AutoContinuingCursor.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"context"
	"fmt"
	"math"

	"google.golang.org/protobuf/proto"

	cursorpb "fdb.dev/internal/pb/cursor"
)

// filterCursor wraps another cursor and filters records by a predicate.
// Filtered records are skipped silently; continuations are forwarded from the inner cursor.
type filterCursor[T any] struct {
	inner     RecordCursor[T]
	predicate func(T) bool
	// lastNoNext replays the terminal result on re-call (Java FilterCursor
	// caches every no-next), so a non-idempotent inner is never re-pulled.
	lastNoNext *RecordCursorResult[T]
}

func (c *filterCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[T]{}, err
		}
		result, err := c.inner.OnNext(ctx)
		if err != nil {
			return result, err
		}
		if !result.HasNext() {
			c.lastNoNext = &result
			return result, nil
		}
		if c.predicate(result.GetValue()) {
			return result, nil
		}
		// Skip this record, keep iterating
	}
}

func (c *filterCursor[T]) Close() error {
	return c.inner.Close()
}

func (c *filterCursor[T]) IsClosed() bool { return c.inner.IsClosed() }

// SkipCursor wraps a cursor and skips the first n elements.
// Matches Java's RecordCursor.skip().
func SkipCursor[T any](cursor RecordCursor[T], n int) RecordCursor[T] {
	if n <= 0 {
		return cursor
	}
	return &skipCursor[T]{inner: cursor, remaining: n}
}

type skipCursor[T any] struct {
	inner     RecordCursor[T]
	remaining int
	// lastNoNext replays the terminal result on re-call (Java SkipCursor).
	lastNoNext *RecordCursorResult[T]
}

func (c *skipCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	for c.remaining > 0 {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[T]{}, err
		}
		result, err := c.inner.OnNext(ctx)
		if err != nil {
			return result, err
		}
		if !result.HasNext() {
			c.lastNoNext = &result
			return result, nil
		}
		c.remaining--
	}
	result, err := c.inner.OnNext(ctx)
	if err == nil && !result.HasNext() {
		c.lastNoNext = &result
	}
	return result, err
}

func (c *skipCursor[T]) Close() error { return c.inner.Close() }

func (c *skipCursor[T]) IsClosed() bool { return c.inner.IsClosed() }

// LimitRowsCursor wraps a cursor and limits to at most n elements.
// Matches Java's RecordCursor.limitRowsTo() exactly: 0 (and MaxInt) mean
// UNLIMITED — the cursor is returned unchanged — and a negative limit is an
// error (Java throws RecordCoreException("Invalid row limit"); Go's no-panic
// rule surfaces it as an error cursor). The previous n<=0→Empty reading
// silently inverted Java's 0-is-unlimited convention.
func LimitRowsCursor[T any](cursor RecordCursor[T], n int) RecordCursor[T] {
	if n < 0 {
		_ = cursor.Close()
		return &errorCursor[T]{err: fmt.Errorf("invalid row limit %d", n)}
	}
	if n == 0 || n == math.MaxInt {
		return cursor
	}
	return &limitRowsCursor[T]{inner: cursor, remaining: n}
}

type limitRowsCursor[T any] struct {
	inner      RecordCursor[T]
	remaining  int
	lastResult *RecordCursorResult[T] // cached from last inner read
}

func (c *limitRowsCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	// Already returned a terminal result — return it again.
	// Matches Java's RowLimitedCursor early return for cached !hasNext results.
	if c.lastResult != nil && !c.lastResult.HasNext() {
		return *c.lastResult, nil
	}

	if c.remaining <= 0 {
		_ = c.inner.Close()
		// Determine correct reason: if inner already signaled SOURCE_EXHAUSTED
		// (EndContinuation), propagate that. Otherwise, it's a limit.
		// Matches Java's RowLimitedCursor logic.
		var reason NoNextReason
		var cont RecordCursorContinuation
		if c.lastResult != nil && !c.lastResult.HasNext() && c.lastResult.GetContinuation().IsEnd() {
			reason = c.lastResult.GetNoNextReason()
			cont = c.lastResult.GetContinuation()
		} else if c.lastResult != nil {
			reason = ReturnLimitReached
			cont = c.lastResult.GetContinuation()
		} else {
			reason = ReturnLimitReached
			cont = &StartContinuation{}
		}
		result := NewResultNoNext[T](reason, cont)
		c.lastResult = &result
		return result, nil
	}

	result, err := c.inner.OnNext(ctx)
	if err != nil {
		return result, err
	}
	c.lastResult = &result
	if result.HasNext() {
		c.remaining--
	}
	return result, nil
}

func (c *limitRowsCursor[T]) Close() error { return c.inner.Close() }

func (c *limitRowsCursor[T]) IsClosed() bool { return c.inner.IsClosed() }

// SkipThenLimit is a convenience that skips n elements then limits to m.
// Matches Java's RecordCursor.skipThenLimit().
func SkipThenLimit[T any](cursor RecordCursor[T], skip, limit int) RecordCursor[T] {
	return LimitRowsCursor(SkipCursor(cursor, skip), limit)
}

// OrElse returns the primary cursor if it has results, otherwise falls back
// to the alternative cursor. Matches Java's RecordCursor.orElse().
func OrElse[T any](primary RecordCursor[T], alternative func() RecordCursor[T]) RecordCursor[T] {
	return OrElseWithContinuation(
		func(cont []byte) RecordCursor[T] { return primary },
		func(cont []byte) RecordCursor[T] { return alternative() },
		nil,
	)
}

// OrElseWithContinuation creates an OrElse cursor with continuation support.
// Matches Java's OrElseCursor with OrElseContinuation proto serialization.
// Both primary and alternative are cursor factories that accept continuation
// bytes for cross-transaction resume.
func OrElseWithContinuation[T any](
	primaryFactory CursorFactory[T],
	alternativeFactory CursorFactory[T],
	continuation []byte,
) RecordCursor[T] {
	c := &orElseCursor[T]{
		alternativeFactory: alternativeFactory,
		state:              cursorpb.OrElseContinuation_UNDECIDED,
	}

	if len(continuation) > 0 {
		var cont cursorpb.OrElseContinuation
		if err := UnmarshalVTAsJava(&cont, continuation); err != nil {
			// Java: throw new RecordCoreException("error parsing continuation", ex)
			//           .addLogInfo("raw_bytes", ...)  (OrElseCursor's constructor).
			// A corrupt continuation must fail, not silently restart from scratch.
			return &errorCursor[T]{err: &ContinuationParseError{RawBytes: continuation, Cause: err}}
		}
		// GetState() defaults to UNDECIDED when the field is absent, matching
		// Java proto2's parsed.getState().
		c.state = cont.GetState()
		switch c.state {
		case cursorpb.OrElseContinuation_UNDECIDED:
			c.primary = primaryFactory(cont.Continuation)
		case cursorpb.OrElseContinuation_USE_INNER:
			c.primary = primaryFactory(cont.Continuation)
			c.active = c.primary
		case cursorpb.OrElseContinuation_USE_OTHER:
			c.active = alternativeFactory(cont.Continuation)
		default:
			// vtprotobuf assigns any varint to the enum field (no closed-enum
			// check), so out-of-range states are reachable from wire input.
			// Java: throw new UnknownOrElseCursorStateException().
			return &errorCursor[T]{err: &UnknownOrElseCursorStateError{}}
		}
	} else {
		c.primary = primaryFactory(nil)
	}

	return c
}

type orElseCursor[T any] struct {
	primary            RecordCursor[T]
	alternativeFactory CursorFactory[T]
	active             RecordCursor[T]
	state              cursorpb.OrElseContinuation_State
	// lastNoNext replays the terminal result on a contract-violating re-call
	// (Java OrElseCursor's cached no-next result) — never re-pulls the
	// primary/active cursor.
	lastNoNext *RecordCursorResult[T]
}

func (c *orElseCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	switch c.state {
	case cursorpb.OrElseContinuation_UNDECIDED:
		result, err := c.primary.OnNext(ctx)
		if err != nil {
			return result, err
		}
		if result.HasNext() {
			c.state = cursorpb.OrElseContinuation_USE_INNER
			c.active = c.primary
			cont := c.wrapContinuation(cursorpb.OrElseContinuation_USE_INNER, result.GetContinuation())
			return NewResultWithValue(result.GetValue(), cont), nil
		}
		if !result.GetNoNextReason().IsSourceExhausted() {
			cont := c.wrapContinuation(cursorpb.OrElseContinuation_UNDECIDED, result.GetContinuation())
			res := NewResultNoNext[T](result.GetNoNextReason(), cont)
			c.lastNoNext = &res
			return res, nil
		}
		c.state = cursorpb.OrElseContinuation_USE_OTHER
		_ = c.primary.Close()
		c.active = c.alternativeFactory(nil)
		return c.advanceActive(ctx)
	case cursorpb.OrElseContinuation_USE_INNER, cursorpb.OrElseContinuation_USE_OTHER:
		return c.advanceActive(ctx)
	default:
		// Matches Java's onNext default arm: throw new UnknownOrElseCursorStateException().
		// Unreachable via the constructor (it rejects unknown states), kept as the
		// same defensive guard Java has.
		return RecordCursorResult[T]{}, &UnknownOrElseCursorStateError{}
	}
}

func (c *orElseCursor[T]) advanceActive(ctx context.Context) (RecordCursorResult[T], error) {
	result, err := c.active.OnNext(ctx)
	if err != nil {
		return result, err
	}
	if result.HasNext() {
		cont := c.wrapContinuation(c.state, result.GetContinuation())
		return NewResultWithValue(result.GetValue(), cont), nil
	}
	if result.GetContinuation().IsEnd() {
		c.lastNoNext = &result
		return result, nil
	}
	cont := c.wrapContinuation(c.state, result.GetContinuation())
	res := NewResultNoNext[T](result.GetNoNextReason(), cont)
	c.lastNoNext = &res
	return res, nil
}

func (c *orElseCursor[T]) wrapContinuation(state cursorpb.OrElseContinuation_State, inner RecordCursorContinuation) RecordCursorContinuation {
	return &orElseContinuationWrapper{state: state, inner: inner}
}

func (c *orElseCursor[T]) Close() error {
	if c.active != nil {
		return c.active.Close()
	}
	if c.primary != nil {
		return c.primary.Close()
	}
	return nil
}

func (c *orElseCursor[T]) IsClosed() bool {
	if c.active != nil {
		return c.active.IsClosed()
	}
	if c.primary != nil {
		return c.primary.IsClosed()
	}
	return true
}

type orElseContinuationWrapper struct {
	state cursorpb.OrElseContinuation_State
	inner RecordCursorContinuation
}

// ToBytes mirrors Java OrElseCursor.Continuation.toByteString/toBytes
// (OrElseCursor.java:194-211) exactly: when the wrapped continuation is at end
// OR serializes to empty bytes, the whole OrElse continuation collapses to nil
// — Java returns ByteString.EMPTY (toBytes → null) WITHOUT wrapping the state
// enum. The serialized branch decision (STATE) is deliberately dropped in
// exactly these cases: nil bytes mean "start" at every level, so a resume
// re-decides from UNDECIDED — deterministic on unchanged data (the primary
// that was empty is empty again), and identical to Java's resume semantics.
// Pinned by TestOrElseContinuationWrapperToBytes.
func (w *orElseContinuationWrapper) ToBytes() ([]byte, error) {
	if w.inner == nil || w.inner.IsEnd() {
		return nil, nil
	}
	innerBytes, err := w.inner.ToBytes()
	if err != nil {
		return nil, fmt.Errorf("orelse continuation inner: %w", err)
	}
	if len(innerBytes) == 0 {
		return nil, nil
	}
	oc := &cursorpb.OrElseContinuation{
		State:        w.state.Enum(),
		Continuation: innerBytes,
	}
	return oc.MarshalVT()
}

func (w *orElseContinuationWrapper) IsEnd() bool {
	return false
}

// concatCursor concatenates two cursors: returns all results from the first cursor,
// then all results from the second. Matches Java's ConcatCursor.
//
// Uses cursor factories (not raw cursors) so that on continuation resumption,
// only the relevant cursor is created. Continuation tokens are proto-wrapped
// with ConcatContinuation for wire compatibility with Java.
type concatCursor[T any] struct {
	firstFactory  CursorFactory[T]
	secondFactory CursorFactory[T]
	current       RecordCursor[T]
	onSecond      bool
	closed        bool
	// lastNoNext replays the terminal result on a contract-violating re-call.
	// Java's ConcatCursor has no explicit top-level guard — it gets replay for
	// free because every Java child cursor caches ITS no-next result; Go
	// latches here because the factory-produced child carries no such
	// guarantee (and the wrap re-encode must not run twice).
	lastNoNext *RecordCursorResult[T]
}

// ConcatCursors concatenates two cursor factories: results from first, then second.
// Continuation tokens are wire-compatible with Java's ConcatCursor.
func ConcatCursors[T any](first, second CursorFactory[T], continuation []byte) RecordCursor[T] {
	c := &concatCursor[T]{
		firstFactory:  first,
		secondFactory: second,
	}

	if len(continuation) > 0 {
		var cont cursorpb.ConcatContinuation
		if err := UnmarshalVTAsJava(&cont, continuation); err != nil {
			// Java: throw new RecordCoreException("Error parsing ConcatCursor continuation", ex)
			//           .addLogInfo("raw_bytes", ...)  (ConcatCursor's constructor).
			// A corrupt continuation must fail, not silently restart from scratch:
			// restarting re-emits rows the caller already consumed.
			return &errorCursor[T]{err: &ContinuationParseError{
				Message:  "Error parsing ConcatCursor continuation",
				RawBytes: continuation,
				Cause:    err,
			}}
		}
		if cont.GetSecond() {
			c.onSecond = true
			c.current = second(cont.GetContinuation())
		} else {
			c.current = first(cont.GetContinuation())
		}
	} else {
		c.current = first(nil)
	}

	return c
}

func (c *concatCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.closed {
		return NewResultNoNext[T](SourceExhausted, &EndContinuation{}), nil
	}
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}

	result, err := c.current.OnNext(ctx)
	if err != nil {
		return result, err
	}

	if result.HasNext() {
		// Wrap the inner continuation with ConcatContinuation
		innerCont := result.GetContinuation()
		wrapped, wrapErr := c.wrapContinuation(innerCont)
		if wrapErr != nil {
			return RecordCursorResult[T]{}, wrapErr
		}
		return NewResultWithValue(result.GetValue(), wrapped), nil
	}

	// Current cursor exhausted
	if !c.onSecond && result.GetNoNextReason() == SourceExhausted {
		// First cursor done — switch to second
		_ = c.current.Close()
		c.onSecond = true
		c.current = c.secondFactory(nil)
		return c.OnNext(ctx)
	}

	// Second cursor done or first stopped for non-exhaustion reason
	innerCont := result.GetContinuation()
	wrapped, wrapErr := c.wrapContinuation(innerCont)
	if wrapErr != nil {
		return RecordCursorResult[T]{}, wrapErr
	}
	res := NewResultNoNext[T](result.GetNoNextReason(), wrapped)
	c.lastNoNext = &res
	return res, nil
}

func (c *concatCursor[T]) wrapContinuation(inner RecordCursorContinuation) (RecordCursorContinuation, error) {
	if inner == nil || inner.IsEnd() {
		if c.onSecond {
			return &EndContinuation{}, nil
		}
		// First cursor at end but haven't switched yet
		return &concatContinuationWrapper{onSecond: false, inner: nil}, nil
	}
	innerBytes, err := inner.ToBytes()
	if err != nil {
		return nil, fmt.Errorf("concat continuation: %w", err)
	}
	return &concatContinuationWrapper{onSecond: c.onSecond, inner: innerBytes}, nil
}

type concatContinuationWrapper struct {
	onSecond bool
	inner    []byte
}

func (c *concatContinuationWrapper) ToBytes() ([]byte, error) {
	cont := &cursorpb.ConcatContinuation{
		Second:       proto.Bool(c.onSecond),
		Continuation: c.inner,
	}
	return cont.MarshalVT()
}

func (c *concatContinuationWrapper) IsEnd() bool {
	return false
}

func (c *concatCursor[T]) Close() error {
	c.closed = true
	if c.current != nil {
		return c.current.Close()
	}
	return nil
}

func (c *concatCursor[T]) IsClosed() bool { return c.closed }

// mapResultCursor applies a transformation function to each cursor result.
// Unlike Map (which operates on iter.Seq), this operates at the RecordCursor level
// and preserves continuations. Matches Java's MapResultCursor.
type mapResultCursor[T, R any] struct {
	inner RecordCursor[T]
	fn    func(T) R
	// lastNoNext replays the terminal result on re-call (Java MapCursor).
	lastNoNext *RecordCursorResult[R]
}

// MapCursor creates a cursor that transforms each value using the given function.
// Continuations from the inner cursor are passed through transparently.
func MapCursor[T, R any](cursor RecordCursor[T], fn func(T) R) RecordCursor[R] {
	return &mapResultCursor[T, R]{inner: cursor, fn: fn}
}

func (c *mapResultCursor[T, R]) OnNext(ctx context.Context) (RecordCursorResult[R], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	result, err := c.inner.OnNext(ctx)
	if err != nil {
		return RecordCursorResult[R]{}, err
	}
	if !result.HasNext() {
		res := NewResultNoNext[R](result.GetNoNextReason(), result.GetContinuation())
		c.lastNoNext = &res
		return res, nil
	}
	mapped := c.fn(result.GetValue())
	return NewResultWithValue(mapped, result.GetContinuation()), nil
}

func (c *mapResultCursor[T, R]) Close() error { return c.inner.Close() }

func (c *mapResultCursor[T, R]) IsClosed() bool { return c.inner.IsClosed() }

// mapErrCursor wraps a cursor and transforms each value with a fallible function.
type mapErrCursor[T, R any] struct {
	inner RecordCursor[T]
	fn    func(T) (R, error)
	// lastNoNext replays the terminal result on re-call (Java MapCursor).
	lastNoNext *RecordCursorResult[R]
}

// MapErrCursor creates a cursor that transforms each value using a function that
// can return an error. If the transform function returns an error, iteration stops
// with that error. Continuations from the inner cursor are passed through.
// Matches Java's MapResultCursor with checked exceptions.
func MapErrCursor[T, R any](cursor RecordCursor[T], fn func(T) (R, error)) RecordCursor[R] {
	return &mapErrCursor[T, R]{inner: cursor, fn: fn}
}

func (c *mapErrCursor[T, R]) OnNext(ctx context.Context) (RecordCursorResult[R], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	result, err := c.inner.OnNext(ctx)
	if err != nil {
		return RecordCursorResult[R]{}, err
	}
	if !result.HasNext() {
		res := NewResultNoNext[R](result.GetNoNextReason(), result.GetContinuation())
		c.lastNoNext = &res
		return res, nil
	}
	mapped, mapErr := c.fn(result.GetValue())
	if mapErr != nil {
		return RecordCursorResult[R]{}, mapErr
	}
	return NewResultWithValue(mapped, result.GetContinuation()), nil
}

func (c *mapErrCursor[T, R]) Close() error { return c.inner.Close() }

func (c *mapErrCursor[T, R]) IsClosed() bool { return c.inner.IsClosed() }
