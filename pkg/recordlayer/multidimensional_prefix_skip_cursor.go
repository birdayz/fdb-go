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

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/tuplefast"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// prefixSkipScanCursor enumerates all distinct prefixes in the index subspace
// and scans each prefix's R-tree in sequence. Used when PrefixSize > 0 but the
// scanRange does not specify a prefix.
//
// Ported from Java's MultidimensionalIndexMaintainer.scan()
// (MultidimensionalIndexMaintainer.java:130-179), which always drives this
// shape through RecordCursor.flatMapPipelined: the outer cursor is a
// ChainedCursor of distinct prefix Tuples (prefixSkipScan/nextPrefixTuple,
// :189-246 — Go's findNextPrefix below) and the inner is one R-tree scan per
// prefix. FlatMapPipelinedCursor's own continuation
// (FlatMapPipelinedCursor.java:372-434) pairs the position AT the current
// prefix with the inner R-tree position:
//   - inner not exhausted (mid-prefix stop): outer = the prefix BEFORE the one
//     being resumed, inner = the R-tree position. Resuming re-derives the SAME
//     prefix (nextPrefixTuple is a deterministic "first distinct prefix after
//     this Tuple" query, ChainedCursor.java:224-234) and continues its R-tree
//     scan from the saved position.
//   - inner exhausted (moving to the next prefix): outer = the prefix just
//     fully consumed, no inner. Resuming finds the NEXT prefix after it.
//
// Row limiting is NOT done here — matching Java's innerScanProperties =
// scanProperties.with(ExecuteProperties::clearSkipAndLimit) (:124) and the
// .skipThenLimit() applied to the whole flattened cursor exactly once (:179).
// Scan() wraps this cursor in LimitRowsCursor instead: whichever row
// LimitRowsCursor stops after, its ReturnLimitReached continuation is simply
// THIS cursor's own (already prefix-aware) continuation for that row — the
// row-limit boundary needs no separate encoding, which is what the previous
// empty-placeholder continuation got wrong (it could never resume, so
// cross-prefix pagination silently replayed prefix #1 forever).
//
// Scan/byte/time governance (RFC-106a) charges the SAME scanState this leg was
// constructed with (resolveScanLimiterState in Scan(), stored on the field
// below) — the caller's shared *ScanLimiterState for an IN-join/IN-union leg,
// or a private fallback the leg owns alone. Every prefix's findNextPrefix
// enumeration read and every prefix's rtreeScanCursor item read charges that
// SAME instance directly (no separate local total to fold back in), so a
// many-legged IN-join/IN-union over a MULTIDIMENSIONAL index now aggregates
// its scan/byte/time budget across every leg exactly like every other leaf
// cursor in this package (key_value_cursor.go, index_scan.go,
// count_index_maintainer.go, bitmap_value_index_maintainer.go,
// text_cursor.go) — matching Java's ExecuteState being shared by reference
// through every cursor in the tree (ExecuteState.java:44-58).
//
// The free-initial-pass gate (rtreeFreePassUsed) is scoped to this ONE leg,
// not to each prefix within it: Java instantiates exactly ONE CursorLimitManager
// per top-level MultidimensionalIndexMaintainer.scan() call
// (MultidimensionalIndexMaintainer.java:125) and reuses it — by reference, via
// the OnRead listener and ItemSlotCursor constructors closed over inside the
// flatMapPipelined lambda (:155,162) — for every prefix's R-tree scan. Its
// usedInitialPass field is therefore granted ONCE for the whole leg, not once
// per prefix; a fresh per-prefix rtreeScanCursor sharing rtreeFreePassUsed
// (via scanBoundPrefix's freePassUsed parameter) reproduces that exactly. The
// prefix-ENUMERATION reads (findNextPrefix) are a separate matter: Java's
// nextPrefixTuple builds a brand-new KeyValueCursor — and so a brand-new,
// independent CursorLimitManager — on every call
// (KeyValueCursorBase.java:359, MultidimensionalIndexMaintainer.java:213-246),
// so each enumeration read is checked against ITS OWN fresh usedInitialPass,
// never against rtreeFreePassUsed. That does not mean the enumeration read is
// always ungated, though: CursorLimitManager.tryRecordScan()'s halt condition
// is "!recordScanLimiter.tryRecordScan() && (usedInitialPass ||
// failOnScanLimitReached)" (CursorLimitManager.java:134-136) — a fresh
// usedInitialPass=false grants a free pass in the DEFAULT (paginating) mode
// (the "usedInitialPass ||" side never becomes true), but the
// "|| failOnScanLimitReached" side means FailOnScanLimitReached denies that
// free pass regardless of usedInitialPass. So in fail mode, findNextPrefix
// below is gated on the shared record-scan budget exactly like every other
// leaf cursor's first read; in paginating mode it is intentionally left
// ungated, matching Java's always-fresh free pass for this read. Bytes/time
// limits stay unconditionally free-passed for this read in BOTH modes —
// their halt conditions are gated on usedInitialPass alone, with no
// failOnScanLimitReached override, so a fresh manager never halts on them.
type prefixSkipScanCursor struct {
	m              *multidimensionalIndexMaintainer
	dimExpr        *DimensionsKeyExpression
	scanRange      TupleRange
	scanProperties ScanProperties

	// Parsed from the incoming continuation once, at construction (Scan()):
	// the outer_continuation / inner_continuation fields of the
	// FlatMapContinuation the previous page's last row returned.
	resumePrefixBytes []byte // Tuple-packed prefix to resume from/after; nil = start
	resumeInnerBytes  []byte // raw MultidimensionalIndexScanContinuation for the
	// first (resumed) prefix; nil = start that prefix fresh. Consumed once.

	// Current per-prefix cursor being drained.
	currentCursor RecordCursor[*IndexEntry]
	// FDB key position for finding the next prefix.
	nextPrefixStart fdb.Key

	// Cross-prefix continuation state — Java's priorOuterContinuation /
	// outerContinuation fields (FlatMapPipelinedCursor.java:70,207,222), kept as
	// Tuple-packed prefix bytes (ChainedCursor's own continuation encoding,
	// ChainedCursor.java:78,224-234).
	priorPrefixBytes   []byte // Tuple-packed bytes of the prefix BEFORE currentPrefix; nil = start
	currentPrefixBytes []byte // Tuple-packed bytes of currentPrefix

	// scanState is the (possibly shared) scanned-records/scanned-bytes/time
	// counter set for this whole leg — see the struct doc comment above and
	// ScanLimiterState's own doc comment. Resolved once in Scan() and handed
	// unchanged to every per-prefix rtreeScanCursor (scanBoundPrefix), so
	// there is exactly one running total for the leg, never a local copy to
	// reconcile with it. Never nil.
	scanState *ScanLimiterState
	// rtreeFreePassUsed is the leg-wide free-initial-pass gate shared with
	// every prefix's rtreeScanCursor — see the struct doc comment above.
	rtreeFreePassUsed bool

	initialized bool
	exhausted   bool
	closed      bool
}

func (c *prefixSkipScanCursor) OnNext(ctx context.Context) (RecordCursorResult[*IndexEntry], error) {
	// Checked before the lazy init below (which dereferences c.m): a cancelled
	// context must short-circuit even a zero-valued cursor (RFC-106a; pinned by
	// index_scan_unit_test.go's "honor ctx cancellation" sweep, which
	// constructs a bare &prefixSkipScanCursor{} with m left nil).
	if err := ctx.Err(); err != nil {
		return RecordCursorResult[*IndexEntry]{}, err
	}

	if !c.initialized {
		if err := c.initResumePrefix(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, err
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, err
		}

		// If we have an active per-prefix cursor, delegate to it.
		if c.currentCursor != nil {
			result, err := c.currentCursor.OnNext(ctx)
			if err != nil {
				return RecordCursorResult[*IndexEntry]{}, err
			}
			if result.HasNext() {
				cont, cerr := c.buildValueContinuation(result.GetContinuation())
				if cerr != nil {
					return RecordCursorResult[*IndexEntry]{}, cerr
				}
				return NewResultWithValue(result.GetValue(), cont), nil
			}
			// Per-prefix cursor done — close it. It already charged c.scanState
			// directly (scanBoundPrefix hands it the SAME instance, not a private
			// copy to fold back in), so there is nothing left to reconcile here.
			_ = c.currentCursor.Close()
			c.currentCursor = nil
			reason := result.GetNoNextReason()
			if reason.IsOutOfBand() {
				// The per-prefix cursor's own scan/byte/time check (shared scanState
				// + shared rtreeFreePassUsed) tripped mid-prefix. Terminal — this
				// aggregate stop is deliberately unpaginated, unlike the row limit
				// above (resumable via the prefix-aware continuation).
				return RecordCursorResult[*IndexEntry]{}, &ScanLimitReachedError{Reason: reason}
			}
			// SourceExhausted → genuinely move to the next prefix. The prefix that
			// was just fully consumed becomes the "prior" the next one resumes from.
			c.priorPrefixBytes = c.currentPrefixBytes
		}

		if c.exhausted {
			return NewResultNoNext[*IndexEntry](SourceExhausted, &EndContinuation{}), nil
		}

		// Ask before reading: under FailOnScanLimitReached the shared record-scan
		// budget must be checked BEFORE findNextPrefix issues its GetRange, not
		// charged after the read has already come back. A hard limit that only
		// surfaces once the read has escaped is not a hard limit — see
		// noNextOrFail's own doc comment, and CursorLimitManager.tryRecordScan()
		// (CursorLimitManager.java:134-136), which is called by
		// KeyValueCursorBase.onNext() BEFORE it awaits iterator.onHasNext()
		// (KeyValueCursorBase.java:99-100), not after. Scoped to
		// FailOnScanLimitReached only — see the struct doc comment above for why
		// the default (paginating) mode leaves this read's free pass alone.
		if c.scanProperties.ExecuteProperties.FailOnScanLimitReached &&
			c.scanProperties.ExecuteProperties.ScannedRecordsLimit > 0 &&
			c.scanState.RecordsScanned() >= c.scanProperties.ExecuteProperties.ScannedRecordsLimit {
			return noNextOrFail[*IndexEntry](c.scanProperties.ExecuteProperties, ScanLimitReached, nil)
		}

		done, err := c.openNextPrefixCursor()
		if err != nil {
			return RecordCursorResult[*IndexEntry]{}, err
		}
		if done {
			return NewResultNoNext[*IndexEntry](SourceExhausted, &EndContinuation{}), nil
		}
	}
}

func (c *prefixSkipScanCursor) initResumePrefix() error {
	c.initialized = true
	if c.resumePrefixBytes != nil {
		lastPrefix, err := tuplefast.Unpack(c.resumePrefixBytes)
		if err != nil {
			return fmt.Errorf(
				"MULTIDIMENSIONAL prefix skip-scan: invalid continuation prefix: %w", err)
		}
		prefixSubspace := c.m.indexSubspace.Sub(tupleToElements(lastPrefix)...)
		end, err := fdb.Strinc(prefixSubspace.Bytes())
		if err != nil {
			return fmt.Errorf(
				"MULTIDIMENSIONAL prefix skip-scan: strinc resume prefix subspace: %w", err)
		}
		c.nextPrefixStart = fdb.Key(end)
		c.priorPrefixBytes = c.resumePrefixBytes
	} else {
		c.nextPrefixStart = fdb.Key(c.m.indexSubspace.Bytes())
	}
	return nil
}

func (c *prefixSkipScanCursor) openNextPrefixCursor() (bool, error) {
	// Find the next prefix and create a cursor for it.
	prefix, found, err := c.findNextPrefix()
	if err != nil {
		return false, err
	}
	if !found {
		c.exhausted = true
		return true, nil
	}
	// findNextPrefix already charged c.scanState.AddRecordScanned() for this
	// read (on every return path, hit or miss) — nothing left to charge here.
	c.currentPrefixBytes = prefix.Pack()

	// Build a per-prefix scanRange with this prefix in the Low/High bounds.
	prefixScanRange := c.scanRange
	if prefixScanRange.Low == nil || len(prefixScanRange.Low) < c.dimExpr.PrefixSize {
		prefixScanRange.Low = make(tuple.Tuple, c.dimExpr.PrefixSize)
		copy(prefixScanRange.Low, prefix)
	}
	if prefixScanRange.High == nil || len(prefixScanRange.High) < c.dimExpr.PrefixSize {
		prefixScanRange.High = make(tuple.Tuple, c.dimExpr.PrefixSize)
		copy(prefixScanRange.High, prefix)
	}

	// clearSkipAndLimit (Java :124): the per-prefix cursor is never row
	// limited — LimitRowsCursor (Scan()) is the only layer that stops
	// delivery, exactly like Java's outer .skipThenLimit(). A per-prefix
	// ReturnLimitReached would carry no prefix identity, so it must never
	// happen here.
	perPrefixProps := c.scanProperties
	perPrefixProps.ExecuteProperties = perPrefixProps.ExecuteProperties.WithReturnedRowLimit(0)
	// Hand the per-prefix cursor THIS leg's own scanState (never a private
	// copy) so every prefix's item reads charge the SAME running total —
	// see the struct doc comment above. Because it's the same counter (not
	// a remaining-budget delta), the ORIGINAL ScannedRecordsLimit/
	// ScannedBytesLimit/TimeLimit pass through unchanged below: comparing
	// the shared cumulative count against the original limit is already
	// the correct absolute check, no per-prefix "remaining budget" needed.
	perPrefixProps.ExecuteProperties.ScanState = c.scanState

	// Use the saved inner continuation only for the first (resumed) prefix;
	// every later prefix starts its R-tree scan fresh. Re-wrap it in a
	// FlatMapContinuation so m.Scan()'s bound-prefix parser (which always
	// tries that shape first) decodes it unambiguously, rather than handing
	// it raw MultidimensionalIndexScanContinuation bytes that could
	// coincidentally parse as a (wrong) FlatMapContinuation — both messages
	// share field numbers 1/2 as bytes.
	var innerCont []byte
	if c.resumeInnerBytes != nil {
		wrapped := &cursorpb.FlatMapContinuation{InnerContinuation: c.resumeInnerBytes}
		b, werr := wrapped.MarshalVT()
		if werr != nil {
			return false, fmt.Errorf(
				"MULTIDIMENSIONAL prefix skip-scan: rewrap resume continuation: %w", werr)
		}
		innerCont = b
		c.resumeInnerBytes = nil // only the first (resumed) prefix gets this
	}

	c.currentCursor = c.m.scanBoundPrefix(c.dimExpr, prefixScanRange, innerCont, perPrefixProps, &c.rtreeFreePassUsed)
	return false, nil
}

// buildValueContinuation wraps the current per-prefix cursor's own
// continuation with this cursor's prefix-tracking layer, producing exactly
// the ONE-LEVEL FlatMapContinuation nesting Java's flatMapPipelined produces
// (FlatMapPipelinedCursor.java:409-434): outer = the position needed to
// re-derive (or move past) the current prefix, inner = the raw R-tree
// position within it. m.Scan()'s bound-prefix path always self-wraps its own
// continuation in a FlatMapContinuation too (matching Java's trivial
// single-prefix flatMapPipelined case, MultidimensionalIndexMaintainer.java:135-178)
// — unwrapMultidimensionalInner strips that layer back off so the two never
// nest.
func (c *prefixSkipScanCursor) buildValueContinuation(innerResultCont RecordCursorContinuation) (RecordCursorContinuation, error) {
	rawInner, err := unwrapMultidimensionalInner(innerResultCont)
	if err != nil {
		return nil, fmt.Errorf("MULTIDIMENSIONAL prefix skip-scan: %w", err)
	}
	fmc := &cursorpb.FlatMapContinuation{
		OuterContinuation: c.priorPrefixBytes,
		InnerContinuation: rawInner,
	}
	b, err := fmc.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("MULTIDIMENSIONAL prefix skip-scan: marshal continuation: %w", err)
	}
	return &BytesContinuation{bytes: b}, nil
}

// unwrapMultidimensionalInner extracts the raw MultidimensionalIndexScanContinuation
// bytes from a bound-prefix scan's own continuation. m.Scan()'s single/bound-prefix
// path (case 2, used here for each per-prefix cursor) always wraps its position in
// exactly one FlatMapContinuation layer — the same wrapping Java applies to every
// multidimensional scan, skip-scan or not (MultidimensionalIndexMaintainer.java:135-178).
func unwrapMultidimensionalInner(cont RecordCursorContinuation) ([]byte, error) {
	if cont == nil || cont.IsEnd() {
		return nil, nil
	}
	b, err := cont.ToBytes()
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	var fmc cursorpb.FlatMapContinuation
	if err := UnmarshalVTAsJava(&fmc, b); err != nil {
		return nil, fmt.Errorf("invalid per-prefix continuation: %w", err)
	}
	return fmc.InnerContinuation, nil
}

// findNextPrefix discovers the next distinct prefix by reading one key from the
// index subspace at or after nextPrefixStart. Extracts the first PrefixSize
// tuple elements as the prefix, then advances nextPrefixStart past this prefix's
// entire subspace.
func (c *prefixSkipScanCursor) findNextPrefix() (tuple.Tuple, bool, error) {
	indexEnd, err := fdb.Strinc(c.m.indexSubspace.Bytes())
	if err != nil {
		return nil, false, fmt.Errorf("MULTIDIMENSIONAL prefix skip-scan: strinc index subspace: %w", err)
	}

	rng := fdb.KeyRange{
		Begin: c.nextPrefixStart,
		End:   fdb.Key(indexEnd),
	}
	// Charge the shared record-scan budget for this ATTEMPT immediately before
	// issuing the GetRange — matching CursorLimitManager.tryRecordScan(), which
	// decrements recordScanLimiter BEFORE KeyValueCursorBase.onNext() awaits
	// iterator.onHasNext() (CursorLimitManager.java:134-136,
	// KeyValueCursorBase.java:99-100). The charge reflects the decision to
	// read, not the read's outcome: every return path below this point (error,
	// miss, unparseable key, short prefix, or a genuine next prefix) has
	// already performed the GetRange, so every one of them costs the same one
	// record — matching Java, where a miss decrements recordScanLimiter
	// exactly like a hit. Charging only the success path (as this used to)
	// silently undercounts: an enumeration that terminates by exhaustion still
	// issued a real read, and across a fan-out plan sharing one ScanLimiterState
	// that is one uncharged read per exhausted leg, not a one-off. Only the
	// Strinc call above this point returns without ever reaching this line —
	// pure in-memory key-encoding, no read attempted, so it correctly charges
	// nothing.
	c.scanState.AddRecordScanned()
	kvs, err := c.m.tx.GetRange(rng, fdb.RangeOptions{Limit: 1}).GetSliceWithError()
	if err != nil {
		return nil, false, fmt.Errorf("MULTIDIMENSIONAL prefix skip-scan: range read: %w", err)
	}
	if len(kvs) == 0 {
		return nil, false, nil
	}
	// The enumeration read counts against the shared byte budget too, not just
	// the record budget (RFC-106a) — otherwise many-prefix overhead bypasses
	// ScannedBytesLimit. Bytes are charged only on an actual hit, matching
	// Java's reportScannedBytes call, which KeyValueCursorBase.onNext() only
	// reaches inside its `if (hasNext)` branch (KeyValueCursorBase.java:107) —
	// unlike the record charge above, a miss costs no bytes in Java either.
	c.scanState.AddBytesScanned(int64(len(kvs[0].Key) + len(kvs[0].Value)))

	// Unpack the key relative to the index subspace.
	t, err := tuplefast.SubspaceUnpack(kvs[0].Key, len(c.m.indexSubspace.Bytes()))
	if err != nil {
		// Key is not in our subspace — shouldn't happen, but skip gracefully.
		return nil, false, nil
	}

	if len(t) < c.dimExpr.PrefixSize {
		return nil, false, nil
	}

	// Extract the prefix (first PrefixSize elements).
	prefix := make(tuple.Tuple, c.dimExpr.PrefixSize)
	copy(prefix, t[:c.dimExpr.PrefixSize])

	// Advance nextPrefixStart past this prefix's entire subspace.
	prefixSubspace := c.m.indexSubspace.Sub(tupleToElements(prefix)...)
	prefixEnd, err := fdb.Strinc(prefixSubspace.Bytes())
	if err != nil {
		return nil, false, fmt.Errorf("MULTIDIMENSIONAL prefix skip-scan: strinc prefix subspace: %w", err)
	}
	c.nextPrefixStart = fdb.Key(prefixEnd)

	return prefix, true, nil
}

// tupleToElements converts a tuple.Tuple to []tuple.TupleElement for use with
// subspace.Sub(). This is needed because Sub takes variadic TupleElement, not Tuple.
func tupleToElements(t tuple.Tuple) []tuple.TupleElement {
	elems := make([]tuple.TupleElement, len(t))
	for i, v := range t {
		elems[i] = v
	}
	return elems
}

func (c *prefixSkipScanCursor) Close() error {
	c.closed = true
	if c.currentCursor != nil {
		return c.currentCursor.Close()
	}
	return nil
}

func (c *prefixSkipScanCursor) IsClosed() bool {
	return c.closed
}
