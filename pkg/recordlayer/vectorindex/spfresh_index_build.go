package vectorindex

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// spfreshScanBatchSize is the records-per-transaction limit of the build's
// record-collection scan (one unbounded scan blows the 5 s tx limit and
// retries forever). Variable so the continuation path is exercised by a
// small deterministic regression, not only by the env-gated SIFT benchmark.
var spfreshScanBatchSize = 1000

// spfreshScanRecordBatches scans the store's records in CONTINUATION-BATCHED
// transactions — one unbounded scan blows the 5 s FDB transaction limit at
// scale and the retry loop restarts it from scratch forever (caught by the
// SIFT-100k benchmark hanging in exactly that loop). Each tx reads up to
// spfreshScanBatchSize records and evaluates the index entries.
//
// Exactly one of the callbacks is non-nil:
//   - inTx runs INSIDE the scan transaction — index writes that must commit
//     atomically with the scan's REAL record-range read (the assignment
//     scan's delete fence). Its writes must be idempotent: the tx can retry.
//   - post runs AFTER the transaction succeeds — pure in-memory collection
//     (the sample scan), which must NOT run per attempt or retries duplicate.
func spfreshScanRecordBatches(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error),
	index *recordlayer.Index,
	indexSubspace subspace.Subspace,
	batchSize int,
	inTx func(rtx *recordlayer.FDBRecordContext, batch []spfreshBuildInput) error,
	post func(batch []spfreshBuildInput) error,
) error {
	return spfreshScanRecordRange(ctx, db, storeBuilder, index, indexSubspace,
		nil, nil, recordlayer.EndpointTypeTreeStart, recordlayer.EndpointTypeTreeEnd, batchSize, inTx, post)
}

// spfreshScanRecordRange is spfreshScanRecordBatches bounded to one half-open
// primary-key sub-range [low, high) — the unit of RFC-103 parallel staging. The
// high bound is held CONSTANT across every continuation-resumed batch; the
// continuation only replaces the low end, so a resumed batch can never escape
// its shard's range.
// low/high nil with TreeStart/TreeEnd endpoints reproduces the full-range scan.
func spfreshScanRecordRange(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error),
	index *recordlayer.Index,
	indexSubspace subspace.Subspace,
	low, high tuple.Tuple,
	lowEP, highEP recordlayer.EndpointType,
	batchSize int,
	inTx func(rtx *recordlayer.FDBRecordContext, batch []spfreshBuildInput) error,
	post func(batch []spfreshBuildInput) error,
) error {
	scanBatch := batchSize
	var continuation []byte
	for first := true; first || continuation != nil; first = false {
		// Per-attempt staging: the body may RETRY (1007/1020); handing batches
		// to post inside it would duplicate them.
		var batchInputs []spfreshBuildInput
		var nextContinuation []byte
		err := spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
			batchInputs = batchInputs[:0]
			nextContinuation = nil
			store, serr := storeBuilder(rtx)
			if serr != nil {
				return serr
			}
			evaluator := recordlayer.NewStandardIndexMaintainer(recordlayer.IndexMaintainerState{Index: index, IndexSubspace: indexSubspace, Transaction: rtx.Transaction(), Store: store})

			// Isolation by mode. inTx (the assignment scan) MUST be
			// SERIALIZABLE: the scan's read conflict range over the record
			// keyspace is the delete fence — a delete committing after our
			// read version aborts this tx and the retry re-reads truth; a
			// snapshot scan stages ghosts (the pre-fix bug:
			// IsolationLevelSnapshot is Go's zero value, so the default was
			// silently fenceless). post (the sample scan) must stay SNAPSHOT:
			// it writes nothing, so a conflict range over every batch of the
			// whole dataset buys nothing and thrashes on aborts during
			// exactly the window UpdateWhileWriteOnly guarantees concurrent
			// writers exist.
			isolation := recordlayer.IsolationLevelSnapshot
			if inTx != nil {
				isolation = recordlayer.IsolationLevelSerializable
			}
			props := recordlayer.NewScanProperties(recordlayer.DefaultExecutePropertiesIn(rtx.Env()).
				WithIsolationLevel(isolation).WithReturnedRowLimit(scanBatch))
			// Hold the shard's high bound across every batch; advance only the
			// low end via the continuation (the per-shard fence is the read
			// conflict range over [low, high), which must not grow on resume).
			cursor := store.ScanRecordsInRange(low, high, lowEP, highEP, continuation, props)
			defer func() { _ = cursor.Close() }()
			for {
				result, cerr := cursor.OnNext(ctx)
				if cerr != nil {
					return cerr
				}
				if !result.HasNext() {
					if !result.GetNoNextReason().IsSourceExhausted() {
						cont, cterr := result.GetContinuation().ToBytes()
						if cterr != nil {
							return cterr
						}
						nextContinuation = cont
					}
					break
				}
				rec := result.GetValue()
				entries, eerr := evaluator.FilteredIndexEntries(rec)
				if eerr != nil {
					return eerr
				}
				for _, entry := range entries {
					vec, verr := spfreshEntryVector(index, entry)
					if verr != nil {
						return verr
					}
					if vec == nil {
						continue // absent/null vector: unindexed
					}
					trimmedPK, terr := index.TrimPrimaryKey(entry.PrimaryKey())
					if terr != nil {
						return terr
					}
					batchInputs = append(batchInputs, spfreshBuildInput{pk: trimmedPK, fullPK: entry.PrimaryKey(), vec: vec})
				}
			}
			if inTx != nil && len(batchInputs) > 0 {
				return inTx(rtx, batchInputs)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if post != nil && len(batchInputs) > 0 {
			if err := post(batchInputs); err != nil {
				return err
			}
		}
		continuation = nextContinuation
	}
	return nil
}

// spfreshShardRange is one half-open primary-key sub-range of the record
// keyspace, scanned by a single staging shard (RFC-103). low/high are full
// record PKs; the endpoint types tile the keyspace gaplessly with ±∞ ends.
type spfreshShardRange struct {
	low, high     tuple.Tuple
	lowEP, highEP recordlayer.EndpointType
}

// spfreshShardRanges tiles the record keyspace into half-open PK ranges around
// the boundaries: [TreeStart, b₀) [b₀, b₁) … [b_{n-1}, TreeEnd). Boundaries must
// be sorted ascending and distinct (the sampler guarantees it). Empty
// boundaries ⇒ a single full-range shard (today's serial scan). The ±∞ ends keep
// the union equal to the whole record range, so the per-shard delete fences
// (read-conflict ranges) cover every key with no gap and no overlap.
func spfreshShardRanges(boundaries []tuple.Tuple) []spfreshShardRange {
	if len(boundaries) == 0 {
		return []spfreshShardRange{{lowEP: recordlayer.EndpointTypeTreeStart, highEP: recordlayer.EndpointTypeTreeEnd}}
	}
	ranges := make([]spfreshShardRange, 0, len(boundaries)+1)
	ranges = append(ranges, spfreshShardRange{high: boundaries[0], lowEP: recordlayer.EndpointTypeTreeStart, highEP: recordlayer.EndpointTypeRangeExclusive})
	for i := 0; i+1 < len(boundaries); i++ {
		ranges = append(ranges, spfreshShardRange{low: boundaries[i], high: boundaries[i+1], lowEP: recordlayer.EndpointTypeRangeInclusive, highEP: recordlayer.EndpointTypeRangeExclusive})
	}
	ranges = append(ranges, spfreshShardRange{low: boundaries[len(boundaries)-1], lowEP: recordlayer.EndpointTypeRangeInclusive, highEP: recordlayer.EndpointTypeTreeEnd})
	return ranges
}

// spfreshStageRecordsSharded runs the staging scan over the shard ranges. A
// single full-range shard runs inline (byte-identical to the pre-RFC-103 serial
// scan). Multiple shards run concurrently, one goroutine each (their count is
// bounded by the small fan-out); the first error cancels the rest — so they tear
// down their in-flight tx instead of finishing a 5 s scan — and the call waits
// for every goroutine before returning. A failed shard re-runs the WHOLE staging
// pass on the build's retry; staging Sets are idempotent (same (cell, recordPK)
// key, same fp16 value), so a shard that committed before the failure is
// harmlessly re-Set. The shard goroutines share only immutable builder state
// (storage/token/config and the post-coarse frozen coarseVec/cellIDs nearestCell
// reads); the wave-A fine-ID allocator is untouched here, so there is no shared
// mutable state.
func spfreshStageRecordsSharded(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error),
	index *recordlayer.Index,
	indexSubspace subspace.Subspace,
	batchSize int,
	inTx func(rtx *recordlayer.FDBRecordContext, batch []spfreshBuildInput) error,
	ranges []spfreshShardRange,
) error {
	if len(ranges) == 1 {
		r := ranges[0]
		return spfreshScanRecordRange(ctx, db, storeBuilder, index, indexSubspace, r.low, r.high, r.lowEP, r.highEP, batchSize, inTx, nil)
	}
	// storeBuilder was only ever called serially before sharding; the fan-out
	// now calls it from S goroutines. A caller that closes over a REUSABLE
	// StoreBuilder (SetContext mutates it) would race, so serialize the cheap
	// store construction behind a mutex — each call binds a fresh store to its
	// own transaction. The scans themselves still run fully concurrently.
	var sbMu sync.Mutex
	safeStoreBuilder := func(rtx *recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error) {
		sbMu.Lock()
		defer sbMu.Unlock()
		return storeBuilder(rtx)
	}
	shardCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	for _, r := range ranges {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := spfreshScanRecordRange(shardCtx, db, safeStoreBuilder, index, indexSubspace, r.low, r.high, r.lowEP, r.highEP, batchSize, inTx, nil); err != nil {
				errOnce.Do(func() {
					firstErr = err
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// spfreshBoundarySampleCap bounds the PK reservoir the boundary sampler keeps;
// the S-1 quantile boundaries are drawn from it. Far more than enough for the
// handful of shards the staging fan-out uses.
const spfreshBoundarySampleCap = 4096

// spfreshPKSampler captures evenly-count-spaced full record PKs in scan order to
// derive staging shard boundaries (RFC-103). It is fed by the already-serial
// sample scan (zero extra I/O) and keeps ≤ 2·cap PKs via systematic decimation:
// when the buffer fills it drops every other entry and doubles the stride, so
// the retained PKs stay evenly spaced by record count. The sample scan learns
// totalN only as it goes, so the resulting quantiles are APPROXIMATE; that only
// affects shard balance, never correctness (the staged set is shard-count- and
// split-quality-invariant).
type spfreshPKSampler struct {
	pks    []tuple.Tuple
	stride int
	seen   int
	cap    int
}

func newSPFreshPKSampler(capN int) *spfreshPKSampler {
	return &spfreshPKSampler{stride: 1, cap: capN}
}

func (s *spfreshPKSampler) observe(pk tuple.Tuple) {
	if s.seen%s.stride == 0 {
		s.pks = append(s.pks, pk)
		if len(s.pks) >= 2*s.cap {
			w := 0
			for i := 0; i < len(s.pks); i += 2 {
				s.pks[w] = s.pks[i]
				w++
			}
			s.pks = s.pks[:w]
			s.stride *= 2
		}
	}
	s.seen++
}

// boundaries returns up to shards-1 interior PK boundaries, evenly spaced by
// record count and strictly ascending. The records are scanned in ascending key
// order and PKs are unique, so the retained reservoir is strictly ascending and
// the distinct quantile indices yield strictly ascending, distinct boundaries.
// Fewer than `shards` candidates ⇒ no boundaries ⇒ a single serial shard.
func (s *spfreshPKSampler) boundaries(shards int) []tuple.Tuple {
	if shards <= 1 || len(s.pks) < shards {
		return nil
	}
	out := make([]tuple.Tuple, 0, shards-1)
	for i := 1; i < shards; i++ {
		// Copy, don't alias the sampler's internal buffer — the boundaries
		// outlive the sampler and a future caller might mutate them.
		out = append(out, append(tuple.Tuple(nil), s.pks[i*len(s.pks)/shards]...))
	}
	return out
}

// BuildSPFreshIndex bulk-builds an SPFresh index over the store's existing
// records (RFC-094 §8) and flips it readable. The §8 step order is the
// foreground-interleaving contract: the COARSE table commits BEFORE the
// assignment scan, so every record save thereafter can route itself
// (UpdateWhileWriteOnly stages or goes live by cellfin state), and every
// record saved before it is covered by the assignment scan's later read
// versions. Double coverage (a save the scan also reads) is harmless —
// staging writes are idempotent Sets on the same key.
func BuildSPFreshIndex(ctx context.Context, db *recordlayer.FDBDatabase, storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error), indexName string, seed int64) error {
	return buildSPFreshIndex(ctx, db, storeBuilder, indexName, seed, spfreshBuildStagingShards)
}

// spfreshBuildStagingShards is the default fan-out for the parallel staging scan
// (RFC-103): S disjoint record-PK sub-ranges scanned concurrently to hide the
// synchronous pure-Go client's per-batch round-trip latency. Tests pin S=1 vs
// S=8 (buildSPFreshIndex) for the byte-identical-staged-set determinism check.
const spfreshBuildStagingShards = 8

// buildSPFreshIndex is BuildSPFreshIndex with an explicit staging shard count.
func buildSPFreshIndex(ctx context.Context, db *recordlayer.FDBDatabase, storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error), indexName string, seed int64, shards int) error {
	index, indexSubspace, config, shardSafe, err := resolveSPFreshBuildTarget(ctx, db, storeBuilder, indexName)
	if err != nil {
		return err
	}

	canShard := shards > 1 && shardSafe
	sample, totalN, boundarySampler, err := sampleSPFreshCorpus(ctx, db, storeBuilder, index, indexSubspace, seed, canShard)
	if err != nil {
		return err
	}

	storage, builder, oldGen, err := prepareSPFreshBuildGeneration(ctx, db, indexSubspace, indexName, config)
	if err != nil {
		return err
	}

	// §8 steps 2–6, with the assignment scan as a SECOND record pass AFTER
	// the coarse table commits (the interleaving contract — see the function
	// comment). Records saved post-coarse may be staged twice (by themselves
	// and by this scan); the Sets are idempotent.
	if berr := builder.coarsePass(ctx, sample, totalN, seed); berr != nil {
		return berr
	}
	// The staging writes ride INSIDE each scan transaction: the scan's REAL
	// read of the record range is the delete fence. The batch is
	// BYTE-bounded, not just row-bounded — a staging batch writes fp16
	// STAGING + SIDECAR per record, and 1000 records × 4096 dims would blow
	// the 10 MB transaction limit.
	//
	// RFC-103: shard the staging scan into S disjoint half-open PK sub-ranges
	// scanned concurrently — the synchronous client makes a serial scan
	// latency-bound (one round-trip per batch). Boundaries are count-quantile
	// record PKs captured on the serial sample scan above; each shard keeps its
	// own SERIALIZABLE delete fence over its disjoint sub-range. Sharding is
	// gated (canShard) on a prefix-safe keyspace; S=1, an unsafe keyspace, or
	// too few records all degrade to the single serial scan.
	var stagingShards []spfreshShardRange
	if canShard {
		stagingShards = spfreshShardRanges(boundarySampler.boundaries(shards))
	} else {
		stagingShards = spfreshShardRanges(nil)
	}
	if berr := spfreshStageRecordsSharded(ctx, db, storeBuilder, index, indexSubspace, config.stagingScanBatch(), builder.stageInTx, stagingShards); berr != nil {
		return berr
	}
	if berr := builder.finalize(ctx, seed); berr != nil {
		return berr
	}
	_ = storage
	if oldGen > 0 {
		// Clear the superseded generation. 094.1 is build-then-read with no
		// concurrent writers; the staleness grace period for live readers
		// arrives with 094.3's horizon machinery (RFC-094 §3).
		if err := spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
			r, rerr := newSPFreshStorage(indexSubspace, oldGen).generationRange()
			if rerr != nil {
				return rerr
			}
			rtx.Transaction().ClearRange(r)
			return nil
		}); err != nil {
			return err
		}
	}

	// Record the build in the index's range set (the bulk build covered the
	// full record space in one pass), so MarkIndexReadable's unbuilt-range
	// check passes — the same completion bookkeeping OnlineIndexer performs.
	return spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
		store, serr := storeBuilder(rtx)
		if serr != nil {
			return serr
		}
		rangeSet := recordlayer.NewIndexingRangeSet(store.Subspace(), index)
		_, ierr := rangeSet.InsertRange(rtx.Transaction(), nil, nil, false)
		return ierr
	})
}

// Resolve the index once.
func resolveSPFreshBuildTarget(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error),
	indexName string,
) (*recordlayer.Index, subspace.Subspace, SPFreshConfig, bool, error) {
	var index *recordlayer.Index
	var indexSubspace subspace.Subspace
	var config SPFreshConfig
	// shardSafe gates the parallel staging fan-out (RFC-103): a shard boundary
	// is a record PK, and a cut tears a split record only if some record's PK is
	// that boundary minus an integer suffix. Fixed-arity indexed PKs can't be,
	// and ALL record types carrying a RecordTypeKey prefix (or a single type)
	// makes every type's keyspace disjoint — so no boundary lands in a foreign
	// record's chunks. The collision-prone no-type-prefix store degrades to S=1.
	var shardSafe bool
	if err := spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
		store, serr := storeBuilder(rtx)
		if serr != nil {
			return serr
		}
		index = store.GetMetaData().GetIndex(indexName)
		if index == nil {
			return fmt.Errorf("spfresh build: index %q not found", indexName)
		}
		if index.Type != recordlayer.IndexTypeVectorSPFresh {
			return fmt.Errorf("spfresh build: index %q has type %q", indexName, index.Type)
		}
		var cerr error
		if config, cerr = readSPFreshConfig(index); cerr != nil {
			return cerr
		}
		indexSubspace = store.IndexSubspace(index)
		md := store.GetMetaData()
		shardSafe = len(md.RecordTypes()) == 1 || md.PrimaryKeyHasRecordTypePrefix()
		return nil
	}); err != nil {
		return nil, nil, SPFreshConfig{}, false, err
	}
	return index, indexSubspace, config, shardSafe, nil
}

// Sample scan (§8 step 1) with RESERVOIR SAMPLING (algorithm R,
// deterministic via the build seed): the coarse k-means only needs a
// representative sample — training it on every record made the build's
// clustering cost O(N²·r/(avgFill·cellTarget)·d), unbounded in practice
// at SIFT-1M. K₀ still derives from the FULL count (totalN below). The
// cap keeps ≥ ~30 sample points per coarse centroid up to ~2.5M records;
// beyond that, raise the cap or move to hierarchical sampling (§8).
func sampleSPFreshCorpus(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	storeBuilder func(*recordlayer.FDBRecordContext) (*recordlayer.FDBRecordStore, error),
	index *recordlayer.Index,
	indexSubspace subspace.Subspace,
	seed int64,
	canShard bool,
) ([][]float64, int, *spfreshPKSampler, error) {
	var sample [][]float64
	totalN := 0
	rng := &splittableRandom{seed: splitMixLong(seed), gamma: goldenGamma}
	// Piggy-back staging shard-boundary capture on the serial sample scan
	// (RFC-103): it already visits every record in PK order, so collecting
	// count-quantile full PKs here costs no extra I/O. Only when sharding can
	// actually run.
	var boundarySampler *spfreshPKSampler
	if canShard {
		boundarySampler = newSPFreshPKSampler(spfreshBoundarySampleCap)
	}
	if err := spfreshScanRecordBatches(ctx, db, storeBuilder, index, indexSubspace, spfreshScanBatchSize, nil, func(batch []spfreshBuildInput) error {
		for _, in := range batch {
			if boundarySampler != nil {
				boundarySampler.observe(in.fullPK)
			}
			if totalN < spfreshCoarseSampleCap {
				sample = append(sample, in.vec)
			} else if j := int(uint64(rng.nextLong()) % uint64(totalN+1)); j < spfreshCoarseSampleCap {
				sample[j] = in.vec
			}
			totalN++
		}
		return nil
	}); err != nil {
		return nil, 0, nil, err
	}
	if len(sample) == 0 {
		return nil, 0, nil, fmt.Errorf("spfresh build: no records with vectors for index %q", indexNameErr(index))
	}
	return sample, totalN, boundarySampler, nil
}

func indexNameErr(index *recordlayer.Index) string {
	if index == nil {
		return ""
	}
	return index.Name
}

func prepareSPFreshBuildGeneration(
	ctx context.Context,
	db *recordlayer.FDBDatabase,
	indexSubspace subspace.Subspace,
	indexName string,
	config SPFreshConfig,
) (*spfreshStorage, *spfreshBuilder, int64, error) {
	// Builds target generation current+1 (1 for a first build): a REBUILD into
	// the live generation would mix stale postings with new ones and leave
	// process caches 'ready' on stale routing.
	var oldGen int64
	if err := spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
		g, gerr := spfreshReadGenerationSnapshot(rtx.Transaction(), newSPFreshStorage(indexSubspace, 0))
		if gerr != nil {
			if errors.Is(gerr, errSPFreshNotFound) {
				oldGen = 0
				return nil
			}
			return gerr
		}
		oldGen = g
		return nil
	}); err != nil {
		return nil, nil, 0, err
	}
	storage := newSPFreshStorage(indexSubspace, oldGen+1)
	builder := newSPFreshBuilder(db, storage, config, fmt.Sprintf("build-%s", indexName))
	// Abandoned-build GC at the entry point (RFC-094 §3): a prior build into
	// this same target that aborted PRE-FLIP left build-state/cell residue a
	// fresh run would mistake for its own commit retries — publishing stale
	// centroids for the newly scanned inputs. The target is not readable
	// (the flip never happened), so clearing it is safe.
	if err := spfreshRun(ctx, db, func(rtx *recordlayer.FDBRecordContext) error {
		// CAS fence: another builder may have flipped oldGen+1
		// readable since the snapshot read above — clearing it then would
		// destroy the LIVE generation. Re-verify with a REAL read (the
		// conflict range also serializes against a concurrent flip).
		cur, cerr := spfreshReadGenerationForWrite(rtx.Transaction(), newSPFreshStorage(indexSubspace, 0))
		if cerr != nil && !errors.Is(cerr, errSPFreshNotFound) {
			return cerr
		}
		if cerr == nil && cur != oldGen {
			return fmt.Errorf("spfresh build: concurrent build detected (generation moved %d -> %d); retry the build", oldGen, cur)
		}
		r, rerr := storage.generationRange()
		if rerr != nil {
			return rerr
		}
		rtx.Transaction().ClearRange(r)
		// Take build ownership atomically with the clear: an older build
		// still in flight loses the token and its remaining transactions
		// abort at the resolver instead of interleaving writes into the
		// prefix we just cleared.
		spfreshTakeBuilderToken(rtx.Transaction(), storage, builder.token)
		return nil
	}); err != nil {
		return nil, nil, 0, err
	}
	return storage, builder, oldGen, nil
}

// spfreshEntryVector extracts the vector from an evaluated index entry
// (KeyWithValue puts it in the value; plain expressions in the key). Unlike
// Java's vector maintainer it also reads numeric and several value columns.
func spfreshEntryVector(index *recordlayer.Index, entry recordlayer.EvaluatedIndexEntry) ([]float64, error) {
	if _, ok := index.RootExpression.(*recordlayer.KeyWithValueExpression); ok && len(entry.Value()) > 0 {
		return tupleToVector(entry.Value())
	}
	return tupleToVector(entry.Key())
}
