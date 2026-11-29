// Portions derived from FoundationDB Record Layer (ListCursor.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"fmt"
	"slices"
	"time"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// SPFresh query path (RFC-094 §4): route on the cached two-level table →
// fetch k_c postings in one parallel burst (snapshot reads, fetch-capped) →
// RaBitQ residual distances → exact re-rank of the top C from the fp16
// sidecar (parallel point reads). Three network round trips happy path
// (GRV + postings + re-rank); +2 RT per forwarded posting (≤ depth 2, then
// the caller refreshes); all reads snapshot — a query never conflicts with
// anything.

// spfreshSearcher executes searches against one generation's storage using a
// shared routing cache.
type spfreshSearcher struct {
	storage *spfreshStorage
	config  SPFreshConfig
	cache   *spfreshRoutingCache
	quant   *spfreshQuantizer

	// runtime knobs (RFC-094 §4 defaults; never stored)
	w        int     // coarse cells probed
	kc       int     // fine postings fetched (CAP under ε-pruning)
	c        int     // re-rank candidates
	epsilon  float64 // SPANN Eq.(3) pruning ratio ε₂; ≤ 0 disables pruning
	noRerank bool    // rank by RaBitQ estimates alone (skip the sidecar wave)

	// timer is the context's StoreTimer (nil-receiver-safe; see
	// spfresh_metrics.go for the event set).
	timer *recordlayer.StoreTimer

	// capped collects postings whose fetch returned exactly the 4×Lmax+1 cap
	// — past the split-dispatch envelope, tail invisible to this query. The
	// maintainer re-files their split tasks after the search (the read-path
	// envelope repair): the cap equals the dispatch envelope precisely so a
	// cap-hit is PROOF a split trigger was lost, never a healthy state.
	capped []spfreshRouted
}

func newSPFreshSearcher(storage *spfreshStorage, config SPFreshConfig, cache *spfreshRoutingCache) *spfreshSearcher {
	return &spfreshSearcher{
		storage: storage,
		config:  config,
		cache:   cache,
		quant:   newSPFreshQuantizer(config),
		// 094.5 freeze, from the SIFT-1M foreground-fill sweep: at kc=64,
		// w=32 buys +0.8pp recall@10 over w=16 (0.952 vs 0.944) at EQUAL
		// p50/QPS — the L1 hop is in-memory CPU, so probing more cells is
		// free until kc gates the posting reads (the 100k sweep could not
		// see this: w covered 26% of cells there vs 3% at 1M). Per-query
		// overrides ride the scan contract's High tuple (k, kc, w, c[, ε])
		// — e.g. 16/24/64 gives 0.826 at ~11 ms p50 for latency-first
		// callers (w=16, not 8, for the same reason).
		w:  spfreshDefaultProbeW,
		kc: 64,
		c:  200,
		// SPANN §4.2's published recall@10 setting: SPTAG applies
		// MaxDistRatio = 1+ε = 8 directly to SQUARED distances (see
		// spfreshPruneRouted). With pruning on, kc is a CAP, not a constant
		// cost: the paper's Fig. 2 shows 80% of SIFT-1M queries need ~6
		// posting lists while 99% need 114 — Eq. (3) gives the easy
		// majority the short probe and the hard tail the cap.
		epsilon: 7.0,
	}
}

// spfreshPruneRouted applies SPANN Eq. (3) query-aware dynamic pruning to a
// d2-ascending routed list: probe list ij ⟺ Dist(q,c_ij) ≤ (1+ε)·Dist(q,c_i1).
// Eq. (3)'s Dist is SPTAG's distance — SQUARED L2 — and the reference
// implementation applies MaxDistRatio = 1+ε directly to those squared values:
// the published ε₂=7.0 operating point is an 8× bound in d²-space (true
// distance ≈2.83×). Squaring the ratio here (an earlier reading of Eq. (3)
// as true-distance) made ε=7.0 a 64× bound that never bound anything — the
// paper review caught it via the inert 1M A/B. The pruned tail is returned
// for the starvation widening — the caller refetches it when the probed set
// can't fill the re-rank budget.
func spfreshPruneRouted(routed []spfreshRouted, epsilon float64) (probe, pruned []spfreshRouted) {
	if epsilon <= 0 || len(routed) <= 1 {
		return routed, nil
	}
	threshold := (1 + epsilon) * routed[0].d2
	cut := len(routed)
	for i := 1; i < len(routed); i++ {
		if routed[i].d2 > threshold {
			cut = i
			break
		}
	}
	return routed[:cut], routed[cut:]
}

// spfreshSearchResult is one search hit.
type spfreshSearchResult struct {
	PrimaryKey tuple.Tuple
	Distance   float64
}

// spfreshApproxHit is an approximate candidate before re-rank. span is the
// posting key's flat-packed pk suffix (see postingPKSpan) — the dedup key,
// the sidecar-key suffix, and the deterministic tie-break; it is decoded to
// a tuple only for the final k winners. Hot-loop entries (~kc·Lavg per
// query) never box a tuple.
type spfreshApproxHit struct {
	span string
	est  float64
}

// spfreshStreamHit is one entry of the streaming cursor's un-emitted, sorted
// finalized prefix: the pk span (decoded to a tuple only when actually yielded)
// and its exact (re-ranked) distance.
type spfreshStreamHit struct {
	span string
	dist float64
}

// searchInit routes, applies SPANN Eq. (3) ε-pruning, and fetches & scores the
// PROBE set, leaving the ε-pruned tail for incremental widening (RFC-156 Phase
// A). It performs no widening, forward resolution, or re-rank — those happen in
// searchNext, which knows the caller's demand (k) and so can size cTop and the
// E=k smallest queue.
func (s *spfreshSearcher) searchInit(tx fdb.ReadTransaction, query []float64) (*spfreshFrontier, error) {
	f := &spfreshFrontier{
		s:           s,
		tx:          tx,
		query:       query,
		best:        make(map[string]float64),
		residual:    make([]float64, len(query)),
		recent:      newSPFreshRecentQueue(s.w),
		scoredCells: make(map[int64]struct{}),
		spanCent:    make(map[string][]float64),
	}
	routed, err := s.cache.route(tx, s.storage, query, s.w, s.kc)
	if err != nil {
		return nil, err
	}
	if len(routed) == 0 {
		f.empty = true
		f.done = true
		return f, nil
	}

	// SPANN Eq. (3) query-aware dynamic pruning: probe only the routed lists
	// whose centroid distance is within (1+ε) of the nearest one — easy
	// queries pay a handful of range reads, hard ones the full kc cap. The
	// pruned tail is admitted by widening below if the probed set starves the
	// re-rank budget (RFC-094 §4 adaptive widening).
	probe, pruned := spfreshPruneRouted(routed, s.epsilon)
	s.timer.IncrementBy(countSPFreshPostingsProbed, int64(len(probe)))
	s.timer.IncrementBy(countSPFreshPostingsPruned, int64(len(pruned)))
	f.pruned = pruned

	// One parallel burst over the probe set (all range reads issued before any
	// resolves). The fetch cap (4×Lmax+1 rows) bounds an unmaintained posting's
	// cost to THIS query (metered, never unbounded — RFC-094 §4).
	if err := f.scoreCells(probe); err != nil {
		return nil, err
	}
	return f, nil
}

// searchNext emits the next exact-re-ranked, distance-ordered candidates, up to
// demand of them. On the first call it advances the search to the conditional
// horizon the one-shot path scans (widen the ε-pruned tail iff the probe set
// starved the re-rank budget, then resolve forwarded children) and builds the
// finalized prefix; subsequent calls stream from it. exhausted reports that the
// finalized prefix is fully drained (the routed horizon is exhausted).
//
// RFC-156 invariant 2 — re-rank only finalized prefixes: nothing is emitted
// until it is exact-sidecar-re-ranked AND the conditional horizon is exhausted
// (no un-probed cell in that horizon can contain a closer vector). No RaBitQ-
// estimate-order emission. For the wrapper (demand = k) this is byte-for-byte
// identical to the pre-refactor one-shot search.
func (s *spfreshSearcher) searchNext(f *spfreshFrontier, demand int) ([]spfreshSearchResult, bool, error) {
	if demand <= 0 {
		return nil, f.done && f.emitPos >= len(f.finalized), nil
	}
	if f.empty {
		return nil, true, nil
	}
	if !f.done {
		if err := f.advance(demand); err != nil {
			return nil, false, err
		}
	}
	end := f.emitPos + demand
	if end > len(f.finalized) {
		end = len(f.finalized)
	}
	batch := f.finalized[f.emitPos:end]
	f.emitPos = end
	return batch, f.emitPos >= len(f.finalized), nil
}

// search returns the k nearest neighbors of query. The routing cache must be
// loaded (the maintainer refreshes it off the query path).
//
// RFC-156 Phase A: search is now a thin wrapper over the resumable iterator —
// searchInit then loop searchNext until k finalized results or exhausted. It is
// the safety net: byte-for-byte identical to the pre-refactor one-shot for every
// k (RFC-156 invariant 4), proven by the parity + ε-pruning-equivalence tests.
func (s *spfreshSearcher) search(tx fdb.ReadTransaction, query []float64, k int) ([]spfreshSearchResult, error) {
	if k <= 0 {
		return nil, nil
	}
	defer s.timer.RecordSince(eventSPFreshSearch, time.Now())
	f, err := s.searchInit(tx, query)
	if err != nil {
		return nil, err
	}
	var out []spfreshSearchResult
	for len(out) < k {
		batch, exhausted, nerr := s.searchNext(f, k-len(out))
		if nerr != nil {
			return nil, nerr
		}
		out = append(out, batch...)
		if exhausted {
			break
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	if k < len(out) {
		out = out[:k]
	}
	return out, nil
}

// spfreshRecentQueue is a ring buffer of the last w traversed residual estimates
// (VBASE §4.1): M_q^s = its median once full.
type spfreshRecentQueue struct {
	buf  []float64
	w    int
	n    int
	head int
}

func newSPFreshRecentQueue(w int) *spfreshRecentQueue {
	if w < 1 {
		w = 1
	}
	return &spfreshRecentQueue{buf: make([]float64, w), w: w}
}

func (q *spfreshRecentQueue) push(v float64) {
	q.buf[q.head] = v
	q.head = (q.head + 1) % q.w
	if q.n < q.w {
		q.n++
	}
}

func (q *spfreshRecentQueue) full() bool { return q.n == q.w }

func (q *spfreshRecentQueue) median() float64 {
	tmp := append([]float64(nil), q.buf[:q.n]...)
	slices.Sort(tmp)
	return tmp[q.n/2]
}

// spfreshSmallestQueue keeps the E=k smallest residual estimates seen (VBASE
// §4.1): R_q = its max (the E-th smallest, i.e. the running k-th best) once full.
type spfreshSmallestQueue struct {
	e    int
	vals []float64 // ascending, len ≤ e
}

func newSPFreshSmallestQueue(e int) *spfreshSmallestQueue {
	if e < 1 {
		e = 1
	}
	return &spfreshSmallestQueue{e: e, vals: make([]float64, 0, e)}
}

func (q *spfreshSmallestQueue) push(v float64) {
	if len(q.vals) == q.e && v >= q.vals[len(q.vals)-1] {
		return // not among the E smallest
	}
	i, _ := slices.BinarySearch(q.vals, v)
	q.vals = append(q.vals, 0)
	copy(q.vals[i+1:], q.vals[i:])
	q.vals[i] = v
	if len(q.vals) > q.e {
		q.vals = q.vals[:q.e]
	}
}

func (q *spfreshSmallestQueue) full() bool { return len(q.vals) == q.e }

func (q *spfreshSmallestQueue) rq() float64 { return q.vals[len(q.vals)-1] }

// resolveForward point-reads the children's centroid rows using the cellID
// CARRIED IN THE HDR — never the cell the client routed through (the parent
// may itself have moved cells; RFC-094 §3/§4).
func (s *spfreshSearcher) resolveForward(tx fdb.ReadTransaction, cellID, childA, childB int64) ([]spfreshRouted, error) {
	var out []spfreshRouted
	for _, fineID := range []int64{childA, childB} {
		if fineID == 0 {
			continue
		}
		data, err := tx.Get(s.storage.centroidKey(cellID, fineID)).Get()
		if err != nil {
			return nil, fmt.Errorf("spfresh search: forward child (%d,%d): %w", cellID, fineID, err)
		}
		if data == nil {
			continue // deeper staleness: the next cache refresh re-routes
		}
		row, derr := decodeCentroidRow(data)
		if derr != nil {
			return nil, derr
		}
		vec, verr := row.vector()
		if verr != nil {
			return nil, verr
		}
		out = append(out, spfreshRouted{cellID: cellID, fineID: fineID, vec: vec})
	}
	return out, nil
}

// spfreshMetricDistance computes the exact metric distance for re-ranking.
func spfreshMetricDistance(metric VectorMetric, a, b []float64) float64 {
	return spfreshVectorDistance(a, b, metric)
}
