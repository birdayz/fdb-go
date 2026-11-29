// Portions derived from FoundationDB Record Layer (
// ClusterCapacityExceededException.java, Insert.java,
// VectorIndexClusterTooLargeException.java, Primitives.java, and others),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Copyright 2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package vectorindex

import (
	"fmt"
	"sort"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// guardiannResult is a kNearestNeighborsSearch ResultEntry.
type guardiannResult struct {
	primaryKey       tuple.Tuple
	vector           gVector
	additionalValues tuple.Tuple
	distance         float64
}

// search is Search.kNearestNeighborsSearch.
func (g *guardiann) search(tx fdb.ReadTransaction, k int, sc guardiannSearchConfig, query gVector) ([]guardiannResult, error) {
	info, err := g.fetchAccessInfo(tx)
	if err != nil || info == nil || k <= 0 {
		return nil, err
	}
	g = g.withAccessInfo(info)
	if err := g.codec.requireQuantizer(); err != nil {
		return nil, err
	}
	codec := g.codec
	transformedQuery, err := codec.toStoredCoordinates(query)
	if err != nil {
		return nil, err
	}
	walk, err := g.centroidsOrderedByDistance(tx, query, sc.centroidEfRingSearch, sc.centroidEfOutwardSearch)
	if err != nil {
		return nil, err
	}
	entries, err := walk.take(sc.searchMaxClusters)
	if err != nil {
		return nil, err
	}
	clusters := make([]guardiannClusterWithDistance, 0, len(entries))
	for _, e := range entries {
		m, err := g.fetchClusterMetadata(tx, e.clusterID)
		if err != nil {
			return nil, err
		}
		if m == nil {
			return nil, &recordlayer.RecordCoreError{Message: "guardiann cluster metadata is missing"}
		}
		clusters = append(clusters, guardiannClusterWithDistance{meta: *m, centroid: e.vector, distance: e.distance})
	}
	clusters = pruneClusters(clusters, sc)
	var candidates []guardiannRefAndDistance
	for _, c := range clusters {
		refs, err := g.fetchVectorRefs(tx, c.meta.id, codec.decode)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			distance, err := codec.distance(transformedQuery, r.vector)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, guardiannRefAndDistance{ref: r, distance: distance})
		}
	}
	pool := sc.candidatePoolSize(k)
	top := distinctTopKMin(candidates, pool)
	collapsed := false
	for _, t := range top {
		collapsed = collapsed || t.ref.collapsed
	}
	if collapsed {
		var expanded []guardiannRefAndDistance
		for _, t := range top {
			if !t.ref.collapsed {
				expanded = append(expanded, t)
				continue
			}
			ids, err := g.fetchCollapsedIDs(tx, signatureUUID(t.ref.vector))
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				r := t.ref
				r.id = id
				expanded = append(expanded, guardiannRefAndDistance{ref: r, distance: t.distance})
			}
		}
		top = distinctTopKMin(expanded, pool)
	}
	metadata := map[string]*guardiannVectorMetadata{}
	var results []guardiannResult
	for _, t := range top {
		key := string(t.ref.id.pk.Pack())
		md, ok := metadata[key]
		if !ok {
			if md, err = g.fetchVectorMetadata(tx, t.ref.id.pk); err != nil {
				return nil, err
			}
			metadata[key] = md
		}
		if len(results) >= k || md == nil || md.id.uuid != t.ref.id.uuid {
			continue
		}
		results = append(results, guardiannResult{primaryKey: md.id.pk, vector: codec.toClientCoordinates(t.ref.vector), additionalValues: md.additionalValues, distance: t.distance})
	}
	return results, nil
}

// pruneClusters is Search.pruneClusters: past the minimum, stop at the first
// cluster whose distance ratio to the nearest exceeds the cutoff.
func pruneClusters(clusters []guardiannClusterWithDistance, sc guardiannSearchConfig) []guardiannClusterWithDistance {
	if len(clusters) <= sc.searchMinClustersBeforePruning {
		return clusters
	}
	nearest := clusters[0].distance
	i := sc.searchMinClustersBeforePruning
	for ; i < len(clusters); i++ {
		if clusters[i].distance/nearest > sc.searchDistanceRatioCutoff {
			break
		}
	}
	return clusters[:i]
}

// Task kinds (TaskKind).
const (
	taskSplitMerge = 0
	taskReassign   = 1
	taskBounce     = 2
	taskCollapse   = 3
)

var taskKindNames = []string{"SPLIT_MERGE", "REASSIGN", "BOUNCE", "COLLAPSE"}

// guardiannTask is one deferred task (AbstractDeferredTask and subclasses).
type guardiannTask struct {
	kind       int
	id         tuple.UUID
	targets    []tuple.UUID
	centroid   gVector               // split/merge, reassign, collapse
	nearest    []guardiannClusterRef // split/merge, reassign
	causes     []tuple.UUID          // reassign
	dependents []tuple.UUID          // bounce
	finalKind  int                   // bounce
}

func (t *guardiannTask) target() tuple.UUID { return t.targets[0] }

// valueTuple is each task's valueTuple().
func (t *guardiannTask) valueTuple(encode func(gVector) []byte) tuple.Tuple {
	nearest := func() tuple.Tuple {
		out := make(tuple.Tuple, len(t.nearest))
		for i, r := range t.nearest {
			out[i] = clusterRefTuple(r, encode)
		}
		return out
	}
	switch t.kind {
	case taskSplitMerge:
		return tuple.Tuple{int64(t.kind), t.target(), encode(t.centroid), nearest()}
	case taskReassign:
		return tuple.Tuple{int64(t.kind), t.target(), encode(t.centroid), uuidSetTuple(t.causes), nearest()}
	case taskBounce:
		return tuple.Tuple{int64(t.kind), uuidSetTuple(t.targets), uuidSetTuple(t.dependents), taskKindNames[t.finalKind]}
	default:
		return tuple.Tuple{int64(t.kind), t.target(), encode(t.centroid)}
	}
}

func taskFromTuples(key, value tuple.Tuple, decode func([]byte) (gVector, error)) (*guardiannTask, error) {
	const what = "task"
	kind, err := guardiannInt(value, 0, what)
	if err != nil {
		return nil, err
	}
	id, err := guardiannElem[tuple.UUID](key, 0, "task key")
	if err != nil {
		return nil, err
	}
	t := &guardiannTask{kind: kind, id: id}
	nearest := func(i int) error {
		nt, err := guardiannElem[tuple.Tuple](value, i, what)
		if err != nil {
			return err
		}
		for j := range nt {
			e, err := guardiannElem[tuple.Tuple](nt, j, "task nearest clusters")
			if err != nil {
				return err
			}
			r, err := clusterRefFromTuple(e, decode)
			if err != nil {
				return err
			}
			t.nearest = append(t.nearest, r)
		}
		return nil
	}
	uuids := func(i int) ([]tuple.UUID, error) {
		set, err := guardiannElem[tuple.Tuple](value, i, what)
		if err != nil {
			return nil, err
		}
		return uuidSetFromTuple(set)
	}
	switch t.kind {
	case taskBounce:
		if t.targets, err = uuids(1); err != nil {
			return nil, err
		}
		if t.dependents, err = uuids(2); err != nil {
			return nil, err
		}
		name, err := guardiannElem[string](value, 3, what)
		if err != nil {
			return nil, err
		}
		t.finalKind = -1
		for i, n := range taskKindNames {
			if n == name {
				t.finalKind = i
			}
		}
		if t.finalKind < 0 {
			// Java's Kind.valueOf throws on an unknown name.
			return nil, &recordlayer.RecordCoreError{Message: fmt.Sprintf("guardiann bounce task: unknown final kind %q", name)}
		}
		return t, nil
	case taskSplitMerge, taskReassign, taskCollapse:
		target, err := guardiannElem[tuple.UUID](value, 1, what)
		if err != nil {
			return nil, err
		}
		t.targets = []tuple.UUID{target}
		raw, err := guardiannElem[[]byte](value, 2, what)
		if err != nil {
			return nil, err
		}
		if t.centroid, err = decode(raw); err != nil {
			return nil, err
		}
		switch t.kind {
		case taskSplitMerge:
			err = nearest(3)
		case taskReassign:
			if t.causes, err = uuids(3); err != nil {
				return nil, err
			}
			err = nearest(4)
		}
		return t, err
	}
	return nil, &recordlayer.RecordCoreError{Message: "unknown guardiann task kind"}
}

// writeTask writes t's valueTuple; every kind but a bounce constructs the
// quantizer to encode its centroid (SplitMergeTask.java:135,
// ReassignTask.java:158, CollapseTask.java:112).
func (g *guardiann) writeTask(tx fdb.WritableTransaction, t *guardiannTask) error {
	if t.kind != taskBounce {
		if err := g.codec.requireQuantizer(); err != nil {
			return err
		}
	}
	tx.Set(fdb.Key(g.sub(gSubTasks).Pack(tuple.Tuple{t.id})), t.valueTuple(g.codec.encode).Pack())
	if g.listener != nil {
		g.listener.onTaskEnqueued()
	}
	return nil
}

func (g *guardiann) fetchSomeTasks(tx fdb.ReadTransaction, n int) ([]*guardiannTask, error) {
	ts := g.sub(gSubTasks)
	r, err := fdb.PrefixRange(ts.Bytes())
	if err != nil {
		return nil, err
	}
	kvs, err := tx.GetRange(r, fdb.RangeOptions{Limit: n, Mode: fdb.StreamingModeWantAll}).GetSliceWithError()
	if err != nil {
		return nil, err
	}
	out := make([]*guardiannTask, 0, len(kvs))
	for _, kv := range kvs {
		key, err := ts.Unpack(kv.Key)
		if err != nil {
			return nil, err
		}
		value, err := tuple.Unpack(kv.Value)
		if err != nil {
			return nil, err
		}
		t, err := taskFromTuples(key, value, g.codec.decode)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func (g *guardiann) fetchTask(tx fdb.ReadTransaction, id tuple.UUID) (*guardiannTask, error) {
	b, err := tx.Get(fdb.Key(g.sub(gSubTasks).Pack(tuple.Tuple{id}))).Get()
	if err != nil || b == nil {
		return nil, err
	}
	value, err := tuple.Unpack(b)
	if err != nil {
		return nil, err
	}
	return taskFromTuples(tuple.Tuple{id}, value, g.codec.decode)
}

// Task ids: the top bit orders normal-priority tasks after high-priority ones.
func (g *guardiann) normalPriorityTaskID(random *splittableRandom) (tuple.UUID, error) {
	u, err := g.randomUUID(random)
	u[0] |= 0x80
	return u, err
}

func (g *guardiann) highPriorityTaskID(random *splittableRandom) (tuple.UUID, error) {
	u, err := g.randomUUID(random)
	u[0] &= 0x7f
	return u, err
}

// sortClustersByDistance is Comparator.comparing(distance), stable.
func sortClustersByDistance(cs []guardiannClusterWithDistance) {
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].distance < cs[j].distance })
}
