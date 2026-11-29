// Portions derived from FoundationDB Record Layer (ListCursor.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// spfreshFrontier is the resumable, in-memory state of one SPFresh search
// (RFC-156 Phase A). It reframes the index as a distance-*ordering* provider
// with an Open/Next iterator rather than a one-shot top-k black box, mapping
// onto VBASE's partition-index instantiation (docs/vbase-osdi-2023.md §3.1):
// E = k, w = the vectors in the probed clusters; Phase 1 = choosing the m
// nearest cells, Phase 2 = scanning them.
//
// State retained (and ONLY this — memory is O(best + cTop), never O(corpus),
// RFC-156 invariant 5): the ε-pruned tail (d2-ascending) plus the position
// widening has reached in it; the min-estimate dedup map keyed by pk span; the
// forwarded-child queue; the relaxed-monotonicity queues (recentQueue M_q^s,
// smallestQueue R_q); and the finalized (exact re-ranked, distance-ordered)
// prefix streamed out so far. Lives for one query's lifecycle only — never
// serialized into a continuation (mirrors Java's ListCursor; wire-format
// untouched, RFC-156 §1).
type spfreshFrontier struct {
	s     *spfreshSearcher
	tx    fdb.ReadTransaction
	query []float64

	// pruned is the ε-pruned tail (d2-ascending) the probe set left behind;
	// tailPos is how far widening has admitted it. The probe set was scored at
	// init and is not retained as a list — its candidates live in best.
	pruned  []spfreshRouted
	tailPos int

	// best is the residual-estimate dedup map keyed by the raw pk span (the
	// flat-packed pk suffix, see postingPKSpan): min-estimate across closure
	// replicas (RFC-094 §4/§7). Lookups with the string(span) conversion never
	// allocate; assignments copy the span to an owned string. Nothing in the
	// hot loop decodes a tuple. Bounded by distinct candidates seen.
	best     map[string]float64
	residual []float64 // scratch, reused per posting

	// forwards are stale-cache HDR redirects (SEALED→FORWARD) discovered while
	// scanning; their child centroids are point-read inline (resolveForward,
	// +1 RT) and their postings fetched in one burst at finalize time.
	forwards         []spfreshRouted
	forwardsResolved bool

	// Relaxed-monotonicity queues (VBASE §4.1, Eq. 3). recentQueue holds the
	// last w traversed estimates → M_q^s is its median; smallestQueue keeps the
	// E=k smallest estimates → R_q is its max (the current k-th best). Phase 2
	// ⟺ M_q^s > R_q: the recently-traversed cells no longer beat the running
	// k-th best. These are PHASE-A TELEMETRY ONLY (countSPFreshPhase2Reached) —
	// neither the one-shot wrapper nor the Phase C streaming cursor early-stops on
	// phase2: the wrapper always scans its full conditional horizon, and the
	// streaming cursor terminates on the emission barrier + budget/exhaustion (see
	// spfresh_stream.go). recentQueue is sized at init (w = probe width);
	// smallestQueue at the first searchNext, then seeded from the probe estimates.
	recent   *spfreshRecentQueue
	smallest *spfreshSmallestQueue
	phase2   bool

	// Finalization. cTop = max(c, demand) is the top-C budget; finalized is the
	// exact re-ranked, distance-ordered winners; emitPos streams them across
	// searchNext calls. done is set once the conditional horizon the one-shot
	// path scans (probe + widen-if-starved + forwards) is exhausted and
	// finalized is built — only then is a result guaranteed in true distance
	// order (RFC-156 invariant 2: emit only exact-re-ranked finalized prefixes).
	cTop      int
	finalized []spfreshSearchResult
	emitPos   int
	done      bool

	empty bool // route returned nothing — nothing to emit, exhausted immediately

	// ---- RFC-156 Phase C streaming-cursor state (unused by the one-shot wrapper) ----
	// All of this stays O(budget): bounded by the candidate/cell budget caps, never
	// O(corpus). scoredCells dedups posting reads across the probe set, the ε-pruned
	// tail, and the all-cells re-route so widening never re-scores a cell.
	scoredCells map[int64]struct{} // fineIDs whose posting list has been scored

	// reranked caches each candidate's EXACT (sidecar) distance so re-rank fires
	// once per span across the whole stream (total reads ≤ candidate budget);
	// deleted holds spans whose sidecar vanished between bursts; emittedSpans holds
	// spans already yielded (positional dedup + never-drop-a-later-closer-row).
	reranked     map[string]float64
	deleted      map[string]struct{}
	emittedSpans map[string]struct{}

	// spanCent maps each candidate span to the (shared, read-only) centroid vector
	// of the min-estimate replica that scored it — so the emission barrier can
	// compute that member's residual ‖v−c‖ at re-rank time. maxResidual is the
	// largest residual seen; the Euclidean barrier B = nextCentroidDist −
	// maxResidual corrects for NEAR-SIDE members (closer to the query than their
	// own centroid) that a pure-centroid barrier emits out of order. This is NOT an
	// unconditional triangle bound (maxResidual is a running max over already-scored
	// members); its soundness rests on SPANN's (1+ε) closure replication — a
	// boundary member is replicated into its near centroid and scored early, so
	// maxResidual has converged before far cells admit — plus LIRE's roughly-uniform
	// cell radii. See nextCellBarrier for the full argument. Populated
	// unconditionally (searchInit) so the probe set is covered; the wrapper ignores it.
	spanCent    map[string][]float64
	maxResidual float64

	// The all-cells re-route admitted in d2 order once the ε-pruned tail drains.
	widenRouted        []spfreshRouted
	widenPos           int
	widenRerouted      bool
	widenRouteComplete bool // the re-route returned the COMPLETE centroid set (not budget-capped)

	cellsProbed   int
	maxCells      int // budget: max posting cells probed
	maxCandidates int // budget: max distinct candidates retained
	widenBatch    int // cells admitted per widen step
	budgetHit     bool
	streamExhaust bool

	// streamFinalized is the current un-emitted, exact-distance-sorted prefix; it
	// is rebuilt from (best \ emitted \ deleted) after each widen and drained
	// positionally. peakBest tracks the high-water dedup-map size (the memory
	// assertion: it must stay ≤ candidate budget + one batch, never grow with the
	// corpus).
	streamFinalized []spfreshStreamHit
	streamPos       int
	streamStarted   bool // the probe's finalized prefix has been built+drained at least once
	streamFlushed   bool // the final B=+inf flush has run (all held candidates released in order)
	peakBest        int

	// barrierEnabled gates the early-streaming emission barrier to metrics where
	// the residual-margin (reverse-triangle) bound is valid — EUCLIDEAN only (see
	// streamInit). For every other metric the cursor holds ALL candidates until the
	// terminal and flushes the full sorted scanned set (materialize-then-emit),
	// which is EXACT for any metric. disableNearSide forces the pure-centroid
	// barrier (maxResidual treated as 0) — test-only, for the ablation proving the
	// −maxResidual near-side correction is load-bearing.
	barrierEnabled  bool
	disableNearSide bool
}

// advance scans the conditional horizon the one-shot path scans — probe (done
// at init) + the ε-pruned tail iff the probe set starved the re-rank budget +
// forwarded children — then builds the exact re-ranked, distance-ordered
// finalized prefix. Called once per frontier (guarded by done).
//
// RFC-156 invariants: the widen DECISION mirrors the one-shot exactly (checked
// once on the post-probe best size; cf. the comment below), and the starved-widen
// fetches the whole pruned tail in ONE parallel burst — byte-for-byte the one-shot
// spfreshPruneRouted + fetch-all (best is a min-est dedup map; a cell pruned at a
// tighter R_q stays pruned). The relaxed-monotonicity queues (refreshPhase2) are
// fed here but are PHASE-A TELEMETRY ONLY — they never truncate this exact
// horizon (the wrapper must stay byte-for-byte identical to the one-shot,
// invariant 4). The Phase C streaming cursor does NOT consult f.phase2 either: it
// emits exact-distance-ordered results gated by the relaxed-monotonicity EMISSION
// BARRIER (B = nextCentroidDist − maxResidual; see spfresh_stream.go), holding
// candidates ≥ B and flushing all at B=+inf on budget/exhaustion — there is no
// phase2-driven early stop anywhere. countSPFreshPhase2Reached remains a pure
// observability counter.
func (f *spfreshFrontier) advance(demand int) error {
	s := f.s
	// cTop = max(s.c, k): gating widening on s.c alone skipped the pruned tail
	// once the probe set hit the rerank budget, so a k > s.c scan could return
	// fewer than k rows even with enough records in the pruned postings.
	// cTop is reused at the top-C cut in finalize.
	cTop := s.c
	if cTop < demand {
		cTop = demand
	}
	f.cTop = cTop

	// Size the E=k smallest queue now that the demand is known, and seed it from
	// the probe estimates already deduped into best (it keeps only the E
	// smallest, so seeding from best is equivalent to having fed every probe
	// estimate). recentQueue was fed during the probe scan at init.
	f.smallest = newSPFreshSmallestQueue(demand)
	for _, est := range f.best {
		f.smallest.push(est)
	}
	f.refreshPhase2()

	// ε-pruning starvation widening (RFC-094 §4): if the pruned probe set can't
	// fill the re-rank budget, admit the pruned tail too — only on starved
	// queries, never beyond the kc cap. The decision is made ONCE on the
	// post-probe best size (one-shot semantics: it fetched the WHOLE pruned tail
	// when starved, not "until best ≥ cTop"). The wrapper widens the whole tail in
	// ONE parallel burst — byte-for-byte the pre-refactor fetchAndScore(pruned),
	// one RTT not one-per-cell. True per-step, demand-driven widening is the Phase C
	// streaming cursor's job (it pulls the tail incrementally across OnNext calls,
	// gated by the emission barrier — not by phase2); Phase A scans the full horizon
	// up front to guarantee wrapper parity (invariant 4).
	if f.tailPos < len(f.pruned) && len(f.best) < cTop {
		s.timer.Increment(countSPFreshStarvationWiden)
		if err := f.scoreCells(f.pruned[f.tailPos:]); err != nil {
			return err
		}
		f.tailPos = len(f.pruned)
		f.refreshPhase2()
	}

	// Resolve forwarded children: one more parallel burst (depth 1; deeper
	// chains are the caller's refresh signal — we treat children's own HDRs as
	// absent entries there and rely on the next refresh, bounded per spec).
	if !f.forwardsResolved {
		if err := f.resolveForwardPostings(); err != nil {
			return err
		}
		f.forwardsResolved = true
	}

	if err := f.finalize(); err != nil {
		return err
	}
	f.done = true
	return nil
}

// scoreCells fetches each cell's posting list in one parallel burst (all range
// reads issued before any resolves) and scores its entries into best, queuing
// forwarded children and feeding the relaxed-monotonicity queues. The fetch cap
// (4×Lmax+1 rows) bounds an unmaintained posting's cost to THIS query.
func (f *spfreshFrontier) scoreCells(cells []spfreshRouted) error {
	s := f.s
	limit := 4*s.config.Lmax + 1
	type postingFetch struct {
		routed spfreshRouted
		future fdb.RangeResult
	}
	fetches := make([]postingFetch, 0, len(cells))
	for _, rt := range cells {
		r, rerr := s.storage.postingRange(rt.fineID)
		if rerr != nil {
			return rerr
		}
		if f.scoredCells != nil {
			f.scoredCells[rt.fineID] = struct{}{}
		}
		fetches = append(fetches, postingFetch{
			routed: rt,
			future: f.tx.GetRange(r, fdb.RangeOptions{Limit: limit, Mode: fdb.StreamingModeWantAll}),
		})
	}
	for _, ft := range fetches {
		kvs, kerr := ft.future.GetSliceWithError()
		if kerr != nil {
			return fmt.Errorf("spfresh search: posting %d: %w", ft.routed.fineID, kerr)
		}
		s.timer.IncrementBy(countSPFreshEntriesScanned, int64(len(kvs)))
		if len(kvs) == limit {
			s.timer.Increment(countSPFreshCappedPostingReads)
			s.capped = append(s.capped, ft.routed)
		}
		for d := range f.query {
			f.residual[d] = f.query[d] - ft.routed.vec[d]
		}
		// One scorer per posting: the residual query's self-dot and the code
		// buffer are computed once and reused across the posting's codes (the
		// per-code allocation path dominated estimate CPU — 094.4).
		score := s.quant.scorer(f.residual, s.config.NumDimensions)
		prefixLen := len(s.storage.postings.Pack(tuple.Tuple{ft.routed.fineID}))
		for _, kv := range kvs {
			span, isEntry, perr := s.storage.postingPKSpan(kv.Key, prefixLen)
			if perr != nil {
				return perr
			}
			if !isEntry {
				// Forwarded posting (split landed inside our staleness window):
				// queue the children, resolved before finalize (+2 RT bounded).
				cellID, childA, childB, herr := decodePostingHDR(kv.Value)
				if herr != nil {
					return herr
				}
				fwd, ferr := s.resolveForward(f.tx, cellID, childA, childB)
				if ferr != nil {
					return ferr
				}
				f.forwards = append(f.forwards, fwd...)
				continue
			}
			est, derr := score(kv.Value)
			if derr != nil {
				return derr
			}
			// observe() feeds the relaxed-monotonicity queues that ONLY the one-shot
			// path's refreshPhase2 telemetry consults. The streaming cursor never
			// calls refreshPhase2 (it terminates on the emission barrier + budget), so
			// feeding the queues during a streaming WIDEN burst is dead work.
			// f.reranked is allocated only by streamInit (nil through searchInit's
			// probe and the one-shot finalize widen), so it is the precise "streaming,
			// post-init" gate — behaviour-preserving (phase2 never latched here).
			if f.reranked == nil {
				f.observe(est)
			}
			key := string(span)
			if cur, ok := f.best[key]; !ok || est < cur {
				f.best[key] = est
				if f.spanCent != nil {
					f.spanCent[key] = ft.routed.vec // min-estimate replica's centroid
				}
			}
		}
	}
	return nil
}

// resolveForwardPostings fetches the postings of the forwarded children queued
// during scanning, in one parallel burst, scoring them into best (RFC-156
// invariant 3 — HDR / forwarded-child handling, identical to the one-shot path:
// the parent contributes no entries post-FORWARD, depth-2 chains defer to the
// next cache refresh).
func (f *spfreshFrontier) resolveForwardPostings() error {
	s := f.s
	s.timer.IncrementBy(countSPFreshForwardFollows, int64(len(f.forwards)))
	if len(f.forwards) == 0 {
		return nil
	}
	limit := 4*s.config.Lmax + 1
	type fwdFetch struct {
		routed spfreshRouted
		future fdb.RangeResult
	}
	ff := make([]fwdFetch, 0, len(f.forwards))
	for _, rt := range f.forwards {
		r, rerr := s.storage.postingRange(rt.fineID)
		if rerr != nil {
			return rerr
		}
		if f.scoredCells != nil {
			f.scoredCells[rt.fineID] = struct{}{}
		}
		ff = append(ff, fwdFetch{routed: rt, future: f.tx.GetRange(r, fdb.RangeOptions{Limit: limit, Mode: fdb.StreamingModeWantAll})})
	}
	for _, ft := range ff {
		kvs, kerr := ft.future.GetSliceWithError()
		if kerr != nil {
			return fmt.Errorf("spfresh search: forwarded posting %d: %w", ft.routed.fineID, kerr)
		}
		if len(kvs) == limit {
			s.timer.Increment(countSPFreshCappedPostingReads)
			s.capped = append(s.capped, ft.routed)
		}
		for d := range f.query {
			f.residual[d] = f.query[d] - ft.routed.vec[d]
		}
		score := s.quant.scorer(f.residual, s.config.NumDimensions)
		prefixLen := len(s.storage.postings.Pack(tuple.Tuple{ft.routed.fineID}))
		for _, kv := range kvs {
			span, isEntry, perr := s.storage.postingPKSpan(kv.Key, prefixLen)
			if perr != nil || !isEntry {
				continue // chain depth 2: next refresh handles it
			}
			est, derr := score(kv.Value)
			if derr != nil {
				return derr
			}
			// Streaming-widen observe() is dead work — see scoreCells (the gate is
			// f.reranked==nil ⟺ not a post-streamInit streaming burst).
			if f.reranked == nil {
				f.observe(est)
			}
			key := string(span)
			if cur, ok := f.best[key]; !ok || est < cur {
				f.best[key] = est
				if f.spanCent != nil {
					f.spanCent[key] = ft.routed.vec // min-estimate replica's centroid
				}
			}
		}
	}
	return nil
}

// finalize builds the exact re-ranked, distance-ordered prefix over the scored
// horizon: top-C by RaBitQ estimate (deterministic span tie-break), then exact
// re-rank from the fp16 sidecar, then re-sort by true distance. This is the
// re-rank-only-finalized-prefix step (RFC-156 invariant 2) — it runs once the
// conditional horizon is exhausted, so the emitted order is true distance order,
// never RaBitQ-estimate order.
func (f *spfreshFrontier) finalize() error {
	s := f.s
	if len(f.best) == 0 {
		f.finalized = nil
		return nil
	}
	// Top-C by estimate; deterministic span tie-break.
	hits := make([]spfreshApproxHit, 0, len(f.best))
	for span, est := range f.best {
		hits = append(hits, spfreshApproxHit{span: span, est: est})
	}
	slices.SortFunc(hits, func(a, b spfreshApproxHit) int {
		if c := cmp.Compare(a.est, b.est); c != 0 {
			return c
		}
		return strings.Compare(a.span, b.span)
	})
	if f.cTop < len(hits) {
		hits = hits[:f.cTop]
	}

	// Exact re-rank from the fp16 sidecar (parallel point reads; the sidecar
	// key is built straight from the span — no decode). With the sidecar
	// disabled the estimates stand (the maintainer's record-read fallback
	// arrives with the maintainer slice).
	if s.config.Sidecar && !s.noRerank {
		s.timer.IncrementBy(countSPFreshRerankReads, int64(len(hits)))
		futures := make([]fdb.FutureByteSlice, len(hits))
		for i, h := range hits {
			futures[i] = f.tx.Get(s.storage.sidecarKeyFromSpan(h.span))
		}
		kept := hits[:0]
		for i, h := range hits {
			data, gerr := futures[i].Get()
			if gerr != nil {
				return fmt.Errorf("spfresh search: sidecar read: %w", gerr)
			}
			if data == nil {
				continue // deleted between bursts: skip
			}
			vec, derr := vectorcodec.Deserialize(data)
			if derr != nil {
				return derr
			}
			h.est = spfreshMetricDistance(s.config.Metric, f.query, vec)
			kept = append(kept, h)
		}
		hits = kept
		slices.SortFunc(hits, func(a, b spfreshApproxHit) int {
			if c := cmp.Compare(a.est, b.est); c != 0 {
				return c
			}
			return strings.Compare(a.span, b.span)
		})
	}

	// Decode pk tuples for the finalized winners (the span is the flat-packed
	// pk; ~cTop decodes per query vs one per scanned posting entry).
	results := make([]spfreshSearchResult, 0, len(hits))
	for _, h := range hits {
		pk, derr := tuple.Unpack([]byte(h.span))
		if derr != nil {
			return fmt.Errorf("spfresh search: decode winner pk: %w", derr)
		}
		results = append(results, spfreshSearchResult{PrimaryKey: pk, Distance: h.est})
	}
	f.finalized = results
	return nil
}

// observe feeds one residual-estimate observation into the relaxed-monotonicity
// queues (VBASE §4.1): recentQueue (the last w traversed estimates) and, once
// sized at the first searchNext, smallestQueue (the E=k smallest).
func (f *spfreshFrontier) observe(est float64) {
	f.recent.push(est)
	if f.smallest != nil {
		f.smallest.push(est)
	}
}

// refreshPhase2 latches Phase 2 (VBASE Eq. 3: M_q^s > R_q) once both queues are
// full — the median of recently-traversed estimates exceeds the current k-th
// best. TELEMETRY ONLY (countSPFreshPhase2Reached): nothing consults f.phase2 as
// a stop signal. The one-shot wrapper always scans its full conditional horizon;
// the Phase C streaming cursor terminates on the relaxed-monotonicity EMISSION
// BARRIER plus the budget/exhaustion caps (spfresh_stream.go), NOT on phase2.
func (f *spfreshFrontier) refreshPhase2() {
	if f.phase2 || f.smallest == nil || !f.smallest.full() || !f.recent.full() {
		return
	}
	if f.recent.median() > f.smallest.rq() {
		f.phase2 = true
		f.s.timer.Increment(countSPFreshPhase2Reached)
	}
}
