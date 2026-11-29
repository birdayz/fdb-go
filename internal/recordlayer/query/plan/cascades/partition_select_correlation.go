// Portions derived from FoundationDB Record Layer (PartitionSelectRule.java,
// Quantifier.java, SelectExpression.java, ExplorationCascadesRule.java,
// and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"slices"
	"sort"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// boundAliasesOfReference collects every quantifier alias bound anywhere
// inside ref's expression subgraph (recursively, nested subqueries included).
// Alias binding is semantic — identical across a group's memo members — so
// inspecting the reference's canonical member suffices. A visited set guards
// against reference cycles (recursive CTE self-references).
func boundAliasesOfReference(ref *expressions.Reference) map[values.CorrelationIdentifier]struct{} {
	out := make(map[values.CorrelationIdentifier]struct{})
	var walk func(r *expressions.Reference, visited map[*expressions.Reference]struct{})
	walk = func(r *expressions.Reference, visited map[*expressions.Reference]struct{}) {
		if r == nil {
			return
		}
		if _, seen := visited[r]; seen {
			return
		}
		visited[r] = struct{}{}
		expr := r.Get()
		if expr == nil {
			return
		}
		for _, q := range expr.GetQuantifiers() {
			out[q.GetAlias()] = struct{}{}
			walk(q.GetRangesOver(), visited)
		}
	}
	walk(ref, make(map[*expressions.Reference]struct{}))
	return out
}

// isCrossProduct checks whether the given lower/upper partition
// aligns with the independent quantifiers partitioning. If any
// independent partition has members in BOTH lower and upper, this
// partition is not a cross product.
func isCrossProduct(
	independentPartitioning []map[values.CorrelationIdentifier]struct{},
	lowerAliases, upperAliases map[values.CorrelationIdentifier]struct{},
) bool {
	for _, partition := range independentPartitioning {
		inLower := false
		inUpper := false
		for alias := range partition {
			if _, ok := lowerAliases[alias]; ok {
				inLower = true
			} else if _, ok := upperAliases[alias]; ok {
				inUpper = true
			}
			if inLower && inUpper {
				return false
			}
		}
	}
	return true
}

// computeTransitiveCorrelationOrder computes the transitive closure
// of the depends-on relation among a set of quantifiers. For each
// quantifier alias A, the result maps A to the set of quantifier
// aliases that A transitively depends on (limited to aliases owned
// by quantifiers in the input set).
//
// This is the Go equivalent of Java's
// getCorrelationOrder().getTransitiveClosure().
//
// Implementation: builds a direct dependency map from each quantifier's
// GetCorrelatedTo() (filtering to only owned aliases), then computes
// the transitive closure via topological-order BFS.
func computeTransitiveCorrelationOrder(
	quantifiers []expressions.Quantifier,
) map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{} {
	// Owned aliases.
	owned := make(map[values.CorrelationIdentifier]struct{}, len(quantifiers))
	for _, q := range quantifiers {
		owned[q.GetAlias()] = struct{}{}
	}

	// Direct dependency map: alias → set of owned aliases it depends on.
	// Quantifier.GetCorrelatedTo() delegates to the ranged-over Reference's
	// transitive walk (Java parity) — this captures the quantifier's OWN
	// expression-level correlations to sibling quantifiers, e.g. a plain
	// lateral UNNEST's Explode correlating to its array source with NO
	// predicate between them (without the edge the source and the unnest look
	// like separate independent components and a cross-product bipartition
	// silently NULLs the AS/AT columns). Self-filter dep != q.GetAlias():
	// q.alias is bound at the parent, but Go reuses human-readable aliases, so
	// guard against a leg re-exposing its own alias.
	directDeps := make(map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{}, len(quantifiers))
	for _, q := range quantifiers {
		deps := make(map[values.CorrelationIdentifier]struct{})
		for dep := range q.GetCorrelatedTo() {
			if _, ok := owned[dep]; ok && dep != q.GetAlias() {
				deps[dep] = struct{}{}
			}
		}
		directDeps[q.GetAlias()] = deps
	}

	// Compute transitive closure via Kahn's algorithm / topological BFS.
	// Inverse map: alias → set of aliases that depend on it.
	inverse := make(map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{})
	inDegree := make(map[values.CorrelationIdentifier]int)
	for _, q := range quantifiers {
		a := q.GetAlias()
		if _, ok := inDegree[a]; !ok {
			inDegree[a] = 0
		}
		for dep := range directDeps[a] {
			if _, ok := inverse[dep]; !ok {
				inverse[dep] = make(map[values.CorrelationIdentifier]struct{})
			}
			inverse[dep][a] = struct{}{}
			inDegree[a]++
		}
	}

	// BFS queue starting from zero-in-degree nodes.
	result := make(map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{}, len(quantifiers))
	for _, q := range quantifiers {
		result[q.GetAlias()] = make(map[values.CorrelationIdentifier]struct{})
	}

	queue := make([]values.CorrelationIdentifier, 0, len(quantifiers))
	for _, q := range quantifiers {
		if inDegree[q.GetAlias()] == 0 {
			queue = append(queue, q.GetAlias())
		}
	}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		users := inverse[current]
		for using := range users {
			inDegree[using]--
			if inDegree[using] == 0 {
				queue = append(queue, using)
				// Compute transitive deps for 'using'.
				for dep := range directDeps[using] {
					result[using][dep] = struct{}{}
					for ancestor := range result[dep] {
						result[using][ancestor] = struct{}{}
					}
				}
			}
		}
	}

	return result
}

// computeIndependentQuantifiersPartitioning computes the partitioning
// of quantifiers into independent groups. Two quantifiers are in the
// same group if they are connected by correlation dependencies or by
// shared predicates (transitively).
//
// Ports Java's SelectExpression.computeIndependentQuantifiersPartitioning.
func computeIndependentQuantifiersPartitioning(
	sel *expressions.SelectExpression,
	fullCorrelationOrder map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{},
) []map[values.CorrelationIdentifier]struct{} {
	quantifiers := sel.GetQuantifiers()

	// Initially: one partition per quantifier.
	type partition = map[values.CorrelationIdentifier]struct{}
	partitions := make([]partition, len(quantifiers))
	for i, q := range quantifiers {
		partitions[i] = map[values.CorrelationIdentifier]struct{}{q.GetAlias(): {}}
	}

	// Compute transitive correlation of each predicate.
	predicateTransCorr := make([]map[values.CorrelationIdentifier]struct{}, len(sel.GetPredicates()))
	for i, pred := range sel.GetPredicates() {
		corr := predicates.GetCorrelatedToOfPredicate(pred)
		transCorr := make(map[values.CorrelationIdentifier]struct{})
		for alias := range corr {
			transCorr[alias] = struct{}{}
			for ancestor := range fullCorrelationOrder[alias] {
				transCorr[ancestor] = struct{}{}
			}
		}
		predicateTransCorr[i] = transCorr
	}

	// Union-find via list manipulation — for each quantifier, merge
	// partitions that share connectivity.
	for _, q := range quantifiers {
		alias := q.GetAlias()

		connectedAliases := make(map[values.CorrelationIdentifier]struct{})
		connectedAliases[alias] = struct{}{}
		for a := range fullCorrelationOrder[alias] {
			connectedAliases[a] = struct{}{}
		}

		for _, transCorr := range predicateTransCorr {
			if _, ok := transCorr[alias]; ok {
				for a := range transCorr {
					connectedAliases[a] = struct{}{}
				}
			}
		}

		// Merge all partitions that intersect with connectedAliases.
		// Use a fresh slice rather than partitions[:0]: the range below reads
		// `partitions` while we build `remaining`, and aliasing the backing
		// array is subtle to reason about. N is tiny (one entry per quantifier),
		// so a fresh allocation costs nothing and is unambiguously correct.
		newPartition := make(partition)
		var remaining []partition
		for _, p := range partitions {
			if aliasesIntersect(connectedAliases, p) {
				for a := range p {
					newPartition[a] = struct{}{}
				}
			} else {
				remaining = append(remaining, p)
			}
		}
		remaining = append(remaining, newPartition)
		partitions = remaining

		if len(partitions) == 1 {
			return partitions
		}
	}

	return partitions
}

// splitRangesByLocalCorrelation undoes, for partitioning only, the merge
// SelectExpression's predicate partitioning applies to comparisons on one
// value (`o.k = 42 AND o.k = c.id` becomes a single sargable on o.k): each
// group of comparisons naming a different set of this select's quantifiers
// becomes its own sargable on the same value. Java partitions the merged
// predicate whole, so a bipartition placing o above c cannot bind `o.k = 42`
// at o and plans o as a full scan; split, the local part stays with o while
// the join part goes with c. A conjunction of ranges is the conjunction of its
// parts, and the selects the halves become merge them again.
func splitRangesByLocalCorrelation(
	preds []predicates.QueryPredicate,
	aliasToQ map[values.CorrelationIdentifier]expressions.Quantifier,
	buriedToExistential map[values.CorrelationIdentifier]values.CorrelationIdentifier,
) []predicates.QueryPredicate {
	localKey := func(comparison predicates.Comparison) string {
		var local []string
		for c := range comparison.GetCorrelatedTo() {
			if esq, buried := buriedToExistential[c]; buried {
				c = esq
			}
			if _, isLocal := aliasToQ[c]; isLocal {
				local = append(local, c.Name())
			}
		}
		slices.Sort(local)
		return strings.Join(slices.Compact(local), ",")
	}
	var out []predicates.QueryPredicate
	for i, pred := range preds {
		pvr, ok := pred.(*predicates.PredicateWithValueAndRanges)
		if !ok || len(pvr.GetRanges()) != 1 || pvr.GetRanges()[0] == nil {
			if out != nil {
				out = append(out, pred)
			}
			continue
		}
		type part struct{ compilable, deferred []predicates.Comparison }
		var keys []string
		parts := map[string]*part{}
		add := func(comparison predicates.Comparison, deferred bool) {
			key := localKey(comparison)
			p := parts[key]
			if p == nil {
				p = &part{}
				parts[key] = p
				keys = append(keys, key)
			}
			if deferred {
				p.deferred = append(p.deferred, comparison)
			} else {
				p.compilable = append(p.compilable, comparison)
			}
		}
		rng := pvr.GetRanges()[0]
		for _, comparison := range rng.GetCompilableComparisons() {
			add(comparison, false)
		}
		for _, comparison := range rng.GetDeferredRanges() {
			add(comparison, true)
		}
		if len(keys) < 2 {
			if out != nil {
				out = append(out, pred)
			}
			continue
		}
		if out == nil {
			out = append(make([]predicates.QueryPredicate, 0, len(preds)+len(keys)), preds[:i]...)
		}
		for _, key := range keys {
			p := parts[key]
			out = append(out, predicates.NewPredicateWithValueAndRanges(pvr.GetValue(),
				[]*predicates.RangeConstraints{predicates.NewRangeConstraints(p.compilable, p.deferred)}))
		}
	}
	if out == nil {
		return preds
	}
	return out
}

// intersectAliases returns the intersection of two alias sets.
// Returns nil if the intersection is empty.
func intersectAliases(
	a map[values.CorrelationIdentifier]struct{},
	b map[values.CorrelationIdentifier]struct{},
) map[values.CorrelationIdentifier]struct{} {
	if a == nil || b == nil {
		return nil
	}
	result := make(map[values.CorrelationIdentifier]struct{})
	for k := range a {
		if _, ok := b[k]; ok {
			result[k] = struct{}{}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// aliasesIntersect reports whether two alias sets have a non-empty
// intersection. Faster than intersectAliases when you only need the
// boolean answer.
func aliasesIntersect(
	a, b map[values.CorrelationIdentifier]struct{},
) bool {
	// Iterate over the smaller set.
	if len(a) > len(b) {
		a, b = b, a
	}
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}

// dedupAliases returns aliases with duplicates removed, sorted by name into a
// CANONICAL order. The live set (lowersCorrelatedToByUppers) is collected from
// map iteration (non-deterministic order), so it must be canonicalized for two
// reasons: (1) determinism — the merge RC built from it would otherwise
// vary across runs, producing non-deterministic plans; (2) memoization — two
// partitions yielding the same live set must intern to the SAME merge RC
// (hence the same Reference, RFC-039), or the re-enumeration's search space
// explodes with alias-permuted duplicates of identical sub-joins. (RFC-043.)
func dedupAliases(aliases []values.CorrelationIdentifier) []values.CorrelationIdentifier {
	seen := make(map[values.CorrelationIdentifier]struct{}, len(aliases))
	out := aliases[:0:0]
	for _, a := range aliases {
		if _, ok := seen[a]; ok {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// aliasesConnectedByPredicates reports whether the alias set forms a single
// connected component, where ANY predicate whose correlation set touches two
// of the aliases connects them (union-find). Judged over the select's FULL
// conjunct list, not just the predicates that land in the lower half: a
// spanning N-ary predicate (`a.x = b.y OR a.x = c.y`) genuinely JOINS the
// tables it touches even though it can only ever be evaluated upper — judging
// by lower-resident predicates alone declared every bipartition of such a
// select disconnected and left it unimplementable. For binary equijoins the
// two readings coincide (a predicate inside the lower touches exactly the
// same pair either way), so the join re-enumeration task baselines are
// unchanged.
func aliasesConnectedByPredicates(
	aliases map[values.CorrelationIdentifier]struct{},
	preds []predicates.QueryPredicate,
) bool {
	return aliasesConnectedByPredicatesOrCorrelation(aliases, preds, nil)
}

// aliasesConnectedByPredicatesOrCorrelation is the connectivity reading for
// ORDINAL parents: the union graph of predicate edges AND quantifier-level
// correlation edges (fullCorrelationOrder — an Explode's genuine dependency
// on its array source, the edge Java's Quantifier.getCorrelatedTo carries).
// Plain table quantifiers have no correlation edges, so with a nil
// correlationOrder this IS aliasesConnectedByPredicates (which delegates
// here); admitting correlation edges additionally connects the
// unnest-with-source pairings a flat gathered seed relies on.
//
// A correlation edge connects two lower aliases in exactly two spellings:
//   - one depends on the other (an Explode and its array source);
//   - both depend on the same alias OUTSIDE the set (`FROM w, (… w.f …) AS
//     d, (… w.f …) AS e` read as lower {d, e}): each outer row pairs its own
//     d rows with its own e rows, a per-row product the query states, not a
//     free cross product. Go's join result value names every leg, so every
//     lower is live and an upper leg correlated to a lower forbids the
//     one-live-lower flow; that makes {d, e} under {w} the ONLY bipartition
//     of this select, the one Java reaches through its merge case.
//
// Not covered: two aliases whose only tie is a predicate or correlation to a
// THIRD lower alias are connected through it by the union itself, and two
// aliases correlated to DIFFERENT outside aliases stay disconnected.
func aliasesConnectedByPredicatesOrCorrelation(
	aliases map[values.CorrelationIdentifier]struct{},
	preds []predicates.QueryPredicate,
	correlationOrder map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{},
) bool {
	if len(aliases) <= 1 {
		return true
	}
	parent := make(map[values.CorrelationIdentifier]values.CorrelationIdentifier, len(aliases))
	for a := range aliases {
		parent[a] = a
	}
	var find func(values.CorrelationIdentifier) values.CorrelationIdentifier
	find = func(a values.CorrelationIdentifier) values.CorrelationIdentifier {
		for parent[a] != a {
			parent[a] = parent[parent[a]]
			a = parent[a]
		}
		return a
	}
	for _, p := range preds {
		var prev values.CorrelationIdentifier
		have := false
		for a := range intersectAliases(aliases, predicates.GetCorrelatedToOfPredicate(p)) {
			if have {
				parent[find(prev)] = find(a)
			}
			prev = a
			have = true
		}
	}
	sharedOutside := make(map[values.CorrelationIdentifier]values.CorrelationIdentifier)
	for a := range aliases {
		for dep := range correlationOrder[a] {
			if _, in := aliases[dep]; in {
				parent[find(a)] = find(dep)
				continue
			}
			if first, seen := sharedOutside[dep]; seen {
				parent[find(a)] = find(first)
			} else {
				sharedOutside[dep] = a
			}
		}
	}
	var root values.CorrelationIdentifier
	first := true
	for a := range aliases {
		if first {
			root = find(a)
			first = false
			continue
		}
		if find(a) != root {
			return false
		}
	}
	return true
}
