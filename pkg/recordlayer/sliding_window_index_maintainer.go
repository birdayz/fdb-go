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

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// Subspace and meta keys inside a sliding window's keyspace-10 region.
// Matches Java's SlidingWindowIndexMaintainer.java:190-196.
//
// 2 and 5 are NOT typos or room left for growth — they are simply absent from
// Java's meta region, and closing the gap would change the stored bytes.
const (
	// slidingWindowEntriesSubspaceKey scopes the per-partition entry list:
	// [windowValue..., primaryKey...] -> packed primaryKey.
	slidingWindowEntriesSubspaceKey = 0
	// slidingWindowMetaSubspaceKey scopes the per-partition metadata region.
	slidingWindowMetaSubspaceKey = 1
	// slidingWindowCountKey holds the window count as a packed long.
	slidingWindowCountKey = 3
	// slidingWindowBoundaryKey holds the packed entry key of the worst entry
	// currently inside the window.
	slidingWindowBoundaryKey = 4
)

// Instrumentation for the sliding window, matching Java's
// SlidingWindowIndexMaintainer.SlidingWindowCounter / SlidingWindowEvent /
// SlidingWindowSizeEvent enums (:722-792) name for name.
var (
	CountSWItemAddedToWindowFilling = Event{"sw_item_added_to_window_filling", "item added to window while filling up", KindCount}
	CountSWItemAddedToEntriesOnly   = Event{"sw_item_added_to_entries_only", "item worse than boundary added to entries", KindCount}
	CountSWDeleteUntracked          = Event{"sw_delete_untracked", "delete called for untracked record", KindCount}
	CountSWOverflowEntryDeleted     = Event{"sw_overflow_entry_deleted", "overflow entry deleted from entries", KindCount}
	CountSWWindowEntryDeleted       = Event{"sw_window_entry_deleted", "in-window non-boundary entry deleted", KindCount}
	CountSWItemPromotedFromOverflow = Event{"sw_item_promoted_from_overflow", "item promoted from overflow into window", KindCount}
	CountSWWindowShrunkNoOverflow   = Event{"sw_window_shrunk_no_overflow", "window shrunk: no overflow available for re-election", KindCount}
	CountSWPartitionEmptied         = Event{"sw_partition_emptied", "partition emptied (no entries remain)", KindCount}
	CountSWEvictedRecordMissing     = Event{"sw_evicted_record_missing", "boundary record could not be loaded for eviction", KindCount}
	CountSWPromotedRecordMissing    = Event{"sw_promoted_record_missing", "overflow record could not be loaded for promotion", KindCount}
	CountSWReinsertAlreadyTracked   = Event{"sw_reinsert_already_tracked", "reinsert of an already-tracked entry, needing no window maintenance", KindCount}
	CountSWPartitionCleared         = Event{"sw_partition_cleared", "partition cleared via deleteWhere", KindCount}

	EventSWEvictAndReplace           = Event{"sw_evict_and_replace", "evict boundary and insert better entry", KindTimed}
	EventSWReElectFromOverflow       = Event{"sw_re_elect_from_overflow", "re-elect overflow entry into window", KindTimed}
	EventSWBoundaryRescanAfterEvict  = Event{"sw_boundary_rescan_after_evict", "rescan to locate new boundary after eviction", KindTimed}
	EventSWBoundaryRescanAfterDelete = Event{"sw_boundary_rescan_after_delete", "rescan to locate new boundary after boundary delete", KindTimed}
	EventSWDelegateInsert            = Event{"sw_delegate_insert", "insert into the delegate index", KindTimed}
	EventSWDelegateDelete            = Event{"sw_delegate_delete", "delete from the delegate index", KindTimed}

	SizeSWWindowCount = Event{"sw_window_count", "window count after update", KindSizeDistribution}
)

// slidingWindowExtremum selects which end of the ordering the window keeps.
// Matches Java's SlidingWindowIndexMaintainer.Type (:100-186).
type slidingWindowExtremum int

const (
	// slidingWindowMin keeps the SMALLEST ordering values (Direction ASC).
	// The window is the LEFT side of the boundary; overflow is to the right.
	slidingWindowMin slidingWindowExtremum = iota
	// slidingWindowMax keeps the LARGEST ordering values (Direction DESC).
	// The window is the RIGHT side of the boundary; overflow is to the left.
	slidingWindowMax
)

// compare orders two entry keys by the extremum's notion of "better first".
// MIN uses natural tuple order, MAX uses its reverse — Java's
// Comparator.naturalOrder() / reverseOrder() over Tuple.
//
// Tuples are compared by their PACKED bytes, which is the same order Java's
// Tuple.compareTo yields for every element type the FDB tuple layer encodes:
// the encoding is order-preserving by construction, and it is also the order
// the entry list is physically stored in, so the comparator and the range scans
// below cannot disagree. The repo settles this the same way elsewhere
// (permuted_min_max_index_maintainer.go, time_window_leaderboard_maintainer.go).
func (t slidingWindowExtremum) compare(a, b tuple.Tuple) int {
	c := bytes.Compare(a.Pack(), b.Pack())
	if t == slidingWindowMax {
		return -c
	}
	return c
}

// isBetter reports whether candidate is STRICTLY better than worst.
// Matches Java's Type.isBetter (:117-122).
func (t slidingWindowExtremum) isBetter(candidate, worst tuple.Tuple) bool {
	return t.compare(candidate, worst) < 0
}

// isInWindow reports whether entryKey is on the good side of the boundary,
// inclusive of the boundary itself.
// Matches Java's Type.isInWindow (:124-131).
func (t slidingWindowExtremum) isInWindow(entryKey, boundaryKey tuple.Tuple) bool {
	return t.compare(entryKey, boundaryKey) <= 0
}

// isWorseOrEqual reports whether candidate is not better than boundary — used
// while the window is still filling to decide whether the new entry becomes the
// boundary. Matches Java's Type.isWorseOrEqual (:133-140).
func (t slidingWindowExtremum) isWorseOrEqual(candidate, boundary tuple.Tuple) bool {
	return !t.isBetter(candidate, boundary)
}

// slidingWindowStore is the store surface the sliding window needs beyond the
// shared indexStoreContext: it has to load the records it evicts and promotes,
// because the delegate index is updated with RECORDS, not with entry keys.
type slidingWindowStore interface {
	IndexStoreContext
	loadRecordForIndexMaintenance(primaryKey tuple.Tuple) (*FDBStoredRecord[proto.Message], error)
}

// slidingWindowIndexMaintainer keeps only the top-N records per partition in
// the wrapped index, by a window key.
// Matches Java's SlidingWindowIndexMaintainer.
//
// The design's central property, and the reason it is worth porting rather than
// reinventing: ALL entries for a partition — in-window and overflow alike —
// live in ONE sorted subspace, and a single boundary pointer marks the worst
// entry currently inside the window. Eviction and re-election MOVE THE POINTER;
// they never move data. An implementation that instead maintained two ranges
// would rewrite a range on every insert.
type slidingWindowIndexMaintainer struct {
	index    *Index
	delegate IndexMaintainer
	// swSubspace is <storeSubspace>/10/<index subspace tuple key>.
	swSubspace subspace.Subspace
	tx         fdb.WritableTransaction
	store      slidingWindowStore
	timer      *StoreTimer

	extremumType        slidingWindowExtremum
	windowSize          int
	windowKey           KeyExpression
	windowKeyColumnSize int
	// partitionKey is nil when the window is unpartitioned; the partition tuple
	// is then the empty tuple, which is a real code path and not a degenerate
	// one — it scopes every entry under the sliding-window subspace directly.
	partitionKey           KeyExpression
	partitionKeyColumnSize int
}

// delegateMaintainer exposes the wrapped maintainer so that store-level entry
// points which need a CONCRETE maintainer type can see through the decoration.
// See maintainerAs.
func (m *slidingWindowIndexMaintainer) delegateMaintainer() IndexMaintainer { return m.delegate }

// indexMaintainerDecorator is implemented by maintainers that wrap another
// maintainer and forward the read path to it.
//
// It exists because Go's store-level vector entry points reach their maintainer
// by CONCRETE TYPE ASSERTION (`maintainer.(*vectorIndexMaintainer)`), which a
// decorator silently breaks: a windowed vector index would answer every search
// with "index X is not a VECTOR index". Java has no equivalent problem — there
// the decorator implements the same abstract IndexMaintainer and forwards
// scan(), so nothing downstream ever asks what the concrete class is.
type indexMaintainerDecorator interface {
	delegateMaintainer() IndexMaintainer
}

// IndexMaintainerAs peels decorators off a maintainer until one of them satisfies T.
//
// Every access method NOT declared on IndexMaintainer is reached by asking
// whether the maintainer satisfies some capability — a concrete type for the
// vector search entry points, a byDistanceScanner or orderedStreamScanner for
// the generic index scan. A decorator satisfies none of them, so wrapping an
// index silently REMOVES capabilities its delegate has, and the caller reports
// the index as one that never had them ("does not support BY_DISTANCE scan").
//
// Asking through this helper makes the decorator's capability set exactly its
// delegate's, automatically. The alternative — forwarding each capability from
// the decorator by hand — breaks silently again the next time a capability
// interface is added, and the breakage looks like a missing feature rather than
// like a wrapper.
//
// Java has no equivalent problem: its decorator extends the same abstract
// IndexMaintainer and overrides scan(), so nothing downstream ever asks what
// the concrete class is.
func IndexMaintainerAs[T any](m IndexMaintainer) (T, bool) {
	for {
		if t, ok := any(m).(T); ok {
			return t, true
		}
		d, ok := m.(indexMaintainerDecorator)
		if !ok {
			var zero T
			return zero, false
		}
		m = d.delegateMaintainer()
	}
}

func newSlidingWindowIndexMaintainer(
	index *Index,
	delegate IndexMaintainer,
	swSubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	store slidingWindowStore,
	timer *StoreTimer,
) (*slidingWindowIndexMaintainer, error) {
	spec, err := index.RowNumberWindowSpec()
	if err != nil {
		return nil, err
	}
	windowKey, err := spec.OrderingKey()
	if err != nil {
		return nil, fmt.Errorf("sliding window index %q: ordering key: %w", index.Name, err)
	}
	partitionKey, err := spec.PartitionKey()
	if err != nil {
		return nil, fmt.Errorf("sliding window index %q: partition key: %w", index.Name, err)
	}
	partitionColumns := 0
	if partitionKey != nil {
		partitionColumns = partitionKey.ColumnSize()
	}
	extremum := slidingWindowMax
	if spec.Direction == RowNumberWindowAscending {
		extremum = slidingWindowMin
	}
	return &slidingWindowIndexMaintainer{
		index:                  index,
		delegate:               delegate,
		swSubspace:             swSubspace,
		tx:                     tx,
		store:                  store,
		timer:                  timer,
		extremumType:           extremum,
		windowSize:             spec.Size,
		windowKey:              windowKey,
		windowKeyColumnSize:    windowKey.ColumnSize(),
		partitionKey:           partitionKey,
		partitionKeyColumnSize: partitionColumns,
	}, nil
}

// Scan delegates to the wrapped maintainer. The window changes WHICH records
// the wrapped index holds, never how it is read.
// Matches Java's SlidingWindowIndexMaintainer.scan (:236-256).
func (m *slidingWindowIndexMaintainer) Scan(
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	return m.delegate.Scan(scanRange, continuation, scanProperties)
}

// Update applies window semantics to a mutation and then lets the wrapped
// maintainer see only the records that are inside the window.
// Matches Java's SlidingWindowIndexMaintainer.update (:365-393).
//
// The whole mutation is serialized on the sliding-window subspace, exactly as
// Java takes doWithWriteLock(LockIdentifier(swSubspace)): the count, the
// boundary pointer and the entry list are read-modify-written together, so two
// concurrent updates inside one transaction would otherwise interleave into an
// inconsistent boundary.
func (m *slidingWindowIndexMaintainer) Update(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	lockKey := string(m.swSubspace.Bytes())
	m.store.AcquireWriteLock(lockKey)
	defer m.store.ReleaseWriteLock(lockKey)
	return m.updateLocked(oldRecord, newRecord, false)
}

func (m *slidingWindowIndexMaintainer) updateLocked(oldRecord, newRecord *FDBStoredRecord[proto.Message], writeOnly bool) error {
	update := m.delegate.Update
	if writeOnly {
		update = m.delegate.UpdateWhileWriteOnly
	}
	maintainOld, err := m.shouldMaintain(oldRecord)
	if err != nil {
		return err
	}
	maintainNew, err := m.shouldMaintain(newRecord)
	if err != nil {
		return err
	}
	if maintainOld {
		key, err := m.entryKeyOf(oldRecord)
		if err != nil {
			return err
		}
		if err := m.handleDelete(key, func() error { return update(oldRecord, nil) }); err != nil {
			return err
		}
	}
	if maintainNew {
		key, err := m.entryKeyOf(newRecord)
		if err != nil {
			return err
		}
		if err := m.handleInsert(key, func() error { return update(nil, newRecord) }); err != nil {
			return err
		}
	}
	return nil
}

// shouldMaintain is Java's shouldMaintain (SlidingWindowIndexMaintainer.java:
// 449-456): a nil record is not maintained, and otherwise
// IndexMaintenanceUtils.getFilterTypeForRecord decides (indexValuesFor: the
// index's predicate, then the store's maintenance filter), IndexValuesAll
// maintaining the record and IndexValuesSome refused. The predicate of a
// row-number window index accepts every record by construction (see
// rowNumberWindowPredicateFromProto), but it is consulted rather than assumed,
// because the window arm may sit inside a conjunction with genuinely filtering
// arms — `AND(price > 10, rowWindow)` is a legal shape, and then only the
// qualifying records may enter the window.
func (m *slidingWindowIndexMaintainer) shouldMaintain(record *FDBStoredRecord[proto.Message]) (bool, error) {
	if record == nil {
		return false, nil
	}
	switch indexValuesFor(m.store, m.index, record) {
	case IndexValuesSome:
		return false, &RecordCoreError{Message: "filtering type SOME is not supported", IndexName: m.index.Name}
	case IndexValuesNone:
		return false, nil
	default:
		return true, nil
	}
}

// UpdateWhileWriteOnly maintains the window during an online index build.
// The same tracked-entry check protects both build-before-write and
// write-before-build replay. Only the delegate callback differs from Update.
func (m *slidingWindowIndexMaintainer) UpdateWhileWriteOnly(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	lockKey := string(m.swSubspace.Bytes())
	m.store.AcquireWriteLock(lockKey)
	defer m.store.ReleaseWriteLock(lockKey)
	return m.updateLocked(oldRecord, newRecord, true)
}

// partitionSubspaces resolves the three subspaces a record's partition uses.
// Composition is scope-by-partition-then-region, matching Java (:441-444):
//
//	swSubspace.subspace(partitionTuple).subspace(ENTRIES | META)
func (m *slidingWindowIndexMaintainer) partitionSubspaces(partitionTuple tuple.Tuple) (entriesSub, metaSub subspace.Subspace) {
	partitionSub := m.swSubspace
	if len(partitionTuple) > 0 {
		args := make([]tuple.TupleElement, len(partitionTuple))
		for i, v := range partitionTuple {
			args[i] = v
		}
		partitionSub = m.swSubspace.Sub(args...)
	}
	return partitionSub.Sub(slidingWindowEntriesSubspaceKey),
		partitionSub.Sub(slidingWindowMetaSubspaceKey)
}

// evaluatePartition evaluates the partition key against a record, returning the
// EMPTY tuple when the window is unpartitioned.
// Matches Java's evaluatePartition (:426-433).
func (m *slidingWindowIndexMaintainer) evaluatePartition(record *FDBStoredRecord[proto.Message]) (tuple.Tuple, error) {
	if m.partitionKey == nil {
		return tuple.Tuple{}, nil
	}
	return evaluateSingletonKey(m.partitionKey, record, "partition key", m.index.Name)
}

// evaluateWindowValue evaluates the window (ordering) key against a record.
func (m *slidingWindowIndexMaintainer) evaluateWindowValue(record *FDBStoredRecord[proto.Message]) (tuple.Tuple, error) {
	return evaluateSingletonKey(m.windowKey, record, "window key", m.index.Name)
}

// evaluateSingletonKey is Java's KeyExpression.evaluateSingleton: exactly one
// key, or an error. A fan-out here would produce several window positions for
// one record, which the count and the boundary pointer have no way to represent.
func evaluateSingletonKey(
	expr KeyExpression,
	record *FDBStoredRecord[proto.Message],
	what string,
	indexName string,
) (tuple.Tuple, error) {
	tuples, err := expr.Evaluate(record, record.Record)
	if err != nil {
		return nil, fmt.Errorf("sliding window index %q: evaluate %s: %w", indexName, what, err)
	}
	if len(tuples) != 1 {
		return nil, fmt.Errorf(
			"sliding window index %q: %s produced %d keys, expected exactly one",
			indexName, what, len(tuples))
	}
	out := make(tuple.Tuple, len(tuples[0]))
	for i, v := range tuples[0] {
		out[i] = v
	}
	return out, nil
}

// slidingWindowEntryKey separates window bookkeeping from delegate operations.
// Primary keys are complete, even when the delegate trims overlapping columns.
type slidingWindowEntryKey struct {
	partition   tuple.Tuple
	windowValue tuple.Tuple
	primaryKey  tuple.Tuple
}

func (key slidingWindowEntryKey) entriesKey() tuple.Tuple {
	entry := make(tuple.Tuple, 0, len(key.windowValue)+len(key.primaryKey))
	entry = append(entry, key.windowValue...)
	return append(entry, key.primaryKey...)
}

func (m *slidingWindowIndexMaintainer) entryKeyOf(record *FDBStoredRecord[proto.Message]) (slidingWindowEntryKey, error) {
	partition, err := m.evaluatePartition(record)
	if err != nil {
		return slidingWindowEntryKey{}, err
	}
	window, err := m.evaluateWindowValue(record)
	if err != nil {
		return slidingWindowEntryKey{}, err
	}
	return slidingWindowEntryKey{partition: partition, windowValue: window, primaryKey: record.PrimaryKey}, nil
}
