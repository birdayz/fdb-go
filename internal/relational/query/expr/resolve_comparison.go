// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// isOrderingComparison reports whether op needs its operands to be ORDERED, as
// opposed to merely comparable for equality. The distinction is what separates
// the operators BOOLEAN supports from the ones it does not.
func isOrderingComparison(op predicates.ComparisonType) bool {
	switch op {
	case predicates.ComparisonLessThan, predicates.ComparisonLessThanOrEq,
		predicates.ComparisonGreaterThan, predicates.ComparisonGreaterThanEq:
		return true
	}
	return false
}

// isNullOrNone reports whether t is the untyped NULL literal type or
// the NONE type of the untyped empty array literal `[]` — the two
// operand types RelOpValue.encapsulate promotes toward an ARRAY
// counterpart before dispatching an ARRAY comparison.
func isNullOrNone(t values.Type) bool {
	return t != nil && (t.Code() == values.TypeCodeNull || t.Code() == values.TypeCodeNone)
}

// typeCodeIsArrayOrNone reports whether t is typed ARRAY or NONE (the
// untyped empty array literal `[]`) — the operand types that have no
// ordering operator at all in Java's RelOpValue operator map.
func typeCodeIsArrayOrNone(t values.Type) bool {
	return t != nil && (t.Code() == values.TypeCodeArray || t.Code() == values.TypeCodeNone)
}

// comparisonOperandSupported ports Java's RelOpValue.isSupportedOperandType
// (RelOpValue.java:320-322): a relational operator's operands must be
// primitive, enum, uuid, array or NONE. It is checked BEFORE any question of
// mutual compatibility (RelOpValue.java:333 for the unary arm, :345 and :350
// for the binary one), which is why it catches a RECORD comparand that is
// perfectly "compatible" with itself.
//
// The placeholder carve-out is deliberate and is the one divergence. Java has
// typed every operand concretely by the time encapsulate runs; Go carries
// UNKNOWN/NULL/NONE/ANY for bound parameters and untyped internal expressions,
// and the promotion gate below already states that those keep the runtime
// path. Rejecting them here would reject `? = ?`, a shape Java never presents
// to this check at all.
func comparisonOperandSupported(t values.Type) bool {
	if values.IsUnresolved(t) {
		return true
	}
	return t.Code().IsPrimitive() || values.IsEnum(t) || values.IsUuid(t) || values.IsArray(t)
}

// ResolveComparison wraps left/right Values in a cascades
// ComparisonPredicate. Mirrors the analyzer's job of lifting
// `a > b` from a parse-tree comparison node to a predicate node.
//
// Both LHS and RHS are carried as Values — non-constant RHS
// (`a = b`, `a < b + 1`, `a = CAST(col AS INT)`) composes uniformly
// with constant RHS. Plan-time folding happens only over EFFECTIVE
// constants (cascades.ConstantFoldingRules, Java's ConstantFoldingRuleSet:
// `x IS NULL` over a NOT NULL x, a NULL side, two boolean literals);
// row-context evaluation (FieldValue RHS) runs through
// ComparisonPredicate.Eval.
//
// Does NOT pre-fold even when both operands are constant. `5 = 5`
// produces a real ComparisonPredicate, and it stays one: two non-boolean
// literals are not effective constants, as Java keeps `@c EQUALS @c`.
func (r *Resolver) ResolveComparison(op predicates.ComparisonType, left, right values.Value) (predicates.QueryPredicate, error) {
	if left == nil || right == nil {
		return nil, fmt.Errorf("expr.ResolveComparison: operand is nil")
	}
	// A STRUCT-typed comparand is not comparable, and the rejection has to
	// happen HERE, at construction, because nothing downstream can tell the
	// difference between "these records are unequal" and "this comparison was
	// never meaningful". Both looked identical before: `WHERE home = home`
	// built a real ComparisonPredicate, the row-time comparator had no record
	// arm, every row evaluated UNKNOWN, and the query returned ZERO ROWS on a
	// table whose rows all satisfy it — silent-wrong, on any struct-vs-struct
	// shape (`home = other`, `home > other`, `SELECT home = other`). Only the
	// struct-vs-LITERAL spelling was rejected, and only incidentally, by a
	// translator decline further down.
	//
	// IS NULL / IS NOT NULL do NOT arrive here — they are unary predicates
	// with their own resolver — and that separation is what keeps Go's
	// whole-struct IS NULL working. Java rejects that too (its unary arm runs
	// the same gate, RelOpValue.java:333), but Java's rejection is upstream
	// issue 3700, a limitation filed as a bug, and Go answers it correctly.
	// See RFC-204 §4.4's amendment.
	if !comparisonOperandSupported(left.Type()) || !comparisonOperandSupported(right.Type()) {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"a comparison operand of complex type (record) is not supported")
	}
	left, right = r.specializeCrossTypeComparands(left, right)
	left, right = widenConstAgainstDoubleColumn(op, left, right)
	op, left, right = narrowFloatConstAgainstInt(op, left, right)
	left, right = promoteColumnColumnNumeric(left, right)
	op, left, right = narrowConstAgainstFloatColumn(op, left, right)
	left, right = promoteStringComparandToUuid(op, left, right)
	// The exported planner's parameters are unresolved until execution (the
	// driver text-substitution route does not take this path). An enum
	// counterpart supplies their target declaration just as a UUID does.
	if lt, rt := left.Type(), right.Type(); lt != nil && rt != nil {
		if values.IsEnum(lt) && rt.Code() == values.TypeCodeUnknown {
			right = values.NewPromoteValue(right, values.WithNullability(lt, true))
		} else if values.IsEnum(rt) && lt.Code() == values.TypeCodeUnknown {
			left = values.NewPromoteValue(left, values.WithNullability(rt, true))
		}
	}
	// NO ORDERING OVER ARRAYS (Java RelOpValue.encapsulate): the
	// BinaryPhysicalOperator map has EQ/NEQ/IS_DISTINCT/NOT_DISTINCT rows
	// for ARRAY and NONE operands only — no LT/LTE/GT/GTE row exists for
	// either, so `[1] < [2]` (and `[1] >= NULL`, `[] > x`, …) rejects with
	// COMPARISON_OF_INCOMPATIBLE_TYPES no matter what the other operand
	// is. Checked outside the both-types-known gate below: ONE operand
	// typed ARRAY/NONE already proves no operator row can match.
	if isOrderingComparison(op) && (typeCodeIsArrayOrNone(left.Type()) || typeCodeIsArrayOrNone(right.Type())) {
		return nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
			"The operands of a comparison operator are not compatible.")
	}
	// PLAN-TIME promotion gate (Java SemanticAnalyzer + PromoteValue
	// lattice): a comparison whose operand types have NO common maximum
	// (STRING vs a number, BOOLEAN vs a number, BYTES vs anything else)
	// rejects 42804 at plan time with Java's exact message. The runtime
	// dispatch degraded such pairs to UNKNOWN per row — silent empty
	// results where Java errors, including the empty-table shape where
	// no row was ever evaluated. UNKNOWN-typed operands (bound
	// parameters, internal untyped expressions) keep the runtime path.
	left, right, early, err := gateTypedComparands(op, left, right)
	if err != nil {
		return nil, err
	}
	if early != nil {
		return early, nil
	}
	return predicates.NewComparisonPredicate(left, predicates.Comparison{
		Type: op, Operand: right,
	}), nil
}

// gateTypedComparands applies the plan-time promotion gate to operands whose
// types are both known: it rejects incompatible pairs, injects the enum,
// temporal and ARRAY promotions, and returns early the predicate of a
// NULL/NONE equality pair.
func gateTypedComparands(op predicates.ComparisonType, left, right values.Value) (values.Value, values.Value, predicates.QueryPredicate, error) {
	if lt, rt := left.Type(), right.Type(); lt != nil && rt != nil &&
		lt.Code() != values.TypeCodeUnknown && rt.Code() != values.TypeCodeUnknown {
		// NULL and NONE have no common promotion type. Java nevertheless
		// defines their equality/null-safe operator pairs directly
		// (RelOpValue.BinaryPhysicalOperator), without promotion.
		if isNullOrNone(lt) && isNullOrNone(rt) {
			switch op {
			case predicates.ComparisonEquals, predicates.ComparisonNotEquals,
				predicates.ComparisonIsDistinctFrom, predicates.ComparisonNotDistinctFrom:
				return left, right, predicates.NewComparisonPredicate(left, predicates.Comparison{Type: op, Operand: right}), nil
			}
		}
		maximum := values.MaximumType(lt, rt)
		if maximum == nil {
			return nil, nil, nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
				"The operands of a comparison operator are not compatible.")
		}
		// Java RelOpValue.promoteOperands injects the common enum type.
		// Admission alone is insufficient: STRING members must resolve to
		// the stored number before a filter or an index range compares them.
		if values.IsEnum(maximum) {
			if !lt.Equals(maximum) {
				left = values.NewPromoteValue(left, maximum)
			}
			if !rt.Equals(maximum) {
				right = values.NewPromoteValue(right, maximum)
			}
		}
		// Go's temporal extension injects its promotion the same way: a DATE
		// compared with a TIMESTAMP compares as the TIMESTAMP of its midnight.
		// Both carry canonical text, whose order within 0000-9999 is the
		// instant order, but a date text and its midnight's timestamp text
		// differ, so without the promotion a day neither equals nor sorts
		// with its own midnight.
		promoted := promoteTemporalBranches([]values.Value{left, right}, maximum)
		left, right = promoted[0], promoted[1]
		// BOOLEAN HAS NO ORDER. Java's RelOpValue declares typed binaries per
		// operator, and there is no LT/LTE/GT/GTE binary for BOOLEAN — only
		// equality, inequality and the null-safe forms — so `f > FALSE`
		// rejects there. Go's comparison evaluation happens to order false
		// before true, which made the shape silently succeed and return rows
		// no Java client would ever see.
		//
		// Measured, both engines, in conformance's boolean-operand probe:
		// `f = TRUE` accepted by both; `f > FALSE`, `f >= FALSE` and
		// `f BETWEEN FALSE AND TRUE` accepted by Go and rejected by Java. The
		// BETWEEN form is the same defect wearing a desugaring — it lowers to
		// `>= lo AND <= hi` — which is why it is caught here rather than at
		// each surface spelling.
		if isOrderingComparison(op) && (lt.Code() == values.TypeCodeBoolean || rt.Code() == values.TypeCodeBoolean) {
			return nil, nil, nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
				"The operands of a comparison operator are not compatible.")
		}
		// ARRAY comparison rules (Java RelOpValue.encapsulate,
		// RelOpValue.java:325-381):
		//   - ARRAY vs the untyped NULL or NONE (`[]` literal): promote
		//     the other operand toward the ARRAY type via PromoteValue
		//     (NULL_TO_ARRAY evaluates to NULL, NONE_TO_ARRAY passes the
		//     empty slice through), so the usual ARRAY equality applies.
		//   - After promotion the two ARRAY types must match modulo
		//     nullability. INTEGER ARRAY vs BIGINT ARRAY could be
		//     promoted in principle but is deliberately unsupported
		//     (RelOpValue.java:365-370) — Go's recursive MaximumType
		//     would accept it, so the equality gate here is what keeps
		//     the engines aligned.
		// (Ordering over ARRAY/NONE is rejected above the both-types-
		// known gate — one typed operand suffices to prove it.)
		// Rejections are COMPARISON_OF_INCOMPATIBLE_TYPES →
		// DATATYPE_MISMATCH with Java's message (ExceptionUtil.java:98).
		if lt.Code() == values.TypeCodeArray || rt.Code() == values.TypeCodeArray {
			// Non-nil: the MaximumType==nil gate above already
			// rejected incompatible pairs, and ARRAY vs NULL/NONE/
			// ARRAY all have a defined maximum.
			maxT := values.MaximumType(lt, rt)
			if maxT == nil {
				return nil, nil, nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
					"The operands of a comparison operator are not compatible.")
			}
			if isNullOrNone(lt) {
				left = values.NewPromoteValue(left, maxT)
				lt = left.Type()
			}
			if isNullOrNone(rt) {
				right = values.NewPromoteValue(right, maxT)
				rt = right.Type()
			}
			if lt.Code() != values.TypeCodeArray || rt.Code() != values.TypeCodeArray ||
				!values.WithNullability(lt, false).Equals(values.WithNullability(rt, false)) {
				return nil, nil, nil, api.NewErrorf(api.ErrCodeDatatypeMismatch,
					"The operands of a comparison operator are not compatible.")
			}
		}
	}
	return left, right, nil, nil
}

// mirrorOp flips an ordered comparison to the other operand's point of
// view (a < b ≡ b > a). Equality-family ops are their own mirror.
func mirrorOp(op predicates.ComparisonType) predicates.ComparisonType {
	switch op {
	case predicates.ComparisonLessThan:
		return predicates.ComparisonGreaterThan
	case predicates.ComparisonLessThanOrEq:
		return predicates.ComparisonGreaterThanEq
	case predicates.ComparisonGreaterThan:
		return predicates.ComparisonLessThan
	case predicates.ComparisonGreaterThanEq:
		return predicates.ComparisonLessThanOrEq
	}
	return op
}
