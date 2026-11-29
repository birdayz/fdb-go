// Portions derived from FoundationDB Record Layer (VectorIndexMaintainer.java,
// IndexEntry.java, ListCursor.java, StandardIndexMaintainer.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Copyright 2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"context"
	"encoding/binary"
	"fmt"

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/tuplefast"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// vectorSearchCursor is a cursor over vector search results that supports
// continuation tokens matching Java's VectorIndexScanContinuation protobuf.
//
// Java's approach: serialize ALL remaining result entries into the continuation.
// On resume, deserialize and replay from the saved list (no re-search needed).
// This matches VectorIndexMaintainer.java lines 182-197 (resume) and 516-528 (create).
type vectorSearchCursor struct {
	entries    []*recordlayer.IndexEntry
	allEntries []*recordlayer.IndexEntry // all entries for continuation encoding
	pos        int
	closed     bool
}

// newVectorSearchCursor creates a vector search cursor from search results.
// If continuation is non-nil, it is parsed as a VectorIndexScanContinuation
// protobuf (Java format). On resume, results are replayed from the continuation
// rather than re-searching. prefix is threaded through so resumed entries
// reconstruct the same pinned primary key as fresh ones.
//
// A continuation that fails to parse is an error, never a fresh restart: Java's
// VectorIndexMaintainer.Continuation.fromBytes throws
// RecordCoreException("error parsing continuation") and a silent restart would
// re-emit rows the caller already consumed.
func (m *vectorIndexMaintainer) newVectorSearchCursor(entries []*recordlayer.IndexEntry, continuation []byte, prefix tuple.Tuple) (*vectorSearchCursor, error) {
	if len(continuation) > 0 {
		// Resume from continuation: parse the proto and replay saved entries.
		resumed, innerPos, err := m.parseVectorScanContinuation(continuation, prefix)
		if err != nil {
			return nil, err
		}
		return &vectorSearchCursor{
			entries:    resumed,
			allEntries: resumed,
			pos:        innerPos,
		}, nil
	}
	return &vectorSearchCursor{
		entries:    entries,
		allEntries: entries,
		pos:        0,
	}, nil
}

func (c *vectorSearchCursor) OnNext(ctx context.Context) (recordlayer.RecordCursorResult[*recordlayer.IndexEntry], error) {
	// Honor a statement deadline / cancellation while emitting (RFC-106a). The
	// kNN search itself is bounded by k/efSearch, so this only guards the emit
	// loop; per-search cost is bounded by construction, not by a scan limit.
	if err := ctx.Err(); err != nil {
		return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, err
	}
	if c.closed || c.pos >= len(c.entries) {
		return recordlayer.NewResultNoNext[*recordlayer.IndexEntry](recordlayer.SourceExhausted, &recordlayer.EndContinuation{}), nil
	}
	entry := c.entries[c.pos]
	c.pos++

	// Encode continuation matching Java's Continuation class.
	// Includes ALL entries (for replay on resume) + inner position.
	cont := encodeVectorScanContinuation(c.allEntries, c.pos)
	return recordlayer.NewResultWithValue(entry, recordlayer.NewBytesContinuation(cont)), nil
}

func (c *vectorSearchCursor) Close() error {
	c.closed = true
	return nil
}

func (c *vectorSearchCursor) IsClosed() bool { return c.closed }

// encodeVectorScanContinuation creates a VectorIndexScanContinuation protobuf.
// Matches Java's Continuation.toByteString() which serializes all entries +
// the inner ListCursor continuation.
func encodeVectorScanContinuation(entries []*recordlayer.IndexEntry, innerPos int) []byte {
	contProto := &cursorpb.VectorIndexScanContinuation{}
	for _, e := range entries {
		contProto.IndexEntries = append(contProto.IndexEntries,
			&cursorpb.VectorIndexScanContinuation_IndexEntry{
				Key:   e.Key.Pack(),
				Value: e.Value.Pack(),
			})
	}
	// Inner continuation: Java's ListCursor.Continuation.toBytes() is
	// ByteBuffer.allocate(Integer.BYTES).putInt(nextPosition) — a 4-byte
	// big-endian int, NOT a packed tuple. Wire compat with Java requires the
	// exact same encoding.
	inner := make([]byte, 4)
	binary.BigEndian.PutUint32(inner, uint32(innerPos))
	contProto.InnerContinuation = inner

	data, err := contProto.MarshalVT()
	if err != nil {
		return nil
	}
	return data
}

// parseVectorScanContinuation parses a VectorIndexScanContinuation protobuf.
// Returns the saved entries and the inner cursor position.
//
// A continuation that fails to parse is an error, never a fresh restart:
// Java's VectorIndexMaintainer.Continuation.fromBytes throws
// RecordCoreException("error parsing continuation"), and corrupt entry keys /
// inner positions fail Tuple.fromBytes / ByteBuffer.getInt inside
// scanSinglePartition — a silent restart would re-emit rows the caller
// already consumed.
//
// Resumed entries are reconstructed to be INDISTINGUISHABLE from fresh ones:
// Index and the pinned full primary key are restored —
// derived from the persisted key via entryFullPK — so IndexEntry.PrimaryKey()
// returns the correct key on a resumed page instead of an empty tuple (which
// would fetch the wrong record / skip the remaining nearest rows).
func (m *vectorIndexMaintainer) parseVectorScanContinuation(data []byte, prefix tuple.Tuple) ([]*recordlayer.IndexEntry, int, error) {
	var contProto cursorpb.VectorIndexScanContinuation
	if err := recordlayer.UnmarshalVTAsJava(&contProto, data); err != nil {
		return nil, 0, &recordlayer.ContinuationParseError{RawBytes: data, Cause: err}
	}

	entries := make([]*recordlayer.IndexEntry, 0, len(contProto.IndexEntries))
	for i, ie := range contProto.IndexEntries {
		key, err := tuplefast.Unpack(ie.GetKey())
		if err != nil {
			return nil, 0, fmt.Errorf("VECTOR index %q continuation: entry %d key: %w", m.Index().Name, i, err)
		}
		value, err := tuplefast.Unpack(ie.GetValue())
		if err != nil {
			return nil, 0, fmt.Errorf("VECTOR index %q continuation: entry %d value: %w", m.Index().Name, i, err)
		}
		entries = append(entries, recordlayer.NewIndexEntry(m.Index(), key, value, m.entryFullPK(key, prefix)))
	}

	// Inner continuation: Java's ListCursor reads it via
	// ByteBuffer.wrap(continuation).getInt() — a 4-byte big-endian int; fewer
	// than 4 bytes throws BufferUnderflowException. Same strictness here.
	inner := contProto.GetInnerContinuation()
	if len(inner) < 4 {
		return nil, 0, fmt.Errorf("VECTOR index %q continuation: inner position has %d bytes, need 4", m.Index().Name, len(inner))
	}
	innerPos := int(int32(binary.BigEndian.Uint32(inner[:4])))
	if innerPos < 0 {
		return nil, 0, fmt.Errorf("VECTOR index %q continuation: negative inner position %d", m.Index().Name, innerPos)
	}

	return entries, innerPos, nil
}

// vectorMultiPartitionCursor fans a BY_DISTANCE scan out over all distinct
// partitions whose full partition prefix begins with partialPrefix, running one
// HNSW kNN search per partition and concatenating each partition's top-k. Ports
// Java's VectorIndexMaintainer.scan flatMapPipelined(prefixSkipScan,
// scanSinglePartition) for the partial-partition-prefix case (RFC-046).
//
// SQL semantics: ROW_NUMBER() OVER (PARTITION BY <keys> ...) <= k selects the
// top-k PER partition, so the union across partitions is intentionally unbounded
// — there is no global top-k re-merge. An outer SQL LIMIT, if present, rides in
// scanProperties.ExecuteProperties.ReturnedRowLimit and caps the TOTAL rows
// across partitions (Java's final skipThenLimit) — a quantity distinct from the
// per-partition k.
//
// Continuation is full cross-partition (Java-aligned): each delivered row emits
// FlatMapContinuation{OuterContinuation: pack(currentPrefix), InnerContinuation:
// <per-partition VectorIndexScanContinuation>}. On resume the saved partition is
// re-read first (its inner continuation replays the saved entries), then the
// skip-scan advances to the next distinct partition.
type vectorMultiPartitionCursor struct {
	m *vectorIndexMaintainer
	// scanProps carries the caller.s isolation to every partition this cursor
	// visits. Held as PROPERTIES, not as an already-resolved transaction:
	// resolving at construction would touch the store before the continuation
	// is even validated, and Java resolves inside scanSinglePartition — per
	// partition, at the point of the read — for the same reason.
	scanProps     recordlayer.ScanProperties
	queryVector   []float64
	k             int
	opts          recordlayer.VectorIndexScanOptions
	partialPrefix tuple.Tuple // the bound equality prefix (may be empty)
	partitionSize int

	// nextPartitionStart is the FDB key at/after which to look for the next
	// distinct partition prefix; rangeEnd bounds the skip-scan to partitions
	// under partialPrefix.
	nextPartitionStart fdb.Key
	rangeEnd           fdb.Key

	currentCursor *vectorSearchCursor
	currentPrefix tuple.Tuple
	// pendingInner seeds the first resumed partition's inner continuation.
	pendingInner []byte

	globalLimit      int
	totalDelivered   int
	lastContinuation []byte
	// errLatch pins a continuation-parse failure: once set, every OnNext
	// returns it, so a retried OnNext can never fall through to a fresh
	// search that would silently re-emit already-delivered rows.
	errLatch  error
	exhausted bool
	closed    bool
}

// newVectorMultiPartitionCursor builds the fan-out cursor and, when resuming,
// seeds the skip-scan to re-read the saved partition first.
func (m *vectorIndexMaintainer) newVectorMultiPartitionCursor(
	partialPrefix tuple.Tuple,
	queryVector []float64,
	k int,
	opts recordlayer.VectorIndexScanOptions,
	partitionSize int,
	continuation []byte,
	scanProperties recordlayer.ScanProperties,
) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	// Validate the query-vector dimension up front, before any partition is
	// matched. searchOnePartition checks this too, but only per matched
	// partition — so without this an invalid-length vector over a partial prefix
	// that matches NO partitions would return SourceExhausted instead of the
	// dimension error, unlike the full-prefix/unpartitioned paths which validate
	// before touching graph contents. Validate once here for
	// consistent input validation regardless of how many partitions match.
	if dims := m.numDimensions(); len(queryVector) != dims {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR index %q expects %d dimensions, but query vector has %d",
			m.Index().Name, dims, len(queryVector)))
	}

	// Enumeration subspace: partitions under partialPrefix (whole index if empty).
	base := m.getSubspaceForPrefix(partialPrefix)
	end, err := fdb.Strinc(base.Bytes())
	if err != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR index %q multi-partition scan: %w", m.Index().Name, err))
	}

	c := &vectorMultiPartitionCursor{
		m:                  m,
		scanProps:          scanProperties,
		queryVector:        queryVector,
		k:                  k,
		opts:               opts,
		partialPrefix:      partialPrefix,
		partitionSize:      partitionSize,
		nextPartitionStart: fdb.Key(base.Bytes()),
		rangeEnd:           fdb.Key(end),
	}
	if scanProperties.ExecuteProperties.ReturnedRowLimit > 0 {
		c.globalLimit = scanProperties.ExecuteProperties.ReturnedRowLimit
	}

	// Resume: unpack the outer prefix and seed the skip-scan to re-read that
	// partition first (inclusive start), replaying its inner continuation. The
	// findNextPartition read then returns resumePrefix and advances past it, so
	// the next partition follows once the resumed one drains.
	//
	// A continuation that fails to parse is an error, never a fresh restart:
	// the Java analog (RecordCursor.flatMapPipelined over the partition
	// skip-scan) throws RecordCoreException("error parsing continuation"), and
	// a silent restart would re-emit rows the caller already consumed.
	if len(continuation) > 0 {
		var fm cursorpb.FlatMapContinuation
		if uerr := recordlayer.UnmarshalVTAsJava(&fm, continuation); uerr != nil {
			return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](&recordlayer.ContinuationParseError{RawBytes: continuation, Cause: uerr})
		}
		// OuterContinuation absent is a well-formed shape (Java flatMapPipelined:
		// no outer continuation → outer restarts from the beginning); this
		// cursor's own emitter always sets it, so only the corrupt-payload
		// cases below are reachable from Go-produced tokens.
		if fm.OuterContinuation != nil {
			resumePrefix, perr := tuplefast.Unpack(fm.OuterContinuation)
			if perr != nil {
				return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR index %q multi-partition continuation: outer prefix: %w", m.Index().Name, perr))
			}
			c.nextPartitionStart = fdb.Key(m.getSubspaceForPrefix(resumePrefix).Bytes())
			c.pendingInner = fm.InnerContinuation
		}
	}
	return c
}

func (c *vectorMultiPartitionCursor) OnNext(ctx context.Context) (recordlayer.RecordCursorResult[*recordlayer.IndexEntry], error) {
	if c.errLatch != nil {
		return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, c.errLatch
	}
	for {
		if err := ctx.Err(); err != nil {
			return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, err
		}
		// Global row limit (outer SQL LIMIT) across all partitions. Return the
		// last emitted continuation (a valid mid-stream resume point), never an
		// end continuation (ReturnLimitReached must not be end).
		if c.globalLimit > 0 && c.totalDelivered >= c.globalLimit {
			cont := c.lastContinuation
			if len(cont) == 0 {
				cont = []byte{}
			}
			return recordlayer.NewResultNoNext[*recordlayer.IndexEntry](recordlayer.ReturnLimitReached, recordlayer.NewBytesContinuation(cont)), nil
		}

		// Drain the current partition's cursor.
		if c.currentCursor != nil {
			res, err := c.currentCursor.OnNext(ctx)
			if err != nil {
				return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, err
			}
			if res.HasNext() {
				c.totalDelivered++
				cont, werr := c.wrapContinuation(res.GetContinuation())
				if werr != nil {
					return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, werr
				}
				c.lastContinuation = cont
				return recordlayer.NewResultWithValue(res.GetValue(), recordlayer.NewBytesContinuation(cont)), nil
			}
			_ = c.currentCursor.Close()
			c.currentCursor = nil
		}

		if c.exhausted {
			return recordlayer.NewResultNoNext[*recordlayer.IndexEntry](recordlayer.SourceExhausted, &recordlayer.EndContinuation{}), nil
		}

		// Advance to the next distinct partition.
		fullPrefix, found, err := c.findNextPartition()
		if err != nil {
			return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, err
		}
		if !found {
			c.exhausted = true
			return recordlayer.NewResultNoNext[*recordlayer.IndexEntry](recordlayer.SourceExhausted, &recordlayer.EndContinuation{}), nil
		}
		c.currentPrefix = fullPrefix

		var entries []*recordlayer.IndexEntry
		var inner []byte
		// len() > 0, not != nil: an empty-but-non-nil InnerContinuation would pass
		// a nil check, make newVectorSearchCursor take the fresh path with nil
		// entries, and silently skip the resumed partition.
		if len(c.pendingInner) > 0 {
			// Resumed partition: replay from the saved inner continuation; no
			// fresh HNSW search needed (matches Java's replay-from-continuation).
			inner = c.pendingInner
			c.pendingInner = nil
		} else {
			entries, err = c.m.searchOnePartition(c.m.ReadTransaction(c.scanProps), fullPrefix, c.queryVector, c.k, c.opts)
			if err != nil {
				return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, err
			}
		}
		cursor, cerr := c.m.newVectorSearchCursor(entries, inner, fullPrefix)
		if cerr != nil {
			// Corrupt per-partition inner continuation. Latch the error so every
			// subsequent OnNext fails the same way instead of falling through to
			// a fresh search on retry (which would silently re-emit rows).
			c.errLatch = cerr
			return recordlayer.RecordCursorResult[*recordlayer.IndexEntry]{}, cerr
		}
		c.currentCursor = cursor
	}
}

// wrapContinuation wraps a per-partition continuation in a FlatMapContinuation
// carrying the current full partition prefix as the outer continuation.
//
// Errors are PROPAGATED, never swallowed into a nil result: a nil continuation
// on a HasNext row reads downstream as end-of-scan, so swallowing a marshal
// failure here would silently truncate results (return fewer rows than exist
// with no error) — a silent-data-loss path. In practice neither
// step fails — the inner is a BytesContinuation whose ToBytes is infallible, and
// FlatMapContinuation marshals two []byte fields — but we surface any failure as
// a cursor error rather than a short read.
func (c *vectorMultiPartitionCursor) wrapContinuation(inner recordlayer.RecordCursorContinuation) ([]byte, error) {
	innerBytes, err := inner.ToBytes()
	if err != nil {
		return nil, fmt.Errorf("VECTOR index %q multi-partition continuation: inner: %w", c.m.Index().Name, err)
	}
	fm := &cursorpb.FlatMapContinuation{
		OuterContinuation: c.currentPrefix.Pack(),
		InnerContinuation: innerBytes,
	}
	data, err := fm.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("VECTOR index %q multi-partition continuation: marshal: %w", c.m.Index().Name, err)
	}
	return data, nil
}

// findNextPartition reads one key at/after nextPartitionStart within the
// partialPrefix range, extracts the first partitionSize tuple elements as the
// next distinct full partition prefix, and advances nextPartitionStart past that
// partition's entire subspace. Mirrors Java's nextPrefixTuple / the multidim
// prefixSkipScanCursor.findNextPrefix.
func (c *vectorMultiPartitionCursor) findNextPartition() (tuple.Tuple, bool, error) {
	rng := fdb.KeyRange{Begin: c.nextPartitionStart, End: c.rangeEnd}
	kvs, err := c.m.Transaction().GetRange(rng, fdb.RangeOptions{Limit: 1}).GetSliceWithError()
	if err != nil {
		return nil, false, fmt.Errorf("VECTOR index %q multi-partition skip-scan: %w", c.m.Index().Name, err)
	}
	if len(kvs) == 0 {
		return nil, false, nil
	}

	t, err := tuplefast.SubspaceUnpack(kvs[0].Key, len(c.m.hnswSubspace.Bytes()))
	if err != nil {
		return nil, false, fmt.Errorf("VECTOR index %q multi-partition skip-scan: unpack key: %w", c.m.Index().Name, err)
	}
	// A key under the HNSW subspace with fewer than partitionSize leading
	// elements is malformed — surface it as an error rather than silently
	// terminating the fan-out (which would skip every partition after it).
	// The write path always writes full partition prefixes, so this never fires
	// in practice.
	if len(t) < c.partitionSize {
		return nil, false, fmt.Errorf("VECTOR index %q multi-partition skip-scan: key has %d tuple elements, need partition prefix of %d",
			c.m.Index().Name, len(t), c.partitionSize)
	}
	prefix := make(tuple.Tuple, c.partitionSize)
	copy(prefix, t[:c.partitionSize])

	// Advance nextPartitionStart past this partition's entire subspace.
	prefixEnd, err := fdb.Strinc(c.m.getSubspaceForPrefix(prefix).Bytes())
	if err != nil {
		return nil, false, fmt.Errorf("VECTOR index %q multi-partition skip-scan: %w", c.m.Index().Name, err)
	}
	c.nextPartitionStart = fdb.Key(prefixEnd)
	return prefix, true, nil
}

func (c *vectorMultiPartitionCursor) Close() error {
	c.closed = true
	if c.currentCursor != nil {
		return c.currentCursor.Close()
	}
	return nil
}

func (c *vectorMultiPartitionCursor) IsClosed() bool { return c.closed }

// SearchKNN performs a k-nearest-neighbor search on the HNSW graph.
// prefix scopes the search to a specific prefix partition (nil for no prefix).
// Returns results sorted by distance (closest first).
//
// SNAPSHOT deliberately, and this is NOT the query leaf: SearchKNN is the
// direct store-level API (FDBRecordStore.SearchVectorIndex), reached by chaos
// verification and diagnostics rather than by a plan, and it carries no
// ScanProperties to derive an isolation from. The executor's leaf is
// ScanByDistance, which resolves isolation through Context().ReadTransaction
// like every other leaf. Giving this diagnostic path conflict ranges would
// make a verification pass contend with the workload it is verifying. If this
// API ever becomes reachable from a plan it must take ScanProperties and route
// through readTx — the exhaustiveness gate in the isolation test is what
// forces that conversation.
//
// The HNSW graph stores trimmed primary keys (via TrimPrimaryKey). This method
// reconstructs full primary keys using getEntryPrimaryKey so callers can use
// them directly with LoadRecord.
func (m *vectorIndexMaintainer) SearchKNN(prefix tuple.Tuple, queryVector []float64, k, efSearch int) ([]recordlayer.VectorSearchResult, error) {
	// Read-lock the partition a write to it write-locks, as Java's
	// VectorIndexMaintainer.scan does (LockIdentifier(partitionSubspace)).
	lockKey := string(m.getSubspaceForPrefix(prefix).Bytes())
	m.Store().AcquireReadLock(lockKey)
	defer m.Store().ReleaseReadLock(lockKey)

	if m.engine == VectorEngineGuardiann {
		results, err := m.searchGuardiann(m.Transaction().Snapshot(), prefix, queryVector, k, recordlayer.VectorIndexScanOptions{EfSearch: positiveEfSearch(efSearch)})
		if err != nil {
			return nil, err
		}
		out := make([]recordlayer.VectorSearchResult, len(results))
		for i, r := range results {
			key := append(append(tuple.Tuple{}, prefix...), r.primaryKey...)
			out[i] = recordlayer.VectorSearchResult{PrimaryKey: m.entryFullPK(key, prefix), Distance: r.distance}
		}
		return out, nil
	}
	// Guard: query vector dimension must match the index's configured dimensions.
	if len(queryVector) != m.hnswConfig.NumDimensions {
		return nil, fmt.Errorf("VECTOR index %q expects %d dimensions, but query vector has %d",
			m.Index().Name, m.hnswConfig.NumDimensions, len(queryVector))
	}
	// Guard: if index has a prefix (KWV splitPoint > 0), caller MUST provide one.
	// Searching without a prefix on a grouped index returns empty (queries the
	// base subspace which has no data), silently producing wrong results.
	if len(prefix) == 0 && m.root.SplitPoint() > 0 {
		return nil, fmt.Errorf("VECTOR index %q is prefix-partitioned (splitPoint=%d): "+
			"use SearchVectorIndexWithPrefix to provide a prefix", m.Index().Name, m.root.SplitPoint())
	}
	storage := m.getStorageForPrefix(prefix)
	graph := newHNSWGraph(storage, m.hnswConfig)

	results, err := graph.Search(m.Transaction().Snapshot(), queryVector, k, recordlayer.HNSWEfSearch(positiveEfSearch(efSearch), k))
	if err != nil {
		return nil, err
	}

	vResults := make([]recordlayer.VectorSearchResult, len(results))
	for i, r := range results {
		// Reconstruct full PK from the trimmed PK stored in HNSW.
		// When primaryKeyComponentPositions is set (PK overlaps index expression),
		// some PK components are in the prefix (index key) and need reconstruction.
		// Otherwise, the PK in HNSW is already the full PK.
		var fullPK tuple.Tuple
		if m.Index().HasPrimaryKeyComponentPositions() {
			entryKey := make(tuple.Tuple, 0, len(prefix)+len(r.PrimaryKey))
			entryKey = append(entryKey, prefix...)
			entryKey = append(entryKey, r.PrimaryKey...)
			fullPK = m.Index().EntryPrimaryKey(entryKey)
		} else {
			fullPK = r.PrimaryKey
		}

		vResults[i] = recordlayer.VectorSearchResult{
			PrimaryKey: fullPK,
			Distance:   r.Distance,
		}
	}
	return vResults, nil
}
