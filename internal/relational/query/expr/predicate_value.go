// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/recordlayer"
)

// PredicateValueHolder is implemented by values that wrap a
// QueryPredicate (used by CASE conditions). Exported so the
// aggregate-rewriter in logical_predicate.go can access the
// predicate for AggregateValue→FieldValue rewriting.
type PredicateValueHolder interface {
	values.Value
	GetPredicate() predicates.QueryPredicate
	SetPredicate(predicates.QueryPredicate)
}

// predicateValue wraps a QueryPredicate as a Value for use in CASE
// conditions. Evaluates to true/false/nil (SQL 3VL).
type predicateValue struct {
	pred predicates.QueryPredicate
}

// predicateChildValues returns the operand Values reachable inside a predicate
// (used to surface a predicateValue's hidden value references to value-tree
// walks). Recurses the boolean connectives; a leaf comparison/value predicate
// yields its operand value(s). Unknown predicate types yield nothing (degrading
// to the prior opaque behavior rather than guessing). Mirrors the predicate
// shapes SimplifyPredicateValues handles.
func predicateChildValues(p predicates.QueryPredicate) []values.Value {
	switch q := p.(type) {
	case *predicates.ComparisonPredicate:
		var out []values.Value
		if q.Operand != nil {
			out = append(out, q.Operand)
		}
		if q.Comparison.Operand != nil {
			out = append(out, q.Comparison.Operand)
		}
		return out
	case *predicates.ValuePredicate:
		if q.Value != nil {
			return []values.Value{q.Value}
		}
	case *predicates.ExistentialValuePredicate:
		if q.Value != nil {
			return []values.Value{q.Value}
		}
	case *predicates.AndPredicate:
		var out []values.Value
		for _, sp := range q.SubPredicates {
			out = append(out, predicateChildValues(sp)...)
		}
		return out
	case *predicates.OrPredicate:
		var out []values.Value
		for _, sp := range q.SubPredicates {
			out = append(out, predicateChildValues(sp)...)
		}
		return out
	case *predicates.NotPredicate:
		return predicateChildValues(q.Child)
	}
	return nil
}

// predicateWithChildValues reconstructs a predicate, substituting its operand
// Values with the entries of newCh consumed in the SAME order predicateChildValues
// yields them. The inverse of predicateChildValues — used by
// predicateValue.WithChildrenValue so values.Replace / RebaseValue can rewrite
// (e.g. correlation-rebase) the values inside a CASE WHEN condition. Returns the
// input unchanged on an arity mismatch (defensive; the framework always passes a
// matching slice).
func predicateWithChildValues(p predicates.QueryPredicate, newCh []values.Value) predicates.QueryPredicate {
	idx := 0
	var rebuild func(predicates.QueryPredicate) predicates.QueryPredicate
	next := func() (values.Value, bool) {
		if idx >= len(newCh) {
			return nil, false
		}
		v := newCh[idx]
		idx++
		return v, true
	}
	rebuild = func(p predicates.QueryPredicate) predicates.QueryPredicate {
		switch q := p.(type) {
		case *predicates.ComparisonPredicate:
			op := q.Operand
			if q.Operand != nil {
				if v, ok := next(); ok {
					op = v
				}
			}
			cmp := q.Comparison
			if q.Comparison.Operand != nil {
				if v, ok := next(); ok {
					cmp.Operand = v
				}
			}
			return &predicates.ComparisonPredicate{Operand: op, Comparison: cmp}
		case *predicates.ValuePredicate:
			if q.Value != nil {
				if v, ok := next(); ok {
					return predicates.NewValuePredicate(v)
				}
			}
			return q
		case *predicates.ExistentialValuePredicate:
			if q.Value != nil {
				if v, ok := next(); ok {
					// Use the validated constructor (a rebased existential operand
					// stays a QuantifiedObjectValue). Defensive: this arm is unreached
					// in practice — a predicateValue only ever wraps a CASE WHEN
					// condition, and EXISTS-in-CASE-WHEN is rejected upstream.
					return predicates.MustNewExistentialValuePredicate(v, q.Comparison)
				}
			}
			return q
		case *predicates.AndPredicate:
			subs := make([]predicates.QueryPredicate, len(q.SubPredicates))
			for i, sp := range q.SubPredicates {
				subs[i] = rebuild(sp)
			}
			return predicates.WithAtomicity(predicates.NewAnd(subs...), predicates.IsAtomic(q))
		case *predicates.OrPredicate:
			subs := make([]predicates.QueryPredicate, len(q.SubPredicates))
			for i, sp := range q.SubPredicates {
				subs[i] = rebuild(sp)
			}
			return predicates.WithAtomicity(predicates.NewOr(subs...), predicates.IsAtomic(q))
		case *predicates.NotPredicate:
			return predicates.WithAtomicity(predicates.NewNot(rebuild(q.Child)), predicates.IsAtomic(q))
		}
		return p
	}
	if len(newCh) != len(predicateChildValues(p)) {
		return p
	}
	return rebuild(p)
}

// Children exposes the operand Values of the WRAPPED predicate (a CASE WHEN
// condition like `a.x > 5`). Without this, the predicate's value references are
// invisible to every values.WalkValue-based walk — notably GetCorrelatedToOfValue
// and PushFilterBelowJoinRule's predicateSingleSide — so a CASE used as a
// cross-table comparison operand (`CASE WHEN a.x>5 THEN .. END = c.y`) was
// mis-classified as single-side and wrongly pushed below the join, where `a.x` is
// unbound → silent WRONG ROWS. (The matching WithChildrenValue below implements
// values.SelfWithChildren, so values.Replace / RebaseValue now REBUILD the wrapped
// predicate with the substituted children rather than returning the node unchanged;
// equality/hash below use the whole predicate, which is consistent with these
// children.)
func (pv *predicateValue) Children() []values.Value                 { return predicateChildValues(pv.pred) }
func (pv *predicateValue) Name() string                             { return "predicate" }
func (pv *predicateValue) Type() values.Type                        { return values.TypeBool }
func (pv *predicateValue) GetPredicate() predicates.QueryPredicate  { return pv.pred }
func (pv *predicateValue) SetPredicate(p predicates.QueryPredicate) { pv.pred = p }

// WithChildrenValue implements values.SelfWithChildren: it rebuilds the wrapped
// predicate with the substituted operand Values (the inverse of Children() above),
// so values.Replace / RebaseValue can rewrite the values inside the CASE WHEN
// condition (e.g. correlation rebase) instead of hitting withChildren's
// unhandled-type panic.
func (pv *predicateValue) WithChildrenValue(newChildren []values.Value) values.Value {
	cp := *pv
	cp.pred = predicateWithChildValues(pv.pred, newChildren)
	return &cp
}

// EqualsWithoutChildrenValue implements values.SelfEqualsWithoutChildren so the
// Cascades matcher (values.EqualsWithoutChildren) can structurally compare a
// predicate-as-value without the values package importing expr (which would
// cycle). Its node equality is the FULL structural equality of the wrapped
// predicate. Children() now also exposes the predicate's operand values, so the
// matcher additionally recurses them — a redundant (but consistent) double-check,
// since equal-whole-predicate implies equal-operands. Non-alias-aware, matching
// EqualsWithoutChildren's structural (not semantic) contract.
//
// NOTE: the SelfEqualsWithoutChildren interface carries no alias map, so the
// node-level comparison is alias-blind. AND-ed with the alias-AWARE child
// recursion this makes predicateValue equality effectively alias-blind (stricter
// → can only MISS interning, never produce a false merge). That is safe today because the
// memo interns non-merge selects under the identity alias map (so raw correlation
// equality is exactly the alias-aware result). If alias-aware interning is ever
// widened to selects whose result trees carry predicateValues, this interface (and
// SelfSemanticHash below) will need an alias-map parameter to avoid a false memo
// collapse — see DIVERGENCES / the value-layer alias-threading work.
func (pv *predicateValue) EqualsWithoutChildrenValue(other values.Value) bool {
	o, ok := other.(*predicateValue)
	if !ok {
		return false
	}
	return predicates.StructurallyEqual(pv.pred, o.pred)
}

// SemanticHashDiscriminator implements values.SelfSemanticHash so the memo hash
// folds the wrapped predicate — otherwise every predicateValue shares the bare
// "v:predicate" bucket and predicate-in-projection / CASE-heavy SQL degrades memo
// lookup. predicates.StructuralHash is the hash analog of the StructurallyEqual
// used by EqualsWithoutChildrenValue above, so equal predicateValues hash equal
// (the equal⟹same-hash invariant the memo requires).
func (pv *predicateValue) SemanticHashDiscriminator() uint64 {
	return predicates.StructuralHash(pv.pred)
}

// ConstantAgnosticHashDiscriminator implements values.SelfConstantAgnosticHash:
// the plan tie-break hashes constants alike, so a CASE condition over a literal
// and over the pool reference it plans as must fold the same; otherwise the
// literal and the bound form of one statement break an equal-cost tie apart.
func (pv *predicateValue) ConstantAgnosticHashDiscriminator() uint64 {
	if pv.pred == nil {
		return 0
	}
	return predicates.ConstantAgnosticHashCode(pv.pred)
}

func (pv *predicateValue) Evaluate(evalCtx any) (any, error) {
	if pv.pred == nil {
		return nil, nil
	}
	res, err := pv.pred.Eval(evalCtx)
	if err != nil {
		return nil, recordlayer.TranslateTextCmpError(err)
	}
	switch res {
	case predicates.TriTrue:
		return true, nil
	case predicates.TriFalse:
		return false, nil
	default:
		return nil, nil
	}
}
