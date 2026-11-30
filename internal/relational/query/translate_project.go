// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// validateExactAggregateProjectContract checks the logical, producer-owned
// SELECT-output contract before translateProject can take any early-return
// path. Physical GroupBy output names and width are checked only after the
// input has translated; this part deliberately needs no physical expression.
func validateExactAggregateProjectContract(p *logical.LogicalProject) (*logical.LogicalAggregate, error) {
	if p.AggregateOutputOrdinals == nil {
		return nil, nil
	}
	agg := logicalAggregateUnder(p.Input)
	if agg == nil || len(p.AggregateOutputOrdinals) != len(p.Projections) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate projection has an incomplete output-slot layout")
	}
	if len(agg.OutputSlots) != len(p.Projections) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate projection does not cover the aggregate SELECT output contract")
	}
	nativeWidth := len(agg.GroupKeys) + len(agg.Calls)
	for i, ordinal := range p.AggregateOutputOrdinals {
		computed := i < len(p.IsComputed) && p.IsComputed[i]
		if agg.OutputSlots[i].SelectOrdinal != i+1 ||
			agg.OutputSlots[i].NativeOrdinal != ordinal ||
			(computed != (ordinal == -1)) {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"post-aggregate projection disagrees with the aggregate SELECT output contract")
		}
		if ordinal < -1 || ordinal >= nativeWidth {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"post-aggregate projection contains an invalid native output ordinal")
		}
	}
	return agg, nil
}

func (t *cascadesTranslator) translateProject(tc translateCtx, p *logical.LogicalProject) expressions.RelationalExpression {
	// Validate the exact aggregate boundary before any fold, correlated-scalar
	// dispatch, or input translation can return. Malformed logical contracts
	// are never eligible for another translation path.
	exactAggregateLayout := p.AggregateOutputOrdinals != nil
	exactAggregate, contractErr := validateExactAggregateProjectContract(p)
	if contractErr != nil {
		t.setTranslateErr(contractErr)
		return nil
	}
	// The correlated-scalar lowering is a separate projection authority and
	// returns before the physical GroupBy row is available here. Until it can
	// consume and prove this exact aggregate contract itself, reject the
	// composition rather than bypass native-slot canonicalization.
	if exactAggregateLayout && len(p.CorrelatedScalarSubqueries) > 0 {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a post-aggregate projection with a correlated scalar subquery is not yet supported"))
		return nil
	}

	// Collect scalar subquery plans from projections. This MUST run for every
	// projection — including the RFC-141 projected-EXISTS fold below — because
	// a SELECT can mix a projected EXISTS with an (uncorrelated) scalar
	// subquery, e.g. `SELECT id, EXISTS(...), (SELECT MAX(id) FROM t2) FROM t1`.
	// The scalar subquery's plan is pre-evaluated by the executor and bound by
	// alias; skipping this collection (as the early-return fold path used to)
	// left the scalar column unbound → it came back NULL.
	for _, ssq := range p.ScalarSubqueries {
		t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{
			Alias: ssq.Alias,
			Plan:  ssq.Plan,
		})
	}

	// Two independently-carried correlated scalars would require nesting two
	// LEFT-scalar boxes while preserving both private slots and cardinality
	// barriers. That composition is not implemented. Reject before translating
	// either carrier; do not depend on clusterArity becoming poison only after
	// the first box happens to be translated.
	if len(p.CorrelatedScalarSubqueries) > 0 &&
		findCorrelatedScalarFilterUnderUnaryChain(p.Input) != nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar subqueries in both SELECT and WHERE are not yet supported"))
		return nil
	}

	if sel, handled := t.translateProjectExistsFold(tc, p); handled {
		return sel
	}

	if len(p.CorrelatedScalarSubqueries) > 1 {
		return nil
	}
	if len(p.CorrelatedScalarSubqueries) == 1 {
		return t.translateProjectWithCorrelatedScalar(tc, p)
	}

	innerRef := t.translateRef(tc, p.Input)
	if innerRef == nil {
		return nil
	}
	projectionQ := t.namedQuantifier(sourceBinding(p.Input), innerRef)
	projectionInput, flowedErr := projectionQ.RequireFlowedObjectValue()
	if flowedErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"projection input has no exact flowed object type: %v", flowedErr))
		return nil
	}
	if p.InputOrdinals != nil {
		if exactAggregateLayout || len(p.InputOrdinals) != len(p.Projections) {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"projection has a malformed positional input contract"))
			return nil
		}
	}
	projected, ok := t.resolveProjectedValues(p, projectionInput, exactAggregateLayout)
	if !ok {
		return nil
	}
	if logicalDerivedProjectionInput(p.Input) && !t.normalizeDerivedProjectionInput(p, projected, projectionInput) {
		return nil
	}
	if exactAggregateLayout && !t.bindPostAggregateProjection(p, exactAggregate, innerRef, projected, projectionInput) {
		return nil
	}
	// A SELECT list over a GROUP BY resolves each aggregate/group-key
	// reference to the aggregate OUTPUT COLUMN by ordinal (Java's
	// FieldValue.ofOrdinalNumber over the GroupByExpression result) — so the
	// alias-named aggregate slot resolves even though the projection references the
	// canonical text. Without this the reference stays a free canonical name that
	// misses the aggregate's ordinal PositionalRow (whose slot is alias-named).
	if underlyingGroupBy(innerRef.Get()) != nil && !exactAggregateLayout {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"projection over GroupBy is missing its native output-slot contract"))
		return nil
	}
	return t.exactProjectionForLogicalProject(projected, p, projectionQ)
}

// RFC-141 Phase 2: a projection over a filter that carries existential
// subqueries, where the projection itself references a projected EXISTS,
// folds INTO the existential SelectExpression's result value — so the
// existential boolean is computed by the FlatMap with the inner binding
// live (a separate Map above the FlatMap could not see that binding). Java
// builds exactly this single FlatMap whose RETURN is the projection.
//
// The filter may not be the project's DIRECT input: an ORDER BY / LIMIT
// sits between them (the builder emits Project(Sort(Filter)), with LIMIT
// hoisted above the Project). findExistsFilterUnderUnaryChain sees THROUGH
// those intervening unary operators to the existential filter. The fold
// then re-applies the sort/limit ON TOP of the folded SelectExpression —
// matching Java's `generateSort(generateSimpleSelect(output...), orderBys)`
// (LogicalOperator.generateSelect): the projection is built first with the
// existential binding live, then the sort wraps it, its keys rebased onto
// the projected output record.
// B1 widening: the fold ALSO fires for a plain WHERE-EXISTS
// (no projected EXISTS) over a gated arity>=3 non-dup INNER cluster — the B1
// wrap needs the projection folded in (its leg references only resolve over
// the wrapped box when rebased at translation; an ordinary Map above the wrap
// cannot see the legs). An intervening ORDER BY / LIMIT (a non-empty chain) is
// supported too: translateProjectOverExistsFilter re-applies the chain ABOVE the
// wrap with each sort key pulled up onto the wrap's positional output (the B1
// gather no longer declines on tc.existsFoldHasChain). When the B1 arm declines,
// buildExistentialSelect bails the widened fold (nil) and the ordinary path
// keeps today's plan shape.
func (t *cascadesTranslator) translateProjectExistsFold(tc translateCtx, p *logical.LogicalProject) (expressions.RelationalExpression, bool) {
	if filter, chain := findExistsFilterUnderUnaryChain(p.Input); filter != nil &&
		(projectionReferencesExistsSubquery(p.ProjectedValues) ||
			t.existsFoldableGatheredCluster(tc, filter)) {
		// A projected EXISTS combined with a CORRELATED scalar subquery in the same
		// SELECT list cannot be folded (the fold's existential SelectExpression and
		// the correlated-scalar LEFT-OUTER join select are incompatible structures —
		// see findUnfoldableProjectedExists). The logical guard rejects this shape
		// before translation; this is defense-in-depth so the fold's early return can
		// NEVER bypass the correlated-scalar dispatch below and silently drop the
		// scalar column. Bailing here returns nil → the caller emits a clean
		// ErrCodeUnsupportedQuery rather than wrong rows.
		if len(p.CorrelatedScalarSubqueries) > 0 {
			return nil, true
		}
		if sel := t.translateProjectOverExistsFilter(tc, p, filter, chain); sel != nil {
			return sel, true
		}
	}
	return nil, false
}

func (t *cascadesTranslator) resolveProjectedValues(p *logical.LogicalProject, projectionInput values.QuantifiedObjectValue, exactAggregateLayout bool) ([]values.Value, bool) {
	projected := make([]values.Value, len(p.Projections))
	for i := range p.Projections {
		if i < len(p.ProjectedValues) && p.ProjectedValues[i] != nil {
			projected[i] = p.ProjectedValues[i]
			continue
		}
		if p.InputOrdinals != nil {
			resolved, err := values.ResolveFieldOrdinals(projectionInput, []int{p.InputOrdinals[i]})
			if err != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"projection input slot %d does not resolve: %v", p.InputOrdinals[i], err))
				return nil, false
			}
			projected[i] = resolved
			continue
		}
		if exactAggregateLayout && i < len(p.AggregateOutputOrdinals) && p.AggregateOutputOrdinals[i] >= 0 {
			continue // native-slot metadata binds below, against projectionInput
		}
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"projection slot %d has no resolved Value", i))
		return nil, false
	}
	return projected, true
}

// A derived boundary may publish SQL output names in its logical contract
// that differ from the physical projection's producer-local names. Duplicate
// aliases ([X, X, Y] -> [X, X_2, Y]) and a delimited lower-case alias
// ([a.b] -> [A.B]) are both instances of that same positional boundary. The
// consumer Value was resolved before physical normalization, so move only the
// exact derived-input root onto projectionInput. The values-layer bridge
// proves that correlation, width, ordinals, record/leaf nullability, and every
// exact leaf type agree; only top-level field names may differ.
func (t *cascadesTranslator) normalizeDerivedProjectionInput(p *logical.LogicalProject, projected []values.Value, projectionInput values.QuantifiedObjectValue) bool {
	logicalInputType, logicalTypeErr := exactLogicalResultTypeFor(p.Input, t.md, t.forDDL)
	if logicalTypeErr == nil && !values.FlowedTypeEquals(projectionInput, logicalInputType) {
		declaration, declarationErr := values.NewQuantifiedObjectValue(
			projectionInput.Correlation(), logicalInputType)
		if declarationErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"derived projection input has no exact logical declaration: %v", declarationErr))
			return false
		}
		for i := range projected {
			if projected[i] == nil {
				continue
			}
			normalized, normalizeErr := values.TranslateProjectionInputNameNormalization(
				projected[i], declaration, projectionInput)
			if normalizeErr != nil {
				// A derived/CTE wrapper can also change record identity or
				// structure. That is not output-name normalization; preserve the
				// pre-existing program for its ordinary translator path instead of
				// turning an inapplicable optional bridge into a new rejection.
				var coded interface {
					Code() values.ResolutionErrorCode
				}
				if errors.As(normalizeErr, &coded) && coded.Code() == values.LayoutTypeMismatch {
					continue
				}
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"derived projection input slot %d cannot adopt its physical output names: %v", i, normalizeErr))
				return false
			}
			projected[i] = normalized
		}
	}
	// A quoted lower-case output spelling can already have been folded in
	// ExactLogicalResultType while its structured Value still carries the
	// authored exact declaration. Normalize each simple input field from that
	// declaration as well. This is the same checked names-only bridge used by
	// translateSort; computed and foreign-rooted programs remain untouched.
	for i := range projected {
		if projected[i] == nil {
			continue
		}
		normalized, normalizeErr := translateDerivedSortKeyToPhysicalInput(
			projected[i], projectionInput)
		if normalizeErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"derived projection input slot %d cannot adopt its physical output names: %v", i, normalizeErr))
			return false
		}
		projected[i] = normalized
	}
	return true
}

func (t *cascadesTranslator) bindPostAggregateProjection(
	p *logical.LogicalProject,
	exactAggregate *logical.LogicalAggregate,
	innerRef *expressions.Reference,
	projected []values.Value,
	projectionInput values.QuantifiedObjectValue,
) bool {
	nativeWidth := len(exactAggregate.GroupKeys) + len(exactAggregate.Calls)
	gb := underlyingGroupBy(innerRef.Get())
	if gb == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate projection has no GroupBy output row"))
		return false
	}
	if names := gb.OutputColumnNames(); len(names) != nativeWidth {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate projection disagrees with the GroupBy output width"))
		return false
	}
	adjust := !t.forDDL && len(exactAggregate.GroupKeys) == 0
	for i, ordinal := range p.AggregateOutputOrdinals {
		switch {
		case ordinal >= 0 && ordinal < nativeWidth:
			resolved, err := values.ResolveFieldOrdinals(projectionInput, []int{ordinal})
			if err != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"post-aggregate projection slot %d does not resolve: %v", ordinal, err))
				return false
			}
			if adjust && ordinal >= len(exactAggregate.GroupKeys) && unicode15.EqualFold(exactAggregate.Calls[ordinal-len(exactAggregate.GroupKeys)].Func, "COUNT") {
				resolved = countOnEmpty(resolved)
			}
			projected[i] = resolved
		case ordinal == -1:
			if projected[i] == nil {
				t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
					"computed post-aggregate output did not resolve to a Value"))
				return false
			}
			if adjust {
				projected[i] = adjustCountOnEmpty(projected[i])
			}
			bound, err := bindPostAggregateValue(projected[i], exactAggregate, projectionInput)
			if err != nil {
				t.setTranslateErr(err)
				return false
			}
			projected[i] = bound
		default:
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"post-aggregate projection contains an invalid native output ordinal"))
			return false
		}
	}
	return true
}
