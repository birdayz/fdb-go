// Portions derived from FoundationDB Record Layer (Compensation.java,
// LinkedIdentitySet.java, LinkedIdentityMap.java, TranslationMap.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// Apply
// ---------------------------------------------------------------------------

// Apply applies this compensation to a relational expression by wrapping it
// with residual predicate filters. It returns false when the compensation
// cannot be applied faithfully; callers must discard that match.
//
// translationMapFunc, given the realized base-quantifier alias, yields a
// TranslationMap that rebases compensated predicates from the candidate's
// top alias to the realized alias. The realized base quantifier is created
// with the matched query-side ForEach alias (matchedForEachAlias) — exactly
// as Java does — so the compensation expression flows under the SAME alias
// the surrounding query graph already correlates to. Allocating a fresh
// alias here instead orphans the access from outer correlations (the outer
// join's reference to the matched source no longer resolves), which is how
// a dual-correlation join collapsed to Fetch(<nil>) and returned 0 rows.
//
// Ports Java's Compensation.ForMatch.apply — full implementation
// including the else-branch (multi-join compensation with unmatched
// ForEach quantifiers pulled up into a new SelectExpression).
func (c *ForMatchCompensation) Apply(
	memoizer Memoizer,
	expr expressions.RelationalExpression,
	translationMapFunc TranslationMapFunc,
) (expressions.RelationalExpression, bool) {
	// Java verifies this precondition before touching the expression. In Go,
	// infeasibility is an expected planner branch, so report it instead of
	// panicking or silently returning an under-compensated expression.
	if c.IsImpossible() {
		return nil, false
	}

	// A cardinality-only child is not filtering compensation, but it still
	// has to run at its own match level before this level's residuals.
	if compensationIsPreFinalNeeded(c.childCompensation) {
		child, ok := c.childCompensation.(*ForMatchCompensation)
		if !ok {
			return nil, false
		}
		expr, ok = child.Apply(memoizer, expr, translationMapFunc)
		if !ok {
			return nil, false
		}
	}

	if !c.isLocalFilteringNeeded() && !c.requiresPrimaryKeyDistinct {
		return expr, true
	}

	// Local filtering and distinct both rebuild the stream on the single
	// matched query-side ForEach alias. Validate that alias before making any
	// local change.
	matchedForEachAlias, ok := c.MatchedForEachAliasMaybe()
	if !ok {
		return nil, false
	}

	// matchedForEachAlias is the matched query-side ForEach alias (Java
	// getMatchedForEachAlias). Both the rebase translation map and the
	// realized base quantifier are keyed to it.
	var translationMap TranslationMap = EmptyTranslationMap()
	if !c.predicateCompensationMap.IsEmpty() && translationMapFunc != nil {
		translationMap = translationMapFunc(matchedForEachAlias)
	}

	compensatedPreds, compensable := c.predicateCompensationMap.ApplyCompensations(translationMap)
	if !compensable {
		return nil, false
	}

	compensatedCorrelations := collectCompensatedCorrelations(compensatedPreds)
	toBePulledUp := c.pullUpQuantifiers(compensatedCorrelations)

	if len(compensatedPreds) > 0 || len(toBePulledUp) > 0 {
		expr, ok = applyFilteringCompensation(memoizer, expr, matchedForEachAlias, compensatedPreds, toBePulledUp)
		if !ok {
			return nil, false
		}
	}

	if c.requiresPrimaryKeyDistinct {
		// Distinct belongs after every child and local residual filter, but
		// before ApplyFinal reshapes the row and can hide its primary key.
		unique, err := expressions.NewRequiredLogicalUniqueExpression(
			expressions.NamedForEachQuantifier(matchedForEachAlias, memoizer.MemoizeUnknownExpression(expr)),
		)
		if err != nil {
			return nil, false
		}
		expr = unique
	}

	return expr, true
}

// collectCompensatedCorrelations collects correlations referenced by compensated predicates.
func collectCompensatedCorrelations(
	compensatedPreds []predicates.QueryPredicate,
) map[values.CorrelationIdentifier]struct{} {
	compensatedCorrelations := make(map[values.CorrelationIdentifier]struct{})
	for _, pred := range compensatedPreds {
		for alias := range predicates.GetCorrelatedToOfPredicate(pred) {
			compensatedCorrelations[alias] = struct{}{}
		}
	}
	return compensatedCorrelations
}

// pullUpQuantifiers determines which quantifiers must be "pulled up"
// (re-introduced into the compensation expression).
func (c *ForMatchCompensation) pullUpQuantifiers(
	compensatedCorrelations map[values.CorrelationIdentifier]struct{},
) []expressions.Quantifier {
	var toBePulledUp []expressions.Quantifier

	// Matched existential quantifiers referenced by compensation
	// predicates must be pulled up (partial EXISTS match).
	for _, q := range c.matchedQuantifiers {
		if q.Kind() == expressions.QuantifierExistential {
			if _, referenced := compensatedCorrelations[q.GetAlias()]; referenced {
				toBePulledUp = append(toBePulledUp, q)
			}
		}
	}

	// Unmatched ForEach quantifiers affect cardinality — must be
	// retained. Unmatched existential quantifiers are pulled up only
	// if referenced by compensation predicates.
	for _, q := range c.unmatchedQuantifiers {
		if q.Kind() == expressions.QuantifierForEach {
			toBePulledUp = append(toBePulledUp, q)
		} else if q.Kind() == expressions.QuantifierExistential {
			if _, referenced := compensatedCorrelations[q.GetAlias()]; referenced {
				toBePulledUp = append(toBePulledUp, q)
			}
		}
	}

	return toBePulledUp
}

func applyFilteringCompensation(
	memoizer Memoizer,
	expr expressions.RelationalExpression,
	matchedForEachAlias values.CorrelationIdentifier,
	compensatedPreds []predicates.QueryPredicate,
	toBePulledUp []expressions.Quantifier,
) (expressions.RelationalExpression, bool) {
	// Create the base quantifier over the compensated expression, reusing
	// the matched query-side ForEach alias (Java: Quantifier.forEach(ref,
	// matchedForEachAlias)). The residual predicates already reference this
	// alias for scan-record columns, and the surrounding graph correlates to
	// it, so reusing it keeps both linkages intact.
	newBaseQ := expressions.NamedForEachQuantifier(matchedForEachAlias, memoizer.MemoizeUnknownExpression(expr))

	if len(toBePulledUp) == 0 {
		// Then-branch: simple filter, no join needed.
		filtered, err := expressions.NewLogicalFilterExpression(compensatedPreds, newBaseQ)
		if err != nil {
			return nil, false
		}
		return filtered, true
	}

	// Else-branch: build a SelectExpression that joins the base scan
	// with the pulled-up quantifiers and applies compensation predicates.
	builder := NewGraphExpansionBuilder()
	builder.AddQuantifier(newBaseQ)
	for _, q := range toBePulledUp {
		builder.AddQuantifier(q)
	}
	for _, pred := range compensatedPreds {
		builder.AddPredicate(pred)
	}
	expansion := builder.Build()
	sealed := expansion.Seal()
	flowed, err := newBaseQ.RequireFlowedObjectValue()
	if err != nil {
		return nil, false
	}
	selected, err := sealed.BuildSelectWithResultValue(flowed)
	if err != nil {
		return nil, false
	}
	return selected, true
}

// ApplyFinal applies the result (shape) compensation by wrapping the
// expression in a SelectExpression with the translated result value. It
// returns false when a needed final compensation cannot be applied faithfully.
//
// Ports Java's Compensation.WithSelectCompensation.applyFinal which
// uses GraphExpansion.builder().addQuantifier(base).build()
// .buildSelectWithResultValue(resultValue).
func (c *ForMatchCompensation) ApplyFinal(
	memoizer Memoizer,
	expr expressions.RelationalExpression,
	translationMapFunc TranslationMapFunc,
) (expressions.RelationalExpression, bool) {
	if !c.resultCompensationFn.IsNeeded() {
		return expr, true
	}
	if c.IsImpossible() {
		return nil, false
	}
	matchedForEachAlias, ok := c.MatchedForEachAliasMaybe()
	if !ok {
		return nil, false
	}
	var translationMap TranslationMap = EmptyTranslationMap()
	if translationMapFunc != nil {
		translationMap = translationMapFunc(matchedForEachAlias)
	}
	resultVal := c.resultCompensationFn.ApplyCompensationForResult(translationMap)
	if resultVal == nil {
		return nil, false
	}
	// Reuse the matched query-side ForEach alias for the realized base
	// quantifier (Java: Quantifier.forEach(ref, matchedForEachAlias)), so the
	// translated result value (keyed to that alias) resolves against it.
	newBaseQ := expressions.NamedForEachQuantifier(matchedForEachAlias, memoizer.MemoizeUnknownExpression(expr))
	builder := NewGraphExpansionBuilder()
	builder.AddQuantifier(newBaseQ)
	expansion := builder.Build()
	sealed := expansion.Seal()
	selected, err := sealed.BuildSelectWithResultValue(resultVal)
	if err != nil {
		return nil, false
	}
	return selected, true
}

// ApplyAllNeeded applies both filter compensation (Apply) and result
// compensation (ApplyFinal) as needed. This is the primary entry point for
// applying compensation to a plan expression; false makes the data-access
// alternative non-viable.
//
// Ports Java's Compensation.applyAllNeededCompensations.
func (c *ForMatchCompensation) ApplyAllNeeded(
	memoizer Memoizer,
	expr expressions.RelationalExpression,
	translationMapFunc TranslationMapFunc,
) (expressions.RelationalExpression, bool) {
	if c.IsImpossible() {
		return nil, false
	}
	var ok bool
	if c.isPreFinalNeeded() {
		expr, ok = c.Apply(memoizer, expr, translationMapFunc)
		if !ok {
			return nil, false
		}
	}
	if c.IsFinalNeeded() {
		expr, ok = c.ApplyFinal(memoizer, expr, translationMapFunc)
		if !ok {
			return nil, false
		}
	}
	return expr, true
}
