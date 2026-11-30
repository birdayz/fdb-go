// Portions derived from FoundationDB Record Layer (
// ImplementSimpleSelectRule.java, QuantifiedObjectValue.java),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ImplementSimpleSelectRule implements a SelectExpression with a single
// quantifier (no joins) as a combination of physical plans:
//   - RecordQueryPredicatesFilterPlan for WHERE predicates
//   - RecordQueryMapPlan for non-trivial result values (projections)
//
// Ports Java's ImplementSimpleSelectRule. Only fires on single-quantifier
// SELECTs; multi-quantifier SELECTs (joins) are handled by other rules.
type ImplementSimpleSelectRule struct {
	matcher matching.BindingMatcher
}

func NewImplementSimpleSelectRule() *ImplementSimpleSelectRule {
	return &ImplementSimpleSelectRule{
		matcher: NewExpressionMatcher[*expressions.SelectExpression]("implement_simple_select"),
	}
}

func (r *ImplementSimpleSelectRule) Matcher() matching.BindingMatcher { return r.matcher }

func (r *ImplementSimpleSelectRule) OnMatch(call *ImplementationRuleCall) {
	selectExpr := call.Bindings.Get(r.matcher).(*expressions.SelectExpression)

	quantifiers := selectExpr.GetQuantifiers()
	if len(quantifiers) != 1 {
		return
	}
	// A strict edge is meaningful only as the inner of the binary correlated
	// scalar FlatMap. Implementing it as a standalone passthrough/filter would
	// erase the at-most-one-row check.
	if hasStrictSingleQuantifier(quantifiers) {
		return
	}

	innerQuantifier := quantifiers[0]
	innerRef := innerQuantifier.GetRangesOver()
	if innerRef == nil {
		return
	}

	partitions := ToPlanPartitions(innerRef)
	if len(partitions) == 0 {
		return
	}

	resultValue := selectExpr.GetResultValue()
	// The outer MAP is skipped ONLY when the result value is an EXACT passthrough
	// of the inner quantifier — a QOV over its alias whose result TYPE equals the
	// flowed object type. A passthrough that merely WIDENS the nullability keeps
	// the MAP so the type widening is expressed at runtime (Java's
	// ImplementSimpleSelectRule isSimpleResultValue, RFC-144 BC2). Keying the skip
	// on passthrough alone (the prior behaviour) would drop the widening MAP.
	isSimpleResult := isSimplePassthroughOf(resultValue, innerQuantifier)

	// Java's matcher requires anyCompensatablePredicate: index-only
	// predicates must be consumed by an access path, never a residual.
	if !allPredicatesCompensatable(selectExpr.GetPredicates()) {
		return
	}
	var queryPredicates []predicates.QueryPredicate
	for _, p := range selectExpr.GetPredicates() {
		if !predicates.IsTautology(p) {
			queryPredicates = append(queryPredicates, p)
		}
	}

	// A text access replaces the scan; it cannot also take the FirstOrDefault
	// or DefaultOnEmpty wrap an existential or null-on-empty input needs.
	plainInput := innerQuantifier.Kind() == expressions.QuantifierForEach && !innerQuantifier.IsNullOnEmpty()
	for _, partition := range partitions {
		if plainInput && !yieldSimpleSelectTextAccessAlternatives(
			call, innerQuantifier, partition.GetPlans(), queryPredicates, resultValue, isSimpleResult,
		) {
			return
		}
		innerExprs := partition.GetExpressions()
		if len(innerExprs) == 0 {
			continue
		}

		needsQuantifierWrap := innerQuantifier.Kind() == expressions.QuantifierExistential ||
			(innerQuantifier.Kind() == expressions.QuantifierForEach && innerQuantifier.IsNullOnEmpty())

		if len(queryPredicates) == 0 && isSimpleResult && !needsQuantifierWrap {
			for _, expr := range innerExprs {
				call.YieldFinalExpression(expr)
			}
			continue
		}

		innerPlans := partition.GetPlans()
		if len(innerPlans) == 0 {
			continue
		}

		currentRef := call.MemoizeFinalExpressionsFromOther(innerRef, innerExprs)
		currentQuant := expressions.NamedPhysicalQuantifier(innerQuantifier.GetAlias(), currentRef)

		var yielded, ok bool
		currentQuant, yielded, ok = wrapSimpleSelectQuantifier(
			call, currentQuant, innerQuantifier, queryPredicates, isSimpleResult,
		)
		if !ok {
			return
		}
		if yielded {
			continue
		}

		if !yieldSimpleSelectFilterAndMap(
			call, currentQuant, innerQuantifier, queryPredicates, resultValue, isSimpleResult,
		) {
			return
		}
	}
}

func yieldSimpleSelectTextAccessAlternatives(
	call *ImplementationRuleCall,
	innerQuantifier expressions.Quantifier,
	innerPlans []plans.RecordQueryPlan,
	queryPredicates []predicates.QueryPredicate,
	resultValue values.Value,
	isSimpleResult bool,
) bool {
	for _, innerPlan := range innerPlans {
		alternatives, residuals := textAccessAlternatives(call.Context, innerPlan, queryPredicates, innerQuantifier.GetAlias())
		for i, access := range alternatives {
			q := expressions.NamedPhysicalQuantifier(innerQuantifier.GetAlias(), call.MemoizeFinalExpression(access))
			if len(residuals[i]) > 0 {
				filtered, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(q, residuals[i], innerQuantifier.GetAlias())
				if err != nil {
					call.Fail(err)
					return false
				}
				access = filtered
				q = expressions.NamedPhysicalQuantifier(innerQuantifier.GetAlias(), call.MemoizeFinalExpression(access))
			}
			if !isSimpleResult {
				mapped, err := plans.NewRecordQueryMapPlanFromQuantifier(q, resultValue)
				if err != nil {
					call.Fail(err)
					return false
				}
				access = mapped
			}
			call.YieldFinalExpression(access)
		}
	}
	return true
}

func wrapSimpleSelectQuantifier(
	call *ImplementationRuleCall,
	currentQuant expressions.Quantifier,
	innerQuantifier expressions.Quantifier,
	queryPredicates []predicates.QueryPredicate,
	isSimpleResult bool,
) (expressions.Quantifier, bool, bool) {
	if innerQuantifier.Kind() == expressions.QuantifierExistential {
		flowedType, err := currentQuant.GetFlowedObjectType()
		if err != nil {
			call.Fail(err)
			return expressions.Quantifier{}, false, false
		}
		fodPlan, err := plans.NewRecordQueryFirstOrDefaultPlanFromQuantifier(currentQuant, values.NewNullValue(flowedType))
		if err != nil {
			call.Fail(err)
			return expressions.Quantifier{}, false, false
		}
		if len(queryPredicates) == 0 && isSimpleResult {
			call.YieldFinalExpression(fodPlan)
			return expressions.Quantifier{}, true, true
		}
		fodRef := call.MemoizeFinalExpression(fodPlan)
		return expressions.NamedPhysicalQuantifier(innerQuantifier.GetAlias(), fodRef), false, true
	} else if innerQuantifier.Kind() == expressions.QuantifierForEach && innerQuantifier.IsNullOnEmpty() {
		// The DefaultOnEmpty is its own cascades expression carrying the live
		// currentQuant edge (RFC-184 W2) — no physicalDefaultOnEmptyWrapper.
		flowedType, err := currentQuant.GetFlowedObjectType()
		if err != nil {
			call.Fail(err)
			return expressions.Quantifier{}, false, false
		}
		doePlan, err := plans.NewRecordQueryDefaultOnEmptyPlanFromQuantifier(currentQuant, values.NewNullValue(flowedType))
		if err != nil {
			call.Fail(err)
			return expressions.Quantifier{}, false, false
		}
		if len(queryPredicates) == 0 && isSimpleResult {
			call.YieldFinalExpression(doePlan)
			return expressions.Quantifier{}, true, true
		}
		doeRef := call.MemoizeFinalExpression(doePlan)
		return expressions.NamedPhysicalQuantifier(innerQuantifier.GetAlias(), doeRef), false, true
	}
	return currentQuant, false, true
}

func yieldSimpleSelectFilterAndMap(
	call *ImplementationRuleCall,
	currentQuant expressions.Quantifier,
	innerQuantifier expressions.Quantifier,
	queryPredicates []predicates.QueryPredicate,
	resultValue values.Value,
	isSimpleResult bool,
) bool {
	if len(queryPredicates) > 0 {
		// The filter carries the LIVE currentQuant edge over the shared inner
		// group (RFC-184 W2) — exactly the edge the wrapper's innerQuant
		// presented. A plain filter's inner has no correlated SARG snapshot to
		// preserve (unlike FoD/NLJ), so ranging over the live group keeps
		// push_filter_through_fetch's re-explored pushed member reachable from a
		// parent that captures this leg; a frozen snapshot strands the pre-push
		// filter once the merged group canonicalizes to the pushed one.
		// Residualise before filtering, exactly where Java does
		// (ImplementSimpleSelectRule.java:167-169 maps
		// QueryPredicate::toResidualPredicate over the non-tautology
		// predicates when it builds the RecordQueryPredicatesFilterPlan).
		// The existential arm above has just replaced the subplan with a
		// FirstOrDefault, so an EXISTS predicate still in its structural
		// form names an alias no row downstream carries.
		residualPredicates, residualErr := predicates.ToResidualPredicates(queryPredicates)
		if residualErr != nil {
			call.Fail(residualErr)
			return false
		}
		filterPlan, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(currentQuant, residualPredicates, innerQuantifier.GetAlias())
		if err != nil {
			call.Fail(err)
			return false
		}
		filterRef := call.MemoizeFinalExpression(filterPlan)
		currentQuant = expressions.NewPhysicalQuantifier(filterRef)
		if isSimpleResult {
			call.YieldFinalExpression(filterPlan)
			return true
		}
	}

	if !isSimpleResult {
		mapResultValue := resultValue
		if len(queryPredicates) > 0 {
			aliases, err := values.NewAliasMap([]values.AliasPair{{
				Source: innerQuantifier.GetAlias(),
				Target: currentQuant.GetAlias(),
			}})
			if err != nil {
				call.Fail(err)
				return false
			}
			mapResultValue, err = values.RebaseValueChecked(resultValue, aliases)
			if err != nil {
				call.Fail(err)
				return false
			}
		}
		// The projection (Map) is its own cascades expression carrying the
		// live currentQuant edge (RFC-184 W2).
		mapPlan, err := plans.NewRecordQueryMapPlanFromQuantifier(currentQuant, mapResultValue)
		if err != nil {
			call.Fail(err)
			return false
		}
		call.YieldFinalExpression(mapPlan)
	}
	return true
}

// isSimplePassthroughOf reports whether v is an EXACT passthrough of quantifier
// q: a QuantifiedObjectValue over q's alias whose result TYPE equals q's flowed
// object type. A passthrough whose type only WIDENS the nullability is NOT
// simple — the MAP must be kept to express the widening (Java's
// QuantifiedObjectValue.isSimpleQuantifiedObjectValueOver + the
// resultType.equals(flowedType) gate; RFC-144 BC2).
//
// Both operands are the exact Java authorities: the quantifier's flowed object
// type and the QOV's stored flowed type. QOV construction rejects unresolved
// types and preserves nullability, so there is no UNKNOWN/nullable fallback at
// this gate: an absent or conflicting quantifier type keeps the Map.
func isSimplePassthroughOf(v values.Value, q expressions.Quantifier) bool {
	qov, ok := values.AsQuantifiedObjectValue(v)
	if !ok {
		return false
	}
	if qov.Correlation() != q.GetAlias() {
		return false
	}
	flowedType, err := q.GetFlowedObjectType()
	if err != nil {
		// The reference's members disagree on the row they flow, so there is no
		// single flowed type to be an exact passthrough OF. Declining the skip
		// keeps the Map, which is the conservative side: a redundant projection,
		// never a dropped one.
		return false
	}
	return values.FlowedTypeEquals(qov, flowedType)
}

var _ ImplementationRule = (*ImplementSimpleSelectRule)(nil)
