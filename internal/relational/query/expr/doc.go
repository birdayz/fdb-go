// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package expr is the parse-tree → values.Value resolver. It
// bridges the two main Phase 3 seam packages:
//
//   - internal/relational/query/semantic — identifier resolution,
//     catalog lookup, scope chain.
//   - internal/recordlayer/query/plan/cascades — Value / Predicate
//     hierarchy.
//
// Neither semantic nor cascades depends on the other. expr sits
// above both and owns the logic that turns a parsed SQL expression
// into a typed Value tree with every identifier resolved against a
// Scope.
//
// # API
//
// Two layers:
//
//   - Resolver.Resolve* primitives — programmatic construction of
//     Value / Predicate trees from already-walked parts (caller
//     supplies each argument). Useful for tests and for synthetic
//     expressions the analyzer constructs from other inputs.
//   - Resolver.WalkExpression / WalkPredicate — parse-tree driver.
//     Dispatches ANTLR IExpressionContext variants to the right
//     Resolve* method, recursing into child contexts.
//
// Call WalkExpression for Value-returning expressions (SELECT list
// items, arithmetic operands). Call WalkPredicate for QueryPredicate-
// returning expressions (WHERE / HAVING clauses).
//
// # Handled shapes
//
//   - Columns: bare (`col`) and qualified (`t.col`).
//   - Constants: integer (width-narrowed like Java's parseDecimal),
//     float, string, NULL.
//   - Arithmetic: +, -, *, /.
//   - Comparisons: =, <>, !=, <, <=, >, >=, IS [NOT] DISTINCT FROM.
//   - Logical: AND / OR / NOT (with left-deep chain flattening).
//   - Unary predicates: IS NULL / IS NOT NULL.
//   - BETWEEN (desugars to AND(>=, <=)).
//   - IN with explicit literal list.
//   - LIKE (no ESCAPE).
//   - Aggregate function calls: COUNT / COUNT(*) / SUM / MIN / MAX / AVG.
//   - Parenthesised expressions (single-element RecordConstructor
//     unwrap).
//
// # Not handled (returns UnsupportedExpressionShapeError)
//
//   - Scalar function calls (UPPER, LOWER, LENGTH, …).
//   - LIKE with ESCAPE.
//   - IN with subquery / parameter / single-column.
//   - CAST to FLOAT / DOUBLE / BYTES / UUID / VECTOR (seed
//     ValueType only covers INT / STRING / BOOL — the full Type
//     hierarchy port lands in Phase 4.0).
//   - Multi-element or named-field record constructors.
//
// CAST and CONVERT to INT / BIGINT / STRING / BOOLEAN are wired
// via DataTypeFunctionCall; XOR desugars to
// (a OR b) AND NOT (a AND b); IS [NOT] TRUE / FALSE desugars via
// the 2VL `(x IS NOT NULL) AND (x = literal)` shape.
//
// Callers catching UnsupportedExpressionShapeError can fall back to
// the existing logical-builder path, which handles the full grammar
// surface at a less-structured level.
package expr
