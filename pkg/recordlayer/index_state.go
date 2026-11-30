// Portions derived from FoundationDB Record Layer (FDBRecordStore.java,
// IndexState.java, IndexingSubspaces.java, RecordStoreState.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"bytes"
	"fmt"
	"maps"
	"sync"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// IndexState represents the state of a secondary index.
// Matches Java's com.apple.foundationdb.record.IndexState.
type IndexState int

const (
	// IndexStateReadable means the index is fully built and can be read and written.
	IndexStateReadable IndexState = 0
	// IndexStateWriteOnly means the index is being built. Written to on record changes
	// but not yet safe for queries.
	IndexStateWriteOnly IndexState = 1
	// IndexStateDisabled means the index is not maintained or readable.
	IndexStateDisabled IndexState = 2
	// IndexStateReadableUniquePending means the unique index is fully indexed but may
	// have duplicate entries. Safe to query if uniqueness is not assumed.
	IndexStateReadableUniquePending IndexState = 3
	// IndexStateWriteOnlyWithQueue defers user maintenance to the pending queue.
	IndexStateWriteOnlyWithQueue IndexState = 4
)

// IsScannable returns true if this state allows index scans.
// Matches Java's IndexState.isScannable() — READABLE or READABLE_UNIQUE_PENDING.
func (s IndexState) IsScannable() bool {
	return s == IndexStateReadable || s == IndexStateReadableUniquePending
}

// IsWriteOnly returns true for either write-only state.
func (s IndexState) IsWriteOnly() bool {
	return s.IsWriteOnlyNoQueue() || s.IsWriteOnlyWithQueue()
}

// IsWriteOnlyNoQueue reports whether s is IndexStateWriteOnly.
func (s IndexState) IsWriteOnlyNoQueue() bool { return s == IndexStateWriteOnly }

// IsWriteOnlyWithQueue reports whether s is IndexStateWriteOnlyWithQueue.
func (s IndexState) IsWriteOnlyWithQueue() bool { return s == IndexStateWriteOnlyWithQueue }

// IsDisabled returns true if this index is in DISABLED state.
func (s IndexState) IsDisabled() bool {
	return s == IndexStateDisabled
}

// String returns Java's IndexState enum name.
func (s IndexState) String() string {
	switch s {
	case IndexStateReadable:
		return "READABLE"
	case IndexStateWriteOnly:
		return "WRITE_ONLY"
	case IndexStateDisabled:
		return "DISABLED"
	case IndexStateReadableUniquePending:
		return "READABLE_UNIQUE_PENDING"
	case IndexStateWriteOnlyWithQueue:
		return "WRITE_ONLY_WITH_QUEUE"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", int(s))
	}
}

// indexStateFromCode converts a numeric code to IndexState.
// Matches Java's IndexState.fromCode().
func indexStateFromCode(code int64) (IndexState, error) {
	switch IndexState(code) {
	case IndexStateReadable, IndexStateWriteOnly, IndexStateDisabled, IndexStateReadableUniquePending, IndexStateWriteOnlyWithQueue:
		return IndexState(code), nil
	default:
		return IndexStateReadable, fmt.Errorf("unknown index state code: %d", code)
	}
}

// GetIndexState returns the state of the given index. Returns READABLE if no
// explicit state is stored (matching Java's default behavior).
// Goroutine-safe via stateMu (read lock).
func (store *FDBRecordStore) GetIndexState(indexName string) IndexState {
	store.ensureStoreStateLoaded()
	store.stateMu.RLock()
	defer store.stateMu.RUnlock()
	return store.getIndexStateLocked(indexName)
}

// getIndexStateLocked returns index state without acquiring stateMu.
// Caller must hold stateMu (read or write).
// Caller must call ensureStoreStateLoaded() before acquiring stateMu
// to guarantee indexStates is populated.
func (store *FDBRecordStore) getIndexStateLocked(indexName string) IndexState {
	if store.indexStateView != nil {
		state, _ := store.indexStateView.read(store.context.Transaction(), indexName)
		return state
	}
	if store.indexStates == nil {
		// This should not happen if callers properly call ensureStoreStateLoaded().
		// Defensive fallback: assume all indexes readable.
		return IndexStateReadable
	}
	state, ok := store.indexStates[indexName]
	if !ok {
		return IndexStateReadable
	}
	return state
}

// IsIndexReadable returns true if the index is in READABLE state.
func (store *FDBRecordStore) IsIndexReadable(indexName string) bool {
	return store.GetIndexState(indexName) == IndexStateReadable
}

// IsIndexWriteOnly returns true for either write-only state.
func (store *FDBRecordStore) IsIndexWriteOnly(indexName string) bool {
	return store.GetIndexState(indexName).IsWriteOnly()
}

// IsIndexWriteOnlyNoQueue reports whether the named index is in IndexStateWriteOnly.
func (store *FDBRecordStore) IsIndexWriteOnlyNoQueue(indexName string) bool {
	return store.GetIndexState(indexName).IsWriteOnlyNoQueue()
}

// IsIndexWriteOnlyWithQueue reports whether the named index is in IndexStateWriteOnlyWithQueue.
func (store *FDBRecordStore) IsIndexWriteOnlyWithQueue(indexName string) bool {
	return store.GetIndexState(indexName).IsWriteOnlyWithQueue()
}

// IsIndexDisabled returns true if the index is in DISABLED state.
func (store *FDBRecordStore) IsIndexDisabled(indexName string) bool {
	return store.GetIndexState(indexName) == IndexStateDisabled
}

// IsIndexScannable returns true if the index can be scanned (READABLE or READABLE_UNIQUE_PENDING).
func (store *FDBRecordStore) IsIndexScannable(indexName string) bool {
	return store.GetIndexState(indexName).IsScannable()
}

// MarkIndexReadable transitions an index to READABLE state.
// Returns true if the state was changed, false if already READABLE.
// Returns an error if the index is not fully built or if a unique index has violations.
// Matches Java's FDBRecordStore.markIndexReadable(index, allowUniquePending=false).
func (store *FDBRecordStore) MarkIndexReadable(indexName string) (bool, error) {
	idx := store.metaData.GetIndex(indexName)
	if idx == nil {
		return false, &IndexNotFoundError{IndexName: indexName}
	}
	if err := store.beginIndexStateWrite(); err != nil {
		return false, err
	}
	defer store.endIndexStateWrite()
	current, err := store.readIndexState(indexName)
	if err != nil {
		return false, err
	}
	if current == IndexStateReadable {
		return false, nil
	}

	// Verify the index is fully built before marking readable.
	// Matches Java's checkAndUpdateBuiltIndexState -> firstUnbuiltRange check.
	if err := store.checkIndexBuilt(idx); err != nil {
		return false, err
	}

	// For unique indexes, check for uniqueness violations.
	// Matches Java's markIndexReadable(index, allowUniquePending=false) which throws
	// RecordIndexUniquenessViolation if violations exist.
	if idx.IsUnique() {
		violations, err := store.ScanUniquenessViolations(idx)
		if err != nil {
			return false, fmt.Errorf("check uniqueness violations for index %q: %w", indexName, err)
		}
		if len(violations) > 0 {
			return false, &RecordIndexUniquenessViolationError{
				IndexName:   indexName,
				IndexKey:    violations[0].IndexKey,
				PrimaryKey:  violations[0].PrimaryKey,
				ExistingKey: violations[0].ExistingKey,
			}
		}
	}

	store.setIndexStateLocked(indexName, IndexStateReadable)
	store.clearReadableIndexBuildData(idx)
	store.scheduleReplacementRetirement()
	return true, nil
}

// MarkIndexReadableOrUniquePending transitions a unique index to READABLE if it has
// no uniqueness violations, or to READABLE_UNIQUE_PENDING if violations exist.
// For non-unique indexes, always transitions to READABLE.
// Returns true if the state was changed.
// Returns an error if the index is not fully built.
// Matches Java's FDBRecordStore.markIndexReadableOrUniquePending().
func (store *FDBRecordStore) MarkIndexReadableOrUniquePending(indexName string) (bool, error) {
	idx := store.metaData.GetIndex(indexName)
	if idx == nil {
		return false, &IndexNotFoundError{IndexName: indexName}
	}

	if err := store.beginIndexStateWrite(); err != nil {
		return false, err
	}
	defer store.endIndexStateWrite()
	current, err := store.readIndexState(indexName)
	if err != nil {
		return false, err
	}
	if current == IndexStateReadable {
		return false, nil
	}

	// Verify the index is fully built before marking readable.
	// Matches Java's checkAndUpdateBuiltIndexState -> firstUnbuiltRange check.
	if err := store.checkIndexBuilt(idx); err != nil {
		return false, err
	}

	targetState := IndexStateReadable
	if idx.IsUnique() {
		violations, err := store.ScanUniquenessViolations(idx)
		if err != nil {
			return false, fmt.Errorf("check uniqueness violations for index %q: %w", indexName, err)
		}
		if len(violations) > 0 {
			targetState = IndexStateReadableUniquePending
		}
	}

	if current == targetState {
		return false, nil
	}

	store.setIndexStateLocked(indexName, targetState)
	if targetState == IndexStateReadable {
		// Clear build data only when transitioning to READABLE.
		// READABLE_UNIQUE_PENDING keeps build data until violations are resolved.
		// Matches Java's clearReadableIndexBuildData().
		store.clearReadableIndexBuildData(idx)
	}
	store.scheduleReplacementRetirement()
	return true, nil
}

// MarkIndexWriteOnly transitions an index to WRITE_ONLY state.
// Returns true if the state was changed.
// Matches Java's FDBRecordStore.markIndexWriteOnly().
func (store *FDBRecordStore) MarkIndexWriteOnly(indexName string) (bool, error) {
	return store.markIndexWriteOnly(indexName, IndexStateWriteOnly)
}

// MarkIndexWriteOnlyWithQueue requests deferred user maintenance. RFC-257 adds
// eligibility validation to Java's setter so unsupported requests cannot persist
// an index state that the store cannot maintain.
func (store *FDBRecordStore) MarkIndexWriteOnlyWithQueue(indexName string) (bool, error) {
	return store.markIndexWriteOnly(indexName, IndexStateWriteOnlyWithQueue)
}

func (store *FDBRecordStore) markIndexWriteOnly(indexName string, target IndexState) (bool, error) {
	index := store.metaData.GetIndex(indexName)
	if index == nil {
		return false, &IndexNotFoundError{IndexName: indexName}
	}
	if err := store.beginIndexStateWrite(); err != nil {
		return false, err
	}
	defer store.endIndexStateWrite()
	current, err := store.readIndexState(indexName)
	if err != nil {
		return false, err
	}
	if target.IsWriteOnlyWithQueue() {
		if err := store.validatePendingQueueIndex(index); err != nil {
			return false, err
		}
	}
	if current == target {
		return false, nil
	}
	if current == IndexStateReadable {
		// Readable indexes discard their completed range set. Restore that
		// coverage when leaving readable without clearing index data, as Java's
		// markIndexNotReadable does. Preserve any existing partial coverage.
		ranges := NewIndexingRangeSet(store.subspace, store.metaData.GetIndex(indexName))
		empty, err := ranges.rangeSet.IsEmpty(store.context.Transaction())
		if err != nil {
			return false, err
		}
		if empty {
			if _, err := ranges.InsertRange(store.context.Transaction(), nil, nil, false); err != nil {
				return false, err
			}
		}
	}
	store.setIndexStateLocked(indexName, target)
	return true, nil
}

// MarkIndexDisabled transitions an index to DISABLED state and clears all index data.
// Returns true if the state was changed.
// Matches Java's FDBRecordStore.markIndexDisabled().
func (store *FDBRecordStore) MarkIndexDisabled(indexName string) (bool, error) {
	idx := store.metaData.GetIndex(indexName)
	if idx == nil {
		return false, &IndexNotFoundError{IndexName: indexName}
	}
	if err := store.beginIndexStateWrite(); err != nil {
		return false, err
	}
	defer store.endIndexStateWrite()
	current, err := store.readIndexState(indexName)
	if err != nil {
		return false, err
	}
	if current == IndexStateDisabled {
		return false, nil
	}
	store.setIndexStateLocked(indexName, IndexStateDisabled)
	if err := store.clearIndexData(idx); err != nil {
		return false, err
	}
	return true, nil
}

// ClearAndMarkIndexWriteOnly clears all index data and sets state to WRITE_ONLY.
// Used to start a fresh index rebuild.
// Matches Java's FDBRecordStore.clearAndMarkIndexWriteOnly().
func (store *FDBRecordStore) ClearAndMarkIndexWriteOnly(indexName string) (bool, error) {
	return store.clearAndMarkIndexWriteOnly(indexName, IndexStateWriteOnly)
}

// ClearAndMarkIndexWriteOnlyWithQueue clears all index data and transitions the index to IndexStateWriteOnlyWithQueue, reporting whether the state changed.
func (store *FDBRecordStore) ClearAndMarkIndexWriteOnlyWithQueue(indexName string) (bool, error) {
	return store.clearAndMarkIndexWriteOnly(indexName, IndexStateWriteOnlyWithQueue)
}

func (store *FDBRecordStore) clearAndMarkIndexWriteOnly(indexName string, target IndexState) (bool, error) {
	idx := store.metaData.GetIndex(indexName)
	if idx == nil {
		return false, &IndexNotFoundError{IndexName: indexName}
	}
	if err := store.beginIndexStateWrite(); err != nil {
		return false, err
	}
	defer store.endIndexStateWrite()
	current, err := store.readIndexState(indexName)
	if err != nil {
		return false, err
	}
	if target.IsWriteOnlyWithQueue() {
		if err := store.validatePendingQueueIndex(idx); err != nil {
			return false, err
		}
	}
	if err := store.clearIndexData(idx); err != nil {
		return false, err
	}
	changed := current != target
	store.setIndexStateLocked(indexName, target)
	return changed, nil
}

// transactionIndexStateView shares state changes between store handles in one
// context. Cached state is paired with per-index read conflicts, as in Java's
// getIndexState; checking state must not issue a point read for every record.
type transactionIndexStateView struct {
	maintenance   sync.RWMutex // state decision through maintenance; exclusive for transitions
	mu            sync.Mutex
	storeSubspace subspace.Subspace
	subspace      subspace.Subspace
	states        map[string]IndexState
	conflicts     map[string]bool
}

// indexStateViewLocked binds loaded state while indexStateMu is held. The caller
// must hold that lock from before loading state until after binding it.
func (rc *FDBRecordContext) indexStateViewLocked(ss subspace.Subspace, states map[string]IndexState) *transactionIndexStateView {
	if rc.indexStateViews == nil {
		rc.indexStateViews = make(map[string]*transactionIndexStateView)
	}
	key := string(ss.Bytes())
	view := rc.indexStateViews[key]
	if view == nil {
		view = &transactionIndexStateView{storeSubspace: ss, subspace: ss.Sub(IndexStateSpaceKey), states: maps.Clone(states), conflicts: make(map[string]bool)}
		rc.indexStateViews[key] = view
	}
	return view
}

func indexStateRangeOverlaps(ss subspace.Subspace, begin, end []byte) bool {
	stateBegin, stateEnd := ss.FDBRangeKeys()
	return bytes.Compare(begin, end) < 0 && bytes.Compare(begin, stateEnd.FDBKey()) < 0 && bytes.Compare(stateBegin.FDBKey(), end) < 0
}

// rangeMayChangeStoreStateLocked is conservative for unclassified ranges.
// Known store data excludes the header and index-state region. Before a store
// has been opened, a record-key prefix is only trusted after reading its header;
// bytes alone cannot distinguish a store prefix from arbitrary application keys.
// Caller holds indexStateMu, before issuing the clear.
func (rc *FDBRecordContext) rangeMayChangeStoreStateLocked(begin, end []byte) bool {
	if bytes.Compare(begin, end) >= 0 {
		return false
	}
	knownData := false
	for _, view := range rc.indexStateViews {
		headerKey := view.storeSubspace.Pack(tuple.Tuple{StoreInfoKey})
		if indexStateRangeOverlaps(view.subspace, begin, end) ||
			(bytes.Compare(begin, headerKey) <= 0 && bytes.Compare(headerKey, end) < 0) {
			return true
		}
		storeBegin, storeEnd := view.storeSubspace.FDBRangeKeys()
		if bytes.Compare(storeBegin.FDBKey(), begin) <= 0 && bytes.Compare(end, storeEnd.FDBKey()) <= 0 {
			knownData = true
		}
	}
	if knownData {
		return false
	}

	// Record-only clears need not invalidate every cached store in the cluster.
	// Search candidate tuple boundaries because the store's raw prefix need not
	// itself be a tuple. A candidate must contain the entire range and have a
	// valid store header; unrecognized ranges retain conservative invalidation.
	recordKey := tuple.Tuple{RecordKey}.Pack()
	for offset := 0; offset < len(begin); {
		at := bytes.Index(begin[offset:], recordKey)
		if at < 0 {
			break
		}
		at += offset
		offset = at + len(recordKey)
		ss := subspace.FromBytes(begin[:at])
		recordBegin, recordEnd := ss.Sub(RecordKey).FDBRangeKeys()
		if bytes.Compare(recordBegin.FDBKey(), begin) > 0 || bytes.Compare(end, recordEnd.FDBKey()) > 0 {
			continue
		}
		raw, err := rc.tx.Get(ss.Pack(tuple.Tuple{StoreInfoKey})).Get()
		if err != nil || raw == nil {
			continue
		}
		header := &metadatapb.DataStoreInfo{}
		if err := UnmarshalVTAsJava(header, raw); err == nil && header.GetFormatVersion() >= formatVersionMinimum {
			return false
		}
	}
	return true
}

func (rc *FDBRecordContext) clearRangeWithIndexStateViews(keyRange fdb.ExactRange, invalidateState bool) {
	beginKey, endKey := keyRange.FDBRangeKeys()
	begin, end := beginKey.FDBKey(), endKey.FDBKey()
	rc.indexStateMu.Lock()
	defer rc.indexStateMu.Unlock()
	// Keep the transaction clear and every affected projection in one ordering
	// domain with state writes, including writes through another store handle.
	for _, view := range rc.indexStateViews {
		view.mu.Lock()
		defer view.mu.Unlock()
	}
	if invalidateState && rc.rangeMayChangeStoreStateLocked(begin, end) {
		// Unknown ranges must invalidate before commit, even if no store is
		// opened in this context. Deferring until a later load loses history.
		rc.SetDirtyStoreState(true)
		rc.SetMetaDataVersionStamp()
	}
	rc.tx.ClearRange(keyRange)
	for _, view := range rc.indexStateViews {
		for name := range view.states {
			key := view.subspace.Pack(tuple.Tuple{name})
			if bytes.Compare(key, begin) >= 0 && bytes.Compare(key, end) < 0 {
				delete(view.states, name)
			}
		}
	}
}

func (view *transactionIndexStateView) read(tx fdb.WritableTransaction, indexName string) (IndexState, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if !view.conflicts[indexName] {
		if err := tx.AddReadConflictKey(view.subspace.Pack(tuple.Tuple{indexName})); err != nil {
			return IndexStateReadable, err
		}
		view.conflicts[indexName] = true
	}
	return view.states[indexName], nil
}

// ReadIndexState returns transaction-visible state with a serializable state-key
// conflict and propagates initialization and transaction-liveness errors.
func (store *FDBRecordStore) ReadIndexState(indexName string) (IndexState, error) {
	return store.readIndexState(indexName)
}

// readIndexState answers from the context's transaction-visible state and adds
// a serializable state-key conflict. Actual index-data isolation is independent.
func (store *FDBRecordStore) readIndexState(indexName string) (IndexState, error) {
	if err := store.ensureStoreStateLoadedErr(); err != nil {
		return IndexStateReadable, err
	}
	// A cached read version checks cancellation/timeouts without another GRV.
	// Adding a conflict alone does not validate transaction liveness in FDB.
	if _, err := store.context.Transaction().GetReadVersion().Get(); err != nil {
		return IndexStateReadable, err
	}
	return store.indexStateView.read(store.context.Transaction(), indexName)
}
