// Portions derived from FoundationDB Record Layer (KMeans.java,
// PartitionEvaluator.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"container/heap"
	"math"
	"sort"

	"fdb.dev/internal/recordlayer/rabitq"
	"fdb.dev/internal/recordlayer/vectorcodec"
)

// kMeansAdapter is KMeans.MetricAdapter.
type kMeansAdapter struct{ codec *guardiannVectorCodec }

func (a kMeansAdapter) baseObjective(v gVector, c []float64) (float64, error) {
	if !a.sequentialL2(v) {
		return a.objectiveOf(a.codec.distance(v, gVector{data: c, typ: vectorcodec.TypeDouble}))
	}
	return l2SquaredSequential(v.data, c), nil
}

// objectiveOf is the objective of a distance d: its square but for cosine.
func (a kMeansAdapter) objectiveOf(d float64, err error) (float64, error) {
	if a.codec.config.metric != VectorMetricCosine {
		d *= d
	}
	return d, err
}

// sequentialL2 is whether v's objective is l2SquaredSequential.
func (a kMeansAdapter) sequentialL2(v gVector) bool {
	return a.codec.config.metric != VectorMetricCosine && (a.codec.quantizer == nil || v.typ != rabitq.TypeByte)
}

// plainCosine is whether every objective is javaMetricDistance's cosine,
// which squared norms computed once reproduce exactly.
func (a kMeansAdapter) plainCosine() bool {
	return a.codec.config.metric == VectorMetricCosine && a.codec.quantizer == nil
}

// cosineFromDot is javaMetricDistance's cosine from its three dot products.
func cosineFromDot(dot, na, nb float64) float64 {
	if na == 0 || nb == 0 {
		return math.Inf(1)
	}
	return 1 - dot/(math.Sqrt(na)*math.Sqrt(nb))
}

// javaMetricDistance is MetricDefinition.distance over the scalar backend:
// sequential sums, and cosine without clamping (a zero vector is +Inf).
func javaMetricDistance(a, b []float64, metric VectorMetric) float64 {
	switch metric {
	case VectorMetricEuclidean:
		return math.Sqrt(l2SquaredSequential(a, b))
	case VectorMetricEuclideanSquare:
		return l2SquaredSequential(a, b)
	case VectorMetricCosine:
		return cosineFromDot(dotSequential(a, b), dotSequential(a, a), dotSequential(b, b))
	}
	return vectorDistance(a, b, metric)
}

func (a kMeansAdapter) renormalize(v []float64) {
	if a.codec.config.metric != VectorMetricCosine {
		return
	}
	norm := math.Sqrt(dotSequential(v, v))
	if norm == 0 {
		return
	}
	scale(v, 1/norm)
}

func (a kMeansAdapter) meaninglessNorm(v []float64) bool {
	return a.codec.config.metric == VectorMetricCosine && dotSequential(v, v) <= realVectorEPS*realVectorEPS
}

func l2SquaredSequential(a, b []float64) float64 {
	s := 0.0
	for i := range a {
		d := a[i] - b[i]
		s += d * d
	}
	return s
}

// l2SquaredSequentialPair is l2SquaredSequential of v against c0 and c1: two
// sums in their own order, interleaved so their add latencies overlap.
// Kept out of line: inlined into the assignment loop, its sums spill to memory.
//
//go:noinline
func l2SquaredSequentialPair(v, c0, c1 []float64) (s0, s1 float64) {
	if len(c0) < len(v) || len(c1) < len(v) {
		panic("l2SquaredSequentialPair: centroid shorter than vector")
	}
	c0, c1 = c0[:len(v)], c1[:len(v)]
	for i, x := range v {
		d0 := x - c0[i]
		d1 := x - c1[i]
		s0 += d0 * d0
		s1 += d1 * d1
	}
	return s0, s1
}

// l2SquaredSequentialQuad is l2SquaredSequentialPair of v0 and of v1: four
// interleaved sums.
//
//go:noinline
func l2SquaredSequentialQuad(v0, v1, c0, c1 []float64) (s00, s01, s10, s11 float64) {
	n := len(v0)
	if len(v1) != n || len(c0) < n || len(c1) < n {
		panic("l2SquaredSequentialQuad: lengths differ")
	}
	v1, c0, c1 = v1[:n], c0[:n], c1[:n]
	for i, x := range v0 {
		y := v1[i]
		d00, d01 := x-c0[i], x-c1[i]
		d10, d11 := y-c0[i], y-c1[i]
		s00 += d00 * d00
		s01 += d01 * d01
		s10 += d10 * d10
		s11 += d11 * d11
	}
	return s00, s01, s10, s11
}

// l2SquaredSequentialFour is (c - v)² summed for four vectors at once, which
// rounds exactly as l2SquaredSequential(v, c).
//
//go:noinline
func l2SquaredSequentialFour(c, v0, v1, v2, v3 []float64) (s0, s1, s2, s3 float64) {
	n := len(c)
	if len(v0) != n || len(v1) != n || len(v2) != n || len(v3) != n {
		panic("l2SquaredSequentialFour: lengths differ")
	}
	v0, v1, v2, v3 = v0[:n], v1[:n], v2[:n], v3[:n]
	for i, x := range c {
		d0, d1, d2, d3 := x-v0[i], x-v1[i], x-v2[i], x-v3[i]
		s0 += d0 * d0
		s1 += d1 * d1
		s2 += d2 * d2
		s3 += d3 * d3
	}
	return s0, s1, s2, s3
}

// dotSequentialQuad is dotSequentialPair of v0 and of v1: four interleaved sums.
//
//go:noinline
func dotSequentialQuad(v0, v1, c0, c1 []float64) (s00, s01, s10, s11 float64) {
	n := len(v0)
	if len(v1) != n || len(c0) < n || len(c1) < n {
		panic("dotSequentialQuad: lengths differ")
	}
	v1, c0, c1 = v1[:n], c0[:n], c1[:n]
	for i, x := range v0 {
		y := v1[i]
		s00 += x * c0[i]
		s01 += x * c1[i]
		s10 += y * c0[i]
		s11 += y * c1[i]
	}
	return s00, s01, s10, s11
}

// dotSequentialFour is c·v summed for four vectors at once, which rounds
// exactly as dotSequential(v, c).
//
//go:noinline
func dotSequentialFour(c, v0, v1, v2, v3 []float64) (s0, s1, s2, s3 float64) {
	n := len(c)
	if len(v0) != n || len(v1) != n || len(v2) != n || len(v3) != n {
		panic("dotSequentialFour: lengths differ")
	}
	v0, v1, v2, v3 = v0[:n], v1[:n], v2[:n], v3[:n]
	for i, x := range c {
		s0 += x * v0[i]
		s1 += x * v1[i]
		s2 += x * v2[i]
		s3 += x * v3[i]
	}
	return s0, s1, s2, s3
}

func dotSequential(a, b []float64) float64 {
	s := 0.0
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

// dotSequentialPair is dotSequential of v with c0 and c1, interleaved and kept
// out of line as l2SquaredSequentialPair.
//
//go:noinline
func dotSequentialPair(v, c0, c1 []float64) (s0, s1 float64) {
	if len(c0) < len(v) || len(c1) < len(v) {
		panic("dotSequentialPair: centroid shorter than vector")
	}
	c0, c1 = c0[:len(v)], c1[:len(v)]
	for i, x := range v {
		s0 += x * c0[i]
		s1 += x * c1[i]
	}
	return s0, s1
}

// Partition evaluation (PartitionEvaluator).

type partitionDecision int

const (
	decisionKeepCurrent partitionDecision = iota
	decisionAcceptCandidate
	decisionInvalidCandidate
)

type partitionParameters struct {
	codec                 *guardiannVectorCodec
	minRelativeSseGain    float64
	minSeparation         float64
	maxLowMarginRate      float64
	minChildFraction      float64
	maxRelativeImbalance  float64
	lowMarginThreshold    float64
	alphaSseGain          float64
	betaSeparationGain    float64
	gammaImbalancePenalty float64
	deltaLowMarginPenalty float64
	minScoreGain          float64
}

func defaultPartitionParameters(metric VectorMetric) partitionParameters {
	return partitionParameters{
		codec: &guardiannVectorCodec{config: guardiannConfig{metric: metric}}, minRelativeSseGain: 0.10, minSeparation: 0.3, maxLowMarginRate: 0.25,
		minChildFraction: 0.015, maxRelativeImbalance: 1.0, lowMarginThreshold: -1.0, alphaSseGain: 1.0,
		betaSeparationGain: 0.5, gammaImbalancePenalty: 1.0, deltaLowMarginPenalty: 0.75, minScoreGain: 0.05,
	}
}

type partition struct {
	centroids   []gVector
	assignments []int
}

type partitionStats struct {
	k                                                     int
	sse, imbalance, separation, largestFrac, smallestFrac float64
	lowMarginRate                                         float64
}

func (s partitionStats) relativeImbalance() float64 {
	if s.k < 2 {
		return 0
	}
	return s.imbalance * float64(s.k) / (float64(s.k) - 1)
}

type evaluationResult struct {
	decision  partitionDecision
	scoreGain float64
}

func nanToZero(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return v
}

// evaluatePartitions is PartitionEvaluator.evaluate.
func evaluatePartitions(currentVectors []gVector, current partition, candidateVectors []gVector, candidate partition, p partitionParameters) (evaluationResult, error) {
	cs, err := evaluatePartition(currentVectors, current, p)
	if err != nil {
		return evaluationResult{}, err
	}
	ks, err := evaluatePartition(candidateVectors, candidate, p)
	if err != nil {
		return evaluationResult{}, err
	}
	relativeSseGain := (cs.sse - ks.sse) / math.Max(cs.sse, 1e-12)
	separationGain := nanToZero(ks.separation) - nanToZero(cs.separation)
	lowMarginPenalty := math.Max(0, nanToZero(ks.lowMarginRate)-nanToZero(cs.lowMarginRate))
	imbalancePenalty := math.Max(0, ks.relativeImbalance()-cs.relativeImbalance())
	scoreGain := p.alphaSseGain*relativeSseGain + p.betaSeparationGain*separationGain -
		p.gammaImbalancePenalty*imbalancePenalty - p.deltaLowMarginPenalty*lowMarginPenalty
	switch {
	case ks.smallestFrac < p.minChildFraction:
		return evaluationResult{decisionInvalidCandidate, scoreGain}, nil
	case ks.relativeImbalance() > p.maxRelativeImbalance:
		return evaluationResult{decisionKeepCurrent, scoreGain}, nil
	case len(candidate.centroids) >= 2 && (math.IsNaN(ks.separation) || ks.separation < p.minSeparation):
		return evaluationResult{decisionKeepCurrent, scoreGain}, nil
	case len(candidate.centroids) >= 2 && ks.lowMarginRate > p.maxLowMarginRate:
		return evaluationResult{decisionKeepCurrent, scoreGain}, nil
	case relativeSseGain < p.minRelativeSseGain:
		return evaluationResult{decisionKeepCurrent, scoreGain}, nil
	case scoreGain < p.minScoreGain:
		return evaluationResult{decisionKeepCurrent, scoreGain}, nil
	}
	return evaluationResult{decisionAcceptCandidate, scoreGain}, nil
}

type floatMinHeap []float64

func (h floatMinHeap) Len() int           { return len(h) }
func (h floatMinHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h floatMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *floatMinHeap) Push(x any)        { *h = append(*h, x.(float64)) }
func (h *floatMinHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

func evaluatePartition(vectors []gVector, p partition, params partitionParameters) (partitionStats, error) {
	n, k := len(vectors), len(p.centroids)
	distance := params.codec.distance
	needP95 := params.codec.config.metric != VectorMetricCosine && params.lowMarginThreshold <= 0
	childSizes := make([]int, k)
	childRadii := make([][]float64, k)
	var margins []float64
	sse := 0.0
	p95Size := 0
	var p95 floatMinHeap
	if needP95 {
		p95Size = max(1, int(math.Ceil(0.05*float64(n))))
	}
	for i, v := range vectors {
		own := p.assignments[i]
		ownC := p.centroids[own]
		childSizes[own]++
		d, err := distance(v, ownC)
		if err != nil {
			return partitionStats{}, err
		}
		if params.codec.config.metric == VectorMetricCosine {
			sse += 2 * d
		} else {
			sse += l2SquaredSequential(v.data, ownC.data)
		}
		childRadii[own] = append(childRadii[own], d)
		if needP95 {
			if p95.Len() < p95Size {
				heap.Push(&p95, d)
			} else if d > p95[0] {
				heap.Pop(&p95)
				heap.Push(&p95, d)
			}
		}
		if k >= 2 {
			margin, err := computeMargin(params.codec, p, v, own)
			if err != nil {
				return partitionStats{}, err
			}
			margins = append(margins, margin)
		}
	}
	overallP95 := math.NaN()
	if p95.Len() > 0 {
		overallP95 = p95[0]
	}
	lowMarginThreshold := params.lowMarginThreshold
	if lowMarginThreshold <= 0 {
		if params.codec.config.metric == VectorMetricCosine {
			lowMarginThreshold = 0.02
		} else {
			lowMarginThreshold = 0.05 * overallP95
		}
	}
	target := float64(n) / float64(k)
	sumSq := 0.0
	minSize, maxSize := math.MaxInt, math.MinInt
	for _, sz := range childSizes {
		d := float64(sz) - target
		sumSq += d * d
		minSize, maxSize = min(minSize, sz), max(maxSize, sz)
	}
	maxRadius95 := 0.0
	for _, radii := range childRadii {
		if len(radii) > 0 {
			maxRadius95 = math.Max(maxRadius95, percentile(radii, 0.95))
		}
	}
	separation := math.NaN()
	if k >= 2 {
		minDist := math.Inf(1)
		for i := 0; i < k; i++ {
			for j := i + 1; j < k; j++ {
				d, err := distance(p.centroids[i], p.centroids[j])
				if err != nil {
					return partitionStats{}, err
				}
				minDist = math.Min(minDist, d)
			}
		}
		separation = minDist / math.Max(maxRadius95, 1e-12)
	}
	lowRate := 0.0
	if k >= 2 {
		low := 0
		for _, m := range margins {
			if m < lowMarginThreshold {
				low++
			}
		}
		lowRate = float64(low) / float64(n)
	}
	return partitionStats{
		k: k, sse: sse, imbalance: sumSq / (float64(n) * float64(n)), separation: separation,
		largestFrac: float64(maxSize) / float64(n), smallestFrac: float64(minSize) / float64(n), lowMarginRate: lowRate,
	}, nil
}

func computeMargin(codec *guardiannVectorCodec, p partition, v gVector, own int) (float64, error) {
	if codec.config.metric == VectorMetricCosine {
		clamped := func(c gVector) float64 { return math.Max(-1, math.Min(1, dotSequential(v.data, c.data))) }
		ownS := clamped(p.centroids[own])
		second := math.Inf(-1)
		for j, c := range p.centroids {
			if j != own {
				second = math.Max(second, clamped(c))
			}
		}
		return ownS - second, nil
	}
	ownD, err := codec.distance(v, p.centroids[own])
	if err != nil {
		return 0, err
	}
	second := math.Inf(1)
	for j, c := range p.centroids {
		if j != own {
			d, err := codec.distance(v, c)
			if err != nil {
				return 0, err
			}
			second = math.Min(second, d)
		}
	}
	return second - ownD, nil
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return math.NaN()
	}
	if len(values) == 1 {
		return values[0]
	}
	c := append([]float64(nil), values...)
	sort.Slice(c, func(i, j int) bool { return compareFloat64Java(c[i], c[j]) < 0 })
	rank := p * float64(len(c)-1)
	lo, hi := int(math.Floor(rank)), int(math.Ceil(rank))
	if lo == hi {
		return c[lo]
	}
	w := rank - float64(lo)
	return c[lo]*(1-w) + c[hi]*w
}
