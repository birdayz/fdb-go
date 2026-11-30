// Portions derived from FoundationDB Record Layer (
// ImplementNestedLoopJoinRule.java, FieldValue.java, PartitionSelectRule.java,
// RewriteOuterJoinRule.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// normalizeMaterializedJoinPrograms validates that a materialized NLJ's two
// selected legs can each state the carrier its programs will be bound against,
// and residualizes its predicates without changing their Value programs.
//
// IT USED TO REWRITE THEM, and the rewrite has been REMOVED rather than left
// unreachable. Its whole job was to cross the record-name divergence: a logical
// leg root kept the table's nominal row (I ITEMS) while the selected scan
// published the same row anonymously, those counted as two different exact
// types, and the exact pair binder rejected a program that still named the
// logical one. Record names are provenance in Java (Type.Record.equals compares
// typeCode, nullability and fields) and now in Go, so the two are ONE type and
// there is nothing left to cross.
//
// Re-rooting them anyway — onto the same exact row, purely to swap which QOV
// INSTANCE the program hangs from — is not a smaller version of the old job, it
// is a different and unsafe one: a leg's QOV also carries the buried-source leg
// table that identifies gathered/box sub-windows, exact identity deliberately
// excludes it, and the physical carrier's table is not the logical root's. So
// an instance swap silently retargets those sub-windows. Measured: it made a
// three-leg `ORDER BY` over a gathered unnest and a DISJOINT multi-source
// unnest GROUP BY fail to plan at all, with a nested buried source pointing at
// a slot that is not a record.
//
// The legs are still checked, because a leg that cannot state a carrier is a
// malformed plan and this is where that was caught.
func normalizeMaterializedJoinPrograms(
	preds []predicates.QueryPredicate,
	result values.Value,
	leftPlan plans.RecordQueryPlan,
	leftAlias values.CorrelationIdentifier,
	rightPlan plans.RecordQueryPlan,
	rightAlias values.CorrelationIdentifier,
) ([]predicates.QueryPredicate, values.Value, error) {
	for _, leg := range []struct {
		plan  plans.RecordQueryPlan
		alias values.CorrelationIdentifier
		label string
	}{
		{plan: leftPlan, alias: leftAlias, label: "left"},
		{plan: rightPlan, alias: rightAlias, label: "right"},
	} {
		if leg.plan == nil || leg.alias.IsZero() {
			return nil, nil, fmt.Errorf(
				"materialized join %s result leg is missing its selected plan or alias", leg.label,
			)
		}
		layout, layoutErr := leg.plan.ProvidedOutputLayout()
		if layoutErr != nil {
			return nil, nil, fmt.Errorf(
				"materialized join %s result selected layout: %w", leg.label, layoutErr,
			)
		}
		if _, targetErr := values.NewPhysicalCarrierQOV(leg.alias, layout); targetErr != nil {
			return nil, nil, fmt.Errorf(
				"materialized join %s exact binding: %w", leg.label, targetErr,
			)
		}
	}
	// The materialized join evaluates these predicates against each row pair,
	// just as a FlatMap's physical filters do. Select's partitioned ranges are
	// structural and must become executable comparisons at this boundary too.
	residuals, err := predicates.ToResidualPredicates(preds)
	if err != nil {
		return nil, nil, err
	}
	return residuals, result, nil
}

// buildCorrelatedFlatMapPlan constructs the correlated-FlatMap join plan —
// the per-quantifier-property lowering shared by the 2-quantifier
// leftDepsRight/rightDepsLeft branches (yieldGeneralFlatMap) and the
// 3-quantifier existential arm's step-1 (the existential peel): the
// inner leg re-executes per outer row with the outer bound under outerCorr;
// a null-on-empty inner wraps in DefaultOnEmpty (Java's
// planPartitionToPhysical); a strict-single inner wraps in the strict
// FirstOrDefault.
//
// Returns the plan plus the outer and inner quantifiers the caller's FlatMap
// wrapper must range over, and ok=false when the fail-closed buried-reference
// verifier declines. The quantifiers are returned rather than built by the
// caller because every compensating operator this helper adds (the join-pred
// filter, the FirstOrDefault/DefaultOnEmpty wrap, the outer-pred filter) is
// MEMOIZED here and its quantifier ADVANCES in lockstep with the plan — so the
// memo costs the expression that actually executes. Building the quantifiers
// outside, over the raw outerExpr/innerExpr, is exactly the RFC-183 §11/§12
// defect: the plan pointer holds the compensated chain while the quantifier
// holds the uncompensated input, which both under-prices the join by the
// selectivity of the filters the memo cannot see and blocks the wrapper
// deletion (collapsing to the quantifier would silently drop the
// DefaultOnEmpty — wrong outer-join NULLs — and the residual filters).
func buildCorrelatedFlatMapPlan(
	call *ExpressionRuleCall,
	preds []predicates.QueryPredicate,
	resultValue values.Value,
	outerPlan, innerPlan plans.RecordQueryPlan,
	outerCorr, innerCorr values.CorrelationIdentifier,
	outerExpr, innerExpr expressions.RelationalExpression,
	joinType plans.JoinType,
	outerNullOnEmpty, innerNullOnEmpty bool,
	innerStrictSingle bool,
	freezeLegs bool,
) (*plans.RecordQueryFlatMapPlan, expressions.Quantifier, expressions.Quantifier, bool, error) {
	outerPreds, joinPreds, err := partitionCorrelatedFlatMapPredicates(preds, innerCorr)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	outerPlan, outerExpr, outerLayoutNullSupplying, err := wrapCorrelatedFlatMapOuterDefaultOnEmpty(
		call, outerPlan, outerExpr, outerCorr, outerNullOnEmpty, freezeLegs,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	outerLayout, physicalOuter, innerLayout, physicalInner, innerPlan, innerExprForMemo, err := normalizeCorrelatedFlatMapInnerPlan(
		outerPlan, innerPlan, outerCorr, innerCorr, innerExpr,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	outerQ, innerQ := buildCorrelatedFlatMapBaseQuantifiers(
		call, outerCorr, innerCorr, outerExpr, innerExprForMemo, freezeLegs,
	)

	joinPreds, outerPreds, err = translateCorrelatedFlatMapPredicates(
		outerLayout, innerLayout, outerCorr, innerCorr,
		physicalOuter, physicalInner,
		innerNullOnEmpty, joinType, innerStrictSingle,
		joinPreds, outerPreds,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	// LEFT-OUTER null-extension, the Java way (ImplementNestedLoopJoinRule.java:310-330
	// / ImplementSimpleSelectRule:100-109): wrap the inner in DefaultOnEmpty so a
	// non-matching outer row yields one all-NULL inner row instead of being dropped.
	// The FlatMap stays a PURE map (no leftOuter flag) — the outer-join semantics are
	// emergent from this wrapper, exactly like Java's FlatMap, and DefaultOnEmpty's
	// OrElse continuation carries the empty-vs-nonempty decision so the null-extension
	// is resume-safe across pages (the prior in-memory leftOuter flag re-decided this
	// from scratch on every resume → spurious null rows / paging that never advanced).
	// Two sources land here: a quantifier RewriteOuterJoinRule marked null-on-empty
	// (innerNullOnEmpty), and a directly LEFT-OUTER join type — both are LEFT OUTER,
	// and they differ in where their ON-predicates are.
	//
	// The rewritten member's ON-predicates already sit BELOW this boundary (inside
	// the correlated inner SUBSEL / pushed onto the inner probe), so they filter
	// before the null-fill, and its select-level predicates are WHERE-class.
	// Predicate placement then follows Java's planPartitionToPhysical: the wrap
	// (DefaultOnEmpty) comes FIRST, the select-level predicates filter ABOVE it,
	// seeing the null-extended row and dropping it on a non-matching comparison
	// (`… LEFT JOIN e ON … WHERE e.fname = 'x'` drops the null-extended rows;
	// placed below the wrap, the filter ran before the null-fill and the extended
	// row survived unfiltered — rows Java drops).
	//
	// A LEFT-OUTER-typed select (RewriteOuterJoinRule's input, which Java does not
	// have: its null-on-empty leg's ON conjuncts always live inside that leg) keeps
	// its ON conjuncts in its own predicate list — every predicate it has is one.
	// They all filter the inner BELOW the wrap, whichever legs they read: one
	// reading only the preserved leg empties the inner for that row, which the
	// wrap then null-extends, as the outer join does. Above the wrap they dropped
	// the preserved rows the outer join keeps (INNER rows).
	//
	// The strict-single (scalar subquery) wrap keeps its predicates BELOW too:
	// they are the subquery's own correlation, part of the subquery body the
	// at-most-one-row check applies to.
	if joinType == plans.JoinLeftOuter && !innerStrictSingle {
		joinPreds = append(joinPreds, outerPreds...)
		outerPreds = nil
	}
	innerQ, innerLayoutNullSupplying, err := buildCorrelatedFlatMapInner(
		call, innerQ, innerPlan, innerCorr, joinPreds, joinType, innerNullOnEmpty, innerStrictSingle,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	outerQ, err = wrapCorrelatedFlatMapOuterFilter(call, outerQ, outerPlan, outerCorr, outerPreds)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}

	// The correlated FlatMap is its own cascades expression carrying its two leg
	// edges directly (RFC-184 W2, no physicalFlatMapWrapper). It ranges over the
	// SAME memo quantifiers the compensating lockstep chains above built — outerQ
	// over the (optionally filtered) outer, innerQ over the DefaultOnEmpty/
	// FirstOrDefault/filter inner — so the plan and its quantifiers can no longer
	// diverge. The correlated inner leg is a frozen final singleton (the fod/filter
	// disentangle), so extraction resolves it faithfully and the correlation the
	// FlatMap binds is preserved.
	flatMapPlan, err := plans.NewRecordQueryFlatMapPlanFromQuantifiersWithNullSupplying(
		outerQ, innerQ,
		outerCorr, innerCorr,
		resultValue, false,
		outerLayoutNullSupplying, innerLayoutNullSupplying,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, expressions.Quantifier{}, false, err
	}
	return flatMapPlan, outerQ, innerQ, true, nil
}

// wrapCorrelatedFlatMapOuterDefaultOnEmpty wraps a null-on-empty outer in DefaultOnEmpty.
//
// A null-on-empty OUTER null-extends exactly as a null-on-empty inner does
// below (Java's planPartitionToPhysical treats the two legs alike):
// DefaultOnEmpty first, the outer's select-level predicates filtering ABOVE
// it. It is wrapped HERE, before anything reads the outer's layout, because
// the wrapped plan is the outer this FlatMap binds: the inner's correlated
// references are normalized against its carrier below, so the inner reads
// the row the executor hands it — the NULL row DefaultOnEmpty supplies for an
// empty input included.
func wrapCorrelatedFlatMapOuterDefaultOnEmpty(
	call *ExpressionRuleCall,
	outerPlan plans.RecordQueryPlan,
	outerExpr expressions.RelationalExpression,
	outerCorr values.CorrelationIdentifier,
	outerNullOnEmpty bool,
	freezeLegs bool,
) (plans.RecordQueryPlan, expressions.RelationalExpression, bool, error) {
	if !outerNullOnEmpty {
		return outerPlan, outerExpr, false, nil
	}
	var baseQ expressions.Quantifier
	if freezeLegs {
		baseQ = expressions.NamedPhysicalQuantifier(outerCorr, call.MemoizeFinalExpression(outerExpr))
	} else {
		baseQ = expressions.NamedPhysicalQuantifier(outerCorr, call.MemoizeExpression(outerExpr))
	}
	flowedType, err := baseQ.GetFlowedObjectType()
	if err != nil {
		return nil, nil, false, err
	}
	doePlan, err := plans.NewRecordQueryDefaultOnEmptyPlanFromQuantifier(baseQ, values.NewNullValue(flowedType))
	if err != nil {
		return nil, nil, false, err
	}
	return doePlan, doePlan, true, nil
}

// buildCorrelatedFlatMapBaseQuantifiers constructs the base quantifiers.
//
// The base quantifiers, from which the compensating chains below advance.
//
// ALIAS CONTRACT — every quantifier here, base AND advancing, carries the
// FlatMap plan's ACTUAL outer/inner correlation alias (outerCorr/innerCorr).
// NOT fresh aliases. The inner probe reports (D.2) its correlation to the
// bound outer alias; the Reference.GetCorrelatedTo aggregation subtracts each
// member's quantifier aliases from its children's correlations, so a fresh
// alias fails to subtract the bound outer/inner aliases and a COMPLETED
// (self-contained) inner join leaks them as if externally correlated → an
// upper multiway join sees the subplan as still correlated and skips/misroutes
// valid alternatives. A FlatMap that binds X is not correlated to X; binding
// with the real aliases makes the aggregation report so. (The correlated-
// EXISTS paths use buildExistsCompensationChain's preserve-alias mode: outer
// via the named outer alias, inner via NamedPhysicalQuantifier(inner alias)
// over the FOD wrapper.)
//
// This is the OPPOSITE of implementExistentialSelect's fresh-alias mode, and
// deliberately so — do not "harmonize" them. There the advancing quantifiers
// must mint fresh aliases, because that chain stacks TWO PredicatesFilters
// (below-FOD join preds, above-FOD existential residual) whose alias-aware
// memo interning collapses them into one if they share an alias, silently
// dropping a predicate. HERE each chain holds at most one filter plus one
// distinct FOD/DOE wrap, so nothing can intern away, and the correlation
// bookkeeping above requires the real aliases. Two sites, two contracts, both
// load-bearing.
//
// The inner base ranges over innerExprForMemo, never innerExpr: when the
// buried-leg rebase above rewrote the inner, the memoized expression must
// report the REBASED correlations (see the block comment at that rebase).
func buildCorrelatedFlatMapBaseQuantifiers(
	call *ExpressionRuleCall,
	outerCorr, innerCorr values.CorrelationIdentifier,
	outerExpr, innerExprForMemo expressions.RelationalExpression,
	freezeLegs bool,
) (expressions.Quantifier, expressions.Quantifier) {
	if freezeLegs {
		return expressions.NamedPhysicalQuantifier(outerCorr, call.MemoizeFinalExpression(outerExpr)),
			expressions.NamedPhysicalQuantifier(innerCorr, call.MemoizeFinalExpression(innerExprForMemo))
	}
	return expressions.NamedPhysicalQuantifier(outerCorr, call.MemoizeExpression(outerExpr)),
		expressions.NamedPhysicalQuantifier(innerCorr, call.MemoizeExpression(innerExprForMemo))
}

func partitionCorrelatedFlatMapPredicates(
	preds []predicates.QueryPredicate,
	innerCorr values.CorrelationIdentifier,
) (outerPreds, joinPreds []predicates.QueryPredicate, err error) {
	// Java's ImplementNestedLoopJoinRule residualizes the select predicates
	// before constructing either leg's filter.
	preds, err = predicates.ToResidualPredicates(preds)
	if err != nil {
		return nil, nil, err
	}
	for _, pred := range preds {
		corrSet := predicates.GetCorrelatedToOfPredicate(pred)
		if corrSet != nil {
			if _, ok := corrSet[innerCorr]; ok {
				joinPreds = append(joinPreds, pred)
				continue
			}
		}
		outerPreds = append(outerPreds, pred)
	}
	return outerPreds, joinPreds, nil
}

func normalizeCorrelatedFlatMapInnerPlan(
	outerPlan, innerPlan plans.RecordQueryPlan,
	outerCorr, innerCorr values.CorrelationIdentifier,
	innerExpr expressions.RelationalExpression,
) (values.OrdinalLayout, values.QuantifiedObjectValue, values.OrdinalLayout, values.QuantifiedObjectValue, plans.RecordQueryPlan, expressions.RelationalExpression, error) {
	innerExprForMemo := innerExpr

	// The inner Explode evaluates its collection once per outer row. Normalize
	// that correlated program to the exact physical row the FlatMap will bind,
	// then memoize the rebuilt plan itself so the memo edge and executable child
	// cannot diverge.
	outerLayout, err := outerPlan.ProvidedOutputLayout()
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	// The PHYSICAL type, not the public one. FlowedType deliberately withholds
	// leg boundaries so layout cannot reach the semantic surface; this re-mint
	// is the physical side of the same value and needs them, because
	// NewQuantifiedObjectValue snapshots its source layout from the type it is
	// handed. Handed the public type, the merged row forgets where each leg
	// starts — which downstream does not read as "no legs" but as ONE run over
	// the whole concat keyed by the box's rightmost leaf, so a qualified read
	// lands in the first leg. Measured on `FOA FULL OUTER FOB`: `FOB.K` read
	// FOA's K.
	physicalOuter, err := values.NewPhysicalCarrierQOV(outerCorr, outerLayout)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	normalizedInner, innerChanged, err := normalizeCorrelatedExplodeCollectionPlan(
		innerPlan, outerCorr, physicalOuter,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	if innerChanged {
		innerPlan = normalizedInner
		innerExprForMemo = &scanPlanExpression{plan: innerPlan}
	}
	normalizedInner, innerChanged, err = normalizeCorrelatedScanComparisonPlanForOuterLayout(
		innerPlan, outerCorr, physicalOuter, outerLayout,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	if innerChanged {
		innerPlan = normalizedInner
		innerExprForMemo = &scanPlanExpression{plan: innerPlan}
	}
	innerLayout, err := innerPlan.ProvidedOutputLayout()
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	physicalInner, err := values.NewPhysicalCarrierQOV(innerCorr, innerLayout)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	return outerLayout, physicalOuter, innerLayout, physicalInner, innerPlan, innerExprForMemo, nil
}

func translateCorrelatedFlatMapPredicates(
	outerLayout, innerLayout values.OrdinalLayout,
	outerCorr, innerCorr values.CorrelationIdentifier,
	physicalOuter, physicalInner values.QuantifiedObjectValue,
	innerNullOnEmpty bool,
	joinType plans.JoinType,
	innerStrictSingle bool,
	joinPreds, outerPreds []predicates.QueryPredicate,
) ([]predicates.QueryPredicate, []predicates.QueryPredicate, error) {
	// Predicates arrive from the logical join seed, whose source QOV retains a
	// nominal leg type (B RECORD<...>). The selected physical plans emit the
	// executor carriers for those rows (normally unnamed RECORD<...>). The memo
	// quantifiers above still range over the logical expressions, so asking them
	// for a flowed type would merely reproduce the nominal declaration. Build
	// exact runtime declarations from the selected plans instead, and translate
	// BOTH legs: a residual such as E.SALARY > M.SALARY evaluates inside M's
	// filter and reads the local physical edge as well as the bound outer row.
	// Retyping only M leaves E nominal and fails one lookup later in the same
	// predicate. A later extraction rebase may change the local edge alias, but
	// it then preserves these already-physical exact types.
	//
	// The two legs' own retained-source windows come along, because a leg alias
	// can name BOTH the leg's row and a source that row retains (a chained
	// unnest binds the merged row under the same correlation as the element it
	// keeps). Only the ROW is retargeted; see translatePredicateLogicalSource.
	outerWindows := retainedWindowTypesAt(outerLayout, outerCorr)
	innerWindows := retainedWindowTypesAt(innerLayout, innerCorr)
	// A null-on-empty inner's select-level predicates filter ABOVE its
	// DefaultOnEmpty (below), so they read the null-extended row, whose type is
	// nullable.
	innerPredsTarget := physicalInner
	if innerNullOnEmpty && joinType != plans.JoinLeftOuter && !innerStrictSingle {
		var err error
		innerPredsTarget, err = values.NewQuantifiedObjectValue(innerCorr, values.WithNullability(values.PhysicalCarrierType(innerLayout), true))
		if err != nil {
			return nil, nil, err
		}
	}
	var err error
	joinPreds, err = translatePredicateLogicalSource(joinPreds, innerCorr, innerPredsTarget, innerWindows)
	if err != nil {
		return nil, nil, err
	}
	joinPreds, err = translatePredicateLogicalSource(joinPreds, outerCorr, physicalOuter, outerWindows)
	if err != nil {
		return nil, nil, err
	}
	outerPreds, err = translatePredicateLogicalSource(outerPreds, outerCorr, physicalOuter, outerWindows)
	if err != nil {
		return nil, nil, err
	}
	return joinPreds, outerPreds, nil
}

func wrapCorrelatedInnerFilter(
	call *ExpressionRuleCall,
	innerQ expressions.Quantifier,
	innerWrapped plans.RecordQueryPlan,
	preds []predicates.QueryPredicate,
	innerCorr values.CorrelationIdentifier,
) (plans.RecordQueryPlan, expressions.Quantifier, error) {
	fpInnerQ := expressions.NamedPhysicalQuantifier(innerQ.GetAlias(),
		call.MemoizeFinalExpression(innerWrapped))
	filterPlan, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(
		fpInnerQ, preds, innerCorr,
	)
	if err != nil {
		return nil, expressions.Quantifier{}, err
	}
	return filterPlan, expressions.NamedPhysicalQuantifier(innerCorr,
		call.MemoizeFinalExpression(filterPlan)), nil
}

func wrapCorrelatedFlatMapOuterFilter(
	call *ExpressionRuleCall,
	outerQ expressions.Quantifier,
	outerPlan plans.RecordQueryPlan,
	outerCorr values.CorrelationIdentifier,
	outerPreds []predicates.QueryPredicate,
) (expressions.Quantifier, error) {
	if len(outerPreds) == 0 {
		return outerQ, nil
	}
	ofInnerQ := expressions.NamedPhysicalQuantifier(outerQ.GetAlias(),
		call.MemoizeFinalExpression(outerPlan))
	outerFilter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(
		ofInnerQ, outerPreds, outerCorr,
	)
	if err != nil {
		return expressions.Quantifier{}, err
	}
	return expressions.NamedPhysicalQuantifier(outerCorr,
		call.MemoizeFinalExpression(outerFilter)), nil
}

// buildCorrelatedFlatMapInner wraps the correlated FlatMap inner leg in any
// required filter, strict FirstOrDefault, or DefaultOnEmpty null-extension.
func buildCorrelatedFlatMapInner(
	call *ExpressionRuleCall,
	innerQ expressions.Quantifier,
	innerPlan plans.RecordQueryPlan,
	innerCorr values.CorrelationIdentifier,
	joinPreds []predicates.QueryPredicate,
	joinType plans.JoinType,
	innerNullOnEmpty bool,
	innerStrictSingle bool,
) (expressions.Quantifier, bool, error) {
	onPredsBelowWrap := joinType == plans.JoinLeftOuter
	nullOnEmpty := innerNullOnEmpty || joinType == plans.JoinLeftOuter
	innerLayoutNullSupplying := false
	innerWrapped := innerPlan
	if innerStrictSingle {
		if len(joinPreds) > 0 {
			var err error
			innerWrapped, innerQ, err = wrapCorrelatedInnerFilter(call, innerQ, innerWrapped, joinPreds, innerCorr)
			if err != nil {
				return expressions.Quantifier{}, false, err
			}
		}
		// Correlated scalar subquery, no user LIMIT: enforce SQL at-most-one-row.
		// A strict FirstOrDefault collapses the inner to one row per outer (NULL
		// default on empty) AND raises 21000 on a second row. It is a non-pushable
		// barrier (unlike a LIMIT the planner could push into the scan) and, because
		// the FlatMap re-executes the inner per outer row, the check runs fresh per
		// outer row. The FirstOrDefault already supplies the empty→NULL row, so this
		// fully handles the strict scalar case without any leftOuter mechanism.
		// FirstOrDefault collapses onto a DISENTANGLED FINAL edge holding the
		// concrete correlated inner (constraint-preserving disentangle,
		// RFC-184 W2). The frozen edge keeps innerCorr — so GetResultValue and
		// derivations are unchanged — but ranges over a PRIVATE single-member
		// reference over innerWrapped, NOT the shared exploratory group. That is
		// the whole point on the correlated (DML DELETE/UPDATE-WHERE-EXISTS) path:
		// planFromQuantifier resolves the SARG/correlated member, never the bare
		// group winner the prior generic collapse floated to (which dropped the
		// filter and deleted all rows). Extraction recurses through the frozen
		// snapshot chain and reconstructs the correlated inner faithfully.
		//
		// The live-edge chain below the fod (base edge + belowFOD filter edge) is
		// still built, so every memo side effect is unchanged from the wrapper
		// path; the fod merely ignores its final edge for RESOLUTION (freezing
		// innerWrapped instead) while still consuming its alias, which equals
		// innerCorr.
		fodInnerQ := expressions.NamedPhysicalQuantifier(innerQ.GetAlias(),
			call.MemoizeFinalExpression(innerWrapped))
		flowedType, err := fodInnerQ.GetFlowedObjectType()
		if err != nil {
			return expressions.Quantifier{}, false, err
		}
		fodPlan, err := plans.NewRecordQueryFirstOrDefaultPlanStrictFromQuantifier(
			fodInnerQ, values.NewNullValue(flowedType),
		)
		if err != nil {
			return expressions.Quantifier{}, false, err
		}
		innerQ = expressions.NamedPhysicalQuantifier(innerCorr,
			call.MemoizeFinalExpression(fodPlan))
		return innerQ, innerLayoutNullSupplying, nil
	}
	if nullOnEmpty {
		if onPredsBelowWrap && len(joinPreds) > 0 {
			// The LEFT-OUTER-typed select's ON conjuncts, below the wrap.
			var err error
			_, innerQ, err = wrapCorrelatedInnerFilter(call, innerQ, innerWrapped, joinPreds, innerCorr)
			if err != nil {
				return expressions.Quantifier{}, false, err
			}
			joinPreds = nil
		}
		// The DefaultOnEmpty is its own cascades expression carrying the live innerQ
		// edge (RFC-184 W2) — no physicalDefaultOnEmptyWrapper.
		flowedType, err := innerQ.GetFlowedObjectType()
		if err != nil {
			return expressions.Quantifier{}, false, err
		}
		doePlan, err := plans.NewRecordQueryDefaultOnEmptyPlanFromQuantifier(
			innerQ, values.NewNullValue(flowedType),
		)
		if err != nil {
			return expressions.Quantifier{}, false, err
		}
		innerWrapped = doePlan
		innerQ = expressions.NamedPhysicalQuantifier(innerCorr,
			call.MemoizeFinalExpression(doePlan))
		// This is the exact physical fact ordinal_join.configureNullSupplying
		// previously rediscovered by walking the inner wrapper spine. Thread it
		// into the plan while lowering owns it. Strict FirstOrDefault above is
		// deliberately not marked: execution does not classify that wrapper as
		// a DefaultOnEmpty null-supplying edge.
		innerLayoutNullSupplying = true
		if len(joinPreds) > 0 {
			var err error
			_, innerQ, err = wrapCorrelatedInnerFilter(call, innerQ, innerWrapped, joinPreds, innerCorr)
			if err != nil {
				return expressions.Quantifier{}, false, err
			}
		}
		return innerQ, innerLayoutNullSupplying, nil
	}
	if len(joinPreds) > 0 {
		var err error
		_, innerQ, err = wrapCorrelatedInnerFilter(call, innerQ, innerWrapped, joinPreds, innerCorr)
		if err != nil {
			return expressions.Quantifier{}, false, err
		}
	}
	return innerQ, innerLayoutNullSupplying, nil
}

// buildExistsCompensationChain adds the physical operators that turn an
// existential inner into the one-row input consumed by a pure-map FlatMap:
//
//	inner [| below-FOD predicates] | FirstOrDefault(NULL)
//	  [| QOV(inner) IS [NOT] NULL]
//
// The caller supplies the base quantifier because the three entry paths range
// over different memo groups. Every added operator is memoized and the returned
// quantifier advances in lockstep, so the memo costs and extracts the same plan
// that executes.
//
// preserveAlias is load-bearing. A completed correlated-EXISTS FlatMap must
// preserve its real inner correlation at each step so Reference.GetCorrelatedTo
// can subtract the bound alias. The direct existential-select path instead
// needs a fresh physical alias after every wrapper: reusing one alias lets
// alias-aware memo interning collapse the below-FOD and existential residual
// filters and silently drop a predicate. innerCorrelation remains the
// executable row-binding alias in both modes; only the Cascades bookkeeping
// alias changes.
func buildExistsCompensationChain(
	call *ExpressionRuleCall,
	baseQ expressions.Quantifier,
	inner plans.RecordQueryPlan,
	innerCorrelation values.CorrelationIdentifier,
	belowFODPredicates []predicates.QueryPredicate,
	hasExistsFilter bool,
	negated bool,
	preserveAlias bool,
) (expressions.Quantifier, error) {
	advance := func(plan plans.RecordQueryPlan) expressions.Quantifier {
		ref := call.MemoizeFinalExpression(plan)
		if preserveAlias {
			return expressions.NamedPhysicalQuantifier(innerCorrelation, ref)
		}
		return expressions.NewPhysicalQuantifier(ref)
	}

	innerQ := baseQ
	belowFOD := inner
	if len(belowFODPredicates) > 0 {
		filterInnerQ := expressions.NamedPhysicalQuantifier(
			innerQ.GetAlias(), call.MemoizeFinalExpression(inner),
		)
		filter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(
			filterInnerQ, belowFODPredicates, innerCorrelation,
		)
		if err != nil {
			return expressions.Quantifier{}, err
		}
		belowFOD = filter
		innerQ = advance(filter)
	}

	// Freeze the concrete correlated inner in a private final reference. The
	// child quantifier keeps the current bookkeeping alias, while advance()
	// applies the caller's fresh-vs-preserved policy above the wrapper.
	fodInnerQ := expressions.NamedPhysicalQuantifier(
		innerQ.GetAlias(), call.MemoizeFinalExpression(belowFOD),
	)
	flowedType, err := fodInnerQ.GetFlowedObjectType()
	if err != nil {
		return expressions.Quantifier{}, err
	}
	fod, err := plans.NewRecordQueryFirstOrDefaultPlanFromQuantifier(
		fodInnerQ, values.NewNullValue(flowedType),
	)
	if err != nil {
		return expressions.Quantifier{}, err
	}
	innerQ = advance(fod)

	if hasExistsFilter {
		comparisonType := predicates.ComparisonIsNotNull
		if negated {
			comparisonType = predicates.ComparisonIsNull
		}
		filterInnerQ := expressions.NamedPhysicalQuantifier(
			innerQ.GetAlias(), call.MemoizeFinalExpression(fod),
		)
		// The existential residual tests the complete FirstOrDefault row, not a
		// retained source window inside that row. Reusing innerCorrelation here
		// is ambiguous when a multi-table inner already publishes a buried source
		// under the same alias (for example W/AWARDS): the layout binder correctly
		// selects that narrow window and rejects the whole-row type. Root the
		// residual in the declared FOD edge instead. PredicatesFilter admission
		// then reanchors it to the exact FOD current carrier/presence channel, so
		// typed whole-row NULL remains distinguishable from a matched all-NULL
		// record without weakening source-window identity.
		innerObject, err := filterInnerQ.RequireFlowedObjectValue()
		if err != nil {
			return expressions.Quantifier{}, err
		}
		residual := predicates.NewComparisonPredicate(
			innerObject,
			predicates.Comparison{Type: comparisonType},
		)
		filter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(
			filterInnerQ, []predicates.QueryPredicate{residual}, innerCorrelation,
		)
		if err != nil {
			return expressions.Quantifier{}, err
		}
		innerQ = advance(filter)
	}

	return innerQ, nil
}
