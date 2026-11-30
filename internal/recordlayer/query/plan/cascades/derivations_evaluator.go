// Portions derived from FoundationDB Record Layer (DerivationsProperty.java,
// QueriedValue.java, QueryPredicate.java, CorrelationIdentifier.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// derivations_evaluator.go — evaluates DerivationsProperty for
// physical plan wrapper expressions. Mirrors Java's
// DerivationsProperty.DerivationsVisitor.
//
// The evaluator walks the expression tree bottom-up, computing
// properties.Derivations for each node. For each wrapper type it
// computes what the result values and local values are by
// inlining child result values into the current node's value
// expressions (decorrelation).
package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ComputeDerivations evaluates the derivations property for a
// physical plan wrapper expression. Dispatches on the concrete
// wrapper type, matching Java's DerivationsVisitor per-plan methods.
//
// Exported for use by plan_properties.go and tests.
func ComputeDerivations(expr expressions.RelationalExpression) *properties.Derivations {
	if expr == nil {
		return properties.EmptyDerivations()
	}

	// Try the interface first — allows external wrappers to
	// provide custom derivation logic.
	if de, ok := expr.(properties.DerivationsEvaluable); ok {
		return de.EvaluateDerivations()
	}

	// Dispatch on wrapper type — the wrappers are unexported but
	// visible within the cascades package.
	if derivs, handled := computeLeafAndUnaryDerivations(expr); handled {
		return derivs
	}
	if derivs, handled := computeSetAndJoinDerivations(expr); handled {
		return derivs
	}
	switch w := expr.(type) {

	// --- Explode ---

	// An explode is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryExplodePlan:
		return derivationsForExplode(w)

	// --- TableFunction ---

	// A table function is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryTableFunctionPlan:
		return derivationsForTableFunction(w)

	// --- TempTableScan ---

	// A temp-table scan is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryTempTableScanPlan:
		return derivationsForTempTableScan(w)

	// --- Values ---

	// A values plan is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryValuesPlan:
		return derivationsForValues(w)

	// --- DML: Insert / Update (their own physical expressions now, RFC-184 W2) ---

	case *plans.RecordQueryInsertPlan:
		return derivationsFromSingleChildExpr(w)

	case *plans.RecordQueryUpdatePlan:
		return derivationsFromSingleChildExpr(w)

	// --- NestedLoopJoin ---

	// The NestedLoopJoin is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryNestedLoopJoinPlan:
		return derivationsForNestedLoopJoin(w)

	// --- Recursive plans: empty derivations ---

	case *plans.RecordQueryRecursiveDfsJoinPlan:
		return properties.EmptyDerivations()

	case *plans.RecordQueryRecursiveLevelUnionPlan:
		return properties.EmptyDerivations()

	default:
		// Unknown expression type: generic fallback via quantifiers.
		return properties.EvaluateDerivations(expr)
	}
}

func computeLeafAndUnaryDerivations(expr expressions.RelationalExpression) (*properties.Derivations, bool) {
	switch w := expr.(type) {

	// --- Leaf scans ---

	// A bare primary scan is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryScanPlan:
		return derivationsForScan(w), true

	// An index scan is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryIndexPlan:
		return derivationsForIndexScan(w), true

	// A covering index scan derives exactly what the index scan it holds
	// derives. The inner is a FIELD, not a child quantifier (RFC-220 criterion
	// C1), so neither this switch's single-child passthrough nor child
	// traversal reaches it — without this arm the covering scan falls to
	// EmptyDerivations and every column it produces disappears. That is not a
	// degraded plan but a wrong answer: `SELECT *` over an intersection whose
	// legs are covering scans derives its output columns from the legs, and
	// empty legs yield a zero-column result.
	case *plans.RecordQueryCoveringIndexPlan:
		return derivationsForIndexScan(w.GetIndexPlan()), true
	case *plans.RecordQueryCoveringIndexValuePlan:
		return derivationsForIndexScan(w.GetIndexPlan()), true

	case *scanPlanExpression:
		if sp, ok := w.plan.(*plans.RecordQueryScanPlan); ok {
			return derivationsForScan(sp), true
		}
		if ip, ok := w.plan.(*plans.RecordQueryIndexPlan); ok {
			return derivationsForIndexScan(ip), true
		}
		return properties.EmptyDerivations(), true

	// --- Single-child passthrough ---

	// The Distinct is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryDistinctPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		return derivationsFromSingleChildExpr(w), true

	// A DELETE is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryDeletePlan:
		return derivationsFromSingleChildExpr(w), true

	// A fetch is its own physical expression now (RFC-184 W2) — same
	// single-child passthrough derivations the physicalFetchFromPartialRecordWrapper carried.
	case *plans.RecordQueryFetchFromPartialRecordPlan:
		return derivationsFromSingleChildExpr(w), true

	// A temp-table insert is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryTempTableInsertPlan:
		return derivationsFromSingleChildExpr(w), true

	// A LIMIT is its own physical expression now (RFC-184 W2) — same
	// single-child passthrough derivations the physicalLimitWrapper carried.
	case *plans.RecordQueryLimitPlan:
		return derivationsFromSingleChildExpr(w), true

	// The InMemorySort is its own cascades expression now (RFC-184 W2) — same
	// single-child passthrough derivations the physicalInMemorySortWrapper carried.
	case *plans.RecordQueryInMemorySortPlan:
		return derivationsFromSingleChildExpr(w), true

	// --- PredicatesFilter: child results + predicate values ---

	// The PredicatesFilter is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryPredicatesFilterPlan:
		return derivationsForPredicatesFilter(w), true

	// --- Map: translate result value through child results ---

	// A map/projection is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryMapPlan:
		return derivationsForMap(w), true

	// --- TypeFilter: restrict QueriedValue record types ---

	// A type filter is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryTypeFilterPlan:
		return derivationsForTypeFilter(w), true

	default:
		return nil, false
	}
}

func computeSetAndJoinDerivations(expr expressions.RelationalExpression) (*properties.Derivations, bool) {
	switch w := expr.(type) {

	// --- Set operations (union, intersection) ---

	// The union is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryUnionPlan:
		// RecordQueryUnionPlan is a simple UNION ALL — no comparison keys.
		return derivationsForSetPlan(w, nil), true

	case *plans.RecordQueryMergeSortUnionPlan:
		return derivationsForSetPlan(w, w.GetComparisonKeys()), true

	// The unordered union is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryUnorderedUnionPlan:
		return derivationsForSetPlan(w, nil), true

	case *plans.RecordQueryIntersectionPlan:
		return derivationsForSetPlan(w, w.GetComparisonKeyValues()), true

	case *plans.RecordQueryMultiIntersectionOnValuesPlan:
		return derivationsForMultiIntersection(w), true

	// --- InJoin: decorrelate inner against in-source ---

	// The InJoin is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryInJoinPlan:
		return derivationsForInJoin(w), true

	// --- InUnion: decorrelate inner against multiple bindings ---

	// The InUnion is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryInUnionPlan:
		return derivationsForInUnion(w), true

	// --- FirstOrDefault / DefaultOnEmpty ---

	// The FirstOrDefault is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryFirstOrDefaultPlan:
		return derivationsForFirstOrDefault(w), true

	// DefaultOnEmpty is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryDefaultOnEmptyPlan:
		return derivationsForDefaultOnEmpty(w), true

	// --- StreamingAggregation ---

	// The StreamingAggregation is its own cascades expression now (RFC-184 W2).
	case *plans.RecordQueryStreamingAggregationPlan:
		return derivationsForStreamingAgg(w), true

	default:
		return nil, false
	}
}

// --- Leaf scan derivations ---

func derivationsForScan(plan *plans.RecordQueryScanPlan) *properties.Derivations {
	if plan == nil {
		return properties.EmptyDerivations()
	}
	resultValue := values.NewQueriedValue(plan.GetRecordTypes(), plan.GetFlowedType())
	return &properties.Derivations{
		ResultValues: []values.Value{resultValue},
	}
}

func derivationsForIndexScan(plan *plans.RecordQueryIndexPlan) *properties.Derivations {
	if plan == nil {
		return properties.EmptyDerivations()
	}
	// Mirrors Java's visitIndexPlan: QueriedValue with the index's
	// record types as result, scan comparison values as locals.
	resultValue := values.NewQueriedValue(plan.GetRecordTypes(), plan.GetFlowedType())
	var localVals []values.Value
	for _, cr := range plan.GetScanComparisons() {
		if cr == nil {
			continue
		}
		// Extract comparison operand values from the range.
		if cr.IsEquality() {
			eq := cr.GetEqualityComparison()
			if eq != nil && eq.Operand != nil {
				localVals = append(localVals, eq.Operand)
			}
		} else if cr.IsInequality() {
			for _, ineq := range cr.GetInequalityComparisons() {
				if ineq != nil && ineq.Operand != nil {
					localVals = append(localVals, ineq.Operand)
				}
			}
		}
	}
	return &properties.Derivations{
		ResultValues: []values.Value{resultValue},
		LocalValues:  localVals,
	}
}

// --- Single-child passthrough ---

func derivationsFromSingleChildExpr(expr expressions.RelationalExpression) *properties.Derivations {
	return properties.DerivationsFromSingleChild(expr)
}

// --- PredicatesFilter ---

func derivationsForPredicatesFilter(w *plans.RecordQueryPredicatesFilterPlan) *properties.Derivations {
	childDerivs := properties.DerivationsFromQuantifier(w.GetInnerQuantifier())
	childResults := childDerivs.ResultValues

	var localVals []values.Value
	localVals = append(localVals, childDerivs.LocalValues...)

	alias := w.GetInnerQuantifier().GetAlias()
	for _, pred := range w.GetPredicates() {
		predValues := collectValuesFromPredicate(pred)
		for _, childResult := range childResults {
			for _, pv := range predValues {
				translated := properties.TranslateCorrelation(pv, alias, childResult)
				localVals = append(localVals, translated)
			}
		}
	}

	return &properties.Derivations{
		ResultValues: childResults,
		LocalValues:  localVals,
	}
}

// collectValuesFromPredicate extracts Value trees from a predicate.
// Mirrors Java's valuesInPredicate + combineValuesInChildren fold.
func collectValuesFromPredicate(pred predicates.QueryPredicate) []values.Value {
	var result []values.Value
	collectValuesFromPredicateRecursive(pred, &result)
	return result
}

func collectValuesFromPredicateRecursive(pred predicates.QueryPredicate, out *[]values.Value) {
	// Extract values from this predicate node.
	switch p := pred.(type) {
	case *predicates.ValuePredicate:
		if p.Value != nil {
			*out = append(*out, p.Value)
		}
	case *predicates.ComparisonPredicate:
		if p.Operand != nil {
			*out = append(*out, p.Operand)
		}
		if p.Comparison.Operand != nil {
			*out = append(*out, p.Comparison.Operand)
		}
	}
	// Recurse into children.
	for _, child := range pred.Children() {
		collectValuesFromPredicateRecursive(child, out)
	}
}

// --- Map ---

func derivationsForMap(w *plans.RecordQueryMapPlan) *properties.Derivations {
	innerQuant := w.GetInnerQuantifier()
	childDerivs := properties.DerivationsFromQuantifier(innerQuant)
	childResults := childDerivs.ResultValues
	resultValue := w.GetResultValue()

	var resultVals []values.Value
	var localVals []values.Value
	localVals = append(localVals, childDerivs.LocalValues...)

	alias := innerQuant.GetAlias()
	for _, childResult := range childResults {
		translated := properties.TranslateCorrelation(resultValue, alias, childResult)
		resultVals = append(resultVals, translated)
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}

// --- TypeFilter ---

func derivationsForTypeFilter(w *plans.RecordQueryTypeFilterPlan) *properties.Derivations {
	childDerivs := properties.DerivationsFromSingleChild(w)
	childResults := childDerivs.ResultValues

	filteredTypes := make(map[string]struct{})
	for _, rt := range w.GetRecordTypes() {
		filteredTypes[rt] = struct{}{}
	}

	var resultVals []values.Value
	for _, childResult := range childResults {
		replaced := values.ReplaceLeavesMaybe(childResult, func(leaf values.Value) values.Value {
			qv, ok := leaf.(*values.QueriedValue)
			if !ok {
				return leaf
			}
			if len(qv.RecordTypes) == 0 {
				return leaf
			}
			var intersected []string
			for _, rt := range qv.RecordTypes {
				if _, ok := filteredTypes[rt]; ok {
					intersected = append(intersected, rt)
				}
			}
			return values.NewQueriedValue(intersected, w.GetResultType())
		})
		resultVals = append(resultVals, replaced)
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  childDerivs.LocalValues,
	}
}

// --- Set operations (Union, Intersection, UnorderedUnion) ---

func derivationsForSetPlan(expr expressions.RelationalExpression, comparisonKeyValues []values.Value) *properties.Derivations {
	var resultVals []values.Value
	var localVals []values.Value

	for _, q := range expr.GetQuantifiers() {
		childDerivs := properties.DerivationsFromQuantifier(q)
		resultVals = append(resultVals, childDerivs.ResultValues...)
		localVals = append(localVals, childDerivs.LocalValues...)
	}

	// Translate comparison key values through each result value.
	// Java's derivationsFromComparisonKeyValues: for each comparison
	// key, translate Quantifier.current() → resultValue.
	if len(comparisonKeyValues) > 0 {
		for _, ckv := range comparisonKeyValues {
			for _, rv := range resultVals {
				translated := properties.TranslateCorrelation(ckv, values.CurrentCorrelation(), rv)
				localVals = append(localVals, translated)
			}
		}
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}

// --- MultiIntersection ---

func derivationsForMultiIntersection(w *plans.RecordQueryMultiIntersectionOnValuesPlan) *properties.Derivations {
	intersectionResultValue := w.GetResultValue()
	var resultVals []values.Value
	var localVals []values.Value

	// Collect per-child result derivations.
	quantifiers := w.GetQuantifiers()
	childResultLists := make([][]values.Value, len(quantifiers))
	for i, q := range quantifiers {
		childDerivs := properties.DerivationsFromQuantifier(q)
		childResultLists[i] = childDerivs.ResultValues
		localVals = append(localVals, childDerivs.LocalValues...)
	}

	// Cross-product of child result values, translating the
	// intersection result value through each combination.
	crossProduct(childResultLists, func(combo []values.Value) {
		aliasMap := make(map[values.CorrelationIdentifier]values.Value)
		for i, q := range quantifiers {
			aliasMap[q.GetAlias()] = combo[i]
		}
		translated := properties.TranslateCorrelations(intersectionResultValue, aliasMap)
		resultVals = append(resultVals, translated)
	})

	// Comparison key values.
	compKeys := w.GetComparisonKey()
	if len(compKeys) > 0 {
		for _, ckv := range compKeys {
			for _, rv := range resultVals {
				translated := properties.TranslateCorrelation(ckv, values.CurrentCorrelation(), rv)
				localVals = append(localVals, translated)
			}
		}
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}

// crossProduct calls fn with every combination from the cartesian
// product of the input lists. Used by multi-intersection derivations.
func crossProduct(lists [][]values.Value, fn func(combo []values.Value)) {
	if len(lists) == 0 {
		return
	}
	combo := make([]values.Value, len(lists))
	crossProductHelper(lists, combo, 0, fn)
}

func crossProductHelper(lists [][]values.Value, combo []values.Value, depth int, fn func(combo []values.Value)) {
	if depth == len(lists) {
		fn(combo)
		return
	}
	for _, v := range lists[depth] {
		combo[depth] = v
		crossProductHelper(lists, combo, depth+1, fn)
	}
}

// --- InJoin ---

func derivationsForInJoin(w *plans.RecordQueryInJoinPlan) *properties.Derivations {
	innerDerivs := properties.DerivationsFromQuantifier(w.GetInnerQuantifier())

	// The outer alias is the exact IN-source correlation. Preserve its kind:
	// planner-minted Unique q$ identifiers are distinct from rendered-equal
	// user-named identifiers.
	outerAlias := w.GetBindingAlias()

	// Decorrelate inner values against the in-source.
	localVals := decorrelateValues(innerDerivs.LocalValues, outerAlias)
	resultVals := decorrelateValues(innerDerivs.ResultValues, outerAlias)

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}

// decorrelateValues replaces references to outerAlias with a fresh
// QueriedValue of the same type, effectively removing the correlation.
// Mirrors Java's InJoin decorrelation logic.
func decorrelateValues(vals []values.Value, outerAlias values.CorrelationIdentifier) []values.Value {
	result := make([]values.Value, 0, len(vals))
	for _, v := range vals {
		if properties.IsCorrelatedTo(v, outerAlias) {
			translated := values.ReplaceLeavesMaybe(v, func(leaf values.Value) values.Value {
				qov, ok := values.AsQuantifiedObjectValue(leaf)
				if !ok {
					return leaf
				}
				if qov.Correlation() == outerAlias {
					return values.NewQueriedValue(nil, leaf.Type())
				}
				return leaf
			})
			result = append(result, translated)
		} else {
			result = append(result, v)
		}
	}
	return result
}

// --- InUnion ---

func derivationsForInUnion(w *plans.RecordQueryInUnionPlan) *properties.Derivations {
	innerDerivs := properties.DerivationsFromQuantifier(w.GetInnerQuantifier())

	// Collect the exact outer aliases. Planner-minted Unique correlations must
	// not be round-tripped through strings and reminted as Named identifiers.
	outerAliases := make(map[values.CorrelationIdentifier]struct{})
	for _, alias := range w.GetBindingAliases() {
		outerAliases[alias] = struct{}{}
	}

	// Decorrelate inner locals.
	var localVals []values.Value
	for _, v := range innerDerivs.LocalValues {
		corr := values.GetCorrelatedToOfValue(v)
		needsTranslate := false
		for alias := range outerAliases {
			if _, ok := corr[alias]; ok {
				needsTranslate = true
				break
			}
		}
		if needsTranslate {
			translated := values.ReplaceLeavesMaybe(v, func(leaf values.Value) values.Value {
				qov, ok := values.AsQuantifiedObjectValue(leaf)
				if !ok {
					return leaf
				}
				if _, isOuter := outerAliases[qov.Correlation()]; isOuter {
					return values.NewQueriedValue(nil, leaf.Type())
				}
				return leaf
			})
			localVals = append(localVals, translated)
		} else {
			localVals = append(localVals, v)
		}
	}

	// Decorrelate inner results.
	var resultVals []values.Value
	for _, v := range innerDerivs.ResultValues {
		corr := values.GetCorrelatedToOfValue(v)
		needsTranslate := false
		for alias := range outerAliases {
			if _, ok := corr[alias]; ok {
				needsTranslate = true
				break
			}
		}
		if needsTranslate {
			translated := values.ReplaceLeavesMaybe(v, func(leaf values.Value) values.Value {
				qov, ok := values.AsQuantifiedObjectValue(leaf)
				if !ok {
					return leaf
				}
				if _, isOuter := outerAliases[qov.Correlation()]; isOuter {
					return values.NewQueriedValue(nil, leaf.Type())
				}
				return leaf
			})
			resultVals = append(resultVals, translated)
		} else {
			resultVals = append(resultVals, v)
		}
	}

	// Translate comparison key values.
	compKeys := w.GetComparisonKeys()
	for _, ckv := range compKeys {
		for _, rv := range resultVals {
			translated := properties.TranslateCorrelation(ckv, values.CurrentCorrelation(), rv)
			localVals = append(localVals, translated)
		}
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}

// --- FirstOrDefault ---

func derivationsForFirstOrDefault(w *plans.RecordQueryFirstOrDefaultPlan) *properties.Derivations {
	childDerivs := properties.DerivationsFromSingleChild(w)
	childResults := childDerivs.ResultValues

	var localVals []values.Value
	localVals = append(localVals, childDerivs.LocalValues...)

	alias := w.GetInnerQuantifier().GetAlias()
	onEmptyValue := w.GetDefaultValue()
	if onEmptyValue != nil {
		for _, childResult := range childResults {
			translated := properties.TranslateCorrelation(onEmptyValue, alias, childResult)
			localVals = append(localVals, translated)
		}
	}

	return &properties.Derivations{
		ResultValues: childResults,
		LocalValues:  localVals,
	}
}

// --- DefaultOnEmpty ---

func derivationsForDefaultOnEmpty(w *plans.RecordQueryDefaultOnEmptyPlan) *properties.Derivations {
	childDerivs := properties.DerivationsFromSingleChild(w)
	childResults := childDerivs.ResultValues

	var localVals []values.Value
	localVals = append(localVals, childDerivs.LocalValues...)

	alias := w.GetInnerQuantifier().GetAlias()
	onEmptyValue := w.GetDefaultValue()
	if onEmptyValue != nil {
		for _, childResult := range childResults {
			translated := properties.TranslateCorrelation(onEmptyValue, alias, childResult)
			localVals = append(localVals, translated)
		}
	}

	return &properties.Derivations{
		ResultValues: childResults,
		LocalValues:  localVals,
	}
}

// --- StreamingAggregation ---

func derivationsForStreamingAgg(w *plans.RecordQueryStreamingAggregationPlan) *properties.Derivations {
	childDerivs := properties.DerivationsFromSingleChild(w)

	// The streaming aggregation plan doesn't carry the Java-style
	// resultValue / groupingKeyAlias / aggregateAlias / groupingValue /
	// aggregateValue distinction in Go's plan type. Return child
	// derivations (the aggregated output derivations are the child's
	// result values passed through the aggregation).
	return childDerivs
}

// --- Explode ---

func derivationsForExplode(w *plans.RecordQueryExplodePlan) *properties.Derivations {
	collectionValue := w.GetCollectionValue()
	if collectionValue == nil {
		return properties.EmptyDerivations()
	}
	resultType := collectionValue.Type()
	// Java: the element type from the array type. In Go, the
	// collection value's type is already the element type for
	// the explode result.
	elementType := resultType
	if at, ok := resultType.(*values.ArrayType); ok && at.ElementType != nil {
		elementType = at.ElementType
	}
	resultVal := values.NewFirstOrDefaultValue(
		collectionValue,
		values.NewThrowsValue(elementType),
		elementType,
	)
	vals := []values.Value{resultVal}
	return &properties.Derivations{
		ResultValues: vals,
		LocalValues:  vals,
	}
}

// --- TableFunction ---

func derivationsForTableFunction(w *plans.RecordQueryTableFunctionPlan) *properties.Derivations {
	streamingValue := w.GetStreamValue()
	if streamingValue == nil {
		return properties.EmptyDerivations()
	}
	elementType := streamingValue.Type()
	resultVal := values.NewFirstOrDefaultStreamingValue(
		streamingValue,
		values.NewThrowsValue(elementType),
	)
	vals := []values.Value{resultVal}
	return &properties.Derivations{
		ResultValues: vals,
		LocalValues:  vals,
	}
}

// --- TempTableScan ---

func derivationsForTempTableScan(w *plans.RecordQueryTempTableScanPlan) *properties.Derivations {
	resultValue := w.GetResultValue()
	return &properties.Derivations{
		ResultValues: []values.Value{resultValue},
	}
}

// --- Values ---

func derivationsForValues(w *plans.RecordQueryValuesPlan) *properties.Derivations {
	resultValue := w.GetResultValue()
	vals := []values.Value{resultValue}
	return &properties.Derivations{
		ResultValues: vals,
		LocalValues:  vals,
	}
}

// --- NestedLoopJoin ---

func derivationsForNestedLoopJoin(w *plans.RecordQueryNestedLoopJoinPlan) *properties.Derivations {
	// NestedLoopJoin has outer + inner quantifiers. Collect
	// derivations from both and union them.
	var resultVals []values.Value
	var localVals []values.Value

	for _, q := range w.GetQuantifiers() {
		childDerivs := properties.DerivationsFromQuantifier(q)
		resultVals = append(resultVals, childDerivs.ResultValues...)
		localVals = append(localVals, childDerivs.LocalValues...)
	}

	return &properties.Derivations{
		ResultValues: resultVals,
		LocalValues:  localVals,
	}
}
