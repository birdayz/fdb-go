// Portions derived from FoundationDB Record Layer (FDBRecordStore.java,
// IndexEntry.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"context"
	"fmt"

	"fdb.dev/internal/recordlayer/tuplefast"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// indexCursor iterates key-value pairs from an index subspace and maps
// them to IndexEntry objects. This is simpler than keyValueCursor — no
// split record handling, no deserialization. Each FDB KV maps to one IndexEntry.
// Matches Java's KeyValueCursor.map(unpackKeyValue) pattern from StandardIndexMaintainer.
type indexCursor struct {
	index         *Index
	indexSubspace subspace.Subspace
	tx            fdb.WritableTransaction
	tupleRange    TupleRange
	continuation  []byte
	scanProps     ScanProperties

	iterator     rangeIterator
	closed       bool
	recordsRead  int
	initialPass  bool
	clock        *ScanLimiterState
	bounds       kvScanBounds
	prefixLength int
	lastCont     *keyValueContinuation
	lastNoNext   RecordCursorResult[*IndexEntry]
	hasNoNext    bool

	// scanState is the (possibly shared) scanned-records/scanned-bytes/time
	// counter set — see ScanLimiterState's doc comment. Never nil.
	scanState *ScanLimiterState
}

func newIndexCursor(
	index *Index,
	indexSubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	tupleRange TupleRange,
	continuation []byte,
	scanProps ScanProperties,
) *indexCursor {
	bounds := newKVScanBounds(indexSubspace, tupleRange.Low, tupleRange.High, tupleRange.LowEndpoint, tupleRange.HighEndpoint)
	return &indexCursor{
		index:         index,
		indexSubspace: indexSubspace,
		tx:            tx,
		tupleRange:    tupleRange,
		continuation:  continuation,
		scanProps:     scanProps,
		bounds:        bounds,
		prefixLength:  bounds.prefixLength,
		scanState:     resolveScanLimiterState(scanProps.ExecuteProperties),
	}
}

// OnNext returns the next IndexEntry or indicates why iteration stopped.
func (c *indexCursor) OnNext(ctx context.Context) (RecordCursorResult[*IndexEntry], error) {
	if c.hasNoNext && !c.closed {
		return c.lastNoNext, nil
	}
	result, err := c.advance(ctx)
	if err == nil && !result.HasNext() {
		// Java replays the first terminal result on subsequent calls.
		c.lastNoNext = result
		c.hasNoNext = true
	}
	return result, err
}

func (c *indexCursor) advance(ctx context.Context) (RecordCursorResult[*IndexEntry], error) {
	if c.closed {
		return RecordCursorResult[*IndexEntry]{}, fmt.Errorf("cursor is closed")
	}

	// Honor a statement deadline (RFC-106a): draining an already-fetched range
	// batch must still return on ctx cancellation/timeout, not run to the
	// per-page time limit. context.DeadlineExceeded → 54F01 "statement timeout".
	if err := ctx.Err(); err != nil {
		return RecordCursorResult[*IndexEntry]{}, err
	}

	if c.iterator == nil {
		if err := c.initIterator(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, err
		}
	}

	executeProps := c.scanProps.GetExecuteProperties()

	clock := c.clock
	if clock == nil {
		clock = c.scanState
	}
	if allowed, reason := tryScanLimits(c.scanState, clock, executeProps, &c.initialPass); !allowed {
		return noNextOrFail[*IndexEntry](executeProps, reason, c.limitContinuation())
	}
	// Java reports the passed-down row limit even if it exactly exhausted the source.
	if executeProps.ReturnedRowLimit > 0 && c.recordsRead >= executeProps.ReturnedRowLimit {
		if c.iterator.Advance() {
			return NewResultNoNext[*IndexEntry](
				ReturnLimitReached,
				c.limitContinuation(),
			), nil
		}
		// Advance() returns false on exhaustion OR error — check Get() for the stored
		// error so a transient transaction_too_old (1007) / timeout at the row-limit
		// boundary surfaces instead of being read as end-of-data (silent row loss).
		if _, err := c.iterator.Get(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, fmt.Errorf("index scan at row-limit boundary: %w", err)
		}
		return NewResultNoNext[*IndexEntry](ReturnLimitReached, c.limitContinuation()), nil
	}

	if !c.iterator.Advance() {
		// Advance() returns false on exhaustion OR error — Get() returns the stored
		// error in the error case. Surface it instead of reporting SourceExhausted,
		// which would silently truncate the index scan.
		if _, err := c.iterator.Get(); err != nil {
			return RecordCursorResult[*IndexEntry]{}, fmt.Errorf("index scan: %w", err)
		}
		return NewResultNoNext[*IndexEntry](
			SourceExhausted,
			&EndContinuation{},
		), nil
	}

	kv, err := c.iterator.Get()
	if err != nil {
		return RecordCursorResult[*IndexEntry]{}, fmt.Errorf("index scan get: %w", err)
	}

	entry, err := c.unpackKeyValue(kv)
	if err != nil {
		return RecordCursorResult[*IndexEntry]{}, err
	}

	// Accumulate bytes scanned — checked pre-read on next call
	c.scanState.AddBytesScanned(int64(len(kv.Key) + len(kv.Value)))

	c.recordsRead++

	cont, err := c.makeContinuation(kv.Key)
	if err != nil {
		return RecordCursorResult[*IndexEntry]{}, err
	}
	c.lastCont = cont

	return NewResultWithValue(entry, cont), nil
}

func (c *indexCursor) unpackKeyValue(kv fdb.KeyValue) (*IndexEntry, error) {
	// Use fastUnpack instead of tuple.Unpack for the index key.
	// fastUnpack avoids heap allocations on the integer decode path,
	// which matters heavily in tight scan loops (2x speedup on index scans).
	prefixLen := len(c.indexSubspace.Bytes())
	if len(kv.Key) < prefixLen {
		return nil, fmt.Errorf("index key shorter than subspace prefix")
	}
	keyTuple, err := tuplefast.Unpack(kv.Key[prefixLen:])
	if err != nil {
		return nil, fmt.Errorf("unpack index key: %w", err)
	}

	var valueTuple tuple.Tuple
	if len(kv.Value) > 0 {
		valueTuple, err = tuplefast.Unpack(kv.Value)
		if err != nil {
			return nil, fmt.Errorf("unpack index value: %w", err)
		}
	}

	return &IndexEntry{
		Index: c.index,
		Key:   keyTuple,
		Value: valueTuple,
	}, nil
}

// limitContinuation returns the appropriate continuation when a limit is hit.
func (c *indexCursor) limitContinuation() RecordCursorContinuation {
	if c.lastCont != nil {
		return c.lastCont
	}
	return &StartContinuation{}
}

// makeContinuation aliases kv.Key without copying: RangeIterator never reuses
// returned key bytes, so the lazily marshaled suffix stays valid.
func (c *indexCursor) makeContinuation(key fdb.Key) (*keyValueContinuation, error) {
	suffix, err := keySuffix(key, c.prefixLength)
	if err != nil {
		return nil, err
	}
	return &keyValueContinuation{suffix: suffix}, nil
}

func (c *indexCursor) initIterator() error {
	rng, err := c.bounds.keyRange(c.continuation, c.scanProps.IsReverse())
	if err != nil {
		return err
	}
	options := kvRangeOptions(c.scanProps)
	r := indexSkipRange(rng, c.scanProps.ExecuteProperties.Skip, options.Reverse)

	var rangeResult fdb.RangeResult
	if c.scanProps.ExecuteProperties.IsolationLevel == SnapshotIsolation {
		rangeResult = c.tx.Snapshot().GetRange(r, options)
	} else {
		rangeResult = c.tx.GetRange(r, options)
	}

	c.iterator = rangeResult.Iterator()
	return nil
}

// Close releases resources held by the cursor.
func (c *indexCursor) Close() error {
	c.closed = true
	return nil
}

func (c *indexCursor) IsClosed() bool { return c.closed }

// FDBIndexedRecord wraps a record that was found via an index scan.
// Contains both the index entry used to locate the record and the record itself.
// Matches Java's com.apple.foundationdb.record.provider.foundationdb.FDBIndexedRecord.
type FDBIndexedRecord struct {
	IndexEntry *IndexEntry
	Record     *FDBStoredRecord[proto.Message]
}

// ScanIndexRecords scans a secondary index and fetches the actual records.
// For each index entry, it loads the record by primary key.
// An orphan index entry (pointing to a record that no longer exists) raises a
// RecordCoreStorageError — this mirrors Java's scanIndexRecords, whose default
// IndexOrphanBehavior is ERROR (not SKIP), so store corruption surfaces loudly
// instead of returning fewer records.
// Matches Java's FDBRecordStore.scanIndexRecords().
func (store *FDBRecordStore) ScanIndexRecords(
	indexName string,
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*FDBIndexedRecord] {
	index := store.metaData.GetIndex(indexName)
	if index == nil {
		return &errorCursor[*FDBIndexedRecord]{
			err: &IndexNotFoundError{IndexName: indexName},
		}
	}

	if scanProperties.ExecuteProperties.ScanState == nil {
		// Record loads charge the byte budget of the scan that found them.
		scanProperties.ExecuteProperties.ScanState = NewScanLimiterState()
	}
	indexCursor := store.ScanIndex(index, scanRange, continuation, scanProperties)
	loader := &indexRecordLoader{store: store, scanState: scanProperties.ExecuteProperties.ScanState}
	return MapPipelined(indexCursor, loader.load, store.GetPipelineSize(PipelineOperationIndexToRecord))
}

// indexRecordLoader loads the record of each index entry, applying its
// IndexOrphanBehavior to an entry whose record no longer exists.
type indexRecordLoader struct {
	store     *FDBRecordStore
	scanState *ScanLimiterState
	orphan    IndexOrphanBehavior
}

func (c *indexRecordLoader) load(entry *IndexEntry) PendingRead[*FDBIndexedRecord] {
	pk := entry.PrimaryKey()
	return &indexRecordLoad{loader: c, pending: c.store.LoadRecordAsync(pk, c.scanState), entry: entry, primaryKey: pk}
}

type indexRecordLoad struct {
	loader     *indexRecordLoader
	pending    PendingRead[*FDBStoredRecord[proto.Message]] // nil after completion
	entry      *IndexEntry
	primaryKey tuple.Tuple
	record     *FDBIndexedRecord
	err        error
}

func (l *indexRecordLoad) Get() (*FDBIndexedRecord, error) {
	if l.pending != nil {
		record, err := l.pending.Get()
		indexed, err := l.loader.finish(l.entry, l.primaryKey, record, err)
		*l = indexRecordLoad{record: indexed, err: err}
	}
	return l.record, l.err
}

func (l *indexRecordLoad) IsReady() bool { return l.pending == nil || l.pending.IsReady() }

func (c *indexRecordLoader) finish(entry *IndexEntry, pk tuple.Tuple, rec *FDBStoredRecord[proto.Message], err error) (*FDBIndexedRecord, error) {
	if err != nil {
		return nil, fmt.Errorf("load record for index entry %v: %w", pk, err)
	}
	if rec == nil {
		// ScanIndexRecords keeps Java's ERROR default, which the index-from-index
		// rebuild (IndexingByIndex) relies on to abort rather than drop the row.
		return c.store.handleOrphanEntry(entry, pk, c.orphan, false)
	}

	return &FDBIndexedRecord{
		IndexEntry: entry,
		Record:     rec,
	}, nil
}
