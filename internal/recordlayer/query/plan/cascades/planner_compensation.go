// Portions derived from FoundationDB Record Layer (CascadesRuleCall.java,
// CascadesPlanner.java, RecordQueryPlanComplexityException.java,
// ImplementFilterRule.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/unicode15"
)

// yieldUnknown routes a data-access result by physicality, mirroring Java's
// CascadesRuleCall.yieldUnknownExpression (CascadesRuleCall.java:211-219): a
// physical RecordQueryPlan lands in the FINAL set (competes in winner selection
// immediately); a logical compensation lands in the EXPLORATORY set and is
// re-optimized by the normal ExploreExprTask loop (ImplementFilterRule,
// InComparisonToExplodeRule, …) until it yields a physical plan (RFC-148 §3a).
// Called only from pushDataAccessTasks, under its match-growth re-entry guard.
func (p *Planner) yieldUnknown(ref *expressions.Reference, expr expressions.RelationalExpression) {
	if isPhysical(expr) {
		if ref.InsertFinal(expr) {
			if p.memo != nil {
				p.memo.AddExpression(ref, expr)
			}
			// Insert-driven exploration (Java executeRuleCall
			// :1064-1070): under epoch convergence the group does NOT
			// re-round on member growth, so every insert site owns its
			// new expression's tasks.
			p.push(&OptimizeInputsTask{Phase: PhasePlanning, Ref: ref, Expr: expr})
			p.push(&ExploreExprTask{Phase: PhasePlanning, Ref: ref, Expr: expr})
		}
		return
	}
	if ref.Insert(expr) {
		p.integratePlanningYield(ref, expr)
		if ref.ContainsExactly(expr) {
			p.push(&ExploreExprTask{Phase: PhasePlanning, Ref: ref, Expr: expr})
		}
	}
}

// compensationSafeForYield reports whether a standalone logical data-access
// compensation may be routed through yieldUnknown's exploratory re-optimization.
// It is UNSAFE (routed to InsertFinal instead) when its inner scan is a vector
// top-K or aggregate scan: a residual applied AFTER the top-K / grouping changes
// the result (you would post-filter the K rows, not the underlying set), so
// re-optimizing it would mint a wrong plan.
//
// An index-only predicate (a vector DistanceRank that no index serves) is
// deliberately NOT guarded here. Java's `ImplementFilterRule` `!isIndexOnly()`
// matcher gate (rule_implement_filter.go) stops THAT producer from building such
// a physical filter, and the legitimate vector scan is consumed by the
// partial-match re-trigger in TransformExprTask (the Java getNewPartialMatches()
// reaction). But Go has OTHER physical-filter builders the gate does not cover
// (ImplementSimpleSelectRule, the NLJ residual builder, ImplementIndexScanRule),
// so the catch-all validateNoIndexOnlyResidual backstop in the planning run is
// RETAINED —
// it, not this function, is the authority that rejects an index-only physical
// residual (pinned by TestVectorPlan_MetricMismatchInJoinDoesNotLeak). Do NOT
// remove that net until every such builder is gated/retired (RFC-151 §5;
// registered as RFC-175 §2 C4).
// Sentinels: TestVectorPlan_QualifyPlansToVectorScan (must still plan) +
// TestFDB_VectorSearch_MultiPartition_TrailingEqualityResidual (must stay
// unplannable, via the inner-scan guard).
func compensationSafeForYield(expr expressions.RelationalExpression) bool {
	if unique, ok := expr.(*expressions.LogicalUniqueExpression); ok {
		// Required Unique is an enforcer emitted by cardinality compensation,
		// not an optional query rewrite. Routing it to the logical-final
		// fail-to-plan sentinel strands it forever: ImplementUniqueRule never
		// gets to freeze the exact PK-carrying physical child. It is safe to
		// explore when every current child alternative is either already
		// physical or itself a compensation shape this guard authorizes.
		// Ordinary query Unique does not enter through data-access
		// compensation and remains outside this exception.
		if !unique.IsRequired() {
			return false
		}
		innerRef := unique.GetInner().GetRangesOver()
		if innerRef == nil {
			return false
		}
		innerMembers := innerRef.AllMembers()
		if len(innerMembers) == 0 {
			return false
		}
		for _, member := range innerMembers {
			if isPhysical(member) {
				continue
			}
			if !compensationSafeForYield(member) {
				return false
			}
		}
		return true
	}

	// Java yields every logical compensation (CascadesRuleCall
	// yieldUnknownExpression): a residual filter, or a Select carrying the
	// matched query's result value. The residual guards below are Go's own; a
	// Select without residual predicates only reshapes rows and needs none.
	// Anything else stays final.
	switch f := expr.(type) {
	case *expressions.LogicalFilterExpression:
		// A residual filter with no predicates is not a yield candidate
		// (ForMatchCompensation.ApplyAllNeeded never produces one; reject defensively).
		if len(f.GetPredicates()) == 0 {
			return false
		}
		return compensationInnerScanSafe(f) && compensationResidualCorrelationSafe(f)
	case *expressions.SelectExpression:
		if !f.ChildrenAsSet() || hasStrictSingleQuantifier(f.GetQuantifiers()) {
			return false
		}
		if len(f.GetPredicates()) > 0 && !(compensationInnerScanSafe(f) && compensationResidualCorrelationSafe(f)) {
			return false
		}
		// Reshaping rows is only as safe as what it ranges over: exploring this
		// Select explores the residual compensation beneath it too.
		for _, q := range f.GetQuantifiers() {
			if ref := q.GetRangesOver(); ref != nil {
				for _, member := range ref.AllMembers() {
					if !isPhysical(member) && isCompensationShape(member) && !compensationSafeForYield(member) {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

// isCompensationShape reports whether expr is a compensation a block's Select
// compensation nests: the residual filter or the required Unique over the scan.
func isCompensationShape(expr expressions.RelationalExpression) bool {
	switch expr.(type) {
	case *expressions.LogicalFilterExpression, *expressions.LogicalUniqueExpression:
		return true
	}
	return false
}

// compensationInnerScanSafe is the inner-scan half of
// compensationSafeForYield: it rejects a residual filter whose inner
// scan is a vector top-k or aggregate scan.
//
// A residual applied AFTER a self-limiting top-k vector scan changes
// the result (you would post-filter the K rows, not the underlying
// set) — UNSAFE, route to InsertFinal. But a residual over an
// ORDERED-STREAM scan (RFC-156 Phase B) is SAFE and CORRECT: the scan
// emits its full re-ranked horizon in distance order, so a Filter
// culls non-matching rows BEFORE the Limit(k) above takes k — the
// VBASE "filter-during-traversal" shape (Limit → Filter → ordered
// scan). Route it through yieldUnknown so ImplementFilterRule realizes
// the physical Filter over the ordered scan (the residual is
// non-index-only; the index-only distance marker lives only inside the
// scan binding).
//
// SELF-LIMITING (partitioned) exception: a residual over ONLY the
// PARTITION-key columns is ALSO safe over a self-limiting
// per-partition top-k scan. Such a filter selects WHOLE partitions
// (drops entire regions), never within-partition rows, so the
// per-partition top-k the maintainer already enforced is preserved:
// survivors are exactly top-k per surviving partition. This yields the
// correct Filter → VectorScan(self-limiting) plan instead of the
// pk-keyed intersection (which drops rows for k>1 because the vector
// cursor delivers distance order, not pk order). Positions in the
// partition prefix do not matter for the safety property — see
// residualSelectsWholePartitions.
func compensationInnerScanSafe(f expressions.RelationalExpressionWithPredicates) bool {
	for _, q := range f.GetQuantifiers() {
		cref := q.GetRangesOver()
		if cref == nil {
			continue
		}
		for _, m := range cref.AllMembers() {
			switch v := m.(type) {
			// The vector scan is its own Cascades expression now (RFC-184 W2).
			case *plans.RecordQueryVectorIndexPlan:
				if !v.IsOrderedStream() && !residualSelectsWholePartitions(f, v) {
					return false
				}
			// The aggregate-index plan is its own Cascades expression now (RFC-184 W2).
			case *plans.RecordQueryAggregateIndexPlan:
				return false
			}
		}
	}
	return true
}

// compensationResidualCorrelationSafe is the OUTER-correlation half of
// compensationSafeForYield (0-row safety). A residual correlated to a
// non-local (OUTER) quantifier belongs at the JOIN, not a standalone
// leg filter. The bound-prefix correlation signal
// (matchBoundPrefixIsCorrelated) only inspects the PREFIX, so a leg
// whose correlation lives in the RESIDUAL — e.g. an unindexed
// `t.fk = o.id` alongside an indexed `t.k = 5` — is invisible to it;
// realizing such a compensation as a physical leg filter severs the
// join's correlation feed → Fetch(<nil>) / 0 rows. Kept as
// defense-in-depth even with the task-graph invariant in place
// (RFC-150 §8). Query-parameter ConstantObjectValue aliases are
// execution constants, not row correlations.
//
// No predicate-SHAPE restriction here: compound/OR and IN residuals
// yield through yieldUnknown and re-optimize to an index plan
// (RFC-150 §8) — the guard is correlation SAFETY, not shape.
// Index-only predicates (vector DistanceRank) are likewise not guarded
// here — the !isIndexOnly() ImplementFilterRule gate is the single
// structural authority for that property; a second guard here would be
// a redundant second authority (RFC-151 §5).
func compensationResidualCorrelationSafe(f expressions.RelationalExpressionWithPredicates) bool {
	local := make(map[values.CorrelationIdentifier]struct{}, len(f.GetQuantifiers()))
	for _, q := range f.GetQuantifiers() {
		local[q.GetAlias()] = struct{}{}
	}
	// Bound-prefix correlations carried by the compensation's own scan probe(s) —
	// the outer aliases the probe already feeds (see the EXCEPTION below).
	// Computed once: the data-access scan hides these at
	// GetCorrelatedToWithoutChildren, so they are recovered from the scan's
	// ComparisonRanges directly.
	probeCorr := compensationProbeCorrelations(f)
	for _, pred := range f.GetPredicates() {
		corr := predicates.GetCorrelatedToOfPredicate(pred)
		for alias := range corr {
			if _, isLocal := local[alias]; isLocal {
				continue
			}
			// EXCEPTION: a residual correlated to an OUTER alias is SAFE when the
			// compensation's own bound-prefix SCAN is already correlated to that
			// same alias — the probe establishes the join's correlation feed
			// (e.g. the inner U-leg `Scan(U,[id=t.fk])` is a T-driven PK probe),
			// so this residual (`u.c = t.a`) is a SECONDARY filter on the
			// already-bound probe, not the severed primary join key. When the
			// join key itself lives in the residual (`t.fk = o.id` over a
			// constant-bound `Scan(T,[k=5])`, whose probe carries NO correlation)
			// `o ∉ probeCorr` and the reject stands. Without the exception, the
			// data-access path could never produce the cheap correlated
			// index-nested-loop inner whenever a second, non-sargable
			// cross-correlation predicate rides along (RFC-150 §8).
			if _, fedByProbe := probeCorr[alias]; fedByProbe {
				continue
			}
			return false
		}
	}
	return true
}

// residualSelectsWholePartitions reports whether every field the residual
// filter f references is a LOCAL PARTITION-key column of the vector scan.
// Such a residual selects WHOLE partitions — it can only admit or drop an
// entire (zone, region, …) partition, never rows WITHIN one — so it
// composes safely as a Filter above a self-limiting per-partition top-k
// scan (compensationSafeForYield): dropping entire partitions never
// disturbs the per-partition top-k the maintainer already enforced. The
// LOCAL qualifier is enforced here (the field-locality reject below) so
// the guarantee is self-contained — an outer-correlated field sharing a
// partition column's name is not misattributed.
//
// Positions do NOT matter for safety: a bound-prefix GAP (WHERE
// region='r1' with zone unbound — the scan fans out over every partition
// and the Filter keeps whole region='r1' partitions,
// TestFDB_VectorSearch_MultiPartition_TrailingEqualityResidual), a
// leading inequality (zone>'z1'), and the contiguous post-prefix run
// (zone='z1' AND region>'r1') all commute identically. The former
// contiguity anchor was an RFC-046 SCOPE limit, not a correctness
// discriminator; the epoch convergence materializes the gap case's
// fan-out plan and its exact-rows pin proves it. What is NOT certified
// here — and stays a fail-to-plan sentinel — is any residual touching a
// NON-partition column (it filters within partitions, so top-K-then-
// filter would silently drop rows: the unsafe-residual pin's shape).
func residualSelectsWholePartitions(
	f expressions.RelationalExpressionWithPredicates,
	plan *plans.RecordQueryVectorIndexPlan,
) bool {
	partCols := plan.GetPartitionColumns()
	if len(partCols) == 0 {
		return false
	}
	colIndex := make(map[string]int, len(partCols))
	for i, c := range partCols {
		colIndex[unicode15.ToUpperString(c)] = i
	}

	// Field-locality: every residual field must belong to THIS filter's own scan.
	// The field-name matching below is by bare name (FieldValue.Field), which is
	// blind to the correlation root (FieldValue.Child) — so an OUTER-correlated
	// field that coincidentally shares a partition column's name (e.g. a join
	// residual `outer.region = ...` over a scan partitioned by `region`) would be
	// misattributed as this scan's partition column, silently breaking the
	// whole-partition guarantee. Reject any residual correlated to a non-local
	// alias here so this function's safety is SELF-CONTAINED, not dependent on the
	// separate OUTER-correlation guard later in compensationSafeForYield.
	local := make(map[values.CorrelationIdentifier]struct{}, len(f.GetQuantifiers()))
	for _, q := range f.GetQuantifiers() {
		local[q.GetAlias()] = struct{}{}
	}
	for _, pred := range f.GetPredicates() {
		corr := predicates.GetCorrelatedToOfPredicate(pred)
		for alias := range corr {
			if _, isLocal := local[alias]; !isLocal {
				return false
			}
		}
	}

	residualFields := map[string]struct{}{}
	for _, pred := range f.GetPredicates() {
		collectPredicateFieldValues(pred, residualFields)
	}
	if len(residualFields) == 0 {
		return false
	}

	for fld := range residualFields {
		if _, ok := colIndex[unicode15.ToUpperString(fld)]; !ok {
			return false // residual touches a non-partition column → not safe here
		}
	}
	return true
}

// compensationProbeCorrelations returns the outer aliases that the bound prefix of
// any scan beneath the compensation filter f is correlated to (the comparands of
// its ScanComparisons). The data-access scan (scanPlanExpression / the physical
// scan wrappers) deliberately HIDES these at GetCorrelatedToWithoutChildren — the
// path can SARG a correlated join key into a bare probe — so they are recovered
// from the scan's comparison ranges (scanComparisonCorrelations). Used by
// compensationSafeForYield to tell a probe-fed secondary residual (safe) from a
// severed primary-join-key residual (RFC-150 §8).
func compensationProbeCorrelations(f expressions.RelationalExpressionWithPredicates) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	visited := map[expressions.RelationalExpression]struct{}{}
	var walk func(m expressions.RelationalExpression)
	walk = func(m expressions.RelationalExpression) {
		if m == nil {
			return
		}
		if _, ok := visited[m]; ok {
			return
		}
		visited[m] = struct{}{}
		if pe, ok := m.(physicalPlanExpression); ok {
			collectScanPlanCorrelations(pe.GetRecordQueryPlan(), out)
		}
		for _, q := range m.GetQuantifiers() {
			if cref := q.GetRangesOver(); cref != nil {
				for _, cm := range cref.AllMembers() {
					walk(cm)
				}
			}
		}
	}
	for _, q := range f.GetQuantifiers() {
		if cref := q.GetRangesOver(); cref != nil {
			for _, m := range cref.AllMembers() {
				walk(m)
			}
		}
	}
	return out
}

// collectScanPlanCorrelations adds the bound-prefix (ScanComparisons comparand)
// correlations of every primary or index scan in p's plan subtree into out. The
// matched data-access plan is wrapped (TypeFilter / Fetch / Covering …) above the
// bound Scan, so recurse through GetChildren to reach it.
//
// The covering scan needs its OWN arm rather than being reached by the descent:
// it holds its index scan as a FIELD, so GetChildren returns nothing and the
// recursion stops there. Java delegates the same fact the same way —
// RecordQueryCoveringIndexPlan implements RecordQueryPlanWithNoChildren and
// answers getCorrelatedTo() with indexPlan.getCorrelatedTo()
// (RecordQueryCoveringIndexPlan.java:224) — so a correlation carried by the
// inner probe is a correlation OF the covering plan, not of a child it has.
//
// Without the arm, the probe correlations of a covering data-access scan read as
// EMPTY, and compensationResidualCorrelationSafe then rejects every residual
// correlated to the outer leg it is in fact already fed by: the compensation is
// routed to InsertFinal with no exploration task, ImplementFilterRule never
// fires on it, and the correlated index probe is never CONSTRUCTED — the join
// falls back to a materialized full-scan NLJ with identical rows.
func collectScanPlanCorrelations(p plans.RecordQueryPlan, out map[values.CorrelationIdentifier]struct{}) {
	if p == nil {
		return
	}
	var ranges []*predicates.ComparisonRange
	switch sp := p.(type) {
	case *plans.RecordQueryScanPlan:
		ranges = sp.GetScanComparisons()
	case *plans.RecordQueryIndexPlan:
		ranges = sp.GetScanComparisons()
	case *plans.RecordQueryCoveringIndexPlan:
		ranges = sp.GetScanComparisons()
	}
	for a := range scanComparisonCorrelations(ranges) {
		out[a] = struct{}{}
	}
	for _, c := range p.GetChildren() {
		collectScanPlanCorrelations(c, out)
	}
}
