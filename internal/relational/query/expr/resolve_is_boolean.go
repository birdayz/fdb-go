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
)

// resolveIsBoolean desugars `x IS [NOT] TRUE` and `x IS [NOT] FALSE`
// into the 2VL-correct form `(x IS NOT NULL) AND (x = literal)` (and
// NOT-wrapped for the negated form). The naive `x = TRUE` differs
// from SQL's `x IS TRUE` on NULL inputs:
//
//	NULL = TRUE  → UNKNOWN   (Kleene 3VL)
//	NULL IS TRUE → FALSE     (SQL 2VL — definite)
//
// The difference is invisible at the WHERE top level (UNKNOWN is
// treated as not-selected, same as FALSE) but diverges once the
// predicate is nested under NOT, OR, or any downstream expression
// that distinguishes UNKNOWN from FALSE. The explicit null-check
// forces the correct 2VL outcome.
func (r *Resolver) resolveIsBoolean(lhs values.Value, literal, negated bool) (predicates.QueryPredicate, error) {
	notNull, err := r.ResolveIsNotNull(lhs)
	if err != nil {
		return nil, err
	}
	eq := predicates.NewComparisonPredicate(lhs, predicates.Comparison{
		Type: predicates.ComparisonEquals, Operand: values.NewBooleanValue(literal),
	})
	isBool := r.ResolveAnd(notNull, eq)
	if negated {
		return r.ResolveNot(isBool), nil
	}
	return isBool, nil
}
