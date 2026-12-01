// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

// NestedExistsProjectionError signals a SELECT-list item that CONTAINS an EXISTS
// subquery atom but is NOT a directly-foldable projected EXISTS — i.e. the EXISTS
// is nested inside another expression (`CASE WHEN EXISTS(...) THEN ...`,
// `EXISTS(...) AND x`, a comparison, an arithmetic, ...) rather than being the
// whole SELECT item or its single (paren/NOT) wrapper.
//
// Unlike UnsupportedExpressionShapeError (which the projection callers SWALLOW
// to fall back to the logical-builder text path), this error MUST reject the
// query: the text-fallback path would route the nested EXISTS through the
// predicate walk, registering the existential subquery but evaluating the
// ExistsValue ABOVE the FlatMap with the binding dead — constant false / NULL,
// a silent wrong result. The callers (logical_predicate.go, plan_visitor.go)
// convert it to ErrCodeUnsupportedQuery (RFC-141 R4 convergence
// backstop, P1b).
type NestedExistsProjectionError struct{}

func (e *NestedExistsProjectionError) Error() string {
	return "projected EXISTS in this query shape is not yet supported"
}
