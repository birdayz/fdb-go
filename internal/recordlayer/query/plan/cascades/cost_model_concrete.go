// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// compareJoinOrdering ranks two join plans (FlatMap or NestedLoopJoin) by their
// RECURSIVE TOTAL cost — Cascades' "combined cost with inputs" (§3.1): the whole
// join subtree, costed over the CONCRETE plan tree the wrapper carries. This
// replaces the prior top-outer-cardinality-only heuristic, which judged a
// multi-way plan by its top driver alone and let a plan with a great top driver
// but a pessimal inner join win — so the chosen order tracked FROM-clause
// position, not cost (RFC-041).
//
// It costs the concrete RecordQueryPlan (GetRecordQueryPlan) rather than walking
// the memo References via best/first member: the latter descends a join's inner
// into the cheapest member of a SHARED logical group, which is NOT the plan the
// extracted join actually runs (a correlated re-scanning inner gets costed as a
// cheap standalone access). That "phantom inner" under-costs the bad join order
// and let it win — the RFC-069 join-order regression both for the 2-way
// selective-predicate case and the multi-way index-probe cases. The wrapper's
// plan embeds its concrete children at construction, so this is the exact tree
// that executes (RFC-069).
//
// Confined to pairs whose concrete plans CONTAIN a join (FlatMap/NLJ) — NOT just
// pairs that ARE a bare join wrapper. The join-order alternatives at the top of a
// query are `Project(join)` / `InMemorySort(join)` members of one Reference, not
// bare join wrappers; gating on the wrapper TYPE missed them, so the structural
// fetch/unmatched tie-breakers (which prefer fewer index scans) picked a full-scan
// order over a far-cheaper index-probe order. Gating on "contains a join" lets the
// total concrete cost decide those, as it must (RFC-069). Non-join pairs fall
// through to the established structural + scalar criteria.
func compareJoinOrdering(a, b expressions.RelationalExpression, stats properties.StatisticsProvider, ctx PlanContext) int {
	pa, oka := a.(physicalPlanExpression)
	pb, okb := b.(physicalPlanExpression)
	if !oka || !okb {
		return 0
	}
	planA, planB := pa.GetRecordQueryPlan(), pb.GetRecordQueryPlan()
	if planA == nil || planB == nil {
		return 0
	}
	if !planContainsJoin(planA) || !planContainsJoin(planB) {
		return 0
	}
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	costA := concretePlanCost(planA, stats, ctx)
	costB := concretePlanCost(planB, stats, ctx)

	// A materialized NLJ vs a correlated FlatMap (DIFFERENT root join shapes) is a
	// Go-ONLY comparison — Java keeps no materialized NLJ (RewriteOuterJoinRule
	// canonicalizes the OuterJoinExpression to FlatMaps and the cost model only ever
	// ranks FlatMap-vs-FlatMap; see Java PlanningCostModel.compare, which gates its
	// join-ordering criterion on `a instanceof RecordQueryFlatMapPlan && b instanceof
	// RecordQueryFlatMapPlan`). It used to need a pair-dependent metric switch here
	// (CPU-only for a shape mismatch, full cost otherwise) because the two shapes'
	// cardinality FORMULAS disagreed on the SAME logical join: nestedLoopJoinCost
	// used a cross-product proxy (outerCard*innerCard*sel) while flatMapCost used an
	// outer-only proxy (outerCard*sel) that ignored the inner side entirely. That
	// metric switch made compareJoinOrdering depend on which PAIR was being compared,
	// not on either plan alone — not a total preorder, and Reference.GetBest folds
	// pairwise, so the elected plan tracked member arrival order rather than cost
	// (CQ-24).
	//
	// The real defect was upstream: true join output cardinality is a property of
	// the LOGICAL group (both physical shapes implement the same join, so both must
	// agree on how many rows it produces), and each physical shape applies the join
	// predicate EXACTLY ONCE, just at a different point in its own subtree. A
	// FlatMap's inner already carries the predicate — pushed there by
	// RewriteOuterJoinRule as a below-null-extension PredicatesFilter, by the
	// data-access rule as an equality-bound SARG on the leaf scan/index, or as a
	// FirstOrDefault collapse for a scalar/EXISTS inner — so inner.Cardinality
	// already IS the filtered per-outer-row count; the NestedLoopJoin's inner is
	// raw and the join predicate is applied once, explicitly, by
	// NestedLoopJoinCost's own FilterSelectivity term. FlatMapCost now uses
	// outerCard*innerCard with no extra selectivity factor (see FlatMapCost's
	// doc comment), which makes the two formulas compute the SAME true
	// cardinality for the same logical join. With a single consistent
	// cardinality term, Cost.Less alone is a fair, shape-independent metric — no
	// pair-dependent branch needed.
	if costA.Less(costB) {
		return -1
	}
	if costB.Less(costA) {
		return 1
	}
	return 0
}

// concretePlanCost computes the recursive Cost of a CONCRETE RecordQueryPlan tree,
// mirroring the per-operator physical-wrapper HintCost formulas but walking the
// plan's actual GetChildren() (phantom-free — see compareJoinOrdering). Cardinality
// and CPU roll up from children exactly as the wrapper cost does, so a join's total
// cost reflects each sub-product's real (embedded) plan, not a shared-group winner.
func concretePlanCost(p plans.RecordQueryPlan, stats properties.StatisticsProvider, ctx PlanContext) properties.Cost {
	cost, _ := concretePlanCostAndBounds(p, stats, ctx)
	return cost
}

// concretePlanCostAndBounds rolls a plan's Cost and its PROVEN cardinality
// interval up the SAME recursion, so every node's clamp is applied against the
// bound derived from the identical concrete sub-tree its cost came from
// (RFC-195).
//
// Deriving bounds in-walk — rather than reading Reference property maps — is
// what makes the clamp effective here: at this walk the children are never
// primed, so a primed-map read would return unknown and no-op away five of the
// six estimates the clamp corrects. It also keeps this walk decoupled from
// shared-group winners, exactly as its cost side already is.
func concretePlanCostAndBounds(
	p plans.RecordQueryPlan,
	stats properties.StatisticsProvider,
	ctx PlanContext,
) (properties.Cost, properties.Cardinalities) {
	if p == nil {
		return properties.Cost{}, properties.UnknownCardinalities()
	}
	kids := p.GetChildren()
	child := make([]properties.Cost, len(kids))
	childBounds := make([]properties.Cardinalities, len(kids))
	for i, c := range kids {
		child[i], childBounds[i] = concretePlanCostAndBounds(c, stats, ctx)
	}
	bounds := properties.UnknownCardinalities()
	if prover, ok := p.(properties.CardinalityProver); ok {
		bounds = prover.ProvenCardinalities(childBounds)
	}
	return combineConcreteCost(p, child, bounds, stats, ctx), bounds
}

// combineConcreteCost applies a plan node's per-operator cost formula to its
// already-rolled-up child costs. Split out of concretePlanCost so the fold over
// children is expressible independently of the recursion. The per-operator
// formulas (cost_formulas.go) are the single source of truth shared with the
// physical-wrapper HintCost methods.
// The returned Cost's Cardinality is CLAMPED into the interval the plan proves
// (RFC-195). Bounds derive from the CONCRETE children this walk already holds,
// never from a Reference's property map — which preserves this walk's
// deliberate decoupling from shared-group winners, so no group-weakened
// interval enters the join-ordering comparison. It is also why the clamp works
// here at all: at this walk children are never primed, so reading primed maps
// would have been a no-op for five of the six shapes it corrects.
func combineConcreteCost(
	p plans.RecordQueryPlan,
	child []properties.Cost,
	bounds properties.Cardinalities,
	stats properties.StatisticsProvider,
	ctx PlanContext,
) properties.Cost {
	return properties.CostWithinBounds(p, child, bounds, stats, func() properties.Cost {
		return combineConcreteCostUnclamped(p, child, stats, ctx)
	})
}

// combineConcreteCostUnclamped is the raw per-operator formula dispatch for the
// concrete join-ordering walk. Callers want combineConcreteCost.
func combineConcreteCostUnclamped(p plans.RecordQueryPlan, child []properties.Cost, stats properties.StatisticsProvider, ctx PlanContext) properties.Cost {
	switch pl := p.(type) {
	case *plans.RecordQueryScanPlan:
		// Primary-key scan: use an exact finite multiplicity only on a
		// PROVABLE full-PK equality bind
		// (RFC-186 §2B, RFC-190.3). The plan's stamped PK arity is
		// authoritative; a single-record-type PlanContext is only a fallback
		// for older/hand-built plans. Unknown coverage fails closed instead of
		// treating an all-equality prefix as a point probe.
		spec, ok := scanLikeCostSpecForPlan(pl, ctx)
		if !ok {
			return properties.Cost{}
		}
		return scanLikeCostFromSpec(spec, stats)
	case *plans.RecordQueryIndexPlan:
		// Secondary index: a full-equality bind has a finite physical
		// multiplicity only if the index is UNIQUE and every component proof is
		// known. Resolve uniqueness from PlanContext when available;
		// a nil/empty ctx falls back to non-unique (conservative bucket estimate) so
		// a non-unique equality (`status = ?`) is never mispriced as a point probe.
		spec, ok := scanLikeCostSpecForPlan(pl, ctx)
		if !ok {
			return properties.Cost{}
		}
		return scanLikeCostFromSpec(spec, stats)
	case *plans.RecordQueryCoveringIndexPlan:
		// Priced by the SAME selectivity-only formula as the scan it wraps.
		// Without this arm a covering scan falls to the default and is priced by
		// HintCost, so the join-ordering recursion would compare a covering
		// access and a bare one on two different models — a comparison whose
		// outcome is an artifact of which model each side landed in.
		spec, ok := scanLikeCostSpecForPlan(pl, ctx)
		if !ok {
			return properties.Cost{}
		}
		return scanLikeCostFromSpec(spec, stats)
	case *plans.RecordQueryFlatMapPlan:
		return combineFlatMapConcreteCost(pl, child, stats, ctx)
	case *plans.RecordQueryNestedLoopJoinPlan:
		if len(child) < 2 {
			return properties.Cost{}
		}
		// Same unique-key equality-join detection plans/cost_joins.go's HintCost
		// uses (plans.NestedLoopJoinUniqueKeyConjuncts) — this walk and the
		// memo's HintCost must feed properties.NestedLoopJoinCost the
		// identical proof, or compareJoinOrdering's total-preorder guarantee
		// (RFC-192) would rank the SAME concrete plan two different ways
		// depending on which cost path evaluated it.
		uniqueKeyConjuncts, _ := plans.NestedLoopJoinUniqueKeyConjuncts(pl)
		return properties.NestedLoopJoinCost(
			child[0], child[1], predicates.CountConjuncts(pl.GetPredicates()), uniqueKeyConjuncts,
			pl.GetJoinType() == plans.JoinLeftOuter,
		)
	case *plans.RecordQueryPredicatesFilterPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		// CountConjuncts, not len(): the same logical residual must apply the
		// same number of selectivity factors whether it is packaged as
		// [And(a, b)] or as [a, b] — matching the NestedLoopJoinPlan arm
		// above and RecordQueryPredicatesFilterPlan.HintCost (plans/cost.go).
		return properties.FilterCost(firstChildCost(child), predicates.CountConjuncts(pl.GetPredicates()))
	case *plans.RecordQueryFilterPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.FilterCost(firstChildCost(child), predicates.CountConjuncts(pl.GetPredicates()))
	case *plans.RecordQueryTypeFilterPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.TypeFilterCost(firstChildCost(child))
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.FetchCost(firstChildCost(child))
	case *plans.RecordQueryMapPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.MapCost(firstChildCost(child))
	case *plans.RecordQueryFirstOrDefaultPlan:
		return properties.FirstOrDefaultCost(firstChildCost(child))
	case *plans.RecordQueryInMemorySortPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.InMemorySortCost(firstChildCost(child))
	case *plans.RecordQueryDistinctPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.DistinctCost(firstChildCost(child))
	case *plans.RecordQueryIntersectionPlan:
		if len(child) == 0 {
			return properties.Cost{}
		}
		return properties.IntersectionCost(child)
	default:
		return combineDefaultConcreteCost(p, child, stats, ctx)
	}
}

func firstChildCost(child []properties.Cost) properties.Cost {
	if len(child) > 0 {
		return child[0]
	}
	return properties.Cost{}
}

func combineFlatMapConcreteCost(
	pl *plans.RecordQueryFlatMapPlan,
	child []properties.Cost,
	stats properties.StatisticsProvider,
	ctx PlanContext,
) properties.Cost {
	if len(child) < 2 {
		return properties.Cost{}
	}
	// FK-chain cap (fk_chain_cardinality.go): a join whose inner leg
	// equality-binds the FULL primary key the outer chain is already
	// provably threaded through cannot output more rows than the inner
	// table itself has — sound regardless of drive direction or index
	// uniqueness (see that file's doc comment). When the cap actually
	// binds, fkChainCappedInnerCost derives a CPU-consistent inner Cost
	// from the SAME proven bound (see its doc comment for the
	// derivation) instead of only overwriting Cardinality — a hop cannot
	// be credited with producing at most `cap` rows while still being
	// charged CPU for scanning the larger, disproven row count.
	if reassociated, ok := rightDeepFKChainCost(pl, child[0], stats, ctx); ok {
		return reassociated
	}
	innerCost := child[1]
	if cap, ok := fkChainCardinalityCap(pl, stats); ok {
		fixedCPU, derived := fkChainInnerFixedCPU(pl.GetInner(), ctx)
		if !derived {
			// Preserve all CPU when a future identity-preserving inner shape
			// reaches the cap before its fixed/variable decomposition is taught
			// here. The proven cardinality bound remains independently useful.
			fixedCPU = innerCost.CPU
		}
		if corrected, applied := fkChainCappedInnerCost(child[0], innerCost, cap, fixedCPU); applied {
			innerCost = corrected
		}
	}
	return properties.FlatMapCost(child[0], innerCost)
}

func combineDefaultConcreteCost(
	p plans.RecordQueryPlan,
	child []properties.Cost,
	stats properties.StatisticsProvider,
	ctx PlanContext,
) properties.Cost {
	// RFC-186 §2D: an operator without an explicit arm dispatches to its
	// own HintCost — the per-plan formulas in plan/plans/cost.go are the
	// single source of truth — so a limit caps its child's cardinality,
	// an aggregation collapses to its group estimate, a union sums its
	// children and pays merge CPU, and every NEW plan type is priced
	// automatically the day it gains a HintCost. The explicit arms above
	// remain only where the join-ordering recursion deliberately
	// diverges from HintCost: the RFC-069 selectivity-only scan/index
	// leaves and the join/filter operators the walk recurses through
	// with its own child costs. Before this dispatch, whole operator
	// classes (limits, aggregations, unions, IN operators, recursive
	// plans) fell to first-child transparency — a join under a union
	// exposed only the first branch's cardinality and paid no merge
	// cost, flipping join-order selection.
	if hc, ok := p.(interface {
		HintCost([]properties.Cost, properties.StatisticsProvider) properties.Cost
	}); ok {
		return hc.HintCost(child, stats)
	}
	// No HintCost either: first-child-transparent, but LOUDLY (once per
	// concrete type) — silent transparency is how the class went
	// unpriced. Every new plan type must take a position.
	warnUnclassifiedPlanType(
		ctx,
		costModelDiagnosticCost,
		p,
		"priced first-child-transparent; add HintCost or an explicit cost arm",
	)
	sumCPU := 0.0
	for _, c := range child {
		sumCPU += c.CPU
	}
	if len(child) > 0 {
		return properties.Cost{Cardinality: child[0].Cardinality, CPU: sumCPU}
	}
	return properties.Cost{Cardinality: properties.LeafScanCardinality, CPU: properties.LeafScanCardinality * properties.ScanCPU}
}

// scanLikeCostSpec is the complete leaf classification shared by the ordinary
// concrete-cost walk and the FK-cap fixed-CPU decomposition. Keeping primary-
// key coverage, secondary-index uniqueness, physical equality shape, and
// uniqueness semantics in one value prevents the cap from assigning a
// different startup/row split than the leaf formula it is correcting.
type scanLikeCostSpec struct {
	comparisons          []*predicates.ComparisonRange
	physicalTypes        []values.Type
	recordTypes          []string
	uniqueKeyColumnCount int
	uniquenessSemantics  properties.KeyUniquenessSemantics
}

func scanLikeCostSpecForPlan(p plans.RecordQueryPlan, ctx PlanContext) (scanLikeCostSpec, bool) {
	switch pl := p.(type) {
	case *plans.RecordQueryScanPlan:
		if pl == nil {
			return scanLikeCostSpec{}, false
		}
		fullBind, provable := pkFullyEqualityBound(pl, ctx)
		pkColumnCount := len(pl.GetPrimaryKeyValues())
		if pkColumnCount == 0 && ctx != nil && len(pl.GetRecordTypes()) == 1 {
			pkColumnCount = len(ctx.GetPrimaryKeyColumns(pl.GetRecordTypes()[0]))
		}
		if !fullBind || !provable {
			pkColumnCount = 0
		}
		return scanLikeCostSpec{
			comparisons:          pl.GetScanComparisons(),
			physicalTypes:        pl.GetKeyComponentTypes(),
			recordTypes:          pl.GetRecordTypes(),
			uniqueKeyColumnCount: pkColumnCount,
			uniquenessSemantics:  properties.TupleKeyUnique,
		}, true
	case *plans.RecordQueryIndexPlan:
		if pl == nil {
			return scanLikeCostSpec{}, false
		}
		columns, unique := indexMetadata(pl, ctx)
		uniqueKeyColumnCount := 0
		if unique {
			uniqueKeyColumnCount = len(columns)
		}
		return scanLikeCostSpec{
			comparisons:          pl.GetScanComparisons(),
			physicalTypes:        pl.GetKeyComponentTypes(),
			recordTypes:          pl.GetRecordTypes(),
			uniqueKeyColumnCount: uniqueKeyColumnCount,
			uniquenessSemantics:  properties.SecondaryUniqueNullsDistinct,
		}, true
	case *plans.RecordQueryCoveringIndexPlan:
		// The covering scan's physical work IS the wrapped scan's range read —
		// same index, same ranges, same key types, one row per entry — so its
		// scan-like cost spec is the inner's. The wrapper holds that scan as a
		// FIELD, so no arm above can reach it and no child descent will.
		//
		// The omission was not neutral. Falling to default returns ok=false,
		// which sends the caller down the generic HintCost path while a BARE
		// index scan keeps the RFC-069 selectivity-only formula this switch
		// exists to apply. Two shapes that read the identical index range were
		// then priced by two different models.
		inner, ok := plans.IndexPlanOf(pl)
		if !ok {
			return scanLikeCostSpec{}, false
		}
		return scanLikeCostSpecForPlan(inner, ctx)
	default:
		return scanLikeCostSpec{}, false
	}
}

func scanLikeCostFromSpec(spec scanLikeCostSpec, stats properties.StatisticsProvider) properties.Cost {
	return scanLikeCost(
		spec.comparisons,
		spec.physicalTypes,
		spec.recordTypes,
		stats,
		spec.uniqueKeyColumnCount,
		spec.uniquenessSemantics,
	)
}

// fkChainInnerFixedCPU returns the part of one inner execution's CPU that is
// independent of how many rows that execution returns. innerFullyBindsThread
// admits exactly Scan/Index through Fetch and TypeFilter, so this recursion is
// exhaustive for every shape on which fkChainCardinalityCap can currently
// fire. Unknown future wrappers fail closed; the caller then preserves all CPU.
func fkChainInnerFixedCPU(p plans.RecordQueryPlan, ctx PlanContext) (float64, bool) {
	if spec, ok := scanLikeCostSpecForPlan(p, ctx); ok {
		return scanLikeFixedPerExecutionCPU(spec)
	}

	var children []plans.RecordQueryPlan
	switch pl := p.(type) {
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		if pl == nil {
			return 0, false
		}
		children = pl.GetChildren()
	case *plans.RecordQueryTypeFilterPlan:
		if pl == nil {
			return 0, false
		}
		children = pl.GetChildren()
	default:
		return 0, false
	}
	if len(children) != 1 {
		return 0, false
	}
	fixed, ok := fkChainInnerFixedCPU(children[0], ctx)
	if !ok {
		return 0, false
	}
	// FetchCPU and TypeFilterCPU are charged once per child row by their
	// formulas, so only the child's fixed intercept survives as fixed work.
	return properties.SaturatingHeuristicMultiply(fixed, properties.PhysicalWrapperCostMultiplier), true
}

func scanLikeFixedPerExecutionCPU(spec scanLikeCostSpec) (float64, bool) {
	shape := properties.PhysicalEqualityShapeForComparisons(
		spec.comparisons, spec.physicalTypes, true,
	)
	if shape.UnsupportedKnownNaN {
		return 0, false
	}
	multiplicityBound := properties.ProvenFullEqualityMultiplicity(
		spec.comparisons,
		spec.physicalTypes,
		spec.uniqueKeyColumnCount,
		spec.uniquenessSemantics,
	)
	if spec.uniqueKeyColumnCount > 0 && !multiplicityBound.IsUnknown() {
		if multiplicityBound.Value() == 0 {
			// scanLikeCost's unsatisfiable/zero-multiplicity path still opens
			// one range and charges precisely this fixed setup.
			return properties.PhysicalRangeSeekCost, true
		}
		return properties.SaturatingHeuristicAdd(
			properties.FetchCPU,
			additionalPhysicalRangeSeekCPU(shape),
		), true
	}
	if shape.Unsatisfiable {
		return properties.PhysicalRangeSeekCost, true
	}
	return additionalPhysicalRangeSeekCPU(shape), true
}

func additionalPhysicalRangeSeekCPU(shape properties.PhysicalEqualityShape) float64 {
	if shape.SuccessfulSeekUpperBound <= 1 {
		return 0
	}
	return properties.SaturatingHeuristicMultiply(
		float64(shape.SuccessfulSeekUpperBound-1),
		properties.PhysicalRangeSeekCost,
	)
}

// scanLikeCost is the leaf cost for the concrete join-ordering recursion
// (provably-unique full-equality bind → exact physical multiplicity; else table
// cardinality × per-comparison selectivity × the physical-wrapper discount).
//
// uniqueKeyColumnCount gates the multiplicity shortcut: a fully equality-bound
// access is bounded only when the access is provably unique and every equality
// component has a known physical multiplicity. A primary-key scan with every
// PK column bound is unique; a secondary INDEX scan is unique only when
// PlanContext metadata proves it (pass 0 otherwise, including without a
// PlanContext) — `status = ?` binds the whole index key but selects a large
// bucket, and costing that as a point probe would let join ordering drive off a
// big bucket as if it were one row.
//
// The first seek's CPU is FetchCPU, not ScanCPU: an ordinary singleton
// full-PK/full-unique-index equality bind uses ONE isolated GetRange call (proven
// against the executor — key_value_cursor.go's initIterator, flat_map_cursor.go's
// unpipelined per-outer-row ExecutePlan — see FetchCPU's doc comment for the full
// trace). ScanCPU is the AMORTIZED per-row rate for a range read that streams back
// MANY rows in one call. A signed-zero Cartesian set adds explicit range seeks
// and marginal row cost through the shared shape; it is never mispriced as a
// singleton point probe.
func scanLikeCost(
	comps []*predicates.ComparisonRange,
	physicalTypes []values.Type,
	recordTypes []string,
	stats properties.StatisticsProvider,
	uniqueKeyColumnCount int,
	uniquenessSemantics properties.KeyUniquenessSemantics,
) properties.Cost {
	sel, _, _ := properties.BoundSelectivity(comps)
	shape := properties.PhysicalEqualityShapeForComparisons(comps, physicalTypes, true)
	if shape.UnsupportedKnownNaN {
		return properties.Cost{
			Cardinality: properties.MaxFiniteHeuristic,
			CPU:         properties.MaxFiniteHeuristic,
		}
	}
	multiplicityBound := properties.ProvenFullEqualityMultiplicity(
		comps, physicalTypes, uniqueKeyColumnCount, uniquenessSemantics,
	)
	if uniqueKeyColumnCount > 0 && !multiplicityBound.IsUnknown() {
		multiplicity := multiplicityBound.Value()
		if multiplicity == 0 {
			return properties.Cost{CPU: properties.PhysicalRangeSeekCost}
		}
		cardinality := float64(multiplicity)
		cpu := properties.FetchCPU
		if multiplicity > 1 {
			cpu = properties.SaturatingHeuristicAdd(
				cpu,
				properties.SaturatingHeuristicMultiply(float64(multiplicity-1), properties.ScanCPU),
			)
		}
		return addRangeSetSeekCost(
			properties.Cost{Cardinality: cardinality, CPU: cpu}, shape,
		)
	}
	total := 0.0
	if len(recordTypes) == 0 {
		total = stats.RecordTypeCardinality("")
	} else {
		for _, t := range recordTypes {
			total += stats.RecordTypeCardinality(t)
		}
	}
	card := total * sel
	return addRangeSetSeekCost(properties.Cost{
		Cardinality: card,
		CPU: properties.SaturatingHeuristicMultiply(
			properties.SaturatingHeuristicMultiply(card, properties.ScanCPU),
			physicalWrapperCostMultiplier,
		),
	}, shape)
}

func addRangeSetSeekCost(
	base properties.Cost,
	shape properties.PhysicalEqualityShape,
) properties.Cost {
	base.Cardinality = properties.SaturatingHeuristicAdd(base.Cardinality, 0)
	base.CPU = properties.SaturatingHeuristicAdd(base.CPU, 0)
	if shape.Unsatisfiable {
		base.Cardinality = 0
		base.CPU = properties.PhysicalRangeSeekCost
		return base
	}
	if shape.SuccessfulSeekUpperBound <= 1 {
		return base
	}
	base.CPU = properties.SaturatingHeuristicAdd(base.CPU, additionalPhysicalRangeSeekCPU(shape))
	return base
}

// planContainsJoin reports whether the concrete plan tree contains a join
// operator (FlatMap or NestedLoopJoin) anywhere — including under a Project /
// InMemorySort / Fetch, which is how the top-of-query join-order alternatives
// appear in a single Reference. Used to gate the join-ordering cost criterion.
func planContainsJoin(p plans.RecordQueryPlan) bool {
	found := false
	plans.Walk(p, func(n plans.RecordQueryPlan) bool {
		switch n.(type) {
		case *plans.RecordQueryFlatMapPlan, *plans.RecordQueryNestedLoopJoinPlan:
			found = true
			return false
		}
		return true
	})
	return found
}
