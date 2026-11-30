// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// walkCaseConsequent resolves a CASE THEN/ELSE arm.
//
// A comparison is a LEGAL consequent: `CASE WHEN id = 1 THEN a > 3 ELSE FALSE
// END` produces a boolean-valued column. Java's visitCaseFunctionCall asserts
// BOOLEAN on the CONDITION only and passes the consequent through untyped, and
// __pick_value / PickValue folds the alternatives with Type.maximumType, which
// unifies BOOLEAN with BOOLEAN without complaint.
//
// This walk used to be the plain predicate-context one, justified by a claim
// that Java rejects a comparison consequent. Measured against the live Java
// conformance server, Java ACCEPTS it and Go rejected it with 0AF00 — the claim
// was inverted, and it had hardened into an asserted parity invariant. The
// measurement is committed as conformance's boolean-operand probe so the
// behaviour is sourced rather than remembered.
//
// posOperand rather than posProjection: the consequent is a value position, but
// it is not the SELECT item whose EXISTS folding rules depend on the FlatMap
// binding, so EXISTS stays exactly where it was.
//
// The FLATTEN is what makes `THEN (5)` mean 5. Java's visitCaseFunctionCall
// ends at resolveFunction("__pick_value", …) (ExpressionVisitor.java:425), and
// resolveFunction defaults flattenSingleItemRecords to true
// (BaseVisitor.java:254-256), so every CASE ARM is a function argument and a
// one-field record built by `( expr )` collapses back to its element. Without
// it Go carried the record into the pick: measured against the live JVM,
// `CASE WHEN a = 1 THEN (5) ELSE 6 END` answered 5 in Java and in Go failed
// planning with 0AF00 "placeholder type is not exact", while
// `THEN (5) ELSE (6)` typed cleanly and returned a STRUCT column where a
// BIGINT belonged.
//
// posOperand alone does not do this. It selects how the ATOM is read; the
// flatten lives in walkFunctionOperand, which this path does not go through —
// walkExpressionInner is the expression entry, not the argument entry. That is
// exactly why the gap existed in a position that already looked like an
// operand.
//
// A MULTI-element record is untouched, here and in Java: FlattenRecordWithOneField
// collapses only a one-field record, so `THEN (5, 6)` stays the struct both
// engines return.
func (r *Resolver) walkCaseConsequent(ctx antlrgen.IExpressionContext) (values.Value, error) {
	v, err := r.walkExpressionInner(ctx, posOperand)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v), nil
}

// flattenedExpression walks an EXPRESSION that is about to become a function
// argument and flattens a one-field record out of the result — the expression
// counterpart of walkFunctionOperand, which does the same thing for an ATOM.
//
// Both exist because the grammar hands the two positions different context
// types, not because they mean different things: `( expr )` is a one-field
// record wherever it is written, and consumption AS AN ARGUMENT is what turns
// it back into a scalar (see walkFunctionOperand's note, and Java's
// SemanticAnalyzer.resolveScalarFunction flattenSingleItemRecords).
func (r *Resolver) flattenedExpression(ctx antlrgen.IExpressionContext) (values.Value, error) {
	v, err := r.walkExpressionEntry(ctx)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v), nil
}

// walkCaseFunctionCall handles searched CASE expressions:
//
//	CASE WHEN cond1 THEN val1 WHEN cond2 THEN val2 ELSE def END
//
// Produces PickValue(ConditionSelectorValue([cond1, cond2, TRUE]), [val1, val2, def]).
// Matches Java's ExpressionVisitor.visitCaseFunctionCall.
func (r *Resolver) walkCaseFunctionCall(ctx *antlrgen.CaseFunctionCallContext) (values.Value, error) {
	if ctx == nil {
		return nil, fmt.Errorf("expr.walkCaseFunctionCall: nil")
	}
	alts := ctx.AllCaseFuncAlternative()
	implications := make([]values.Value, 0, len(alts)+1)
	alternatives := make([]values.Value, 0, len(alts)+1)

	for _, alt := range alts {
		altCtx, ok := alt.(*antlrgen.CaseFuncAlternativeContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CaseFuncAlternative ctx %T", alt)}
		}
		condArg := altCtx.GetCondition()
		if condArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "CASE WHEN without condition"}
		}
		condArgCtx, ok := condArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CASE condition arg ctx %T", condArg)}
		}
		condVal, err := r.walkCaseCondition(condArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		implications = append(implications, condVal)

		consArg := altCtx.GetConsequent()
		if consArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "CASE THEN without consequent"}
		}
		consArgCtx, ok := consArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CASE consequent arg ctx %T", consArg)}
		}
		consVal, err := r.walkCaseConsequent(consArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		alternatives = append(alternatives, consVal)
	}

	if ctx.ELSE() != nil {
		implications = append(implications, values.NewBooleanValue(true))
		elseArg := ctx.GetElseArg()
		if elseArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "CASE ELSE without arg"}
		}
		elseArgCtx, ok := elseArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CASE ELSE arg ctx %T", elseArg)}
		}
		elseVal, err := r.walkCaseConsequent(elseArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		alternatives = append(alternatives, elseVal)
	}

	selector := values.NewConditionSelectorValue(implications)
	typ := caseResultType(alternatives)
	return values.NewPickValue(selector, promoteTemporalBranches(alternatives, typ), typ), nil
}

// caseResultType computes a CASE expression's result type as the common
// supertype (Java's Type.maximumType) of its THEN/ELSE branch values, made
// nullable (a CASE with no matching branch and no ELSE yields NULL). Falls
// back to UnknownType when any branch type is itself unknown or the branches
// cannot be unified — preserving the prior conservative behaviour rather than
// guessing. Without this the result-set column metadata reports UNKNOWN for
// every CASE (Java reports the branch type).
func caseResultType(alternatives []values.Value) values.Type {
	return values.CommonValueType(alternatives)
}

// walkSimpleCaseFunctionCall handles simple CASE expressions:
//
//	CASE expr WHEN val1 THEN res1 WHEN val2 THEN res2 ELSE def END
//
// Desugars to: PickValue(ConditionSelectorValue([expr=val1, expr=val2, TRUE]), [res1, res2, def])
// where each implication is a comparison predicate (expr = valN).
//
// This form is a Go EXTENSION. Java's BaseVisitor.visitCaseExpressionFunctionCall
// (BaseVisitor.java:1450) is `return visitChildren(ctx)` — the visitor does not
// implement it — so there is no Java behaviour to match here, only Go's own
// consistency to keep. Every operand therefore flattens a one-field record the
// way the searched form's arms do and the way every other argument position in
// this resolver does: leaving `CASE x WHEN (1) THEN …` broken while
// `CASE WHEN x = (1) THEN …` works would be an inconsistency with no reason
// behind it. flattenOperandValue is the shared spelling.
func (r *Resolver) walkSimpleCaseFunctionCall(ctx *antlrgen.CaseExpressionFunctionCallContext) (values.Value, error) {
	if ctx == nil {
		return nil, fmt.Errorf("expr.walkSimpleCaseFunctionCall: nil")
	}
	discriminator, err := r.flattenedExpression(ctx.Expression())
	if err != nil {
		return nil, err
	}

	alts := ctx.AllCaseFuncAlternative()
	implications := make([]values.Value, 0, len(alts)+1)
	alternatives := make([]values.Value, 0, len(alts)+1)

	for _, alt := range alts {
		altCtx, ok := alt.(*antlrgen.CaseFuncAlternativeContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CaseFuncAlternative ctx %T", alt)}
		}
		condArg := altCtx.GetCondition()
		if condArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "simple CASE WHEN without condition"}
		}
		condArgCtx, ok := condArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("simple CASE condition arg ctx %T", condArg)}
		}
		whenVal, err := r.flattenedExpression(condArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		eqPred, err := r.ResolveComparison(predicates.ComparisonEquals, discriminator, whenVal)
		if err != nil {
			return nil, err
		}
		implications = append(implications, &predicateValue{pred: eqPred})

		consArg := altCtx.GetConsequent()
		if consArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "simple CASE THEN without consequent"}
		}
		consArgCtx, ok := consArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("simple CASE consequent arg ctx %T", consArg)}
		}
		consVal, err := r.flattenedExpression(consArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		alternatives = append(alternatives, consVal)
	}

	if ctx.ELSE() != nil {
		implications = append(implications, values.NewBooleanValue(true))
		elseArg := ctx.GetElseArg()
		if elseArg == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "simple CASE ELSE without arg"}
		}
		elseArgCtx, ok := elseArg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("simple CASE ELSE arg ctx %T", elseArg)}
		}
		elseVal, err := r.flattenedExpression(elseArgCtx.Expression())
		if err != nil {
			return nil, err
		}
		alternatives = append(alternatives, elseVal)
	}

	selector := values.NewConditionSelectorValue(implications)
	typ := caseResultType(alternatives)
	return values.NewPickValue(selector, promoteTemporalBranches(alternatives, typ), typ), nil
}

// walkCaseCondition resolves a CASE WHEN condition expression. The
// condition can be either a plain value (boolean column) or a
// predicate (comparison like `score = 0`). Returns a Value that
// evaluates to boolean for use in ConditionSelectorValue.
// walkCaseCondition resolves the WHEN condition of a SEARCHED case, which is a
// boolean condition by definition — so it is walked as a PREDICATE first, and
// only as a value if no predicate reading exists.
//
// The order is load-bearing. This grammar parses `( expr )` as a one-field
// RECORD constructor (the same production that builds `(x, y)`), and a value
// walk of a parenthesized COMPOUND boolean succeeds by building that record
// around the predicate. Walking values first therefore accepted `{_0: predicate}`
// as the condition and compared the RECORD with TRUE — never equal, so every row
// took the ELSE branch, silently:
//
//	CASE WHEN  a = 1 AND b = 1  THEN 1 ELSE 0 END -> WHEN(predicate, TRUE)
//	CASE WHEN (a = 1 AND b = 1) THEN 1 ELSE 0 END -> WHEN({_0: predicate}, TRUE)
//
// A parenthesized simple comparison was unaffected — the value walk fails on it
// and the old fallback rescued it — which is why the defect hid: `(a = 1)`
// worked and `(a = 1 AND b = 1)` did not.
//
// The predicate path already treats a parenthesized condition as a GROUPING
// (walkPredicatedExpression → unwrapParenPredicate), which is what parentheses
// mean, and it lifts a bare value used as a condition the way Java does. So
// asking it first is both the correct reading of a searched CASE and the one
// that makes the two spellings agree.
// A DATATYPE_MISMATCH from the predicate walk is an ANSWER, not a decline, and
// must not fall through to the value walk. The two failure kinds mean opposite
// things:
//
//	UnsupportedExpressionShapeError  "I have no predicate reading of this shape"
//	                                 -> the value walk may well have one
//	DATATYPE_MISMATCH                "this IS a condition and its type is wrong"
//	                                 -> the value walk has the same wrong value
//
// walkPredicatedExpression's bare-value lift raises the second for a
// definitively-typed non-boolean, mirroring Java's
// Expression.Utils.toUnderlyingPredicate. Swallowing it turned a rejected query
// into a silently wrong one: `CASE WHEN 1 THEN 'p' ELSE 'q' END` walked as a
// value, compared the integer with TRUE, and every row took the ELSE branch.
// Measured against the live JVM — Java answers "argument of case when must be
// of boolean type" for an integer literal, an integer column, a string literal,
// a string column and an arithmetic expression, and Go answered 'q' for every
// row of all five (conformance/case_condition_typing_java_probe_test.go).
//
// NULL is deliberately unaffected and is NOT reached by this: the lift folds a
// NULL value to an unknown ConstantPredicate at step 2, BEFORE the type switch
// that raises the mismatch, so `CASE WHEN NULL` still resolves and still takes
// the ELSE branch — which is what SQL says a non-TRUE condition does. Java
// rejects that one too, and that permissive divergence is the same open owner
// decision as the parenthesized condition, not something this change settles.
func (r *Resolver) walkCaseCondition(ctx antlrgen.IExpressionContext) (values.Value, error) {
	pred, predErr := r.walkPredicateEntry(ctx)
	if predErr == nil {
		return &predicateValue{pred: pred}, nil
	}
	var apiErr *api.Error
	if errors.As(predErr, &apiErr) && apiErr.Code == api.ErrCodeDatatypeMismatch {
		return nil, predErr
	}
	v, err := r.walkExpressionEntry(ctx)
	if err != nil {
		return nil, predErr
	}
	return v, nil
}
