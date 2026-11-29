package vectorindex

import (
	"errors"
	"fmt"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// Scan: vector indexes have no meaningful BY_VALUE range scan (entries are
// quantized residuals under centroid-assigned keys); mirror the HNSW index's
// contract by rejecting it.
func (m *spfreshIndexMaintainer) Scan(scanRange recordlayer.TupleRange, continuation []byte, scanProperties recordlayer.ScanProperties) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("spfresh index %q: BY_VALUE scan not supported; use BY_DISTANCE", m.Index().Name))
}

// CanDeleteWhere accepts only the whole-index clear: SPFresh has no grouped
// form in 094.1, so there is no prefix under which a subset of its posting
// lists lives.
func (m *spfreshIndexMaintainer) CanDeleteWhere(prefix tuple.Tuple) error {
	if len(prefix) != 0 {
		return fmt.Errorf("spfresh index %q: grouped DeleteWhere not supported in 094.1", m.Index().Name)
	}
	return nil
}

// DeleteWhere clears the whole index keyspace.
func (m *spfreshIndexMaintainer) DeleteWhere(prefix tuple.Tuple) error {
	// Backstop for direct callers; DeleteRecordsWhere asks CanDeleteWhere
	// BEFORE it clears anything.
	if err := m.CanDeleteWhere(prefix); err != nil {
		return err
	}
	r, err := fdb.PrefixRange(m.IndexSubspace().Bytes())
	if err != nil {
		return err
	}
	m.Transaction().ClearRange(r)
	return nil
}

// ScanByDistance executes a kNN query. Same TupleRange convention as the
// HNSW maintainer: Low = (serialized query vector [, prefix...]),
// High = (k [, efSearch]); efSearch maps onto the adaptive fine-probe width.
// Each IndexEntry: Key = (trimmedPK...), Value = nil (codes are residuals;
// exact vectors live in the sidecar/records). Distances are exact
// (sidecar-re-ranked) and ascending.
func (m *spfreshIndexMaintainer) ScanByDistance(
	scanRange recordlayer.TupleRange,
	continuation []byte,
	scanProperties recordlayer.ScanProperties,
) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	if scanRange.Low == nil || len(scanRange.Low) < 1 {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE scan requires query vector in TupleRange.Low"))
	}
	vecBytes, ok := scanRange.Low[0].([]byte)
	if !ok {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE scan: TupleRange.Low[0] must be []byte"))
	}
	queryVector, err := deserializeVector(vecBytes)
	if err != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE scan: invalid query vector: %w", err))
	}
	if len(queryVector) != m.config.NumDimensions {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("spfresh index %q: query vector has %d dimensions, index has %d", m.Index().Name, len(queryVector), m.config.NumDimensions))
	}
	if len(scanRange.Low) > 1 {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("spfresh index %q: prefixed (grouped) scans not supported in 094.1", m.Index().Name))
	}
	// High = (k [, kc [, w [, c [, ε]]]]): per-query tuning knobs (RFC-094 §4
	// / 094.4). kc keeps the HNSW efSearch slot; w and c extend it; ε is the
	// SPANN Eq. (3) pruning ratio (float or int; ≤ 0 disables pruning, absent
	// keeps the searcher default).
	k := 10
	efSearch, wProbe, cRerank := 0, 0, 0
	if scanRange.High != nil {
		ints := []*int{&k, &efSearch, &wProbe, &cRerank}
		for i := 0; i < len(scanRange.High) && i < len(ints); i++ {
			if v, ok := asInt64(scanRange.High[i]); ok && (v > 0 || (i == 3 && v == -1)) {
				// c = -1: estimates-only ranking, no sidecar re-rank wave
				// (the 094.4 sidecar A/B; distances are then approximate).
				*ints[i] = int(v)
			}
		}
	}
	epsilon, epsilonSet := 0.0, false
	if len(scanRange.High) > 4 {
		switch v := scanRange.High[4].(type) {
		case float64:
			epsilon, epsilonSet = v, true
		case int64:
			epsilon, epsilonSet = float64(v), true
		}
	}

	results, err := m.searchCurrentGeneration(m.ReadTransaction(scanProperties), queryVector, k, efSearch, wProbe, cRerank, epsilon, epsilonSet)
	if err != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](err)
	}
	entries := make([]*recordlayer.IndexEntry, len(results))
	for i, r := range results {
		// Index + pinned primaryKey make the entry usable through the normal
		// executor path (IndexEntry.PrimaryKey loads the record).
		entries[i] = recordlayer.NewIndexEntry(m.Index(), r.PrimaryKey, tuple.Tuple{nil}, r.PrimaryKey)
	}
	return recordlayer.FromListWithContinuation(entries, continuation)
}

// resolveSearcher resolves the readable generation, refreshes/loads the
// per-process routing cache, and constructs a searcher (timer wired) bound to
// the maintainer's transaction — the shared front half of every SPFresh query
// path (one-shot top-k AND the RFC-156 Phase C ordered stream). It applies NO
// per-query knobs (efSearch/w/c/ε); the caller does. A (nil, nil, nil) return
// means the index is empty (no generation, no in-flight build) — the caller
// reports zero results.
func (m *spfreshIndexMaintainer) resolveSearcher() (*spfreshSearcher, *spfreshStorage, error) {
	// Resolve the generation (snapshot — queries never conflict).
	metaStorage := newSPFreshStorage(m.IndexSubspace(), 0) // gen 0: META access only
	gen, err := spfreshReadGenerationSnapshot(m.Transaction(), metaStorage)
	if err != nil {
		if errors.Is(err, errSPFreshNotFound) {
			// No generation: either nothing was ever inserted or built (§6b
			// insert-first — zero rows), or a bulk build holds the token and
			// has not flipped yet — that index is BUILDING, and silently
			// reporting it empty would be a lie (same distinction the
			// insert path draws). Snapshot read: queries take no conflict
			// ranges.
			tok, terr := m.Transaction().Snapshot().Get(metaStorage.metaKey(spfreshMetaBuild)).Get()
			if terr != nil {
				return nil, nil, terr
			}
			if tok != nil {
				return nil, nil, fmt.Errorf("spfresh index %q: a bulk build is in flight (or died before flipping) — retry after it completes, or rerun BuildSPFreshIndex", m.Index().Name)
			}
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("spfresh index %q: read generation: %w", m.Index().Name, err)
	}
	storage := newSPFreshStorage(m.IndexSubspace(), gen)
	var cache *spfreshRoutingCache
	if wc := m.txWriteCache(); wc != nil && wc.ready(gen) {
		// This transaction already wrote to this index: route on the
		// TX-LOCAL cache. Two reasons, both load-bearing: (a) RYW gives a
		// same-transaction INSERT→SELECT the inserted record; (b) the
		// process-global cache must NEVER be loaded or refreshed through a
		// transaction carrying uncommitted SPFresh topology — RYW would
		// publish phantom bootstrap cells / minted centroids globally, and
		// an abort leaves every later query routing on a topology that does
		// not exist (for a §6b cold-start index there is no generation flip
		// to ever flush it). The write path has guarded against this since
		// cloneForWrite; this is the read-side half. No refresh either: the
		// changelog range may contain this tx's own unresolved
		// versionstamped deltas.
		cache = wc
	} else {
		cache = spfreshCacheFor(m.IndexSubspace(), gen)
		// Queries pay ZERO cache-maintenance I/O on the common path (RFC-094
		// §4 — the per-query changelog read was the rev-2-NAK'd hot-key
		// anti-pattern, and it cost ~half the measured p50 at SIFT-100k).
		// With the 094.3 rebalancer the topology changes WITHIN a
		// generation, so the cache additionally refreshes on an amortized
		// timer: one changelog read per interval per process, not per query;
		// between refreshes queries ride the searcher's posting-HDR forward
		// tolerance.
		if !cache.ready(gen) {
			if frerr := cache.fullReload(m.Transaction(), storage, gen); frerr != nil {
				return nil, nil, fmt.Errorf("spfresh index %q: routing reload: %w", m.Index().Name, frerr)
			}
		} else if rerr := cache.maybeRefresh(m.Transaction(), storage, gen); rerr != nil {
			return nil, nil, fmt.Errorf("spfresh index %q: routing refresh: %w", m.Index().Name, rerr)
		}
	}

	searcher := newSPFreshSearcher(storage, m.config, cache)
	searcher.timer = m.timer
	return searcher, storage, nil
}

// searchCurrentGeneration resolves the readable generation, refreshes/loads
// the per-process cache, and runs the search in the maintainer's transaction.
func (m *spfreshIndexMaintainer) searchCurrentGeneration(readTx fdb.ReadTransaction, query []float64, k, efSearch, wProbe, cRerank int, epsilon float64, epsilonSet bool) ([]spfreshSearchResult, error) {
	searcher, storage, err := m.resolveSearcher()
	if err != nil {
		return nil, err
	}
	if searcher == nil {
		return nil, nil // empty index
	}
	if efSearch > 0 {
		// The HNSW-style efSearch slot sets the fine-probe width DIRECTLY
		// (094.4: sweeps need to tune DOWN as well as up).
		searcher.kc = efSearch
		searcher.c = max(searcher.c, 4*k)
	}
	if wProbe > 0 {
		searcher.w = wProbe
	}
	if cRerank > 0 {
		searcher.c = max(cRerank, k)
	} else if cRerank == -1 {
		searcher.noRerank = true
	}
	if epsilonSet {
		searcher.epsilon = epsilon // ≤ 0 disables pruning
	}
	results, serr := searcher.search(readTx, query, k)
	if serr != nil {
		return nil, serr
	}
	// Read-path envelope repair: a capped posting read is proof the posting is
	// past the split-dispatch envelope with its tail invisible to queries —
	// the split trigger was lost (every lifecycle that can balloon a posting
	// re-files on its own, but the cap-hit signal is the regression net for
	// the whole class). Re-file from here so the envelope heals from reads
	// instead of trusting every lifecycle forever.
	if ferr := m.spfreshFileSplitsForCapped(storage, searcher.capped); ferr != nil {
		return nil, fmt.Errorf("spfresh index %q: read-path split re-file: %w", m.Index().Name, ferr)
	}
	return results, nil
}

// ScanByDistanceOrderedStream is the RFC-156 Phase C distance-ordered STREAMING
// scan: a demand-driven cursor that widens in batches as the consumer drains it,
// bounded by the default budget cap. It shares the BY_DISTANCE TupleRange/
// IndexEntry contract with ScanByDistance — Low = (query vector), High =
// (k, kc, w, c[, ε]) — but ignores the k/c top-k caps (the budget replaces them)
// and honours only the probe knobs (kc = efSearch, w, ε). The executor routes
// an ordered-stream SPFresh plan here; HNSW (no posting cells to widen) keeps the
// fixed-horizon ScanByDistance path.
func (m *spfreshIndexMaintainer) ScanByDistanceOrderedStream(scanRange recordlayer.TupleRange, continuation []byte, scanProperties recordlayer.ScanProperties) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	return m.newOrderedStreamCursor(scanRange, defaultSPFreshStreamBudget(), continuation, scanProperties)
}

// newOrderedStreamCursor builds the streaming cursor with an explicit budget.
// ScanByDistanceOrderedStream supplies the calibrated default; white-box tests
// pass a small budget to force/observe truncation and the bounded-memory cap
// without a huge corpus.
func (m *spfreshIndexMaintainer) newOrderedStreamCursor(scanRange recordlayer.TupleRange, budget spfreshStreamBudget, continuation []byte, scanProperties recordlayer.ScanProperties) recordlayer.RecordCursor[*recordlayer.IndexEntry] {
	if scanRange.Low == nil || len(scanRange.Low) < 1 {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE stream requires query vector in TupleRange.Low"))
	}
	vecBytes, ok := scanRange.Low[0].([]byte)
	if !ok {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE stream: TupleRange.Low[0] must be []byte"))
	}
	queryVector, derr := deserializeVector(vecBytes)
	if derr != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("SPFresh BY_DISTANCE stream: invalid query vector: %w", derr))
	}
	if len(queryVector) != m.config.NumDimensions {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("spfresh index %q: query vector has %d dimensions, index has %d", m.Index().Name, len(queryVector), m.config.NumDimensions))
	}
	if len(scanRange.Low) > 1 {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](fmt.Errorf("spfresh index %q: prefixed (grouped) scans not supported in 094.1", m.Index().Name))
	}

	// High = (k, kc, w, c[, ε]). Streaming ignores k (index 0) and c (index 3) —
	// the budget cap replaces the top-k/re-rank limits — and honours only the
	// probe knobs: kc (= efSearch, index 1), w (index 2), and ε (index 4).
	efSearch, wProbe := 0, 0
	if len(scanRange.High) > 1 {
		if v, ok := asInt64(scanRange.High[1]); ok && v > 0 {
			efSearch = int(v)
		}
	}
	if len(scanRange.High) > 2 {
		if v, ok := asInt64(scanRange.High[2]); ok && v > 0 {
			wProbe = int(v)
		}
	}
	epsilon, epsilonSet := 0.0, false
	if len(scanRange.High) > 4 {
		switch v := scanRange.High[4].(type) {
		case float64:
			epsilon, epsilonSet = v, true
		case int64:
			epsilon, epsilonSet = float64(v), true
		}
	}

	skip, perr := parseStreamPosition(continuation)
	if perr != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](perr)
	}

	searcher, storage, rerr := m.resolveSearcher()
	if rerr != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](rerr)
	}
	if searcher == nil {
		return recordlayer.Empty[*recordlayer.IndexEntry]() // empty index
	}
	if efSearch > 0 {
		searcher.kc = efSearch
	}
	if wProbe > 0 {
		searcher.w = wProbe
	}
	if epsilonSet {
		searcher.epsilon = epsilon // ≤ 0 disables pruning
	}

	f, ferr := searcher.searchInit(m.ReadTransaction(scanProperties), queryVector)
	if ferr != nil {
		return recordlayer.NewErrorCursor[*recordlayer.IndexEntry](ferr)
	}
	f.streamInit(budget)
	return &spfreshStreamCursor{m: m, f: f, storage: storage, skip: skip}
}

// spfreshFileSplitsForCapped re-files split tasks for postings whose search
// fetch hit the 4×Lmax+1 cap. Conflict discipline: queries stay conflict-free
// in every steady state — the task-row gate is a SNAPSHOT read, so once a
// split is pending (the whole heal window) queries take no conflict ranges
// here; only the one query that actually files pays spfreshTaskSetIfAbsent's
// REAL read + write (the same Set-if-absent the insert-path probe uses — a
// live claim must not be clobbered). The insert path's csplit starvation
// guard applies unchanged: issuance stays paused for cells with a pausing
// coarse split (the csplit move re-files for oversized rows it relocates —
// the pause-window repair), so the read path cannot re-introduce the
// fine-split/csplit starvation the pause exists to prevent. A cap-hit on a
// FORWARD parent files a task the seal step's zombie rule deletes — no
// special case needed.
func (m *spfreshIndexMaintainer) spfreshFileSplitsForCapped(storage *spfreshStorage, capped []spfreshRouted) error {
	seen := make(map[int64]bool, len(capped))
	for _, rt := range capped {
		if seen[rt.fineID] {
			continue
		}
		seen[rt.fineID] = true
		data, gerr := m.Transaction().Snapshot().Get(storage.taskKey(spfreshTaskSplit, rt.fineID)).Get()
		if gerr != nil {
			return gerr
		}
		if data != nil {
			continue // already pending: zero conflict surface taken
		}
		// The pause check must run against the fine's CURRENT cell, not the
		// cell the (possibly stale) cache routed through: a completed coarse
		// split may have moved the fine into a cell whose own csplit is now
		// PAUSING, and checking the old cell would file a split straight
		// through the starvation guard. Snapshot resolve —
		// rare path (cap-hit only), and a fine that is gone entirely gets
		// nothing filed (its lifecycle already retired it).
		cellID, cerr := spfreshFindCentroidCellSnapshot(m.Transaction(), storage, rt.fineID, rt.cellID)
		if cerr != nil {
			if errors.Is(cerr, errSPFreshNotFound) {
				continue
			}
			return cerr
		}
		paused, perr := spfreshCSplitPaused(m.Transaction().Snapshot(), storage, cellID)
		if perr != nil {
			return perr
		}
		if paused {
			continue
		}
		filed, terr := spfreshTaskSetIfAbsent(m.Transaction(), storage, spfreshTaskSplit, rt.fineID)
		if terr != nil {
			return terr
		}
		if filed {
			m.timer.Increment(countSPFreshReadPathSplitFiles)
		}
	}
	return nil
}
