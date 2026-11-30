// Portions derived from FoundationDB Record Layer (CardinalitiesProperty.java,
// PlanningCostModel.java),
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// planRowLayout is a plan's output row layout — the frontier the identities
// above are stated in. Nil-safe: a missing leg has no layout, and the
// resolution then declines rather than panicking.
//
// A FlatMap needs its own arm to DECLINE, and it declines in three places, not
// two. Two are local: a resultValue that is not a bare QuantifiedObjectValue,
// and one correlated to neither leg. The third is TRANSITIVE, and it is why the
// recursion is here at all -- when the correlated leg is itself a FlatMap that
// declines, planRowLayout carries that nil upward.
//
// Fall-through cannot produce the third. GetResultType is resultValue.Type()
// and a QOV's Type() is its FlowedType(), so wherever the leg HAS a layout the
// two agree -- which is exactly why a fixture built from scan legs cannot tell
// the arm from fall-through, and why the pin for this uses a nested FlatMap.
// Nest a declining one under another and they diverge: the arm answers nil,
// fall-through answers the wrapper's own type. That type EXISTS, and is
// precisely the row nobody checked.
//
// The LOCAL declines are reachable; the TRANSITIVE one is not, and the two must
// not be conflated. Reachable: pkThreadThroughResultValue accepts a bare QOV OR
// a RecordConstructorValue whose PK fields are direct uncomputed reads, while
// planRowLayout accepts the bare QOV alone -- so a RecordConstructor FlatMap
// threads a PK successfully and still declines here, which is the intended
// answer (this file can prove the identity without naming the row's layout).
//
// Unreachable: a FlatMap whose selected leg is ANOTHER declining FlatMap cannot
// arrive through the FK-cap entries, because those need computePKThread to have
// succeeded and both orientations die there. Selected via the inner alias the
// leg is a FlatMap, and scanBindingOfLeaf has no FlatMap case -- it falls to
// default, so innerFullyBindsThread is false. Selected via the outer,
// innerFullyBindsThread itself calls planRowLayout(fm.GetOuter()), gets the
// nil, finds the frontier unknown and fails closed.
//
// That is scoped to the FK-cap entries deliberately, and is NOT a universal
// over every caller: computeMapPKThread passes singleChildRowLayout as an EAGER
// argument with no .ok guard, so planRowLayout does run on a declining leg
// there. The conclusion still holds, but NOT because childThread.ok is false --
// the Reachable paragraph above says the opposite, that a RecordConstructor
// threads a PK and declines a layout. It holds by three routes, none of them
// pinned, and they differ in KIND rather than in degree. A bare QOV over
// childAlias returns childThread without ever reading the layout, so the nil is
// harmless by being unused. A RecordConstructor reaches pkThreadThroughFields,
// which fails closed on the unknown frontier that nil produces. Anything else
// -- a computed value, or nil -- returns the zero pkThread, also without
// reading the layout. Only the middle one is a fail-closed check; the other two
// simply never consult it.
//
// The recursion is therefore insurance, and the test that drives it hand-builds
// the resultValue rather than reaching it from a plan.
//
// Every hop of an FK chain past the first has a FlatMap as its OUTER, so the
// outer call is the one that nests at all: a wrong answer there would let the
// cap fire on hop 1 and silently stop on hops 2..n -- the order-dependent
// estimate fkChainCardinalityCap was written to remove.
//
// The derivation is the resultValue's, because the resultValue is what shapes
// the emitted row: a bare QuantifiedObjectValue over one of the two aliases
// emits THAT leg's row unchanged, so the FlatMap's layout is that leg's. Any
// other resultValue (a RecordConstructor merging both legs, a computed value)
// produces a row this file cannot name a layout for, and declines — the same
// fail-closed answer, reached deliberately rather than by omission.
func planRowLayout(p plans.RecordQueryPlan) values.Type {
	switch pl := p.(type) {
	case nil:
		return nil
	case *plans.RecordQueryFlatMapPlan:
		if pl == nil {
			return nil
		}
		qov, ok := values.AsQuantifiedObjectValue(pl.GetResultValue())
		if !ok {
			return nil
		}
		switch qov.Correlation() {
		case pl.GetInnerAlias():
			return planRowLayout(pl.GetInner())
		case pl.GetOuterAlias():
			return planRowLayout(pl.GetOuter())
		}
		return nil
	}
	return p.GetResultType()
}

// singleChildRowLayout is planRowLayout for the sole child of a one-input
// plan, mirroring pkThreadFromSingleChild's shape check: anything but exactly
// one child has no single row layout to speak about.
func singleChildRowLayout(children []plans.RecordQueryPlan) values.Type {
	if len(children) != 1 {
		return nil
	}
	return planRowLayout(children[0])
}

type leafScanBinding struct {
	comparisons   []*predicates.ComparisonRange
	physicalTypes []values.Type
}

// scanBindingOfLeaf resolves p down through the same identity-preserving
// wrappers as the old scanComparisonsOfLeaf walk and returns the bottommost
// scan/index leaf's comparisons together with their aligned authoritative
// physical key types. Keeping those parallel vectors in one result prevents a
// correlated disjointness proof from reconstructing the target domain from
// the comparand or from a display name.
func scanBindingOfLeaf(p plans.RecordQueryPlan) (leafScanBinding, bool) {
	switch pl := p.(type) {
	case *plans.RecordQueryScanPlan:
		if pl == nil {
			return leafScanBinding{}, false
		}
		return leafScanBinding{
			comparisons: pl.GetScanComparisons(), physicalTypes: pl.GetKeyComponentTypes(),
		}, true
	case *plans.RecordQueryIndexPlan:
		if pl == nil {
			return leafScanBinding{}, false
		}
		// The cap sums one partition of the inner table per distinct outer
		// primary key. A fan-out index can emit the same physical inner record
		// under multiple indexed values, so two outer probes can overlap even
		// though their bind values differ. That breaks the partition proof before
		// this index ever becomes a later hop's outer thread. Require the same
		// explicit duplicate-free signal computePKThread requires; an unstamped
		// hand-built/stale plan fails closed as Java's empty-candidate default.
		if !pl.ProducesDistinctRecords() {
			return leafScanBinding{}, false
		}
		return leafScanBinding{
			comparisons: pl.GetScanComparisons(), physicalTypes: pl.GetKeyComponentTypes(),
		}, true
	case *plans.RecordQueryCoveringIndexPlan:
		// Same physical range, same entry order, same duplicate-freedom — the
		// binding is the inner's. Recursed, not restated, so the fan-out guard
		// above cannot be lost here. The wrapper is a field, so the fetch arm
		// below does not reach it.
		return scanBindingOfLeaf(pl.GetIndexPlan())
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		return scanBindingOfSingleChild(pl.GetChildren())
	case *plans.RecordQueryTypeFilterPlan:
		return scanBindingOfSingleChild(pl.GetChildren())
	default:
		return leafScanBinding{}, false
	}
}

func scanBindingOfSingleChild(children []plans.RecordQueryPlan) (leafScanBinding, bool) {
	if len(children) != 1 {
		return leafScanBinding{}, false
	}
	return scanBindingOfLeaf(children[0])
}

// fkChainCardinalityCap returns a sound, PROVABLE upper bound on fm's total
// output cardinality — the size of the table its inner leg probes — and
// whether that bound could be proven at all. It fires exactly when fm's
// inner leg equality-binds the FULL primary key the outer chain has already
// established itself to be threaded through (computeFlatMapPKThread's
// precondition), which is precisely the condition under which "every probe's
// results, summed over all outer rows, cannot exceed the probed table's own
// row count" is sound (see the file doc comment for why the general form of
// this cap is unsound and what recovers soundness here).
//
// THE STRUCTURE IS PROVEN; THE NUMBER IS ONLY AS GOOD AS stats. The binding
// argument above is structural and holds absolutely. The magnitude it is
// applied to comes from RecordTypeCardinality, which since RFC-236 may be a
// count collected offline and since gone stale — a table that has grown makes
// this "bound" an UNDER-estimate, which is the direction that would be unsound
// if anything treated it as a proof.
//
// Nothing does, and nothing may. The result feeds fkChainCappedInnerCost and
// reaches properties.Cost only. The proof side — Cardinalities,
// provenCardinalities, CardinalityProver — takes no StatisticsProvider at all,
// so a stale count can cost a plan and can never drop a row. That separation is
// the whole reason collected statistics are safe to switch on, and it is pinned
// by TestCardinalityProofTakesNoStatistics in the properties package. Routing
// this value into a Cardinalities bound would break it.
func fkChainCardinalityCap(fm *plans.RecordQueryFlatMapPlan, stats properties.StatisticsProvider) (float64, bool) {
	outerThread := computePKThread(fm.GetOuter())
	if !outerThread.ok {
		return 0, false
	}
	if !innerFullyBindsThread(fm, outerThread) {
		return 0, false
	}
	innerRecordType, ok := singleLeafRecordType(fm.GetInner())
	if !ok {
		return 0, false
	}
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	return stats.RecordTypeCardinality(innerRecordType), true
}

// rightDeepFKChainCost costs a right-deep FlatMap spine
// FlatMap(L0, FlatMap(L1, ... FlatMap(Lk-1, Lk))) as its left-deep
// re-association FlatMap(...FlatMap(L0, L1)..., Lk). Both execute every leg the
// same number of times, but only the left-deep form exposes each hop's proven
// FK-chain cap: in the right-deep form the cap of hop i is invisible to the
// FlatMap that multiplies its per-execution estimate by the outer
// cardinality. It applies only when the first hop's cap is provable, so a
// spine that never threads a primary key keeps its plain estimate.
func rightDeepFKChainCost(
	fm *plans.RecordQueryFlatMapPlan,
	outerCost properties.Cost,
	stats properties.StatisticsProvider,
	ctx PlanContext,
) (properties.Cost, bool) {
	legs := []plans.RecordQueryPlan{fm.GetOuter()}
	aliases := []values.CorrelationIdentifier{fm.GetOuterAlias()}
	rest := fm.GetInner()
	for {
		next, ok := rest.(*plans.RecordQueryFlatMapPlan)
		if !ok || next == nil {
			break
		}
		legs = append(legs, next.GetOuter())
		aliases = append(aliases, next.GetOuterAlias())
		rest = next.GetInner()
	}
	if len(legs) < 2 || rest == nil {
		return properties.Cost{}, false
	}
	legs = append(legs, rest)
	thread := computePKThread(legs[0])
	if !thread.ok || !legFullyBindsThread(legs[1], aliases[0], planRowLayout(legs[0]), thread) {
		return properties.Cost{}, false
	}
	if stats == nil {
		stats = properties.DefaultStatistics{}
	}
	acc := outerCost
	for i := 1; i < len(legs); i++ {
		legCost := concretePlanCost(legs[i], stats, ctx)
		inner := legCost
		if thread.ok && legFullyBindsThread(legs[i], aliases[i-1], planRowLayout(legs[i-1]), thread) {
			if recordType, ok := singleLeafRecordType(legs[i]); ok {
				fixedCPU, derived := fkChainInnerFixedCPU(legs[i], ctx)
				if !derived {
					fixedCPU = legCost.CPU
				}
				cap := stats.RecordTypeCardinality(recordType)
				if corrected, applied := fkChainCappedInnerCost(acc, legCost, cap, fixedCPU); applied {
					inner = corrected
				}
			}
			// The accumulated rows are now 1:1 with distinct rows of this leg's
			// table, which is the thread the next hop must bind.
			thread = computePKThread(legs[i])
		} else {
			thread = pkThread{}
		}
		acc = properties.FlatMapCost(acc, inner)
	}
	return acc, true
}

// fkChainCappedInnerCost derives a CPU-consistent average inner Cost for a
// FlatMap hop once fkChainCardinalityCap has proven the hop emits at most cap
// rows across all outer probes. fixedPerExecutionCPU is the part of the inner
// CPU paid every time FlatMap opens that inner, even when the probe returns no
// row: an isolated point-probe GetRange and every additional physical range
// seek are the two leaf examples. Only the remaining row-dependent CPU scales
// with the reduced average result cardinality.
//
// FlatMap executes the inner once per emitted outer row. Therefore a binding
// cap changes the estimated rows returned by one execution from innerCard to
// cap/outerCard, but it does not change the number of executions. Scaling the
// entire CPU by that ratio would erase real startup work: 1,000 distinct outer
// keys probing a 20-row table still open 1,000 cursors/ranges even though only
// 20 probes can return a row. Java's model likewise uses the FlatMap outer
// cardinality to reason about how often the inner is executed; this numeric
// statistics cap is a Go extension, not permission to reduce that count.
//
// Callers that cannot structurally derive the fixed component pass inner.CPU.
// That still applies the proven cardinality cap while conservatively preserving
// all CPU. A negative or oversized fixed component is clamped to [0,inner.CPU]
// so the helper remains safe for hand-built plans and direct property tests.
func fkChainCappedInnerCost(
	outer, inner properties.Cost,
	cap float64,
	fixedPerExecutionCPU float64,
) (properties.Cost, bool) {
	outerCard := outer.Cardinality
	if outerCard <= 0 || inner.Cardinality <= 0 ||
		math.IsNaN(outerCard) || math.IsInf(outerCard, 0) ||
		math.IsNaN(inner.Cardinality) || math.IsInf(inner.Cardinality, 0) ||
		math.IsNaN(inner.CPU) || math.IsInf(inner.CPU, 0) || inner.CPU < 0 ||
		math.IsNaN(cap) || math.IsInf(cap, 0) || cap < 0 {
		return properties.Cost{}, false
	}
	uncappedTotal := properties.SaturatingHeuristicMultiply(outerCard, inner.Cardinality)
	if cap >= uncappedTotal {
		return properties.Cost{}, false // not binding — inner's own estimate already satisfies the bound
	}
	averageCardinality := cap / outerCard
	r := averageCardinality / inner.Cardinality
	if math.IsNaN(fixedPerExecutionCPU) || math.IsInf(fixedPerExecutionCPU, 0) {
		fixedPerExecutionCPU = inner.CPU
	}
	if fixedPerExecutionCPU < 0 {
		fixedPerExecutionCPU = 0
	}
	if fixedPerExecutionCPU > inner.CPU {
		fixedPerExecutionCPU = inner.CPU
	}
	variableCPU := inner.CPU - fixedPerExecutionCPU
	return properties.Cost{
		Cardinality: averageCardinality,
		CPU: properties.SaturatingHeuristicAdd(
			fixedPerExecutionCPU,
			properties.SaturatingHeuristicMultiply(variableCPU, r),
		),
	}, true
}

// singleLeafRecordType resolves p down to its bottommost scan/index leaf
// (through the same wrappers computePKThread sees through) and returns that
// leaf's single record type.
func singleLeafRecordType(p plans.RecordQueryPlan) (string, bool) {
	switch pl := p.(type) {
	case *plans.RecordQueryScanPlan:
		rts := pl.GetRecordTypes()
		if len(rts) != 1 {
			return "", false
		}
		return rts[0], true
	case *plans.RecordQueryIndexPlan:
		rts := pl.GetRecordTypes()
		if len(rts) != 1 {
			return "", false
		}
		return rts[0], true
	case *plans.RecordQueryCoveringIndexPlan:
		// A field, not a child: the fetch arm below cannot reach the scan
		// through it, and the record types it reports are the inner's.
		return singleLeafRecordType(pl.GetIndexPlan())
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		return singleLeafRecordTypeFromChildren(pl.GetChildren())
	case *plans.RecordQueryTypeFilterPlan:
		return singleLeafRecordTypeFromChildren(pl.GetChildren())
	case *plans.RecordQueryPredicatesFilterPlan:
		return singleLeafRecordTypeFromChildren(pl.GetChildren())
	case *plans.RecordQueryFilterPlan:
		return singleLeafRecordTypeFromChildren(pl.GetChildren())
	default:
		return "", false
	}
}

func singleLeafRecordTypeFromChildren(children []plans.RecordQueryPlan) (string, bool) {
	if len(children) != 1 {
		return "", false
	}
	return singleLeafRecordType(children[0])
}
