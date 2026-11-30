// Portions derived from FoundationDB Record Layer (SelectExpression.java,
// PredicateWithValueAndRanges.java, MatchIntermediateRule.java,
// MatchCandidate.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"math"
	"reflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// MatchIntermediateRule is the Cascades rule that matches non-leaf
// query expressions (those with quantifiers) against candidate
// expressions by composing child PartialMatches. For every query
// expression with at least one quantifier, the rule:
//
//  1. Collects the child References from the expression's quantifiers.
//  2. Finds which MatchCandidates have PartialMatches on those child
//     References (seeded by MatchLeafRule or earlier
//     MatchIntermediateRule firings).
//  3. For each such candidate, walks upward through the candidate's
//     Traversal to find parent expressions that reference the
//     candidate-side References from those PartialMatches.
//  4. Attempts a structural match between the query expression and
//     each candidate parent expression, verifying that every quantifier
//     pair is backed by a child PartialMatch.
//  5. On match, creates a new composite PartialMatch and stores it on
//     the query Reference.
//
// This rule propagates matches upward from leaves, enabling multi-level
// expression trees to be matched against candidate (index) expression
// trees. It prepares AdjustMatchRule and physical-implementation rules
// to produce index-scan plans.
//
// Ports Java's
// com.apple.foundationdb.record.query.plan.cascades.rules.MatchIntermediateRule.
// Like Java's RelationalExpression.match(), the structural path enumerates
// dependency-sound quantifier bijections and every compatible child-match
// branch. A strict shared visit budget may truncate the deterministic search as
// a safe optimization miss; it never falls back to positional pairing or
// relaxes a semantic gate.
type MatchIntermediateRule struct {
	matcher *ExpressionMatcher[expressions.RelationalExpression]
}

// NewMatchIntermediateRule constructs a MatchIntermediateRule.
func NewMatchIntermediateRule() *MatchIntermediateRule {
	return &MatchIntermediateRule{
		matcher: NewExpressionMatcher[expressions.RelationalExpression]("match_intermediate").WithRootPredicate(
			func(expr expressions.RelationalExpression) bool { return len(expr.GetQuantifiers()) > 0 },
		),
	}
}

// ConstraintDependencies mirrors Java's constraint-independent matching rule.
func (r *MatchIntermediateRule) ConstraintDependencies() []any { return nil }

// Matcher admits non-leaves of any expression type; leaves cannot compose child matches.
func (r *MatchIntermediateRule) Matcher() matching.BindingMatcher { return r.matcher }

// OnMatch implements the intermediate matching logic. It collects
// child References, finds candidates with child PartialMatches, walks
// upward through each candidate's Traversal, and attempts structural
// matching at each candidate parent expression.
func (r *MatchIntermediateRule) OnMatch(call *ExpressionRuleCall) {
	expr := call.Bindings.Get(r.matcher).(expressions.RelationalExpression)

	// Only match non-leaf expressions (those with quantifiers).
	quantifiers := expr.GetQuantifiers()
	if len(quantifiers) == 0 {
		return // leaf — handled by MatchLeafRule
	}

	ctx := call.Context
	if ctx == nil {
		return
	}

	// Collect child references from all quantifiers.
	rangesOverRefs := make([]*expressions.Reference, 0, len(quantifiers))
	for _, q := range quantifiers {
		if ref := q.GetRangesOver(); ref != nil {
			rangesOverRefs = append(rangesOverRefs, ref)
		}
	}
	if len(rangesOverRefs) == 0 {
		return
	}

	// Form union of all match candidates that have PartialMatches on
	// any of the child references. This mirrors Java's:
	//   childMatchCandidates.addAll(rangesOverGroup.getMatchCandidates())
	candidateSet := make(map[MatchCandidate]struct{})
	candidates := make([]MatchCandidate, 0)
	for _, childRef := range rangesOverRefs {
		for _, cand := range GetPartialMatchCandidatesTyped(childRef) {
			if _, seen := candidateSet[cand]; seen {
				continue
			}
			candidateSet[cand] = struct{}{}
			candidates = append(candidates, cand)
		}
	}

	// For each candidate, find parent expressions in the candidate's
	// traversal that reference the candidate-side refs from the child
	// PartialMatches. This mirrors Java's
	// MatchCandidate.findReferencingExpressions.
	for _, candidate := range candidates {
		traversal := candidate.GetTraversal()
		if traversal == nil {
			continue
		}

		referencingExpressions := findReferencingExpressionsForCandidate(
			rangesOverRefs, candidate, traversal,
		)

		// For each (candidateRef, candidateExpr) pair, attempt to
		// match the query expression against the candidate expression.
		for _, parent := range referencingExpressions {
			matchIntermediateWithCandidate(
				call, expr, candidate, parent.ref, parent.expr,
			)
		}
	}
}

// Scheduling uses this only after child matching has settled. Consult actual
// child matches, including candidates not declared by the PlanContext.
func hasIntermediateMatchCandidate(expr expressions.RelationalExpression) bool {
	for _, q := range expr.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		for _, candidate := range GetPartialMatchCandidatesTyped(ref) {
			traversal := candidate.GetTraversal()
			if traversal == nil {
				continue
			}
			for _, raw := range ref.GetPartialMatchesFor(candidate) {
				match, ok := raw.(*PartialMatchImpl)
				if !ok {
					continue
				}
				for _, parent := range traversal.GetParentRefPairs(match.GetCandidateRef()) {
					if intermediateOperatorsMayMatch(expr, parent.expr) {
						return true
					}
				}
			}
		}
	}
	return false
}

func intermediateOperatorsMayMatch(query, candidate expressions.RelationalExpression) bool {
	// These implementations require the same concrete type for structural
	// equality and have no subsumption route. Custom query types remain eligible.
	switch query.(type) {
	case *expressions.LogicalUniqueExpression, *expressions.LogicalUnionExpression,
		*plans.RecordQueryPredicatesFilterPlan, *plans.RecordQueryFetchFromPartialRecordPlan,
		*plans.RecordQueryUnorderedUnionPlan, *plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		return reflect.TypeOf(query) == reflect.TypeOf(candidate)
	default:
		return true
	}
}

// findReferencingExpressionsForCandidate implements Java's
// MatchCandidate.findReferencingExpressions: for each query-side child
// reference, retrieves the PartialMatches for the given candidate, then
// for each PartialMatch walks upward from the candidate-side reference
// to find the parent (ref, expr) pairs in the traversal.
//
// Returns pairs in first-discovery order. Preserving traversal order is
// load-bearing: the order becomes PartialMatch insertion order and eventually
// participates in deterministic equal-cost plan selection.
func findReferencingExpressionsForCandidate(
	queryChildRefs []*expressions.Reference,
	candidate MatchCandidate,
	traversal *Traversal,
) []refExprPair {
	var result []refExprPair

	type pairKey struct {
		ref  *expressions.Reference
		expr expressions.RelationalExpression
	}
	seen := make(map[pairKey]bool)

	for _, queryChildRef := range queryChildRefs {
		childMatches := GetPartialMatchesForCandidate(queryChildRef, candidate)
		for _, pm := range childMatches {
			pmi, ok := pm.(*PartialMatchImpl)
			if !ok {
				continue
			}
			candidateChildRef := pmi.GetCandidateRef()
			for _, parent := range traversal.GetParentRefPairs(candidateChildRef) {
				key := pairKey{ref: parent.ref, expr: parent.expr}
				if seen[key] {
					continue
				}
				seen[key] = true
				result = append(result, parent)
			}
		}
	}

	return result
}

// matchIntermediateWithCandidate attempts to match a query expression
// against a candidate expression at the intermediate (non-leaf) level.
// Checks structural equality of the expressions and verifies that
// every quantifier pair is backed by a child PartialMatch.
//
// The exact structural path consumes complete dependency-sound bijections.
// Select-to-Select subsumption additionally consumes the gated partial
// mappings admitted by RFC-190.4c. LogicalFilter-to-Select remains a bounded
// compatibility adapter for query shapes not yet normalized to Select.
func matchIntermediateWithCandidate(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	candidateExpr expressions.RelationalExpression,
) {
	// Structural and expression-specific subsumption are two routes for one
	// query/candidate-expression attempt, so they share one hard work/output
	// budget. Exhausting the structural route is a safe optimization miss; it
	// must not buy a second budget by falling through to the specialized path.
	budget := &matchIntermediateSearchBudget{}

	// Structural equality path: same expression type, same quantifier
	// count, structurally equal (ignoring children). A Select must still run
	// its semantic subsumption route after an exact match: the complete
	// structural mapping and a proper semantic subset are distinct useful
	// alternatives and share this one budget.
	structuralMatched := matchIntermediateStructural(
		call,
		queryExpr,
		candidate,
		candidateRef,
		candidateExpr,
		budget,
	)
	if budget.shouldStop() {
		return
	}

	// Subsumption path: LogicalFilterExpression subsumed by
	// SelectExpression. The query filters rows from a scan via
	// ComparisonPredicates; the candidate models the same scan via a
	// SelectExpression with Placeholder predicates. The query
	// predicates bind to the candidate's Placeholders, producing
	// parameter bindings (sargable ranges) that the index scan uses.
	//
	// This is the Go equivalent of Java's match-then-subsumedBy path
	// where SelectExpression.subsumedBy handles predicate-to-
	// Placeholder mapping. SelectMergeRule normalises
	// Select(Filter(scan)) into flat Select(scan, preds) during
	// EXPLORE, but this inline path remains for LogicalFilter nodes
	// that aren't nested under a SelectExpression.
	cs, candidateIsSelect := candidateExpr.(*expressions.SelectExpression)
	if !candidateIsSelect {
		return
	}

	if qs, queryIsSelect := queryExpr.(*expressions.SelectExpression); queryIsSelect {
		matchSelectSubsumption(
			call,
			qs,
			cs,
			candidate,
			candidateRef,
			budget,
		)
	}
	if budget.shouldStop() || structuralMatched {
		return
	}

	// Select-to-Select matching is owned by the general semantic consumer
	// above. Keep only the legacy LogicalFilter adapter for query shapes that
	// have not yet been normalized into a SelectExpression.
	if qe, queryIsFilter := queryExpr.(*expressions.LogicalFilterExpression); queryIsFilter {
		matchSingleSourceAgainstSelect(
			call,
			qe,
			qe.GetPredicates(),
			cs,
			candidate,
			candidateRef,
			budget,
		)
	}
}

// matchIntermediateStructural handles the original same-type structural
// equality matching. Returns true if a PartialMatch was created. A Select
// caller still runs the general semantic consumer under the same budget.
func matchIntermediateStructural(
	call *ExpressionRuleCall,
	queryExpr expressions.RelationalExpression,
	candidate MatchCandidate,
	candidateRef *expressions.Reference,
	candidateExpr expressions.RelationalExpression,
	budget *matchIntermediateSearchBudget,
) bool {
	queryQs := queryExpr.GetQuantifiers()
	candidateQs := candidateExpr.GetQuantifiers()

	if len(queryQs) != len(candidateQs) {
		return false
	}

	// Exact structural matching consumes only complete mappings. The separate
	// Select semantic consumer owns the predicate/cardinality/compensation
	// gates required for proper subsets.
	matched := false
	enumerateQuantifierMappings(
		queryQs,
		candidateQs,
		true,
		budget,
		func(mapping []quantifierMapping) bool {
			if tryIntermediateMapping(
				call,
				queryExpr,
				candidate,
				candidateRef,
				candidateExpr,
				queryQs,
				candidateQs,
				mapping,
				budget,
			) {
				matched = true
			}
			return !budget.shouldStop()
		},
	)
	return matched
}

// comparisonOrientation is one way to read a ComparisonPredicate as
// "column COMPARISON comparand": as-written (the LHS is the column) or commuted
// (the RHS is the column, operator flipped).
type comparisonOrientation struct {
	column     values.Value
	comparison predicates.Comparison
}

// comparisonOrientations returns the orientations to try when binding cp to a
// candidate placeholder. Index/PK matching is commutative, so the local column
// may be on either side of a join predicate. The as-written orientation is
// tried first (preserving behaviour for the common `column OP literal` shape);
// the commuted orientation is added only for a binary, commutable operator (the
// inner-leg join probe `outer.fk = inner.pk`, and the literal-on-the-left
// `5 = col`). Unary operators (IS [NOT] NULL) and non-commutable ones (IN,
// STARTS_WITH, LIKE) yield only the as-written orientation. Each orientation is
// a scan bound, so a promoted FLOAT column's constant bound is narrowed onto it.
func comparisonOrientations(cp *predicates.ComparisonPredicate) []comparisonOrientation {
	out := []comparisonOrientation{narrowPromotedFloatScanBound(comparisonOrientation{column: cp.Operand, comparison: cp.Comparison})}
	if cp.Comparison.Operand != nil {
		if flipped, ok := cp.Comparison.Type.Commute(); ok {
			commuted := cp.Comparison // copy preserves Escape and the other Comparison fields
			commuted.Type = flipped
			commuted.Operand = cp.Operand
			out = append(out, narrowPromotedFloatScanBound(comparisonOrientation{column: cp.Comparison.Operand, comparison: commuted}))
		}
	}
	return out
}

// bindOrientedComparison attempts to bind one of cp's operand orientations to
// the candidate placeholder ph as a sargable scan range over the matched source
// (sourceAlias). Returns the bound ComparisonRange, or nil if no orientation
// can SARG this placeholder. Each orientation must (1) be a sargable comparison
// type, (2) have its column operand be a column of the matched source — not an
// outer correlation, the field-name-collision guard — (3) have its COMPARAND be
// independently evaluable w.r.t. the matched source (an outer correlation or a
// constant, NOT a per-row column of the source — the self-comparison guard), (4)
// match the placeholder's column, and (5) be type-compatible. The comparand of the
// chosen orientation becomes the scan range's bound value (a correlated value for a
// join probe, a literal for an equality filter).
//
// Risk → 0-row / wrong-rows: the column must be the matched INNER source's column
// and the comparand a value evaluable WITHOUT a row of that source; when ambiguous
// (both sides are inner columns / a self-comparison `b = a`) or the operator is not
// commutable (IN / IS NULL / NOT EQUALS), no orientation SARGs and the predicate
// stays residual (correct rows). An outer column on the LHS fails guard (2); a
// source column on the comparand side fails guard (3) — which otherwise SARGs the
// circular range `a = <this row's b>` → 0 rows.
func bindOrientedComparison(
	cp *predicates.ComparisonPredicate,
	ph *predicates.Placeholder,
	sourceAlias values.CorrelationIdentifier,
) *predicates.ComparisonRange {
	for _, orient := range comparisonOrientations(cp) {
		if !isSargableComparisonForMatch(orient.comparison.Type) {
			continue
		}
		// The column operand must be a column of the matched source, not an
		// outer correlation. valuesMatchColumn compares the accessor PATH
		// alias-invariantly (the root correlation is excluded), so it cannot by
		// itself tell `Customer.id` from `Order.id` — both are path [ID]. This
		// guard is what pins the comparison to the matched source: without it a
		// join predicate like `Customer.id = Order.customer_id` matching the
		// ORDER source would bind Customer.id to Order's same-path PK column,
		// seeking Order.id = Customer.id — the wrong column, 0 rows
		// (TestFDB_InnerJoin). Reject a column operand whose correlations
		// exclude the matched source. A flat FieldValue (no correlation) is
		// assumed to be over the matched source.
		//
		// CRUCIAL: a multi-way join reads the OTHER side's
		// column through a merge RC (e.g. `(R⋈S).ID`) whose correlation set
		// names the merge legs — never the matched source — so the guard
		// rejects such a column and the predicate stays a residual filter
		// (a field-name collision, `.ID` vs the source PK `id`, would
		// otherwise bind the source's PK to the OTHER table's id — the wrong
		// column, 0 rows; TestFDB_MultiJoinWithFilter).
		colCorr := values.GetCorrelatedToOfValue(orient.column)
		if len(colCorr) > 0 {
			if _, ofSource := colCorr[sourceAlias]; !ofSource {
				continue
			}
		}
		// Comparand-side guard (design-ACK condition #1): the comparand bound into
		// the scan range must be INDEPENDENTLY EVALUABLE w.r.t. the matched source —
		// an outer correlation or a constant — NEVER a per-row column of the matched
		// source. A self-comparison `b = a` (both columns of the scanned row) would
		// otherwise bind the indexed column `a` and SARG the circular range
		// `a = <this row's b>` → 0 rows. This is the "self-cmp / both-inner → do NOT
		// SARG, leave residual" arm: rejecting here keeps the predicate a residual
		// filter (correct rows). A constant literal (`a = 5`) and a correlated join
		// probe (`inner.pk = outer.fk`) remain independently evaluable → still SARG.
		if !comparandIndependentOfSource(orient.comparison.Operand, sourceAlias) {
			continue
		}
		if !valuesMatchColumn(orient.column, ph.GetValue()) &&
			!expressionMatchesPlaceholder(orient.column, ph.GetValue(), sourceAlias) {
			continue
		}
		// Don't push a type-incompatible comparison (e.g. a BIGINT column vs a
		// string literal) into a scan range — it must surface as a residual so
		// the executor raises the type error, not silently produce an empty range.
		if fv, ok := values.AsFieldValue(orient.column); ok {
			if !comparisonTypesCompatible(fv, &orient.comparison) {
				continue
			}
		}
		comparison := orient.comparison
		mr := predicates.EmptyComparisonRange().Merge(&comparison)
		if !mr.Complete() {
			continue
		}
		return mr.Range
	}
	return nil
}

// narrowPromotedFloatScanBound inverts FLOAT-to-DOUBLE promotion for a constant
// scan bound. Keep the semantic predicate promoted, including for OR-term hints.
func narrowPromotedFloatScanBound(orient comparisonOrientation) comparisonOrientation {
	promotion, ok := orient.column.(*values.PromoteValue)
	if !ok || promotion.Target.Code() != values.TypeCodeDouble || promotion.Child.Type().Code() != values.TypeCodeFloat {
		return orient
	}
	constant, ok := values.EvaluateConstant(orient.comparison.Operand)
	if !ok {
		return orient
	}
	bound, ok := constant.(float64)
	if !ok || math.IsNaN(bound) {
		return orient
	}
	converted := float32(bound)
	if float64(converted) != bound {
		switch orient.comparison.Type {
		case predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
			if float64(converted) < bound {
				converted = math.Nextafter32(converted, float32(math.Inf(1)))
			}
			orient.comparison.Type = predicates.ComparisonGreaterThanEq
		case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq:
			if float64(converted) > bound {
				converted = math.Nextafter32(converted, float32(math.Inf(-1)))
			}
			orient.comparison.Type = predicates.ComparisonLessThanOrEq
		case predicates.ComparisonEquals:
			// No FLOAT key equals this DOUBLE; retain the disjoint bound encoding.
			orient.column = promotion.Child
			return orient
		default:
			return orient
		}
	}
	orient.column = promotion.Child
	orient.comparison.Operand = &values.ConstantValue{Value: converted, Typ: promotion.Child.Type()}
	return orient
}

var _ ExpressionRule = (*MatchIntermediateRule)(nil)
