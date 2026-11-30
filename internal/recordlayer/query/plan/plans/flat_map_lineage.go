// Portions derived from FoundationDB Record Layer (RecordQueryFlatMapPlan.java,
// FlatMapPipelinedCursor.java, Quantifier.java, QuantifiedObjectValue.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package plans

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// flatMapBaseWithRetainedSources preserves an exact source which
// a selected child materializer has already packed into its current carrier.
// The ordinary retained-result layout sees only the FlatMap's direct leg
// bindings. In a chained/multiway shape, however, an earlier UNNEST source can
// be addressed through the selected outer child and copied into the new result
// without its original QOV appearing directly in that result program. This is
// true for both a scalar element and a record element retained as one output
// object. Losing either source makes an enclosing correlated EXISTS conflate
// the element alias with its complete outer-row binding.
//
// The proof crosses both selected producer boundaries, copy-on-write:
//
//	child WindowSource -> exact child carrier -> FlatMap leg binding
//	  -> unique FlatMap result slot
//
// Only a one-slot output path with the source's exact type is published. A
// null-supplying FlatMap leg and a source which is itself null-supplying both
// decline: this constructor does not synthesize or transport match-presence
// state. Exploratory quantifiers have no selected child and keep the ordinary
// base layout.
func flatMapBaseWithRetainedSources(
	base PlanExprBase,
	outerQ, innerQ expressions.Quantifier,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	nullSupplying []values.QuantifiedObjectValue,
	nullSupplyingOuter, nullSupplyingInner bool,
) (PlanExprBase, error) {
	baseLayout, err := base.ProvidedOutputLayout()
	if err != nil {
		return PlanExprBase{}, err
	}
	legs := []flatMapSelectedLeg{
		{quantifier: outerQ, alias: outerAlias, nullSupplying: nullSupplyingOuter},
		{quantifier: innerQ, alias: innerAlias, nullSupplying: nullSupplyingInner},
	}
	directSelectedRecord, err := flatMapDirectSelectedRecord(resultValue, legs)
	if err != nil {
		return PlanExprBase{}, err
	}
	additional, err := flatMapChildRetainedSources(resultValue, baseLayout, legs)
	if err != nil {
		return PlanExprBase{}, err
	}
	var directResultLayout values.OrdinalLayout
	if _, identityResult := values.AsQuantifiedObjectValue(resultValue); !identityResult &&
		(len(additional) != 0 || directSelectedRecord) {
		directResultLayout, additional, err = flatMapDirectResultLayout(resultValue, nullSupplying, additional)
		if err != nil {
			return PlanExprBase{}, err
		}
	}
	if len(additional) == 0 && !directSelectedRecord {
		if directResultLayout != nil && len(directResultLayout.WindowSources()) != 0 {
			return newPlanExprBaseForProvidedLayout(
				"RecordQueryFlatMapPlan", resultValue, directResultLayout,
			)
		}
		return base, nil
	}
	layout, err := flatMapRetainedSourceLayout(resultValue, baseLayout, nullSupplying, additional)
	if err != nil {
		return PlanExprBase{}, err
	}
	return newPlanExprBaseForProvidedLayout(
		"RecordQueryFlatMapPlan", resultValue, layout,
	)
}

// flatMapSelectedLeg is one direct leg of a FlatMap with its binding alias.
type flatMapSelectedLeg struct {
	quantifier    expressions.Quantifier
	alias         values.CorrelationIdentifier
	nullSupplying bool
}

// flatMapDirectSelectedRecord reports whether a selected leg retains a
// record-valued source directly as one RC output slot.
func flatMapDirectSelectedRecord(resultValue values.Value, legs []flatMapSelectedLeg) (bool, error) {
	// A record-valued UNNEST can be retained directly as one RC output slot.
	// That is already a complete object proof; unlike a scalar ordinal seed it
	// does not necessarily make newPlanExprBaseForRetainedResult choose the
	// retained-layout factory. Remember the exact selected leg here so the
	// no-additional-source path below still publishes that direct object window.
	// Exploratory edges, null-supplying legs, and logical/physical type drift do
	// not qualify.
	directSelectedRecord := false
	if rc, isRC := resultValue.(*values.RecordConstructorValue); isRC && rc != nil {
		for _, field := range rc.Fields {
			source, isSource := values.AsQuantifiedObjectValue(field.Value)
			if !isSource {
				continue
			}
			// Never nil once isSource holds; see TestAcceptedQuantifiersAlwaysStateARow.
			if values.FlowedExactType(source).Code() != values.TypeCodeRecord {
				continue
			}
			for _, leg := range legs {
				if leg.nullSupplying || leg.alias != source.Correlation() ||
					selectedPlanFromQuantifier(leg.quantifier) == nil {
					continue
				}
				selectedSource, sourceErr := leg.quantifier.RequireFlowedObjectValue()
				if sourceErr != nil {
					return false, fmt.Errorf(
						"RecordQueryFlatMapPlan retained direct source: %w", sourceErr,
					)
				}
				if samePlanExactType(selectedSource.FlowedType(), source.FlowedType()) {
					directSelectedRecord = true
				}
			}
		}
	}
	return directSelectedRecord, nil
}

// flatMapChildRetainedSources collects the exact sources a selected child
// already packed into its carrier, expressed as one-slot output windows.
func flatMapChildRetainedSources(
	resultValue values.Value,
	baseLayout values.OrdinalLayout,
	legs []flatMapSelectedLeg,
) ([]values.OrdinalOutputSource, error) {
	// Hoisted out of the leg loop: the set is a property of the result program,
	// which does not change per leg.
	ownedByResult := producerOwnedCorrelations(resultValue)
	var additional []values.OrdinalOutputSource
	for _, leg := range legs {
		if leg.alias.IsZero() || leg.nullSupplying {
			continue
		}
		child := selectedPlanFromQuantifier(leg.quantifier)
		if child == nil {
			continue
		}
		childLayout, layoutErr := child.ProvidedOutputLayout()
		if layoutErr != nil {
			// Retained-source propagation is an optional proof layered on top of
			// ordinary FlatMap construction. Diagnostic/legacy physical fixtures
			// can deliberately carry a selected child whose plan base cannot state
			// an ordinal layout; such a child supplied no source authority before
			// this helper existed and must keep the ordinary base rather than make
			// the enclosing FlatMap newly unconstructable.
			continue
		}
		materializer, ok := descendantValueMaterializer(child)
		if !ok {
			continue
		}
		for _, source := range childLayout.WindowSources() {
			if values.FlowedExactType(source) == nil {
				continue
			}
			childNullSupplying, nullErr := values.LayoutWindowNullSupplying(childLayout, source)
			if nullErr != nil {
				return nil, fmt.Errorf(
					"RecordQueryFlatMapPlan retained source presence: %w", nullErr,
				)
			}
			if childNullSupplying {
				continue
			}
			childValue, reanchorErr := materializer.reanchorInputValueToOutput(source)
			if reanchorErr != nil || !valueReferencesExactQOV(childValue, childLayout.Carrier()) {
				continue
			}
			legBinding, bindingErr := values.NewQuantifiedObjectValue(
				leg.alias, values.PhysicalCarrierType(childLayout),
			)
			if bindingErr != nil {
				return nil, bindingErr
			}
			childValue, reanchorErr = values.TranslatePhaseRoot(
				childValue, childLayout.Carrier(), legBinding,
			)
			if reanchorErr != nil {
				return nil, fmt.Errorf(
					"RecordQueryFlatMapPlan retained source leg binding: %w", reanchorErr,
				)
			}
			var outputValue values.Value
			if resultRoot, identityResult := values.AsQuantifiedObjectValue(resultValue); identityResult {
				// A bare QOV result is an explicit identity edge, not a
				// RecordConstructor producer. The producer bridge has no fields to
				// inspect in that case and correctly leaves childValue on
				// the declared FlatMap binding. Translate that exact declaration to
				// the admitted output carrier directly so retained scalar windows
				// survive an identity existential wrapper. Correlation + exact type
				// admission prevents a same-spelled scalar source from being
				// rewritten as the whole row.
				outputValue, reanchorErr = values.TranslateDeclaredEdgeRoot(
					childValue, resultRoot, baseLayout.Carrier(),
				)
			} else {
				outputValue, reanchorErr = values.ReanchorOwnedValueThroughProducer(
					childValue, resultValue, baseLayout.Carrier(), ownedByResult,
				)
			}
			if reanchorErr != nil {
				return nil, fmt.Errorf(
					"RecordQueryFlatMapPlan retained source output: %w", reanchorErr,
				)
			}
			field, isField := values.AsFieldValue(outputValue)
			if !isField || field.ChildValue() != baseLayout.Carrier() ||
				field.Path() == nil || field.Path().Len() != 1 ||
				!samePlanExactType(field.ResultType(), source.FlowedType()) {
				continue
			}
			additional = append(additional, values.OrdinalOutputSource{
				Source: source, ObjectPath: field.Path().Ordinals(),
			})
		}
	}
	return additional, nil
}

// flatMapDirectResultLayout discovers the direct result-program windows and
// drops the child-proven candidates that collide with them.
func flatMapDirectResultLayout(
	resultValue values.Value,
	nullSupplying []values.QuantifiedObjectValue,
	additional []values.OrdinalOutputSource,
) (values.OrdinalLayout, []values.OrdinalOutputSource, error) {
	// Direct result-program windows are the nearest producer authority. An
	// optional child-proven source with the same correlation cannot be added
	// to the same OrdinalLayout: layouts deliberately identify windows by
	// exact correlation and reject two different object types under one name.
	// Keep the direct window in that case. Existential lowering can still
	// separate a whole-row/retained-source collision before constructing its
	// identity FlatMap; a materializing RC cannot publish both objects itself.
	//
	// Discover direct windows through the values-owned factory after candidate
	// collection. The ordinary base may be an identity layout when the RC has
	// no baked ordinal, and a top-level field-mode source would otherwise be
	// invisible until the final factory call where it conflicts too late.
	directLayout, directErr := values.NewFlatOrdinalLayoutForRetainedResult(
		resultValue, nullSupplying,
	)
	if directErr != nil {
		return nil, nil, fmt.Errorf(
			"RecordQueryFlatMapPlan direct retained-source layout: %w", directErr,
		)
	}
	directResultCorrelations := make(map[values.CorrelationIdentifier]struct{})
	for _, source := range directLayout.WindowSources() {
		if source != nil && !source.Correlation().IsZero() {
			directResultCorrelations[source.Correlation()] = struct{}{}
		}
	}
	filtered := additional[:0]
	for _, candidate := range additional {
		if _, direct := directResultCorrelations[candidate.Source.Correlation()]; direct {
			continue
		}
		filtered = append(filtered, candidate)
	}
	additional = filtered
	return directLayout, additional, nil
}

// flatMapRetainedSourceLayout builds the output layout publishing the retained
// source windows.
func flatMapRetainedSourceLayout(
	resultValue values.Value,
	baseLayout values.OrdinalLayout,
	nullSupplying []values.QuantifiedObjectValue,
	additional []values.OrdinalOutputSource,
) (values.OrdinalLayout, error) {
	var layout values.OrdinalLayout
	var err error
	if _, identityResult := values.AsQuantifiedObjectValue(resultValue); identityResult {
		// A bare record-QOV result uses the ordinary identity carrier rather than
		// a RecordConstructorValue. Preserve that carrier and add only the
		// producer-proven one-slot windows. The generic retained-result factory
		// intentionally requires a record constructor because it discovers
		// sources by inspecting output fields; here every source and ObjectPath
		// has already crossed the selected child and exact declared-edge proofs
		// above.
		if len(baseLayout.WindowSources()) != 0 {
			return nil, fmt.Errorf(
				"RecordQueryFlatMapPlan retained identity layout already publishes source windows",
			)
		}
		recordType, isRecord := values.PhysicalCarrierType(baseLayout).(*values.RecordType)
		if !isRecord || recordType == nil {
			return nil, fmt.Errorf(
				"RecordQueryFlatMapPlan retained identity result is not an exact record",
			)
		}
		var tiles []values.OrdinalTileSpec
		if width := len(recordType.Fields); width > 0 {
			tiles = []values.OrdinalTileSpec{{
				Start: 0,
				Width: width,
				Kind:  values.OrdinalTileFlat,
			}}
		}
		windows := make([]values.OrdinalWindowSpec, len(additional))
		for i := range additional {
			windows[i] = values.OrdinalWindowSpec{
				Source:        additional[i].Source,
				ObjectPath:    append([]int(nil), additional[i].ObjectPath...),
				NullSupplying: additional[i].NullSupplying,
			}
		}
		layout, err = values.NewOrdinalLayout(baseLayout.Carrier(), tiles, windows)
	} else {
		layout, err = values.NewFlatOrdinalLayoutForRetainedResultWithSources(
			resultValue, nullSupplying, additional,
		)
	}
	if err != nil {
		return nil, fmt.Errorf(
			"RecordQueryFlatMapPlan retained source output layout: %w", err,
		)
	}
	return layout, nil
}

// reanchorInputValueToOutput exposes the FlatMap's retained result program as
// the exact lineage from its leg bindings to its produced row. A FlatMap with
// an RC result is a row producer just like a materializing sort's input: after
// the cursor evaluates that RC, parents must address the resulting current row,
// not re-evaluate an old leg-relative field against whichever binding happens
// to share its ordinal.
func (p *RecordQueryFlatMapPlan) reanchorInputValueToOutput(value values.Value) (values.Value, error) {
	layout, err := p.ProvidedOutputLayout()
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan output layout: %w", err)
	}
	outer := p.GetOuter()
	inner := p.GetInner()
	reanchored, err := p.normalizeLegSourceNames(value, outer, inner)
	if err != nil {
		return nil, err
	}
	traverseOuter, traverseInner, err := p.legTraversal(reanchored, outer, inner)
	if err != nil {
		return nil, err
	}
	if traverseOuter {
		if outer != nil {
			reanchored, traverseInner, err = p.reanchorThroughOuter(reanchored, outer, inner, traverseInner)
			if err != nil {
				return nil, err
			}
		}
	}
	// The inner can itself be a positional producer. Multiway join lowering
	// commonly chooses exactly this orientation: an outer scan and an inner
	// FlatMap whose result retains two nested whole-object legs. A parent
	// aggregate can still read either buried inner leg (P.PRICE, I.QTY).
	// Crossing only the outer lineage leaves both roots behind, and the upper
	// flattened RC can no longer recover which nested inner slot supplied
	// them. Normalize through the inner producer before matching the upper
	// result program. Values owned by the outer leg are preserved fail-closed
	// by the inner materializer.
	if traverseInner {
		reanchored, err = p.reanchorThroughInner(reanchored, inner)
		if err != nil {
			return nil, err
		}
	}
	reanchored, err = values.ReanchorOwnedValueThroughProducer(
		reanchored, p.resultValue, layout.Carrier(),
		producerOwnedCorrelations(p.resultValue),
	)
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan result lineage: %w", err)
	}
	reanchored, err = values.ReanchorValueForLayout(
		reanchored, layout.Carrier(), layout,
	)
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan output carrier: %w", err)
	}
	return reanchored, nil
}

// normalizeLegSourceNames normalizes the value at each declared leg alias.
func (p *RecordQueryFlatMapPlan) normalizeLegSourceNames(
	value values.Value,
	outer, inner RecordQueryPlan,
) (values.Value, error) {
	var err error
	reanchored := value
	// A logical table source can retain its nominal record name (T1) while the
	// selected physical source window is the same exact row with an anonymous
	// top-level name. Normalize at the FlatMap's declared leg alias before
	// traversing either producer. Keeping the alias here is load-bearing: the
	// nested producer result uses it to distinguish T1.N.SK from another leg's
	// namesake field. The ordinary name-only bridge stays fail-closed for narrower
	// windows and all structural/nullability drift.
	if p.outerAlias != (values.CorrelationIdentifier{}) && outer != nil {
		outerLayout, layoutErr := outer.ProvidedOutputLayout()
		if layoutErr != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan outer layout: %w", layoutErr)
		}
		reanchored, err = values.TranslateLogicalSourceNameNormalizationToCorrelation(
			reanchored, p.outerAlias, values.PhysicalCarrierType(outerLayout),
		)
		if err != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan outer source normalization: %w", err)
		}
	}
	if p.innerAlias != (values.CorrelationIdentifier{}) && inner != nil {
		innerLayout, layoutErr := inner.ProvidedOutputLayout()
		if layoutErr != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan inner layout: %w", layoutErr)
		}
		reanchored, err = values.TranslateLogicalSourceNameNormalizationToCorrelation(
			reanchored, p.innerAlias, values.PhysicalCarrierType(innerLayout),
		)
		if err != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan inner source normalization: %w", err)
		}
	}
	return reanchored, nil
}

// legTraversal decides which legs' lineage the value may cross.
func (p *RecordQueryFlatMapPlan) legTraversal(
	reanchored values.Value,
	outer, inner RecordQueryPlan,
) (traverseOuter, traverseInner bool, err error) {
	// A chained FlatMap's outer may itself be a positional merge. Its exact
	// layout retains the buried leg identities as whole-object windows; map
	// those before matching the upper FlatMap's flattened result fields. The
	// ordering is load-bearing: matching S.NAME directly against the upper RC
	// sees R.NAME as the only one-step NAME and would use the generic unique-name
	// fallback before S's nested ownership is recovered.
	//
	_, currentRooted := values.GetCorrelatedToOfValue(reanchored)[values.CurrentCorrelation()]
	traverseOuter = !currentRooted
	traverseInner = !currentRooted
	if !currentRooted {
		correlations := values.GetCorrelatedToOfValue(reanchored)
		ownedByOuter := correlationsReadChildLineage(correlations, outer, p.outerAlias)
		ownedByInner := correlationsReadChildLineage(correlations, inner, p.innerAlias)
		// A declared FlatMap binding is direct lineage authority. Do not send an
		// inner-owned value through the outer producer (or vice versa): a projection
		// on the wrong leg can have a uniquely named field and would otherwise claim
		// it through the producer bridge's unique-slot match. That match now runs
		// only for roots the producer OWNS, so this guard is no longer the sole
		// thing standing between a wrong-leg projection and a same-named slot — it
		// is what keeps the value from being offered to the wrong lineage at all.
		// Values owned by both legs still traverse both; a buried descendant that
		// names neither direct binding also probes both so a nested producer can
		// recover its source window.
		if ownedByOuter != ownedByInner {
			traverseOuter = ownedByOuter
			traverseInner = ownedByInner
		}
	}
	// Reserved current names a physical row phase, not every current-shaped
	// row in the subtree. A parent Value can legitimately arrive on one exact
	// child carrier (for example the two-column outer projection of a four-column
	// FlatMap). Cross only that matching child's lineage; another current-rooted
	// leg with overlapping field names is not authority to rewrite it. The
	// FlatMap result producer below then maps the child-current field onto this
	// producer's current carrier.
	if currentRooted {
		if outer != nil {
			outerLayout, layoutErr := outer.ProvidedOutputLayout()
			if layoutErr != nil {
				return false, false, fmt.Errorf("RecordQueryFlatMapPlan outer layout: %w", layoutErr)
			}
			traverseOuter = valueReferencesExactQOV(reanchored, outerLayout.Carrier())
		}
		if inner != nil {
			innerLayout, layoutErr := inner.ProvidedOutputLayout()
			if layoutErr != nil {
				return false, false, fmt.Errorf("RecordQueryFlatMapPlan inner layout: %w", layoutErr)
			}
			traverseInner = valueReferencesExactQOV(reanchored, innerLayout.Carrier())
		}
	}
	return traverseOuter, traverseInner, nil
}

// reanchorThroughOuter crosses the outer leg's lineage; the crossing can
// answer the value, which re-decides whether the inner leg is traversed.
func (p *RecordQueryFlatMapPlan) reanchorThroughOuter(
	reanchored values.Value,
	outer, inner RecordQueryPlan,
	traverseInner bool,
) (values.Value, bool, error) {
	var err error
	if outerMaterializer, ok := descendantValueMaterializer(outer); ok {
		reanchored, err = outerMaterializer.reanchorInputValueToOutput(reanchored)
		if _, materializesResult := p.resultValue.(*values.RecordConstructorValue); err == nil && materializesResult {
			reanchored, err = translateFlatMapChildOutputToBinding(
				reanchored, outer, p.outerAlias,
			)
		}
	} else {
		outerLayout, layoutErr := outer.ProvidedOutputLayout()
		if layoutErr != nil {
			return nil, false, fmt.Errorf("RecordQueryFlatMapPlan outer layout: %w", layoutErr)
		}
		// A non-materializing join still publishes a retained result
		// program that maps its named source windows to output ordinals.
		// Normalize through that producer before asking the layout to bind
		// the result. The layout is exact and deliberately rejects a
		// logical anonymous O row against its named ORDERS source window;
		// the producer RC is the checked authority that proves O.ID is
		// output ordinal 0. Without this step an identity FlatMap and a
		// materializing sort discard O's source window while a parent keeps
		// the now-unbindable O root.
		// The ownership set comes from the CHILD's result program, which is
		// the producer here. This FlatMap's own outer edge is deliberately
		// not in it: that edge denotes the child's finished OUTPUT row, and
		// crossing it is translateFlatMapChildOutputToBinding's job below.
		reanchored, err = values.ReanchorOwnedValueThroughProducer(
			reanchored, outer.GetResultValue(), outerLayout.Carrier(),
			producerOwnedCorrelations(outer.GetResultValue()),
		)
		if err != nil {
			return nil, false, fmt.Errorf("RecordQueryFlatMapPlan outer producer lineage: %w", err)
		}
		reanchored, err = values.ReanchorValueForLayout(
			reanchored, outerLayout.Carrier(), outerLayout,
		)
		// Both lineage branches end on the CHILD's private current
		// carrier, so both owe the same crossing back to the binding the
		// result program addresses that row through. Only the
		// materializer branch used to pay it, and the omission is
		// invisible until the two legs have the SAME exact row: the
		// child-current field then name-matches BOTH legs' slots in the
		// result RC, the producer bridge declines rather than guess, and
		// the value arrives at the output layout still rooted on a
		// one-leg row it cannot address. Measured on
		// `SELECT x.id FROM (SELECT id FROM t) x JOIN (SELECT id FROM t) y
		// ON x.id = y.id`: root RECORD(ID) against target RECORD(ID,ID).
		if _, materializesResult := p.resultValue.(*values.RecordConstructorValue); err == nil && materializesResult {
			reanchored, err = translateFlatMapChildOutputToBinding(
				reanchored, outer, p.outerAlias,
			)
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("RecordQueryFlatMapPlan outer lineage: %w", err)
	}
	// traverseInner was decided BEFORE this crossing, against the value
	// as it arrived. The crossing can re-root it onto the outer leg's
	// own row, and a value that now names only that row has been
	// ANSWERED — handing it to the inner leg's lineage asks that
	// materializer to map a foreign current row, which is a hard error
	// rather than a decline:
	//
	//   RecordQueryFlatMapPlan inner lineage: ... reanchor.field:
	//   current root and target have different exact types:
	//   root RECORD(ID,COL1,ID,COL1), target RECORD(ID,T1_ID,ID,T2_ID)
	//
	// on `SELECT t1.id FROM t1 JOIN t1 AS x ON x.id = t1.id
	//     WHERE EXISTS (SELECT 1 FROM t2, t3 WHERE t2.t1_id = t1.id)`,
	// where the outer join's row was offered to the EXISTS leg's join.
	// Re-ask the question the value can now answer. A value that names
	// the inner leg too still traverses both, and one the outer leg
	// could not claim is untouched here and still traverses the inner.
	if traverseInner && inner != nil && valueAnsweredByChild(reanchored, outer, p.outerAlias) {
		answeredByInner, innerErr := valueNamesChild(reanchored, inner, p.innerAlias)
		if innerErr != nil {
			return nil, false, fmt.Errorf("RecordQueryFlatMapPlan inner layout: %w", innerErr)
		}
		traverseInner = answeredByInner ||
			correlationsReadChildLineage(values.GetCorrelatedToOfValue(reanchored), inner, p.innerAlias)
	}
	return reanchored, traverseInner, nil
}

// reanchorThroughInner crosses the inner leg's lineage when it is a
// positional producer.
func (p *RecordQueryFlatMapPlan) reanchorThroughInner(
	reanchored values.Value,
	inner RecordQueryPlan,
) (values.Value, error) {
	var err error
	if innerMaterializer, ok := descendantValueMaterializer(inner); ok {
		reanchored, err = innerMaterializer.reanchorInputValueToOutput(reanchored)
		if _, materializesResult := p.resultValue.(*values.RecordConstructorValue); err == nil && materializesResult {
			reanchored, err = translateFlatMapChildOutputToBinding(
				reanchored, inner, p.innerAlias,
			)
		}
		if err != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan inner lineage: %w", err)
		}
	}
	return reanchored, nil
}

// translateFlatMapChildOutputToBinding crosses the exact boundary between a
// selected child materializer and the binding under which the FlatMap evaluates
// that child. A nested materializer returns a Value rooted at its private
// current carrier; the FlatMap result program addresses the same row through
// outerAlias/innerAlias. TranslatePhaseRoot is pointer-exact, so a foreign or
// merely same-shaped current row is left untouched for the final layout check.
func translateFlatMapChildOutputToBinding(
	value values.Value,
	child RecordQueryPlan,
	bindingAlias values.CorrelationIdentifier,
) (values.Value, error) {
	if value == nil || child == nil || bindingAlias.IsZero() {
		return value, nil
	}
	layout, err := child.ProvidedOutputLayout()
	if err != nil {
		return nil, err
	}
	binding, err := values.NewQuantifiedObjectValue(
		bindingAlias, values.PhysicalCarrierType(layout),
	)
	if err != nil {
		return nil, err
	}
	return values.TranslatePhaseRoot(value, layout.Carrier(), binding)
}

// valueNamesChild reports whether value addresses child's row at all — either
// through the alias the FlatMap binds that leg under, or through the exact
// carrier the child publishes. Both spellings occur: a value arrives on the
// binding alias and leaves a lineage crossing on the carrier.
func valueNamesChild(
	value values.Value,
	child RecordQueryPlan,
	bindingAlias values.CorrelationIdentifier,
) (bool, error) {
	if value == nil || child == nil {
		return false, nil
	}
	if !bindingAlias.IsZero() {
		if _, named := values.GetCorrelatedToOfValue(value)[bindingAlias]; named {
			return true, nil
		}
	}
	layout, err := child.ProvidedOutputLayout()
	if err != nil {
		return false, err
	}
	return valueReferencesExactQOV(value, layout.Carrier()), nil
}

// correlationsReadChildLineage reports whether correlations name child's
// binding or a source retained inside child's selected materializer chain. A
// leg buried under the binding is read without ever naming the binding, so the
// binding alone cannot decide which lineage a value belongs to.
func correlationsReadChildLineage(
	correlations map[values.CorrelationIdentifier]struct{},
	child RecordQueryPlan,
	bindingAlias values.CorrelationIdentifier,
) bool {
	if !bindingAlias.IsZero() {
		if _, named := correlations[bindingAlias]; named {
			return true
		}
	}
	if child == nil {
		return false
	}
	buried := make(map[values.CorrelationIdentifier]struct{})
	addSelectedMaterializerRetainedCorrelations(child, buried)
	for correlation := range correlations {
		if _, ok := buried[correlation]; ok {
			return true
		}
	}
	return false
}

// valueAnsweredByChild reports whether value is now expressed on child's own
// row. A layout error is answered as "no": this is a narrowing question asked
// after a crossing already succeeded, and a child that cannot state a layout
// simply did not claim the value.
func valueAnsweredByChild(
	value values.Value,
	child RecordQueryPlan,
	bindingAlias values.CorrelationIdentifier,
) bool {
	named, err := valueNamesChild(value, child, bindingAlias)
	return err == nil && named
}

// valueReferencesExactQOV reports whether value is rooted in the exact QOV
// handle published by one selected child. Correlation and structural type are
// insufficient here: both FlatMap legs can be reserved-current rows with the
// same column names, while only one owns the incoming physical phase.
func valueReferencesExactQOV(value values.Value, target values.QuantifiedObjectValue) bool {
	if value == nil || target == nil {
		return false
	}
	if root, ok := values.AsQuantifiedObjectValue(value); ok && root == target {
		return true
	}
	if field, ok := values.AsFieldValue(value); ok {
		if root, rootOK := values.AsQuantifiedObjectValue(field.ChildValue()); rootOK && root == target {
			return true
		}
	}
	for _, child := range value.Children() {
		if valueReferencesExactQOV(child, target) {
			return true
		}
	}
	return false
}
