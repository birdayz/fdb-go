package vectorindex

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/proto"
)

// spfreshIndexMaintainer is the record-layer integration of the SPFresh
// vector index (RFC-094). Phase 094.1 scope, stated honestly:
//
//   - the index is BUILD-THEN-READ: BuildSPFreshIndex bulk-builds a
//     generation from the store's existing records and flips it readable;
//   - foreground record writes are REJECTED while the index is present
//     (Update/UpdateWhileWriteOnly error) — the conflict-free foreground
//     write path is phase 094.2, the rebalancer 094.3 (RFC-094 §13);
//   - ScanByDistance serves kNN queries through the two-level routing cache
//     with the same TupleRange/IndexEntry contract as the HNSW index, so the
//     executor and (in 094.6) the planner reuse the existing vector surface.
type spfreshIndexMaintainer struct {
	recordlayer.StandardIndexMaintainer
	config SPFreshConfig

	// rctx is the record context this maintainer lives in. The TX-LOCAL
	// routing cache (write path AND same-tx reads) lives in its session,
	// keyed by index subspace, so a write through one store instance and a
	// search through another in the same transaction share it — and the
	// process-global cache is never touched through a transaction carrying
	// uncommitted SPFresh topology (see txWriteCache).
	rctx *recordlayer.FDBRecordContext

	// timer is the context's StoreTimer (nil when uninstrumented — every
	// recording method is nil-receiver-safe). The TEXT index's
	// context.getTimer() idiom.
	timer *recordlayer.StoreTimer
}

func newSPFreshIndexMaintainer(
	index *recordlayer.Index,
	indexSubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	store *recordlayer.FDBRecordStore,
	rctx *recordlayer.FDBRecordContext,
	timer *recordlayer.StoreTimer,
) (*spfreshIndexMaintainer, error) {
	config, err := readSPFreshConfig(index)
	if err != nil {
		return nil, err
	}
	if index.HasPrimaryKeyComponentPositions() {
		// The index stores TrimPrimaryKey'd tails; with PK components shared
		// into the index key the tail is not the full primary key, and
		// pinning it on scan entries would make the executor LoadRecord the
		// wrong key. Full-PK reconstruction lands with the
		// grouped/prefixed support; reject the shape until then.
		return nil, fmt.Errorf("spfresh index %q: primary-key components shared with the index key are not supported in 094.1", index.Name)
	}
	return &spfreshIndexMaintainer{
		StandardIndexMaintainer: *recordlayer.NewStandardIndexMaintainer(recordlayer.IndexMaintainerState{Index: index, IndexSubspace: indexSubspace, Transaction: tx, Store: store}),
		config:                  config,
		rctx:                    rctx,
		timer:                   timer,
	}, nil
}

// txWriteCache returns the transaction-local SPFresh routing cache for this
// index, or nil if this transaction has not written to it. Lives in the
// record context's session (keyed by index subspace) so a SaveRecord through
// one store instance and a ScanByDistance through another in the SAME
// transaction find the same cache — the maintainer instance is not the unit
// of transaction state, the context is.
func (m *spfreshIndexMaintainer) txWriteCache() *spfreshRoutingCache {
	if m.rctx == nil {
		return nil
	}
	if v := m.rctx.Session(m.writeCacheSessionKey()); v != nil {
		return v.(*spfreshRoutingCache)
	}
	return nil
}

func (m *spfreshIndexMaintainer) setTxWriteCache(c *spfreshRoutingCache) {
	if m.rctx != nil {
		m.rctx.PutSession(m.writeCacheSessionKey(), c)
	}
}

func (m *spfreshIndexMaintainer) writeCacheSessionKey() string {
	return "spfresh-writecache/" + string(m.IndexSubspace().Bytes())
}

// spfreshCaches holds the per-process routing caches, one per (index
// subspace, generation) — the client-side state of RFC-094 §2. Browsing a
// retrained generation gets a fresh cache. Bounded ACROSS tenants: each
// cache is individually bounded (L2 LRU), but a multi-tenant serving fleet
// touches arbitrarily many indexes, so idle caches are evicted by TTL and
// the map is capped with oldest-first eviction (amortized inline — no
// background goroutine). Evicting a live pointer is safe: holders keep
// their snapshot; the next spfreshCacheFor reloads from FDB.
var (
	spfreshCaches        sync.Map     // string(subspace bytes)+gen -> *spfreshRoutingCache
	spfreshCacheCount    atomic.Int64 // approximate map size (eviction trigger)
	spfreshCacheForCalls atomic.Int64 // spfreshCacheFor call counter (sweep stride)
	spfreshCacheSweepMu  sync.Mutex   // single sweeper at a time (TryLock gate)

	// Eviction policy. Vars, not consts: the many-tenant soak tightens them.
	spfreshCacheIdleTTLMs   int64 = 15 * 60 * 1000 // idle eviction horizon
	spfreshCacheMaxEntries  int64 = 4096           // hard cap across tenants
	spfreshCacheSweepEveryN int64 = 256            // amortization stride
)

func spfreshCacheFor(indexSubspace subspace.Subspace, generation int64) *spfreshRoutingCache {
	key := fmt.Sprintf("%x/%d", indexSubspace.Bytes(), generation)
	now := spfreshNowMs()
	if c, ok := spfreshCaches.Load(key); ok {
		cache := c.(*spfreshRoutingCache)
		cache.lastUseMs.Store(now)
		spfreshMaybeEvictCaches(now)
		return cache
	}
	fresh := newSPFreshRoutingCache(0)
	fresh.lastUseMs.Store(now)
	c, loaded := spfreshCaches.LoadOrStore(key, fresh)
	if !loaded {
		spfreshCacheCount.Add(1)
	}
	cache := c.(*spfreshRoutingCache)
	cache.lastUseMs.Store(now)
	spfreshMaybeEvictCaches(now)
	return cache
}

// spfreshMaybeEvictCaches amortizes idle/over-cap eviction over cache hits:
// a full map sweep every spfreshCacheSweepEveryN calls, or immediately while
// the map is over its cap. At most ONE goroutine sweeps at a time — while
// over cap, every cache hit qualifies, and without the gate they would all
// run the full Range+sort concurrently until the first sweep lands.
func spfreshMaybeEvictCaches(nowMs int64) {
	if spfreshCacheForCalls.Add(1)%spfreshCacheSweepEveryN != 0 &&
		spfreshCacheCount.Load() <= spfreshCacheMaxEntries {
		return
	}
	if !spfreshCacheSweepMu.TryLock() {
		return // a concurrent sweep is already running
	}
	defer spfreshCacheSweepMu.Unlock()
	spfreshSweepCaches(nowMs)
}

// spfreshSweepCaches is the unamortized sweep body: TTL-evict idle caches,
// then enforce the cross-tenant cap oldest-first (with hysteresis).
func spfreshSweepCaches(nowMs int64) {
	type entry struct {
		key     string
		lastUse int64
	}
	var entries []entry
	spfreshCaches.Range(func(k, v any) bool {
		entries = append(entries, entry{key: k.(string), lastUse: v.(*spfreshRoutingCache).lastUseMs.Load()})
		return true
	})
	spfreshCacheCount.Store(int64(len(entries))) // re-sync the approximation
	evict := func(key string) {
		if _, loaded := spfreshCaches.LoadAndDelete(key); loaded {
			spfreshCacheCount.Add(-1)
		}
	}
	live := 0
	for _, e := range entries {
		if nowMs-e.lastUse > spfreshCacheIdleTTLMs {
			evict(e.key)
		} else {
			live++
		}
	}
	if int64(live) <= spfreshCacheMaxEntries {
		return
	}
	// Over cap even after TTL: drop oldest-first down to 90% of the cap
	// (hysteresis — evicting to the cap exactly would re-trigger a full
	// sweep on every subsequent miss while the fleet hovers at the cap).
	target := spfreshCacheMaxEntries - spfreshCacheMaxEntries/10
	sort.Slice(entries, func(i, j int) bool { return entries[i].lastUse < entries[j].lastUse })
	excess := int64(live) - target
	for _, e := range entries {
		if excess <= 0 {
			break
		}
		if nowMs-e.lastUse > spfreshCacheIdleTTLMs {
			continue // already evicted above
		}
		evict(e.key)
		excess--
	}
}

// Update is the foreground write path (RFC-094 §5, phase 094.2): delete-old
// then insert-new inside the caller's transaction. The insert re-reads
// membership itself, so a same-pk save (the common update) is correct either
// way; the explicit delete branch covers evaluated entries whose vector
// changed shape or vanished.
func (m *spfreshIndexMaintainer) Update(oldRecord, newRecord *recordlayer.FDBStoredRecord[proto.Message]) error {
	if oldRecord == nil && newRecord == nil {
		return nil
	}
	wc, err := m.spfreshResolveForWrite()
	if err != nil {
		return err
	}

	if oldRecord != nil {
		entries, eerr := m.FilteredIndexEntries(oldRecord)
		if eerr != nil {
			return fmt.Errorf("evaluate spfresh index %q for old record: %w", m.Index().Name, eerr)
		}
		for _, entry := range entries {
			// Delete is membership-driven by pk: it never needs the old vector
			// decoded (mirrors the HNSW delete contract — a record saved
			// unindexable by an older binary must stay deletable).
			pk, terr := m.Index().TrimPrimaryKey(entry.PrimaryKey())
			if terr != nil {
				return terr
			}
			if derr := m.spfreshDelete(wc.storage, pk); derr != nil {
				return derr
			}
		}
	}

	if newRecord != nil {
		entries, eerr := m.FilteredIndexEntries(newRecord)
		if eerr != nil {
			return fmt.Errorf("evaluate spfresh index %q for new record: %w", m.Index().Name, eerr)
		}
		for _, entry := range entries {
			vec, verr := spfreshEntryVector(m.Index(), entry)
			if verr != nil {
				return verr
			}
			if vec == nil {
				continue // absent/null vector: unindexed
			}
			if len(vec) != m.config.NumDimensions {
				return fmt.Errorf("spfresh index %q: record vector has %d dimensions, index has %d", m.Index().Name, len(vec), m.config.NumDimensions)
			}
			pk, terr := m.Index().TrimPrimaryKey(entry.PrimaryKey())
			if terr != nil {
				return terr
			}
			if ierr := m.spfreshInsert(wc, pk, vec); ierr != nil {
				return ierr
			}
		}
	}
	return nil
}

// UpdateWhileWriteOnly is the §8 build/foreground staging interleaving: a
// record save during a first build routes itself by the build's visible
// progress. The window logic, with the fence each window depends on:
//
//   - readable generation present (post-flip, pre-MarkIndexReadable): the
//     build is done — the live Update path applies. The generation read is
//     REAL, so a flip committing mid-write aborts us and the retry goes live.
//   - no generation, no COARSE table (pre-coarse window): NO-OP — the
//     assignment scan runs strictly AFTER the coarse table commits, so its
//     read versions cover every record committed in this window.
//   - COARSE present, cellfin row not FINALIZED: stage (fp16 + sidecar) into
//     the nearest coarse cell — wave B's closing REAL read picks it up or
//     conflicts and re-runs. The cellfin read is REAL: it is the §8
//     straggler-side fence — a FINALIZED transition mid-flight aborts THIS
//     transaction at the resolver, and the retry routes live.
//   - cellfin FINALIZED: live §5 insert routed within that cell (its
//     centroids and postings exist; cross-cell closure would target cells
//     whose postings may not exist yet — their residency is reconciled by
//     the 094.3 NPA/rebalancer machinery like any boundary drift).
func (m *spfreshIndexMaintainer) UpdateWhileWriteOnly(oldRecord, newRecord *recordlayer.FDBStoredRecord[proto.Message]) error {
	if oldRecord == nil && newRecord == nil {
		return nil
	}
	metaStorage := newSPFreshStorage(m.IndexSubspace(), 0)
	if _, gerr := spfreshReadGenerationForWrite(m.Transaction(), metaStorage); gerr == nil {
		return m.Update(oldRecord, newRecord)
	} else if !errors.Is(gerr, errSPFreshNotFound) {
		return gerr
	}

	// First build in flight (or not started): target generation 1.
	storage := newSPFreshStorage(m.IndexSubspace(), 1)
	// REAL read — see spfreshLoadAllCoarseForWrite: this conflict range is
	// what makes the "pre-coarse no-op" decision safe to act on.
	cellIDs, cellRows, err := spfreshLoadAllCoarseForWrite(m.Transaction(), storage)
	if err != nil {
		return err
	}

	if oldRecord != nil {
		if err := m.deleteWriteOnlyEntries(storage, oldRecord, cellIDs, cellRows); err != nil {
			return err
		}
	}
	if newRecord != nil {
		if err := m.insertWriteOnlyEntries(storage, newRecord, cellIDs, cellRows); err != nil {
			return err
		}
	}
	return nil
}

func (m *spfreshIndexMaintainer) deleteWriteOnlyEntries(
	storage *spfreshStorage,
	oldRecord *recordlayer.FDBStoredRecord[proto.Message],
	cellIDs []int64,
	cellRows []spfreshCentroidRow,
) error {
	entries, eerr := m.FilteredIndexEntries(oldRecord)
	if eerr != nil {
		return fmt.Errorf("evaluate spfresh index %q for old record: %w", m.Index().Name, eerr)
	}
	for _, entry := range entries {
		pk, terr := m.Index().TrimPrimaryKey(entry.PrimaryKey())
		if terr != nil {
			return terr
		}
		// Live copies (membership-driven; no-op if absent) AND any staged
		// copy: the routing is deterministic, so the staged key — written
		// by this pk's earlier save or by the assignment scan — lives at
		// the same nearest-cell slot this delete computes.
		if derr := m.spfreshDelete(storage, pk); derr != nil {
			return derr
		}
		// An undecodable vector was never staged (every staging writer —
		// the scan and the insert path — errors before writing one), so
		// skipping the staged-copy clear for it is sound; don't swallow
		// the distinction silently.
		vec, verr := spfreshEntryVector(m.Index(), entry)
		if verr == nil && vec != nil && len(cellIDs) > 0 {
			cell := spfreshNearestCellOf(vec, cellIDs, cellRows)
			m.Transaction().Clear(storage.stagingKey(cell, pk))
		}
	}
	return nil
}

func (m *spfreshIndexMaintainer) insertWriteOnlyEntries(
	storage *spfreshStorage,
	newRecord *recordlayer.FDBStoredRecord[proto.Message],
	cellIDs []int64,
	cellRows []spfreshCentroidRow,
) error {
	entries, eerr := m.FilteredIndexEntries(newRecord)
	if eerr != nil {
		return fmt.Errorf("evaluate spfresh index %q for new record: %w", m.Index().Name, eerr)
	}
	for _, entry := range entries {
		vec, verr := spfreshEntryVector(m.Index(), entry)
		if verr != nil {
			return verr
		}
		if vec == nil {
			continue
		}
		if len(vec) != m.config.NumDimensions {
			return fmt.Errorf("spfresh index %q: record vector has %d dimensions, index has %d", m.Index().Name, len(vec), m.config.NumDimensions)
		}
		pk, terr := m.Index().TrimPrimaryKey(entry.PrimaryKey())
		if terr != nil {
			return terr
		}
		if len(cellIDs) == 0 {
			continue // pre-coarse window: the assignment scan covers this record
		}
		cell := spfreshNearestCellOf(vec, cellIDs, cellRows)

		// The §8 straggler-side fence: REAL-read the cellfin row.
		state := spfreshCellfinClaimed
		if data, gerr := m.Transaction().Get(storage.taskKey(spfreshTaskCellfin, cell)).Get(); gerr != nil {
			return gerr
		} else if data != nil {
			row, derr := decodeTaskRow(data)
			if derr != nil {
				return derr
			}
			state = row.state
		}
		if state == spfreshCellfinFinalized {
			if ierr := m.insertWriteOnlyFinalized(storage, cell, pk, vec); ierr != nil {
				return ierr
			}
			continue
		}
		// Staging path: identical bytes to the build's own assignment
		// writes; wave B assigns it with everything else.
		fp16 := vectorcodec.SerializeHalf(vec)
		spfreshSaveStaging(m.Transaction(), storage, cell, pk, fp16)
		if m.config.Sidecar {
			spfreshSaveSidecar(m.Transaction(), storage, pk, fp16)
		}
	}
	return nil
}

func (m *spfreshIndexMaintainer) insertWriteOnlyFinalized(
	storage *spfreshStorage,
	cell int64,
	pk tuple.Tuple,
	vec []float64,
) error {
	// Live path, routed within this finalized cell.
	rows, _, _, lerr := spfreshLoadCell(m.Transaction(), storage, cell)
	if lerr != nil {
		return lerr
	}
	routed := make([]spfreshRouted, 0, len(rows))
	for _, r := range rows {
		cvec, cverr := r.row.vector()
		if cverr != nil {
			return cverr
		}
		routed = append(routed, spfreshRouted{
			cellID: cell, fineID: r.fineID, vec: cvec,
			d2: spfreshSquaredDistance(vec, cvec),
		})
	}
	sort.Slice(routed, func(i, j int) bool {
		if routed[i].d2 != routed[j].d2 {
			return routed[i].d2 < routed[j].d2
		}
		return routed[i].fineID < routed[j].fineID
	})
	return m.spfreshInsertRouted(storage, routed, pk, vec)
}

// spfreshNearestCellOf routes a vector to its nearest ACTIVE coarse cell.
func spfreshNearestCellOf(vec []float64, cellIDs []int64, rows []spfreshCentroidRow) int64 {
	best, bestD := int64(0), 0.0
	for i, id := range cellIDs {
		if rows[i].state != spfreshStateActive {
			continue
		}
		cvec, err := rows[i].vector()
		if err != nil {
			continue
		}
		d := spfreshSquaredDistance(vec, cvec)
		if best == 0 || d < bestD {
			best, bestD = id, d
		}
	}
	return best
}
