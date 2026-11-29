package plans

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// Per-operator cost, owned by the plans themselves (RFC-183 P5).
//
// Each plan answers properties.CostHinter: given its children's rolled-up
// costs and the active statistics provider, it returns its own Cost. This is
// the metadata-aware cost the memo's winner selection consumes — distinct
// from the metadata-INDEPENDENT scanLikeCost used by the concrete
// join-ordering recursion, which deliberately abstains from unique/covering
// knowledge so it stays consistent without a PlanContext (RFC-069). Do not
// collapse the two.
//
// The shared per-operator formulas live in properties (FilterCost, MapCost,
// …) so that this file and the concrete join-ordering cost can never drift.

// --- leaves -----------------------------------------------------------------

// HintCost: a full scan reads every record of the covered types, discounted by
// the bound-comparison selectivity. A fully-equality-bound scan over the
// primary key has an exact finite physical-key multiplicity, but only when the
// stamped primary-key shape proves full coverage and every equality class is
// statically bounded. It is usually one; each known signed-zero FLOAT/DOUBLE
// component doubles it, while a dynamic floating comparand fails closed.
//
// The point-lookup branch charges FetchCPU, not ScanCPU: a full-PK equality
// bind is ONE isolated GetRange round trip with nothing to amortize over (see
// properties.FetchCPU's doc comment for the executor trace) — the same
// physical shape as a Fetch, not a multi-row streaming scan.
func (p *RecordQueryScanPlan) HintCost(_ []properties.Cost, stats properties.StatisticsProvider) properties.Cost {
	if p == nil {
		card := stats.RecordTypeCardinality("")
		return properties.Cost{Cardinality: card, CPU: card * properties.ScanCPU}
	}
	comps := p.GetScanComparisons()
	shape := physicalEqualityShape(comps, p.GetKeyComponentTypes(), true)
	// Equality-vs-range bound selectivity (RFC-164 COST-SELECTIVITY).
	sel, _, _ := properties.BoundSelectivity(comps)
	if multiplicity, known := provenFullEqualityMultiplicity(
		comps, p.GetKeyComponentTypes(), len(p.GetPrimaryKeyValues()),
		properties.TupleKeyUnique,
	); known {
		return uniqueEqualityCost(multiplicity, shape)
	}
	types := p.GetRecordTypes()
	total := 0.0
	if len(types) == 0 {
		total = stats.RecordTypeCardinality("")
	} else {
		for _, t := range types {
			total += stats.RecordTypeCardinality(t)
		}
	}
	card := total * sel
	return addPhysicalRangeSeekCost(properties.Cost{
		Cardinality: card,
		CPU:         card * properties.ScanCPU * properties.PhysicalWrapperCostMultiplier,
	}, shape)
}

// HintCost: index scans are cheaper than full table scans because they read a
// subset of records. Apply a selectivity multiplier on top of the physical
// discount. A fully equality-bound UNIQUE index gets the exact physical-key
// multiplicity when provable: normally one, 2^k for k known signed-zero float
// components, and unknown for NULL under NULLS-DISTINCT uniqueness or for a
// dynamic float comparand.
//
// The point-lookup branch charges FetchCPU for the INDEX round trip itself —
// it is ONE isolated GetRange call with nothing to amortize over, the same
// physical shape as a Fetch (see properties.FetchCPU's doc comment). This is
// NOT the base-record fetch: that per-row cost still belongs on the separate
// Fetch enforcer (eliminated for covering scans), added on TOP of this when
// the index is non-covering — a covering unique-index point-probe (no Fetch
// node) correctly costs one round trip; a non-covering one correctly costs
// two.
func (p *RecordQueryIndexPlan) HintCost(_ []properties.Cost, stats properties.StatisticsProvider) properties.Cost {
	base := indexBaseCardinality(p, stats)
	if p != nil {
		comps := p.GetScanComparisons()
		shape := physicalEqualityShape(comps, p.GetKeyComponentTypes(), true)
		// Equality-vs-range bound selectivity (RFC-164 COST-SELECTIVITY).
		sel, _, _ := properties.BoundSelectivity(comps)
		if p.IsUnique() {
			if multiplicity, known := provenFullEqualityMultiplicity(
				comps, p.GetKeyComponentTypes(), len(p.GetColumnNames()),
				properties.SecondaryUniqueNullsDistinct,
			); known {
				return uniqueEqualityCost(multiplicity, shape)
			}
		}
		base *= sel
		return addPhysicalRangeSeekCost(properties.Cost{
			Cardinality: base,
			CPU:         base * properties.ScanCPU * properties.PhysicalWrapperCostMultiplier,
		}, shape)
	}
	return properties.Cost{Cardinality: base, CPU: base * properties.ScanCPU * properties.PhysicalWrapperCostMultiplier}
}

func indexBaseCardinality(plan *RecordQueryIndexPlan, stats properties.StatisticsProvider) float64 {
	if plan != nil {
		if types := plan.GetRecordTypes(); len(types) > 0 {
			total := 0.0
			for _, t := range types {
				total += stats.RecordTypeCardinality(t)
			}
			return total
		}
	}
	return stats.RecordTypeCardinality("")
}

// isProvablePointProbe reports whether plan is proven, by its OWN static
// shape, to return AT MOST ONE row per execution: a full-key equality bind
// whose exact physical multiplicity is one. Full coverage alone is
// insufficient: signed-zero float branches can make the bound 2^k, nullable
// UNIQUE NULL binds are unbounded, and dynamic float comparands fail closed.
// This is the SAME condition RecordQueryScanPlan.HintCost and
// RecordQueryIndexPlan.HintCost gate their point-lookup branch on, factored
// out so RecordQueryInJoinPlan.HintCost can reuse it rather than
// re-deriving it: ImplementInJoinRule (rule_implement_in_join.go) matches
// ANY equality-bound inner, unique or not, so a non-unique secondary-index
// probe is a reachable InJoin inner and must NOT be treated as a point
// lookup. A Fetch is transparent 1:1 over its child
// (RecordQueryFetchFromPartialRecordPlan.HintCost), so it inherits the
// child's provable-point-probe status unchanged.
func isProvablePointProbe(plan RecordQueryPlan) bool {
	switch p := plan.(type) {
	case *RecordQueryScanPlan:
		if p == nil {
			return false
		}
		multiplicity, known := provenFullEqualityMultiplicity(
			p.GetScanComparisons(), p.GetKeyComponentTypes(), len(p.GetPrimaryKeyValues()),
			properties.TupleKeyUnique,
		)
		return known && multiplicity == 1
	case *RecordQueryIndexPlan:
		if p == nil {
			return false
		}
		multiplicity, known := provenFullEqualityMultiplicity(
			p.GetScanComparisons(), p.GetKeyComponentTypes(), len(p.GetColumnNames()),
			properties.SecondaryUniqueNullsDistinct,
		)
		return p.IsUnique() && known && multiplicity == 1
	case *RecordQueryCoveringIndexPlan:
		// A covering scan reads the same index range as the scan it holds, so
		// it is a point probe exactly when that scan is. The scan is a FIELD:
		// the fetch arm below peels straight onto this wrapper and, without
		// this arm, stops — which since RFC-220 is every index-backed access,
		// so no unique-index point probe would be provable at all.
		inner, ok := IndexPlanOf(p)
		if !ok {
			return false
		}
		return isProvablePointProbe(inner)
	case *RecordQueryFetchFromPartialRecordPlan:
		if p == nil {
			return false
		}
		return isProvablePointProbe(p.GetInner())
	default:
		return false
	}
}

// HintCost: a K-NN probe returns its top-K (or, for an ordered stream, its
// fixed re-ranked horizon) regardless of table size.
func (p *RecordQueryVectorIndexPlan) HintCost(_ []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if p == nil {
		card := vectorScanCardinality(nil)
		return properties.Cost{
			Cardinality: card,
			CPU:         card * properties.ScanCPU * properties.PhysicalWrapperCostMultiplier,
		}
	}
	comps := p.GetPrefixComparisons()
	shape := physicalEqualityShape(comps, p.GetPartitionKeyComponentTypes(), false)
	card := vectorScanCardinality(p)
	partitionCount := len(p.GetPartitionColumns())
	if partitionCount > 0 {
		fullyBound := properties.EqualityBoundsCoverKey(comps, partitionCount)
		if fullyBound && !p.IsOrderedStream() {
			card = properties.SaturatingHeuristicMultiply(
				card, float64(shape.SuccessfulSeekUpperBound),
			)
		} else {
			// A partial prefix fans out over an unknown number of remaining
			// physical partitions. Keep the estimate conservative; multiplying
			// k only by the known signed-zero choices would advertise a false
			// N*k bound.
			card = properties.LeafScanCardinality
		}
	}
	return addPhysicalRangeSeekCost(properties.Cost{
		Cardinality: card,
		CPU: properties.SaturatingHeuristicMultiply(
			properties.SaturatingHeuristicMultiply(card, properties.ScanCPU),
			properties.PhysicalWrapperCostMultiplier,
		),
	}, shape)
}

// HintCost: an aggregate index materializes one row per group.
func (p *RecordQueryAggregateIndexPlan) HintCost(_ []properties.Cost, stats properties.StatisticsProvider) properties.Cost {
	if p == nil || p.GetIndexPlan() == nil {
		return properties.Cost{
			Cardinality: properties.MaxFiniteHeuristic,
			CPU:         properties.MaxFiniteHeuristic,
		}
	}
	if p.GetPhysicalGroupingPrefixCount() < len(p.GetGroupCols()) {
		// Positive PERMUTED_MIN/MAX is ineligible under RFC-208. Saturation
		// makes a hand-built survivor maximally unattractive without injecting
		// infinity into the total cost preorder.
		return properties.Cost{
			Cardinality: properties.MaxFiniteHeuristic,
			CPU:         properties.MaxFiniteHeuristic,
		}
	}
	// Price from the EMBEDDED INDEX PLAN's record types, through the same
	// indexBaseCardinality every other index leaf uses -- not from
	// GetRecordTypeName(), which is an IDENTITY field and answers for at most one
	// type. Two bugs met there once collected statistics made counts real:
	//
	// Its three construction sites (rule_aggregate_data_access.go) set it as
	// `if len(rts) > 0 { name = rts[0] }`. With NO declared types the name is
	// EMPTY, and an empty name asks a provider for the WHOLE STORE -- so an
	// aggregate leaf priced itself from the sum of every table in the schema
	// while a typed sibling in the same plan priced one. With SEVERAL declared
	// types it priced exactly one of them and ignored the rest.
	//
	// Neither was findable by grepping for RecordTypeCardinality(""): the empty
	// name arrived through a variable, not a literal. Both are gone here because
	// indexBaseCardinality SUMS the index's types and reaches the whole-store
	// fallback only when the plan genuinely declares none.
	tableCard := properties.LeafScanCardinality
	if stats != nil {
		tableCard = indexBaseCardinality(p.GetIndexPlan(), stats)
	}
	cardinality := tableCard * properties.DistinctSelectivity
	if cardinality < 1 {
		cardinality = 1
	}
	shape := physicalEqualityShape(
		p.GetIndexPlan().GetScanComparisons(), p.GetKeyComponentTypes(), true,
	)
	return addPhysicalRangeSeekCost(properties.Cost{
		Cardinality: cardinality,
		CPU: properties.SaturatingHeuristicMultiply(
			properties.SaturatingHeuristicMultiply(cardinality, properties.ScanCPU),
			properties.PhysicalWrapperCostMultiplier,
		),
	}, shape)
}

// HintCost: a literal row source costs nothing to produce.
func (p *RecordQueryValuesPlan) HintCost(_ []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return properties.Cost{Cardinality: 1, CPU: 0}
}

// HintCost: exploding a literal collection yields one row per element; a
// non-literal collection falls back to a small default.
func (p *RecordQueryExplodePlan) HintCost(_ []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	card := 10.0
	if p != nil {
		if cv, ok := p.GetCollectionValue().(*values.ConstantValue); ok {
			if sl, ok := cv.Value.([]any); ok {
				card = float64(len(sl))
				if card < 1 {
					card = 1
				}
			}
		}
	}
	return properties.Cost{Cardinality: card, CPU: 0}
}

// HintCost: a temp-table scan reads an in-memory buffer of unknown size.
func (p *RecordQueryTempTableScanPlan) HintCost(_ []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return properties.Cost{
		Cardinality: properties.LeafScanCardinality,
		CPU:         0,
	}
}

// HintCost: a table function's row count is opaque at plan time.
func (p *RecordQueryTableFunctionPlan) HintCost(_ []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return properties.Cost{
		Cardinality: properties.LeafScanCardinality,
		CPU:         0,
	}
}

// --- single-child, shared formulas ------------------------------------------

// HintCost: one selectivity factor per predicate. Counted via CountConjuncts,
// NOT len(), so this agrees with RecordQueryPredicatesFilterPlan.HintCost and
// NestedLoopJoinCost on the SAME logical residual regardless of whether the
// constructing rule packaged N conditions as one AndPredicate or N top-level
// list entries — see predicates.CountConjuncts's doc comment for why a raw
// len() here reintroduces the shape-dependent cardinality mismatch this cost
// model exists to eliminate.
func (p *RecordQueryFilterPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 || p == nil {
		return properties.Cost{}
	}
	return properties.FilterCost(child[0], predicates.CountConjuncts(p.GetPredicates()))
}

// HintCost: same formula as RecordQueryFilterPlan.HintCost — one selectivity
// factor per CONJUNCT (predicates.CountConjuncts, not len()), so the same
// logical residual costs identically whether it reaches this plan as
// `[a, b]` or as `[And(a, b)]`. Previously duplicated FilterCost's body
// inline while counting via len(); now delegates so there is exactly one
// formula to keep in sync with NestedLoopJoinCost's numPreds.
func (p *RecordQueryPredicatesFilterPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 || p == nil {
		return properties.Cost{}
	}
	return properties.FilterCost(child[0], predicates.CountConjuncts(p.GetPredicates()))
}

// HintCost: record-type discrimination over the child stream.
func (p *RecordQueryTypeFilterPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.TypeFilterCost(child[0])
}

// HintCost: primary-key fetch of the full record per index entry.
func (p *RecordQueryFetchFromPartialRecordPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.FetchCost(child[0])
}

// HintCost: at most one row out, the child's work paid in full.
func (p *RecordQueryFirstOrDefaultPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.FirstOrDefaultCost(child[0])
}

// HintCost: materialize + O(n log n), with NO physical discount so an
// in-memory sort stays strictly more expensive than index-based elimination.
func (p *RecordQueryInMemorySortPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.InMemorySortCost(child[0])
}

// HintCost: duplicate elimination over the child stream.
func (p *RecordQueryDistinctPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.DistinctCost(child[0])
}

// HintCost: primary-key duplicate elimination has the same hash-set work shape
// as unordered value duplicate elimination.
func (p *RecordQueryUnorderedPrimaryKeyDistinctPlan) HintCost(
	child []properties.Cost,
	_ properties.StatisticsProvider,
) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.DistinctCost(child[0])
}

// HintCost: per-row projection, cardinality-preserving.
func (p *RecordQueryMapPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return properties.MapCost(child[0])
}

// HintCost: DefaultOnEmpty passes its child through unchanged — literally,
// Cardinality AND CPU. It is a per-row null-extension shim over the SAME rows
// the child produces, not an alternative implementation competing in the
// memo, so it earns no physical-wrapper CPU discount of its own — unlike
// every other wrapper here, it adds no real execution step worth pricing.
func (p *RecordQueryDefaultOnEmptyPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	return child[0]
}

// HintCost: a temp-table insert emits what it consumed.
func (p *RecordQueryTempTableInsertPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) < 1 {
		return properties.Cost{}
	}
	return properties.Cost{
		Cardinality: child[0].Cardinality,
		CPU:         child[0].CPU * properties.PhysicalWrapperCostMultiplier,
	}
}

// HintCost: a plan-time LIMIT caps the child's cardinality. A runtime cap
// (GetLimitValue != nil) is unknown at plan time — leave the child cardinality
// unreduced (conservative) rather than reading the -1 sentinel as "no rows".
func (p *RecordQueryLimitPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	outCard := child[0].Cardinality
	if p != nil && p.GetLimitValue() == nil {
		if l := p.GetLimit(); l == 0 {
			outCard = 0 // LIMIT 0 → no rows (not "no cap").
		} else if l > 0 && float64(l) < outCard {
			outCard = float64(l)
		}
	}
	return properties.Cost{
		Cardinality: outCard,
		CPU:         child[0].CPU * properties.PhysicalWrapperCostMultiplier,
	}
}

// HintCost: grouped aggregation emits one row per group.
func (p *RecordQueryStreamingAggregationPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	in := child[0].Cardinality
	return properties.Cost{
		Cardinality: in * properties.DistinctSelectivity,
		CPU:         (child[0].CPU + in*properties.StreamingAggCPU) * properties.PhysicalWrapperCostMultiplier,
	}
}

// --- DML --------------------------------------------------------------------

func dmlCost(child []properties.Cost) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	in := child[0].Cardinality
	return properties.Cost{
		Cardinality: in,
		CPU:         (child[0].CPU + in*properties.WriteCPU) * properties.PhysicalWrapperCostMultiplier,
	}
}

// HintCost: one write per consumed row.
func (p *RecordQueryInsertPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return dmlCost(child)
}

// HintCost: one write per consumed row.
func (p *RecordQueryDeletePlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return dmlCost(child)
}

// HintCost: one write per consumed row.
func (p *RecordQueryUpdatePlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return dmlCost(child)
}

// --- n-ary set operators ----------------------------------------------------

func unionLikeCost(child []properties.Cost) properties.Cost {
	sumCard, sumCPU := 0.0, 0.0
	for _, c := range child {
		sumCard += c.Cardinality
		sumCPU += c.CPU
	}
	return properties.Cost{
		Cardinality: sumCard,
		CPU:         (sumCPU + sumCard*properties.UnionCPU) * properties.PhysicalWrapperCostMultiplier,
	}
}

// HintCost: every leg is scanned and concatenated.
func (p *RecordQueryUnionPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return unionLikeCost(child)
}

// HintCost: every leg is scanned and concatenated.
func (p *RecordQueryUnorderedUnionPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return unionLikeCost(child)
}

// HintCost: every leg is scanned and merged.
func (p *RecordQueryMergeSortUnionPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return unionLikeCost(child)
}

// HintCost: output bounded by the smallest leg.
func (p *RecordQueryIntersectionPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	return properties.IntersectionCost(child)
}

// HintCost: output bounded by the smallest leg. With no child costs yet
// (an un-costed memo probe) fall back to a group-cardinality estimate over
// the declared leg count.
func (p *RecordQueryMultiIntersectionOnValuesPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		groupCard := properties.LeafScanCardinality * properties.DistinctSelectivity
		nChildren := len(p.GetChildren())
		if nChildren < 1 {
			nChildren = 1
		}
		return properties.Cost{
			Cardinality: groupCard,
			CPU:         groupCard * properties.IntersectionCPU * float64(nChildren),
		}
	}
	return properties.IntersectionCost(child)
}

// --- recursive operators ----------------------------------------------------

// recursiveCost: the recursive leg is re-executed once per row the seed leg
// produced, so the seed's cardinality multiplies both the output and the
// recursive leg's CPU.
//
// seedCard/recCard are NOT zero-guarded — the same reasoning as
// properties.FlatMapCost's doc comment applies here: an exact zero is a
// genuine empty seed (e.g. a LIMIT 0 seed leg), which correctly recurses zero
// times and must yield a zero-row CTE, not
// LeafScanCardinality*recCard rows conjured from a seed that produced none.
func recursiveCost(child []properties.Cost) properties.Cost {
	seedCard, recCard := child[0].Cardinality, child[1].Cardinality
	return properties.Cost{
		Cardinality: seedCard * recCard,
		CPU:         (child[0].CPU + seedCard*child[1].CPU) * properties.PhysicalWrapperCostMultiplier,
	}
}

// levelUnionBufferTouches counts the temp-table round-trips the level-at-a-time
// recursive union pays PER materialized frontier row that the DFS join does not
// — the cost signature of the two operators' different residency, grounded in
// the executor:
//
//   - The union executor (executor/recursive_union_cursor.go) drives the
//     recursion through two ping-ponging temp tables. Each frontier row is
//     WRITTEN into the insert table (tempTableInsertCursor.OnNext → TempTable.Add)
//     and later READ back as the next level's driver (a TempTableScanPlan over the
//     table the buffers just flipped into) — two buffer touches per row. On top of
//     that the temp table's byte charge is MONOTONIC: Clear does NOT refund
//     (executor/evaluation_context.go, TempTable.charged), so a drained frontier's
//     residency is re-charged ("echoed") into the reused buffer rather than
//     released — the materialized set stays resident until statement teardown
//     (ReleaseCharges).
//   - The DFS cursor (executor/recursive_cursor.go) buffers NO level: it charges
//     one stack slot per open depth on push (chargeNode) and RELEASES it on pop
//     (releaseNodes), streaming a single root→leaf path. Peak residency is the
//     path depth, not the whole output.
//
// So the level union does a write + read-back (2 touches) on every one of the
// ~output-cardinality rows it materializes; the DFS join does neither. This makes
// the level union strictly costlier for equal children, so the planner prefers
// DFS on COST — a preference that survives wrapper-identity changes (RFC-184 W2),
// unlike the structural compareRecursiveCTE tie-break. Not an epsilon nudge: the
// term is a genuine per-row buffer cost at the union merge rate.
const levelUnionBufferTouches = 2

// HintCost: depth-first recursive traversal from each root row. The DFS cursor
// streams one root→leaf path with a charge-once-per-depth stack (see
// levelUnionBufferTouches), so it carries no level-buffer term.
func (p *RecordQueryRecursiveDfsJoinPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) < 2 {
		return properties.Cost{}
	}
	return recursiveCost(child)
}

// HintCost: level-at-a-time recursive union from the initial level. It costs the
// same base recursion as the DFS join PLUS a level-buffer echo: every
// materialized frontier row is written to and read back from a temp table, and
// the drained buffer's charge is echoed (not refunded) into the next level (see
// levelUnionBufferTouches). The added CPU term makes the union strictly costlier
// than the DFS join for identical children, so the planner prefers DFS on cost.
// This formula's ONE body lives on HintCostWithin (cardinality_bounds.go),
// because the buffer term is charged per materialized OUTPUT row and therefore
// has to see the CLAMPED cardinality. Delegating with an unknown interval makes
// the clamp a deterministic no-op, so an un-bounded caller gets exactly the
// pre-RFC-195 answer — and there is no second copy for a test to exercise while
// production runs the other one.
func (p *RecordQueryRecursiveLevelUnionPlan) HintCost(child []properties.Cost, stats properties.StatisticsProvider) properties.Cost {
	return p.HintCostWithin(child, properties.UnknownCardinalities(), stats)
}

// defaultVectorHorizon is the bounded re-ranked horizon an ordered-stream scan
// streams, decoupled from the probe width.
const defaultVectorHorizon = 200.0

// vectorScanCardinality returns the plan-time top-K when it is a literal int,
// else a small default. An ORDERED-STREAM scan (RFC-156 Phase B) is NOT self-
// limited to k — it streams its fixed re-ranked horizon (the re-rank budget,
// decoupled from the probe width) — so it is costed at the horizon, not k. This
// makes a residual-bearing ordered scan correctly more expensive than a folded
// top-k scan, and lets the SinkLimit fold win whenever it is applicable.
func vectorScanCardinality(plan *RecordQueryVectorIndexPlan) float64 {
	const defaultK = 10.0
	if plan == nil || plan.GetK() == nil {
		return defaultK
	}
	if plan.IsOrderedStream() {
		return defaultVectorHorizon
	}
	// Plan-time cost estimation: a non-constant or erroring K declines to the
	// default cardinality rather than failing planning.
	kv, err := plan.GetK().Evaluate(nil)
	if err != nil {
		return defaultK
	}
	switch n := kv.(type) {
	case int:
		if n > 0 {
			return float64(n)
		}
	case int32:
		if n > 0 {
			return float64(n)
		}
	case int64:
		if n > 0 {
			return float64(n)
		}
	}
	return defaultK
}
