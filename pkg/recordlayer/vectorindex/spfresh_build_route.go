package vectorindex

import (
	"context"
	"errors"
	"fmt"
	"math"

	"fdb.dev/internal/recordlayer/rabitq"
	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/recordlayer"
)

// spfreshBuildRouter routes a vector to fine centroids two-level (RFC-099):
// the w_b nearest coarse cells, then the closure over their fines — the same
// candidate set a query would probe, not a flat scan of the global fine table.
type spfreshBuildRouter struct {
	coarseIDs    []int64
	coarseVecs   [][]float64
	cellFineIDs  map[int64][]int64
	cellFineVecs map[int64][][]float64
	// RFC-101 prune metadata, derived once from the maps above:
	// cellFineDist[cellID][j] is the L2 distance from the cell's coarse centroid
	// to its j-th fine (same order as cellFineVecs); cellRadius[cellID] is the
	// max over those. The triangle inequality d(v,f) >= |d(v,c) - d(c,f)| then
	// lets assign skip whole cells / individual fines that cannot enter the
	// pool — EXACT, so the returned top-k (and the assignment) is unchanged.
	cellFineDist map[int64][]float64
	cellRadius   map[int64]float64
	w            int
}

func (b *spfreshBuilder) buildRouter(fineIDs map[int64][]int64, fineVecs map[int64][][]float64) *spfreshBuildRouter {
	r := &spfreshBuildRouter{
		coarseIDs:    b.cellIDs,
		coarseVecs:   b.coarseVec,
		cellFineIDs:  fineIDs,
		cellFineVecs: fineVecs,
		w:            b.config.BuildAssignCells,
	}
	r.precomputePrune()
	return r
}

// precomputePrune derives the RFC-101 cell-centroid→fine L2 distances and per-cell
// radii from the router's coarse + fine maps. One pass over all fines (~6,100 at
// 1M), amortized over every per-vector assign. coarseVecs[i] is the centroid for
// coarseIDs[i] (the cell a query and the build both route on — same primitive).
func (r *spfreshBuildRouter) precomputePrune() {
	r.cellFineDist = make(map[int64][]float64, len(r.coarseIDs))
	r.cellRadius = make(map[int64]float64, len(r.coarseIDs))
	for i, cid := range r.coarseIDs {
		cvec := r.coarseVecs[i]
		fvs := r.cellFineVecs[cid]
		fd := make([]float64, len(fvs))
		maxR := 0.0
		for j, fv := range fvs {
			d := math.Sqrt(spfreshSquaredDistance(cvec, fv))
			fd[j] = d
			if d > maxR {
				maxR = d
			}
		}
		r.cellFineDist[cid] = fd
		r.cellRadius[cid] = maxR
	}
}

// assign returns the closure copy-set (fineIDs) and the fine vectors for
// residual encoding. It routes to the w_b nearest cells (two-level) and runs
// the SAME bounded-widening closure as before over their fines.
//
// The candidate pool is wider than the replica target so the closure's RNG
// rule has same-direction candidates to skip, and it widens past a fixed pool
// that would truncate just ahead of a diverse in-ratio candidate — but the
// widening is BOUNDED at two doublings (4× the base pool).
// Unbounded "widen until the ratio break" was quadratic at 1M density: hundreds
// of fines sit inside α²·d²(c1) and the RNG rejects them all as same-direction,
// so the pool doubled to the entire fine table PER VECTOR. Past the cap the
// same argument as the insert path's cap applies: under-replication only costs
// recall, never records.
//
// On the two-level restriction: the default w_b == w_q (the query probe width),
// so the build considers exactly the cells a query for this vector probes. A
// diverse replica that would land OUTSIDE those cells is not lost recall — a
// query for this vector never probes there either (and a query for some OTHER
// vector near that cell finds its own near replicas, not this one). The flat
// scan's habit of placing such far replicas was wasted work, not recall.
// Measured: recall is identical at w_b ∈ {w_q, larger, flat} even when w_b
// gathers ~20% of cells (RFC-099). NPA is split-local (NPA-bounded, SPFresh
// §3.3) and does NOT re-closure globally, so query-reachability — not NPA — is
// the justification.
func (r *spfreshBuildRouter) assign(vec []float64, rep int, alpha float64) (ids []int64, fvecs [][]float64) {
	// Two-level: the w_b nearest coarse cells (ascending d²). With fewer than
	// w_b cells (small index) this is every cell — identical to a flat scan, so
	// small indexes are unaffected.
	cells := spfreshNearestK(vec, r.coarseIDs, r.coarseVecs, r.w)

	base := spfreshClosurePool(rep)
	for pool := base; ; pool *= 2 {
		cands := r.gatherTopK(vec, cells, pool)
		kept := spfreshClosure(cands, rep, alpha)
		if len(kept) >= rep || len(cands) < pool || pool >= 4*base ||
			(len(cands) > 0 && cands[len(cands)-1].d2 > alpha*alpha*cands[0].d2) {
			for _, c := range kept {
				ids = append(ids, c.id)
				fvecs = append(fvecs, c.vec)
			}
			return ids, fvecs
		}
	}
}

// spfreshPruneLowerBound returns a GUARANTEED lower bound on the true distance
// d(v,f), given d(v,c)=dvc and d(c,f)=dcf — both rounded sqrts of dims-term
// summed squared distances. The triangle inequality gives d(v,f) >= dvc - dcf in
// exact arithmetic, but a fixed slack cannot make that safe: when dvc ≈ dcf
// (a fine almost on the query but far from its cell centroid) the subtraction
// CANCELS catastrophically and the relative error of dvc-dcf is unbounded as
// d(v,f) → 0. So we subtract an ABSOLUTE error term that scales with the
// operand magnitude (dvc+dcf), not with the difference: it bounds the two sqrt
// roundings, the dims-term squared-distance sum roundoff, and the subtraction.
// The honest per-distance relative error is ~(n/2 + 6.5)·u (Higham: tree-summed
// squared distance over n=dims lanes + the sqrt), and 2^-51 = 4u, so the
// subtracted (dims+2)·4u·(dvc+dcf) dominates that absolute perturbation of
// dvc-dcf with margin (verified: 20M adversarial trials, 0 violations, tightest
// margin ~11u below the true d²). When cancellation dominates, the returned
// bound goes <= 0 and the caller must
// not prune (it scores the fine exactly). This keeps gatherTopK EXACT for all
// float64 inputs. Real SIFT data (uint8 0..255) never cancels; this guards the
// arbitrary-magnitude float64 vectors the index accepts.
func spfreshPruneLowerBound(dvc, dcf float64, dims int) float64 {
	errAbs := (dvc + dcf) * float64(dims+2) * 0x1p-51
	return dvc - dcf - errAbs
}

// spfreshMinPrunableWorst gates the prune to the NORMAL float64 range. The
// magnitude-scaled error term in spfreshPruneLowerBound is relative, so it
// underflows in the subnormal regime (squared distances < 0x1p-1022, i.e.
// coordinates ~1e-160) and the squaring lb*lb can round up by a subnormal ulp at
// an exact tie — a wrong skip. When the pool-th best is subnormal we
// simply don't prune; the fine is scored exactly, so gatherTopK stays
// byte-identical. If worst is normal, any lb*lb that could exceed it is itself
// normal, so the proven normal-range analysis holds. No real vector data is
// subnormal (SIFT is uint8; embeddings are O(1)); this is pure exactness rigor.
const spfreshMinPrunableWorst = 0x1p-1022

// gatherTopK returns the `pool` nearest fines across the given cells, pruned by
// the L2 triangle inequality. EXACT: byte-identical to spfreshNearestK over a
// flat gather of the same cells' fines — it offers candidates in the same order
// (cell-ascending, then cellFineVecs order) and only skips fines whose
// roundoff-conservative lower bound (spfreshPruneLowerBound) already exceeds the
// pool-th best actual distance, so they could not have been in the pool. The
// prune activates only once the pool is full (and the boundary is a normal
// float, spfreshMinPrunableWorst), so it never prevents the pool from filling
// when enough fines exist (⇒ the `len < pool` widening termination in assign is
// unchanged). cells must be ascending by d².
func (r *spfreshBuildRouter) gatherTopK(vec []float64, cells []spfreshCandidate, pool int) []spfreshCandidate {
	dims := len(vec)
	top := newSpfreshBoundedTopK(pool)
	for _, cell := range cells {
		fvs := r.cellFineVecs[cell.id]
		fids := r.cellFineIDs[cell.id]
		fd := r.cellFineDist[cell.id]
		dvc := math.Sqrt(cell.d2)
		if top.full() && top.worst() >= spfreshMinPrunableWorst {
			// No fine in this cell can be closer than d(v,c) - radius(c); a
			// non-positive bound is vacuous (cancellation) and is not pruned.
			if lb := spfreshPruneLowerBound(dvc, r.cellRadius[cell.id], dims); lb > 0 && lb*lb > top.worst() {
				continue
			}
		}
		for j, fv := range fvs {
			if top.full() && top.worst() >= spfreshMinPrunableWorst {
				if lb := spfreshPruneLowerBound(dvc, fd[j], dims); lb > 0 && lb*lb > top.worst() {
					continue
				}
			}
			top.offer(fids[j], spfreshSquaredDistance(vec, fv), fv)
		}
	}
	return top.out
}

// waveB claims the cell, REAL-reads its full staging range (the conflict
// fence for stragglers committing during the window; stragglers that
// committed before are returned as data and processed — RFC-094 §8),
// closure-assigns every staged vector across the global table, writes
// postings + membership + counter ADDs, clears staging, and advances the task
// to FINALIZED. commit_unknown idempotence: ADDs may double-count on retry —
// counters are advisory and reconcile at the first split/merge; posting/
// membership Sets are idempotent.
func (b *spfreshBuilder) waveB(ctx context.Context, cellID int64, router *spfreshBuildRouter) error {
	quantizer := b.newQuantizer()
	return spfreshRun(ctx, b.db, func(rtx *recordlayer.FDBRecordContext) error {
		tx := rtx.Transaction()
		if terr := spfreshVerifyBuilderToken(tx, b.storage, b.token); terr != nil {
			return terr
		}
		row, err := spfreshTaskClaim(tx, b.storage, spfreshTaskCellfin, cellID, b.owner, spfreshLeaseDeadline(), spfreshNowMs())
		if err != nil {
			if errors.Is(err, errSPFreshNotFound) {
				// The flip cleared the Cellfin rows: the build already
				// published — a late retry of this wave is a no-op.
				return nil
			}
			return err
		}
		if row.state == spfreshCellfinFinalized {
			return nil // re-run of a finished cell: no-op
		}
		if row.state != spfreshCellfinCentroidsDone {
			return fmt.Errorf("spfresh build: wave B before wave A for cell %d (state %d)", cellID, row.state)
		}

		pks, vecBytes, err := spfreshLoadStagingCell(tx, b.storage, cellID)
		if err != nil {
			return err
		}
		counterDeltas := make(map[int64]int64)
		for i, pk := range pks {
			vec, derr := vectorcodec.Deserialize(vecBytes[i])
			if derr != nil {
				return derr
			}
			ids, fvecs := router.assign(vec, b.config.Replication, b.config.Alpha)
			for j, fineID := range ids {
				residual := make([]float64, len(vec))
				for d := range vec {
					residual[d] = vec[d] - fvecs[j][d]
				}
				tx.Set(b.storage.postingKey(fineID, pk), quantizer.Encode(residual))
				counterDeltas[fineID]++
			}
			tx.Set(b.storage.membershipKey(pk), encodeMembership(ids))
		}
		for fineID, delta := range counterDeltas {
			spfreshCounterAdd(tx, b.storage, spfreshCounterFine, fineID, delta)
		}

		// Clear staging in this same closing tx; the REAL staging read above
		// covers the whole range.
		r, rerr := b.storage.stagingCellRange(cellID)
		if rerr != nil {
			return rerr
		}
		tx.ClearRange(r)

		row.state = spfreshCellfinFinalized
		tx.Set(b.storage.taskKey(spfreshTaskCellfin, cellID), encodeTaskRow(row))
		return nil
	})
}

func (b *spfreshBuilder) newQuantizer() *spfreshQuantizer {
	return newSPFreshQuantizer(b.config)
}

// spfreshQuantizer wraps the RaBitQ quantizer for posting residual codes.
type spfreshQuantizer struct {
	q      VectorQuantizer
	config SPFreshConfig
}

func newSPFreshQuantizer(config SPFreshConfig) *spfreshQuantizer {
	return &spfreshQuantizer{q: spfreshNewRaBitQ(config), config: config}
}

func (s *spfreshQuantizer) Encode(residual []float64) []byte {
	return s.q.Encode(residual)
}

// scorer returns a per-query estimate function: allocation-free across codes
// when the quantizer is RaBitQ (the posting-scan hot path — 094.4), falling
// back to the general Distance for any other VectorQuantizer.
func (s *spfreshQuantizer) scorer(residualQuery []float64, dims int) func(code []byte) (float64, error) {
	// Cosine + zero RESIDUAL is a legitimate SPFresh input (the query equals
	// a centroid — e.g. querying the first inserted vector), but the RaBitQ
	// estimator rejects zero-norm cosine queries by design. The cosine
	// estimate formula is 0.5·euclideanSquare, and at a zero query that
	// degenerates to 0.5·‖residual_c‖² — so score these codes with the
	// EUCLIDEAN estimator (no zero-query guard, identical encoded fields)
	// and keep the 0.5 cosine scale: the estimates stay monotone within the
	// posting AND comparable across postings (a constant best-case estimate
	// here created an Lmax-sized tie that could evict the true match from
	// the top-C cut before the exact re-rank).
	if s.config.Metric == VectorMetricCosine {
		var norm float64
		for _, v := range residualQuery {
			norm += v * v
		}
		if !(norm > 0) {
			sc := rabitq.NewQuantizer(rabitq.MetricEuclidean, s.config.NumExBits).NewScorer(residualQuery)
			return func(code []byte) (float64, error) {
				est, err := sc.Score(code, dims)
				return 0.5 * est, err
			}
		}
	}
	if rq, ok := s.q.(*rabitq.Quantizer); ok {
		sc := rq.NewScorer(residualQuery)
		return func(code []byte) (float64, error) { return sc.Score(code, dims) }
	}
	return func(code []byte) (float64, error) { return s.q.Distance(residualQuery, code, dims) }
}

// Distance estimates the metric distance between a residual query (q − c) and
// a stored residual code (v − c). For Euclidean this equals dist(q, v).
func (s *spfreshQuantizer) Distance(residualQuery []float64, code []byte, dims int) (float64, error) {
	return s.q.Distance(residualQuery, code, dims)
}

// spfreshLeaseDurationMs is the task-lease length (RFC-094 §6 — long enough
// to cover a multi-tx lifecycle; an executor that dies mid-lifecycle has its
// lease reclaimed after it expires). Var, not const, so concurrency tests can
// force mid-lifecycle takeover between two executors with a short lease.
var spfreshLeaseDurationMs int64 = 60_000

func spfreshLeaseDeadline() int64 { return spfreshNowMs() + spfreshLeaseDurationMs }

// spfreshSealSplitGapHook, when non-nil, fires in the window between a SPLIT
// task's successful SEAL (which claimed the lease) and its SPLIT re-claim. It
// is nil in production; it exists so a test can deterministically inject a
// foreign lease takeover in exactly that window — the seal→split race that,
// under genuine concurrency, makes spfreshSplitFine's re-claim return
// errSPFreshLeaseHeld. Without the seam the race is only reproducible by timing.
var spfreshSealSplitGapHook func(cellID, fineID int64)
