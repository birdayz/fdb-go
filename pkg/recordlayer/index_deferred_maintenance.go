// Portions derived from FoundationDB Record Layer (FDBRecordStore.java,
// IndexDeferredMaintenanceControl.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"sync"

	"github.com/google/uuid"
)

// DeferredMaintenanceStep identifies the operation whose budget needs reducing
// after a failed merge attempt, matching IndexDeferredMaintenanceControl.LastStep.
type DeferredMaintenanceStep int

const (
	// DeferredMaintenanceNone indicates no deferred maintenance step has been recorded.
	DeferredMaintenanceNone DeferredMaintenanceStep = iota
	// DeferredMaintenanceRepartition indicates the last step was repartitioning.
	DeferredMaintenanceRepartition
	// DeferredMaintenanceMerge indicates the last step was merging.
	DeferredMaintenanceMerge
)

// IndexDeferredMaintenanceControl is a transaction-local exchange between index
// maintainers and the online merger. Its zero values match Java's initializer
// (auto-merge is false, despite the contradictory setter javadoc).
// Callbacks run outside the control's lock.
type IndexDeferredMaintenanceControl struct {
	mu                       sync.Mutex
	required                 map[string]*Index
	mergesTried, totalMerges int64
	autoMergeDuringCommit    bool
	explicitMergePath        bool
	mergesLimit              int64
	mergesFound              int64
	timeQuotaMillis          int64
	sizeQuotaBytes           int64
	repartitionDocumentCount int
	repartitionCapped        bool
	lastStep                 DeferredMaintenanceStep
	mergeSessionID           *uuid.UUID
	preCommitCallback        func(*FDBRecordStore) error
}

// ShouldAutoMergeDuringCommit reports whether deferred index merges should run automatically during commit.
func (c *IndexDeferredMaintenanceControl) ShouldAutoMergeDuringCommit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.autoMergeDuringCommit
}

// SetAutoMergeDuringCommit sets whether deferred index merges run automatically during commit.
func (c *IndexDeferredMaintenanceControl) SetAutoMergeDuringCommit(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.autoMergeDuringCommit = value
}

// IsExplicitMergePath reports whether deferred maintenance is running via an explicit merge call.
func (c *IndexDeferredMaintenanceControl) IsExplicitMergePath() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.explicitMergePath
}

// SetExplicitMergePath sets whether deferred maintenance is running via an explicit merge call.
func (c *IndexDeferredMaintenanceControl) SetExplicitMergePath(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.explicitMergePath = value
}

// GetMergesLimit returns the maximum number of merges permitted in this attempt.
func (c *IndexDeferredMaintenanceControl) GetMergesLimit() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mergesLimit
}

// SetMergesLimit sets the maximum number of merges permitted in this attempt.
func (c *IndexDeferredMaintenanceControl) SetMergesLimit(value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mergesLimit = value
}

// GetMergesFound returns the number of merge candidates found.
func (c *IndexDeferredMaintenanceControl) GetMergesFound() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mergesFound
}

// SetMergesFound records the number of merge candidates found.
func (c *IndexDeferredMaintenanceControl) SetMergesFound(value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mergesFound = value
}

// GetTimeQuotaMillis returns the time budget for deferred maintenance in milliseconds.
func (c *IndexDeferredMaintenanceControl) GetTimeQuotaMillis() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timeQuotaMillis
}

// SetTimeQuotaMillis sets the time budget for deferred maintenance in milliseconds.
func (c *IndexDeferredMaintenanceControl) SetTimeQuotaMillis(value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timeQuotaMillis = value
}

// GetSizeQuotaBytes returns the size budget for deferred maintenance in bytes.
func (c *IndexDeferredMaintenanceControl) GetSizeQuotaBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sizeQuotaBytes
}

// SetSizeQuotaBytes sets the size budget for deferred maintenance in bytes.
func (c *IndexDeferredMaintenanceControl) SetSizeQuotaBytes(value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sizeQuotaBytes = value
}

// GetRepartitionDocumentCount returns the target document count for repartitioning.
func (c *IndexDeferredMaintenanceControl) GetRepartitionDocumentCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.repartitionDocumentCount
}

// SetRepartitionDocumentCount sets the target document count for repartitioning.
func (c *IndexDeferredMaintenanceControl) SetRepartitionDocumentCount(value int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repartitionDocumentCount = value
}

// RepartitionCapped reports whether repartitioning was capped during the attempt.
func (c *IndexDeferredMaintenanceControl) RepartitionCapped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.repartitionCapped
}

// SetRepartitionCapped sets whether repartitioning was capped during the attempt.
func (c *IndexDeferredMaintenanceControl) SetRepartitionCapped(value bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repartitionCapped = value
}

// GetLastStep returns the most recent deferred maintenance step executed.
func (c *IndexDeferredMaintenanceControl) GetLastStep() DeferredMaintenanceStep {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastStep
}

// SetLastStep records the most recent deferred maintenance step executed.
func (c *IndexDeferredMaintenanceControl) SetLastStep(value DeferredMaintenanceStep) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastStep = value
}

// GetMergeSessionID returns a copy of the active merge session UUID, or nil if unset.
func (c *IndexDeferredMaintenanceControl) GetMergeSessionID() *uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mergeSessionID == nil {
		return nil
	}
	id := *c.mergeSessionID
	return &id
}

// SetMergeSessionID stores a copy of id as the active merge session UUID, or clears it when nil.
func (c *IndexDeferredMaintenanceControl) SetMergeSessionID(id *uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mergeSessionID = nil
	if id != nil {
		copyID := *id
		c.mergeSessionID = &copyID
	}
}

// GetPreCommitCallback returns the pre-commit callback registered on this control, or nil.
func (c *IndexDeferredMaintenanceControl) GetPreCommitCallback() func(*FDBRecordStore) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.preCommitCallback
}

// SetPreCommitCallback sets the pre-commit callback to be registered on write transactions.
func (c *IndexDeferredMaintenanceControl) SetPreCommitCallback(value func(*FDBRecordStore) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.preCommitCallback = value
}

// GetMergeRequiredIndexes returns the indexes recorded as requiring a merge.
func (c *IndexDeferredMaintenanceControl) GetMergeRequiredIndexes() []*Index {
	c.mu.Lock()
	defer c.mu.Unlock()
	var indexes []*Index
	for _, index := range c.required {
		indexes = append(indexes, index)
	}
	return indexes
}

// SetMergeRequiredIndexes records index as requiring a merge, returning an error if index is nil.
func (c *IndexDeferredMaintenanceControl) SetMergeRequiredIndexes(index *Index) error {
	if index == nil {
		return &RecordCoreError{Message: "merge request requires an index"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.required == nil {
		c.required = make(map[string]*Index)
	}
	c.required[index.Name] = index
	return nil
}

// GetMergesTried returns the number of merges attempted in the current step.
func (c *IndexDeferredMaintenanceControl) GetMergesTried() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mergesTried
}

// SetMergesTried records count as the number of merges tried and adds it to total merges.
func (c *IndexDeferredMaintenanceControl) SetMergesTried(count int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mergesTried = count
	c.totalMerges += count
}

// GetTotalMerges returns the cumulative number of merges recorded across attempts.
func (c *IndexDeferredMaintenanceControl) GetTotalMerges() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalMerges
}

// MergeHadFailed subtracts the current attempt's tried merge count from total merges after a failure.
func (c *IndexDeferredMaintenanceControl) MergeHadFailed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mergesTried > 0 && c.totalMerges >= c.mergesTried {
		c.totalMerges -= c.mergesTried
	}
}

// GetIndexDeferredMaintenanceControl returns the control owned by this handle,
// matching Java's per-store transaction lifetime.
func (store *FDBRecordStore) GetIndexDeferredMaintenanceControl() *IndexDeferredMaintenanceControl {
	return &store.deferredMaintenance
}

// RegisterPreCommit registers the callback on the actual write transaction.
// A maintainer's merge calls it only if it must refresh the session heartbeat,
// as Java's Lucene queue drain does; no core merge calls it, as in Java.
// A backend that creates child transactions must call this for each child too;
// installing it on an outer coordinator alone does not protect child commits.
func (c *IndexDeferredMaintenanceControl) RegisterPreCommit(store *FDBRecordStore, index *Index) {
	callback := c.GetPreCommitCallback()
	if callback != nil {
		store.context.GetOrCreateCommitCheck(PendingWriteCommitCheckPrefix(store.subspace)+"merge:"+index.Name, func(string) CommitCheckFunc { return func() error { return callback(store) } })
	}
}

// MergeIndex has no deferred work for synchronous standard maintainers. HNSW
// inherits this behavior; SPFresh retains its separate rebalance lifecycle.
func (m *StandardIndexMaintainer) MergeIndex() error       { return nil }
func (m *atomicMutationIndexMaintainer) MergeIndex() error { return nil }
func (m *bitmapValueIndexMaintainer) MergeIndex() error    { return nil }
func (m *maxEverVersionIndexMaintainer) MergeIndex() error { return nil }
func (m *textIndexMaintainer) MergeIndex() error           { return nil }
func (m *versionIndexMaintainer) MergeIndex() error        { return nil }
func (m *slidingWindowIndexMaintainer) MergeIndex() error  { return m.delegate.MergeIndex() }
