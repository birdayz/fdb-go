// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// WalkExpression is the parse-tree → values.Value entry point.
// For expressions that are semantically boolean predicates (bare
// column comparisons, AND/OR/NOT), use WalkPredicate instead —
// WalkExpression returns a Value, not a QueryPredicate.
//
// Dispatches by concrete ANTLR context type:
//
//   - PredicatedExpression wrapping an ExpressionAtom → walkAtom.
//   - Anything with a grammar Predicate attached (BETWEEN, IN, LIKE,
//     IS NULL) — those are predicates, not values; rejected here.
//
// walkAtom handles:
//
//   - FullColumnName → FieldValue (via ResolveIdentifier).
//   - Constant (integer / float / string / NULL / boolean) →
//     ConstantValue / NullValue / BooleanValue.
//   - MathExpression (+, -, *, /, %, MOD, DIV) → ArithmeticValue.
//   - RecordConstructor (1-element unnamed, i.e. `(x)`) → unwrap.
//   - FunctionCall:
//     · aggregate forms (COUNT/SUM/MIN/MAX/AVG) → AggregateValue;
//     · CAST/CONVERT (SpecificFunction) → CastValue;
//     · scalar UPPER/LOWER/LENGTH family → ScalarFunctionValue.
//   - PreparedStatementParameter (`?` / `?name`) → ParameterValue.
//
// Everything else returns UnsupportedExpressionShapeError so the
// caller can fall back to the existing logical-builder path.
func (r *Resolver) WalkExpression(ctx antlrgen.IExpressionContext) (values.Value, error) {
	if o := walkObserver.Load(); o != nil {
		return r.observeValue(o, WalkKindExpression, ctx, r.walkExpressionEntry)
	}
	return r.walkExpressionEntry(ctx)
}

func (r *Resolver) walkExpressionEntry(ctx antlrgen.IExpressionContext) (values.Value, error) {
	return r.walkExpressionInner(ctx, posPredicate)
}

// WalkExpressionForProjection is like WalkExpression but also handles
// BinaryComparisonPredicate as ExpressionAtom — comparison expressions
// like `a = b`, `x IS DISTINCT FROM NULL` that appear in SELECT lists.
func (r *Resolver) WalkExpressionForProjection(ctx antlrgen.IExpressionContext) (values.Value, error) {
	if o := walkObserver.Load(); o != nil {
		return r.observeValue(o, WalkKindProjection, ctx, r.walkProjectionEntry)
	}
	return r.walkProjectionEntry(ctx)
}

func (r *Resolver) walkProjectionEntry(ctx antlrgen.IExpressionContext) (values.Value, error) {
	return r.walkExpressionInner(ctx, posProjection)
}

// walkPos is the SYNTACTIC POSITION an expression is being resolved in.
//
// It exists because two independent questions used to ride on one boolean:
// "may a comparison here fold to a value?" and "is this the projection
// position whose EXISTS folding rules apply?". Those coincide for SELECT
// items and come apart everywhere else — an operand of IS/IN/BETWEEN/`=`
// wants the first and must not get the second, because the EXISTS rules are
// about where the FlatMap evaluates the existential binding, which is a fact
// about projection and not about operands.
//
// Threading the position (rather than re-deciding it at each unwrap) is what
// makes the paren-unwrap transparent: `(x)` must resolve exactly as `x` does
// in the same place, and the previous code discarded the caller's position on
// every unwrap, which is why a parenthesised comparison was rejected in five
// operand positions that accept it unparenthesised.
type walkPos int

const (
	// posPredicate is a boolean context (WHERE, ON, a CASE condition, a CASE
	// consequent). A comparison stays a QueryPredicate.
	posPredicate walkPos = iota
	// posProjection is a SELECT item. Comparisons fold to values, and the
	// EXISTS folding rules apply.
	posProjection
	// posOperand is the operand of IS / IN / BETWEEN / a binary comparison —
	// Java's single `visit(ctx.expressionAtom())` shared by all four arms.
	// Comparisons fold to values; EXISTS is left on the predicate path exactly
	// as it is for posPredicate, so this position changes nothing about EXISTS.
	posOperand
)

// allowsComparisons reports whether a comparison may fold to a Value here.
func (p walkPos) allowsComparisons() bool { return p != posPredicate }

// isProjection reports whether the RFC-141 EXISTS folding rules apply. Only
// the projection position places an ExistsValue where the FlatMap evaluates it
// with the existential binding live.
func (p walkPos) isProjection() bool { return p == posProjection }

// walkMode is what a walk below an expression carries: the syntactic position
// plus whether array constructors admit NULL elements. It is passed down to
// exactly the sub-walk it applies to, never stored on the Resolver.
type walkMode struct {
	pos walkPos
	// allowNullArrayElements admits NULL array elements in the array
	// constructors the walk reaches (the nullable-array read extension); see
	// walkBinaryComparison.
	allowNullArrayElements bool
}

func (r *Resolver) walkExpressionInner(ctx antlrgen.IExpressionContext, pos walkPos) (values.Value, error) {
	if ctx == nil {
		return nil, fmt.Errorf("expr.WalkExpression: nil context")
	}
	// RFC-141 R4 convergence backstop (P1b). In a projection position
	// (allowComparisons), only a top-level projected EXISTS / NOT-EXISTS — the
	// whole SELECT item, or its single paren/NOT wrapper of a bare EXISTS — folds
	// correctly (the switch arms below place the ExistsValue in the result value
	// where the FlatMap evaluates it with the existential binding live). An EXISTS
	// NESTED inside another expression (`CASE WHEN EXISTS(...) THEN ...`,
	// `EXISTS(...) AND x`, a comparison, arithmetic, ...) would fall through to the
	// predicate path → a predicateValue whose ExistsValue is evaluated ABOVE the
	// FlatMap with the binding dead — constant false / NULL, a silent wrong result.
	// EXISTS can be nested arbitrarily deep, so rather than point-handle each shape
	// (which never converges), structurally DETECT any contained EXISTS that is not
	// the directly-foldable top-level shape and reject the query cleanly.
	if pos.isProjection() && ContainsExistsAtom(ctx) && !isDirectlyFoldableProjectedExists(ctx) {
		return nil, &NestedExistsProjectionError{}
	}
	switch c := ctx.(type) {
	case *antlrgen.PredicatedExpressionContext:
		if c.Predicate() != nil {
			pred, err := r.walkPredicatedExpression(c)
			if err != nil {
				return nil, err
			}
			return &predicateValue{pred: pred}, nil
		}
		// A comparison atom is NOT special-cased here: walkAtomInner below
		// resolves it in this same position. Two places deciding what an atom
		// means is the shape of the defect this walk was unified to remove.
		if pos.isProjection() {
			// RFC-141: a parenthesized EXISTS in a projection — `SELECT (EXISTS(
			// ...))` — surfaces here as a PredicatedExpression over a paren-wrap
			// RecordConstructor. Fold the wrapped EXISTS atom as a Value directly,
			// the same as the bare `SELECT EXISTS(...)` case. Projection ONLY: in
			// an operand position the ExistsValue would sit above the FlatMap with
			// the binding dead, so EXISTS stays on the predicate path there.
			if existsAtom := existsAtomInExpressionAtom(c.ExpressionAtom()); existsAtom != nil {
				return r.walkExistsValue(existsAtom)
			}
		}
		// The caller's position is PROPAGATED, not reset. A paren-unwrap inside
		// walkAtom re-enters this function, and resetting here is what made `(x)`
		// resolve differently from `x`.
		return r.walkAtomInner(c.ExpressionAtom(), walkMode{pos: pos})
	case *antlrgen.LogicalExpressionContext:
		pred, err := r.walkLogicalExpression(c)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	case *antlrgen.NotExpressionContext:
		// RFC-141: `NOT EXISTS (...)` in a projection is the boolean negation of
		// the projected ExistsValue — a NotValue over the ExistsValue, so the
		// column carries true/false (ExistsValue.eval reads the existential
		// binding). Only EXISTS surfaces an evaluable Value through the NOT here;
		// other NOT operands stay on the predicate path (their per-row eval is
		// the 3VL predicate, not a column value). Detect the EXISTS atom
		// structurally (no double-walk of non-EXISTS operands).
		if pos.isProjection() {
			if existsAtom := existsAtomOf(c.Expression()); existsAtom != nil {
				childVal, err := r.walkExistsValue(existsAtom)
				if err != nil {
					return nil, err
				}
				return values.NewNotValue(childVal), nil
			}
		}
		// NOT over a bare boolean VALUE is Java's NotValue (the value-context
		// NOT of its ExpressionVisitor), so a value set reaches through it:
		// `NOT CAST(NULL AS BOOLEAN)` collapses to NULL (CollapseNullStrict-
		// ValueOverNullValueRule) and a COALESCE head skips it. The atom is
		// walked once, as the predicate path would walk it; an operand that is
		// itself a predicate keeps the predicate form.
		if atom := bareValueAtom(c.Expression()); atom != nil {
			v, err := r.walkAtom(atom)
			if err != nil {
				return nil, err
			}
			lifted, err := r.liftValueToPredicate(v)
			if err != nil {
				return nil, err
			}
			if _, isPredicate := v.(*predicateValue); !isPredicate {
				return values.NewNotValue(v), nil
			}
			return &predicateValue{pred: r.ResolveNot(lifted)}, nil
		}
		child, err := r.walkPredicateEntry(c.Expression())
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: r.ResolveNot(child)}, nil
	case *antlrgen.ExistsExpressionAtomContext:
		// RFC-141: the SAME ExistsValue is produced for EXISTS regardless of
		// position; the consumer decides. A SELECT-element/projection position
		// uses the ExistsValue directly as the column value; every other
		// position wraps it via ExistsValueToQueryPredicate. The split is
		// structural (which position is being resolved), not a flag on the
		// value — mirroring Java's single-visitor / two-consumer design.
		if pos.isProjection() {
			return r.walkExistsValue(c)
		}
		pred, err := r.walkExistsPredicate(c)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", ctx)}
}

// walkAtom resolves an atom in a BOOLEAN context, where a comparison is a
// predicate and not a value. Arithmetic, bitwise and LIKE operands use it:
// `(a > 3) + 1` and `(a > 3) LIKE 'x'` are type errors, and they must stay
// errors.
func (r *Resolver) walkAtom(atom antlrgen.IExpressionAtomContext) (values.Value, error) {
	return r.walkFunctionOperand(atom, walkMode{pos: posPredicate})
}

// walkOperand is THE operand walk — the Go analogue of the single
// `visit(ctx.expressionAtom())` Java shares across its IS, IN, BETWEEN and
// binary-comparison arms. Every one of those positions accepts a comparison
// as an operand, because a comparison is a boolean-typed expression there.
//
// There is deliberately ONE of these. Giving the IS operand its own walk left
// the sibling positions rejecting `(a > 3)` while IS accepted it — the same
// bug four more times, and the shape of the bug was that each position decided
// for itself what its operand meant.
func (r *Resolver) walkOperand(atom antlrgen.IExpressionAtomContext) (values.Value, error) {
	return r.walkFunctionOperand(atom, walkMode{pos: posOperand})
}

// walkFunctionOperand walks an atom that is about to become a FUNCTION
// ARGUMENT and flattens a single-item record out of the result.
//
// This is where Java puts it. BaseVisitor.resolveFunction defaults
// flattenSingleItemRecords to true (BaseVisitor.java:253-261) and
// SemanticAnalyzer maps it over every argument
// (SemanticAnalyzer.java:991-994), so arithmetic (ExpressionVisitor.java:731),
// comparison (:699), bitwise (:691), logical (:509), NOT (:501), IS NULL
// (:581), LIKE (:615), IN (:627) and BETWEEN (:716-722) all flatten their
// operands. walkAtom and walkOperand are the two Go walks those positions use
// and the ONLY things they are used for, which makes them the exact Go
// analogue of that argument mapping — one place rather than nine call sites
// that could each drift.
//
// The flatten is what lets the record constructor keep its record: `(val)`
// resolves to a one-field record everywhere, and it is consumption AS AN
// ARGUMENT that turns it back into a scalar. Projection position consumes
// nothing, so there the record survives — which is precisely the Java
// behaviour.
func (r *Resolver) walkFunctionOperand(atom antlrgen.IExpressionAtomContext, mode walkMode) (values.Value, error) {
	v, err := r.walkAtomInner(atom, mode)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v), nil
}

// walkAtomInner dispatches concrete ExpressionAtom variants in the caller's
// mode (position). Returns a Value OR — where the position allows a comparison — a
// predicate wrapped as a Value, since the grammar treats binary comparisons as
// atoms but the analyzer surfaces them as predicates.
func (r *Resolver) walkAtomInner(atom antlrgen.IExpressionAtomContext, mode walkMode) (values.Value, error) {
	pos := mode.pos
	if atom == nil {
		return nil, fmt.Errorf("expr.walkAtom: nil atom")
	}
	if bc, ok := atom.(*antlrgen.BinaryComparisonPredicateContext); ok && pos.allowsComparisons() {
		// The UNPARENTHESISED form, e.g. `a > 3 IS NULL`. The parenthesised one
		// reaches the same place through walkRecordConstructorInner below,
		// which is the point: `(x)` and `x` resolve identically.
		pred, err := r.walkBinaryComparison(bc)
		if err != nil {
			return nil, err
		}
		return &predicateValue{pred: pred}, nil
	}
	switch a := atom.(type) {
	case *antlrgen.FullColumnNameExpressionAtomContext:
		return r.walkColumnRef(a.FullColumnName().FullId())
	case *antlrgen.ConstantExpressionAtomContext:
		return r.walkConstant(a.Constant())
	case *antlrgen.RecordConstructorExpressionAtomContext:
		// A parenthesised single expression `(x)` surfaces as a
		// RecordConstructor with exactly one child. Unwrap and
		// recurse IN THE CALLER'S POSITION. Multi-element or named-field record
		// constructors need dedicated support (RecordConstructorValue in
		// cascades) and aren't wired yet.
		return r.walkRecordConstructorInner(a.RecordConstructor(), pos)
	case *antlrgen.SubscriptExpressionContext:
		return r.walkSubscript(a)
	case *antlrgen.MathExpressionAtomContext:
		// `a + b`, `a * b`, etc. Recurse on both operands and
		// resolve via ResolveArithmetic. MOD / DIV / MODULE +
		// integer div are not wired yet — values.ArithmeticOp
		// doesn't expose them.
		return r.walkMathExpression(a)
	case *antlrgen.ArrayConstructorExpressionAtomContext:
		// `[1.0, 0.0, 0.0]` — a numeric array / vector literal (the query
		// vector for a K-NN distance function).
		return r.walkArrayConstructor(a.ArrayConstructor(), mode.allowNullArrayElements)
	case *antlrgen.FunctionCallExpressionAtomContext:
		// Function call — aggregates (COUNT/SUM/MIN/MAX/AVG) +
		// CAST/CONVERT (DataTypeFunctionCall) + the seed scalar set
		// (UPPER/LOWER/LENGTH family). Names outside the seed
		// catalogue decline with UnsupportedExpressionShapeError so
		// the logical-builder text fallback catches them; the full
		// registry lands with the function-catalog port.
		return r.walkFunctionCall(a.FunctionCall())
	case *antlrgen.PreparedStatementParameterAtomContext:
		// `?` (positional) or `?name` / `$name` (named, per the
		// grammar's NAMED_PARAMETER rule [?$][A-Za-z]…) prepared-
		// statement parameter. Surfaces as a values.ParameterValue
		// — Operand composes through the comparison resolver,
		// IsConstantValue declines, ExplainValue renders `?N` /
		// `?name` for plan-cache keying.
		return r.walkPreparedParameter(a.PreparedStatementParameter())
	case *antlrgen.BitExpressionAtomContext:
		return r.walkBitExpression(a)
	case *antlrgen.SubqueryExpressionAtomContext:
		return r.walkScalarSubquery(a)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", atom)}
}

// walkPreparedParameter handles the `?` / `?name` (or `$name`)
// placeholder that appears as a PreparedStatementParameterAtom. The
// grammar's PreparedStatementParameter rule accepts either QUESTION
// (positional, rendered as a single `?`) or NAMED_PARAMETER (the
// `[?$][A-Za-z][A-Za-z0-9_/]*` token form, e.g. `?foo` / `$foo`).
//
// Positional parameters fold to the ordinal of this `?` within the
// statement; numbering is left to the caller (the walker has no
// statement-wide cursor today). The seed assigns ordinal 0 and
// records the literal text — sufficient for plan-time wiring; the
// per-statement counter lands when the binder is plumbed.
func (r *Resolver) walkPreparedParameter(pp antlrgen.IPreparedStatementParameterContext) (values.Value, error) {
	if pp == nil {
		return nil, fmt.Errorf("expr.walkPreparedParameter: nil")
	}
	ppc, ok := pp.(*antlrgen.PreparedStatementParameterContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("PreparedStatementParameter ctx %T", pp)}
	}
	if bound, ok := BoundParameter(ppc.GetStart()); ok {
		return bound, nil
	}
	if ppc.NAMED_PARAMETER() != nil {
		// Lexer rule: NAMED_PARAMETER: [?$][A-Za-z][A-Za-z0-9_/]*
		// Strip the leading sigil (`?` or `$`). Both surface forms
		// fold to the same canonical name in ParameterValue —
		// ExplainValue renders `?name` regardless of whether the
		// user wrote `?foo` or `$foo`. Intentional: one canonical
		// form for plan-cache keying.
		text := ppc.NAMED_PARAMETER().GetText()
		if len(text) < 2 || (text[0] != '?' && text[0] != '$') {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("NAMED_PARAMETER token %q", text)}
		}
		return values.NewNamedParameterValue(text[1:]), nil
	}
	if ppc.QUESTION() != nil {
		// 1-based ordinal, statement-scoped — matches Go's
		// database/sql NamedValue.Ordinal so binders can index by
		// position without remapping. Two `?` in the same statement
		// get distinct ordinals, so plan-cache keys derived via
		// ExplainValue normalise to `?1` / `?2` (etc.) — different
		// bind values share one cache entry, but `WHERE x=? AND y=?`
		// stays distinct from `WHERE x=?`.
		r.nextOrdinal++
		return values.NewParameterValue(r.nextOrdinal), nil
	}
	return nil, &UnsupportedExpressionShapeError{Shape: "PreparedStatementParameter with no QUESTION/NAMED_PARAMETER"}
}
