// Portions derived from FoundationDB Record Layer (PendingWritesQueue.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fdb.dev/internal/recordlayer/rlcollections"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const pendingWritesQueueVersion = rlcollections.PendingWritesQueueVersion

type (
	// PendingWritesQueueEntry represents a decoded entry read from a PendingWritesQueue.
	PendingWritesQueueEntry[T proto.Message] = rlcollections.PendingWritesQueueEntry[T]
	// PendingWritesQueueTooLargeError matches Java's queue capacity exception.
	PendingWritesQueueTooLargeError = rlcollections.PendingWritesQueueTooLargeError
)

// PendingWritesQueue stores Java-compatible, versionstamped protobuf payloads.
// Entry and counter subspaces must be disjoint. Capacity is deliberately soft:
// snapshot checks do not serialize concurrent producers.
type PendingWritesQueue[T proto.Message] struct {
	inner *rlcollections.PendingWritesQueue[T]
}

// NewPendingWritesQueue creates a pending writes queue backed by the given entries
// and counter subspaces, soft maximum item count, and expected protobuf payload type.
func NewPendingWritesQueue[T proto.Message](entries, counter subspace.Subspace, maximum int64, prototype T) *PendingWritesQueue[T] {
	return &PendingWritesQueue[T]{inner: rlcollections.NewPendingWritesQueue(entries, counter, maximum, prototype, UnmarshalAsJava)}
}

// GetQueueSizeNoConflict reads the queue's entry counter using a snapshot read
// without adding a read conflict range, returning nil if the counter key is absent.
func (q *PendingWritesQueue[T]) GetQueueSizeNoConflict(rc *FDBRecordContext) (*int64, error) {
	res, err := q.inner.GetQueueSizeNoConflict(pendingWritesCtx{rc})
	return res, translatePendingWritesErr(err)
}

// Enqueue appends payload under incarnation with an incomplete versionstamp key,
// failing with PendingWritesQueueTooLargeError if maximum > 0 and the snapshot size meets it.
func (q *PendingWritesQueue[T]) Enqueue(rc *FDBRecordContext, payload T, incarnation int32) error {
	return translatePendingWritesErr(q.inner.Enqueue(pendingWritesCtx{rc}, payload, incarnation))
}

// IsQueueEmpty reports whether the entries subspace currently contains no keys.
func (q *PendingWritesQueue[T]) IsQueueEmpty(rc *FDBRecordContext) (bool, error) {
	return q.inner.IsQueueEmpty(rc.Transaction())
}

// ClearEntry deletes a previously read entry from the queue after adding a read
// conflict range on its key prefix and decrements the queue size counter.
func (q *PendingWritesQueue[T]) ClearEntry(rc *FDBRecordContext, entry *PendingWritesQueueEntry[T]) error {
	return translatePendingWritesErr(q.inner.ClearEntry(pendingWritesCtx{rc}, entry))
}

// GetQueueCursor returns a cursor that scans and decodes entries from the queue
// starting at continuation with the given scan properties.
func (q *PendingWritesQueue[T]) GetQueueCursor(rc *FDBRecordContext, props ScanProperties, continuation []byte) RecordCursor[*PendingWritesQueueEntry[T]] {
	return newPendingWritesQueueCursor(q.inner, rc, props, continuation)
}

// UnmarshalPendingQueueAny verifies that data's type URL ends with /<message full name>
// and unmarshals its payload into message using Java-compatible protobuf decoding.
func UnmarshalPendingQueueAny(data *anypb.Any, message proto.Message) error {
	return rlcollections.UnmarshalPendingQueueAny(data, message, UnmarshalAsJava)
}
