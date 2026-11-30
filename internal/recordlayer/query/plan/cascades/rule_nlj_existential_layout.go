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
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

func existentialProgramCorrelations(
	preds []predicates.QueryPredicate,
	inner plans.RecordQueryPlan,
	resultValues ...values.Value,
) map[values.CorrelationIdentifier]struct{} {
	referenced := make(map[values.CorrelationIdentifier]struct{})
	for _, predicate := range preds {
		for correlation := range predicates.GetCorrelatedToOfPredicate(predicate) {
			referenced[correlation] = struct{}{}
		}
	}
	if inner != nil {
		plans.Walk(inner, func(plan plans.RecordQueryPlan) bool {
			for correlation := range plan.GetCorrelatedToWithoutChildren() {
				referenced[correlation] = struct{}{}
			}
			return true
		})
	}
	for _, resultValue := range resultValues {
		for correlation := range values.GetCorrelatedToOfValue(resultValue) {
			referenced[correlation] = struct{}{}
		}
	}
	return referenced
}

// existentialProgramsRequireRetainedOuterLayout reports whether an executable
// existential program reads a source whose runtime object is supplied by an
// outer layout window. Predicate normalization above is exact-type checked;
// physical plan nodes expose only their free correlation set, so the plan arm
// deliberately treats a same-named foreign exact type conservatively and pins
// the current outer member. That can retain one extra alternative, but it
// cannot turn a foreign value into an admitted binding or weaken evaluation.
func existentialProgramsRequireRetainedOuterLayout(
	preds []predicates.QueryPredicate,
	inner plans.RecordQueryPlan,
	outerLayout values.OrdinalLayout,
	resultValues ...values.Value,
) bool {
	if outerLayout == nil {
		return false
	}
	referenced := existentialProgramCorrelations(preds, inner, resultValues...)
	for _, source := range outerLayout.WindowSources() {
		if source == nil || source.Correlation().IsZero() {
			continue
		}
		if _, used := referenced[source.Correlation()]; used {
			return true
		}
	}
	return false
}

// selectedExistentialOuterLayoutAuthority rebuilds one FlatMap level over the
// exact physical winners already stamped on its two child groups. A live memo
// member was constructed before those winners existed, so its immutable output
// layout can omit a retained source which FlatMap.WithQuantifiers will prove at
// extraction (for example a record-valued UNNEST source X carried through a
// later join with V). Existential collision selection and correlated predicate
// normalization happen before extraction; consuming the stale layout there
// freezes an unbindable logical X RECORD operand even though execution later
// publishes exact X ELEM.
//
// A stamped child winner is authoritative and must equal the preserve-order
// winner. Before winner stamping, a sole physical member is also admissible,
// but the caller pins the resulting outer clone into a private final edge so a
// later alternative cannot separate the operand proof from execution. Multiple
// unstamped alternatives decline. FlatMap currently has no input-layout
// requirements; should that change, the clone declines rather than guessing a
// compatible child.
//
// The clone is used only when it adds an exact retained source referenced by
// this existential. Otherwise the original member remains the sole authority.
func selectedExistentialOuterLayoutAuthority(
	call *ExpressionRuleCall,
	outer plans.RecordQueryPlan,
	preds []predicates.QueryPredicate,
	inner plans.RecordQueryPlan,
	resultValues ...values.Value,
) (plans.RecordQueryPlan, bool, error) {
	flatMap, ok := outer.(*plans.RecordQueryFlatMapPlan)
	if !ok || call == nil {
		return outer, false, nil
	}
	propertiesView, err := flatMap.OrdinalPhysicalProperties()
	if err != nil {
		return nil, false, err
	}
	if len(propertiesView.RequiredInputLayouts()) != 0 {
		return outer, false, nil
	}
	quantifiers := flatMap.GetQuantifiers()
	if len(quantifiers) != 2 {
		return outer, false, nil
	}
	winners := make([]expressions.RelationalExpression, len(quantifiers))
	for i, quantifier := range quantifiers {
		ref := quantifier.GetRangesOver()
		if ref == nil {
			return outer, false, nil
		}
		winner, _ := getWinnerForOrdering(
			ref, properties.PreserveOrdering(), call.CostModel(),
		)
		if winner == nil {
			return outer, false, nil
		}
		if stamped := ref.Winner(); stamped != nil {
			if winner != stamped {
				return outer, false, nil
			}
		} else if len(ref.AllMembers()) != 1 {
			// A sole physical member can be pinned into the exact outer clone below.
			// Multiple unstamped alternatives have no stable selection yet.
			return outer, false, nil
		}
		physical, physicalOK := winner.(physicalPlanExpression)
		if !physicalOK || physical.GetRecordQueryPlan() == nil {
			return outer, false, nil
		}
		winners[i] = winner
	}
	rebuilt, err := rebuildJoinWithExactLegs(
		call, flatMap, winners[0], winners[1],
	)
	if err != nil {
		return nil, false, err
	}
	rebuiltPhysical, ok := rebuilt.(physicalPlanExpression)
	if !ok || rebuiltPhysical.GetRecordQueryPlan() == nil {
		return nil, false, fmt.Errorf(
			"existential selected outer FlatMap rebuild produced %T", rebuilt,
		)
	}
	rebuiltPlan := rebuiltPhysical.GetRecordQueryPlan()
	originalLayout, err := outer.ProvidedOutputLayout()
	if err != nil {
		return nil, false, err
	}
	rebuiltLayout, err := rebuiltPlan.ProvidedOutputLayout()
	if err != nil {
		return nil, false, err
	}
	referenced := existentialProgramCorrelations(preds, inner, resultValues...)
	for _, source := range rebuiltLayout.WindowSources() {
		if source == nil || source.Correlation().IsZero() {
			continue
		}
		if _, used := referenced[source.Correlation()]; !used {
			continue
		}
		provided, provideErr := values.LayoutProvides(originalLayout, source)
		if provideErr == nil && provided {
			continue
		}
		return rebuiltPlan, true, nil
	}
	return outer, false, nil
}

// correlationForSourceAlias preserves the quantifier's exact identifier when
// source metadata repeats its rendered spelling. Reconstructing that spelling
// with NamedCorrelationIdentifier changes a planner-minted Unique q$ alias into
// a distinct user-named alias; predicates then miss the existential leg and can
// be routed to the outer filter. A genuinely different source alias remains an
// explicit named binding and is remapped by the caller.
func correlationForSourceAlias(
	quantifierAlias values.CorrelationIdentifier,
	sourceAlias string,
) values.CorrelationIdentifier {
	if sourceAlias == "" || sourceAlias == quantifierAlias.Name() {
		return quantifierAlias
	}
	return values.NamedCorrelationIdentifier(sourceAlias)
}

// collisionFreeExistentialOuterCorrelation separates the FlatMap's complete
// outer-row binding from a retained source window which happens to use the same
// correlation. Exact type is part of QOV identity, so EvaluationContext can
// carry both, but the FlatMap bookkeeping alias is also used to route ordinal
// rebases; using the retained source alias for the whole row conflates those
// roles before execution. The selected output layout is the only authority:
// same text without an admitted window, or the exact same source object type,
// is not a collision and preserves the original identifier.
func collisionFreeExistentialOuterCorrelation(
	call *ExpressionRuleCall,
	outer plans.RecordQueryPlan,
	candidate values.CorrelationIdentifier,
) (values.CorrelationIdentifier, error) {
	if outer == nil || candidate.IsZero() {
		return candidate, nil
	}
	layout, err := outer.ProvidedOutputLayout()
	if err != nil {
		var unavailable *plans.OrdinalLayoutUnavailableError
		if errors.As(err, &unavailable) {
			return candidate, nil
		}
		return values.CorrelationIdentifier{}, err
	}
	carrier := layout.Carrier()
	if carrier == nil {
		return values.CorrelationIdentifier{}, fmt.Errorf(
			"existential outer layout has no exact carrier",
		)
	}
	for _, source := range layout.WindowSources() {
		if source == nil || source.Correlation() != candidate ||
			sameExactType(source.FlowedType(), carrier.FlowedType()) {
			continue
		}
		if call != nil && call.memo != nil {
			return call.memo.NextMergeAlias(), nil
		}
		return values.UniqueCorrelationIdentifier(), nil
	}
	return candidate, nil
}

// predicateCorrelationProvidedByOuterLayout proves that one otherwise-buried
// predicate correlation is an exact retained source of the selected outer
// plan. Correlation text alone is insufficient: a whole-row QOV and a scalar
// UNNEST source may intentionally share it. Every QOV occurrence at the
// correlation must therefore be admitted by exact type through LayoutProvides.
func predicateCorrelationProvidedByOuterLayout(
	predicate predicates.QueryPredicate,
	outer plans.RecordQueryPlan,
	correlation values.CorrelationIdentifier,
) bool {
	if predicate == nil || outer == nil || correlation.IsZero() {
		return false
	}
	layout, err := outer.ProvidedOutputLayout()
	if err != nil || layout == nil {
		return false
	}
	seen := false
	provided := true
	_, err = predicates.TransformEmbeddedValuesChecked(
		predicate,
		func(value values.Value) (values.Value, error) {
			values.WalkValue(value, func(node values.Value) bool {
				qov, ok := values.AsQuantifiedObjectValue(node)
				if !ok || qov.Correlation() != correlation {
					return true
				}
				seen = true
				matches, provideErr := values.LayoutProvides(layout, qov)
				if provideErr != nil || !matches {
					provided = false
					return false
				}
				return true
			})
			return value, nil
		},
	)
	return err == nil && seen && provided
}

// existentialOuterWholeRowRoots declares the exact whole-row identity on both
// sides of an existential collision rename. The selected outer layout is the
// authority for the complete row type; retained source windows may use the
// same correlation for a narrower scalar or record and must not be rewritten.
func existentialOuterWholeRowRoots(
	outer plans.RecordQueryPlan,
	source, target values.CorrelationIdentifier,
) (values.QuantifiedObjectValue, values.QuantifiedObjectValue, error) {
	if outer == nil || source.IsZero() || target.IsZero() {
		return nil, nil, fmt.Errorf("existential whole-row translation requires plan and aliases")
	}
	layout, err := outer.ProvidedOutputLayout()
	if err != nil {
		return nil, nil, err
	}
	carrier := layout.Carrier()
	if carrier == nil {
		return nil, nil, fmt.Errorf("existential outer layout has no exact carrier")
	}
	declaration, err := values.NewQuantifiedObjectValue(source, carrier.FlowedType())
	if err != nil {
		return nil, nil, err
	}
	replacement, err := values.NewQuantifiedObjectValue(target, carrier.FlowedType())
	if err != nil {
		return nil, nil, err
	}
	return declaration, replacement, nil
}

// translateExistentialWholeRowPredicates moves only the complete outer-row
// declaration onto the fresh FlatMap binding. TranslateDeclaredEdgeRoot
// matches correlation AND exact type, so a retained UNNEST scalar such as
// X(INT) remains X while the stale pre-collision X(RECORD<...>) becomes the
// fresh whole-row QOV. Rebuilding is copy-on-write and leaves the logical
// predicate graph untouched.
func translateExistentialWholeRowPredicates(
	preds []predicates.QueryPredicate,
	declaration, replacement values.QuantifiedObjectValue,
) ([]predicates.QueryPredicate, error) {
	translated := make([]predicates.QueryPredicate, len(preds))
	for i, predicate := range preds {
		var err error
		translated[i], err = predicates.TransformEmbeddedValuesChecked(
			predicate,
			func(value values.Value) (values.Value, error) {
				return translateExistentialWholeRowValue(value, declaration, replacement)
			},
		)
		if err != nil {
			return nil, fmt.Errorf("existential predicate %d whole-row translation: %w", i, err)
		}
	}
	return translated, nil
}

// translateExistentialWholeRowPlanPredicates includes child scan comparisons:
// access matching may already have absorbed the existential WHERE predicate.
func translateExistentialWholeRowPlanPredicates(
	plan plans.RecordQueryPlan,
	declaration, replacement values.QuantifiedObjectValue,
) (plans.RecordQueryPlan, error) {
	transform := func(value values.Value) (values.Value, error) {
		return translateExistentialWholeRowValue(value, declaration, replacement)
	}
	translated, _, err := translateCorrelatedAccessPrograms(plan, transform, transform)
	return translated, err
}

func translateExistentialWholeRowValue(
	value values.Value,
	declaration, replacement values.QuantifiedObjectValue,
) (values.Value, error) {
	return values.TranslateDeclaredEdgeRoot(value, declaration, replacement)
}

// remapExistentialResultValue rebases an existential SelectExpression's result
// value so quantifier-alias references resolve against the FlatMap's source
// correlations (RFC-141). A projected ExistsValue references the existential
// QUANTIFIER alias (e.g. q$43); the FlatMap binds the inner row under the rule's
// inner source correlation. Mapping q1.alias→innerCorr (and q0.alias→outerCorr)
// makes the projected boolean resolve. When the aliases already coincide (the
// bare-outer-QOV WHERE-EXISTS result), the rebase is an identity.
func remapExistentialResultValue(
	rv values.Value,
	outerQAlias, outerCorr, innerQAlias, innerCorr values.CorrelationIdentifier,
) (values.Value, error) {
	if rv == nil {
		return nil, nil
	}
	pairs := make([]values.AliasPair, 0, 2)
	if outerQAlias != outerCorr {
		pairs = append(pairs, values.AliasPair{Source: outerQAlias, Target: outerCorr})
	}
	if innerQAlias != innerCorr {
		pairs = append(pairs, values.AliasPair{Source: innerQAlias, Target: innerCorr})
	}
	if len(pairs) == 0 {
		return rv, nil
	}
	am, err := values.NewAliasMap(pairs)
	if err != nil {
		return nil, err
	}
	return values.RebaseValueChecked(rv, am)
}

// planResultValue unwraps ROW-SHAPE-PRESERVING single-child wrappers
// (predicate filters, first-or-default, default-on-empty) to the first plan
// carrying a non-nil result value — the merged-row schema authority for the
// buried-leg rebase, independent of which wrappers the winner accrued. The
// unwrap is an explicit WHITELIST, not a generic GetInner walk: a
// schema-CHANGING plan with an inner (aggregation, projection) must terminate
// the walk — its inner's result value is NOT the authority for the rows this
// plan emits, and handing it to the rebase would lie about the row schema.
// Returns nil when no whitelisted plan carries one (bare scans: single-table
// rows, bare keys; the caller then fails closed on buried references).
func planResultValue(p plans.RecordQueryPlan) values.Value {
	for p != nil {
		if rvp, ok := p.(interface{ GetResultValue() values.Value }); ok {
			if rv := rvp.GetResultValue(); rv != nil {
				return rv
			}
		}
		switch w := p.(type) {
		case *plans.RecordQueryPredicatesFilterPlan:
			p = w.GetInner()
		case *plans.RecordQueryFirstOrDefaultPlan:
			p = w.GetInner()
		case *plans.RecordQueryDefaultOnEmptyPlan:
			p = w.GetInner()
		default:
			return nil
		}
	}
	return nil
}

// rebindExistentialCollisions resolves same-correlation/different-exact-type
// collisions between the FlatMap outer row and a retained UNNEST source.
//
// The rendered outer source alias can also name a retained UNNEST source
// inside the selected outer row. In that exact shape the two meanings must
// remain distinct: the FlatMap binds its complete outer row, while the inner
// predicate reads the scalar/AS+AT source window. Reusing VAL for both makes
// the whole-row QOV shadow the narrower exact VAL binding at runtime and also
// makes the ordinal rebase below mistake VAL.<field> for an already-rebased
// whole-row path. Mint an internal whole-row binding only when the selected
// output layout proves this same-correlation/different-exact-type collision.
func rebindExistentialCollisions(
	call *ExpressionRuleCall,
	outerLayoutPlan plans.RecordQueryPlan,
	outerCorr values.CorrelationIdentifier,
	regularPreds []predicates.QueryPredicate,
	innerPlan plans.RecordQueryPlan,
	innerExpr expressions.RelationalExpression,
) (
	originalOuterCorr values.CorrelationIdentifier,
	reboundOuterCorr values.CorrelationIdentifier,
	originalOuterRoot values.QuantifiedObjectValue,
	reboundOuterRoot values.QuantifiedObjectValue,
	outPreds []predicates.QueryPredicate,
	outInnerPlan plans.RecordQueryPlan,
	outInnerExpr expressions.RelationalExpression,
	err error,
) {
	originalOuterCorr = outerCorr
	reboundOuterCorr, err = collisionFreeExistentialOuterCorrelation(
		call, outerLayoutPlan, outerCorr,
	)
	if err != nil {
		return originalOuterCorr, reboundOuterCorr, nil, nil, nil, nil, nil, err
	}
	if reboundOuterCorr == originalOuterCorr {
		return originalOuterCorr, reboundOuterCorr, nil, nil, regularPreds, innerPlan, innerExpr, nil
	}
	originalOuterRoot, reboundOuterRoot, err = existentialOuterWholeRowRoots(
		outerLayoutPlan, originalOuterCorr, reboundOuterCorr,
	)
	if err != nil {
		return originalOuterCorr, reboundOuterCorr, nil, nil, nil, nil, nil, err
	}
	regularPreds, err = translateExistentialWholeRowPredicates(
		regularPreds, originalOuterRoot, reboundOuterRoot,
	)
	if err != nil {
		return originalOuterCorr, reboundOuterCorr, nil, nil, nil, nil, nil, err
	}
	innerPlan, err = translateExistentialWholeRowPlanPredicates(
		innerPlan, originalOuterRoot, reboundOuterRoot,
	)
	if err != nil {
		return originalOuterCorr, reboundOuterCorr, nil, nil, nil, nil, nil, err
	}
	// Keep the memo edge and the concrete plan in lockstep. The rewritten
	// filter is the executable existential child; retaining innerExpr here
	// would memoize the stale pre-collision predicate graph again.
	return originalOuterCorr, reboundOuterCorr, originalOuterRoot, reboundOuterRoot, regularPreds, innerPlan, innerPlan, nil
}

// normalizeExistentialProgramsForOuterLayout normalizes correlated existential
// programs against the selected outer layout.
//
// Normalize every correlated executable program against the exact selected
// outer layout before either the fast scan shortcut or the general
// compensation chain freezes it. A retained record element can carry a
// physical nominal name (ELEM) while SQL resolution produced RECORD with the
// same fields; leaving that phase-local name in the scan/predicate creates a
// third exact QOV which no runtime context can bind.
func normalizeExistentialProgramsForOuterLayout(
	outerLayoutPlan plans.RecordQueryPlan,
	outerCorr values.CorrelationIdentifier,
	regularPreds []predicates.QueryPredicate,
	innerPlan plans.RecordQueryPlan,
	innerExpr expressions.RelationalExpression,
	originalOuterRoot values.QuantifiedObjectValue,
	reboundOuterRoot values.QuantifiedObjectValue,
	resultValue values.Value,
) (
	outerLayout values.OrdinalLayout,
	physicalOuter values.QuantifiedObjectValue,
	outPreds []predicates.QueryPredicate,
	outInnerPlan plans.RecordQueryPlan,
	outInnerExpr expressions.RelationalExpression,
	outResultValue values.Value,
	outerLayoutDependent bool,
	err error,
) {
	outerLayout, err = outerLayoutPlan.ProvidedOutputLayout()
	if err != nil {
		return nil, nil, nil, nil, nil, nil, false, err
	}
	physicalOuter, err = values.NewPhysicalCarrierQOV(outerCorr, outerLayout)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, false, err
	}
	regularPreds, _, err = normalizeCorrelatedPredicatesForOuterLayout(
		regularPreds, outerCorr, physicalOuter, outerLayout,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, false, err
	}
	normalizedInner, innerChanged, err := normalizeCorrelatedScanComparisonPlanForOuterLayout(
		innerPlan, outerCorr, physicalOuter, outerLayout,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, false, err
	}
	if innerChanged {
		innerPlan = normalizedInner
		innerExpr = innerPlan
	}

	// The result was already moved from the Select quantifier aliases onto the
	// runtime source aliases before selected-layout reconstruction. Collision
	// handling now retargets only the complete outer-row declaration; a retained
	// same-spelled source stays on its authored correlation and is normalized to
	// the exact window below.
	if reboundOuterRoot != nil {
		resultValue, err = translateExistentialWholeRowValue(
			resultValue, originalOuterRoot, reboundOuterRoot,
		)
		if err != nil {
			return nil, nil, nil, nil, nil, nil, false, err
		}
	}
	resultValue, err = normalizeCorrelatedValueForOuterLayout(
		resultValue, outerCorr, physicalOuter, outerLayout,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, false, err
	}
	outerLayoutDependent = existentialProgramsRequireRetainedOuterLayout(
		regularPreds, innerPlan, outerLayout, resultValue,
	)
	return outerLayout, physicalOuter, regularPreds, innerPlan, innerExpr, resultValue, outerLayoutDependent, nil
}
