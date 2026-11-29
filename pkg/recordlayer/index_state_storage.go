// Portions derived from FoundationDB Record Layer (FDBRecordStore.java,
// IndexingSubspaces.java, RecordStoreState.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"

	"fdb.dev/internal/recordlayer/tuplefast"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

func replacementRetirementCheckName(ss subspace.Subspace) string {
	return fmt.Sprintf("removeReplacedIndexes_%x", ss.Bytes())
}

func replacementRetirementMetadataKey(ss subspace.Subspace) string {
	return replacementRetirementCheckName(ss) + "_metadata"
}

// rememberRetirementMetadata keeps deferred work on the newest successfully
// opened metadata in this context. An older handle may finish a replacement
// after a newer schema has canceled that relationship; it must not restore it.
func (store *FDBRecordStore) rememberRetirementMetadata() {
	ctx := store.context
	key := replacementRetirementMetadataKey(store.subspace)
	ctx.sessionMu.Lock()
	defer ctx.sessionMu.Unlock()
	if ctx.session == nil {
		ctx.session = make(map[any]any)
	}
	current, _ := ctx.session[key].(*FDBRecordStore)
	if current == nil || current.metaData.Version() <= store.metaData.Version() {
		ctx.session[key] = store
	}
}

func (store *FDBRecordStore) scheduleReplacementRetirement() {
	store.rememberRetirementMetadata()
	ctx := store.context
	key := replacementRetirementMetadataKey(store.subspace)
	ctx.GetOrCreateCommitCheck(replacementRetirementCheckName(store.subspace), func(string) CommitCheckFunc {
		return func() error {
			current, _ := ctx.Session(key).(*FDBRecordStore)
			if current == nil {
				return nil
			}
			return current.removeReplacedIndexes()
		}
	})
}

// removeReplacedIndexes requires every replacement to be exactly READABLE.
// Collect candidates under the state read lock, then release it before the
// disabling transitions acquire the write lock, as in Java's implementation.
func (store *FDBRecordStore) removeReplacedIndexes() error {
	candidates, err := store.replacedIndexesReady()
	if err != nil {
		return err
	}
	for _, index := range candidates {
		if _, err := store.MarkIndexDisabled(index.Name); err != nil {
			return err
		}
	}
	return nil
}

func (store *FDBRecordStore) replacedIndexesReady() ([]*Index, error) {
	store.stateMu.RLock()
	defer store.stateMu.RUnlock()
	var candidates []*Index
	for _, index := range store.metaData.GetAllIndexes() {
		replacements := index.GetReplacedByIndexNames()
		if len(replacements) == 0 {
			continue
		}
		ready := true
		for _, name := range replacements {
			if store.metaData.GetIndex(name) == nil {
				ready = false
				break
			}
			state, err := store.readIndexState(name)
			if err != nil {
				return nil, err
			}
			if state != IndexStateReadable {
				ready = false
				break
			}
		}
		if ready {
			candidates = append(candidates, index)
		}
	}
	return candidates, nil
}

// beginIndexStateWrite excludes record maintenance across every handle bound to
// this store in the context. Load before locking; registry/view/version locks
// are lower in the order than the handle and maintenance locks.
func (store *FDBRecordStore) beginIndexStateWrite() error {
	if err := store.ensureStoreStateLoadedErr(); err != nil {
		return err
	}
	store.stateMu.Lock()
	store.indexStateView.maintenance.Lock()
	return nil
}

func (store *FDBRecordStore) endIndexStateWrite() {
	store.indexStateView.maintenance.Unlock()
	store.stateMu.Unlock()
}

// setIndexState persists an index state to FDB and updates the in-memory cache.
// Key format: subspace[IndexStateSpaceKey][indexName]
// Value format: tuple.Tuple{int64(state)}.Pack() — matches Java's Tuple.from(state.code()).pack()
// Also handles cache invalidation: sets dirty store state and bumps metadata version
// stamp when the store is cacheable.
// Goroutine-safe via stateMu (write lock) — matches Java's beginRecordStoreStateWrite().
// Matches Java's FDBRecordStore.updateIndexState().
func (store *FDBRecordStore) setIndexState(indexName string, state IndexState) {
	// Lifecycle reconciliation can write through a newly opened handle before
	// any state getter is used. Attach it to the context authority first.
	store.ensureStoreStateLoaded()
	store.stateMu.Lock()
	defer store.stateMu.Unlock()
	store.indexStateView.maintenance.Lock()
	defer store.indexStateView.maintenance.Unlock()
	store.setIndexStateLocked(indexName, state)
}

// setIndexStateLocked requires exclusive handle and shared maintenance locks.
func (store *FDBRecordStore) setIndexStateLocked(indexName string, state IndexState) {
	store.indexStateView.mu.Lock()
	defer store.indexStateView.mu.Unlock()
	key := store.indexStateSubspace().Pack(tuple.Tuple{indexName})

	if state == IndexStateReadable {
		// READABLE is the default — remove the key to save space (matches Java behavior)
		store.context.Transaction().Clear(key)
	} else {
		value := tuple.Tuple{int64(state)}.Pack()
		store.context.Transaction().Set(key, value)
	}

	if store.indexStates == nil {
		store.indexStates = make(map[string]IndexState)
	}
	if state == IndexStateReadable {
		delete(store.indexStates, indexName)
	} else {
		store.indexStates[indexName] = state
	}

	if state == IndexStateReadable {
		delete(store.indexStateView.states, indexName)
	} else {
		store.indexStateView.states[indexName] = state
	}

	// Cache invalidation: mark dirty and bump version stamp if cacheable.
	// Matches Java's updateIndexState() which calls setDirtyStoreState(true)
	// and setMetaDataVersionStamp() when the store header is cacheable.
	store.context.SetDirtyStoreState(true)
	if store.storeHeader != nil && store.storeHeader.GetCacheable() {
		store.context.SetMetaDataVersionStamp()
	}
}

// readIndexStates reads all index states from the IndexStateSpaceKey subspace.
// Only non-READABLE states are stored; absent entries default to READABLE.
// This is a standalone function that does not mutate any store fields.
// Matches Java's FDBRecordStore.loadIndexStatesAsync().
func readIndexStates(tx fdb.WritableTransaction, ss subspace.Subspace) (map[string]IndexState, error) {
	return LoadIndexStates(tx, ss)
}

// LoadIndexStates reads a record store's index-state map from a READ
// transaction, without opening the store. Only states that differ from the
// default are stored, so an absent index is READABLE — the same contract
// FDBRecordStore.GetIndexState applies (and Java's RecordStoreState).
//
// It exists because the QUERY PLANNER needs index states before any store is
// open: Java assembles its planner's readable-index view from the store state
// it already holds (PlanContext.java:236-247), while Go plans from metadata
// alone and reaches FDB only at execution. Opening a full store just to read
// four bytes per exceptional index would pull in the header, the metadata
// version check and the store lock; this reads the one range it needs.
func LoadIndexStates(tx fdb.ReadTransaction, ss subspace.Subspace) (map[string]IndexState, error) {
	isSubspace := ss.Sub(IndexStateSpaceKey)
	begin, end := isSubspace.FDBRangeKeys()

	kvs, err := tx.Snapshot().GetRange(
		fdb.KeyRange{Begin: begin, End: end},
		fdb.RangeOptions{},
	).GetSliceWithError()
	if err != nil {
		return nil, fmt.Errorf("failed to load index states: %w", err)
	}

	prefixLen := len(isSubspace.Bytes())
	states := make(map[string]IndexState)
	for _, kv := range kvs {
		// Unpack key to get index name using fastUnpack.
		if len(kv.Key) < prefixLen {
			continue
		}
		t, err := tuplefast.Unpack(kv.Key[prefixLen:])
		if err != nil {
			return nil, fmt.Errorf("failed to unpack index state key: %w", err)
		}
		if len(t) == 0 {
			continue
		}
		indexName, ok := t[0].(string)
		if !ok {
			continue
		}

		// Unpack value to get state code.
		valueTuple, err := tuplefast.Unpack(kv.Value)
		if err != nil {
			return nil, fmt.Errorf("failed to unpack index state value for %q: %w", indexName, err)
		}
		if len(valueTuple) == 0 {
			continue
		}
		code, ok := valueTuple[0].(int64)
		if !ok {
			continue
		}

		state, err := indexStateFromCode(code)
		if err != nil {
			return nil, fmt.Errorf("invalid index state for %q: %w", indexName, err)
		}
		states[indexName] = state
	}

	return states, nil
}

// indexStateSubspace returns the FDB subspace for index state storage.
func (store *FDBRecordStore) indexStateSubspace() subspace.Subspace {
	return store.subspace.Sub(IndexStateSpaceKey)
}

// Index build subspace sub-keys matching Java's IndexingSubspaces.
const (
	indexBuildScannedRecordsSubKey = int64(1) // atomic ADD counter for records scanned
	indexBuildTypeVersionSubKey    = int64(2) // IndexBuildIndexingStamp proto
)

// indexBuildTypeSubspace returns the subspace for the index build type stamp.
// Matches Java's IndexingSubspaces.indexBuildTypeSubspace().
func (store *FDBRecordStore) indexBuildTypeSubspace(index *Index) subspace.Subspace {
	return store.subspace.Sub(IndexBuildSpaceKey, index.SubspaceTupleKey(), indexBuildTypeVersionSubKey)
}

// SaveIndexingTypeStamp persists the indexing method stamp for an index.
// Matches Java's FDBRecordStore.saveIndexingTypeStamp().
func (store *FDBRecordStore) SaveIndexingTypeStamp(index *Index, stamp *metadatapb.IndexBuildIndexingStamp) error {
	data, err := stamp.MarshalVT()
	if err != nil {
		return fmt.Errorf("marshal indexing type stamp: %w", err)
	}
	stampKey := store.indexBuildTypeSubspace(index).Bytes()
	store.context.Transaction().Set(fdb.Key(stampKey), data)
	return nil
}

// LoadIndexingTypeStamp loads the indexing method stamp for an index.
// Returns nil if no stamp exists.
// Matches Java's FDBRecordStore.loadIndexingTypeStampAsync().
func (store *FDBRecordStore) LoadIndexingTypeStamp(index *Index) (*metadatapb.IndexBuildIndexingStamp, error) {
	stampKey := store.indexBuildTypeSubspace(index).Bytes()
	data, err := store.context.Transaction().Get(fdb.Key(stampKey)).Get()
	if err != nil {
		return nil, fmt.Errorf("load indexing type stamp: %w", err)
	}
	if data == nil {
		return nil, nil
	}
	stamp := &metadatapb.IndexBuildIndexingStamp{}
	if err := UnmarshalVTAsJava(stamp, data); err != nil {
		return nil, fmt.Errorf("unmarshal indexing type stamp: %w", err)
	}
	return stamp, nil
}

// AddBuildProgress atomically increments the records-scanned counter for an index build.
// Matches Java's IndexingBase.tieredMergeAndCommit() → MutationType.ADD at
// IndexingSubspaces.indexBuildScannedRecordsSubspace().
func (store *FDBRecordStore) AddBuildProgress(index *Index, count int64) {
	key := store.subspace.Sub(IndexBuildSpaceKey, index.SubspaceTupleKey(), indexBuildScannedRecordsSubKey).Bytes()
	store.context.Transaction().Add(fdb.Key(key), encodeRecordCount(count))
}

// LoadBuildProgress reads the records-scanned counter for an index build.
// Returns 0 if no progress has been tracked.
// Matches Java's IndexBuildState.loadRecordsScannedAsync().
func (store *FDBRecordStore) LoadBuildProgress(index *Index) (int64, error) {
	key := store.subspace.Sub(IndexBuildSpaceKey, index.SubspaceTupleKey(), indexBuildScannedRecordsSubKey).Bytes()
	data, err := store.context.Transaction().Get(fdb.Key(key)).Get()
	if err != nil {
		return 0, fmt.Errorf("load build progress: %w", err)
	}
	if data == nil {
		return 0, nil
	}
	return decodeRecordCount(data), nil
}

// clearIndexData removes all FDB data for an index.
// Matches Java's FDBRecordStore.clearIndexData().
func (store *FDBRecordStore) clearIndexData(index *Index) error {
	// Clear index entries using PrefixRange (not subspace.Range) to include
	// the exact prefix key. Ungrouped aggregate indexes (COUNT/SUM) store
	// data at the subspace prefix itself, which subspace.Range() excludes.
	// Matches Java's Range.startsWith(indexSubspace.pack()) — see comment in
	// FDBRecordStore.clearIndexData: "startsWith to handle ungrouped aggregate indexes".
	idxSubspace := store.indexSubspace(index)
	idxPrefixRange, err := fdb.PrefixRange(idxSubspace.Bytes())
	if err != nil {
		return fmt.Errorf("clear index data prefix range: %w", err)
	}
	store.context.ClearRange(idxPrefixRange)

	// Clear secondary space
	secSubspace := store.subspace.Sub(IndexSecondarySpaceKey, index.SubspaceTupleKey())
	store.context.ClearRange(secSubspace)

	// Clear sliding-window bookkeeping. Matches Java's
	// `context.clear(indexSlidingWindowSubspace(index).range())`.
	//
	// It has to go with the rest: the keyspace-10 entry list and its
	// count/boundary describe WHICH records are in the index that was just
	// emptied. Leaving them behind starts a rebuild believing the window is
	// already full, so the first insert compares against a boundary naming a
	// record the graph no longer holds and skips its own insert.
	store.context.ClearRange(
		store.subspace.Sub(IndexSlidingWindowSpaceKey, index.SubspaceTupleKey()))

	// Clear uniqueness violations
	uvSubspace := store.subspace.Sub(IndexUniquenessViolationsKey, index.SubspaceTupleKey())
	store.context.ClearRange(uvSubspace)

	// Clear range set
	rangeSubspace := store.subspace.Sub(IndexRangeSpaceKey, index.SubspaceTupleKey())
	store.context.ClearRange(rangeSubspace)

	// Preserve a Java online builder's lock while removing its other artifacts.
	return store.eraseAllIndexingDataButTheLockAndRangeSet(index)
}

// removeFormerIndexData clears all FDB data for a former (dropped) index.
// Matches Java's FDBRecordStore.removeFormerIndex() which clears:
// INDEX_KEY, INDEX_SECONDARY_SPACE_KEY, INDEX_RANGE_SPACE_KEY,
// INDEX_STATE_SPACE_KEY, and INDEX_UNIQUENESS_VIOLATIONS_KEY subspaces.
func (store *FDBRecordStore) removeFormerIndexData(former *FormerIndex) error {
	subKey := former.SubspaceKey

	// Clear index entries
	idxSubspace := store.subspace.Sub(IndexKey, subKey)
	pr, err := fdb.PrefixRange(idxSubspace.Bytes())
	if err != nil {
		return fmt.Errorf("remove former index prefix range: %w", err)
	}
	store.context.ClearRange(pr)

	// Clear secondary space
	store.context.ClearRange(store.subspace.Sub(IndexSecondarySpaceKey, subKey))

	// Clear sliding-window bookkeeping. Matches Java's removeFormerIndex, which
	// clears INDEX_SLIDING_WINDOW_SPACE_KEY alongside the others. A dropped
	// index that left its keyspace-10 region behind would leak it forever: no
	// maintainer exists for a former index, so nothing would ever clear it, and
	// a later index reusing the subspace key would inherit a full window.
	store.context.ClearRange(store.subspace.Sub(IndexSlidingWindowSpaceKey, subKey))

	// Clear uniqueness violations
	store.context.ClearRange(store.subspace.Sub(IndexUniquenessViolationsKey, subKey))

	// Clear range set
	store.context.ClearRange(store.subspace.Sub(IndexRangeSpaceKey, subKey))

	// State is keyed by index name, not by its independently assigned subspace
	// key. Use the ordinary state update to invalidate cached store state too.
	if former.FormerName != "" {
		store.setIndexState(former.FormerName, IndexStateReadable)
	}
	// Java leaves build-space data, including another builder's lock, intact.

	return nil
}

// shouldMaintainIndex returns true if the index should be updated on record changes.
// DISABLED indexes are skipped entirely. READABLE, WRITE_ONLY, and READABLE_UNIQUE_PENDING
// all receive updates.
// Caller must hold stateMu (read or write) — called from updateSecondaryIndexes which
// holds the read lock for the entire operation, matching Java's beginRecordStoreStateRead().
func (store *FDBRecordStore) shouldMaintainIndex(indexName string) (bool, error) {
	state, err := store.indexStateView.read(store.context.Transaction(), indexName)
	return !state.IsDisabled(), err
}

// checkIndexBuilt verifies that the index range set is complete (no unbuilt ranges).
// Matches Java's firstUnbuiltRange check in checkAndUpdateBuiltIndexState.
func (store *FDBRecordStore) checkIndexBuilt(index *Index) error {
	rangeSet := NewIndexingRangeSet(store.subspace, index)
	missing, err := rangeSet.FirstMissingRange(store.context.Transaction())
	if err != nil {
		return fmt.Errorf("check index %q built state: %w", index.Name, err)
	}
	if missing != nil {
		return &IndexNotBuiltError{IndexName: index.Name}
	}
	// RFC-257 strengthens Java's checked publication: complete scan ranges do
	// not imply that deferred writes have been applied. Check the shared
	// buffered registry and a serializable persisted range before publication.
	empty, err := store.isIndexPendingQueueEmpty(index)
	if err != nil {
		return err
	}
	if !empty {
		return &IndexNotBuiltError{IndexName: index.Name, PendingWrites: true}
	}
	return nil
}

// clearReadableIndexBuildData clears build tracking data (range set and heartbeats)
// for an index that has transitioned to READABLE state.
// Matches Java's FDBRecordStore.clearReadableIndexBuildData().
func (store *FDBRecordStore) clearReadableIndexBuildData(index *Index) {
	rangeSet := NewIndexingRangeSet(store.subspace, index)
	rangeSet.Clear(store.context.Transaction())
	// Clear all heartbeats — matching Java's IndexingHeartbeat.clearAllHeartbeats().
	// Without this, stale heartbeats from crashed mutual builders accumulate
	// and cause transient blocking on re-builds.
	cleanupAllHeartbeats(store.context.Transaction(), store.subspace, index)
}

// eraseAllIndexingDataButTheLockAndRangeSet clears Java's build bookkeeping,
// preserving the lock (subkey 0), unknown future subkeys, and the separate range
// set. Java-created scrub and pending-queue data must also be cleared even when
// Go does not produce it. Clearing it does not enable queued index maintenance.
// Matches Java's IndexingSubspaces.eraseAllIndexingDataButTheLockAndRangeSet.
func (store *FDBRecordStore) eraseAllIndexingDataButTheLockAndRangeSet(index *Index) error {
	subkeys := []int64{
		indexBuildScannedRecordsSubKey,
		indexBuildTypeVersionSubKey,
		3, // INDEX_SCRUBBED_INDEX_RANGES_ZERO
		4, // INDEX_SCRUBBED_RECORDS_RANGES_ZERO
		5, // INDEX_SCRUBBED_RECORDS_RANGES
		6, // INDEX_SCRUBBED_INDEX_RANGES
		indexBuildHeartbeatSubKey,
		8, // INDEX_PENDING_WRITE_QUEUE_PREFIX
		9, // INDEX_PENDING_WRITE_QUEUE_SIZE
	}
	for _, key := range subkeys {
		prefix := store.subspace.Sub(IndexBuildSpaceKey, index.SubspaceTupleKey(), key).Bytes()
		// Include the prefix itself: counters and type stamps live at that key.
		pr, err := fdb.PrefixRange(prefix)
		if err != nil {
			return fmt.Errorf("erase indexing data: %w", err)
		}
		store.context.ClearRange(pr)
	}
	return nil
}
