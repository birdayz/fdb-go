// Portions derived from FoundationDB Record Layer (
// MultidimensionalIndexMaintainer.java, CursorLimitManager.java,
// IndexOptions.java, KeyValueCursorBase.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"context"
	"fmt"
	"math/big"

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/rtree"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// rtreeScanCursor wraps an RTreeIterator into a RecordCursor with support
// for row limits, proto-wrapped continuation tokens, and exact point filtering.
// Items are fetched lazily — only the leaf nodes needed to satisfy the row limit are read.
//
// The R-tree iterator applies MBR overlap pruning at the subtree level (approximate,
// false positives allowed). This cursor applies exact point-in-range filtering on each
// item, matching Java's containsPosition() post-filter.
type rtreeScanCursor struct {
	iter      *rtree.RTreeIterator
	index     *Index
	prefix    tuple.Tuple
	limit     int // 0 = unlimited
	delivered int
	lastHV    *big.Int
	lastKey   tuple.Tuple
	// Exact point filter: checks each item's coordinates against the scan range.
	// nil means no filtering (return all items).
	pointFilter func(rtree.Point) bool
	// outerContinuation carries prefix skip-scan state for FlatMapContinuation.
	// nil for single-prefix (non-skip-scan) scans.
	outerContinuation []byte
	closed            bool

	// RFC-106a scan governance. props carries the scan/byte/time limits +
	// FailOnScanLimitReached; scanned counts EVERY item read from the R-tree
	// (including point-filtered ones — reading them is the scan cost).
	// scanState is the (possibly shared) scanned-records/scanned-bytes/time
	// counter set the limits above are checked against — see
	// ScanLimiterState's doc comment. Never nil.
	props     ExecuteProperties
	scanned   int
	scanState *ScanLimiterState

	// freePassUsed, when non-nil, is a leg-wide free-initial-pass gate shared
	// (by pointer) with every other prefix's rtreeScanCursor within the SAME
	// prefixSkipScanCursor — the Go analog of Java sharing ONE CursorLimitManager
	// (and so one usedInitialPass) across every R-tree scan a single
	// MultidimensionalIndexMaintainer.scan() call opens
	// (MultidimensionalIndexMaintainer.java:125,155,162), rather than minting a
	// fresh CursorLimitManager per prefix. nil for a standalone (non-skip-scan)
	// scan, which owns its own free pass via c.scanned alone, exactly like every
	// other leaf cursor in this package. See hadFreePass.
	freePassUsed *bool
}

// hadFreePass reports whether the one free record-scan Java's CursorLimitManager
// grants before honoring an already-exceeded limit (CursorLimitManager.java:134-138)
// has already been spent — by THIS cursor, or by an earlier prefix in the same leg
// when freePassUsed is shared. A fresh per-prefix rtreeScanCursor must NOT get its
// own fresh grant on top of one a sibling prefix already used; Java's single
// CursorLimitManager instance (shared across every prefix's R-tree scan within one
// scan() call) makes that structurally impossible, so Go must too.
func (c *rtreeScanCursor) hadFreePass() bool {
	if c.scanned > 0 {
		return true
	}
	return c.freePassUsed != nil && *c.freePassUsed
}

// limitContinuation returns the continuation to report on a scan/byte/time
// halt. Once this cursor has returned at least one item, it delegates to
// buildContinuation for a genuinely resumable position (unchanged behavior).
//
// Sharing rtreeFreePassUsed across a leg's prefixes (hadFreePass) makes a NEW
// case reachable: a freshly-opened per-prefix cursor whose very first check
// halts before it has read anything at all (c.lastHV still nil) — either a
// sibling prefix already spent the leg's free pass, or (standalone scans,
// records limit only) FailOnScanLimitReached denies the free pass outright
// (CursorLimitManager.java:135-136 throws immediately in this situation,
// never returning a graceful result at all). Both of that call's ONLY two
// possible callers discard the continuation unconditionally in this exact
// state: noNextOrFail's fail-mode branch returns a bare ScanLimitReachedError
// (no continuation field to put it in), and prefixSkipScanCursor's
// IsOutOfBand handling never reads the inner cursor's continuation either way
// — this aggregate stop is deliberately terminal. So nil is correct here, not
// a workaround: there is no resumable position to report because nothing was
// ever read, and nothing downstream looks at it in that state.
func (c *rtreeScanCursor) limitContinuation() (RecordCursorContinuation, error) {
	if c.lastHV == nil {
		// A literal nil interface value, NOT &BytesContinuation{bytes: nil} —
		// BytesContinuation treats a nil byte slice as IsEnd()==true (its own
		// end-of-cursor marker), which NewResultNoNext would reject for any
		// reason other than SourceExhausted. nil itself carries no such
		// meaning to NewResultNoNext/noNextOrFail.
		return nil, nil
	}
	cont, err := c.buildContinuation()
	if err != nil {
		return nil, err
	}
	return &BytesContinuation{bytes: cont}, nil
}

func (c *rtreeScanCursor) OnNext(ctx context.Context) (RecordCursorResult[*IndexEntry], error) {
	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, err
		}
		// Row limit check FIRST — clean ReturnLimitReached stop, and avoids
		// wasting an FDB read when the limit is already reached (ordering matches
		// index_scan so a satisfied row cap isn't turned into 54F01 by an equal
		// scan-record cap — RFC-106a).
		if c.limit > 0 && c.delivered >= c.limit {
			cont, cerr := c.buildContinuation()
			if cerr != nil {
				return RecordCursorResult[*IndexEntry]{}, cerr
			}
			return NewResultNoNext[*IndexEntry](ReturnLimitReached, &BytesContinuation{bytes: cont}), nil
		}

		// Scan governance (RFC-106a): bound the spatial scan by scanned records /
		// time / bytes, counting EVERY item read below (incl. point-filtered ones —
		// reading them is the scan cost). noNextOrFail → 54F01 in fail mode. The
		// scanned-records free pass (hadFreePass) is bypassed under
		// FailOnScanLimitReached, matching Java's CursorLimitManager.java:135-136;
		// the time and byte free passes stay unconditional (:137-138).
		if c.props.ScannedRecordsLimit > 0 &&
			(c.hadFreePass() || c.props.FailOnScanLimitReached) &&
			c.scanState.RecordsScanned() >= c.props.ScannedRecordsLimit {
			cont, cerr := c.limitContinuation()
			if cerr != nil {
				return RecordCursorResult[*IndexEntry]{}, cerr
			}
			return noNextOrFail[*IndexEntry](c.props, ScanLimitReached, cont)
		}
		if c.props.TimeLimit > 0 && c.hadFreePass() && c.scanState.Elapsed() >= c.props.TimeLimit {
			cont, cerr := c.limitContinuation()
			if cerr != nil {
				return RecordCursorResult[*IndexEntry]{}, cerr
			}
			return noNextOrFail[*IndexEntry](c.props, TimeLimitReached, cont)
		}
		if c.props.ScannedBytesLimit > 0 && c.hadFreePass() && c.scanState.BytesScanned() >= c.props.ScannedBytesLimit {
			cont, cerr := c.limitContinuation()
			if cerr != nil {
				return RecordCursorResult[*IndexEntry]{}, cerr
			}
			return noNextOrFail[*IndexEntry](c.props, ByteLimitReached, cont)
		}

		// Get next item from iterator.
		item, ok, err := c.iter.Next()
		if err != nil {
			return RecordCursorResult[*IndexEntry]{}, convertJavaNumError(err)
		}
		if !ok {
			return NewResultNoNext[*IndexEntry](SourceExhausted, &EndContinuation{}), nil
		}

		// Track position for continuation (even if filtered out, so resume
		// skips past this item).
		c.lastHV = item.HilbertValue
		c.lastKey = item.ItemKey()
		c.scanned++
		if c.freePassUsed != nil {
			*c.freePassUsed = true
		}
		c.scanState.AddRecordScanned()
		c.scanState.AddBytesScanned(int64(len(c.lastKey.Pack()))) // approx scanned bytes (RFC-106a)

		// Exact point filter: skip items whose coordinates don't match the
		// scan range. This matches Java's containsPosition() post-filter.
		if c.pointFilter != nil && !c.pointFilter(item.Point) {
			continue
		}

		c.delivered++

		// Reconstruct the full index key: prefix + dims + suffix.
		key := make(tuple.Tuple, 0, len(c.prefix)+len(item.Point.Coordinates)+len(item.KeySuffix))
		if len(c.prefix) > 0 {
			key = append(key, c.prefix...)
		}
		key = append(key, item.Point.Coordinates...)
		key = append(key, item.KeySuffix...)

		entry := &IndexEntry{
			Index: c.index,
			Key:   key,
			Value: item.Value,
		}
		cont, cerr := c.buildContinuation()
		if cerr != nil {
			return RecordCursorResult[*IndexEntry]{}, cerr
		}
		return NewResultWithValue(entry, &BytesContinuation{bytes: cont}), nil
	}
}

// buildContinuation serializes the current position into a FlatMapContinuation proto
// wrapping a MultidimensionalIndexScanContinuation, matching Java's flatMapPipelined cursor.
//
// Returns an error rather than nil bytes on either failure path (no item has
// EVER been read yet, or MarshalVT fails). nil bytes would be indistinguishable
// from "no continuation" once wrapped by prefixSkipScanCursor's outer
// FlatMapContinuation — exactly the empty-placeholder shape Bug 1 was: a
// continuation that cannot resume must never be handed back as if it can.
// Unreachable today: the row-limit check calls this directly only after
// c.delivered has reached a positive limit (so c.lastHV is already set), and
// the scan/byte/time governance checks go through limitContinuation, which
// guards the c.lastHV == nil case itself rather than ever calling in here
// with it. Still erroring loudly (not silently degrading) keeps that true.
func (c *rtreeScanCursor) buildContinuation() ([]byte, error) {
	if c.lastHV == nil {
		return nil, fmt.Errorf("MULTIDIMENSIONAL index %q: buildContinuation called before any item was read", c.index.Name)
	}
	hvBytes := c.lastHV.Bytes()
	if len(hvBytes) == 0 {
		// big.Int(0).Bytes() returns empty; protobuf treats empty bytes as nil.
		// Use [0x00] so the round-trip preserves the zero value.
		hvBytes = []byte{0}
	} else if hvBytes[0]&0x80 != 0 {
		// Prepend 0x00 to indicate positive (Java's BigInteger.toByteArray() two's-complement format).
		hvBytes = append([]byte{0x00}, hvBytes...)
	}
	inner := &cursorpb.MultidimensionalIndexScanContinuation{
		LastHilbertValue: hvBytes,
		LastKey:          c.lastKey.Pack(),
	}
	innerBytes, err := inner.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("MULTIDIMENSIONAL index %q: marshal inner continuation: %w", c.index.Name, err)
	}

	// Wrap in FlatMapContinuation (matching Java's flatMapPipelined cursor).
	outer := &cursorpb.FlatMapContinuation{
		InnerContinuation: innerBytes,
	}
	if c.outerContinuation != nil {
		outer.OuterContinuation = c.outerContinuation
	}
	data, err := outer.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("MULTIDIMENSIONAL index %q: marshal outer continuation: %w", c.index.Name, err)
	}
	return data, nil
}

func (c *rtreeScanCursor) Close() error {
	c.closed = true
	return nil
}

func (c *rtreeScanCursor) IsClosed() bool { return c.closed }
