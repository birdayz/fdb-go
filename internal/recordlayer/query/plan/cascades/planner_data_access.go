// Portions derived from FoundationDB Record Layer (CascadesRuleCall.java,
// CascadesPlanner.java, RecordQueryPlanComplexityException.java,
// ImplementFilterRule.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"sort"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
)

type matchConsumption struct {
	requestedOrderings []*properties.RequestedOrdering
	matches            map[PartialMatch]struct{}
}

type intersectionConsumption struct {
	requestedOrderings []*properties.RequestedOrdering
	matches            []PartialMatch
}

// pushDataAccessTasks generates data access expressions (index scans)
// from PartialMatches on the Reference. This is the Go equivalent of
// Java's TransformMatchPartition tasks. Four phases, one function
// each: collect the consumable candidates, look up the propagated
// ordering constraints, run the (growth-guarded) standalone
// consumption, then attempt the cross-candidate PK intersection.
//
// Join-leg refs take the same standalone consumption path as any other
// ref. What makes that safe is structural, not a guard here:
// OptimizeInputsTask is pushed only for PHYSICAL parent members
// (unified_tasks.go, Java CascadesPlanner.java:524), so a correlated
// leg's group is pruned to a winner only as the inner child of the
// binding physical join — never free-standing — and a correlated
// SUBSEL scan cannot be stamped a standalone winner.
// compensationSafeForYield's outer-correlation guard is
// defense-in-depth for the same property (RFC-150 §8).
func (p *Planner) pushDataAccessTasks(ref *expressions.Reference, expr expressions.RelationalExpression) {
	if ref == nil {
		return
	}
	candidates := dataAccessCandidates(ref)
	if len(candidates) == 0 {
		return
	}
	start := len(p.stack)
	defer p.moveMatchTasksAfterTransforms(ref, expr, start)
	// Incomplete OR-term matches can trigger union exploration, but not scans.
	p.pushPredicateUnionTasks(ref)
	requestedOrderings := p.dataAccessOrderings(ref)
	if !p.matchesNeedConsumption(ref, candidates, requestedOrderings, false) {
		return
	}
	p.queueDataAccessTask(ref)
}

// Java runs match-partition rules after the expression's transformations.
// A match discovered mid-batch must not move consumption ahead of those rules.
func (p *Planner) moveMatchTasksAfterTransforms(ref *expressions.Reference, expr expressions.RelationalExpression, start int) {
	if start == len(p.stack) {
		return
	}
	floor := start
	for i, task := range p.stack[:start] {
		var pendingRef *expressions.Reference
		var pendingExpr expressions.RelationalExpression
		var phase PlannerPhase
		switch task := task.(type) {
		case *TransformExprTask:
			pendingRef, pendingExpr, phase = task.Ref, task.Expr, task.Phase
		case *TransformImplTask:
			pendingRef, pendingExpr, phase = task.Ref, task.Expr, task.Phase
		default:
			continue
		}
		if phase == PhasePlanning && pendingRef != nil && pendingRef.Canonical() == ref.Canonical() && pendingExpr == expr {
			floor = i
			break
		}
	}
	if floor == start {
		return
	}
	queued := append([]Task(nil), p.stack[start:]...)
	copy(p.stack[floor+len(queued):], p.stack[floor:start])
	copy(p.stack[floor:], queued)
}

func (p *Planner) queueDataAccessTask(ref *expressions.Reference) {
	if ref == nil {
		return
	}
	for pending := range p.pendingDataAccess {
		if pending.Canonical() == ref.Canonical() {
			return
		}
	}
	if p.pendingDataAccess == nil {
		p.pendingDataAccess = make(map[*expressions.Reference]struct{})
	}
	key := ref.Canonical()
	p.pendingDataAccess[key] = struct{}{}
	p.push(&ConsumeMatchPartitionTask{Ref: key})
}

func (p *Planner) dataAccessOrderings(ref *expressions.Reference) []*properties.RequestedOrdering {
	if p.constraintMap != nil {
		if orderings, ok := Get(p.constraintMap, ref, RequestedOrderingConstraintKey); ok {
			return orderings
		}
	}
	return nil
}

func (p *Planner) consumeDataAccessPartitions(ref *expressions.Reference) {
	candidates := dataAccessCandidates(ref)
	if len(candidates) == 0 {
		return
	}
	requestedOrderings := p.dataAccessOrderings(ref)
	// Matches can grow while this deferred task waits beneath exploration.
	if !p.shouldConsumeMatches(ref, candidates, requestedOrderings) {
		return
	}
	realizations := make(accessRealizations)
	p.consumeMatchPartitions(ref, candidates, requestedOrderings, realizations)
	p.pushCrossCandidateIntersection(ref, candidates, requestedOrderings, realizations)
}

// dataAccessCandidates adjusts this ref's partial matches and returns
// the match candidates the standalone data-access path may consume.
//
// The AdjustPartialMatchesForRef call absorbs candidate-side parent
// expressions (Select → MatchableSort) onto this ref's matches before
// they are consumed. PLANNING-phase matches are seeded during
// exploration, after the phase-start AdjustMatches walk, so their
// matched ordering parts (which let an index scan satisfy a requested
// ordering and eliminate an in-memory sort) are only computed here, at
// consumption time. Java's AdjustMatchRule is event-driven and fires
// on each new match; this is the Go equivalent at the data-access
// boundary.
//
// Aggregate-index candidates are dropped: they are consumed by
// AggregateDataAccessRule (which matches the GroupByExpression and
// reads the pre-aggregated value), NOT by the regular value-index
// data-access path. An aggregate index stores aggregated rows, not
// base records — matching its underlying scan here yields
// IndexScan(agg_index, [=]) which a StreamingAgg then re-aggregates,
// counting the single group row as 1 (or reading the wrong column for
// SUM). The match infra seeds these matches once the regular path is
// active; they must not be realized as record scans
// (TestFDB_AggregateIndexUsage count/sum_with_eq_filter).
func dataAccessCandidates(ref *expressions.Reference) []MatchCandidate {
	AdjustPartialMatchesForRef(ref)

	candidates := GetPartialMatchCandidatesTyped(ref)
	if len(candidates) == 0 {
		return nil
	}
	filtered := candidates[:0]
	for _, c := range candidates {
		if _, isAgg := c.(*AggregateIndexMatchCandidate); isAgg {
			continue
		}
		filtered = append(filtered, c)
	}
	return filtered
}

// Match partitions depend on both exact matches and propagated orderings.
// Replaying unchanged inputs remints compensations during their own exploration.
func (p *Planner) shouldConsumeMatches(ref *expressions.Reference, candidates []MatchCandidate, requestedOrderings []*properties.RequestedOrdering) bool {
	return p.matchesNeedConsumption(ref, candidates, requestedOrderings, true)
}

func (p *Planner) matchesNeedConsumption(ref *expressions.Reference, candidates []MatchCandidate, requestedOrderings []*properties.RequestedOrdering, record bool) bool {
	matches := make(map[PartialMatch]struct{})
	for _, c := range candidates {
		for _, match := range completeMatchesForCandidate(ref, c) {
			matches[match] = struct{}{}
		}
	}
	if len(matches) == 0 {
		return false
	}
	key := ref.Canonical()
	for _, previous := range p.dataAccessConsumed[key] {
		if len(previous.matches) != len(matches) || !requestedOrderingSetsEqual(previous.requestedOrderings, requestedOrderings) {
			continue
		}
		same := true
		for match := range matches {
			if _, ok := previous.matches[match]; !ok {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	if !record {
		return true
	}
	if p.dataAccessConsumed == nil {
		p.dataAccessConsumed = make(map[*expressions.Reference][]matchConsumption)
	}
	p.dataAccessConsumed[key] = append(p.dataAccessConsumed[key], matchConsumption{matches: matches, requestedOrderings: append([]*properties.RequestedOrdering(nil), requestedOrderings...)})
	return true
}

// shouldConsumeIntersection admits each exact maximum-coverage input once for
// each requested-ordering set. Requested orderings are part of the key because
// they can be propagated after the first unordered pass and determine
// scan/comparison direction. Match identity — not merely count — is part of the
// key because an adjusted match can replace a raw match at the same cardinality
// and unlock a previously unavailable merge ordering.
func (p *Planner) shouldConsumeIntersection(
	ref *expressions.Reference,
	accesses []Vectored[*SingleMatchedAccess],
	requestedOrderings []*properties.RequestedOrdering,
) bool {
	if p.intersectionConsumed == nil {
		p.intersectionConsumed = make(map[*expressions.Reference][]intersectionConsumption)
	}
	key := ref.Canonical()
	entries := p.intersectionConsumed[key]
	for _, entry := range entries {
		if requestedOrderingSetsEqual(entry.requestedOrderings, requestedOrderings) &&
			intersectionMatchSetsEqual(entry.matches, accesses) {
			return false
		}
	}
	matches := make([]PartialMatch, 0, len(accesses))
	for _, access := range accesses {
		matches = append(matches, access.Value.GetPartialMatch())
	}
	p.intersectionConsumed[key] = append(entries, intersectionConsumption{
		requestedOrderings: append([]*properties.RequestedOrdering(nil), requestedOrderings...),
		matches:            matches,
	})
	return true
}

func intersectionMatchSetsEqual(
	seen []PartialMatch,
	current []Vectored[*SingleMatchedAccess],
) bool {
	if len(seen) != len(current) {
		return false
	}
	used := make([]bool, len(current))
	for _, left := range seen {
		found := false
		for i, right := range current {
			if !used[i] && left == right.Value.GetPartialMatch() {
				used[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func requestedOrderingSetsEqual(a, b []*properties.RequestedOrdering) bool {
	if len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
	for _, left := range a {
		found := false
		for i, right := range b {
			if used[i] {
				continue
			}
			if left == nil || right == nil {
				if left == right {
					used[i] = true
					found = true
					break
				}
				continue
			}
			if left.GetDistinctness() != right.GetDistinctness() ||
				left.IsExhaustive() != right.IsExhaustive() ||
				!properties.PartsEqual(left.GetParts(), right.GetParts()) {
				continue
			}
			used[i] = true
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return true
}

// consumeMatchPartitions realizes each candidate's match partition
// into data-access expressions and routes every result by safety:
// physical plans and SAFE logical compensations go through
// yieldUnknown; UNSAFE logical compensations go to InsertFinal.
func (p *Planner) consumeMatchPartitions(ref *expressions.Reference, candidates []MatchCandidate, requestedOrderings []*properties.RequestedOrdering, realizations accessRealizations) {
	for _, candidate := range candidates {
		matches := completeMatchesForCandidate(ref, candidate)
		if len(matches) == 0 {
			continue
		}
		memoizer := &ExpressionRuleCall{Reference: ref, memo: p.memo}
		exprs := dataAccessForMatchPartition(memoizer, requestedOrderings, matches, p.ctx, nil, realizations)
		for _, expr := range exprs {
			// An UNSAFE logical compensation — one whose inner scan is a vector
			// top-K / aggregate — is NOT narrowable by a post-filter (a residual
			// applied after the top-K / grouping changes the result). It goes to
			// InsertFinal: it stays logical, and the query correctly fails to plan
			// when no physical alternative exists rather than being re-optimized
			// into a wrong plan. Index-only residuals are handled elsewhere — the
			// ImplementFilterRule !isIndexOnly() gate plus the
			// validateNoIndexOnlyResidual backstop in the planning run
			// (RFC-151 §5).
			if !isPhysical(expr) && !compensationSafeForYield(expr) {
				// NO exploration task: an unsafe final exists only so the
				// query FAILS to plan when no alternative lands — running
				// rules on it would physicalize the top-K-before-filter
				// shape this arm exists to prevent (silent wrong rows;
				// the finals loop's PLANNING gate skips it for the same
				// reason).
				if ref.InsertFinal(expr) && p.memo != nil {
					p.memo.AddExpression(ref, expr)
				}
				continue
			}
			// Physical plan → final set (competes now). A SAFE logical compensation →
			// exploratory set, re-optimized by the normal ExploreExprTask loop
			// (ImplementFilterRule / InComparisonToExplodeRule / …) until it yields a
			// RecordQueryPlan (Java CascadesRuleCall.yieldUnknownExpression;
			// RFC-148 §3a). The re-entry this creates is bounded by
			// shouldConsumeMatches' match-growth guard.
			p.yieldUnknown(ref, expr)
		}
	}
}

// pushCrossCandidateIntersection aggregates matches from different
// indexes and creates physical intersection plans during PLANNING.
// Creates RecordQueryIntersectionPlan directly (not logical) because
// there's only one intersection strategy (PK-based). If merge or
// hash intersection is added, this should yield LogicalIntersectionExpression
// and let ImplementIntersectionRule choose the strategy.
//
// The restricted candidate/match caps (4/8) bound MaximumCoverageMatches and
// ChooseK enumeration for queries with many indexes. Do not cap the raw
// candidate list: it includes an unrestricted primary candidate, so a four-
// secondary-index query naturally presents five candidates before the useless
// full-scan match is filtered out. shouldConsumeIntersection prevents
// re-creation at an unchanged match/ordering input while still allowing
// incrementally discovered or adjusted matches to unlock larger intersections.
func (p *Planner) pushCrossCandidateIntersection(ref *expressions.Reference, candidates []MatchCandidate, requestedOrderings []*properties.RequestedOrdering, realizations accessRealizations) {
	if len(candidates) < 2 {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].CandidateName() < candidates[j].CandidateName()
	})
	var allMatches []PartialMatch
	for _, candidate := range candidates {
		allMatches = append(allMatches, completeMatchesForCandidate(ref, candidate)...)
	}
	// An intersection combines matches of ONE query expression (Java's
	// MatchPartition is per expression): members of a group can carry different
	// residuals, and intersecting their compensations would drop the ones they
	// do not share.
	byExpression := make(map[expressions.RelationalExpression][]PartialMatch)
	for _, m := range allMatches {
		byExpression[m.GetQueryExpression()] = append(byExpression[m.GetQueryExpression()], m)
	}
	for _, member := range ref.AllMembers() {
		if matches := byExpression[member]; len(matches) >= 2 {
			p.pushExpressionIntersection(ref, matches, requestedOrderings, realizations)
		}
	}
}

// pushExpressionIntersection builds the primary-key intersections over the
// complete matches of one query expression.
func (p *Planner) pushExpressionIntersection(
	ref *expressions.Reference,
	allMatches []PartialMatch,
	requestedOrderings []*properties.RequestedOrdering,
	realizations accessRealizations,
) {
	// Only include matches with non-empty bound parameter prefix
	// (i.e., matches that actually restrict the scan). Zero-coverage
	// matches produce full index scans that don't help with intersection.
	//
	// Also exclude CORRELATED matches: a leg whose bound prefix references
	// an outer quantifier (a join predicate like customer_id = c.id) is not
	// independently evaluable and must not be folded into a primary-key
	// intersection. Java resolves such a predicate via the FlatMap/NLJ
	// correlation plus a residual filter, never an index intersection;
	// folding it in produces a plan whose correlated binding the
	// intersection cursor cannot evaluate, yielding 0 rows (RFC-069).
	var restrictedMatches []PartialMatch
	restrictedCandidates := make(map[string]struct{})
	for _, m := range allMatches {
		// A vector scan must NEVER be a primary-key intersection arm — in
		// EITHER of its two forms:
		//   - ORDERED-STREAM (un-partitioned, RFC-156 Phase B): the residual
		//     must compose ABOVE the un-limited distance-ordered stream
		//     (Limit → Filter → ordered scan); folding it into the SELF-LIMITING
		//     intersection combinator would self-limit the scan BELOW the
		//     residual, the very thing that phase forbids.
		//   - SELF-LIMITING (partitioned per-partition top-k, RFC-046): the scan
		//     emits (partition, distance) order, which is NOT primary-key-
		//     monotonic, so the pk-keyed sorted-merge (merge_cursor.go max-key/
		//     advance) would drop rows whose distance rank disagrees with their
		//     pk order (wrong rows for k>1). The safe shape is a Filter above the
		//     un-intersected scan (compensationSafeForYield's partition-residual
		//     exception, residualSelectsWholePartitions).
		// Both reduce to the same invariant — a distance-ordered scan cannot be a
		// pk-keyed intersection leg — so exclude ALL vector candidates here, the
		// single home for the rule (RFC-167 Phase 4).
		if _, ok := m.GetMatchCandidate().(*VectorIndexScanMatchCandidate); ok {
			continue
		}
		if hasRestrictedScan(m) && !matchBoundPrefixIsCorrelated(m) {
			restrictedMatches = append(restrictedMatches, m)
			restrictedCandidates[m.GetMatchCandidate().CandidateName()] = struct{}{}
			if len(restrictedCandidates) > 4 {
				return
			}
		}
	}
	if len(restrictedMatches) < 2 {
		return
	}
	if len(restrictedMatches) < 2 || len(restrictedMatches) > 8 {
		return
	}
	bestMatches := MaximumCoverageMatches(restrictedMatches, requestedOrderings, p.ctx)
	if len(bestMatches) < 2 {
		return
	}
	if !p.shouldConsumeIntersection(ref, bestMatches, requestedOrderings) {
		return
	}
	memoizer := &ExpressionRuleCall{Reference: ref, memo: p.memo}
	result := withPrimaryKeyIntersector(memoizer, p.ctx)(bestMatches, requestedOrderings, realizations)
	if result == nil || !result.IsViable() {
		return
	}
	for _, expr := range result.GetExpressions() {
		if ref.InsertFinal(expr) {
			if p.memo != nil {
				p.memo.AddExpression(ref, expr)
			}
			if isPhysical(expr) {
				p.push(&OptimizeInputsTask{Phase: PhasePlanning, Ref: ref, Expr: expr})
			}
			p.push(&ExploreExprTask{Phase: PhasePlanning, Ref: ref, Expr: expr})
		}
	}
}

func (p *Planner) pushPredicateUnionTasks(ref *expressions.Reference) {
	var changedExpressions []expressions.RelationalExpression
	queued := make(map[expressions.RelationalExpression]struct{})
	for _, raw := range ref.GetAllPartialMatches() {
		match, ok := raw.(*PartialMatchImpl)
		if !ok {
			continue
		}
		expression := match.GetQueryExpression()
		switch expression.(type) {
		case *expressions.SelectExpression, *expressions.LogicalFilterExpression:
		default:
			continue
		}
		predicateMap := match.GetRegularMatchInfo().GetPredicateMap()
		if predicateMap == nil {
			continue
		}
		changed := false
		for _, entry := range predicateMap.entries {
			for _, mapping := range entry.mappings {
				if mapping.GetMappingKind() != MappingOrTermImpliesCandidate {
					continue
				}
				if p.unionExploredOrs == nil {
					p.unionExploredOrs = make(map[expressions.RelationalExpression]map[predicates.QueryPredicate]struct{})
				}
				seen := p.unionExploredOrs[expression]
				if seen == nil {
					seen = make(map[predicates.QueryPredicate]struct{})
					p.unionExploredOrs[expression] = seen
				}
				predicate := mapping.GetOriginalQueryPredicate()
				if _, exists := seen[predicate]; !exists {
					seen[predicate] = struct{}{}
					changed = true
				}
			}
		}
		if changed {
			if _, exists := queued[expression]; !exists {
				queued[expression] = struct{}{}
				changedExpressions = append(changedExpressions, expression)
			}
		}
	}
	if len(changedExpressions) == 0 {
		return
	}
	index, _ := p.ruleIndexesForPhase(PhasePlanning)
	for _, expression := range changedExpressions {
		for _, rule := range index.rulesFor(expression) {
			if isPredicateUnionRule(rule) {
				p.push(&TransformMatchPartitionTask{TransformExprTask{Phase: PhasePlanning, Ref: ref, Expr: expression, Rule: rule}})
			}
		}
	}
}
