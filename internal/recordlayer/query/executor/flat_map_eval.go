// Portions derived from FoundationDB Record Layer (FlatMapPipelinedCursor.java,
// RecordCursor.java, QueryResult.java, RecordQueryFlatMapPlan.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package executor

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/recordlayer"
)

// bindOuterLayoutSources carries every exact source window retained by the
// selected outer plan into the correlated inner evaluation context. A FlatMap
// result can retain a bare scalar QOV as one output slot (lateral UNNEST's AS
// element); binding only the FlatMap's whole outer alias turns that scalar read
// into the complete PositionalRow. The selected OrdinalLayout is the authority
// that separates those two same-phase objects and materializes the scalar slot
// (or record window) without a name lookup.
func bindOuterLayoutSources(ec *EvaluationContext, row *PositionalRow) (*EvaluationContext, error) {
	if ec == nil || row == nil || row.Layout == nil {
		return ec, nil
	}
	binder, err := values.NewOrdinalObjectBinder(row.Layout, row, row.LayoutPresence, nil)
	if err != nil {
		return nil, err
	}
	result := ec
	for _, source := range row.Layout.WindowSources() {
		value, present, bindingErr := binder.GetQuantifiedBinding(source)
		if bindingErr != nil {
			return nil, bindingErr
		}
		if !present {
			return nil, fmt.Errorf("outer layout omitted declared source %q", source.Correlation().Name())
		}
		explicitAbsent := false
		if proof, ok := binder.(values.ExplicitNullQuantifiedObjectBinder); ok {
			explicitAbsent, bindingErr = proof.IsExplicitNullQuantifiedBinding(source)
			if bindingErr != nil {
				return nil, bindingErr
			}
		}
		result, bindingErr = result.withQuantifiedBinding(source, value, explicitAbsent)
		if bindingErr != nil {
			return nil, bindingErr
		}
	}
	return result, nil
}

// exactPlanObjectBinding unwraps the executor's positional transport according
// to the selected plan's ProvidedOutputLayout. Record carriers preserve the
// exact whole-object absence marker; scalar carriers unwrap their sole slot.
// missing is the explicit null-inner FlatMap arm, never an inference from nil
// slot contents. A matched all-NULL record therefore remains present.
func exactPlanObjectBinding(
	object values.QuantifiedObjectValue,
	kind values.OrdinalCarrierKind,
	row *PositionalRow,
	missing bool,
) (any, bool, error) {
	if object == nil {
		return nil, false, nil
	}
	if missing {
		return nil, true, nil
	}
	if row == nil || row.Type == nil {
		return nil, false, layoutBindingError(values.LayoutRuntimeShape, "exact plan object has no typed positional transport")
	}
	switch kind {
	case values.OrdinalCarrierRecord:
		if !values.FlowedTypeEquals(object, row.Type) {
			return nil, false, layoutBindingError(values.LayoutTypeMismatch, "record plan object disagrees with its positional transport")
		}
		return row.wholeObjectBinding()
	case values.OrdinalCarrierScalar:
		if len(row.Slots) != 1 || len(row.Type.Fields) != 1 ||
			!values.FlowedTypeEquals(object, row.Type.Fields[0].FieldType) {
			return nil, false, layoutBindingError(values.LayoutTypeMismatch, "scalar plan object disagrees with its positional transport")
		}
		if row.Slots[0] == nil && !values.FlowedExactType(object).IsNullable() {
			return nil, false, layoutBindingError(values.LayoutNullabilityMismatch, "non-nullable scalar plan object is SQL NULL")
		}
		return row.Slots[0], false, nil
	default:
		return nil, false, layoutBindingError(values.LayoutCarrierMismatch, "plan object has no exact carrier kind")
	}
}

// computeResult evaluates the resultValue with both outer and inner
// bound as correlations. Mirrors Java's FlatMapPipelinedCursor:
//
//	nestedContext = fromOuterContext.withBinding(CORRELATION, innerAlias, innerResult)
//	computed = resultValue.eval(store, nestedContext)
//	return inheritOuter ? outerResult.withComputed(computed) : QueryResult.ofComputed(computed)
func (c *flatMapCursor) computeResult(outerRow, innerRow QueryResult) (QueryResult, error) {
	return c.computeResultLegs(outerRow, &innerRow)
}

// isIdentityOuterRV reports whether a FlatMap result value is exactly the outer
// quantifier's object (the WHERE-EXISTS pass-through): the output IS the outer
// row, flowed through unchanged (the identity branch in computeResultLegs). Such
// a cursor must NOT reroute the outer through the leg windows — it reads the
// whole outer object, not per-leg columns (the
// projected-fold leg-window path is only for a projection over the merged row).
// The ONE predicate both the construction-time foldWindowsOK exclusion and the
// identity branch read, so the exclusion can never drift from the branch it
// mirrors.
func isIdentityOuterRV(rv values.Value, outerAlias values.CorrelationIdentifier) bool {
	qov, ok := values.AsQuantifiedObjectValue(rv)
	return ok && qov.Correlation() == outerAlias
}

// isIdentityInnerRV is isIdentityOuterRV's mirror: the FlatMap's result value
// is exactly the INNER quantifier's object, so the output IS the inner row,
// flowed through unchanged. This shape is reachable even though a FlatMap's
// inner is normally the CORRELATED (re-executed-per-outer-row) side: Cascades'
// PartitionSelectRule can flow a single live lower alias through a bipartition
// unchanged (a bare QOV(lowerAlias) result value), and the cost-based join
// DIRECTION ImplementNestedLoopJoinRule then picks for that 2-quantifier select
// is independent of which alias the flowed value names — the planner may
// assign the flowed alias to the physical INNER leg rather than the outer.
// Before this existed, computeResultLegs's non-RC branch treated such a
// result value as "a non-identity scalar expression" and wrapped the
// evaluated INNER ROW in scalarPositionalRow's 1-slot `_0` shape — corrupting
// a multi-field record into a single slot holding the whole nested row, which
// then failed a downstream ordinal read (or an FDB tuple pack) the moment
// anything tried to read a field out of it positionally.
func isIdentityInnerRV(rv values.Value, innerAlias values.CorrelationIdentifier) bool {
	qov, ok := values.AsQuantifiedObjectValue(rv)
	return ok && qov.Correlation() == innerAlias
}

// qualifyOuterPositional stamps the outer quantifier's leg window onto the
// outer scan row the WHERE-EXISTS identity pass-through flows, so a downstream
// reference qualified by the outer alias (a source-relative baked QOV(E).FNAME)
// binds its leg window through the row's own Legs metadata (rowLegsBinder /
// legWindowBinder) — a single leg window named after the alias covering the
// whole row; bare references read their baked slots directly. A plain scan row
// carries no Legs of its own (a clustered outer would be an outerMergedType
// shape, not this arm), so a fresh single-leg RecordType is stamped over the
// SAME slots (the Slots are shared — values are read, never mutated; only the
// type gains the alias window). Returns the row unchanged when the alias is
// empty or the type is absent.
func qualifyOuterPositional(row *PositionalRow, alias values.CorrelationIdentifier) *PositionalRow {
	if row == nil || row.Type == nil || alias.IsZero() {
		return row
	}
	// A MERGED outer row (a clustered join outer — e.g. a FULL OUTER JOIN A,B)
	// ALREADY carries its own per-leg windows (A, B): an alias-qualified read
	// resolves through THOSE (A.K → leg A). Stamping a single whole-row alias leg
	// here would CLOBBER them — a leg-window bind for "A.K" would then find no leg A and the
	// dup "K" is ambiguous → unresolvable. So preserve the sub-legs; only a PLAIN
	// scan row (no legs of its own) gets the whole-row alias window that lets a
	// downstream `E.FNAME` resolve.
	if len(row.Type.Legs) > 0 {
		return row
	}
	qualified := &values.RecordType{
		RecordName: row.Type.RecordName,
		Nullable:   row.Type.Nullable,
		Fields:     row.Type.Fields,
		Legs: []values.RecordTypeLeg{
			values.NewRecordTypeLeg(values.LegKindFlatRun, alias, alias.Name(), 0, len(row.Type.Fields)),
		},
	}
	// Qualification changes no value: retain whole-object absence and layout.
	copyOfRow := *row
	copyOfRow.Type = qualified
	return &copyOfRow
}

// computeResultLegs is computeResult with the inner leg as a pointer: nil is
// the LEFT-OUTER null-inner emission. For an ordinal-build cursor it builds
// the positional row from the RC with per-leg bindings — the nil
// inner pointer becomes the NULL leg (QOV(inner)→nil). The
// row IS its PositionalRow; the ordinal RC resolves its baked references by
// ordinal against it. A non-build cursor (identity pass-through / folded
// projection) keeps the Evaluate path, with a nil inner binding for the
// null-inner emission.
func (c *flatMapCursor) computeResultLegs(outerRow QueryResult, inner *QueryResult) (QueryResult, error) {
	if c.build.enabled() {
		pos, err := c.build.evaluate(c.outerAlias, c.innerAlias, &outerRow, inner, correlationBase(c.evalCtx))
		if err != nil {
			return QueryResult{}, err
		}
		// The ordinal-build FlatMap row IS its PositionalRow.
		return c.withInheritedOuterProperties(outerRow, QueryResult{Positional: pos}), nil
	}
	innerRow := QueryResult{}
	if inner != nil {
		innerRow = *inner
	}
	nestedCtx, err := c.buildFlatMapEvalContext(outerRow, innerRow, inner != nil)
	if err != nil {
		return QueryResult{}, err
	}

	// Evaluate against a RowEvalContext whose row is the outer positional, so a
	// BARE outer FieldValue (e.g. a projected `ID` with no QOV qualifier — RFC-141
	// projected EXISTS folds the SELECT list into the result value) resolves by
	// ordinal against the outer row, while QOV references to the outer/inner aliases
	// resolve through the correlation bindings (Correlations).
	var rowCtx any = nestedCtx.RowContextPositional(outerRow.Positional)
	// A PROJECTED-EXISTS fold whose OUTER is a gated
	// ordinal join's positional merged row. Evaluate the folded projection through
	// legWindowRowContext — spanAwareRow resolves its dotted "T1.ID" frontier reads
	// positionally against the leg windows, legWindowBinder its QOV leg refs, and
	// the composed nestedCtx binds the existential inner (existCorr) for the
	// projected ExistsValue.
	if outerRow.Positional != nil && c.foldWindowsOK {
		rowCtx = legWindowRowContext(outerRow.Positional, nestedCtx, c.foldLegSpans)
	}
	foldPos, err := c.evaluateFoldedResult(rowCtx)
	if err != nil {
		return QueryResult{}, err
	}
	if isIdentityOuterRV(c.resultValue, c.outerAlias) {
		return c.identityOuterResult(outerRow)
	}
	// Identity-over-inner FlatMap: the mirror of the outer branch above. The
	// result value names the INNER quantifier, so the output IS the inner
	// row, flowed through unchanged under the inner quantifier — Record/
	// PrimaryKey come from innerRow (the row now represents the inner's
	// entity, not the outer's).
	//
	// No adaptType (outerBakedType/outerMergedType) analog is needed here.
	// That mechanism exists to re-synthesize an ORDINAL-GATED-JOIN outer's
	// merged positional row into the layout a FrontierPinned baked reference
	// expects — both probes (probeOuterBakedType, downstreamLegWindowsTyped)
	// only ever recognize FrontierPinned (machinery-owned) baked refs, which
	// this name-model identity-over-inner shape never produces (its
	// references are source-relative bakes carried verbatim from the
	// resolver). qualifyOuterPositional is alias-generic and already
	// defensively correct for a merged inner row: it returns a row that
	// already carries its own per-leg Legs metadata UNCHANGED (preserving
	// sub-legs), and only stamps a fresh single-leg window over a legs-free
	// (plain scan) row — so reusing it directly, keyed by the inner alias, is
	// the complete and correct mirror of the outer's qualifyOuterPositional
	// arm without needing a separate probe.
	if isIdentityInnerRV(c.resultValue, c.innerAlias) {
		out := QueryResult{Record: innerRow.Record, PrimaryKey: innerRow.PrimaryKey}
		out.Positional = qualifyOuterPositional(innerRow.Positional, c.innerAlias)
		return c.withInheritedOuterProperties(outerRow, out), nil
	}
	return c.withInheritedOuterProperties(outerRow, QueryResult{Positional: foldPos}), nil
}

func (c *flatMapCursor) buildFlatMapEvalContext(outerRow, innerRow QueryResult, innerPresent bool) (*EvaluationContext, error) {
	// Build evaluation context with both correlations bound. The inner binding is
	// the inner's POSITIONAL row; a correlated array UNNEST (RFC-142) flows a BARE
	// SCALAR element (wrapped by scalarPositionalRow into a 1-slot `_0` row), so
	// bind the UNWRAPPED scalar under QOV(inner) — the AS alias reads the whole
	// element. A row-shaped inner binds its positional row unchanged.
	var innerBinding any
	if innerRow.Positional != nil {
		scalar, bindingErr := isBareScalarRow(innerRow.Positional)
		if bindingErr != nil {
			return nil, bindingErr
		}
		whole, explicitAbsent, bindingErr := innerRow.Positional.wholeObjectBinding()
		if bindingErr != nil {
			return nil, bindingErr
		}
		if explicitAbsent {
			innerBinding = nil
		} else if scalar {
			innerBinding = innerRow.Positional.Slots[0]
		} else {
			innerBinding = whole
		}
	}
	var outerBinding any
	if outerRow.Positional != nil {
		scalar, bindingErr := isBareScalarRow(outerRow.Positional)
		if bindingErr != nil {
			return nil, bindingErr
		}
		_, explicitAbsent, bindingErr := outerRow.Positional.wholeObjectBinding()
		if bindingErr != nil {
			return nil, bindingErr
		}
		if !explicitAbsent {
			if scalar {
				outerBinding = outerRow.Positional.Slots[0]
			} else {
				outerBinding = qualifyOuterPositional(outerRow.Positional, c.outerAlias)
			}
		}
	}
	nestedCtx := c.evalCtx.
		WithBinding(c.outerAlias, outerBinding).
		WithBinding(c.innerAlias, innerBinding)
	if c.outerPlanObject != nil {
		exactOuter, explicitAbsent, bindingErr := exactPlanObjectBinding(
			c.outerPlanObject, c.outerPlanCarrierKind, outerRow.Positional, false)
		if bindingErr != nil {
			return nil, bindingErr
		}
		nestedCtx, bindingErr = nestedCtx.withQuantifiedBinding(
			c.outerPlanObject, exactOuter, explicitAbsent)
		if bindingErr != nil {
			return nil, bindingErr
		}
	}
	if c.innerPlanObject != nil {
		exactInner, explicitAbsent, bindingErr := exactPlanObjectBinding(
			c.innerPlanObject, c.innerPlanCarrierKind, innerRow.Positional, !innerPresent)
		if bindingErr != nil {
			return nil, bindingErr
		}
		nestedCtx, bindingErr = nestedCtx.withQuantifiedBinding(
			c.innerPlanObject, exactInner, explicitAbsent)
		if bindingErr != nil {
			return nil, bindingErr
		}
	}
	var bindingErr error
	nestedCtx, bindingErr = bindOuterLayoutSources(nestedCtx, outerRow.Positional)
	if bindingErr != nil {
		return nil, bindingErr
	}
	nestedCtx, bindingErr = bindOuterLayoutSources(nestedCtx, innerRow.Positional)
	if bindingErr != nil {
		return nil, bindingErr
	}
	return nestedCtx, nil
}

func (c *flatMapCursor) evaluateFoldedResult(rowCtx any) (*PositionalRow, error) {
	if rc, isRC := c.resultValue.(*values.RecordConstructorValue); isRC {
		// Emit the authoritative ordinal OUTPUT row. The folded SELECT
		// list's RC.Fields ARE the output columns in output order, so a slot per
		// field — evaluated INDIVIDUALLY against rowCtx (never through a collapsing
		// name map, so a duplicate output name keeps both slots) — is the row's
		// ordinal output, what a projected-EXISTS SELECT list (`SELECT id,
		// EXISTS(...) AS has_t2 FROM t`) materializes from.
		outputType, typeOK := rc.Type().(*values.RecordType)
		if !typeOK || outputType == nil || len(outputType.Fields) != len(rc.Fields) {
			return nil, fmt.Errorf("flat map result constructor has no exact record type matching its slots")
		}
		if _, exactErr := values.SnapshotExactType(outputType); exactErr != nil {
			return nil, fmt.Errorf("flat map result constructor type is unresolved: %w", exactErr)
		}
		posSlots := make([]any, len(rc.Fields))
		for i, f := range rc.Fields {
			fv, ferr := f.Value.Evaluate(rowCtx)
			if ferr != nil {
				return nil, recordlayer.TranslateTextCmpError(ferr)
			}
			posSlots[i] = fv
		}
		return &PositionalRow{Type: outputType, Slots: posSlots}, nil
	}
	// A non-RC, non-identity result value: evaluate its one flowed value. A
	// record-valued field is already the complete output row and flows through
	// unchanged; a scalar uses the standard one-slot transport.
	// Neither identity form (outer OR inner) reaches this wrap: both flow
	// their source row through verbatim in the dedicated branches below —
	// wrapping a full row's evaluation in scalarPositionalRow here would
	// double-nest it (a 1-slot `_0` row whose slot holds the whole record).
	computed, err := c.resultValue.Evaluate(rowCtx)
	if err != nil {
		return nil, recordlayer.TranslateTextCmpError(err)
	}
	if !isIdentityOuterRV(c.resultValue, c.outerAlias) && !isIdentityInnerRV(c.resultValue, c.innerAlias) {
		if computedRow, isRow := computed.(*PositionalRow); isRow {
			resultType, isRecord := c.resultValue.Type().(*values.RecordType)
			if !isRecord || resultType == nil || computedRow.Type == nil || !computedRow.Type.Equals(resultType) {
				return nil, layoutBindingError(values.LayoutTypeMismatch,
					"flat map computed record disagrees with its exact result program type")
			}
			return computedRow, nil
		}
		return scalarPositionalRowOfType(computed, c.resultValue.Type()), nil
	}
	return nil, nil
}

func (c *flatMapCursor) identityOuterResult(outerRow QueryResult) (QueryResult, error) {
	// Identity-over-outer FlatMap (the result value is exactly the outer
	// quantifier's object — the WHERE-EXISTS pass-through, RFC-141): the output
	// IS the outer row flowed under the outer quantifier, mirroring Java's
	// outer-record-under-outer-quantifier flow.
	out := QueryResult{Record: outerRow.Record, PrimaryKey: outerRow.PrimaryKey}
	// The outer's positional row flows through instead of dying at the
	// FlatMap boundary — downstream ordinal consumers keep resolving
	// against it (merged outers keep their leg windows via the
	// unwrapToJoinPlan identity arm). The published row is the ADAPTED
	// row — the same derivation the outer-binding arm uses: an
	// INDEX-shaped outer positional (a covering row [V, ID] under a baked
	// [ID, V] QOV) is re-synthesized into the logical layout, since
	// publishing the ORIGINAL row verbatim would hand downstream baked
	// ordinals the wrong layout — a silent wrong-slot read.
	// Layout-matching outers flow the same row object through; adaptation
	// failure is LOUD — never a silent wrong-slot read.
	//
	// The layout authority for the propagated outer positional row: the
	// inner-probed baked type (an existential whose inner carries baked
	// outer refs), else the outer's own gated-join merged type when the
	// exists inner is LEG-INDEPENDENT (probe negative, so outerBakedType
	// is nil, but the outer IS a genuine gated ordinal seed,
	// outerMergedType != nil).
	adaptType := c.outerBakedType
	if adaptType == nil {
		adaptType = c.outerMergedType
	}
	if adaptType != nil && outerRow.Positional != nil {
		adapted, aerr := adaptLegPositional(outerRow, adaptType, c.outerAlias)
		if aerr != nil {
			return QueryResult{}, aerr
		}
		if adapted == nil {
			// An absent (null-extended) outer record flows on as itself.
			out.Positional = outerRow.Positional
		} else if pos, isPos := adapted.(*PositionalRow); isPos {
			out.Positional = pos
		}
	} else if c.outerIdentityPassthrough && outerRow.Positional != nil {
		// The PLAIN-SCAN correlated-EXISTS output edge: the identity
		// output IS the outer scan row, so its OWN positional row flows
		// through (no baked/gated layout authority applies; the outer
		// binds RAW at the input edge for the same reason), stamped with
		// the outer alias as a leg window (qualifyOuterPositional). The
		// downstream projection reads its columns qualified by the outer
		// alias ("E.FNAME"), so the baked qualified reference binds its
		// leg window via the Legs metadata — a bare-named plain-scan row
		// alone would loud-miss the qualified read. The stamp is only
		// correct when the row IS the outer source's own layout, which is
		// why this arm is gated on outerIdentityPassthrough (both layout
		// probes nil AND identity RV).
		out.Positional = qualifyOuterPositional(outerRow.Positional, c.outerAlias)
	} else {
		// The identity output IS the outer row — flow its own Positional
		// through.
		out.Positional = outerRow.Positional
	}
	return out, nil
}

// withInheritedOuterProperties applies the FlatMap's record-identity contract
// after computing its payload. The positional result remains the value selected
// by the FlatMap; only stored-record and primary-key identity flow from outer.
func (c *flatMapCursor) withInheritedOuterProperties(outerRow, result QueryResult) QueryResult {
	if !c.inheritOuterRecordProperties {
		return result
	}
	result.Record = outerRow.Record
	result.PrimaryKey = outerRow.PrimaryKey
	return result
}
