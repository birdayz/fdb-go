// Portions derived from FoundationDB Record Layer (FlatMapPipelinedCursor.java,
// RecordCursor.java, QueryResult.java, RecordQueryFlatMapPlan.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package executor

import (
	"bytes"
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/pkg/recordlayer"
)

// flatMapCursor implements RecordCursor[QueryResult] matching Java's
// FlatMapPipelinedCursor. For each outer row, re-executes the inner
// plan with the outer row bound as a correlation.
//
// Go simplification: no async pipelining (Java uses pipeline depth 5
// for overlapping FDB I/O). Continuation: Go uses FlatMapContinuation
// proto (outer+inner+check_value). check_value stores the outer row's
// PK bytes; on resume, verifies the outer row hasn't changed between
// transactions (concurrent-modification detection).
// LEFT-OUTER note: this cursor has NO leftOuter/innerHadMatch state. LEFT-OUTER
// null-extension is emergent from the inner plan being wrapped in DefaultOnEmpty
// (OrElse continuation carries the empty-vs-nonempty decision, resume-safe), as in
// Java — see rule_implement_nested_loop_join.go. The earlier in-memory flag pair
// re-decided the extension per page (the F2 spurious-null resume bug) and was
// removed as dead code once the OrElse lowering became the only production path.
type flatMapCursor struct {
	outerCursor recordlayer.RecordCursor[QueryResult]
	innerPlan   plans.RecordQueryPlan
	store       *recordlayer.FDBRecordStore
	evalCtx     *EvaluationContext
	outerAlias  values.CorrelationIdentifier
	innerAlias  values.CorrelationIdentifier
	// outerPlanObject is the exact whole object emitted by the selected outer
	// plan, expressed at the FlatMap's runtime binding alias. It is constructed
	// once from ProvidedOutputLayout; retained source windows can then add other
	// exact objects (including a scalar UNNEST element) under the same alias
	// without replacing this whole-row declaration.
	outerPlanObject      values.QuantifiedObjectValue
	outerPlanCarrierKind values.OrdinalCarrierKind
	innerPlanObject      values.QuantifiedObjectValue
	innerPlanCarrierKind values.OrdinalCarrierKind
	resultValue          values.Value
	props                recordlayer.ExecuteProperties
	// inheritOuterRecordProperties keeps the outer stored-record and primary-key
	// identity when the FlatMap computes a reshaped positional payload.
	inheritOuterRecordProperties bool

	innerCursor    recordlayer.RecordCursor[QueryResult]
	currentOuter   *QueryResult
	outerExhausted bool
	closed         bool

	// build is the ordinal-BUILD state, probed ONCE at construction from
	// resultValue (nil = a non-build FlatMap: an identity pass-through or a
	// folded projection). When enabled, computeResult builds the positional row
	// from the RC with per-leg bindings; the RC's baked references resolve by
	// ordinal against that row.
	build *ordinalJoinBuild

	// outerBakedType is the DISABLED-BUILD probe result: the outer's typed
	// RecordType recovered from the inner plan's FrontierPinned baked
	// references over outerAlias, when this cursor has NO build of its own (an
	// identity-RV existential FlatMap over an ordinal outer). Non-nil is the
	// layout authority for the outer binding: adaptLegPositional adapts the
	// outer row to it (an index-shaped covering row is re-synthesized into the
	// logical layout the baked ordinals were bound against); adaptation
	// failure is LOUD — never a silent wrong-slot read.
	outerBakedType *values.RecordType

	// foldLegSpans / foldWindowsOK: when this FlatMap's OUTER is a gated
	// ordinal join (a projected-EXISTS fold whose step-1 NLJ builds the
	// leg-concat seed), the folded projection reads leg columns as
	// heterogeneous refs — flat baked merged-row reads and QOV leg refs. The
	// projection is NEVER rebased; instead it evaluates over the step-1 merged
	// positional row through legWindowRowContext(pos, ctx, foldLegSpans), the
	// SAME context every plain gated-join downstream projection uses (flat baked
	// refs read the merged row's slots, legWindowBinder windows the QOV refs).
	// Derived once from the outer plan's ordinal seed (downstreamLegWindows).
	foldLegSpans  []legSpan
	foldWindowsOK bool

	// outerMergedType is the outer gated ordinal join's
	// merged row RecordType, when this FlatMap's outer is one (nil otherwise).
	// The identity-FlatMap pass-through propagates a leg-independent existential's
	// gated outer positional row through it — adapting against this type (LOUD on
	// a layout mismatch) so a minted-dup upper resolves positionally instead of
	// the executor's probe-gate declining loud at translation.
	outerMergedType *values.RecordType

	// outerIdentityPassthrough marks the PLAIN-SCAN correlated-EXISTS
	// shape — a WHERE-EXISTS identity pass-through (RV == QOV(outer)) whose outer
	// is neither an inner-baked existential (outerBakedType nil) nor a gated join
	// (outerMergedType nil). The outer binds onto its OWN scan positional row
	// (bound RAW: the inner subquery's correlated ref carries a SOURCE-RELATIVE
	// baked ordinal — the resolver's declared-column-order bind — and the scan
	// row IS the source's own layout, so the ordinal reads the right slot; a
	// covering scan that cannot bind the logical layout is refused loud at
	// construction), and the identity output edge propagates that same
	// positional row so the downstream projection reads by ordinal. false = a
	// non-identity RV, or a baked/gated outer with its own more-specific layout
	// authority.
	outerIdentityPassthrough bool

	// lastNoNext replays a prior terminal result on a contract-violating
	// re-call (Java FlatMapPipelinedCursor:123-125: any no-next result is
	// cached and returned verbatim). Without it, a re-call after an inner
	// out-of-band stop (innerCursor already nil) silently advances to the
	// NEXT outer row — dropping the unfinished inner's rows — and a re-call
	// after an outer out-of-band stop reports a false SourceExhausted.
	lastNoNext *recordlayer.RecordCursorResult[QueryResult]

	// Continuation state for cross-transaction resume.
	priorOuterContinuation recordlayer.RecordCursorContinuation
	lastOuterContinuation  recordlayer.RecordCursorContinuation
	initialInnerCont       []byte
	hasPendingInner        bool
	pendingCheckValue      []byte
}

// newFlatMapCursorForPlan is the production constructor for a
// RecordQueryFlatMapPlan; nullSupplyingOuter is the plan's
// NullSupplyingOuter.
func newFlatMapCursorForPlan(
	outerCursor recordlayer.RecordCursor[QueryResult],
	outerPlan plans.RecordQueryPlan,
	innerPlan plans.RecordQueryPlan,
	store *recordlayer.FDBRecordStore,
	evalCtx *EvaluationContext,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	props recordlayer.ExecuteProperties,
	inheritOuterRecordProperties bool,
	nullSupplyingOuter bool,
) (*flatMapCursor, error) {
	build, err := newOrdinalJoinBuild(resultValue, nil)
	if err != nil {
		return nil, err
	}
	if build != nil {
		build.Clock = evalCtx
	}
	if build.enabled() {
		if err := configureFlatMapNullSupplying(build, outerAlias, innerAlias, innerPlan, nullSupplyingOuter); err != nil {
			return nil, err
		}
		populateFlatMapBuildSpans(build, outerAlias, innerAlias, outerPlan, innerPlan, resultValue)
	}
	// The correlated implementation pushes the join's baked ON references INTO
	// the inner plan (SARGs, residual filters), so LegTypes must be widened
	// from the inner plan's predicate surfaces — a folded result value can
	// drop a leg those references still need (see widenLegTypesFromPlan).
	if err := build.widenLegTypesFromPlan(innerPlan); err != nil {
		return nil, err
	}
	outerBakedType, foldLegSpans, foldWindowsOK, outerMergedType, outerIdentityPassthrough, err := probeFlatMapOuterLayout(
		build, outerPlan, innerPlan, outerAlias, resultValue,
	)
	if err != nil {
		return nil, err
	}
	outerPlanObject, outerPlanCarrierKind, err := flatMapPlanObject(outerPlan, outerAlias)
	if err != nil {
		return nil, err
	}
	innerPlanObject, innerPlanCarrierKind, err := flatMapPlanObject(innerPlan, innerAlias)
	if err != nil {
		return nil, err
	}
	return &flatMapCursor{
		outerCursor:                  outerCursor,
		innerPlan:                    innerPlan,
		store:                        store,
		evalCtx:                      evalCtx,
		outerAlias:                   outerAlias,
		innerAlias:                   innerAlias,
		outerPlanObject:              outerPlanObject,
		outerPlanCarrierKind:         outerPlanCarrierKind,
		innerPlanObject:              innerPlanObject,
		innerPlanCarrierKind:         innerPlanCarrierKind,
		resultValue:                  resultValue,
		props:                        props,
		inheritOuterRecordProperties: inheritOuterRecordProperties,
		build:                        build,
		outerBakedType:               outerBakedType,
		foldLegSpans:                 foldLegSpans,
		foldWindowsOK:                foldWindowsOK,
		outerMergedType:              outerMergedType,
		outerIdentityPassthrough:     outerIdentityPassthrough,
	}, nil
}

func configureFlatMapNullSupplying(
	build *ordinalJoinBuild,
	outerAlias, innerAlias values.CorrelationIdentifier,
	innerPlan plans.RecordQueryPlan,
	nullSupplyingOuter bool,
) error {
	// The outer's presence is the plan's own fact (a DefaultOnEmpty the
	// lowering put on a null-on-empty outer); the inner's is still read
	// off its wrapper spine. One layout carries both.
	var nullLegs []values.CorrelationIdentifier
	if nullSupplyingOuter {
		nullLegs = append(nullLegs, outerAlias)
	}
	if planContainsDefaultOnEmpty(innerPlan) {
		nullLegs = append(nullLegs, innerAlias)
	}
	return build.configureNullSupplying(nullLegs...)
}

func populateFlatMapBuildSpans(
	build *ordinalJoinBuild,
	outerAlias, innerAlias values.CorrelationIdentifier,
	outerPlan, innerPlan plans.RecordQueryPlan,
	resultValue values.Value,
) {
	// A TRANSLATED top RV (fused merge references) yields no spans from the RV
	// alone — recover them through the leg subplans' result values (the merge
	// RC is where the merged-away leg aliases survive), so the build's leg
	// windows (Spans) get populated for the leg adapter even when the top RV
	// was folded past a plain probe.
	legRVs := make(map[values.CorrelationIdentifier]values.Value)
	addJoinLegRV(legRVs, outerAlias, outerPlan)
	addJoinLegRV(legRVs, innerAlias, innerPlan)
	if !build.WindowsOK {
		if spans, _, ok := ordinalJoinSpansOf(resultValue, legRVs); ok {
			build.Spans = spans
			build.WindowsOK = true
		}
	}
}

func probeFlatMapOuterLayout(
	build *ordinalJoinBuild,
	outerPlan, innerPlan plans.RecordQueryPlan,
	outerAlias values.CorrelationIdentifier,
	resultValue values.Value,
) (
	outerBakedType *values.RecordType,
	foldLegSpans []legSpan,
	foldWindowsOK bool,
	outerMergedType *values.RecordType,
	outerIdentityPassthrough bool,
	err error,
) {
	if build.enabled() {
		return nil, nil, false, nil, false, nil
	}
	// A DISABLED-build FlatMap (identity RV — the
	// WHERE-EXISTS pass-through) probes its inner plan for baked references
	// over the outer alias; a hit means the outer must bind positionally
	// (see outerBakedType).
	outerBakedType, err = probeOuterBakedType(innerPlan, outerAlias)
	if err != nil {
		return nil, nil, false, nil, false, err
	}
	// Recognise a gated ordinal join OUTER (downstreamLegWindows
	// accepts a genuine FrontierPinned full-coverage seed only). Two
	// consumers of that recognition:
	//   - a projected-EXISTS FOLD resolves its leg refs through
	//     legWindowRowContext(foldLegSpans). EXCLUDES the identity pass-through
	//     (RV == QOV(outer)) — that reads the whole-outer object, not per-leg
	//     columns — so foldWindowsOK gates on !isIdentityOuterRV, decided once.
	//   - the identity pass-through propagates a leg-independent
	//     existential's gated outer positional row (outerMergedType), which the
	//     inner-probe (outerBakedType) misses when the exists inner is
	//     leg-independent.
	var outerIsGatedJoin bool
	if outerPlan != nil {
		foldLegSpans, outerMergedType, outerIsGatedJoin = downstreamLegWindowsTyped(outerPlan)
	}
	foldWindowsOK = outerIsGatedJoin && !isIdentityOuterRV(resultValue, outerAlias)
	// The PLAIN-SCAN correlated-EXISTS shape: an identity pass-through
	// (RV == QOV(outer)) whose outer is NOT a gated join (outerMergedType nil)
	// and whose inner carries no baked outer refs (outerBakedType nil — the
	// inner correlated ref is LAZY). The outer then binds onto its OWN scan
	// positional row and the identity output propagates it (see
	// outerIdentityPassthrough). A gated outer keeps its outerMergedType
	// authority (it is the more specific layout); this catches only the
	// all-nil plain scan.
	outerIdentityPassthrough = outerBakedType == nil && outerMergedType == nil &&
		isIdentityOuterRV(resultValue, outerAlias)
	return outerBakedType, foldLegSpans, foldWindowsOK, outerMergedType, outerIdentityPassthrough, nil
}

func flatMapPlanObject(
	plan plans.RecordQueryPlan,
	alias values.CorrelationIdentifier,
) (values.QuantifiedObjectValue, values.OrdinalCarrierKind, error) {
	if plan == nil {
		return nil, 0, nil
	}
	layout, err := plan.ProvidedOutputLayout()
	if err != nil {
		return nil, 0, err
	}
	obj, err := values.NewQuantifiedObjectValue(alias, values.PhysicalCarrierType(layout))
	if err != nil {
		return nil, 0, err
	}
	return obj, layout.CarrierKind(), nil
}

// planContainsDefaultOnEmpty follows only row-preserving unary wrappers. A
// DefaultOnEmpty below one of them is the FlatMap inner edge's null-extension
// authority; a DefaultOnEmpty hidden in an unrelated branch is not.
func planContainsDefaultOnEmpty(plan plans.RecordQueryPlan) bool {
	for plan != nil {
		switch typed := plan.(type) {
		case *plans.RecordQueryDefaultOnEmptyPlan:
			return true
		case *plans.RecordQueryPredicatesFilterPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryFilterPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryLimitPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryInMemorySortPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryDistinctPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
			plan = typed.GetInner()
		case *plans.RecordQueryTypeFilterPlan:
			plan = typed.GetInner()
		default:
			return false
		}
	}
	return false
}

func (c *flatMapCursor) OnNext(ctx context.Context) (recordlayer.RecordCursorResult[QueryResult], error) {
	if c.closed {
		return recordlayer.NewResultNoNext[QueryResult](recordlayer.SourceExhausted, &recordlayer.EndContinuation{}), nil
	}
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return recordlayer.RecordCursorResult[QueryResult]{}, err
		}
		// If we have an active inner cursor, pull from it.
		// If we have an active inner cursor, pull from it.
		if c.innerCursor != nil {
			res, hasOut, err := c.pullInner(ctx)
			if err != nil {
				return recordlayer.RecordCursorResult[QueryResult]{}, err
			}
			if hasOut {
				return res, nil
			}
		}

		// Advance the outer cursor.
		if c.outerExhausted {
			return recordlayer.NewResultNoNext[QueryResult](
				recordlayer.SourceExhausted, &recordlayer.EndContinuation{},
			), nil
		}

		outerResult, err := c.outerCursor.OnNext(ctx)
		if err != nil {
			return recordlayer.RecordCursorResult[QueryResult]{}, err
		}
		if !outerResult.HasNext() {
			reason := outerResult.GetNoNextReason()
			// Only a genuine source exhaustion is terminal; an out-of-band
			// stop is a page boundary — the replay guard (not this flag)
			// keeps a re-call from re-pulling the outer.
			c.outerExhausted = reason == recordlayer.SourceExhausted
			cont := c.wrapOuterContinuation(outerResult.GetContinuation())
			res := recordlayer.NewResultNoNext[QueryResult](reason, cont)
			c.lastNoNext = &res
			return res, nil
		}

		outerRow := outerResult.GetValue()
		c.currentOuter = &outerRow
		c.priorOuterContinuation = c.lastOuterContinuation
		c.lastOuterContinuation = outerResult.GetContinuation()

		if err := c.openInnerCursor(ctx, outerRow); err != nil {
			return recordlayer.RecordCursorResult[QueryResult]{}, err
		}
	}
}

func (c *flatMapCursor) pullInner(ctx context.Context) (recordlayer.RecordCursorResult[QueryResult], bool, error) {
	result, err := c.innerCursor.OnNext(ctx)
	if err != nil {
		return recordlayer.RecordCursorResult[QueryResult]{}, false, err
	}
	if result.HasNext() {
		innerRow := result.GetValue()

		outputRow, err := c.computeResult(*c.currentOuter, innerRow)
		if err != nil {
			return recordlayer.RecordCursorResult[QueryResult]{}, false, err
		}
		cont := c.buildContinuation(result.GetContinuation())
		return recordlayer.NewResultWithValue(outputRow, cont), true, nil
	}
	// Inner stopped. Only source exhaustion may advance the outer row.
	reason := result.GetNoNextReason()
	innerCont := result.GetContinuation()
	c.innerCursor.Close()
	c.innerCursor = nil

	if !reason.IsSourceExhausted() {
		// A returned-row cap, like a scan/time/byte limit, leaves
		// the inner unfinished. Preserve its position with the
		// current outer rather than silently dropping its tail
		// (Java FlatMapPipelinedCursor's source-exhaustion gate).
		cont := c.buildContinuation(innerCont)
		res := recordlayer.NewResultNoNext[QueryResult](reason, cont)
		c.lastNoNext = &res
		return res, true, nil
	}
	return recordlayer.RecordCursorResult[QueryResult]{}, false, nil
}

func (c *flatMapCursor) openInnerCursor(ctx context.Context, outerRow QueryResult) error {
	// Bind the outer row as a correlation and execute the inner plan.
	// Use initialInnerCont for the first outer row on resume.
	//
	// The outer binds as its POSITIONAL row. For a gated ORDINAL-build
	// join, or an inner plan carrying baked SARG operands over the outer alias
	// (ofOrdinal over QOV(outer), pushed down as scan-range/index-probe
	// comparisons), the outer must present its LEG type so those operands resolve
	// by ordinal (adaptLegPositional; failure is LOUD). Otherwise the outer's own
	// scan row is bound raw, stamped with the outer alias as a leg window so an
	// alias-qualified inner ref ("D.DID") resolves the same as a bare one.
	var outerBinding any
	switch {
	case c.build.enabled():
		row, aerr := adaptLegPositional(outerRow, c.build.legType(c.outerAlias), c.outerAlias)
		if aerr != nil {
			return aerr
		}
		outerBinding = row
	case c.outerBakedType != nil:
		row, aerr := adaptLegPositional(outerRow, c.outerBakedType, c.outerAlias)
		if aerr != nil {
			return aerr
		}
		outerBinding = row
	default:
		outerBinding = qualifyOuterPositional(outerRow.Positional, c.outerAlias)
	}
	correlatedCtx := c.evalCtx.WithBinding(c.outerAlias, outerBinding)
	var bindErr error
	if c.outerPlanObject != nil {
		wholeBinding, explicitAbsent, wholeErr := exactPlanObjectBinding(
			c.outerPlanObject, c.outerPlanCarrierKind, outerRow.Positional, false)
		if wholeErr != nil {
			return wholeErr
		}
		if explicitAbsent {
			outerBinding = nil
			correlatedCtx = c.evalCtx.WithBinding(c.outerAlias, nil)
		}
		correlatedCtx, bindErr = correlatedCtx.withQuantifiedBinding(
			c.outerPlanObject, wholeBinding, explicitAbsent)
		if bindErr != nil {
			return bindErr
		}
	}
	correlatedCtx, bindErr = bindOuterLayoutSources(correlatedCtx, outerRow.Positional)
	if bindErr != nil {
		return bindErr
	}
	// bindMergedOuterLegs used to run here: a Go-only widening that bound EVERY
	// leg of a merged outer row under its own correlation, so a leg-correlated
	// read could resolve by NAME. Java has no such namespace — its FlatMap binds
	// the chained outer→inner PAIR and nothing else
	// (RecordQueryFlatMapPlan.java:135-140) — because where its planner collapses
	// sources into one quantifier it re-anchors every sibling reference by
	// ORDINAL and the alias ceases to exist (PartitionSelectRule.java:296-303).
	//
	// The producer of those merged multi-leg rows was the NLJ rule's
	// three-quantifier arm, retired by RFC-235. Measured before removal over the
	// whole real-FDB corpus: the binder bound 15,032 windows across 155 distinct
	// shapes and was READ ZERO TIMES — down from 3 reads across 303 shapes while
	// the arm existed. It ran once per OUTER ROW, so this was work on the
	// row-rate path with no consumer.
	// Java FlatMapPipelinedCursor (:210-220): the initial inner
	// continuation stays ARMED across outer rows until the row whose
	// check value matches (or either check value is absent) CONSUMES it
	// — Java nulls initialInnerContinuation ONLY in the match branch. A
	// mismatching row (data changed between transactions — e.g. a row
	// inserted before the saved one) runs its inner from the beginning
	// while the armed state waits for the saved row to re-appear;
	// discarding on the first mismatch would re-emit the saved row's
	// already-delivered inner prefix when it arrives later (duplicate
	// rows). The Cascades RecordQueryFlatMapPlan passes checker=null in
	// Java (no check at all); Go keeps the PK check as a resume-safety
	// net with Java's restart-not-error semantics.
	var innerContBytes []byte
	if c.initialInnerCont != nil {
		if len(c.pendingCheckValue) > 0 && outerRow.PrimaryKey != nil &&
			!bytes.Equal(outerRow.PrimaryKey.Pack(), c.pendingCheckValue) {
			// Not the saved outer row: fresh inner, stay armed.
		} else {
			innerContBytes = c.initialInnerCont
			c.initialInnerCont = nil
			c.hasPendingInner = false
			c.pendingCheckValue = nil
		}
	}
	innerCursor, err := ExecutePlan(ctx, c.innerPlan, c.store, correlatedCtx, innerContBytes, c.props)
	if err != nil {
		return err
	}
	c.innerCursor = innerCursor
	return nil
}

// buildContinuation creates a FlatMapContinuation proto. The decision is purely
// on the inner cursor's state (matching Java FlatMapPipelinedCursor.toByteString,
// :413-430): if the inner has a resumable position (not END) — a value emit or an
// inner limit stop mid-row — encode the prior outer position + inner
// position so resume continues THIS outer's inner. If the inner is exhausted
// (END), encode the advanced outer position with no inner (next outer on resume).
func (c *flatMapCursor) buildContinuation(innerCont recordlayer.RecordCursorContinuation) recordlayer.RecordCursorContinuation {
	if innerCont != nil && innerCont.IsEnd() && c.lastOuterContinuation != nil && c.lastOuterContinuation.IsEnd() {
		return &recordlayer.EndContinuation{}
	}

	cont := &flatMapCursorContinuation{}

	// Java FlatMapPipelinedCursor.Continuation.toByteString (:415-430) pairs the
	// position AT the current outer row with the inner continuation, and the
	// check value is written ONLY in the mid-inner branch (alongside the inner
	// continuation) — never in the advanced-outer branch. The decision is purely
	// whether the inner has a resumable position:
	//   - inner NOT exhausted (a value emit mid-inner, or an inner limit
	//     stop): encode (priorOuter, checkValue, inner) so resume re-opens THIS
	//     outer, validates the check value, and continues its inner after the last
	//     row. Encoding the ADVANCED outer position here (as a prior Go-only
	//     innerTimeLimited flag did for the value-emit path) skips the rest of this
	//     outer's inner rows on resume — a silent row-drop on any mid-inner page
	//     boundary.
	//   - inner exhausted (END): advance to the next outer (lastOuter, no inner,
	//     NO check value). Java writes only setOuterContinuation here. Writing the
	//     check value in this branch mismatches DETERMINISTICALLY on resume: the
	//     resumed outer is the NEXT row, whose PK differs from the exhausted row's
	//     PK, so the stale check value never matches (this is the F24 trap the
	//     LEFT-OUTER null-inner emission hit — a null-extension page boundary
	//     wrote check_value into an advanced-outer continuation).
	if innerCont != nil && !innerCont.IsEnd() {
		if c.priorOuterContinuation != nil && !c.priorOuterContinuation.IsEnd() {
			cont.outerCont = c.priorOuterContinuation
		}
		if c.currentOuter != nil && c.currentOuter.PrimaryKey != nil {
			cont.checkValue = c.currentOuter.PrimaryKey.Pack()
		}
		cont.innerCont = innerCont
	} else {
		if c.lastOuterContinuation != nil && !c.lastOuterContinuation.IsEnd() {
			cont.outerCont = c.lastOuterContinuation
		}
	}
	return cont
}

// wrapOuterContinuation wraps the outer cursor's continuation in a
// FlatMapContinuation proto. Used when the outer cursor stops (e.g.,
// TimeLimitReached) before producing a value.
func (c *flatMapCursor) wrapOuterContinuation(outerCont recordlayer.RecordCursorContinuation) recordlayer.RecordCursorContinuation {
	if outerCont != nil && outerCont.IsEnd() {
		return &recordlayer.EndContinuation{}
	}
	cont := &flatMapCursorContinuation{outerCont: outerCont}
	if c.hasPendingInner {
		// Snapshot the pending inner bytes now: the cursor nils
		// initialInnerCont when it consumes the pending resume, and an
		// already-issued continuation must not change under it. The check
		// value rides along — without it a re-resume would apply the armed
		// inner to the FIRST outer row unverified (the wrong row, if the
		// saved one is no longer first).
		cont.pendingInner = c.initialInnerCont
		cont.checkValue = c.pendingCheckValue
		// These bytes are a NAME this page never resolved: no inner cursor was
		// built (the outer stopped before re-delivering the saved row), so
		// nothing adopted whatever statement-scoped resume state they name —
		// yet the statement keeps them in the continuation it hands back. The
		// scratch retires on nameability and reads ADOPTION as its ground
		// truth, so it has to be told that record is incomplete here, or it
		// retires an entry this very continuation still names and the next page
		// fails with "seen-set ... which this execution's scratch does not
		// hold".
		c.evalCtx.Scratch().holdForwardedName()
	}
	return cont
}

// flatMapCursorContinuation lazily encodes the FlatMapContinuation proto at
// ToBytes() time, so a child continuation whose encode fails propagates that
// error through the RecordCursorContinuation contract (mirroring
// flatMapContinuationWrapper in pkg/recordlayer/cursor_combinators.go and the
// aggregate continuation's encode-error propagation in continuation.go). The
// eager predecessor swallowed child ToBytes errors (`, _ =`) — serializing a
// FlatMapContinuation with the failed component silently MISSING, which on
// resume restarts the current outer's inner from scratch (duplicate rows) or
// the whole outer scan — and returned the fake nonEndContinuation on a failed
// proto.Marshal. Exactly one of innerCont/pendingInner is set: innerCont is
// the mid-inner resume position (buildContinuation), pendingInner the
// pre-serialized not-yet-consumed inner from a resume whose outer stopped
// before re-reaching the resumed row (wrapOuterContinuation).
type flatMapCursorContinuation struct {
	outerCont    recordlayer.RecordCursorContinuation // outer position (prior or advanced); nil = omit
	innerCont    recordlayer.RecordCursorContinuation // mid-inner resume position; nil = omit
	checkValue   []byte                               // current outer PK (mid-inner branch only)
	pendingInner []byte                               // pending inner bytes (outer-stop path only)
}

func (w *flatMapCursorContinuation) ToBytes() ([]byte, error) {
	fmc := &cursorpb.FlatMapContinuation{CheckValue: w.checkValue}
	if w.outerCont != nil {
		b, err := w.outerCont.ToBytes()
		if err != nil {
			return nil, fmt.Errorf("flatmap continuation outer: %w", err)
		}
		fmc.OuterContinuation = b
	}
	switch {
	case w.innerCont != nil:
		b, err := w.innerCont.ToBytes()
		if err != nil {
			return nil, fmt.Errorf("flatmap continuation inner: %w", err)
		}
		fmc.InnerContinuation = b
	case w.pendingInner != nil:
		fmc.InnerContinuation = w.pendingInner
	}
	return proto.Marshal(fmc)
}

func (w *flatMapCursorContinuation) IsEnd() bool { return false }

func (c *flatMapCursor) Close() error {
	c.closed = true
	if c.innerCursor != nil {
		c.innerCursor.Close()
	}
	return c.outerCursor.Close()
}

func (c *flatMapCursor) IsClosed() bool { return c.closed }

var _ recordlayer.RecordCursor[QueryResult] = (*flatMapCursor)(nil)
