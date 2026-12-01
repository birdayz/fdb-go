// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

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
