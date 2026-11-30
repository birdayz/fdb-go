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
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// tryExistsFlatMap implements an EXISTS subquery as a correlated FlatMap.
// It pushes the correlation predicate into a parameterized inner scan
// (PK or secondary index), then wraps that correlated inner in
// FirstOrDefault(NULL) and (for WHERE-EXISTS) a residual existential
// filter — the pure-map FlatMap shape (RFC-141). Inner residuals filter
// BELOW the FOD; the existential residual filters ABOVE it.
func (r *ImplementNestedLoopJoinRule) tryExistsFlatMap(
	call *ExpressionRuleCall,
	resultValue values.Value,
	outerPlan, innerPlan plans.RecordQueryPlan,
	outerSourceCorrelation, outerCorrelation, innerCorrelation values.CorrelationIdentifier,
	wholeOuterBinding values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
	exactOuterAuthority, outerLayoutDependent bool,
	outerExpr, innerExpr expressions.RelationalExpression,
	hasExistsFilter, negated bool,
	preds []predicates.QueryPredicate,
) bool {
	innerScan, ok := innerPlan.(*plans.RecordQueryScanPlan)
	if !ok {
		return false
	}
	// Both access substitutions below replace the scan's bounds. A selected
	// constrained scan must instead keep its conditions and let the generic
	// existential path apply the correlated predicate residually.
	if len(innerScan.GetScanComparisons()) != 0 {
		return false
	}
	recordTypes := innerScan.GetRecordTypes()
	if len(recordTypes) != 1 {
		return false
	}

	// The inner leg's own output row: the layout every comparand correlated to
	// innerAlias reads, and the layout the inner leg's metadata key-column
	// names are resolved against. Unknown means there is no declared column
	// order to state the proof in, so the whole fast path declines rather than
	// falling back to the names it still has.
	innerLayout := planRowLayout(innerScan)
	innerFrontier := values.OrdinalDomainOfType(innerLayout)
	if !innerFrontier.IsKnown() {
		return false
	}

	// Try PK first.
	handled, abort := r.tryExistsFastPathPK(
		call, resultValue, outerPlan, innerScan, recordTypes, innerLayout, innerFrontier,
		outerSourceCorrelation, outerCorrelation, innerCorrelation,
		wholeOuterBinding, outerLayout, exactOuterAuthority, outerLayoutDependent,
		outerExpr, innerExpr, hasExistsFilter, negated, preds,
	)
	if handled || abort {
		return handled
	}

	// Try secondary indexes.
	return r.tryExistsFastPathIndex(
		call, resultValue, outerPlan, innerScan, recordTypes, innerLayout, innerFrontier,
		outerSourceCorrelation, outerCorrelation, innerCorrelation,
		wholeOuterBinding, outerLayout, exactOuterAuthority, outerLayoutDependent,
		outerExpr, innerExpr, hasExistsFilter, negated, preds,
	)
}

func (r *ImplementNestedLoopJoinRule) tryExistsFastPathPK(
	call *ExpressionRuleCall,
	resultValue values.Value,
	outerPlan plans.RecordQueryPlan,
	innerScan *plans.RecordQueryScanPlan,
	recordTypes []string,
	innerLayout values.Type,
	innerFrontier values.OrdinalDomain,
	outerSourceCorrelation, outerCorrelation, innerCorrelation values.CorrelationIdentifier,
	wholeOuterBinding values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
	exactOuterAuthority, outerLayoutDependent bool,
	outerExpr, innerExpr expressions.RelationalExpression,
	hasExistsFilter, negated bool,
	preds []predicates.QueryPredicate,
) (handled bool, abort bool) {
	pkCols := call.Context.GetPrimaryKeyColumns(recordTypes[0])
	if len(pkCols) == 0 {
		return false, false
	}
	// The metadata name dies HERE — resolved once, against the layout its
	// ordinal will be compared in (Java's FieldValue.resolveFieldPath,
	// FieldValue.java:270-298). Nothing downstream sees a column name.
	pkIdent, pkResolved := values.OrdinalOfNameIn(innerLayout, pkCols[0])
	if !pkResolved {
		return false, true
	}
	for _, pred := range preds {
		comparisonRange, retainedWindow, rangeOK, admitted, admitErr := r.matchExistsFastPathComparisonRange(
			pred, outerSourceCorrelation, outerCorrelation, innerCorrelation,
			pkIdent, innerFrontier, wholeOuterBinding, outerLayout,
		)
		if admitErr != nil {
			call.Fail(admitErr)
			return true, true
		}
		if !admitted {
			continue
		}
		if !rangeOK {
			return false, true
		}
		correlatedScan := innerScan.WithScanComparisons(
			[]*predicates.ComparisonRange{comparisonRange},
		)
		requiresExactOuter := exactOuterAuthority || outerLayoutDependent || retainedWindow ||
			outerCorrelation != outerSourceCorrelation
		r.yieldExistsFlatMap(
			call, resultValue, outerPlan, correlatedScan,
			outerCorrelation, innerCorrelation, outerExpr, innerExpr,
			hasExistsFilter, negated,
			requiresExactOuter,
			requiresExactOuter,
			pred, preds,
		)
		return true, false
	}
	return false, false
}

func (r *ImplementNestedLoopJoinRule) tryExistsFastPathIndex(
	call *ExpressionRuleCall,
	resultValue values.Value,
	outerPlan plans.RecordQueryPlan,
	innerScan *plans.RecordQueryScanPlan,
	recordTypes []string,
	innerLayout values.Type,
	innerFrontier values.OrdinalDomain,
	outerSourceCorrelation, outerCorrelation, innerCorrelation values.CorrelationIdentifier,
	wholeOuterBinding values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
	exactOuterAuthority, outerLayoutDependent bool,
	outerExpr, innerExpr expressions.RelationalExpression,
	hasExistsFilter, negated bool,
	preds []predicates.QueryPredicate,
) bool {
	for _, cand := range call.Context.GetMatchCandidates() {
		candCols, plainFields := candidatePlainFieldColumnsForShortcut(cand)
		if !plainFields {
			continue
		}
		// This fast path builds a raw correlated index scan from the flat
		// first-column metadata and bypasses the candidate traversal plus its
		// cardinality compensation. For a composite (FK, repeated FAN_OUT)
		// index, records with an empty repeated field have no index entry, so
		// probing FK through this shortcut can turn a true EXISTS into false.
		if !candidatePreservesBaseRecordCardinality(cand) || len(candCols) == 0 {
			continue
		}
		candTypes := cand.GetRecordTypes()
		if len(candTypes) == 0 || candTypes[0] != recordTypes[0] {
			continue
		}
		// Same boundary resolution as the PK arm: the index definition names
		// its first column, that name is resolved once against the inner leg's
		// row layout, and it dies there.
		idxIdent, idxResolved := values.OrdinalOfNameIn(innerLayout, candCols[0])
		if !idxResolved {
			continue
		}
		for _, pred := range preds {
			comparisonRange, retainedWindow, rangeOK, admitted, admitErr := r.matchExistsFastPathComparisonRange(
				pred, outerSourceCorrelation, outerCorrelation, innerCorrelation,
				idxIdent, innerFrontier, wholeOuterBinding, outerLayout,
			)
			if admitErr != nil {
				call.Fail(admitErr)
				return true
			}
			if !admitted || !rangeOK {
				continue
			}
			// Build correlated index scan.
			indexPlan, indexErr := plans.NewRecordQueryIndexPlan(
				cand.CandidateName(),
				[]*predicates.ComparisonRange{comparisonRange},
				recordTypes, innerScan.GetFlowedType(), false,
			)
			if indexErr != nil {
				call.Fail(indexErr)
				return true
			}
			// A BY_VALUE fetching scan, so it carries the connection's method as
			// the candidates' scans do.
			correlatedIndexScan := stampIndexMetadata(cand, indexPlan).
				WithIndexFetchMethod(call.Context.GetPlannerConfiguration().IndexFetchMethod)

			requiresExactOuter := exactOuterAuthority || outerLayoutDependent || retainedWindow ||
				outerCorrelation != outerSourceCorrelation
			r.yieldExistsFlatMap(
				call, resultValue, outerPlan, correlatedIndexScan,
				outerCorrelation, innerCorrelation, outerExpr, innerExpr,
				hasExistsFilter, negated,
				requiresExactOuter,
				requiresExactOuter,
				pred, preds,
			)
			return true
		}
	}
	return false
}

func (r *ImplementNestedLoopJoinRule) matchExistsFastPathComparisonRange(
	pred predicates.QueryPredicate,
	outerSourceCorrelation, outerCorrelation, innerCorrelation values.CorrelationIdentifier,
	keyIdent values.ColumnIdentity,
	innerFrontier values.OrdinalDomain,
	wholeOuterBinding values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
) (comparisonRange *predicates.ComparisonRange, retainedWindow bool, rangeOK bool, admitted bool, err error) {
	cp, ok := pred.(*predicates.ComparisonPredicate)
	if !ok || cp.Comparison.Type != predicates.ComparisonEquals {
		return nil, false, false, false, nil
	}
	if cp.Operand == nil || cp.Comparison.Operand == nil {
		return nil, false, false, false, nil
	}
	outerVal := r.matchJoinPKPredicate(
		cp, outerCorrelation, innerCorrelation, keyIdent, innerFrontier,
	)
	if outerVal == nil && outerSourceCorrelation != outerCorrelation {
		outerVal = r.matchJoinPKPredicate(
			cp, outerSourceCorrelation, innerCorrelation, keyIdent, innerFrontier,
		)
	}
	if outerVal == nil {
		return nil, false, false, false, nil
	}
	normalizedOuter, operandCorrelation, retainedWindow, admitted, admitErr := admitCorrelatedFastPathOuterValue(
		outerVal, wholeOuterBinding, outerLayout,
	)
	if admitErr != nil {
		return nil, false, false, false, admitErr
	}
	if !admitted {
		return nil, false, false, false, nil
	}
	comparisonRange, ok = correlatedExistsComparisonRange(
		normalizedOuter, operandCorrelation,
	)
	return comparisonRange, retainedWindow, ok, true, nil
}

// yieldExistsFlatMap assembles and yields the pure-map FlatMap for an
// EXISTS subquery whose correlation has been pushed into `correlatedInner`
// (a parameterized PK/index scan). The inner is wrapped:
//
//	correlatedInner [| inner-residual filter] | FirstOrDefault(NULL)
//	  [| residual existential filter (QOV IS NOT NULL / IS NULL)]
//
// The existential residual is omitted for a projected-only EXISTS
// (hasExistsFilter == false), where the boolean is computed by the map's
// resultValue instead.
func (r *ImplementNestedLoopJoinRule) yieldExistsFlatMap(
	call *ExpressionRuleCall,
	resultValue values.Value,
	outerPlan plans.RecordQueryPlan,
	correlatedInner plans.RecordQueryPlan,
	outerCorrelation, innerCorrelation values.CorrelationIdentifier,
	outerExpr, innerExpr expressions.RelationalExpression,
	hasExistsFilter, negated bool,
	pinOuter bool,
	restrictOrderingVariants bool,
	matchedPredicate predicates.QueryPredicate,
	allPredicates []predicates.QueryPredicate,
) {
	var innerResiduals, outerResiduals []predicates.QueryPredicate
	for _, predicate := range allPredicates {
		if predicate == matchedPredicate {
			continue
		}
		if _, ok := predicates.GetCorrelatedToOfPredicate(
			predicate,
		)[innerCorrelation]; ok {
			innerResiduals = append(innerResiduals, predicate)
		} else {
			outerResiduals = append(outerResiduals, predicate)
		}
	}

	// ALIAS CONTRACT — PRESERVE (NamedPhysicalQuantifier over
	// outerCorrelation/innerCorrelation), never fresh. The FOD inner reports its
	// correlation to outerCorrelation; Reference.GetCorrelatedTo subtracts each
	// member's quantifier aliases from its children's correlations, so a fresh
	// alias fails to subtract it and a COMPLETED correlated-EXISTS FlatMap leaks
	// outerCorrelation upward → an enclosing multiway join sees the subplan as
	// still externally correlated and skips valid alternatives (the EXISTS twin
	// of the yieldGeneralFlatMap leak). This is the OPPOSITE of
	// implementExistentialSelect's chain, which must mint FRESH aliases — see the
	// two-sites-two-contracts note in buildCorrelatedFlatMapPlan. The distinction
	// is not cosmetic and neither site may be "harmonized" onto the other.
	//
	// The BASE quantifiers deliberately keep ranging over outerExpr/innerExpr's
	// interned groups. correlatedInner is a SARG-pushed rewrite of innerExpr's
	// scan, so the base edge still diverges — but repairing it means REPLACING
	// the reference with a fresh singleton rather than wrapping it, which
	// destroys the alternatives the group holds. That is the exact move that
	// regressed the IN-join rule (RFC-183 §13); only ADD reachability here.
	// pinOuter is the narrow exception: a correlated operand has been normalized
	// to a retained source proved by this exact outer member (including a source
	// revealed only by a selected-child FlatMap relink), or collision handling
	// has minted a distinct whole-row binding from this member's layout. The
	// member is then part of executable identity, so keeping a live replaceable
	// edge would be a plan/operand mismatch rather than useful enumeration.
	rightQ := expressions.NamedPhysicalQuantifier(innerCorrelation, call.MemoizeExpression(innerExpr))
	rightQ, err := buildExistsCompensationChain(
		call, rightQ, correlatedInner, innerCorrelation, innerResiduals,
		hasExistsFilter, negated, true,
	)
	if err != nil {
		call.Fail(err)
		return
	}

	outerRef := call.MemoizeExpression(outerExpr)
	if pinOuter {
		outerRef = call.MemoizeFinalExpression(outerExpr)
	}
	leftQ := expressions.NamedPhysicalQuantifier(outerCorrelation, outerRef)

	if len(outerResiduals) > 0 {
		ofInnerQ := expressions.NamedPhysicalQuantifier(leftQ.GetAlias(),
			call.MemoizeFinalExpression(outerPlan))
		outerFilter, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(ofInnerQ, outerResiduals, outerCorrelation)
		if err != nil {
			call.Fail(err)
			return
		}
		leftQ = expressions.NamedPhysicalQuantifier(outerCorrelation,
			call.MemoizeFinalExpression(outerFilter))
	}

	// The EXISTS FlatMap is its own cascades expression carrying its outer (leftQ)
	// and inner (rightQ) memo edges directly (RFC-184 W2, no physicalFlatMapWrapper).
	flatMapPlan, err := plans.NewRecordQueryFlatMapPlanFromQuantifiers(
		leftQ, rightQ,
		outerCorrelation, innerCorrelation,
		resultValue, true,
	)
	if err != nil {
		call.Fail(err)
		return
	}
	if restrictOrderingVariants {
		call.Yield(flatMapPlan)
	} else {
		r.yieldBinaryJoinWithOrderingVariants(call, flatMapPlan)
	}
}
