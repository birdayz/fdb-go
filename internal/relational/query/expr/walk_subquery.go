// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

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

// walkScalarSubquery handles `(SELECT ...)` scalar subquery atoms.
// Delegates to the Resolver's SubqueryPlanner.BuildScalar to build
// the inner query's logical plan and allocate a fresh alias. Returns
// a ScalarSubqueryValue referencing the alias. Declines with
// UnsupportedExpressionShapeError when no SubqueryPlanner is installed.
func (r *Resolver) walkScalarSubquery(ctx *antlrgen.SubqueryExpressionAtomContext) (values.Value, error) {
	if r.subqueryPlanner == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "scalar subquery (no SubqueryPlanner)"}
	}
	q := ctx.Query()
	if q == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "scalar subquery without inner Query"}
	}
	alias, typ, err := r.subqueryPlanner.BuildScalar(q)
	if err != nil {
		return nil, err
	}
	return values.NewScalarSubqueryValue(alias, typ), nil
}

// walkExistsPredicate handles `EXISTS (SELECT ...)`. Delegates to the
// Resolver's SubqueryPlanner to build the inner query's logical plan
// and allocate a fresh existential alias. Returns an
// ExistentialValuePredicate over a QuantifiedObjectValue of the alias
// (RFC-141: the single EXISTS representation, built via the ExistsValue
// → toQueryPredicate bridge). Declines with UnsupportedExpressionShapeError
// when no SubqueryPlanner is installed.
func (r *Resolver) walkExistsPredicate(ctx *antlrgen.ExistsExpressionAtomContext) (predicates.QueryPredicate, error) {
	if r.subqueryPlanner == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "EXISTS (no SubqueryPlanner)"}
	}
	q := ctx.Query()
	if q == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "EXISTS without inner Query"}
	}
	alias, flowed, err := r.subqueryPlanner.BuildExists(q)
	if err != nil {
		return nil, err
	}
	exists, err := values.NewExistsValue(alias, flowed)
	if err != nil {
		return nil, err
	}
	return predicates.ExistsValueToQueryPredicate(exists), nil
}

// walkExistsValue handles `EXISTS (SELECT ...)` in a SELECT-element /
// projection position (RFC-141 Phase 2). It builds the SAME ExistsValue as
// walkExistsPredicate, but returns it directly as a column Value rather than
// bridging to an ExistentialValuePredicate — the consumer (projection) places
// the boolean in the result record; ExistsValue.eval reads the existential
// binding the FlatMap establishes (bound non-null ⇒ true, NULL ⇒ false). The
// existential subquery is registered via the SAME BuildExists call, so the
// translator attaches the existential quantifier identically to the WHERE case
// (the projected-alias registration step collects it into the subquery list).
func (r *Resolver) walkExistsValue(ctx *antlrgen.ExistsExpressionAtomContext) (values.Value, error) {
	if r.subqueryPlanner == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "EXISTS (no SubqueryPlanner)"}
	}
	q := ctx.Query()
	if q == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "EXISTS without inner Query"}
	}
	alias, flowed, err := r.subqueryPlanner.BuildExists(q)
	if err != nil {
		return nil, err
	}
	return values.NewExistsValue(alias, flowed)
}

// existsAtomOf returns the ExistsExpressionAtomContext if ctx is (or wraps) an
// EXISTS atom, else nil. Used to detect `NOT EXISTS (...)` structurally in a
// projection so it lowers to NotValue(ExistsValue) without speculatively walking
// non-EXISTS operands.
//
// Three parse shapes carry an EXISTS atom (verified against the grammar):
//
//	NOT EXISTS(q)       NotExpression -> ExistsExpressionAtom            (direct)
//	NOT (EXISTS(q))     NotExpression -> PredicatedExpression
//	                      -> RecordConstructorExpressionAtom            (paren-wrap)
//	                        -> RecordConstructor -> ExpressionWithOptionalName
//	                          -> ExistsExpressionAtom
//	NOT ((EXISTS(q)))   same, nested one more paren-wrap (handled by recursion)
//
// The parenthesized form surfaced as a PredicatedExpression
// over a single-element unnamed RecordConstructor — the same paren-wrap shape
// walkRecordConstructor unwraps — so existsAtomOf must descend through it to
// find the ExistsExpressionAtom; otherwise NOT (EXISTS(...)) falls to the
// predicate path and projects NULL.
func existsAtomOf(ctx antlrgen.IExpressionContext) *antlrgen.ExistsExpressionAtomContext {
	switch c := ctx.(type) {
	case *antlrgen.ExistsExpressionAtomContext:
		return c
	case *antlrgen.PredicatedExpressionContext:
		// A grammar Predicate (IS NULL, BETWEEN, ...) attached makes this a real
		// predicate, not a transparent paren-wrap — not an EXISTS atom.
		if c.Predicate() != nil {
			return nil
		}
		return existsAtomInExpressionAtom(c.ExpressionAtom())
	}
	return nil
}

// existsAtomInExpressionAtom finds an ExistsExpressionAtom wrapped in a
// single-element unnamed parenthesized RecordConstructor (`(EXISTS(...))`).
// Returns nil for any other atom shape. Note: EXISTS is an alternative of the
// `expression` rule (not `expressionAtom`), so a bare EXISTS never arrives as an
// IExpressionAtomContext — only the paren-wrap RecordConstructor does, whose
// inner Expression() is the IExpressionContext routed back through existsAtomOf.
func existsAtomInExpressionAtom(atom antlrgen.IExpressionAtomContext) *antlrgen.ExistsExpressionAtomContext {
	rc, ok := atom.(*antlrgen.RecordConstructorExpressionAtomContext)
	if !ok {
		return nil
	}
	rcc, ok := rc.RecordConstructor().(*antlrgen.RecordConstructorContext)
	if !ok || rcc.OfTypeClause() != nil {
		return nil
	}
	exprs := rcc.AllExpressionWithOptionalName()
	if len(exprs) != 1 {
		return nil
	}
	ewon, ok := exprs[0].(*antlrgen.ExpressionWithOptionalNameContext)
	if !ok || ewon.Uid() != nil {
		// A named field is a real record constructor, not a paren-wrap.
		return nil
	}
	// Recurse: handles nested parens `((EXISTS(...)))` and the inner
	// PredicatedExpression wrapper around the EXISTS atom.
	return existsAtomOf(ewon.Expression())
}

// isDirectlyFoldableProjectedExists reports whether a SELECT-list expression is
// one of the directly-foldable projected-EXISTS shapes — the cases the
// walkExpressionInner switch lowers to an evaluable ExistsValue (or its NOT)
// placed in the projection's result value, where the FlatMap evaluates it with
// the existential binding live. Exactly three shapes (mirroring the switch arms):
//
//   - a bare top-level `EXISTS(...)` — an *ExistsExpressionAtomContext;
//   - a top-level `NOT EXISTS(...)` / `NOT (EXISTS(...))` — a *NotExpressionContext
//     whose operand resolves to an EXISTS atom (existsAtomOf);
//   - a parenthesized `(EXISTS(...))` — a *PredicatedExpressionContext (no grammar
//     Predicate attached) whose ExpressionAtom wraps an EXISTS atom
//     (existsAtomInExpressionAtom).
//
// Any OTHER expression that merely CONTAINS an EXISTS somewhere (a CASE, an
// AND/OR, a comparison, an arithmetic) is NOT directly foldable; the
// backstop rejects it. Used only in projection position.
func isDirectlyFoldableProjectedExists(ctx antlrgen.IExpressionContext) bool {
	switch c := ctx.(type) {
	case *antlrgen.ExistsExpressionAtomContext:
		return true
	case *antlrgen.NotExpressionContext:
		return existsAtomOf(c.Expression()) != nil
	case *antlrgen.PredicatedExpressionContext:
		if c.Predicate() != nil {
			return false
		}
		return existsAtomInExpressionAtom(c.ExpressionAtom()) != nil
	}
	return false
}

// introducesNestedQueryScope reports whether tree is a parse-tree node that opens
// a NEW query scope nested inside an expression — a SCALAR subquery `(subquery)`
// used as a value (SubqueryExpressionAtomContext) or an `x IN (subquery)` body
// (InListContext with a QueryExpressionBody). Each such subquery is translated in
// its OWN context, so its WHERE / projection / ORDER BY EXISTS atoms belong to
// that subquery, not the enclosing expression. The structural EXISTS detectors
// below treat these as BOUNDARIES and do not descend into them — otherwise an
// EXISTS that is the nested subquery's own concern would be mis-attributed to the
// outer expression and falsely rejected (RFC-141 R4).
//
// An ExistsExpressionAtomContext (`EXISTS (subquery)`) ALSO opens a query scope,
// but it is the thing the detectors WANT to match at the current level — so it is
// NOT a boundary here. Callers match it explicitly before descent; matching it
// returns true without recursing, so its own subquery is likewise not descended.
func introducesNestedQueryScope(tree antlr.Tree) bool {
	switch tree.(type) {
	case *antlrgen.SubqueryExpressionAtomContext:
		return true
	case *antlrgen.InListContext:
		// `x IN (SELECT ...)`: the InList wraps a QueryExpressionBody. (An
		// `x IN (a, b, c)` value list has no QueryExpressionBody and carries no
		// nested query scope — but it also carries no EXISTS atom, so treating it
		// as a boundary is harmless. We only need the IN-subquery form stopped.)
		return true
	}
	return false
}

// ContainsExistsAtom reports whether the parse tree rooted at ctx contains an
// EXISTS subquery atom at the CURRENT query level — a structural (typed-node)
// walk, no GetText / text matching. Used by the logical builder to reject query
// shapes (e.g. GROUP BY on an EXISTS expression) where the projected/grouped
// EXISTS cannot be folded and would otherwise be silently dropped (RFC-141 §8
// safety guard).
//
// The walk STOPS at nested-subquery boundaries (introducesNestedQueryScope): an
// EXISTS belonging to a nested scalar / IN subquery's OWN clause is that
// subquery's concern (classified in its own translation context), not the outer
// expression's — descending into it would mis-attribute the inner EXISTS to the
// outer level and falsely reject a query the outer level handles fine (RFC-141 R4
// RFC-141 R4). The EXISTS atom itself is matched before descent, so its own
// subquery is correctly never descended either.
func ContainsExistsAtom(ctx antlr.Tree) bool {
	if ctx == nil {
		return false
	}
	// Match an EXISTS atom at the current level (before any boundary check) — this
	// is the node we want; do not descend into its own subquery.
	if _, ok := ctx.(*antlrgen.ExistsExpressionAtomContext); ok {
		return true
	}
	// A nested subquery boundary: its EXISTS atoms are classified in its own
	// translation context — do not descend.
	if introducesNestedQueryScope(ctx) {
		return false
	}
	for i := 0; i < ctx.GetChildCount(); i++ {
		if ContainsExistsAtom(ctx.GetChild(i)) {
			return true
		}
	}
	return false
}

// ContainsSubqueryAtom reports whether the parse tree rooted at ctx contains a
// SCALAR subquery atom `(SELECT ...)` (SubqueryExpressionAtomContext) or an
// `x IN (SELECT ...)` subquery body (an InListContext carrying a
// QueryExpressionBody) at the CURRENT query level. A structural typed-node walk,
// no GetText.
//
// Used by the logical builder to reject these subquery shapes cleanly in
// positions that do not install a SubqueryPlanner — notably a JOIN ON clause,
// where Go (like Java) does not support IN-subqueries or correlated scalar
// subqueries. Without this, the ON resolver's WalkPredicate declines the shape
// with UnsupportedExpressionShapeError and the caller silently DROPS the whole
// ON predicate → the join degrades to a CROSS PRODUCT (silent wrong rows). EXISTS
// atoms are matched separately by ContainsExistsAtom (EXISTS-in-ON IS supported).
//
// An `x IN (a, b, c)` value list (no QueryExpressionBody) is NOT a subquery and
// is not matched; the walk descends into its elements in case one is itself a
// scalar subquery. A matched subquery atom is not descended into — its inner
// SELECT is that subquery's own concern.
func ContainsSubqueryAtom(ctx antlr.Tree) bool {
	if ctx == nil {
		return false
	}
	switch c := ctx.(type) {
	case *antlrgen.SubqueryExpressionAtomContext:
		return true
	case *antlrgen.InListContext:
		if c.QueryExpressionBody() != nil {
			return true
		}
	}
	for i := 0; i < ctx.GetChildCount(); i++ {
		if ContainsSubqueryAtom(ctx.GetChild(i)) {
			return true
		}
	}
	return false
}

// WhereExistsInScalarPosition reports whether the WHERE expression rooted at ctx
// contains an EXISTS atom that is NOT in a directly-handled top-level boolean
// position — i.e. it is buried inside a SCALAR expression (a CASE, a comparison
// operand, an arithmetic, a function-call argument). Such an EXISTS lowers to a
// scalar Value with no existential quantifier driving it, so it evaluates to a
// constant false → a silent wrong result. The WHERE companion to
// isDirectlyFoldableProjectedExists (RFC-141 R4).
//
// An EXISTS is directly-handled in WHERE iff the path from the WHERE root to the
// atom traverses ONLY boolean-combinator nodes: AND/OR (LogicalExpression), NOT
// (NotExpression), and a transparent paren-wrap (a PredicatedExpression with no
// grammar Predicate over a single-element RecordConstructor, or its
// ExpressionAtom). The descent below mirrors that whitelist: it recurses through
// those nodes, treating a reached EXISTS atom (directly, or via existsAtomOf for
// the NOT/paren shapes) as handled. The moment a node that is NOT a boolean
// combinator still CONTAINS an EXISTS atom beneath it, that EXISTS is buried in
// scalar position → return true.
func WhereExistsInScalarPosition(ctx antlrgen.IExpressionContext) bool {
	if ctx == nil {
		return false
	}
	// A directly-handled top-level EXISTS / NOT-EXISTS / paren-(NOT-)EXISTS: the
	// whole node IS the existential boolean term — nothing buried here.
	if existsAtomOf(ctx) != nil {
		return false
	}
	switch c := ctx.(type) {
	case *antlrgen.LogicalExpressionContext:
		// AND / OR: each operand is itself a boolean term — recurse.
		for _, e := range c.AllExpression() {
			if WhereExistsInScalarPosition(e) {
				return true
			}
		}
		return false
	case *antlrgen.NotExpressionContext:
		// NOT(<expr>): the operand is a boolean term — recurse. (existsAtomOf
		// above already handled NOT directly over a bare/paren EXISTS.)
		return WhereExistsInScalarPosition(c.Expression())
	case *antlrgen.PredicatedExpressionContext:
		// A transparent paren-wrap (no grammar Predicate) over a single-element
		// RecordConstructor is a boolean pass-through — recurse into the wrapped
		// expression. Any other PredicatedExpression (a real grammar Predicate:
		// comparison, IN, BETWEEN, IS — i.e. a SCALAR/relational context) that
		// nonetheless contains an EXISTS atom is buried.
		if c.Predicate() == nil {
			if inner := unwrapParenExpression(c.ExpressionAtom()); inner != nil {
				return WhereExistsInScalarPosition(inner)
			}
		}
		return ContainsExistsAtom(ctx)
	}
	// Any other expression node (comparison, arithmetic, CASE, function call, …)
	// is a scalar context — if it contains an EXISTS atom, that EXISTS is buried.
	return ContainsExistsAtom(ctx)
}

// AnyWhereExistsInScalarPosition reports whether the parse subtree rooted at tree
// contains ANY WHERE clause whose expression has an EXISTS atom buried in a scalar
// position (per WhereExistsInScalarPosition). Used to guard statement forms whose
// WHERE is nested and not directly accessible — notably `INSERT … SELECT … WHERE
// CASE WHEN EXISTS(...) …`, whose SELECT-body WHERE is rebuilt through a path that
// bypasses the per-statement WHERE guard. A structural typed-node walk
// (WhereExprContext), no GetText. (RFC-141 R4.)
func AnyWhereExistsInScalarPosition(tree antlr.Tree) bool {
	if tree == nil {
		return false
	}
	if we, ok := tree.(*antlrgen.WhereExprContext); ok {
		if WhereExistsInScalarPosition(we.Expression()) {
			return true
		}
	}
	for i := 0; i < tree.GetChildCount(); i++ {
		child := tree.GetChild(i)
		// Stop at nested-subquery boundaries: a scalar / IN subquery nested in an
		// expression has its OWN WHERE, classified in its own translation context.
		// Descending into it would mis-attribute that subquery's buried-scalar
		// EXISTS to the INSERT's SELECT body and falsely reject (RFC-141 R4).
		// The nested subquery's WHERE is guarded when it plans in its
		// own context. (The INSERT's own SELECT-body WHERE — a WhereExprContext
		// child of the SELECT, not nested under a SubqueryExpressionAtom — is still
		// reached, since the SELECT body itself is not a nested-query-scope node.)
		if introducesNestedQueryScope(child) {
			continue
		}
		if AnyWhereExistsInScalarPosition(child) {
			return true
		}
	}
	return false
}
