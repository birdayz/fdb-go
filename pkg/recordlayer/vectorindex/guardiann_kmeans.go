// Portions derived from FoundationDB Record Layer (KMeans.java,
// PartitionEvaluator.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"math"

	"fdb.dev/internal/recordlayer/rabitq"
	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/recordlayer"
)

// Java package com.apple.foundationdb.kmeans: KMeans.fit and
// PartitionEvaluator, over GuardiANN vector references.

type kMeansResult struct {
	centroids    []gVector
	clusterSizes []int
	assignment   []int
	distances    []float64
	objective    float64
}

// kMeansFit is KMeans.fit with lambda 0 (GuardiANN's call): k-means++
// initialisation, Lloyd iterations, and the best of maxRestarts+1 runs.
func kMeansFit(random *splittableRandom, codec *guardiannVectorCodec, vectors []gVector, k, maxIterations, maxRestarts int) (kMeansResult, error) {
	return kMeansLloyd(random, codec, vectors, k, maxIterations, maxRestarts, true)
}

// kMeansLloyd is kMeansFit; without stopWhenStable every restart runs all
// maxIterations, the work the peel's admission bounds.
func kMeansLloyd(random *splittableRandom, codec *guardiannVectorCodec, vectors []gVector, k, maxIterations, maxRestarts int, stopWhenStable bool) (kMeansResult, error) {
	switch {
	case k < 1:
		return kMeansResult{}, &recordlayer.IllegalArgumentError{Message: "k must be >= 1"}
	case len(vectors) < k:
		return kMeansResult{}, &recordlayer.IllegalArgumentError{Message: "vectors.size() must be >= k"}
	case maxIterations < 1:
		return kMeansResult{}, &recordlayer.IllegalArgumentError{Message: "maxIterations must be >= 1"}
	case maxRestarts < 0:
		return kMeansResult{}, &recordlayer.IllegalArgumentError{Message: "maxRestarts must be >= 0"}
	}
	l := newLloyd(kMeansAdapter{codec: codec}, vectors)
	n := len(vectors)
	dims := len(vectors[0].data)
	if k == 1 {
		return kMeansSingleCentroid(l, vectors, dims)
	}
	centroids, next := make([][]float64, k), make([][]float64, k)
	for c := range next {
		centroids[c], next[c] = make([]float64, dims), make([]float64, dims)
	}
	assignment, distances := make([]int, n), make([]float64, n)
	projected, sizes := make([]int, k), make([]int, k)
	best := kMeansResult{
		centroids: make([]gVector, k), clusterSizes: make([]int, k),
		assignment: make([]int, n), distances: make([]float64, n),
	}
	for c := range best.centroids {
		best.centroids[c] = gVector{data: make([]float64, dims), typ: vectorcodec.TypeDouble}
	}
	for r := 0; r <= maxRestarts; r++ {
		seeded, err := l.initKMeansPP(random, centroids)
		if err != nil {
			return kMeansResult{}, err
		}
		for i := range assignment {
			assignment[i] = -1
		}
		for iteration := 0; iteration < maxIterations; iteration++ {
			clear(projected)
			for c := range next {
				clear(next[c])
			}
			changed, err := l.assign(centroids, seeded, assignment, projected, next, nil)
			if err != nil {
				return kMeansResult{}, err
			}
			seeded = nil
			copy(sizes, projected)
			if changed == 0 && stopWhenStable {
				break
			}
			if err := updateKMeansCentroids(l, vectors, centroids, next, sizes); err != nil {
				return kMeansResult{}, err
			}
			centroids, next = next, centroids
		}
		clear(projected)
		if _, err = l.assign(centroids, nil, assignment, projected, nil, distances); err != nil {
			return kMeansResult{}, err
		}
		objective := 0.0
		for _, d := range distances {
			objective += d
		}
		if r == 0 || objective < best.objective {
			best.objective = objective
			copy(best.clusterSizes, projected)
			copy(best.assignment, assignment)
			copy(best.distances, distances)
			for c, centroid := range centroids {
				copy(best.centroids[c].data, centroid)
			}
		}
	}
	return best, nil
}

func kMeansSingleCentroid(l *lloyd, vectors []gVector, dims int) (kMeansResult, error) {
	n := len(vectors)
	centroid := make([]float64, dims)
	for _, v := range vectors {
		addInto(centroid, v.data)
	}
	scale(centroid, 1/float64(n))
	if l.a.meaninglessNorm(centroid) {
		index, err := l.farthest([][]float64{centroid})
		if err != nil {
			return kMeansResult{}, err
		}
		copy(centroid, vectors[index].data)
	} else {
		l.a.renormalize(centroid)
	}
	res := kMeansResult{
		centroids: []gVector{{data: centroid, typ: vectorcodec.TypeDouble}}, clusterSizes: []int{n},
		assignment: make([]int, n), distances: make([]float64, n),
	}
	if err := l.objectivesTo(centroid, res.distances); err != nil {
		return kMeansResult{}, err
	}
	for _, d := range res.distances {
		res.objective += d
	}
	return res, nil
}

func updateKMeansCentroids(l *lloyd, vectors []gVector, centroids, next [][]float64, sizes []int) error {
	for c := range centroids {
		if sizes[c] == 0 {
			index, err := l.farthest(centroids)
			if err != nil {
				return err
			}
			copy(next[c], vectors[index].data)
			sizes[c] = 1
			continue
		}
		scale(next[c], 1/float64(sizes[c]))
		if l.a.meaninglessNorm(next[c]) {
			index, err := l.farthest(centroids)
			if err != nil {
				return err
			}
			copy(next[c], vectors[index].data)
		} else {
			l.a.renormalize(next[c])
		}
	}
	return nil
}

// Kept out of line, as l2SquaredSequentialPair; the loop around it runs faster.
//
//go:noinline
func addInto(dst, v []float64) {
	if len(v) < len(dst) {
		panic("addInto: vector shorter than sum")
	}
	v = v[:len(dst)]
	for i := range dst {
		dst[i] += v[i]
	}
}

// addInto4 is addInto of a, b, c and d in turn, in one pass over dst.
//
//go:noinline
func addInto4(dst, a, b, c, d []float64) {
	n := len(dst)
	if len(a) < n || len(b) < n || len(c) < n || len(d) < n {
		panic("addInto4: vector shorter than sum")
	}
	a, b, c, d = a[:n], b[:n], c[:n], d[:n]
	for i, s := range dst {
		dst[i] = s + a[i] + b[i] + c[i] + d[i]
	}
}

func scale(v []float64, f float64) {
	for i := range v {
		v[i] *= f
	}
}

// objKind is how a vector's objective is computed: by a kernel, or else by
// baseObjective.
type objKind uint8

const (
	objGeneral objKind = iota
	objL2              // l2SquaredSequential
	objCosine          // javaMetricDistance's cosine, from the vector's squared norm
	objCode            // the RaBitQ estimate, from the vector's decoded code
)

// lloyd is a fit's vectors with what their objectives reuse: each vector's
// kind and, for plain cosine, its squared norm; and the buffers its restarts
// reuse.
type lloyd struct {
	a       kMeansAdapter
	vectors []gVector
	kinds   []objKind
	norms   []float64
	scorers []*rabitq.Scorer // by target slot
	targets []target
	pending [][]int      // vectors assign has yet to sum, by centroid
	seeded  [2][]float64 // initKMeansPP's k = 2 result
	weights []float64    // k > 2 seeding
	latest  []float64
	// rows[j] is every vector's objective against vectors[j]: a k = 2
	// restart's seeds are vectors, so its seeding and first assignment read
	// rows, computed once per fit.
	rows      [][]float64
	rowFloats int
}

// rowCacheFloats bounds the row cache at 16 MiB; past it rows are recomputed.
const rowCacheFloats = 1 << 21

func newLloyd(a kMeansAdapter, vectors []gVector) *lloyd {
	l := &lloyd{a: a, vectors: vectors, kinds: make([]objKind, len(vectors)), rows: make([][]float64, len(vectors))}
	if a.plainCosine() {
		l.norms = make([]float64, len(vectors))
	}
	for i, v := range vectors {
		switch {
		case l.norms != nil:
			l.kinds[i], l.norms[i] = objCosine, dotSequential(v.data, v.data)
		case a.codec.quantizer != nil && v.typ == rabitq.TypeByte && v.code != nil:
			l.kinds[i] = objCode
		case a.sequentialL2(v):
			l.kinds[i] = objL2
		}
	}
	return l
}

// target is what objectives against one centroid share.
type target struct {
	c      []float64
	norm   float64        // its squared norm, for cosine
	scorer *rabitq.Scorer // its RaBitQ scorer
}

// target is c's target, whose scorer is the one at slot, reset to c: slot 0
// serves objectivesTo, slot c+1 assign's centroid c.
func (l *lloyd) target(c []float64, slot int) target {
	t := target{c: c}
	if l.norms != nil {
		t.norm = dotSequential(c, c)
	}
	if q := l.a.codec.quantizer; q != nil {
		for len(l.scorers) <= slot {
			l.scorers = append(l.scorers, nil)
		}
		if l.scorers[slot] == nil {
			l.scorers[slot] = q.NewScorer(c)
		} else {
			l.scorers[slot].Reset(c)
		}
		t.scorer = l.scorers[slot]
	}
	return t
}

// row is rows[j], computing it on first use. Callers never write it.
func (l *lloyd) row(j int) ([]float64, error) {
	if l.rows[j] != nil {
		return l.rows[j], nil
	}
	out := make([]float64, len(l.vectors))
	if err := l.objectivesTo(l.vectors[j].data, out); err != nil {
		return nil, err
	}
	if l.rowFloats+len(out) <= rowCacheFloats {
		l.rows[j], l.rowFloats = out, l.rowFloats+len(out)
	}
	return out, nil
}

// codeObjective is the objective of a code whose Dot with the scorer's query is dot.
func (l *lloyd) codeObjective(sc *rabitq.Scorer, code *rabitq.Code, dot float64) (float64, error) {
	return l.a.objectiveOf(l.a.codec.fromEstimate(sc.Finish(code, dot)))
}

// objective is baseObjective(vectors[i], t.c).
func (l *lloyd) objective(i int, t target) (float64, error) {
	v := l.vectors[i]
	switch l.kinds[i] {
	case objL2:
		return l2SquaredSequential(v.data, t.c), nil
	case objCosine:
		return cosineFromDot(dotSequential(v.data, t.c), l.norms[i], t.norm), nil
	case objCode:
		return l.codeObjective(t.scorer, v.code, v.code.Dot(t.c))
	}
	return l.a.baseObjective(v, t.c)
}

// objectivesTo writes every vector's objective against c into out, four
// vectors per kernel pass where their kinds allow. Every objective error is
// notFiniteDistance, so the order passes run in never changes a fit's error.
func (l *lloyd) objectivesTo(c []float64, out []float64) error {
	t := l.target(c, 0)
	vs := l.vectors
	for i := 0; i < len(vs); {
		kind := l.kinds[i]
		if kind == objGeneral || i+4 > len(vs) || l.kinds[i+1] != kind || l.kinds[i+2] != kind || l.kinds[i+3] != kind {
			var err error
			if out[i], err = l.objective(i, t); err != nil {
				return err
			}
			i++
			continue
		}
		v, o := vs[i:i+4], out[i:i+4]
		switch kind {
		case objL2:
			o[0], o[1], o[2], o[3] = l2SquaredSequentialFour(c, v[0].data, v[1].data, v[2].data, v[3].data)
		case objCosine:
			d0, d1, d2, d3 := dotSequentialFour(c, v[0].data, v[1].data, v[2].data, v[3].data)
			for j, d := range [4]float64{d0, d1, d2, d3} {
				o[j] = cosineFromDot(d, l.norms[i+j], t.norm)
			}
		case objCode:
			d0, d1, d2, d3 := rabitq.DotFour(v[0].code, v[1].code, v[2].code, v[3].code, c)
			for j, d := range [4]float64{d0, d1, d2, d3} {
				var err error
				if o[j], err = l.codeObjective(t.scorer, v[j].code, d); err != nil {
					return err
				}
			}
		}
		i += 4
	}
	return nil
}

// assign assigns each vector to its nearest centroid, with next also summing
// it into next[c] in vector order and with distances recording it. seeded,
// when set, holds the vectors' objectives against both centroids of k = 2.
func (l *lloyd) assign(centroids, seeded [][]float64, assignment, projected []int,
	next [][]float64, distances []float64,
) (int, error) {
	k := len(centroids)
	if next != nil {
		for len(l.pending) < k {
			l.pending = append(l.pending, make([]int, 0, 4))
		}
		for c := range l.pending {
			l.pending[c] = l.pending[c][:0]
		}
	}
	changed := 0
	apply := func(i int, bestC int, bestScore float64) {
		if assignment[i] != bestC {
			assignment[i] = bestC
			changed++
		}
		projected[bestC]++
		if next != nil {
			// Four vectors per pass over the sum, while they are still cached.
			p := append(l.pending[bestC], i)
			if len(p) == 4 {
				v := l.vectors
				addInto4(next[bestC], v[p[0]].data, v[p[1]].data, v[p[2]].data, v[p[3]].data)
				p = p[:0]
			}
			l.pending[bestC] = p
		}
		if distances != nil {
			distances[i] = bestScore
		}
	}
	nearer := func(i int, s0, s1 float64) {
		if s1 < s0 {
			apply(i, 1, s1)
		} else {
			apply(i, 0, s0)
		}
	}
	if seeded != nil {
		for i := range l.vectors {
			nearer(i, seeded[0][i], seeded[1][i])
		}
		l.sumPending(next)
		return changed, nil
	}
	targets := l.targets[:0]
	for c := range centroids {
		targets = append(targets, l.target(centroids[c], c+1))
	}
	l.targets = targets
	if k == 2 {
		if err := l.assignTwoCentroids(centroids, targets, nearer); err != nil {
			return 0, err
		}
		l.sumPending(next)
		return changed, nil
	}
	for i := range l.vectors {
		bestC := 0
		bestScore, err := l.objective(i, targets[0])
		if err != nil {
			return 0, err
		}
		for c := 1; c < k; c++ {
			s, err := l.objective(i, targets[c])
			if err != nil {
				return 0, err
			}
			if s < bestScore {
				bestScore, bestC = s, c
			}
		}
		apply(i, bestC, bestScore)
	}
	l.sumPending(next)
	return changed, nil
}

func (l *lloyd) assignTwoCentroids(centroids [][]float64, targets []target, nearer func(int, float64, float64)) error {
	vs := l.vectors
	c0, c1 := centroids[0], centroids[1]
	for i := 0; i < len(vs); {
		kind := l.kinds[i]
		if kind != objGeneral && i+1 < len(vs) && l.kinds[i+1] == kind {
			// Two vectors against both centroids: four sums per kernel pass.
			var s [4]float64
			switch kind {
			case objL2:
				s[0], s[1], s[2], s[3] = l2SquaredSequentialQuad(vs[i].data, vs[i+1].data, c0, c1)
			case objCosine:
				d00, d01, d10, d11 := dotSequentialQuad(vs[i].data, vs[i+1].data, c0, c1)
				s[0], s[1] = cosineFromDot(d00, l.norms[i], targets[0].norm), cosineFromDot(d01, l.norms[i], targets[1].norm)
				s[2], s[3] = cosineFromDot(d10, l.norms[i+1], targets[0].norm), cosineFromDot(d11, l.norms[i+1], targets[1].norm)
			case objCode:
				d00, d01, d10, d11 := rabitq.DotPairs(vs[i].code, vs[i+1].code, c0, c1)
				for j, d := range [4]float64{d00, d01, d10, d11} {
					var err error
					code := vs[i+j/2].code
					if s[j], err = l.codeObjective(targets[j%2].scorer, code, d); err != nil {
						return err
					}
				}
			}
			nearer(i, s[0], s[1])
			nearer(i+1, s[2], s[3])
			i += 2
			continue
		}
		var s0, s1 float64
		switch kind {
		case objL2:
			s0, s1 = l2SquaredSequentialPair(vs[i].data, c0, c1)
		case objCosine:
			d0, d1 := dotSequentialPair(vs[i].data, c0, c1)
			s0, s1 = cosineFromDot(d0, l.norms[i], targets[0].norm), cosineFromDot(d1, l.norms[i], targets[1].norm)
		default:
			var err error
			if s0, err = l.objective(i, targets[0]); err != nil {
				return err
			}
			if s1, err = l.objective(i, targets[1]); err != nil {
				return err
			}
		}
		nearer(i, s0, s1)
		i++
	}
	return nil
}

// sumPending sums the vectors assign has yet to sum.
func (l *lloyd) sumPending(next [][]float64) {
	if next == nil {
		return
	}
	for c, p := range l.pending[:len(next)] {
		for _, i := range p {
			addInto(next[c], l.vectors[i].data)
		}
	}
}

// initKMeansPP is k-means++ seeding into centroids. For k = 2 it also returns
// the vectors' objectives against both seeds, the rows of their vectors.
func (l *lloyd) initKMeansPP(random *splittableRandom, centroids [][]float64) ([][]float64, error) {
	vectors := l.vectors
	n, k := len(vectors), len(centroids)
	first := random.nextInt(n)
	copy(centroids[0], vectors[first].data)
	var weights []float64
	var err error
	if k == 2 {
		weights, err = l.row(first)
	} else {
		if l.weights == nil {
			l.weights, l.latest = make([]float64, n), make([]float64, n)
		}
		weights = l.weights
		err = l.objectivesTo(centroids[0], weights)
	}
	if err != nil {
		return nil, err
	}
	total := 0.0
	for _, w := range weights {
		total += w
	}
	for c := 1; c < k; c++ {
		var chosen int
		if total == 0 {
			chosen = random.nextInt(n)
		} else {
			pick := random.nextDouble() * total
			cumulative := 0.0
			chosen = n - 1
			for i := 0; i < n; i++ {
				cumulative += weights[i]
				if cumulative >= pick {
					chosen = i
					break
				}
			}
		}
		copy(centroids[c], vectors[chosen].data)
		if k == 2 {
			second, err := l.row(chosen)
			if err != nil {
				return nil, err
			}
			l.seeded = [2][]float64{weights, second}
			return l.seeded[:], nil
		}
		if c+1 < k {
			if err := l.objectivesTo(centroids[c], l.latest); err != nil {
				return nil, err
			}
			total = 0
			for i, d := range l.latest {
				if d < weights[i] {
					weights[i] = d
				}
				total += weights[i]
			}
		}
	}
	return nil, nil
}

// farthest is the index of the vector farthest from its nearest centroid.
func (l *lloyd) farthest(centroids [][]float64) (int, error) {
	nearest := make([]float64, len(l.vectors))
	for i := range nearest {
		nearest[i] = math.MaxFloat64
	}
	objectives := make([]float64, len(l.vectors))
	for _, centroid := range centroids {
		if err := l.objectivesTo(centroid, objectives); err != nil {
			return 0, err
		}
		for i, o := range objectives {
			if o < nearest[i] {
				nearest[i] = o
			}
		}
	}
	best, bestIdx := -1.0, 0
	for i, m := range nearest {
		if m > best {
			best, bestIdx = m, i
		}
	}
	return bestIdx, nil
}
