// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package expr is the AST → values.Value resolver. It bridges the two main
// seam packages:
//
//   - internal/relational/query/semantic — identifier resolution,
//     catalog lookup, scope chain.
//   - internal/recordlayer/query/plan/cascades — Value / Predicate
//     hierarchy.
//
// Neither semantic nor cascades depends on the other. expr sits above both and
// owns the logic that turns a parsed SQL expression (an ast.Expr) into a typed
// Value tree with every identifier resolved against a Scope. It imports neither
// the generated parser nor ANTLR (archdeps R12): the planner, which still reads
// ANTLR parse trees, hands it the AST expression of the context it walks.
//
// # API
//
// Two layers:
//
//   - Resolver.Resolve* primitives — programmatic construction of Value /
//     Predicate trees from already-walked parts (the caller supplies each
//     argument). Useful for tests and for synthetic expressions the analyzer
//     constructs from other inputs.
//   - Resolver.WalkExpressionAST / WalkExpressionForProjectionAST /
//     WalkPredicateAST (with its WHERE and operand forms) / WalkMacroBodyAST —
//     the AST driver. It dispatches each node kind to the right Resolve*
//     method, recursing into child expressions in source order.
//
// Call WalkExpressionAST for Value-returning expressions, and
// WalkPredicateAST for QueryPredicate-returning ones (WHERE / HAVING clauses).
//
// # Bindings
//
// A statement's bound parameters and runtime constants live in a Bindings
// table keyed by the byte offset of the site in the statement's text
// (Resolver.SetBindings). A literal that the plan cache replaces by a
// statement-pool reference reads as that reference, and a decision made from its
// value pins it through the table. Nothing is bound process-wide.
//
// # Declined shapes
//
// A shape the walker has no meaning for is an UnsupportedExpressionShapeError.
// The planner maps it, and the semantic errors the walk returns, to the
// SQLSTATE-classified errors it reports.
package expr
