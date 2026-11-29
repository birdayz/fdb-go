// Portions derived from FoundationDB Record Layer (
// SlidingWindowIndexMaintainer.java, Type.java, IndexMaintainer.java,
// KeyExpression.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"bytes"
	"fmt"
	"time"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// handleInsert preserves bookkeeping for entries already tracked by a write or
// builder pass. Only an in-window entry may need its delegate refreshed.
func (m *slidingWindowIndexMaintainer) handleInsert(key slidingWindowEntryKey, delegateInsert func() error) error {
	entriesSub, metaSub := m.partitionSubspaces(key.partition)
	entryKey := key.entriesKey()
	existing, err := m.tx.Get(entriesSub.Pack(entryKey)).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read entry: %w", m.index.Name, err)
	}
	if existing != nil {
		m.timer.Increment(CountSWReinsertAlreadyTracked)
		boundaryBytes, err := m.tx.Get(metaSub.Pack(tuple.Tuple{slidingWindowBoundaryKey})).Get()
		if err != nil {
			return fmt.Errorf("sliding window index %q: read boundary: %w", m.index.Name, err)
		}
		if boundaryBytes == nil {
			return &SlidingWindowCorruptionError{IndexName: m.index.Name, Message: "sliding window boundary is missing but entry exists, possible corruption"}
		}
		boundary, err := tuple.Unpack(boundaryBytes)
		if err != nil {
			return fmt.Errorf("sliding window index %q: unpack boundary: %w", m.index.Name, err)
		}
		if m.extremumType.isInWindow(entryKey, boundary) {
			return m.instrument(EventSWDelegateInsert, delegateInsert)
		}
		return nil
	}

	// A new entry is always tracked: the entry list holds every record
	// in the partition, in window and overflow alike. Only the delegate index
	// is restricted to the window.
	m.tx.Set(entriesSub.Pack(entryKey), key.primaryKey.Pack())

	counterKey := metaSub.Pack(tuple.Tuple{slidingWindowCountKey})
	boundaryMetaKey := metaSub.Pack(tuple.Tuple{slidingWindowBoundaryKey})

	counterBytes, err := m.tx.Get(counterKey).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read count: %w", m.index.Name, err)
	}
	count, err := decodeSlidingWindowLong(counterBytes)
	if err != nil {
		return fmt.Errorf("sliding window index %q: decode count: %w", m.index.Name, err)
	}

	if count < int64(m.windowSize) {
		m.timer.Increment(CountSWItemAddedToWindowFilling)
		if err := m.instrument(EventSWDelegateInsert, delegateInsert); err != nil {
			return err
		}
		boundaryBytes, err := m.tx.Get(boundaryMetaKey).Get()
		if err != nil {
			return fmt.Errorf("sliding window index %q: read boundary: %w", m.index.Name, err)
		}
		m.tx.Set(counterKey, encodeSlidingWindowLong(count+1))
		m.timer.RecordSize(SizeSWWindowCount, count+1)
		if boundaryBytes == nil {
			m.tx.Set(boundaryMetaKey, entryKey.Pack())
			return nil
		}
		boundaryEntryKey, err := tuple.Unpack(boundaryBytes)
		if err != nil {
			return fmt.Errorf("sliding window index %q: unpack boundary: %w", m.index.Name, err)
		}
		if m.extremumType.isWorseOrEqual(entryKey, boundaryEntryKey) {
			m.tx.Set(boundaryMetaKey, entryKey.Pack())
		}
		return nil
	}

	// Window full: the new entry only enters if it beats the current boundary.
	boundaryBytes, err := m.tx.Get(boundaryMetaKey).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read boundary: %w", m.index.Name, err)
	}
	if boundaryBytes == nil {
		return &SlidingWindowCorruptionError{
			IndexName: m.index.Name,
			Message:   "sliding window boundary is missing but count >= windowSize, possible corruption",
		}
	}
	boundaryEntryKey, err := tuple.Unpack(boundaryBytes)
	if err != nil {
		return fmt.Errorf("sliding window index %q: unpack boundary: %w", m.index.Name, err)
	}
	if !m.extremumType.isBetter(entryKey, boundaryEntryKey) {
		m.timer.Increment(CountSWItemAddedToEntriesOnly)
		// Already written to the entry list, on the overflow side. Nothing else.
		return nil
	}
	return m.instrument(EventSWEvictAndReplace, func() error {
		return m.evictBoundaryAndReplace(entryKey, entriesSub, boundaryEntryKey, boundaryMetaKey, delegateInsert)
	})
}

// handleDelete removes tracked window entries and re-elects from overflow.
func (m *slidingWindowIndexMaintainer) handleDelete(key slidingWindowEntryKey, delegateDelete func() error) error {
	entriesSub, metaSub := m.partitionSubspaces(key.partition)
	entryKey := key.entriesKey()
	packedEntryKey := entriesSub.Pack(entryKey)

	entryValue, err := m.tx.Get(packedEntryKey).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read entry: %w", m.index.Name, err)
	}
	if entryValue == nil {
		m.timer.Increment(CountSWDeleteUntracked)
		return nil
	}

	m.tx.Clear(packedEntryKey)

	counterKey := metaSub.Pack(tuple.Tuple{slidingWindowCountKey})
	boundaryMetaKey := metaSub.Pack(tuple.Tuple{slidingWindowBoundaryKey})

	boundaryBytes, err := m.tx.Get(boundaryMetaKey).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read boundary: %w", m.index.Name, err)
	}
	if boundaryBytes == nil {
		return &SlidingWindowCorruptionError{
			IndexName: m.index.Name,
			Message:   "sliding window boundary is missing but entry exists, possible corruption",
		}
	}
	boundaryEntryKey, err := tuple.Unpack(boundaryBytes)
	if err != nil {
		return fmt.Errorf("sliding window index %q: unpack boundary: %w", m.index.Name, err)
	}

	if !m.extremumType.isInWindow(entryKey, boundaryEntryKey) {
		m.timer.Increment(CountSWOverflowEntryDeleted)
		// Overflow entry: it was never in the delegate, and the count and
		// boundary describe the window only, so neither moves.
		return nil
	}

	counterBytes, err := m.tx.Get(counterKey).Get()
	if err != nil {
		return fmt.Errorf("sliding window index %q: read count: %w", m.index.Name, err)
	}
	count, err := decodeSlidingWindowLong(counterBytes)
	if err != nil {
		return fmt.Errorf("sliding window index %q: decode count: %w", m.index.Name, err)
	}
	newCount := count - 1
	if newCount < 0 {
		newCount = 0
	}
	m.tx.Set(counterKey, encodeSlidingWindowLong(newCount))
	m.timer.RecordSize(SizeSWWindowCount, newCount)

	if err := m.instrument(EventSWDelegateDelete, delegateDelete); err != nil {
		return err
	}

	currentBoundaryPacked, err := m.updateBoundaryAfterDelete(
		entriesSub, entryKey, boundaryEntryKey, boundaryMetaKey, packedEntryKey)
	if err != nil {
		return err
	}
	return m.instrument(EventSWReElectFromOverflow, func() error {
		return m.reElectFromOverflow(entriesSub, currentBoundaryPacked, boundaryMetaKey, counterKey, newCount)
	})
}

// evictBoundaryAndReplace removes the boundary record from the delegate, adds
// the new record, and moves the pointer one entry inward.
// Matches Java's evictBoundaryAndReplace (:563-602).
func (m *slidingWindowIndexMaintainer) evictBoundaryAndReplace(
	newEntryKey tuple.Tuple,
	entriesSub subspace.Subspace,
	boundaryEntryKey tuple.Tuple,
	boundaryMetaKey fdb.Key,
	delegateInsert func() error,
) error {
	if len(boundaryEntryKey) < m.windowKeyColumnSize {
		return &SlidingWindowCorruptionError{
			IndexName: m.index.Name,
			Message: fmt.Sprintf("boundary entry key has %d columns, fewer than the %d-column window key",
				len(boundaryEntryKey), m.windowKeyColumnSize),
		}
	}
	boundaryPrimaryKey := tuple.Tuple(boundaryEntryKey[m.windowKeyColumnSize:])
	oldBoundaryPackedKey := entriesSub.Pack(boundaryEntryKey)

	evicted, err := m.store.loadRecordForIndexMaintenance(boundaryPrimaryKey)
	if err != nil {
		return fmt.Errorf("sliding window index %q: load boundary record %v: %w",
			m.index.Name, boundaryPrimaryKey, err)
	}
	if evicted == nil {
		// The entry list still names a record the store no longer holds. Java
		// counts it and carries on rather than failing the write: the entry is
		// about to stop being the boundary anyway, and refusing here would
		// wedge every subsequent insert into the partition.
		m.timer.Increment(CountSWEvictedRecordMissing)
	} else if err := m.delegateDelete(evicted); err != nil {
		return err
	}

	if err := m.instrument(EventSWDelegateInsert, delegateInsert); err != nil {
		return err
	}

	var newBoundaryKV *fdb.KeyValue
	if err := m.instrument(EventSWBoundaryRescanAfterEvict, func() error {
		var scanErr error
		newBoundaryKV, scanErr = m.newBoundaryAfterEviction(entriesSub, oldBoundaryPackedKey)
		return scanErr
	}); err != nil {
		return err
	}

	if newBoundaryKV == nil {
		// No entry inward of the evicted boundary — the new entry is now the
		// only one in the window, so it becomes the boundary.
		m.tx.Set(boundaryMetaKey, newEntryKey.Pack())
		return nil
	}
	newBoundaryKey, err := entriesSub.Unpack(newBoundaryKV.Key)
	if err != nil {
		return fmt.Errorf("sliding window index %q: unpack new boundary: %w", m.index.Name, err)
	}
	m.tx.Set(boundaryMetaKey, newBoundaryKey.Pack())
	return nil
}

// updateBoundaryAfterDelete returns the packed key of the boundary after an
// in-window delete, or nil when no entries remain.
// Matches Java's updateBoundaryAfterDelete (:604-637).
func (m *slidingWindowIndexMaintainer) updateBoundaryAfterDelete(
	entriesSub subspace.Subspace,
	entryKey, boundaryEntryKey tuple.Tuple,
	boundaryMetaKey fdb.Key,
	packedEntryKey fdb.Key,
) ([]byte, error) {
	if !tuplesEqual(entryKey, boundaryEntryKey) {
		m.timer.Increment(CountSWWindowEntryDeleted)
		return entriesSub.Pack(boundaryEntryKey), nil
	}

	var kv *fdb.KeyValue
	if err := m.instrument(EventSWBoundaryRescanAfterDelete, func() error {
		var scanErr error
		kv, scanErr = m.newBoundaryAfterEviction(entriesSub, packedEntryKey)
		return scanErr
	}); err != nil {
		return nil, err
	}
	if kv == nil {
		// No entry INWARD of the deleted boundary. That is not the same as "the
		// partition is empty", and Java conflates the two — a DELIBERATE
		// DIVERGENCE, argued below.
		//
		// The inward scan only looks at the window side. When the deleted
		// boundary was the extreme-most entry in the whole partition — which is
		// exactly the steady state of a size-1 window — there is nothing inward
		// while overflow may be sitting just past it. Java clears the boundary,
		// counts SW_PARTITION_EMPTIED and returns null, and reElectFromOverflow
		// then exits on that null, leaving count 0 and an empty graph with
		// overflow entries stranded: never promoted, never searchable.
		//
		// Java's own code calls the resulting state corrupt. Deleting one of
		// those stranded entries later reads a nil boundary with an entry
		// present and throws "sliding window boundary is missing but entry
		// exists, possible corruption" — so this is a defect, not a design, and
		// the counter's own name ("partition emptied (no entries remain)")
		// states the intent it fails to implement.
		//
		// Go promotes from overflow instead. The divergence is in CONTENTS, not
		// in format: the bytes written are the same kinds in the same layout,
		// and the state Go produces — a real boundary, a matching count, the
		// record in the graph — is one Java reads and continues from correctly,
		// whereas the state Java produces is the one Java itself later refuses.
		// Reported upstream; revisit if Java fixes it differently.
		best, berr := m.bestInOverflow(entriesSub, packedEntryKey)
		if berr != nil {
			return nil, berr
		}
		if best == nil {
			// Genuinely empty — no entry on either side. This is the case Java's
			// counter names, and here it is true.
			m.timer.Increment(CountSWPartitionEmptied)
			m.tx.Clear(boundaryMetaKey)
			return nil, nil
		}
		// Overflow exists, so hand back the DELETED entry's key as the scan
		// PIVOT rather than promoting here. reElectFromOverflow scans strictly
		// past the pivot, and the deleted key is no longer in the entry list, so
		// that scan lands on this same overflow entry and performs the single
		// promotion — setting the boundary, the count and the delegate insert in
		// one place. Promoting here as well would put two records into a window
		// that lost one.
		//
		// The overflow read happens twice (once to decide, once in the
		// promotion). Both are the same range read in the same transaction, so
		// the second is served from the read cache; the alternative is threading
		// a pre-read result through a signature whose other callers do not have
		// one.
		return packedEntryKey, nil
	}
	newBoundaryKey, err := entriesSub.Unpack(kv.Key)
	if err != nil {
		return nil, fmt.Errorf("sliding window index %q: unpack new boundary: %w", m.index.Name, err)
	}
	m.tx.Set(boundaryMetaKey, newBoundaryKey.Pack())
	return kv.Key, nil
}

// reElectFromOverflow promotes the best overflow entry into the window.
// Matches Java's reElectFromOverflow (:639-684).
func (m *slidingWindowIndexMaintainer) reElectFromOverflow(
	entriesSub subspace.Subspace,
	currentBoundaryPacked []byte,
	boundaryMetaKey fdb.Key,
	counterKey fdb.Key,
	newCount int64,
) error {
	if currentBoundaryPacked == nil {
		return nil
	}
	best, err := m.bestInOverflow(entriesSub, currentBoundaryPacked)
	if err != nil {
		return err
	}
	if best == nil {
		m.timer.Increment(CountSWWindowShrunkNoOverflow)
		return nil
	}
	m.timer.Increment(CountSWItemPromotedFromOverflow)
	bestEntryKey, err := entriesSub.Unpack(best.Key)
	if err != nil {
		return fmt.Errorf("sliding window index %q: unpack overflow entry: %w", m.index.Name, err)
	}
	bestPrimaryKey, err := tuple.Unpack(best.Value)
	if err != nil {
		return fmt.Errorf("sliding window index %q: unpack overflow primary key: %w", m.index.Name, err)
	}
	// The boundary and the count move BEFORE the record is loaded, and they are
	// not rolled back if the load comes up empty. That ordering is Java's
	// (:665-668 sets both, then :669 loads), and it is kept rather than
	// "improved": an entry naming a record the store no longer holds means the
	// entry list and the records disagree, and the count is then wrong either
	// way — one too high if it stays, one too low relative to a boundary that
	// now points at an entry outside the window if it does not. Java counts the
	// anomaly (SW_PROMOTED_RECORD_MISSING) and keeps the window's bookkeeping
	// internally consistent; diverging here would make the two engines' stored
	// bytes differ after the same sequence of operations.
	m.tx.Set(boundaryMetaKey, bestEntryKey.Pack())
	m.tx.Set(counterKey, encodeSlidingWindowLong(newCount+1))
	m.timer.RecordSize(SizeSWWindowCount, newCount+1)

	promoted, err := m.store.loadRecordForIndexMaintenance(bestPrimaryKey)
	if err != nil {
		return fmt.Errorf("sliding window index %q: load promoted record %v: %w",
			m.index.Name, bestPrimaryKey, err)
	}
	if promoted == nil {
		m.timer.Increment(CountSWPromotedRecordMissing)
		return nil
	}
	return m.delegateInsert(promoted)
}

// bestInOverflow returns the first entry on the OVERFLOW side of the boundary.
// Matches Java's Type.getBestInOverflow (:142-160).
//
// MIN: overflow is after the boundary, so scan forward from just past it.
// MAX: overflow is before the boundary, so scan backward from just before it.
func (m *slidingWindowIndexMaintainer) bestInOverflow(entriesSub subspace.Subspace, boundaryPackedKey []byte) (*fdb.KeyValue, error) {
	begin, end := entriesSub.FDBRangeKeys()
	if m.extremumType == slidingWindowMin {
		return m.firstInRange(fdb.Key(slidingWindowKeyAfter(boundaryPackedKey)), end.FDBKey(), false)
	}
	return m.firstInRange(begin.FDBKey(), fdb.Key(boundaryPackedKey), true)
}

// newBoundaryAfterEviction returns the entry just INWARD of the given boundary
// key — the one that becomes the boundary once that key leaves the window.
// Matches Java's Type.getNewBoundaryAfterEviction (:162-186).
func (m *slidingWindowIndexMaintainer) newBoundaryAfterEviction(entriesSub subspace.Subspace, oldBoundaryPackedKey []byte) (*fdb.KeyValue, error) {
	begin, end := entriesSub.FDBRangeKeys()
	if m.extremumType == slidingWindowMin {
		// Window is on the left; the new boundary is the entry just before.
		return m.firstInRange(begin.FDBKey(), fdb.Key(oldBoundaryPackedKey), true)
	}
	// Window is on the right; the new boundary is the entry just after.
	return m.firstInRange(fdb.Key(slidingWindowKeyAfter(oldBoundaryPackedKey)), end.FDBKey(), false)
}

// firstInRange reads a single key-value from [begin, end), from whichever end
// `reverse` selects. An empty range yields (nil, nil).
func (m *slidingWindowIndexMaintainer) firstInRange(begin, end fdb.Key, reverse bool) (*fdb.KeyValue, error) {
	if bytes.Compare(begin, end) >= 0 {
		// FDB treats begin >= end as an empty range, but constructing the read
		// at all is pointless and an inverted range is worth not sending.
		return nil, nil
	}
	kvs, err := m.tx.GetRange(
		fdb.KeyRange{Begin: begin, End: end},
		fdb.RangeOptions{Limit: 1, Reverse: reverse, Mode: fdb.StreamingModeExact},
	).GetSliceWithError()
	if err != nil {
		return nil, fmt.Errorf("sliding window index %q: scan entries: %w", m.index.Name, err)
	}
	if len(kvs) == 0 {
		return nil, nil
	}
	kv := kvs[0]
	return &kv, nil
}

func (m *slidingWindowIndexMaintainer) delegateInsert(record *FDBStoredRecord[proto.Message]) error {
	return m.instrument(EventSWDelegateInsert, func() error {
		return m.delegate.Update(nil, record)
	})
}

func (m *slidingWindowIndexMaintainer) delegateDelete(record *FDBStoredRecord[proto.Message]) error {
	return m.instrument(EventSWDelegateDelete, func() error {
		return m.delegate.Update(record, nil)
	})
}

// instrument times fn under event, the way Java's timer.instrument(event, future)
// does. A nil timer is a no-op (StoreTimer's methods are nil-safe), but the
// clock read is skipped entirely rather than being taken and thrown away.
func (m *slidingWindowIndexMaintainer) instrument(event Event, fn func() error) error {
	if m.timer == nil {
		return fn()
	}
	start := time.Now()
	err := fn()
	m.timer.RecordSince(event, start)
	return err
}

// CanDeleteWhere is the maintainer-local half of Java's canDeleteWhere
// (:319-326), whose FIRST line is `if (!delegate.canDeleteWhere(...)) return
// false` — the delegate's own bound has to hold too, and for a vector index
// that bound is its split point.
//
// Forwarding matters here specifically: a window may partition on more columns
// than the wrapped index has key columns, and then a prefix satisfies the
// window while naming an HNSW graph that does not exist. Asking the delegate
// keeps the decorator's answer equal to its delegate's — a decorator must never
// be more permissive than what it decorates.
//
// The partition-key half of Java's check needs the metadata (which primary-key
// columns the prefix covers) and lives in checkSlidingWindowDeleteWhere, called
// from the same preflight.
func (m *slidingWindowIndexMaintainer) CanDeleteWhere(prefix tuple.Tuple) error {
	if err := m.delegate.CanDeleteWhere(prefix); err != nil {
		return err
	}
	if len(prefix) > m.partitionKeyColumnSize {
		return &SlidingWindowDeleteWhereError{
			IndexName: m.index.Name,
			Message: fmt.Sprintf("deleteRecordsWhere prefix size %d exceeds partition key column size %d",
				len(prefix), m.partitionKeyColumnSize),
		}
	}
	return nil
}

// DeleteWhere clears a partition group from the sliding-window subspace and
// delegates. Supported ONLY when the window is partitioned AND the prefix names
// partition columns — both decided by checkSlidingWindowDeleteWhere, which runs
// as a preflight in DeleteRecordsWhere.
//
// Matches Java's SlidingWindowIndexMaintainer.deleteWhere (:686-698), including
// where the two checks live. Java's capability question is canDeleteWhere
// (:317-326), asked by deleteRecordsWhereCheckIndexes before any range is
// cleared; what remains INSIDE deleteWhere is a single Verify.verify on the
// prefix width (:689-691) — an assertion, not the gate.
//
// The arity check below is that Verify: a backstop for a caller invoking the
// maintainer directly, not the thing that makes deleteRecordsWhere safe. It
// cannot be, and that distinction is the whole reason the preflight exists: by
// the time this method runs, DeleteRecordsWhere has already queued the record,
// version and count clears, so refusing here loses the records for any caller
// that commits anyway.
//
// The unpartitioned case is left to the preflight for exactly that reason —
// duplicating it here would put a second, useless refusal at the point where
// refusing no longer helps.
func (m *slidingWindowIndexMaintainer) DeleteWhere(prefix tuple.Tuple) error {
	if len(prefix) > m.partitionKeyColumnSize {
		return &SlidingWindowDeleteWhereError{
			IndexName: m.index.Name,
			Message: fmt.Sprintf("deleteRecordsWhere prefix size %d exceeds partition key column size %d",
				len(prefix), m.partitionKeyColumnSize),
		}
	}
	m.timer.Increment(CountSWPartitionCleared)
	key := m.swSubspace.Pack(prefix)
	pr, err := fdb.PrefixRange(key)
	if err != nil {
		return fmt.Errorf("sliding window index %q: PrefixRange(%x): %w", m.index.Name, key, err)
	}
	m.tx.ClearRange(pr)
	return m.delegate.DeleteWhere(prefix)
}

// slidingWindowKeyAfter is FDB's ByteArrayUtil.keyAfter: the immediate
// successor of a key, formed by appending a zero byte.
func slidingWindowKeyAfter(key []byte) []byte {
	out := make([]byte, len(key)+1)
	copy(out, key)
	return out
}

// encodeSlidingWindowLong / decodeSlidingWindowLong store the window count the
// way Java does — as a packed one-element tuple, NOT as a raw little-endian
// int64. This is wire: Java reads it with Tuple.fromBytes(bytes).getLong(0).
func encodeSlidingWindowLong(value int64) []byte {
	return tuple.Tuple{value}.Pack()
}

func decodeSlidingWindowLong(b []byte) (int64, error) {
	if b == nil {
		return 0, nil
	}
	t, err := tuple.Unpack(b)
	if err != nil {
		return 0, err
	}
	if len(t) == 0 {
		return 0, fmt.Errorf("empty tuple where a count was expected")
	}
	v, ok := asInt64(t[0])
	if !ok {
		return 0, fmt.Errorf("count element %v (%T) is not an integer", t[0], t[0])
	}
	return v, nil
}
