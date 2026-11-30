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
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// translateSingleSourceCorrelatedScalarJoin is the one lowering authority for a
// correlated scalar over a single-source outer, shared by SELECT-list and
// WHERE-comparison consumers. It materializes [outer columns..., scalar] with a
// LEFT join, preserving NULL-on-empty, and carries StrictSingle on the inner
// quantifier so a second row is SQLSTATE 21000. Consumers decide how to use and
// subsequently hide the scalar slot; neither is allowed to rebuild this join.
func (t *cascadesTranslator) translateSingleSourceCorrelatedScalarJoin(
	tc translateCtx,
	outerPlan logical.LogicalOperator,
	csq logical.CorrelatedScalarSubquery,
) (*expressions.SelectExpression, *values.RecordType, *values.RecordType) {
	outerRef := t.translateRef(tc, outerPlan)
	if outerRef == nil {
		return nil, nil, nil
	}
	outerAlias := sourceBinding(outerPlan)
	outerQ := t.namedQuantifier(outerAlias, outerRef)

	innerRef := t.translateCorrelatedScalarInner(tc, csq)
	if innerRef == nil {
		return nil, nil, nil
	}

	// The scalar join seed appends the full inner query's one exact output
	// slot after the outer columns. The inner has a fresh correlation distinct
	// from every source its query binds; its result title is carried verbatim
	// and never prefixed with that private identity. Consumers replace the
	// ScalarSubqueryValue by the known final ordinal, not by a joined label.
	// The outer metadata supplies the remaining columns; a missing exact row
	// is an unsupported boundary, never an opaque or name-keyed fallback.

	scalarCol := csq.ScalarCol
	outerCols := t.legColumns(tc, outerPlan)
	if outerCols == nil || outerAlias == "" || scalarCol == "" || csq.InnerAlias == "" {
		return nil, nil, nil
	}
	resultValue, innerLegCorr, ok := t.correlatedScalarOrdinalSeed(tc, outerPlan, outerAlias, scalarCol, innerRef)
	if !ok {
		return nil, nil, nil
	}

	// When the front end cannot prove that the scalar yields AT MOST ONE inner
	// row per outer row, it marks the inner quantifier strict-single so
	// ImplementNestedLoopJoinRule wraps it in a strict FirstOrDefault (a second
	// row → 21000). StrictSingle is false only when exact pagination caps a
	// multi-row-capable source to 0/1 rows, or when the source is intrinsically
	// <=1 (for example a non-grouped real aggregate, even with LIMIT >1).
	// The quantifier carries innerLegCorr — the ordinal seed's fresh unique id
	// (the sole surviving path; the name-model fallback has been retired).
	var innerQ expressions.Quantifier
	if csq.StrictSingle {
		innerQ = expressions.NamedForEachStrictSingleQuantifier(innerLegCorr, innerRef)
	} else {
		innerQ = expressions.NamedForEachQuantifier(innerLegCorr, innerRef)
	}

	joinSelect, err := expressions.NewSelectExpressionWithJoinType(
		resultValue,
		[]expressions.Quantifier{outerQ, innerQ},
		nil,
		[]string{outerAlias, innerLegCorr.Name()},
		expressions.JoinLeftOuter,
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated scalar join has no exact result row: %v", err))
		return nil, nil, nil
	}
	mergedType, outerType, ok := t.correlatedScalarSeedTypes(tc, outerPlan, resultValue)
	if !ok {
		return nil, nil, nil
	}
	return joinSelect, mergedType, outerType
}

// translateCorrelatedScalarInner translates the scalar subquery's inner plan,
// re-attaching a peeled LIMIT; nil is a decline.
func (t *cascadesTranslator) translateCorrelatedScalarInner(tc translateCtx, csq logical.CorrelatedScalarSubquery) *expressions.Reference {
	// Peel LogicalLimit off the inner plan and re-attach it explicitly here, so
	// the limit caps each per-outer-row evaluation of the correlated scalar
	// subquery. (translateOp now translates a LogicalLimit to a
	// LogicalLimitExpression at the inner's own position — RFC-128; for the
	// correlated case we instead bind it to the quantifier the join drives, so
	// we peel it before translating the inner.)
	innerPlan := csq.InnerPlan
	var innerLimit *logical.LogicalLimit
	if lim, ok := innerPlan.(*logical.LogicalLimit); ok {
		innerLimit = lim
		innerPlan = lim.Input
	}

	// The INNER roots a FRESH cluster: a correlated-scalar subquery is NEVER merged
	// into its parent select (like the EXISTS inner — SelectMergeRule only targets
	// ForEach quantifiers), so it gates on its OWN arity, not the outer's enclosure.
	// translateSubqueryRef is the same primitive the existential inner uses; routing
	// the scalar inner through it makes the two never-merged-subquery classes
	// consistent and removes the defer's outer/inner enclosure conflation.
	innerRef := t.translateSubqueryRef(tc, innerPlan)
	if innerRef == nil {
		return nil
	}

	// Wrap with LogicalLimitExpression if the inner plan had a LIMIT.
	if innerLimit != nil {
		innerAlias := sourceAlias(innerPlan)
		limitQ := t.namedQuantifier(innerAlias, innerRef)
		limitExpr, err := newLimitExprFromLogical(innerLimit, limitQ)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar LIMIT has no exact flowed row: %v", err))
			return nil
		}
		innerRef = expressions.InitialOf(limitExpr)
	}
	return innerRef
}

// correlatedScalarOrdinalSeed builds the ordinal seed result value and the
// inner leg's fresh correlation; ok is false when the outer did not ordinalize
// (a typed decline was recorded) or the inner row is not exact.
func (t *cascadesTranslator) correlatedScalarOrdinalSeed(
	tc translateCtx,
	outerPlan logical.LogicalOperator,
	outerAlias, scalarCol string,
	innerRef *expressions.Reference,
) (values.Value, values.CorrelationIdentifier, bool) {
	// Ordinalize the 2-leg seed when the OUTER is a SINGLE SOURCE
	// (clusterArity==1); the clustered-outer dispatch above already ordinalized
	// the gated multi-table outers. The name-model anchored fallback
	// has been retired, so this ordinal seed is the sole surviving
	// correlated-scalar seed; a decline (nil) loud-declines below.
	//
	// The former innerScalarIsRowColumn guard (shape 3) is GONE: a COMPUTED scalar
	// is MATERIALIZED by the full query's projection, so the scalar is present
	// in the inner row (plain
	// column, aggregate output, or projected computation) — the guard's "is the
	// scalar in the inner row" question is unconditionally yes. The single inner
	// leg reads ofOrdinal(inner, 0) regardless of whether the scalar is a stored
	// column or a computed expression.
	//
	// The former innerContainsJoin gate (shape 2) is GONE too: the ordinal
	// seed's inner leg is keyed by a FRESH unique correlation id, not the SQL
	// alias, so a JOIN-inner's own typed QOV(InnerAlias, N-field) can no longer
	// collide with the seed's 1-field inner leg at widenLegTypesFromPlan
	// (see scalarSubqueryOrdinalSeed).
	var resultValue values.Value
	var innerLegCorr values.CorrelationIdentifier
	if t.clusterArity(tc, outerPlan) == 1 {
		innerValue := innerRef.Get().GetResultValue()
		if innerValue == nil {
			return nil, values.CorrelationIdentifier{}, false
		}
		innerRow, ok := innerValue.Type().(*values.RecordType)
		if !ok || len(innerRow.Fields) != 1 {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"correlated scalar inner has no one-column flowed row"))
			return nil, values.CorrelationIdentifier{}, false
		}
		ordinalInnerCorr := values.UniqueCorrelationIdentifier()
		resultValue = t.scalarSubqueryOrdinalSeed(tc, outerAlias, outerPlan, innerRow.Fields, ordinalInnerCorr, scalarCol)
		if resultValue != nil {
			innerLegCorr = ordinalInnerCorr
		}
	}
	if resultValue == nil {
		t.declineCorrelatedScalarSeed(tc, outerPlan)
		return nil, values.CorrelationIdentifier{}, false
	}
	return resultValue, innerLegCorr, true
}

// declineCorrelatedScalarSeed records the loud decline for an outer that did not
// ordinalize, naming the gate's own reason.
func (t *cascadesTranslator) declineCorrelatedScalarSeed(tc translateCtx, outerPlan logical.LogicalOperator) {
	// The name-model NewScalarSubqueryAnchoredRecord
	// fallback is retired — a full-corpus census reached it from no SQL
	// query. A correlated scalar whose outer did not ordinalize declines
	// LOUDLY (correct-or-loud, never a silent name-model result). Probe the
	// gate ONCE for the diagnosis:
	//   - a GATED outer reaching here is a dispatch gap — its rows are
	//     POSITIONAL, so an anchored (alias-keyed) read would silent-NULL;
	//   - an UNGATED outer never had a correct anchored home either (the
	//     retired fallback resolved only single-source outers; every merged
	//     multi-source row it would have silent-NULLed). The gate's own
	//     Reason names the real ungated cause (dup-poisoned `FROM x,x`,
	//     lateral unnest, existential-ON, …) — none reachable from SQL today,
	//     but a loud decline with the accurate reason beats a hand-guessed one.
	if cj := peelToClusterJoin(outerPlan); cj != nil {
		d := t.ordinalWedgeGateDecide(tc.withInnerCluster(false), cj)
		if d.Gated {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar subquery: the gated outer cluster's ordinal dispatch declined (positional rows cannot take an anchored fallback)"))
		} else {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar subquery: the outer did not ordinalize (%s) — unclassifiable for the ordinal seed", d.Reason))
		}
	} else {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated scalar subquery: the single-source outer is not derivable for the ordinal seed"))
	}
}

// correlatedScalarSeedTypes validates the seed's record type against the outer
// schema plus one scalar slot.
func (t *cascadesTranslator) correlatedScalarSeedTypes(tc translateCtx, outerPlan logical.LogicalOperator, resultValue values.Value) (*values.RecordType, *values.RecordType, bool) {
	rc, ok := resultValue.(*values.RecordConstructorValue)
	if !ok {
		t.setTranslateErr(api.NewError(api.ErrCodeInternalError,
			"correlated scalar ordinal seed did not produce a record constructor"))
		return nil, nil, false
	}
	mergedType, ok := rc.Type().(*values.RecordType)
	if !ok {
		t.setTranslateErr(api.NewError(api.ErrCodeInternalError,
			"correlated scalar ordinal seed did not produce a record type"))
		return nil, nil, false
	}
	outerType := t.ordinalLegType(tc, outerPlan)
	if outerType == nil || len(mergedType.Fields) != len(outerType.Fields)+1 {
		t.setTranslateErr(api.NewError(api.ErrCodeInternalError,
			"correlated scalar ordinal seed output schema does not equal outer schema plus one scalar"))
		return nil, nil, false
	}
	return mergedType, outerType, true
}

func (t *cascadesTranslator) translateProjectWithCorrelatedScalar(tc translateCtx, p *logical.LogicalProject) expressions.RelationalExpression {
	csq := p.CorrelatedScalarSubqueries[0]

	// A MULTI-TABLE outer cluster dispatches to the
	// clustered-outer ordinal path first. decline=true is the CORRECT-or-LOUD
	// policy: a known non-rightmost correlation that did not ordinalize would
	// silently NULL (JOIN..ON / LEFT outers) or mis-plan (comma clusters) under
	// an anchored fallback — refuse to translate instead.
	if sel, decline := t.translateClusteredOuterScalar(tc, p, csq); sel != nil || decline {
		return sel
	}

	joinSelect, mergedType, outerType := t.translateSingleSourceCorrelatedScalarJoin(tc, p.Input, csq)
	if joinSelect == nil {
		return nil
	}
	joinRef := expressions.InitialOf(joinSelect)
	projQ := t.namedQuantifier("", joinRef)
	rowQOV, err := projQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated scalar projection has no exact materialized row: %v", err))
		return nil
	}

	projected := make([]values.Value, len(p.Projections))
	for i := range p.Projections {
		if i >= len(p.ProjectedValues) || p.ProjectedValues[i] == nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar projection slot %d has no resolved Value", i))
			return nil
		}
		replaced, replaceErr := replaceScalarSubqueryRef(
			p.ProjectedValues[i], csq, rowQOV, len(mergedType.Fields)-1)
		if replaceErr != nil {
			t.setTranslateErr(replaceErr)
			return nil
		}
		rebased, rebaseErr := rebaseCorrelatedScalarOuterValue(
			replaced, sourceBinding(p.Input), outerType, rowQOV)
		if rebaseErr != nil {
			t.setTranslateErr(rebaseErr)
			return nil
		}
		projected[i] = rebased
	}

	return t.exactProjectionForLogicalProject(projected, p, projQ)
}

// It binds to the seed row's LAST slot, which is where both correlated-scalar
// seeds put the scalar leg (scalarSubqueryOrdinalSeed and
// clusteredOuterOrdinalSeed each append it after every outer column).
//
// It used to render the inner correlation and the scalar column into the text
// `INNER.SCALARCOL` and leave a lazy carrier for the flat baker to match by
// name — a joined identifier minted from an identity that was already in hand,
// purely so a downstream reader could take it apart. The name is kept as the
// DISPLAY spelling; the ordinal is what reads the row.
func replaceScalarSubqueryRef(
	v values.Value,
	csq logical.CorrelatedScalarSubquery,
	rowQOV values.Value,
	slot int,
) (values.Value, error) {
	if _, ok := values.AsQuantifiedObjectValue(rowQOV); !ok {
		return nil, api.NewError(api.ErrCodeInternalError,
			"correlated scalar slot has no exact materialized-row owner")
	}
	var replaceErr error
	replaced := values.Replace(v, func(node values.Value) values.Value {
		if replaceErr != nil {
			return node
		}
		ssq, isSSQ := node.(*values.ScalarSubqueryValue)
		if !isSSQ || ssq.Alias != csq.Alias {
			return node
		}
		resolved, err := values.ResolveFieldOrdinals(rowQOV, []int{slot})
		if err != nil {
			replaceErr = api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar slot %d does not resolve against its materialized row: %v", slot, err)
			return node
		}
		if ssq.Type() == nil || resolved.Type() == nil || !ssq.Type().Equals(resolved.Type()) {
			replaceErr = api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar slot %d changes the scalar result type", slot)
			return node
		}
		return resolved
	})
	if replaceErr != nil {
		return nil, replaceErr
	}
	return replaced, nil
}

// fieldOntoCorrelatedScalarRow rebases one outer-source field onto the fresh
// materialized [outer..., scalar] row. The root ordinal changes to the merged
// row's slot while a structured-column suffix is preserved verbatim.
func fieldOntoCorrelatedScalarRow(
	fv values.FieldValue,
	rowQOV values.Value,
	ordinal int,
) (values.Value, error) {
	if fv == nil || fv.Path() == nil || fv.Path().Len() == 0 {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar outer field has no exact ordinal path")
	}
	ordinals := fv.Path().Ordinals()
	ordinals[0] = ordinal
	baked, err := values.ResolveFieldOrdinals(rowQOV, ordinals)
	if err != nil {
		return nil, err
	}
	if fv.ResultType() == nil || baked.Type() == nil || !fv.ResultType().Equals(baked.Type()) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar outer-field rebase changes the field type")
	}
	return baked, nil
}

func rebaseCorrelatedScalarOuterValue(
	v values.Value,
	outerAlias string,
	outerType *values.RecordType,
	rowQOV values.Value,
) (values.Value, error) {
	if v == nil || outerAlias == "" || outerType == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar projection has no exact outer-row contract")
	}
	row, ok := values.AsQuantifiedObjectValue(rowQOV)
	if !ok {
		return nil, api.NewError(api.ErrCodeInternalError,
			"correlated scalar projection has no exact materialized-row owner")
	}
	var rebaseErr error
	rebased := values.Replace(v, func(node values.Value) values.Value {
		if rebaseErr != nil {
			return node
		}
		fv, isField := values.AsFieldValue(node)
		if !isField {
			return node
		}
		owner, hasOwner := values.AsQuantifiedObjectValue(fv.ChildValue())
		if !hasOwner || !unicode15.EqualFold(owner.Correlation().Name(), outerAlias) {
			return node
		}
		ordinals := fv.Path().Ordinals()
		if len(ordinals) == 0 || ordinals[0] < 0 || ordinals[0] >= len(outerType.Fields) {
			rebaseErr = api.NewError(api.ErrCodeUnsupportedQuery,
				"correlated scalar projection outer field is outside the outer-row layout")
			return node
		}
		resolved, err := fieldOntoCorrelatedScalarRow(fv, rowQOV, ordinals[0])
		if err != nil {
			rebaseErr = api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar projection could not rebase an outer field: %v", err)
			return node
		}
		return resolved
	})
	if rebaseErr != nil {
		return nil, rebaseErr
	}
	for corr := range values.GetCorrelatedToOfValue(rebased) {
		if corr != row.Correlation() {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"correlated scalar projection retained unmaterialized correlation %s", corr.Name())
		}
	}
	return rebased, nil
}
