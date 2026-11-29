// Portions derived from FoundationDB Record Layer (RecordCursor.java,
// FlatMapPipelinedCursor.java, AutoContinuingCursor.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/pkg/fdbgo/fdb"
)

// flatMapCursor takes an outer cursor and, for each outer value, creates
// an inner cursor via a function, flattening all inner results into a single stream.
// Matches Java's FlatMapPipelinedCursor. The pipelineSize parameter is accepted for
// API compatibility but Go's synchronous FDB bindings process one outer value at a time.
//
// The continuation format uses FlatMapContinuation proto for wire compatibility with Java:
//   - outer_continuation: position in the outer cursor
//   - inner_continuation: position in the current inner cursor (if stopped mid-inner)
//   - check_value: optional outer identity check for safe resumption
type flatMapCursor[T, V any] struct {
	innerFactory   func(T, []byte) RecordCursor[V]
	checkValueFunc func(T) []byte
	outer          RecordCursor[T]
	inner          RecordCursor[V]
	outerValue     *T                       // current outer value
	priorOuterCont RecordCursorContinuation // outer continuation BEFORE current outer value
	outerCont      RecordCursorContinuation // outer continuation AFTER current outer value
	pendingInner   []byte                   // inner continuation for resume (nil = none pending)
	pendingCheck   []byte                   // check value for resume validation
	hasPending     bool                     // true if we're resuming with inner continuation
	outerExhausted bool
	closed         bool
}

// FlatMapPipelined creates a cursor that flat-maps an outer cursor through an inner cursor factory.
// Matches Java's RecordCursor.flatMapPipelined().
//
// Parameters:
//   - outerFactory: creates the outer cursor from a continuation
//   - innerFactory: given an outer value and optional inner continuation, creates an inner cursor
//   - continuation: serialized FlatMapContinuation for resumption (nil to start fresh)
//   - pipelineSize: accepted for API compat (Go processes sequentially)
func FlatMapPipelined[T, V any](
	outerFactory CursorFactory[T],
	innerFactory func(T, []byte) RecordCursor[V],
	continuation []byte,
	pipelineSize int,
) RecordCursor[V] {
	return FlatMapPipelinedWithCheck(outerFactory, innerFactory, nil, continuation, pipelineSize)
}

// FlatMapPipelinedWithCheck is like FlatMapPipelined but with an optional check value function.
// The check value validates that the outer record hasn't changed between transactions when
// resuming from a continuation mid-inner-cursor.
func FlatMapPipelinedWithCheck[T, V any](
	outerFactory CursorFactory[T],
	innerFactory func(T, []byte) RecordCursor[V],
	checkValueFunc func(T) []byte,
	continuation []byte,
	pipelineSize int,
) RecordCursor[V] {
	c := &flatMapCursor[T, V]{
		innerFactory:   innerFactory,
		checkValueFunc: checkValueFunc,
	}

	if len(continuation) > 0 {
		var cont cursorpb.FlatMapContinuation
		if err := UnmarshalVTAsJava(&cont, continuation); err != nil {
			// Java: RecordCursor.flatMapPipelined:
			//   throw new RecordCoreException("error parsing continuation", ex)
			//       .addLogInfo("raw_bytes", ...).
			// A corrupt continuation must fail, not silently restart from scratch:
			// restarting re-emits rows the caller already consumed.
			return &errorCursor[V]{err: &ContinuationParseError{RawBytes: continuation, Cause: err}}
		}
		c.outer = outerFactory(cont.GetOuterContinuation())
		if cont.InnerContinuation != nil {
			c.hasPending = true
			c.pendingInner = cont.InnerContinuation
			c.pendingCheck = cont.CheckValue
			// Initialize outerCont so that priorOuterCont is set correctly
			// when the first outer value is read. Without this, priorOuterCont
			// would be nil and the next continuation would restart outer from
			// the beginning instead of from the saved position.
			if cont.OuterContinuation != nil {
				c.outerCont = &BytesContinuation{bytes: cont.OuterContinuation}
			}
		}
	} else {
		c.outer = outerFactory(nil)
	}

	return c
}

func (c *flatMapCursor[T, V]) OnNext(ctx context.Context) (RecordCursorResult[V], error) {
	if c.closed {
		return NewResultNoNext[V](SourceExhausted, &EndContinuation{}), nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[V]{}, err
		}
		// If we have an active inner cursor, try to get from it
		if c.inner != nil {
			result, err := c.inner.OnNext(ctx)
			if err != nil {
				return RecordCursorResult[V]{}, err
			}

			if result.HasNext() {
				wrapped := c.wrapContinuation(result.GetContinuation())
				return NewResultWithValue(result.GetValue(), wrapped), nil
			}

			// Inner cursor stopped
			if result.GetNoNextReason().IsSourceExhausted() {
				_ = c.inner.Close()
				c.inner = nil
				continue
			}

			// Inner stopped for non-exhaustion reason (limit, time, etc.)
			wrapped := c.wrapContinuation(result.GetContinuation())
			return NewResultNoNext[V](result.GetNoNextReason(), wrapped), nil
		}

		// No inner cursor — advance outer
		if c.outerExhausted {
			return NewResultNoNext[V](SourceExhausted, &EndContinuation{}), nil
		}

		outerResult, err := c.outer.OnNext(ctx)
		if err != nil {
			return RecordCursorResult[V]{}, err
		}

		if !outerResult.HasNext() {
			c.outerExhausted = true
			if outerResult.GetNoNextReason().IsSourceExhausted() {
				return NewResultNoNext[V](SourceExhausted, &EndContinuation{}), nil
			}
			// Outer stopped for non-exhaustion reason
			wrapped, wrapErr := c.wrapOuterStopContinuation(outerResult.GetContinuation())
			if wrapErr != nil {
				return RecordCursorResult[V]{}, wrapErr
			}
			return NewResultNoNext[V](outerResult.GetNoNextReason(), wrapped), nil
		}

		// Got an outer value — track continuation state
		c.priorOuterCont = c.outerCont // continuation before this outer value
		c.outerCont = outerResult.GetContinuation()
		v := outerResult.GetValue()
		c.outerValue = &v

		// Check if we're resuming with a pending inner continuation. The
		// pending inner is consumed ONLY when the saved outer reappears
		// (check values match) or when either side has no check value —
		// on a mismatch it stays ARMED for a later outer row, exactly
		// Java's initialInnerContinuation handling
		// (FlatMapPipelinedCursor.java:211-220). Consuming it on the
		// FIRST mismatch replays the saved outer's inner from row 0 when
		// that outer reappears later — duplicate rows.
		var innerCont []byte
		if c.hasPending {
			var currentCheck []byte
			if c.checkValueFunc != nil {
				currentCheck = c.checkValueFunc(v)
			}
			if c.pendingCheck == nil || currentCheck == nil || bytes.Equal(currentCheck, c.pendingCheck) {
				innerCont = c.pendingInner
				c.hasPending = false
				c.pendingInner = nil
				c.pendingCheck = nil
			}
		}

		c.inner = c.innerFactory(v, innerCont)
	}
}

func (c *flatMapCursor[T, V]) wrapContinuation(innerCont RecordCursorContinuation) RecordCursorContinuation {
	return &flatMapContinuationWrapper[T]{
		priorOuterCont: c.priorOuterCont,
		outerCont:      c.outerCont,
		outerValue:     c.outerValue,
		innerCont:      innerCont,
		checkValueFunc: c.checkValueFunc,
	}
}

func (c *flatMapCursor[T, V]) wrapOuterStopContinuation(outerCont RecordCursorContinuation) (RecordCursorContinuation, error) {
	outerBytes, err := outerCont.ToBytes()
	if err != nil {
		return nil, fmt.Errorf("flatmap outer stop continuation: %w", err)
	}
	fm := &cursorpb.FlatMapContinuation{
		OuterContinuation: outerBytes,
	}
	// Preserve pending inner continuation across outer-only resumes.
	// When outer stops before producing a value (e.g., outer limit hit
	// while filter rejects all items), the inner continuation from the
	// original resume must be carried forward.
	if c.hasPending {
		fm.InnerContinuation = c.pendingInner
		fm.CheckValue = c.pendingCheck
	}
	data, err := fm.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("flatmap outer stop continuation marshal: %w", err)
	}
	return &BytesContinuation{bytes: data}, nil
}

type flatMapContinuationWrapper[T any] struct {
	priorOuterCont RecordCursorContinuation
	outerCont      RecordCursorContinuation
	outerValue     *T
	innerCont      RecordCursorContinuation
	checkValueFunc func(T) []byte
}

func (w *flatMapContinuationWrapper[T]) ToBytes() ([]byte, error) {
	fm := &cursorpb.FlatMapContinuation{}

	if w.innerCont == nil || w.innerCont.IsEnd() {
		// Inner cursor exhausted — resume from outer's current position (after this value)
		if w.outerCont != nil {
			outerBytes, err := w.outerCont.ToBytes()
			if err != nil {
				return nil, fmt.Errorf("flatmap continuation outer: %w", err)
			}
			fm.OuterContinuation = outerBytes
		}
	} else {
		// Inner cursor NOT exhausted — resume from prior outer position + inner position
		if w.priorOuterCont != nil {
			priorBytes, err := w.priorOuterCont.ToBytes()
			if err != nil {
				return nil, fmt.Errorf("flatmap continuation prior outer: %w", err)
			}
			fm.OuterContinuation = priorBytes
		}
		innerBytes, err := w.innerCont.ToBytes()
		if err != nil {
			return nil, fmt.Errorf("flatmap continuation inner: %w", err)
		}
		fm.InnerContinuation = innerBytes
		if w.checkValueFunc != nil && w.outerValue != nil {
			fm.CheckValue = w.checkValueFunc(*w.outerValue)
		}
	}

	return fm.MarshalVT()
}

func (w *flatMapContinuationWrapper[T]) IsEnd() bool {
	return false
}

func (c *flatMapCursor[T, V]) Close() error {
	c.closed = true
	var firstErr error
	if c.inner != nil {
		firstErr = c.inner.Close()
	}
	if c.outer != nil {
		if err := c.outer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *flatMapCursor[T, V]) IsClosed() bool { return c.closed }

// autoContinuingCursor wraps a cursor generator and automatically creates new
// transactions when the inner cursor stops due to limits (time, scan, byte, row).
// This enables seamless scanning of large datasets across FDB's 5-second transaction
// boundary. Matches Java's AutoContinuingCursor.
//
// Unlike other cursors, AutoContinuingCursor manages its own transaction lifecycle —
// it is NOT used within a transaction, but spans across multiple transactions.
type autoContinuingCursor[T any] struct {
	runner     *FDBDatabaseRunner
	generator  func(*FDBRecordContext, []byte) RecordCursor[T]
	maxRetries int

	currentCtx    *FDBRecordContext
	currentCursor RecordCursor[T]
	lastResult    *RecordCursorResult[T]
	closed        bool
	// lastNoNext replays the terminal result on a contract-violating re-call.
	// Java's AutoContinuingCursor has no explicit guard of its own — it gets
	// replay for free because every Java inner cursor caches ITS no-next
	// result; Go latches here because the generator-produced cursor carries no
	// such guarantee.
	lastNoNext *RecordCursorResult[T]
}

// NewAutoContinuingCursor creates a cursor that automatically creates new transactions
// when the inner cursor stops before exhaustion (e.g., time limit, scan limit).
// Matches Java's AutoContinuingCursor.
//
// Parameters:
//   - runner: provides transaction creation and context configuration
//   - generator: creates a cursor within a transaction context from a continuation
//   - maxRetries: maximum retries on transient FDB errors (0 = no retries)
func NewAutoContinuingCursor[T any](
	runner *FDBDatabaseRunner,
	generator func(*FDBRecordContext, []byte) RecordCursor[T],
	maxRetries int,
) RecordCursor[T] {
	return &autoContinuingCursor[T]{
		runner:     runner,
		generator:  generator,
		maxRetries: maxRetries,
	}
}

func (c *autoContinuingCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.closed {
		return NewResultNoNext[T](SourceExhausted, &EndContinuation{}), nil
	}
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[T]{}, err
		}
		result, err := c.onNextWithRetry(ctx, 0)
		if err != nil {
			return RecordCursorResult[T]{}, err
		}

		if result.HasStoppedBeforeEnd() {
			// Inner cursor stopped due to a limit — create new transaction and continue
			contBytes, contErr := result.GetContinuation().ToBytes()
			if contErr != nil {
				return RecordCursorResult[T]{}, fmt.Errorf("auto-continuing cursor continuation: %w", contErr)
			}
			// Guard against infinite loop: if continuation is nil/end, the cursor
			// has nothing to resume from. Treat as source exhausted.
			if contBytes == nil || result.GetContinuation().IsEnd() {
				res := NewResultNoNext[T](SourceExhausted, &EndContinuation{})
				c.lastNoNext = &res
				return res, nil
			}
			if err := c.openContextAndGenerateCursor(ctx, contBytes); err != nil {
				return RecordCursorResult[T]{}, err
			}
			continue
		}

		// Either has a value or source is exhausted
		if result.HasNext() {
			c.lastResult = &result
		} else {
			c.lastNoNext = &result
		}
		return result, nil
	}
}

func (c *autoContinuingCursor[T]) onNextWithRetry(ctx context.Context, attempt int) (RecordCursorResult[T], error) {
	if c.currentCursor == nil {
		cont, contErr := c.lastContinuation()
		if contErr != nil {
			return RecordCursorResult[T]{}, contErr
		}
		if err := c.openContextAndGenerateCursor(ctx, cont); err != nil {
			return RecordCursorResult[T]{}, err
		}
	}

	result, err := c.currentCursor.OnNext(ctx)
	if err != nil {
		if !c.isRetryableForContinuation(err) || attempt >= c.maxRetries {
			return RecordCursorResult[T]{}, err
		}
		// Retryable error — create new cursor from last successful position
		cont, contErr := c.lastContinuation()
		if contErr != nil {
			return RecordCursorResult[T]{}, contErr
		}
		if openErr := c.openContextAndGenerateCursor(ctx, cont); openErr != nil {
			return RecordCursorResult[T]{}, openErr
		}
		return c.onNextWithRetry(ctx, attempt+1)
	}

	return result, nil
}

// isRetryableForContinuation is AutoContinuingCursor's rule, Java's
// FDBExceptions.isRetriable (the first FDB error in the chain, or a
// RecordCoreRetriableTransactionException; isRetriableFirstCause), extended
// with transaction_timed_out (1031), which the target excludes. Normally 1031
// is not retryable — retrying the same transaction won't help. But
// AutoContinuingCursor creates a NEW transaction with a saved continuation, so
// it's safe to retry from the last successful position. This handles the case
// where a scan hits FDB's 5-second transaction timeout before the
// application-level time limit fires (DIVERGENCES.md).
func (c *autoContinuingCursor[T]) isRetryableForContinuation(err error) bool {
	if isRetriableFirstCause(err) {
		return true
	}
	var fdbErr fdb.Error
	if errors.As(err, &fdbErr) && fdbErr.Code == 1031 { // transaction_timed_out
		return true
	}
	return false
}

func (c *autoContinuingCursor[T]) lastContinuation() ([]byte, error) {
	if c.lastResult == nil {
		return nil, nil
	}
	return c.lastResult.GetContinuation().ToBytes()
}

func (c *autoContinuingCursor[T]) openContextAndGenerateCursor(ctx context.Context, continuation []byte) error {
	// Close previous cursor and context
	if c.currentCursor != nil {
		_ = c.currentCursor.Close()
		c.currentCursor = nil
	}
	if c.currentCtx != nil {
		c.currentCtx.Transaction().Cancel()
		c.currentCtx = nil
	}

	recordCtx, err := c.runner.OpenContext(ctx)
	if err != nil {
		return err
	}

	c.currentCtx = recordCtx
	c.currentCursor = c.generator(recordCtx, continuation)
	return nil
}

func (c *autoContinuingCursor[T]) Close() error {
	c.closed = true
	var firstErr error
	if c.currentCursor != nil {
		firstErr = c.currentCursor.Close()
		c.currentCursor = nil
	}
	if c.currentCtx != nil {
		c.currentCtx.Transaction().Cancel()
		c.currentCtx = nil
	}
	return firstErr
}

func (c *autoContinuingCursor[T]) IsClosed() bool { return c.closed }
