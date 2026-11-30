// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, MatchIntermediateRule.java,
// MatchCandidate.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// pendingSargable is a candidate placeholder binding collected during matching,
// mapped once every placeholder has folded its comparisons.
type pendingSargable struct {
	ph  *predicates.Placeholder
	cp  *predicates.ComparisonPredicate
	rng *predicates.ComparisonRange
}

type singleSourceMatchState struct {
	call             *ExpressionRuleCall
	queryExpr        expressions.RelationalExpression
	queryQ           expressions.Quantifier
	queryPreds       []predicates.QueryPredicate
	candidateSelect  *expressions.SelectExpression
	candidateQ       expressions.Quantifier
	candidate        MatchCandidate
	candidateRef     *expressions.Reference
	candidatePreds   []predicates.QueryPredicate
	candidateFilters []predicates.QueryPredicate
	paramBindings    map[values.CorrelationIdentifier]*predicates.ComparisonRange
	predMultiMap     *PredicateMultiMap
	hasOrResidual    bool
	budget           *matchIntermediateSearchBudget
}

// matchSingleSourceAgainstSelect handles the subsumption case where a
// single-source query Filter or pass-through Select is matched against a
// candidate SelectExpression with Placeholder predicates. This is the core of
// index matching: query predicates (ComparisonPredicates) bind to candidate
// Placeholders, producing parameter bindings (ComparisonRanges) that the
// physical index scan uses.
//
// Algorithm:
//  1. The query must have exactly one ForEach quantifier. The candidate must
//     have exactly one ForEach quantifier, plus only guarded, semantically dead
//     existential quantifiers. A child PartialMatch must link the two ForEach
//     legs.
//  2. For each candidate Placeholder, find a query
//     ComparisonPredicate whose operand references the same column.
//     If found, merge the comparison into a ComparisonRange and
//     record the binding. If not found, leave the Placeholder
//     unbound (empty range — the index column is unconstrained).
//  3. Build a PredicateMap recording which query predicate maps to
//     which candidate predicate. Build parameter bindings from the
//     ComparisonRanges.
//  4. Create a PartialMatch with the parameter bindings and
//     predicate map.
//
// Mirrors the predicate-mapping logic inside Java's
// SelectExpression.subsumedBy, narrowed to the Filter-vs-Select
// case that Go encounters alongside SelectMergeRule normalisation.
func matchSingleSourceAgainstSelect(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	queryPreds []predicates.QueryPredicate,
	candidateSelect *expressions.SelectExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	budget *matchIntermediateSearchBudget,
) {
	// Step 1: Match the query's single ForEach quantifier to the candidate's
	// single ForEach quantifier.
	queryQ, candidateQ, ok := matchSingleSourceQuantifiers(queryExpr, candidateSelect)
	if !ok {
		return
	}

	// Select a child PartialMatch linking the two child references whose bound
	// aliases COMPOSE with the single quantifier mapping. A child reference can
	// hold several matches for the same candidate child (different bound maps); a
	// correlated child may bind the query alias to a leg incompatible with this
	// mapping, so try each and take the first that composes — never let
	// partial-match insertion ORDER decide whether the subsumption matches. The
	// composed alias map is reused below (Java only combines COMPATIBLE bound
	// maps).
	queryChildRef := queryQ.GetRangesOver()
	candidateChildRef := candidateQ.GetRangesOver()

	// Step 2: Match predicates. Try to bind each candidate
	// Placeholder with a query ComparisonPredicate.
	candidatePreds := candidateSelect.GetPredicates()
	paramBindings, pendingSargables, candidateFilters, matchedQueryPreds, ok := bindSingleSourcePlaceholders(
		queryPreds, candidatePreds, queryQ.GetAlias(), candidate,
	)
	if !ok {
		return
	}

	predMultiMap, hasOrResidual, ok := buildSingleSourcePredicateMap(
		queryPreds, pendingSargables, matchedQueryPreds,
	)
	if !ok {
		return
	}

	state := &singleSourceMatchState{
		call:             call,
		queryExpr:        queryExpr,
		queryQ:           queryQ,
		queryPreds:       queryPreds,
		candidateSelect:  candidateSelect,
		candidateQ:       candidateQ,
		candidate:        candidate,
		candidateRef:     candidateRef,
		candidatePreds:   candidatePreds,
		candidateFilters: candidateFilters,
		paramBindings:    paramBindings,
		predMultiMap:     predMultiMap,
		hasOrResidual:    hasOrResidual,
		budget:           budget,
	}

	// Every compatible child branch participates. A child can carry parameter
	// or other metadata that conflicts with the local predicate bindings; that
	// rejects only that branch, never later alternatives.
	forEachPartialMatchForCandidate(
		queryChildRef,
		candidate,
		func(child PartialMatch) bool {
			return state.matchChildBranch(child, candidateChildRef)
		},
	)
}

func matchSingleSourceQuantifiers(
	queryExpr expressions.RelationalExpression,
	candidateSelect *expressions.SelectExpression,
) (expressions.Quantifier, expressions.Quantifier, bool) {
	// A candidate Select may additionally own existential quantifiers, but only
	// when they are provably dead: an unmatched candidate ForEach can change
	// cardinality, and a referenced existential can filter or shape the
	// candidate, so neither can be skipped.
	//
	// This is the bounded, compensation-safe subset of Java's non-exact
	// SelectExpression subsumption that this single-source path can represent.
	// The full Java matcher also enumerates query-side subsets and
	// Existential→ForEach pairings; those require multi-match identity and
	// general predicate-implication infrastructure beyond this routine.
	queryQs := queryExpr.GetQuantifiers()
	candidateQs := candidateSelect.GetQuantifiers()
	if len(queryQs) != 1 || queryQs[0].Kind() != expressions.QuantifierForEach || len(candidateQs) == 0 {
		return expressions.Quantifier{}, expressions.Quantifier{}, false
	}
	switch candidateSelect.GetJoinType() {
	case expressions.JoinInner, expressions.JoinCross:
		// These join types do not encode directional/null-extension semantics.
	default:
		return expressions.Quantifier{}, expressions.Quantifier{}, false
	}

	candidateForEachIndex := -1
	skippedCandidateAliases := make(map[values.CorrelationIdentifier]struct{})
	for i, candidateQ := range candidateQs {
		switch candidateQ.Kind() {
		case expressions.QuantifierForEach:
			if candidateForEachIndex >= 0 {
				return expressions.Quantifier{}, expressions.Quantifier{}, false // every candidate ForEach must be matched
			}
			candidateForEachIndex = i
		case expressions.QuantifierExistential:
			skippedCandidateAliases[candidateQ.GetAlias()] = struct{}{}
		default:
			return expressions.Quantifier{}, expressions.Quantifier{}, false
		}
	}
	if candidateForEachIndex < 0 {
		return expressions.Quantifier{}, expressions.Quantifier{}, false
	}
	candidateQ := candidateQs[candidateForEachIndex]

	// A skipped existential is safe only when it is semantically inert. Check
	// every place at this node that could observe it, including tautological
	// predicates (the test is correlation-based, not predicate-class-based) and
	// dependencies of the selected ForEach leg.
	for skippedAlias := range skippedCandidateAliases {
		if _, referenced := values.GetCorrelatedToOfValue(candidateSelect.GetResultValue())[skippedAlias]; referenced {
			return expressions.Quantifier{}, expressions.Quantifier{}, false
		}
		if _, dependency := candidateQ.GetCorrelatedTo()[skippedAlias]; dependency {
			return expressions.Quantifier{}, expressions.Quantifier{}, false
		}
		for _, candidatePredicate := range candidateSelect.GetPredicates() {
			if _, referenced := predicates.GetCorrelatedToOfPredicate(candidatePredicate)[skippedAlias]; referenced {
				return expressions.Quantifier{}, expressions.Quantifier{}, false
			}
		}
	}

	// The matched query/candidate quantifiers must have compatible edges, exactly
	// as the structural bijection path checks — this subsumption route bypasses
	// that path, so without this a pass-through Select over a NULL-ON-EMPTY leg
	// could subsume an index candidate over a plain ForEach leg and a later
	// substitution would drop the null-extended row.
	if !quantifierEdgesCompatible(queryQs[0], candidateQ) {
		return expressions.Quantifier{}, expressions.Quantifier{}, false
	}
	return queryQs[0], candidateQ, true
}

func bindSingleSourcePlaceholders(
	queryPreds []predicates.QueryPredicate,
	candidatePreds []predicates.QueryPredicate,
	sourceAlias values.CorrelationIdentifier,
	candidate MatchCandidate,
) (
	map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	[]pendingSargable,
	[]predicates.QueryPredicate,
	map[predicates.QueryPredicate]bool,
	bool,
) {
	paramBindings := make(map[values.CorrelationIdentifier]*predicates.ComparisonRange)
	// Track which query predicates were bound to a placeholder (sargable).
	// The rest become residual filters (Java: a query predicate with no
	// candidate match maps to a tautology candidate with an ofPredicate
	// compensation that re-applies it as a filter — SelectExpression.subsumedBy
	// → QueryPredicate.findImpliedMappings).
	matchedQueryPreds := make(map[predicates.QueryPredicate]bool, len(queryPreds))

	// Candidate bindings collected during the placeholder loop, finalized only
	// after the scan prefix is computed (see the reconciliation after the loop).
	var pendingSargables []pendingSargable
	var candidateFilters []predicates.QueryPredicate

	for _, candPred := range candidatePreds {
		ph, ok := candPred.(*predicates.Placeholder)
		if !ok {
			// A candidate predicate that filters rows cannot be ignored: the
			// candidate would then produce a subset of the query and no
			// compensation can restore the eliminated records. Discharge each
			// filter by implication after composing the child's alias bindings.
			if predicates.IsTautology(candPred) {
				continue
			}
			candidateFilters = append(candidateFilters, candPred)
			continue
		}

		// Every unmatched query comparison that binds this placeholder folds
		// into ONE range (foldPlaceholderBindings — Java's sargable, spelled
		// over Go's one-comparison-per-predicate leaves): `a >= 2 AND a < 5`
		// is one two-sided range, not a bound plus a residual, and
		// `a = 1 AND a > 0` binds the equality with `a > 0` re-applied as a
		// filter. The comparisons that do not fit are left unmatched and
		// become residuals below.
		var bound []placeholderBinding
		for _, queryPred := range queryPreds {
			cp, ok := queryPred.(*predicates.ComparisonPredicate)
			if !ok {
				continue
			}
			if matchedQueryPreds[queryPred] {
				continue // already bound to an earlier placeholder
			}

			// Index/PK matching is COMMUTATIVE: a join predicate `outer.fk =
			// inner.pk` constrains inner.pk exactly as `inner.pk = outer.fk`
			// does. The predicate is stored in SQL operand order, so for the
			// matched (inner) source the local column may sit on EITHER side. Try
			// the as-written orientation (column on the LHS), then the commuted
			// one (column on the RHS, operator flipped via ComparisonType.Commute).
			// tryFlatMapPlan hand-rolled this both-orientation probe for the inner
			// PK scan (matchJoinPKPredicate); the data-access path must do the same
			// so a join inner's correlated PK/index predicate SARGs into a bare
			// scan (Java's Value-based predicate matching is inherently
			// commutative). The CRUCIAL effect: the join predicate binds as a
			// sargable scan BOUND (residual-free, marked matched below so the
			// residual loop skips it), so the compensation is "noCompensationNeeded"
			// (Java PredicateWithValueAndRanges.java:423-432) and
			// DataAccessForMatchPartition returns a bare PHYSICAL probe — not a
			// LogicalFilter carrying an outer-correlated residual that
			// compensationSafeForYield must reject.
			rng := bindOrientedComparison(cp, ph, sourceAlias)
			if rng == nil {
				continue
			}
			bound = append(bound, placeholderBinding{
				pred:       queryPred,
				cp:         cp,
				comparison: rng.GetComparisons()[0],
			})
		}

		merged, members := foldPlaceholderBindings(bound)
		if len(members) == 0 {
			// Unbound Placeholder — index column is unconstrained.
			paramBindings[ph.GetParameterAlias()] = predicates.EmptyComparisonRange()
			continue
		}
		paramBindings[ph.GetParameterAlias()] = merged
		for _, member := range members {
			matchedQueryPreds[member.pred] = true
			// Every member carries the SAME merged range, which is what lets
			// the predicate map admit them as one fold group.
			pendingSargables = append(pendingSargables, pendingSargable{ph: ph, cp: member.cp, rng: merged})
		}
	}

	// Whether a binding is consumed by the scan prefix is decided when the
	// complete match is compensated, against the prefix of ALL its bindings
	// (Java's PredicateWithValueAndRanges compensation reads the root
	// boundParameterPrefixMap): this Select may be a fan-out candidate's inner
	// Select, whose element column follows a column an enclosing match binds.
	// A binding outside the prefix — a vector PARTITION inequality, a column
	// after an unbound one — is then re-applied as a residual, never dropped.
	if !candidateBindingRangesEligible(candidate, paramBindings) {
		return nil, nil, nil, nil, false
	}
	return paramBindings, pendingSargables, candidateFilters, matchedQueryPreds, true
}

func buildSingleSourcePredicateMap(
	queryPreds []predicates.QueryPredicate,
	pendingSargables []pendingSargable,
	matchedQueryPreds map[predicates.QueryPredicate]bool,
) (*PredicateMultiMap, bool, bool) {
	predicateMapBuilder := NewPredicateMapBuilder()
	boundCount := 0
	for _, pb := range pendingSargables {
		alias := pb.ph.GetParameterAlias()
		mapping := RegularMappingBuilder(pb.cp, pb.cp, pb.ph).
			SetSargable(alias, pb.rng).
			setKnownPredicateCompensation(
				selectSubsumptionSargablePredicateCompensation(pb.cp, alias),
				"select-sargable-prefix",
			).
			Build()
		predicateMapBuilder.Put(pb.cp, mapping)
		boundCount++
	}

	// Residual predicates: any query predicate not bound to a placeholder
	// must be re-applied as a filter over the index scan (Java's residual
	// PredicateMapping with PredicateCompensationFunction.ofPredicate). A
	// match is produced even if EVERY predicate is residual (Java
	// SelectExpression.subsumedBy always produces the match; the resulting
	// full-index-scan is dominated by the table scan via cost/Pareto
	// pruning). Without this, the residual would be silently dropped →
	// wrong rows.
	residualCount := 0
	hasOrResidual := false
	for _, queryPred := range queryPreds {
		if matchedQueryPreds[queryPred] {
			continue
		}
		residualPred := queryPred
		if _, isOr := residualPred.(*predicates.OrPredicate); isOr {
			hasOrResidual = true
		}
		mapping := RegularMappingBuilder(
			residualPred,
			residualPred,
			predicates.NewConstantPredicate(predicates.TriTrue),
		).setKnownPredicateCompensation(
			reapplyResidualCompensation(residualPred),
			"residual",
		).Build()
		predicateMapBuilder.Put(residualPred, mapping)
		residualCount++
	}

	// Build the predicate map. BuildMaybe returns nil on conflicts
	// (not expected for a single-source expression). A nil result
	// with bound predicates means we hit a mapping conflict — bail.
	if boundCount == 0 && residualCount == 0 {
		return nil, hasOrResidual, true
	}
	predMap := predicateMapBuilder.BuildMaybe()
	if predMap == nil {
		return nil, false, false
	}
	return &predMap.PredicateMultiMap, hasOrResidual, true
}

func (s *singleSourceMatchState) matchChildBranch(
	child PartialMatch,
	candidateChildRef *expressions.Reference,
) bool {
	if !s.budget.chargeState() {
		return false
	}
	childMatch, ok := child.(*PartialMatchImpl)
	if !ok ||
		childMatch.GetCandidateRef().Canonical() !=
			candidateChildRef.Canonical() {
		return true
	}
	aliasBuilder := NewAliasMapBuilder()
	if !aliasBuilder.PutAllChecked(childMatch.GetBoundAliasMap()) ||
		!aliasBuilder.PutChecked(
			s.queryQ.GetAlias(),
			s.candidateQ.GetAlias(),
		) {
		return true
	}
	boundAliasMap := aliasBuilder.Build()

	// A filtered candidate may omit rows only when the query implies
	// every stored filter. Keep the query's existing scan/residual
	// mappings: proving candidate eligibility does not discharge a
	// stricter query predicate.
	implied, keepSearching := s.candidateFiltersImplied(boundAliasMap)
	if !keepSearching {
		return false
	}
	if !implied {
		return true
	}

	// OR-term hints need the child's composed aliases, but leave the
	// scan prefix and whole-OR residual compensation unchanged.
	matchedPredicateMap := s.predMultiMap
	if s.hasOrResidual {
		var resolved bool
		matchedPredicateMap, resolved, keepSearching = s.resolveOrResidualHints(boundAliasMap)
		if !keepSearching {
			return false
		}
		if !resolved {
			return true
		}
	}

	// This alias-compatible child is now a semantic match attempt.
	// Charge before value matching and metadata merge so a rejected
	// branch consumes the same bounded-work unit as a successful one.
	if !s.budget.chargeState() {
		return false
	}

	// MaxMatchMap between the query's result value and the candidate
	// SelectExpression's result value (Java SelectExpression.subsumedBy).
	// Mandatory — see buildMatchMaxMatchMap.
	mmm := buildMatchMaxMatchMap(
		s.queryExpr.GetResultValue(),
		s.candidateSelect.GetResultValue(),
		boundAliasMap,
	)
	mi, ok := tryMergeRegularMatchInfo(
		boundAliasMap,
		[]quantifierPartialMatch{{
			quantifier:   s.queryQ,
			partialMatch: childMatch,
		}},
		s.paramBindings,
		matchedPredicateMap,
		mmm,
		EmptyGroupByMappings(),
		nil,
		nil,
	)
	if !ok {
		return true
	}

	pm := NewPartialMatch(
		boundAliasMap,
		s.candidate,
		s.call.Reference,
		s.queryExpr,
		s.candidateRef,
		mi,
	)
	if s.budget.recordResult(pm) {
		AddPartialMatchForCandidate(s.call.Reference, s.candidate, pm)
	}
	return !s.budget.shouldStop()
}

// candidateFiltersImplied verifies that a filtered candidate omits rows only
// when the query implies every stored filter, keeping the query's existing
// scan/residual mappings.
func (s *singleSourceMatchState) candidateFiltersImplied(boundAliasMap *AliasMap) (implied bool, keepSearching bool) {
	candidateQs := s.candidateSelect.GetQuantifiers()
	for _, candidateFilter := range s.candidateFilters {
		filterImplied := false
		for _, queryPredicate := range s.queryPreds {
			if !s.budget.chargeState() {
				return false, false
			}
			if _, ok := selectSubsumptionPredicateImpliedMappingMaybe(
				queryPredicate, queryPredicate, candidateFilter, candidateQs, boundAliasMap,
			); ok {
				filterImplied = true
				break
			}
		}
		if !filterImplied {
			return false, true
		}
	}
	return true, true
}

// resolveOrResidualHints computes OR-term hints using the child's composed
// aliases while leaving the scan prefix and whole-OR residual compensation unchanged.
func (s *singleSourceMatchState) resolveOrResidualHints(
	boundAliasMap *AliasMap,
) (out *PredicateMultiMap, ok bool, keepSearching bool) {
	candidateQs := s.candidateSelect.GetQuantifiers()
	builder := NewPredicateMultiMapBuilder()
	for _, entry := range s.predMultiMap.Entries() {
		mapping := entry.Mapping
		if _, isOr := entry.Predicate.(*predicates.OrPredicate); isOr {
			for _, candidatePredicate := range s.candidatePreds {
				if _, isPlaceholder := candidatePredicate.(*predicates.Placeholder); !isPlaceholder {
					continue
				}
				if !s.budget.chargeState() {
					return nil, false, false
				}
				if hint, matched := selectSubsumptionPredicateImpliedMappingMaybe(
					entry.Predicate, entry.Predicate, candidatePredicate, candidateQs, boundAliasMap,
				); matched {
					mapping = hint
					break
				}
			}
		}
		builder.Put(entry.Predicate, mapping)
	}
	built := builder.BuildMaybe()
	if built == nil {
		return nil, false, true
	}
	return built, true, true
}
