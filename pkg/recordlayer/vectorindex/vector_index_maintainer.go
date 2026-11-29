// Portions derived from FoundationDB Record Layer (VectorIndexMaintainer.java,
// IndexEntry.java, ListCursor.java, StandardIndexMaintainer.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Copyright 2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"fmt"

	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/proto"
)

// vectorIndexMaintainer maintains a VECTOR index using an HNSW graph.
// Wire-compatible with Java's VectorIndexMaintainer.
//
// Prefix partitioning: when the index uses a KeyWithValueExpression with
// splitPoint > 0 (e.g., KWV(Concat(Field("group"), Field("vec")), 1)),
// each unique prefix (the key portion) gets an independent HNSW graph
// stored under hnswSubspace.Sub(prefix...). This matches Java's behavior
// where grouped key expressions produce per-prefix HNSW graphs.
type vectorIndexMaintainer struct {
	recordlayer.StandardIndexMaintainer
	// root is the index's KeyWithValue root: key columns are the partition
	// prefix, value columns the vector (Java's getKeyWithValueExpression).
	root         *recordlayer.KeyWithValueExpression
	hnswSubspace subspace.Subspace
	hnswConfig   HNSWConfig

	// A GUARDIANN index keeps its own configuration, and its deferred-task
	// counts and merge lock in the index's secondary subspace.
	engine            VectorEngineKind
	guardiannConfig   guardiannConfig
	secondarySubspace subspace.Subspace
	taskCounts        vectorTaskCounts
}

func newVectorIndexMaintainer(
	index *recordlayer.Index,
	indexSubspace, hnswSubspace, secondarySubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	store *recordlayer.FDBRecordStore,
) (*vectorIndexMaintainer, error) {
	// The configuration as Java's parseConfig reads it, Config's checks
	// included: a configuration Java refuses is refused here rather than built
	// with Go's own reading (for example m > mMax, a new node selecting more
	// neighbours than the pruning cap, or efRepair < m).
	root, ok := index.RootExpression.(*recordlayer.KeyWithValueExpression)
	if !ok {
		// Java's getKeyWithValueExpression (VectorIndexMaintainer.java:726-731);
		// the build-time structure check keeps such a root out of built meta-data.
		return nil, &recordlayer.RecordCoreError{Message: "structure of vector index is not supported"}
	}
	engine, err := VectorEngineOf(index)
	if err != nil {
		return nil, err
	}
	if engine == VectorEngineGuardiann {
		gc, err := parseGuardiannConfig(index)
		if err != nil {
			return nil, fmt.Errorf("vector index %q: %w", index.Name, err)
		}
		return &vectorIndexMaintainer{
			StandardIndexMaintainer: *recordlayer.NewStandardIndexMaintainer(recordlayer.IndexMaintainerState{Index: index, IndexSubspace: indexSubspace, Transaction: tx, Store: store}),
			root:                    root,
			hnswSubspace:            hnswSubspace,
			engine:                  engine,
			guardiannConfig:         gc,
			secondarySubspace:       secondarySubspace,
			taskCounts:              newVectorTaskCounts(secondarySubspace),
		}, nil
	}
	config, err := parseHNSWConfig(index)
	if err != nil {
		return nil, fmt.Errorf("vector index %q: %w", index.Name, err)
	}
	return &vectorIndexMaintainer{
		StandardIndexMaintainer: *recordlayer.NewStandardIndexMaintainer(recordlayer.IndexMaintainerState{Index: index, IndexSubspace: indexSubspace, Transaction: tx, Store: store}),
		root:                    root,
		hnswSubspace:            hnswSubspace,
		hnswConfig:              config,
	}, nil
}

// HNSWConfigOf is the HNSW configuration a VECTOR index's options declare, as
// the maintainer reads it (parseHNSWConfig): Java's
// HnswVectorIndexEngine.parseConfig.
func HNSWConfigOf(index *recordlayer.Index) (HNSWConfig, error) { return parseHNSWConfig(index) }

// getSubspaceForPrefix returns the HNSW subspace scoped to the given prefix.
// If the prefix is empty (no grouping), returns the base hnswSubspace.
// Each unique prefix value gets its own independent HNSW graph.
func (m *vectorIndexMaintainer) getSubspaceForPrefix(prefix tuple.Tuple) subspace.Subspace {
	if len(prefix) == 0 {
		return m.hnswSubspace
	}
	// Convert tuple elements to []TupleElement for Sub() variadic call.
	args := make([]tuple.TupleElement, len(prefix))
	for i, v := range prefix {
		args[i] = v
	}
	return m.hnswSubspace.Sub(args...)
}

// numDimensions is the index's vector width under either engine.
func (m *vectorIndexMaintainer) numDimensions() int {
	if m.engine == VectorEngineGuardiann {
		return m.guardiannConfig.numDimensions
	}
	return m.hnswConfig.NumDimensions
}

// getStorageForPrefix returns a fresh hnswStorage for the given prefix
// subspace: its parsed-node cache lives for ONE engine operation, as Java's
// HNSW node caches are created per insert / delete / search. A cache shared
// across operations would let a node a SNAPSHOT search fetched (no read
// conflict) serve a later serializable insert in the same transaction, which
// then commits without the conflict that read owes (RFC-257 WS-D section 1).
// FDB's read-your-writes cache still serves repeated reads in a transaction.
func (m *vectorIndexMaintainer) getStorageForPrefix(prefix tuple.Tuple) *hnswStorage {
	storage := newHNSWStorage(m.getSubspaceForPrefix(prefix), m.hnswConfig)
	storage.env = m.Store().Env()
	storage.timer = m.timer()
	return storage
}

// javaVectorTypeCount is the number of Java's VectorType constants (HALF,
// SINGLE, DOUBLE, RABITQ), the list a vector's type ordinal indexes.
const javaVectorTypeCount = vectorcodec.TypeRaBitQ + 1

// entryVector is Java's updateIndexEntry read (VectorIndexMaintainer.java:
// 357, :395): value column 0 as bytes (Tuple.getBytes), the rest ignored, then
// RealVector.fromBytes. A null column (nil, 0, nil) is not indexed. It returns
// the vector and its VectorType ordinal.
func entryVector(entry recordlayer.EvaluatedIndexEntry) ([]float64, byte, error) {
	value := entry.Value()
	if len(value) == 0 {
		return nil, 0, &recordlayer.IndexOutOfBoundsError{Message: "Index 0 out of bounds for length 0"}
	}
	var b []byte
	switch v := value[0].(type) {
	case nil:
		return nil, 0, nil
	case []byte:
		b = v
	default:
		return nil, 0, &recordlayer.ClassCastError{Message: fmt.Sprintf("vector index value column 0 is %T, not bytes", v)}
	}
	// Empty bytes, which Go's tuple decoder returns as a nil []byte, are not a
	// null column: Java's vectorBytes[0] throws.
	if len(b) == 0 {
		return nil, 0, &recordlayer.IndexOutOfBoundsError{Message: "Index 0 out of bounds for length 0"}
	}
	// VectorType.values().get(ordinal), the ordinal a signed Java byte.
	if ordinal := int8(b[0]); ordinal < 0 || int(ordinal) >= javaVectorTypeCount {
		return nil, 0, &recordlayer.IndexOutOfBoundsError{
			Message: fmt.Sprintf("Index %d out of bounds for length %d", ordinal, javaVectorTypeCount),
		}
	}
	vec, err := deserializeVector(b)
	if err != nil {
		return nil, 0, fmt.Errorf("vector index: undecodable serialized vector: %w", err)
	}
	return vec, b[0], nil
}

// Update handles insert/delete/update for the VECTOR index.
// When the index has a prefix (via KeyWithValueExpression), each unique prefix
// value gets its own independent HNSW graph stored at a separate subspace.
//
// Primary keys are trimmed via Index.TrimPrimaryKey() before storing in the HNSW
// graph, matching Java's VectorIndexMaintainer.updateIndexKeys() which calls
// state.index.trimPrimaryKey(primaryKeyParts) at line 343.
//
// An entry the old and the new record both have (key and value equal, Java's
// IndexEntry.equals) is not applied: Java's VectorIndexMaintainer inherits
// StandardIndexMaintainer.update, which removes those common entries before
// updating (StandardIndexMaintainer.java:215-228, skipUpdateForUnchangedKeys),
// so a save that leaves the vector unchanged makes no graph call. Deleting and
// re-inserting such a node rewired its edges, could move the entry point and
// re-sampled the statistics, where Java's graph is untouched. That holds for a
// save this method applies with both records; two paths still delete and
// re-insert an unchanged node, in both engines: a save queued for a
// WRITE_ONLY_WITH_QUEUE index (SerializePendingWriteQueue sends both entries,
// and the replay deletes then inserts) and a windowed index's delegate, which
// the sliding window calls once with the old record and once with the new.
func (m *vectorIndexMaintainer) Update(oldRecord, newRecord *recordlayer.FDBStoredRecord[proto.Message]) error {
	var entries [2][]recordlayer.EvaluatedIndexEntry
	for i, record := range []*recordlayer.FDBStoredRecord[proto.Message]{oldRecord, newRecord} {
		if record == nil {
			continue
		}
		evaluated, err := m.FilteredIndexEntries(record)
		if err != nil {
			which := "old"
			if i == 1 {
				which = "new"
			}
			return fmt.Errorf("evaluate vector index %q for %s record: %w", m.Index().Name, which, err)
		}
		entries[i] = evaluated
	}
	if oldRecord != nil && newRecord != nil {
		oldEntries, newEntries, err := recordlayer.RemoveCommonEntries(m.Index(), entries[0], entries[1])
		if err != nil {
			return err
		}
		entries[0], entries[1] = oldEntries, newEntries
	}
	for i, list := range entries {
		for _, entry := range list {
			if err := m.applyIndexEntry(entry, i == 0); err != nil {
				return err
			}
		}
	}
	return nil
}

// withPrefixWriteLock runs fn against the prefix's HNSW graph while holding the
// per-prefix write lock — the same scope as Java's
// doWithWriteLock(LockIdentifier(indexSubspace.subspace(prefixKey))). For an
// unprefixed index this is the index subspace itself.
func (m *vectorIndexMaintainer) withPrefixWriteLock(prefix tuple.Tuple, fn func(*hnswGraph) error) error {
	lockKey := string(m.getSubspaceForPrefix(prefix).Bytes())
	m.Store().AcquireWriteLock(lockKey)
	defer m.Store().ReleaseWriteLock(lockKey)
	storage := m.getStorageForPrefix(prefix)
	return fn(newHNSWGraph(storage, m.hnswConfig))
}

// tupleToVector converts tuple elements to a float64 vector, for the Go-only
// SPFresh index; HNSW and GuardiANN read Java's way (entryVector). Returns:
//   - (nil, nil)   for an absent/null vector — an empty tuple or a null component —
//     which the caller skips (matches Java, which skips a null vector field);
//   - (nil, error) for a NON-null but UNDECODABLE vector (bad serialized bytes,
//     non-numeric element), which fails the write rather than leaving the
//     record unindexed.
//   - (vec, nil)   for a valid vector.
//
// Handles both raw bytes (KeyWithValueExpression on a bytes field) and numeric
// tuple elements (expressions on int/float fields).
func tupleToVector(t tuple.Tuple) ([]float64, error) {
	if len(t) == 0 {
		return nil, nil // absent vector — skip
	}
	// Single bytes element: a serialized vector (KeyWithValueExpression(field, 0)
	// on a bytes proto field). A non-null but undecodable payload is an error.
	if len(t) == 1 {
		if b, ok := t[0].([]byte); ok {
			vec, err := deserializeVector(b)
			if err != nil {
				return nil, fmt.Errorf("vector index: undecodable serialized vector: %w", err)
			}
			return vec, nil
		}
	}
	vec := make([]float64, 0, len(t))
	for _, elem := range t {
		switch v := elem.(type) {
		case nil:
			// A null component → treat the whole vector as absent (skip), not a
			// partial/undefined vector. Matches Java's null-vector handling.
			return nil, nil
		case []byte:
			deserialized, err := deserializeVector(v)
			if err != nil {
				return nil, fmt.Errorf("vector index: undecodable serialized vector element: %w", err)
			}
			vec = append(vec, deserialized...)
		case float64:
			vec = append(vec, v)
		case float32:
			vec = append(vec, float64(v))
		case int64:
			vec = append(vec, float64(v))
		case int:
			vec = append(vec, float64(v))
		default:
			return nil, fmt.Errorf("vector index: non-numeric element %T in vector key", elem)
		}
	}
	return vec, nil
}

// UpdateWhileWriteOnly handles updates during WRITE_ONLY state as Update does:
// Java's vector index is idempotent (StandardIndexMaintainer.isIdempotent), so
// a write-only save updates the graph directly, and a build that later meets
// the indexed record finds its node present and leaves it (hnswGraph.Insert).
func (m *vectorIndexMaintainer) UpdateWhileWriteOnly(oldRecord, newRecord *recordlayer.FDBStoredRecord[proto.Message]) error {
	return m.Update(oldRecord, newRecord)
}

// Scan rejects the TupleRange-based scan API for VECTOR indexes.
// Matches Java's VectorIndexMaintainer.scan(IndexScanType, TupleRange, ...) which
// throws IllegalStateException("index maintainer does not support this scan api").
// Use ScanByDistance for kNN search, or SearchKNN for direct results.
func (m *vectorIndexMaintainer) Scan(
	scanRange recordlayer.TupleRange,
	continuation []byte,
	scanProperties recordlayer.ScanProperties,
) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR index %q does not support TupleRange scan; use ScanVectorIndex with BY_DISTANCE", m.Index().Name))
}

// ScanByDistance performs a kNN search and returns results as a cursor of IndexEntry.
// Each IndexEntry has Key = primaryKey and Value = tuple{distance}.
// Matches Java's VectorIndexMaintainer.scan(VectorIndexScanBounds, ...) which
// returns a ListCursor of IndexEntry from kNearestNeighborsSearch.
//
// For prefix-partitioned indexes, the prefix is encoded as additional elements
// at the end of TupleRange.Low (after the query vector bytes).
func (m *vectorIndexMaintainer) ScanByDistance(
	scanRange recordlayer.TupleRange,
	continuation []byte,
	scanProperties recordlayer.ScanProperties,
) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	// Extract BY_DISTANCE scan parameters from TupleRange.
	// Convention: Low = tuple{queryVectorBytes, prefix...} (serialized vector as []byte, followed by optional prefix elements),
	//             High = tuple{k, efSearch} (int64 values).
	if scanRange.Low == nil || len(scanRange.Low) < 1 {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR BY_DISTANCE scan requires query vector in TupleRange.Low"))
	}

	vecBytes, ok := scanRange.Low[0].([]byte)
	if !ok {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR BY_DISTANCE scan: TupleRange.Low[0] must be []byte (serialized query vector)"))
	}

	queryVector, err := deserializeVector(vecBytes)
	if err != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("VECTOR BY_DISTANCE scan: invalid query vector: %w", err))
	}

	// Extract optional prefix from remaining Low elements.
	var prefix tuple.Tuple
	if len(scanRange.Low) > 1 {
		prefix = tuple.Tuple(scanRange.Low[1:])
	}

	k := 10 // default
	efSearch := 0
	if scanRange.High != nil {
		if len(scanRange.High) >= 1 {
			if kVal, ok := asInt64(scanRange.High[0]); ok && kVal > 0 {
				k = int(kVal)
			}
		}
		if len(scanRange.High) >= 2 {
			if efVal, ok := asInt64(scanRange.High[1]); ok && efVal > 0 {
				efSearch = int(efVal)
			}
		}
	}

	// Multi-partition fan-out (partial prefix) is dispatched inside
	// ScanVectorIndex — the shared chokepoint for both this entry point
	// and ScanVectorIndexWithPrefix — so it is not branched here.
	return m.ScanVectorIndex(prefix, queryVector, k, recordlayer.VectorIndexScanOptions{EfSearch: positiveEfSearch(efSearch)}, continuation, scanProperties)
}

// partitionSize returns the number of leading partition (key) columns of the
// vector index, the KeyWithValueExpression split point. Mirrors Java's
// prefixSize = getKeyWithValueExpression(rootExpression).getSplitPoint().
func (m *vectorIndexMaintainer) partitionSize() int {
	return m.root.SplitPoint()
}

// ScanVectorIndex performs the actual kNN search and returns a cursor.
// prefix scopes the search to a specific prefix partition (nil for no prefix).
//
// Each IndexEntry matches Java's VectorIndexMaintainer.toIndexEntry():
//   - Key = (prefix..., trimmedPK...) — prefix prepended to the PK from HNSW
//   - Value = (vectorRawBytes) or (nil) — the vector data, or nil for RaBitQ
//
// Supports continuation-based pagination via VectorIndexScanContinuation protobuf,
// matching Java's continuation format.
func (m *vectorIndexMaintainer) ScanVectorIndex(
	prefix tuple.Tuple,
	queryVector []float64,
	k int,
	opts recordlayer.VectorIndexScanOptions,
	continuation []byte,
	scanProperties recordlayer.ScanProperties,
) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	// Multi-partition fan-out: when the index is partitioned (splitPoint > 0) but
	// the bound prefix is shorter than the full partition prefix, scan every
	// matching partition (prefix skip-scan + per-partition HNSW search), matching
	// Java's VectorIndexMaintainer.scan flatMapPipelined(prefixSkipScan,
	// scanSinglePartition) (RFC-046). Sited at this chokepoint so BOTH entry
	// points — ScanByDistance (executor) and ScanVectorIndexWithPrefix (direct
	// API) — fan out on a partial prefix instead of scanning one wrong subspace.
	if pSize := m.partitionSize(); pSize > 0 && len(prefix) < pSize {
		return m.newVectorMultiPartitionCursor(prefix, queryVector, k, opts, pSize, continuation, scanProperties)
	}

	// A continuation carries the whole materialized page: Java's
	// scanSinglePartition replays it with no search and no lock, so a resumed
	// scan reads nothing of the graph.
	var entries []*recordlayer.IndexEntry
	if len(continuation) == 0 {
		var err error
		if entries, err = m.searchOnePartition(m.ReadTransaction(scanProperties), prefix, queryVector, k, opts); err != nil {
			return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](err)
		}
	}
	cursor, err := m.newVectorSearchCursor(entries, continuation, prefix)
	if err != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](err)
	}
	return cursor
}

// searchOnePartition runs one HNSW kNN search for the single partition
// identified by the FULL partition prefix (nil/empty for an unpartitioned
// index) and returns the top-k entries in Java's toIndexEntry layout
// (Key = prefix...+trimmedPK, Value = vector bytes or nil). It is both the body of the
// single-partition scan and the per-partition inner of the multi-partition
// fan-out (RFC-046). Mirrors Java's VectorIndexMaintainer.kNearestNeighborSearch
// + toIndexEntry.
func (m *vectorIndexMaintainer) searchOnePartition(readTx fdb.ReadTransaction, prefix tuple.Tuple, queryVector []float64, k int, opts recordlayer.VectorIndexScanOptions) ([]*recordlayer.IndexEntry, error) {
	// Java's scan read-locks LockIdentifier(partitionSubspace), the key a
	// write to this partition write-locks (withPrefixWriteLock). The lock
	// covers the search that materializes the page, not the cursor's life
	// (RFC-257 WS-D section 1, declared in DIVERGENCES).
	lockKey := string(m.getSubspaceForPrefix(prefix).Bytes())
	m.Store().AcquireReadLock(lockKey)
	defer m.Store().ReleaseReadLock(lockKey)
	if m.engine == VectorEngineGuardiann {
		results, err := m.searchGuardiann(readTx, prefix, queryVector, k, opts)
		if err != nil {
			return nil, err
		}
		entries := make([]*recordlayer.IndexEntry, len(results))
		for i, r := range results {
			key := append(append(tuple.Tuple{}, prefix...), r.primaryKey...)
			value := tuple.Tuple{nil}
			if opts.ReturnVectors != nil && *opts.ReturnVectors || opts.ReturnVectors == nil && !m.guardiannConfig.useRaBitQ {
				value[0] = r.vector.encode()
			}
			entries[i] = recordlayer.NewIndexEntry(m.Index(), key, value, m.entryFullPK(key, prefix))
		}
		return entries, nil
	}
	if len(queryVector) != m.hnswConfig.NumDimensions {
		return nil, fmt.Errorf("VECTOR index %q expects %d dimensions, but query vector has %d",
			m.Index().Name, m.hnswConfig.NumDimensions, len(queryVector))
	}
	storage := m.getStorageForPrefix(prefix)
	graph := newHNSWGraph(storage, m.hnswConfig)

	includeVectors := m.hnswConfig.Quantizer == nil
	if opts.ReturnVectors != nil {
		includeVectors = *opts.ReturnVectors
	}
	results, err := graph.searchWithVectors(readTx, queryVector, k, recordlayer.HNSWEfSearch(opts.EfSearch, k), includeVectors)
	if err != nil {
		return nil, err
	}

	// Convert to IndexEntry slice matching Java's toIndexEntry() format:
	// Key = (prefix..., trimmedPK...), Value = (vectorRawData | nil)
	entries := make([]*recordlayer.IndexEntry, len(results))
	for i, r := range results {
		// Build key: prepend prefix to the PK (which is already trimmed in HNSW).
		key := make(tuple.Tuple, 0, len(prefix)+len(r.PrimaryKey))
		key = append(key, prefix...)
		key = append(key, r.PrimaryKey...)

		value := tuple.Tuple{nil}
		if includeVectors {
			value[0] = r.Vector
		}

		entries[i] = recordlayer.NewIndexEntry(m.Index(), key, value, m.entryFullPK(key, prefix))
	}
	return entries, nil
}

// entryFullPK reconstructs and pins the full primary key for a vector index
// entry from its key alone. IndexEntry.PrimaryKey()'s default getEntryPrimaryKey
// assumes the value-index key layout (indexValues[colSize] + pk) and mis-extracts
// a vector entry's key (prefix + trimmedPK), so the PK must be set explicitly.
//
// Deriving from the key (not the HNSW search result) is what lets RESUMED entries
// — reconstructed from a continuation with no record in hand — pin the same PK as
// fresh entries. key == (prefix..., trimmedPK...), so the
// non-component-positions PK is the key with the partition prefix stripped, which
// equals the fresh path's hnswSearchResult.PrimaryKey.
func (m *vectorIndexMaintainer) entryFullPK(key, prefix tuple.Tuple) tuple.Tuple {
	if m.Index().HasPrimaryKeyComponentPositions() {
		return m.Index().EntryPrimaryKey(key)
	}
	if len(prefix) <= len(key) {
		return key[len(prefix):]
	}
	return key
}

// DeleteWhere clears all HNSW graph data at or BELOW the given prefix.
// An empty prefix clears every graph in the index.
//
// The range clear is the whole point, and clearing the prefix's own graph is
// not enough. A grouped vector index keyed by (zone, category) stores each
// group at hnswSubspace.Sub(zone, category), so a delete-where on (zone) has to
// take every category under it. Clearing only the graph AT (zone) left those
// descendants behind: their records were deleted while their HNSW nodes stayed
// queryable, so a search returned primary keys that no longer resolve.
//
// Matches Java, which reaches StandardIndexMaintainer.deleteWhere through
// VectorIndexMaintainer.deleteWhere and clears
// Range.startsWith(indexSubspace.pack(prefix)) — everything under the packed
// prefix, descendants included.
//
// The prefix bound is the inherited CanDeleteWhere: a KeyWithValue's column
// size is its split point, the bound Java's canDeleteWhere (:358-363) adds.
func (m *vectorIndexMaintainer) DeleteWhere(prefix tuple.Tuple) error {
	// Backstop for direct callers — Java's Verify.verify inside deleteWhere
	// (:366-369). DeleteRecordsWhere asks CanDeleteWhere before it clears.
	if err := m.CanDeleteWhere(prefix); err != nil {
		return err
	}
	sub := m.getSubspaceForPrefix(prefix)
	pr, err := fdb.PrefixRange(sub.Bytes())
	if err != nil {
		return fmt.Errorf("vector index %q: DeleteWhere PrefixRange(%x): %w", m.Index().Name, sub.Bytes(), err)
	}
	m.Transaction().ClearRange(pr)
	if m.engine == VectorEngineGuardiann {
		if err := m.taskCounts.clearPrefix(m.Transaction(), prefix); err != nil {
			return err
		}
		if err := addVectorDeleteWhereConflicts(m.Transaction(), m.secondarySubspace, prefix); err != nil {
			return err
		}
	}
	// No graph cache outlives an operation (getStorageForPrefix), so nothing
	// cached can resurrect the cleared nodes.
	return nil
}

// guardiannSearchConfigOf is GuardiannVectorIndexEngine.searchConfig.
func guardiannSearchConfigOf(o recordlayer.VectorIndexScanOptions) (guardiannSearchConfig, error) {
	c := defaultGuardiannSearchConfig()
	setF := func(dst *float64, v *float64) {
		if v != nil {
			*dst = *v
		}
	}
	setI := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	setF(&c.candidatePoolFactor, o.GuardiannCandidatePoolFactor)
	setI(&c.searchMaxClusters, o.GuardiannSearchMaxClusters)
	setI(&c.searchMinClustersBeforePruning, o.GuardiannSearchMinClustersBeforePruning)
	setF(&c.searchDistanceRatioCutoff, o.GuardiannSearchDistanceRatioCutoff)
	setI(&c.centroidEfRingSearch, o.GuardiannCentroidEfRingSearch)
	setI(&c.centroidEfOutwardSearch, o.GuardiannCentroidEfOutwardSearch)
	setI(&c.searchConcurrency, o.GuardiannSearchConcurrency)
	return c, c.validate()
}
