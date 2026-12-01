// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
)

// SubqueryPlanner is the callback interface for building subquery
// plans from the expr walker. The embedded package provides the
// implementation that calls buildLogicalPlanForQuery and stores the
// result. The Resolver itself is agnostic to how the plan is built —
// it only needs a fresh alias and the plan reference.
//
// BuildExists receives the inner Query context from an
// ExistsExpressionAtomContext and returns:
//   - alias: a unique CorrelationIdentifier for the existential quantifier
//   - flowed: the inner plan's exact whole-row type
//   - err: non-nil when the inner query cannot be planned or typed exactly
//
// BuildScalar receives the inner Query context from a
// SubqueryExpressionAtomContext (scalar subquery) and returns:
//   - alias: a unique CorrelationIdentifier for the scalar subquery
//   - typ: the inner plan's single output column type (UnknownType when
//     the shape is underivable) — flowed into ScalarSubqueryValue so the
//     plan-time gates see the real type
//   - err: non-nil when the inner query cannot be planned
//
// The planner stores the (alias → plan) mapping externally; the
// Resolver creates an ExistentialValuePredicate or ScalarSubqueryValue
// referencing the alias.
type SubqueryPlanner interface {
	BuildExists(query antlrgen.IQueryContext) (alias values.CorrelationIdentifier, flowed values.Type, err error)
	BuildScalar(query antlrgen.IQueryContext) (alias values.CorrelationIdentifier, typ values.Type, err error)
}

// Resolver converts parsed SQL expressions into cascades Values. It
// needs a Scope (to resolve identifiers) and an Analyzer (to run
// column-reference lookup). Stateless beyond those inputs — one
// Resolver per analyzer is fine.
//
// The FunctionCatalog is built lazily on first aggregate-function
// lookup (to keep the construction path cheap when the resolver
// never sees a function call) and reused thereafter. Callers that
// want a custom catalog (scalar extensions, overridden defaults)
// can pass one via NewWithFunctionCatalog.
// Concurrency contract: Resolver is intended for a single statement
// walk and is NOT goroutine-safe — `nextOrdinal` (the positional `?`
// counter) and the lazy `funcCat` initialization both rely on
// single-goroutine access during a walk. Callers that fan parsing
// out across goroutines should construct one Resolver per goroutine.
// `funcCatOnce` makes the lazy build defensive against
// existing concurrent test patterns that share a Resolver across
// `t.Parallel()` subtests; `nextOrdinal` would still be racy in
// that pattern but no test exercises that path.
type Resolver struct {
	analyzer    *semantic.Analyzer
	scope       *semantic.Scope
	funcCat     *semantic.FunctionCatalog
	funcCatOnce sync.Once
	// suppliedFuncCat is the catalog the constructor was given, nil when the
	// defaults are built on demand. It is written only by the constructor, so
	// reading it never races with the lazy build of funcCat.
	suppliedFuncCat *semantic.FunctionCatalog
	// nextOrdinal counts positional `?` placeholders in the order they
	// appear within a single statement walk. Statement-scoped via the
	// Resolver lifetime — one Resolver per statement, so resetting
	// per-walk falls out of construction. Matches Go's database/sql
	// NamedValue.Ordinal (1-based). Named parameters (`?foo` / `$bar`)
	// keep their declared name and consume no ordinal slot.
	nextOrdinal int
	// subqueryPlanner is the callback for building EXISTS subquery
	// plans. Set via SetSubqueryPlanner by the catalog-aware builder
	// before walking WHERE predicates. nil means EXISTS subqueries
	// decline with UnsupportedExpressionShapeError.
	subqueryPlanner SubqueryPlanner
	// astSubqueryPlanner is the AST walker's counterpart, set by
	// SetASTSubqueryPlanner.
	astSubqueryPlanner ASTSubqueryPlanner
	// macroParams binds a macro body's parameter names while it is resolved.
	macroParams []macroParam
	// bindings and tokens are the statement's offset-keyed bindings and token
	// table, which only the AST walker reads (SetBindings, SetTokens). With no
	// table, pins go to the token-keyed globals as they do for the ANTLR walker.
	bindings *Bindings
	tokens   *ast.Tokens
	// tokensFn makes tokens when a walk first reads it (SetTokensFunc).
	tokensFn func() *ast.Tokens
	// trace, when set, sees each AST node the AST walker dispatches.
	trace func(Hit)
}

type macroParam struct {
	name  semantic.Identifier
	value values.Value
}

// MacroLookup is a catalog that knows the schema's SQL macro functions.
type MacroLookup interface {
	LookupMacro(name string) (*values.MacroFunction, error)
}

// SetMacroParameters makes names resolve to values: a macro body's parameters,
// as Java's parameter quantifier (DdlVisitor.visitSqlInvokedFunction).
func (r *Resolver) SetMacroParameters(names []semantic.Identifier, vals []values.Value) {
	r.macroParams = nil
	for i := range names {
		r.macroParams = append(r.macroParams, macroParam{names[i], vals[i]})
	}
}

// SetBindings makes the AST walker read the statement's bound parameters and
// runtime constants from b by byte offset, and pin through b. The ANTLR walker
// ignores it.
func (r *Resolver) SetBindings(b *Bindings) { r.bindings = b }

// SetTokens gives the AST walker the token table of the statement's text, from
// which it reads the spelling of a literal that an error message quotes.
func (r *Resolver) SetTokens(t *ast.Tokens) { r.tokens, r.tokensFn = t, nil }

// SetTokensFunc is SetTokens for a table made only if a walk reads it: the
// planner's statements rarely do, and lexing the text again is not free.
func (r *Resolver) SetTokensFunc(f func() *ast.Tokens) { r.tokens, r.tokensFn = nil, f }

// SetSubqueryPlanner installs a callback that builds logical plans for
// EXISTS subqueries. Must be called before WalkPredicate if EXISTS
// support is desired. Passing nil disables EXISTS handling (the
// walker declines with UnsupportedExpressionShapeError).
func (r *Resolver) SetSubqueryPlanner(p SubqueryPlanner) {
	r.subqueryPlanner = p
}

// New constructs a Resolver bound to a scope. Nil analyzer or nil
// scope panics — the resolver has nothing to do without either.
// Function-call resolution uses the seed defaults
// (COUNT/SUM/MIN/MAX/AVG).
func New(analyzer *semantic.Analyzer, scope *semantic.Scope) *Resolver {
	return NewWithFunctionCatalog(analyzer, scope, nil)
}

// NewWithFunctionCatalog is the New variant that lets callers
// plug in a pre-built FunctionCatalog — used when scalar functions
// or user-registered aggregates need to be resolvable.
// Passing nil uses the seed defaults on first demand.
func NewWithFunctionCatalog(analyzer *semantic.Analyzer, scope *semantic.Scope, fc *semantic.FunctionCatalog) *Resolver {
	if analyzer == nil {
		panic("expr.New: analyzer is nil")
	}
	if scope == nil {
		panic("expr.New: scope is nil")
	}
	return &Resolver{analyzer: analyzer, scope: scope, funcCat: fc, suppliedFuncCat: fc}
}

// functionCatalog returns the resolver's FunctionCatalog, lazily
// building the defaults on first use when none was supplied to New.
// The sync.Once guard makes the lazy build defensive — production
// usage is single-goroutine per Resolver, but several existing test
// patterns share one Resolver across `t.Parallel()` subtests.
func (r *Resolver) functionCatalog() *semantic.FunctionCatalog {
	r.funcCatOnce.Do(func() {
		if r.funcCat == nil {
			r.funcCat = semantic.NewFunctionCatalog()
			r.funcCat.RegisterDefaults()
		}
	})
	return r.funcCat
}

// Scope returns the FROM-side scope this resolver binds against.
//
// It exists for star expansion, which is the one caller that needs the sources'
// OUTPUT rather than an answer about one reference. Java hands the same thing to
// the same caller: expandStar takes the plan fragment's LogicalOperators and
// reads getExpressions().nonEphemeralVisible() off them
// (SemanticAnalyzer.java:323-330). Reaching for the scope instead of
// re-deriving the source list from the FROM parse tree is what keeps the star
// and the resolver naming the same columns.
func (r *Resolver) Scope() *semantic.Scope { return r.scope }
