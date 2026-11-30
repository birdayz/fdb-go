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
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// findCorrelatedScalarFilterUnderUnaryChain is the scalar-carrier counterpart
// of findExistsFilterUnderUnaryChain. It deliberately peers through only the
// same row-shape-preserving Sort/Limit chain. A project carrying its own
// correlated scalar cannot currently compose with a second scalar box in that
// reachable filter: translating one first and relying on the other's arity gate
// to fail is an incidental safety property, not an architectural invariant.
func findCorrelatedScalarFilterUnderUnaryChain(input logical.LogicalOperator) *logical.LogicalFilter {
	cur := input
	for {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			if len(f.CorrelatedScalarSubqueries) > 0 {
				return f
			}
			return nil
		}
		next, ok := logical.FoldTransparentUnaryInput(cur)
		if !ok {
			return nil
		}
		cur = next
	}
}

type correlatedScalarPredicateFacts struct {
	hasTargetScalar bool
	hasAnyScalar    bool
	hasExistsValue  bool
}

// inspectCorrelatedScalarPredicateValues examines every Value embedded anywhere
// in a predicate. Using the shared predicate-value spine is important here:
// comparisons can carry values on either side (and in range/vector payloads),
// so inspecting only a ComparisonPredicate's visible operand would make an
// orphan carrier or a foreign scalar look safe.
func inspectCorrelatedScalarPredicateValues(
	p predicates.QueryPredicate,
	target values.CorrelationIdentifier,
) correlatedScalarPredicateFacts {
	var facts correlatedScalarPredicateFacts
	predicates.ReplaceValues(p, func(node values.Value) values.Value {
		switch n := node.(type) {
		case *values.ScalarSubqueryValue:
			facts.hasAnyScalar = true
			if n.Alias == target {
				facts.hasTargetScalar = true
			}
		case *values.ExistsValue:
			facts.hasExistsValue = true
		}
		return node
	})
	return facts
}

// partitionCorrelatedScalarWherePredicate splits only top-level AND
// conjuncts. A scalar-free leaf that references no binding other than the
// single outer source can run inside the outer leg before the per-row scalar
// evaluation. This is semantically observable: an excluded outer row must not
// trigger a cardinality error in a scalar subquery that SQL never evaluates for
// that row. OR and NOT remain atomic above the scalar box; distributing either
// would change three-valued/short-circuit semantics and duplicate evaluation.
func partitionCorrelatedScalarWherePredicate(
	p predicates.QueryPredicate,
	outerAlias string,
) (predicates.QueryPredicate, predicates.QueryPredicate) {
	var pre, post []predicates.QueryPredicate
	var partition func(predicates.QueryPredicate)
	partition = func(candidate predicates.QueryPredicate) {
		if candidate == nil {
			return
		}
		if and, ok := candidate.(*predicates.AndPredicate); ok {
			for _, child := range and.SubPredicates {
				partition(child)
			}
			return
		}

		movable := true
		switch candidate.(type) {
		case *predicates.OrPredicate, *predicates.NotPredicate:
			movable = false
		}
		facts := inspectCorrelatedScalarPredicateValues(candidate, values.CorrelationIdentifier{})
		if facts.hasAnyScalar || facts.hasExistsValue ||
			predicates.ContainsExistentialPredicate(candidate) {
			movable = false
		}
		if movable {
			for corr := range predicates.GetCorrelatedToOfPredicate(candidate) {
				if !unicode15.EqualFold(corr.Name(), outerAlias) {
					movable = false
					break
				}
			}
		}
		if movable {
			pre = append(pre, candidate)
		} else {
			post = append(post, candidate)
		}
	}
	partition(p)
	return andOf(pre), andOf(post)
}

// rebaseCorrelatedScalarFilterPredicate makes every outer-row and scalar read
// relative to one fresh typed QOV that binds the LEFT-scalar join's materialized
// [outer..., scalar] result. This correlation is intentionally distinct from
// the join's outer/inner quantifiers: it keeps the WHERE comparison above the
// LEFT null-extension and the (possibly strict) FirstOrDefault barrier.
func rebaseCorrelatedScalarFilterPredicate(
	p predicates.QueryPredicate,
	csq logical.CorrelatedScalarSubquery,
	outerAlias string,
	outerType, mergedType *values.RecordType,
	rowCorr values.CorrelationIdentifier,
) (predicates.QueryPredicate, bool) {
	if p == nil || outerType == nil || mergedType == nil ||
		len(mergedType.Fields) != len(outerType.Fields)+1 {
		return nil, false
	}
	rowQOV, err := values.NewQuantifiedObjectValue(rowCorr, mergedType)
	if err != nil {
		return nil, false
	}
	ok := true
	rewritten := predicates.ReplaceValues(p, func(node values.Value) values.Value {
		if n, isScalar := node.(*values.ScalarSubqueryValue); isScalar {
			if n.Alias != csq.Alias {
				return node
			}
			baked, resolveErr := values.ResolveFieldOrdinals(rowQOV, []int{len(outerType.Fields)})
			if resolveErr != nil || n.Type() == nil || baked.Type() == nil || !n.Type().Equals(baked.Type()) {
				ok = false
				return node
			}
			return baked
		}
		if n, isField := values.AsFieldValue(node); isField {
			child, hasChild := values.AsQuantifiedObjectValue(n.ChildValue())
			if !hasChild || !unicode15.EqualFold(child.Correlation().Name(), outerAlias) {
				return node
			}
			ordinals := n.Path().Ordinals()
			if len(ordinals) == 0 {
				ok = false
				return node
			}
			ordinal := ordinals[0]
			if ordinal < 0 || ordinal >= len(outerType.Fields) {
				ok = false
				return node
			}
			baked, bakeErr := fieldOntoCorrelatedScalarRow(n, rowQOV, ordinal)
			if bakeErr != nil {
				ok = false
				return node
			}
			return baked
		}
		if n, isQOV := values.AsQuantifiedObjectValue(node); isQOV {
			// A bare outer-row QOV (row-valued expression) has no scalar WHERE
			// lowering. Field reads are handled by the FieldValue arm above.
			if unicode15.EqualFold(n.Correlation().Name(), outerAlias) {
				ok = false
			}
		}
		return node
	})
	if !ok {
		return nil, false
	}

	// Structural safety net: neither the unmaterialized scalar alias nor the old
	// outer binding may survive the rewrite. A survivor would evaluate unbound or
	// let a rule move the comparison below the scalar barrier.
	predicates.ReplaceValues(rewritten, func(v values.Value) values.Value {
		values.WalkValue(v, func(node values.Value) bool {
			if n, isScalar := node.(*values.ScalarSubqueryValue); isScalar {
				if n.Alias == csq.Alias {
					ok = false
					return false
				}
			}
			if n, isQOV := values.AsQuantifiedObjectValue(node); isQOV {
				if unicode15.EqualFold(n.Correlation().Name(), outerAlias) {
					ok = false
					return false
				}
			}
			return true
		})
		return v
	})
	if !ok {
		return nil, false
	}
	for corr := range predicates.GetCorrelatedToOfPredicate(rewritten) {
		if corr != rowCorr {
			return nil, false
		}
	}
	return rewritten, true
}

// translateFilterWithCorrelatedScalar lowers a WHERE comparison against one
// correlated scalar as:
//
//	Project(outer-only,
//	  Filter(rebased comparison,
//	    LEFT-scalar-join(outer, FirstOrDefault(inner))))
//
// The hidden scalar is available to the filter but cannot leak into the
// consumer's schema. The shared join helper is also used by projection scalars,
// so strict cardinality, NULL-on-empty, and explicit pagination cannot drift
// between the two SQL positions.
func (t *cascadesTranslator) translateFilterWithCorrelatedScalar(tc translateCtx, f *logical.LogicalFilter) expressions.RelationalExpression {
	if len(f.CorrelatedScalarSubqueries) != 1 || f.Predicate == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"exactly one correlated scalar subquery in a WHERE predicate is currently supported"))
		return nil
	}
	if len(f.ExistsSubqueries) > 0 || len(f.ScalarSubqueries) > 0 {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"mixing correlated scalar and other subqueries in one WHERE predicate is not yet supported"))
		return nil
	}
	csq := f.CorrelatedScalarSubqueries[0]
	facts := inspectCorrelatedScalarPredicateValues(f.Predicate, csq.Alias)
	if !facts.hasTargetScalar {
		if facts.hasAnyScalar || facts.hasExistsValue ||
			predicates.ContainsExistentialPredicate(f.Predicate) {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"correlated scalar WHERE carrier does not match the predicate's subquery value"))
			return nil
		}
		// Predicate simplification can erase a dead scalar expression while its
		// attached plan remains on the logical carrier (FALSE AND scalar=...,
		// TRUE OR scalar=...). Do not evaluate that dead plan and spuriously
		// raise 21000; translate the surviving ordinary filter with the carrier
		// explicitly retired.
		copyFilter := *f
		copyFilter.CorrelatedScalarSubqueries = nil
		return t.translateFilter(tc, &copyFilter)
	}
	if t.clusterArity(tc, f.Input) != 1 {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar subquery in WHERE over a multi-source outer is not yet supported"))
		return nil
	}
	prePredicate, postPredicate := partitionCorrelatedScalarWherePredicate(f.Predicate, sourceBinding(f.Input))
	if postPredicate == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar WHERE carrier has no residual scalar consumer"))
		return nil
	}
	outerPlan := f.Input
	if prePredicate != nil {
		outerPlan = &logical.LogicalFilter{
			Input:     f.Input,
			Predicate: prePredicate,
		}
	}
	joinSelect, mergedType, outerType := t.translateSingleSourceCorrelatedScalarJoin(tc, outerPlan, csq)
	if joinSelect == nil {
		return nil
	}
	joinRef := expressions.InitialOf(joinSelect)

	filterCorr := values.UniqueCorrelationIdentifier()
	pred, ok := rebaseCorrelatedScalarFilterPredicate(
		postPredicate,
		csq,
		sourceBinding(outerPlan),
		outerType,
		mergedType,
		filterCorr,
	)
	if !ok {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"correlated scalar WHERE predicate could not be rebound to its materialized scalar row"))
		return nil
	}
	filterExpr, err := expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred},
		expressions.NamedForEachQuantifier(filterCorr, joinRef),
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated scalar WHERE filter has no exact flowed row: %v", err))
		return nil
	}
	filterRef := expressions.InitialOf(filterExpr)

	// Strip the private scalar slot. The outer type/ordinal prefix comes from
	// scalarSubqueryOrdinalSeed itself, so this projection is a proof-preserving
	// prefix identity rather than a name-based schema reconstruction.
	outputCorr := values.UniqueCorrelationIdentifier()
	outputQ := expressions.NamedForEachQuantifier(outputCorr, filterRef)
	outputQOV, err := outputQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"correlated scalar WHERE cleanup has no exact flowed row: %v", err))
		return nil
	}
	projected := make([]values.Value, len(outerType.Fields))
	aliases := make([]string, len(outerType.Fields))
	// Every name here is read off the INTERNAL merged row type, so every slot is
	// machinery-named — no `AS` reached this projection. Where that internal
	// name is a leg-qualified key, the result-set label must still report the
	// bare column, which is what the provenance buys.
	for i := range outerType.Fields {
		fv, err := values.ResolveFieldOrdinals(outputQOV, []int{i})
		if err != nil {
			t.setTranslateErr(api.NewError(api.ErrCodeInternalError,
				"correlated scalar WHERE outer-schema projection could not bind an outer slot"))
			return nil
		}
		projected[i] = fv
		aliases[i] = outerType.Fields[i].Name
	}
	return t.blockOf(projected, aliases, nil, outputQ)
}
