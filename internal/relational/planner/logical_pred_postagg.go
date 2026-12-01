// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// containsAggregate reports whether v's value tree contains any
// *values.AggregateValue. Called PRE-rewrite (before
// rewriteAggregateValuesInTree replaces aggregates with typed FieldValue
// references) so the INSERT…SELECT promotion guard can mark which projection
// slots are aggregate-derived. Tree-walk, not a top-level type assert:
// `AVG(x)+1` is a top-level ArithmeticValue that still resolves to DOUBLE and
// must be guarded.
func containsAggregate(v values.Value) bool {
	found := false
	values.WalkValue(v, func(n values.Value) bool {
		if _, ok := n.(*values.AggregateValue); ok {
			found = true
			return false // stop descending
		}
		return !found
	})
	return found
}

func rewriteAggregateValuesInTree(v values.Value, agg *logical.LogicalAggregate) values.Value {
	if v == nil {
		return nil
	}
	if _, ok := v.(*values.AggregateValue); ok {
		return rewriteAggregateValue(v, agg)
	}
	if av, ok := v.(*values.ArithmeticValue); ok {
		return av.WithOperands(rewriteAggregateValuesInTree(av.Left, agg), rewriteAggregateValuesInTree(av.Right, agg))
	}
	if sf, ok := v.(*values.ScalarFunctionValue); ok {
		args := make([]values.Value, len(sf.Args))
		for i, a := range sf.Args {
			args[i] = rewriteAggregateValuesInTree(a, agg)
		}
		return values.NewScalarFunctionValue(sf.FuncName, sf.Typ, args...)
	}
	if cv, ok := v.(*values.CastValue); ok {
		return values.NewCastValue(rewriteAggregateValuesInTree(cv.Child, agg), cv.Target)
	}
	// A machine-inserted PromoteValue (expr.promoteColumnColumnNumeric,
	// RelOpValue's Java analogue: `HAVING SUM(int_col) > 5.5` rewrites to
	// PromoteValue(SUM(int_col), DOUBLE) > 5.5) can wrap an AggregateValue
	// exactly like CastValue can — without this case the aggregate stayed
	// buried one level down, unrewritten, and reached AggregateValue.Evaluate
	// at row time via the residual filter path (which always errors — an
	// aggregate has no per-row scalar semantics), turning a legal
	// `HAVING aggregate > scalar-subquery` of mismatched numeric types into
	// "XXXXX: unable to eval an aggregation function with eval()".
	if pv, ok := v.(*values.PromoteValue); ok {
		return values.NewPromoteValue(rewriteAggregateValuesInTree(pv.Child, agg), pv.Target)
	}
	if pv, ok := v.(*values.PickValue); ok {
		alts := make([]values.Value, len(pv.Alternatives))
		for i, a := range pv.Alternatives {
			alts[i] = rewriteAggregateValuesInTree(a, agg)
		}
		return values.NewPickValue(rewriteAggregateValuesInTree(pv.Selector, agg), alts, pv.Typ)
	}
	if cs, ok := v.(*values.ConditionSelectorValue); ok {
		impl := make([]values.Value, len(cs.Implications))
		for i, c := range cs.Implications {
			impl[i] = rewriteAggregateValuesInTree(c, agg)
		}
		return values.NewConditionSelectorValue(impl)
	}
	if ph, ok := v.(expr.PredicateValueHolder); ok {
		rewritten := rewriteAggregateRefsInPredicate(ph.GetPredicate(), agg)
		ph.SetPredicate(rewritten)
		return ph
	}
	return v
}

// aggregateCallOutputSlot is THE structural matcher from an AggregateValue to
// the slot that aggregate occupies in the aggregate's output row, and the sole
// place a post-aggregate reference to an aggregate is born. It answers with a
// FieldValue whose ordinal is RECORDED — the call's index in agg.Calls, offset
// by the group keys, which is precisely the [keys..., calls...] order
// GroupByOutputColumnNames and the executor's aggregateCursor emit.
//
// The match is on the aggregate's IDENTITY (function plus semantic operand
// equality), never on a rendered name. That matters because the two renderings
// that would otherwise have to agree are produced by different code from
// different inputs — canonicalAggName walks the RESOLVED operand Value while
// AggregateResultColumnName renders the PARSE TEXT the builder captured — so a
// name channel between them is a coincidence the compiler cannot check.
//
// The canonical-name fallback survives for the one case identity cannot serve:
// a catalog-free or constant call that carries no resolved AggregateOperands
// entry, where the call's own canonical rendering is the only identity there
// is. It stays a fallback, not a first choice.
//
// The result is PINNED: the ordinal is final against the executor's assembled
// output row, not relative to any source's declared column order. That pin is
// what stops groupByOutputBaker from discarding a slot decided here and
// recovering one from a last-wins map keyed by the rendered output name.
func aggregateCallOutputSlot(av *values.AggregateValue, agg *logical.LogicalAggregate) (int, bool) {
	if av == nil || agg == nil {
		return -1, false
	}
	var matches []int
	for i, call := range agg.Calls {
		if av.Op == values.AggCountStar {
			if call.Star {
				matches = append(matches, i)
			}
			continue
		}
		if call.Star || !unicode15.EqualFold(call.Func, av.Op.Symbol()) {
			continue
		}
		if i < len(agg.AggregateOperands) && agg.AggregateOperands[i] != nil &&
			values.SemanticEqualsUnderAliasMap(av.Operand, agg.AggregateOperands[i], values.EmptyAliasMap()) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		want := normalizeAggregateBindingName(canonicalAggName(av.Op.Symbol(), av.Operand))
		for i, call := range agg.Calls {
			if normalizeAggregateBindingName(call.CanonicalName()) == want {
				matches = append(matches, i)
			}
		}
	}
	if len(matches) == 0 {
		return -1, false
	}
	// Repeated identical aggregate calls are value-equivalent; the first
	// native slot is a deterministic, semantics-preserving bind.
	return len(agg.GroupKeys) + matches[0], true
}

// validatePostAggregateValueDraft proves that every aggregate/source field in
// a post-aggregate expression has exactly one native output slot. It
// deliberately does not publish a replacement Value: the logical builder has
// no quantifier that owns the aggregate row. translateProject/translateSort/
// translateAggregate repeat this structural match while resolving the ordinal
// against their real physical input quantifier.
func validatePostAggregateValueDraft(v values.Value, agg *logical.LogicalAggregate) error {
	if v == nil || agg == nil {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate expression has no aggregate output layout")
	}

	var bindErr error
	values.WalkValue(v, func(node values.Value) bool {
		if bindErr != nil {
			return false
		}
		if av, ok := node.(*values.AggregateValue); ok {
			if _, bindOK := aggregateCallOutputSlot(av, agg); !bindOK {
				bindErr = api.NewError(api.ErrCodeUnsupportedQuery,
					"post-aggregate expression could not bind an aggregate call to the native output row")
			}
			// The aggregate call denotes one native output slot as a whole. Its
			// source operand belongs below the aggregate and must not be
			// reinterpreted as a reference on the output row.
			return false
		}

		// Pre-order matching binds a whole computed GROUP BY expression before
		// considering any of its leaves.
		//
		// IT COLLECTS RATHER THAN FIRST-MATCHING, because Java's pull-up asserts
		// `pulledUpExpressionMap.get(subExpression).size() == 1` with
		// AMBIGUOUS_COLUMN (Expressions.java:112) before taking the element, and
		// this binder is a pull-up.
		//
		// Duplicate group keys are refused upstream, at output construction
		// (groupByOutputConstructionPullUp), where Java refuses them
		// (LogicalOperator.java:454); a projected reference under
		// `... JOIN ... GROUP BY a.r.v.z, r.v.z` is bound by
		// buildAggregateOutputSlots and never reaches this loop. This guard is
		// therefore unreachable from SQL. It is kept because Java keeps the
		// assert at every pull-up site, and is driven directly by
		// TestGroupKeyPullUpGuard_ExactBoundaryBinderRefusesAMultiMatch.
		keyMatch, keyMatches := -1, 0
		for i, key := range agg.GroupKeys {
			if key.Value != nil &&
				(values.SemanticEqualsUnderAliasMap(node, key.Value, values.EmptyAliasMap()) ||
					fieldValueMatchesAggregateGroupKey(node, key.Value, agg)) {
				if keyMatches == 0 {
					keyMatch = i
				}
				keyMatches++
			}
		}
		if keyMatches > 1 {
			bindErr = api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous columns for %s",
				aggregateGroupKeyOutputName(agg.GroupKeys[keyMatch].Value))
			return false
		}
		if keyMatch >= 0 {
			// A complete grouping-key expression likewise owns one output slot;
			// its leaves are source-row implementation detail.
			return false
		}
		if agg.CorrelatedOnlyToOuter(node) {
			// An enclosing block's value (`w.f`, an AT ordinal) is constant
			// across the aggregated rows: composable as it stands, the
			// constantCorrelations arm of Java's isComposableFrom
			// (SemanticAnalyzer.java:981). It reads no aggregate slot.
			return false
		}
		if _, isField := values.AsFieldValue(node); isField {
			// This is an ORIGINAL resolver reference: replacement roots are
			// not revisited by values.Replace. If it was neither consumed as
			// an aggregate operand nor matched as a complete grouping-key
			// subtree, its source-relative ordinal has no meaning on the
			// private aggregate row. Even an ordinal that happens to fall
			// within nativeWidth would be a coincidental, silently wrong
			// reinterpretation.
			bindErr = api.NewErrorf(api.ErrCodeGroupingError,
				"Invalid reference to non-grouping expression %s", values.ExplainValue(node))
			return false
		}
		return true
	})
	if bindErr != nil {
		return bindErr
	}
	return nil
}

func validatePostAggregatePredicateDraft(pred predicates.QueryPredicate, agg *logical.LogicalAggregate) error {
	_, err := predicates.TransformEmbeddedValuesChecked(pred, func(v values.Value) (values.Value, error) {
		if err := validatePostAggregateValueDraft(v, agg); err != nil {
			return nil, err
		}
		return v, nil
	})
	return err
}

// fieldValueMatchesAggregateGroupKey recognizes the one safe representation
// difference semantic equality preserves: a qualified read over a single
// source carries QOV(source), while the same source's GROUP BY key may already
// have had that redundant qualifier stripped. Resolved path and defining source
// still have to prove identical; a multi-source aggregate never gets this
// childless/qualified relaxation.
//
// The ordinal path is the identity (values.SameColumnPath — the domain-checked,
// non-negative form of Java's ordinal-only FieldPath.equals). The per-accessor
// DISPLAY-name check this used to AND on is gone: a group-key reference whose
// display name was aliased away still denotes the column its ordinal names, and
// refusing it was the name-as-identity conflation in its refusing direction. The
// name was load-bearing against Ordinal -1 name-only accessors, where ordinal
// equality is vacuous; SameColumnPath declines those outright, which covers the
// same hazard without consulting a display name.
func fieldValueMatchesAggregateGroupKey(candidate, key values.Value, agg *logical.LogicalAggregate) bool {
	_ = agg
	cf, cok := values.AsFieldValue(candidate)
	kf, kok := values.AsFieldValue(key)
	if !cok || !kok {
		return false
	}
	left, right := cf.Path().Ordinals(), kf.Path().Ordinals()
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	cq, cHasQOV := values.AsQuantifiedObjectValue(cf.ChildValue())
	kq, kHasQOV := values.AsQuantifiedObjectValue(kf.ChildValue())
	return cHasQOV && kHasQOV && cq.Correlation() == kq.Correlation() &&
		values.FlowedTypesEqual(cq, kq)
}

func normalizeAggregateBindingName(s string) string {
	return strings.ReplaceAll(s, " ", "")
}

// canonicalAggName is the single canonicaliser for an aggregate's result-row
// column name. Both the HAVING-predicate rewrite (rewriteAggregateValue) and the
// correlated-scalar-subquery aggregate builder name aggregates through it, so a
// HAVING reference always resolves against the materialised slot — they cannot
// drift. funcSymbol is the aggregate function symbol (e.g. "SUM", "COUNT", or
// the count-star op's "COUNT(*)"); operand is the (already-resolved) argument
// Value, or nil for a no-operand aggregate. The form mirrors what the executor's
// aggResultName produces: FN(<ExplainValue verbatim, spaces stripped, one
// outer-paren pair stripped>), with COUNT(*)/no-operand => "FN(*)".
func canonicalAggName(funcSymbol string, operand values.Value) string {
	fn := unicode15.ToUpperString(funcSymbol)
	if fn == "COUNT(*)" {
		return "COUNT(*)"
	}
	inner := "*"
	if operand != nil {
		// VERBATIM. ColumnNameValue already renders each field by the name it
		// declares, so an upper-fold here only destroys one: a correlated
		// scalar subquery `(SELECT SUM(i."Amount") …)` labelled its column
		// SUM(I.AMOUNT) while the very same aggregate reached through GROUP
		// BY/HAVING labelled SUM(Amount). Two routes to one name, disagreeing.
		//
		// The whitespace strip STAYS and is not the same kind of edit: it
		// normalizes the RENDERING's spacing (`(A * B)` -> `(A*B)`), which both
		// sides of every comparison here derive from ColumnNameValue, so it is
		// symmetric and touches no identifier.
		inner = values.ColumnNameValue(operand)
		inner = strings.ReplaceAll(inner, " ", "")
		if len(inner) > 2 && inner[0] == '(' && inner[len(inner)-1] == ')' {
			inner = inner[1 : len(inner)-1]
		}
	}
	return fn + "(" + inner + ")"
}

func rewriteAggregateValue(v values.Value, agg *logical.LogicalAggregate) values.Value {
	// Kept as a compatibility-shaped helper for callers that only need a tree
	// walk. A logical builder cannot turn an AggregateValue into a FieldValue:
	// no aggregate-output quantifier exists here. The structural draft remains
	// intact until the query translator owns that quantifier.
	_ = agg
	return v
}
