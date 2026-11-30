// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// aggregateOperandReferencesColumn reports whether any aggregate operand reads a
// COLUMN — i.e. is not COUNT(*) (nil operand) and not a bare constant (COUNT(1)).
// Such an operand over a gathered multi-source unnest must be POSITIONALLY BAKED over
// the un-collapsed seed even without a GROUP BY (the global SUM(EL) case) — so this
// marks the input underAggregate to trigger the bake; a pure COUNT(*) references
// nothing and keeps the raw seed unbaked. The resolved operands are populated on the
// logical node before cascades translation (upgradeAggregateOperands).
func aggregateOperandReferencesColumn(a *logical.LogicalAggregate) bool {
	for _, op := range a.AggregateOperands {
		if op == nil {
			continue
		}
		if _, isConst := op.(*values.ConstantValue); isConst || isPoolReference(op) {
			continue
		}
		return true
	}
	return false
}

// Java fdb-relational 4.12.11.0 supports GROUP BY end-to-end — grouped and global
// COUNT/SUM/AVG/MIN/MAX via the streaming aggregator (an aggregate index is only an
// optional fast path, never required). AstNormalizer rejects only OFFSET/LIMIT, never
// GROUP BY; QueryVisitor routes to LogicalOperator.generateGroupBy → GroupByExpression →
// ImplementStreamingAggregationRule → RecordQueryStreamingAggregationPlan. So this is
// Java-parity translation, not a Go-only extension. GROUP BY also composes over a
// derived/CTE source (GroupByQueryTests.java exercises GROUP BY over a multi-source-FROM
// derived table); an aggregate over a CTE/DISTINCT-wrapped lateral-unnest gather ordinalizes
// too — gatheredSeedBakeContext walks the identity wrappers to the seed so the group keys /
// operands bake positionally, correct in both name-model and demolition (flip) states.
func (t *cascadesTranslator) translateAggregate(a *logical.LogicalAggregate) expressions.RelationalExpression {
	if t.declinesMalformedAggregateOutput(a) {
		return nil
	}
	if a.HasHaving && a.HavingPredicate == nil {
		return nil
	}
	for _, ssq := range a.HavingScalarSubqueries {
		t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{
			Alias: ssq.Alias,
			Plan:  ssq.Plan,
		})
	}
	innerRef := t.translateAggregateInput(a)
	if innerRef == nil {
		return nil
	}
	// A GATHERED unnest input un-collapses to
	// the raw per-leg seed, so positionally BAKE the group keys / operands to their flat
	// slots via the shared gatheredSeedBakeContext (see its doc) — the qualifier-honoring
	// read that replaces the retired name-keyed wrap. The outer WHERE already baked itself
	// (bakeGatedJoinPredicates fires on the SelectExpression).
	bake, bakeErr := t.gatheredSeedBakeContext(innerRef, sourceBinding(a.Input))
	if bakeErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"aggregate input has no exact gathered-seed row: %v", bakeErr))
		return nil
	}
	groupByQuant := bake.quant
	// Proto-FAITHFUL typed columns of the aggregate input. FALLBACK source for
	// a SUM/AVG operand's static integer width (int32 vs int64 overflow) when
	// the operand itself carries no static type — an unresolved minted carrier.
	// A RESOLVED operand states its own width (Java NumericAggregationValue
	// picks SUM_I vs SUM_L from the operand's static TypeCode) and never
	// consults this list. nil for a non-scan / derived input — untyped operands
	// over those keep the int64 (SUM_L) domain.
	aggInputFields := t.legColumns(a.Input)
	groupKeys, ok := t.resolveAggregateGroupKeys(a, bake)
	if !ok {
		return nil
	}
	aggSpecs, ok := t.buildAggregateSpecs(a, bake, aggInputFields)
	if !ok {
		return nil
	}
	groupBy, err := expressions.NewGroupByExpression(
		groupKeys,
		aggSpecs,
		groupByQuant,
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"aggregate has no exact output row: %v", err))
		return nil
	}
	if a.HavingPredicate == nil {
		return groupBy
	}
	return t.translateAggregateHaving(a, expressions.InitialOf(groupBy))
}

// declinesMalformedAggregateOutput records a typed error and reports true when
// the aggregate's SELECT output layout is malformed.
func (t *cascadesTranslator) declinesMalformedAggregateOutput(a *logical.LogicalAggregate) bool {
	if a.OutputSlots != nil {
		nativeWidth := len(a.GroupKeys) + len(a.Calls)
		seenSelectOrdinals := make(map[int]struct{}, len(a.OutputSlots))
		for i, slot := range a.OutputSlots {
			_, duplicate := seenSelectOrdinals[slot.SelectOrdinal]
			if slot.SelectOrdinal != i+1 || duplicate ||
				slot.NativeOrdinal < -1 || slot.NativeOrdinal >= nativeWidth {
				t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
					"aggregate SELECT output layout is malformed"))
				return true
			}
			seenSelectOrdinals[slot.SelectOrdinal] = struct{}{}
		}
	}
	return false
}

func (t *cascadesTranslator) translateAggregateInput(a *logical.LogicalAggregate) *expressions.Reference {
	// A gathered multi-source unnest under this aggregate flows its RAW per-leg
	// positional seed, and any reference to an element/leg column — a grouped element
	// key, OR a global aggregate OPERAND like SUM(EL)/SUM(WAUX.WV) — is POSITIONALLY
	// BAKED over it below (leg columns via OrdinalSeedLegWindows, the element by its rc
	// slot). Mark the input translation as underAggregate so the bake site fires.
	// Triggered when there is a GROUP BY (the grouped key) OR any aggregate operand
	// references a column (the global SUM(EL) case). A global COUNT(*) references
	// nothing, so it keeps the raw seed unbaked.
	prevUnderAgg := t.underAggregate
	if len(a.GroupKeys) > 0 || aggregateOperandReferencesColumn(a) {
		t.underAggregate = true
	}
	innerRef := t.translateRef(a.Input)
	t.underAggregate = prevUnderAgg
	return innerRef
}

func (t *cascadesTranslator) resolveAggregateGroupKeys(a *logical.LogicalAggregate, bake gatheredSeedBake) ([]values.Value, bool) {
	groupKeys := make([]values.Value, len(a.GroupKeys))
	projectedCTEKeys := make([]bool, len(a.GroupKeys))
	for i, key := range a.GroupKeys {
		resolvedKey := key.Value
		if resolvedKey == nil {
			candidate, resolved, resolveErr := t.exactGatheredCTEGroupKeyValue(a.Input, key, bake)
			if resolveErr != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"aggregate group key %q could not bind to the exact gathered CTE row: %v", key.Display, resolveErr))
				return nil, false
			}
			if resolved {
				resolvedKey = candidate
			}
		}
		if resolvedKey == nil {
			candidate, resolved, resolveErr := t.exactProjectedCTEOutputGroupKeyValue(a.Input, key, bake)
			if resolveErr != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"aggregate group key %q could not bind to the exact projected CTE row: %v", key.Display, resolveErr))
				return nil, false
			}
			if resolved {
				resolvedKey = candidate
				projectedCTEKeys[i] = true
			}
		}
		if resolvedKey == nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"aggregate group key %q has no resolved exact Value", key.Display))
			return nil, false
		}
		groupKeys[i] = resolvedKey
		if bake.seedQOV != nil {
			var err error
			groupKeys[i], err = bakeGatheredGroupValue(
				groupKeys[i], bake.windows, bake.elementSlots, bake.seedQOV)
			if err != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"aggregate group key %q could not bind to the gathered seed: %v", key.Display, err))
				return nil, false
			}
		}
	}
	return groupKeys, true
}

func (t *cascadesTranslator) buildAggregateSpecs(a *logical.LogicalAggregate, bake gatheredSeedBake, aggInputFields []values.Field) ([]expressions.AggregateSpec, bool) {
	aggSpecs := make([]expressions.AggregateSpec, 0, len(a.Calls))
	for i := range a.Calls {
		spec, ok := t.aggregateSpecForCall(a, i, bake, aggInputFields)
		if !ok {
			return nil, false
		}
		aggSpecs = append(aggSpecs, spec)
	}
	return aggSpecs, true
}

func (t *cascadesTranslator) aggregateSpecForCall(a *logical.LogicalAggregate, i int, bake gatheredSeedBake, aggInputFields []values.Field) (expressions.AggregateSpec, bool) {
	// STRUCTURED aggregate info only (RFC-180 F-1): the builders capture
	// function/operand/star/distinct from the parse tree in
	// LogicalAggregate.Calls — the sole representation since F-3. SQL
	// text is never re-parsed here — the deleted splitter mangled nested
	// arithmetic ("(AMOUNT+10)*2" split on the inner '+') into
	// unresolvable operands that accumulated to NULL and silently
	// dropped HAVING groups.
	call := a.Calls[i]
	fn, fnOK := aggregateFunctionByName(call.Func)
	if !fnOK {
		return expressions.AggregateSpec{}, false
	}
	if call.Distinct {
		// DISTINCT aggregates decline here exactly as before (the
		// distinct path is served elsewhere); a bare decline keeps the
		// established error surface.
		return expressions.AggregateSpec{}, false
	}
	spec := expressions.AggregateSpec{Function: fn, OperandName: call.Operand, IgnoreNulls: call.IgnoreNulls, Limit: call.Limit}
	// The resolved operand (set by upgradeAggregateOperands /
	// buildCorrelatedScalar via resolver.WalkExpression) is the sole
	// source of truth. COUNT(*) is represented by a nil operand, which is
	// the GroupBy expression's explicit count-star contract. Every other
	// missing operand declines typed; no name or Unknown carrier is minted.
	switch {
	case i < len(a.AggregateOperands) && a.AggregateOperands[i] != nil:
		spec.Operand = a.AggregateOperands[i]
	case call.Star:
		spec.Operand = nil
	default:
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"aggregate operand %q did not resolve to an exact Value", call.Operand))
		return expressions.AggregateSpec{}, false
	}
	if bake.seedQOV != nil && spec.Operand != nil {
		var err error
		spec.Operand, err = bakeGatheredGroupValue(
			spec.Operand, bake.windows, bake.elementSlots, bake.seedQOV)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"aggregate operand %q could not bind to the gathered seed: %v", call.Operand, err))
			return expressions.AggregateSpec{}, false
		}
	}
	if i < len(a.Aliases) && a.Aliases[i] != "" {
		// VERBATIM. The alias reached the logical layer through
		// functions.NormalizeIdentifier at the parse boundary, so folding
		// it here is the same second normalization this whole family of
		// defects is.
		//
		// Say what the removal of that fold rests on, because it is NOT a
		// corpus observation. Instrumented over the 2593-query corpus this
		// branch is taken THREE times, and all three carry a canonical
		// aggregate name that is already upper (`COUNT(*)`,
		// `MAX(E2.SALARY)`, `SUM(ORDERS.QTY)`) — so the fold was a no-op
		// everywhere it ran, and no query shape could be built that drove
		// it with a delimited spelling. What IS pinned is the authority
		// downstream: GroupByOutputColumnNames publishes an alias verbatim
		// (expressions.TestGroupByOutputColumnNames_AliasIsVerbatim), so a
		// fold reintroduced anywhere on the way to it is a fold that
		// authority will faithfully report.
		spec.Alias = a.Aliases[i]
	}
	// PLAN-TIME numeric-operand gate (Java NumericAggregationValue.encapsulate).
	// Java looks the aggregate up in an operator map keyed by (function, operand
	// TypeCode) whose entries are ONLY numeric (INT/LONG/FLOAT/DOUBLE); a
	// non-numeric operand yields a null lookup and Verify.verifyNotNull throws
	// "unable to encapsulate aggregate operation due to type mismatch(es)" at
	// PLAN time — data-INDEPENDENT, so an empty or all-NULL table errors too
	// (not the data-dependent per-row runtime gate). Mirror that for
	// SUM/AVG/MIN/MAX; the operand's static type is reliable for the
	// numeric/non-numeric split (only the INT32→LONG width is widened, and both
	// are numeric). COUNT accepts any type (CountValue, not
	// NumericAggregationValue) and is not gated. Unknown static type falls
	// through to the runtime backstop.
	if t.declinesAggregateOperandType(spec) {
		return expressions.AggregateSpec{}, false
	}
	// Carry the operand's static numeric width (Java's encapsulate rule):
	// INTEGER selects int32 overflow, FLOAT selects float32 accumulation.
	// The resolved operand is the authority; no input-column fallback.
	spec.OperandIntType = aggregateOperandIntType(spec.Operand, aggInputFields)
	return spec, true
}

// declinesAggregateOperandType rejects, at plan time, an operand whose static
// type the aggregate function cannot encapsulate.
func (t *cascadesTranslator) declinesAggregateOperandType(spec expressions.AggregateSpec) bool {
	if spec.Function == expressions.AggArrayAgg && spec.Operand != nil {
		if ot := spec.Operand.Type(); ot == nil || ot.Code() == values.TypeCodeUnknown || ot.Code() == values.TypeCodeNull {
			t.setTranslateErr(api.NewError(api.ErrCodeUnknownType, "Cannot resolve the argument type of ARRAY_AGG()"))
			return true
		}
		// Java's visitSelectElements refuses an array-of-array element.
		if values.IsArray(spec.Operand.Type()) {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedOperation, "nested arrays are not supported"))
			return true
		}
	}
	if spec.Function == expressions.AggBitmapConstructAgg && spec.Operand != nil {
		// Java's operator map holds BITMAP_CONSTRUCT_AGG over INT and LONG
		// only; any other operand has no operator.
		if ot := spec.Operand.Type(); ot != nil {
			if code := ot.Code(); code != values.TypeCodeUnknown && code != values.TypeCodeInt && code != values.TypeCodeLong {
				t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedOperation,
					"unable to encapsulate aggregate operation due to type mismatch(es)"))
				return true
			}
		}
	}
	if aggregateRejectsNonNumericOperand(spec.Function) && spec.Operand != nil {
		if ot := spec.Operand.Type(); ot != nil {
			if code := ot.Code(); code != values.TypeCodeUnknown && !code.IsNumeric() {
				t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedOperation,
					"unable to encapsulate aggregate operation due to type mismatch(es)"))
				return true
			}
		}
	}
	return false
}

func (t *cascadesTranslator) translateAggregateHaving(a *logical.LogicalAggregate, groupByRef *expressions.Reference) expressions.RelationalExpression {
	// HAVING with EXISTS subqueries is not supported — the correlation
	// references pre-GROUP-BY scope (table columns) but the HAVING
	// evaluates in post-GROUP-BY scope (group keys + aggregates).
	// Java doesn't support this either (no test coverage). Return nil
	// so the planner produces "could not plan query" instead of
	// silently returning wrong results. NOTE: this blanket rejection is
	// also what keeps HAVING out of the esq polarity-guard surface — if
	// it is ever narrowed, HAVING needs an explicit admission contract
	// at the clause construction boundary, like WHERE/ON.
	if len(a.HavingExistsSubqueries) > 0 {
		return nil
	}

	// HAVING is the first layer that owns the GroupBy output quantifier. Bind
	// every aggregate/group-key draft directly to that exact row; the logical
	// layer intentionally carries no fabricated current/Unknown FieldValue.
	havingQ := expressions.ForEachQuantifier(groupByRef)
	havingQOV, err := havingQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"HAVING has no exact aggregate output quantifier: %v", err))
		return nil
	}
	havingPred, havingBindErr := predicates.TransformEmbeddedValuesChecked(a.HavingPredicate, func(v values.Value) (values.Value, error) {
		if !t.forDDL && len(a.GroupKeys) == 0 {
			v = adjustCountOnEmpty(v)
		}
		return bindPostAggregateValue(v, a, havingQOV)
	})
	if havingBindErr != nil {
		t.setTranslateErr(havingBindErr)
		return nil
	}
	filter, err := expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{havingPred},
		havingQ,
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"HAVING filter has no exact flowed result: %v", err))
		return nil
	}
	return filter
}

// aggregateRejectsNonNumericOperand reports whether fn is one of the numeric
// aggregates whose Java operator map (NumericAggregationValue) has numeric-only
// entries, so a non-numeric operand must be rejected at plan time. COUNT is the
// only aggregate that accepts a non-numeric operand.
func aggregateRejectsNonNumericOperand(fn expressions.AggregateFunction) bool {
	switch fn {
	case expressions.AggSum, expressions.AggAvg, expressions.AggMin, expressions.AggMax:
		return true
	}
	return false
}

// aggregateOperandIntType returns the operand's static numeric TypeCode for
// SUM/AVG accumulation: integer overflow width and FLOAT-vs-DOUBLE precision.
//
// The AUTHORITY is the operand's own static result type — Java's exact rule:
// NumericAggregationValue.encapsulate keys the operator map on
// `Pair.of(logicalOperator, type0.getTypeCode())` where type0 is
// `arguments.get(0).getResultType()` (NumericAggregationValue.java:196-209),
// so SUM over an INT-typed operand is SUM_I (Math.addExact on int, 22003 at
// the int32 boundary) no matter what expression tree the operand sits in — a
// join-leg reference carries its column's own INT in Java exactly like a
// single-table one. Go's resolver states the same width on the reference since
// the width-faithful typing of RFC-181 P0.5 (sqlTypeToCascadesType: INTEGER →
// TypeCodeInt), and it survives a join because the correlated resolution arm
// stamps columnCascadesType on the reference itself. Trusting the static type
// here is the same trust the plan-time numeric-operand gate above already
// extends to it.
func aggregateOperandIntType(operand values.Value, _ []values.Field) values.TypeCode {
	if operand != nil {
		if ot := operand.Type(); ot != nil {
			if code := ot.Code(); code != values.TypeCodeUnknown {
				return code
			}
		}
	}
	// RFC-232 removes the Unknown carrier whose physical ordinal was used as a
	// second type authority. Exact resolved operands state their width directly;
	// an unstated operand is rejected by GroupBy construction before execution.
	return values.TypeCodeUnknown
}

// aggregateFunctionByName maps the parse-tree-captured aggregate function
// name (logical.AggregateCall.Func) to its typed AggregateFunction. Unknown
// names decline (same surface as the retired text parser).
func aggregateFunctionByName(name string) (expressions.AggregateFunction, bool) {
	switch name {
	case "COUNT":
		return expressions.AggCount, true
	case "SUM":
		return expressions.AggSum, true
	case "MIN":
		return expressions.AggMin, true
	case "MAX":
		return expressions.AggMax, true
	case "AVG":
		return expressions.AggAvg, true
	// Java's function catalog resolves these three into the same graph
	// (SqlFunctionCatalogImpl: MIN_EVER, MAX_EVER, BITMAP_CONSTRUCT_AGG). An
	// index definition is built from that graph; a query over one has no
	// streaming accumulator in Go (AggregateFunction.HasStreamingAccumulator).
	case "MIN_EVER":
		return expressions.AggMinEver, true
	case "MAX_EVER":
		return expressions.AggMaxEver, true
	case "BITMAP_CONSTRUCT_AGG":
		return expressions.AggBitmapConstructAgg, true
	case "ARRAY_AGG":
		return expressions.AggArrayAgg, true
	default:
		return 0, false
	}
}
