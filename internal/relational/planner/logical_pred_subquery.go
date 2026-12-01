// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"maps"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// CorrelatedExistsError is returned when buildCorrelatedExists fails.
// Detected via errors.As at the caller to propagate as
// ErrCodeUndefinedColumn for fallback to a richer outer scope.
//
// Unsupported distinguishes a DELIBERATE decline of an unsupported correlated-
// EXISTS shape (an intentional CORRECT-or-CONSERVATIVE rejection — surfaced as
// 0A000 unsupported-operation) from a resolution failure that should read as an
// undefined column (42703). The WHERE-EXISTS and projected paths both key on
// this so a decline reports the same 0A000 in either position.
type CorrelatedExistsError struct {
	Message     string
	Cause       error
	Unsupported bool
	// NotCorrelated marks the arms that establish the subquery is not a
	// correlated one at all, as opposed to being a correlated one this engine
	// cannot yet plan. The correlated builder is entered SPECULATIVELY — an
	// undefined column inside a subquery MIGHT be an outer reference — so a
	// failure that disproves the speculation must not replace the diagnosis
	// that prompted it. See BuildScalar.
	NotCorrelated bool
}

func (e *CorrelatedExistsError) Error() string { return e.Message }

func (e *CorrelatedExistsError) Unwrap() error { return e.Cause }

// aggregateOuterCorrelations is Java's plan-fragment outer correlations for an
// aggregate block over input, enclosed by enclosing (enclosingCorrelations).
func aggregateOuterCorrelations(enclosing *semantic.Scope, input logical.LogicalOperator) map[values.CorrelationIdentifier]struct{} {
	return enclosingCorrelations(enclosing, innerSourceAliases(input))
}

// enclosingCorrelations is the runtime correlation of every source an
// enclosing block binds — the identity the resolver stamps on a parent-scope
// reference (expr.Resolver.resolveScopedColumn: CorrelationName, else the
// alias). A correlation in local (UPPER names the block's own FROM binds) is
// left out, so a shadowing local source is never read as an outer one.
func enclosingCorrelations(enclosing *semantic.Scope, local map[string]struct{}) map[values.CorrelationIdentifier]struct{} {
	var out map[values.CorrelationIdentifier]struct{}
	for _, src := range enclosing.AllSourcesRecursive() {
		name := scopeSourceCorrelation(src)
		if name == "" {
			continue
		}
		if _, shadowed := local[unicode15.ToUpperString(name)]; shadowed {
			continue
		}
		if out == nil {
			out = map[values.CorrelationIdentifier]struct{}{}
		}
		out[values.NamedCorrelationIdentifier(name)] = struct{}{}
	}
	return out
}

func scopeSourceCorrelation(src semantic.ScopeSource) string {
	if src.CorrelationName != "" {
		return src.CorrelationName
	}
	return src.Alias.Name()
}

// outerColumnRefFilter answers, per column reference, whether it resolves to
// an ENCLOSING block's source. Such a reference is constant across the
// block's aggregated rows — composable from the aggregate output as it stands,
// the constantCorrelations arm of Java's SemanticAnalyzer.isComposableFrom —
// so the name-based coverage checks must not judge it: compared by bare name
// against the block's own fields, `w.f` read as ungrouped because the local h
// also declares F, and `w.g` as undefined (42703) because it does not. The
// decision is the resolver's: the reference resolves in the block's own scope
// and is classified by its correlations. A reference that does not resolve is
// not claimed, so it keeps the coverage checks' verdict.
func outerColumnRefFilter(sq *selectQuery, resolver *expr.Resolver) func(antlrgen.IFullIdContext) bool {
	isOuter := outerColumnSegsFilter(sq, resolver)
	if isOuter == nil {
		return nil
	}
	return func(id antlrgen.IFullIdContext) bool {
		return id != nil && isOuter(fullIDSegments(id))
	}
}

// outerColumnSegsFilter is outerColumnRefFilter over a reference's parse-tree
// segments, for a select-list column the parser kept as segments rather than
// as its FullId.
func outerColumnSegsFilter(sq *selectQuery, resolver *expr.Resolver) func(segs []string) bool {
	if sq == nil || resolver == nil || sq.enclosingScope == nil {
		return nil
	}
	local := map[string]struct{}{}
	for _, src := range resolver.Scope().Sources() {
		if name := scopeSourceCorrelation(src); name != "" {
			local[unicode15.ToUpperString(name)] = struct{}{}
		}
	}
	outer := enclosingCorrelations(sq.enclosingScope, local)
	if len(outer) == 0 {
		return nil
	}
	return func(segs []string) bool {
		if len(segs) == 0 {
			return false
		}
		v, err := resolver.ResolveIdentifierPath(colRefIdentifiers("", "", false, segs))
		return err == nil && logical.CorrelatedOnlyTo(v, outer)
	}
}

// correlatedStarColumnsToExpressions rewrites each column a star over an
// enclosing source contributed to a grouped select list (`SELECT a.*, outer.*
// … GROUP BY …`) into the column written by name, `"OUTER"."C"`, which the
// grouped list evaluates over the aggregated row like any outer reference:
// the value is fixed per group, and Java answers it.
func correlatedStarColumnsToExpressions(aggCols []aggSelectCol, outerSegs func([]string) bool) error {
	if outerSegs == nil {
		return nil
	}
	for i, ac := range aggCols {
		if ac.aggFunc != "" || !ac.visible || ac.outExpr != nil || ac.groupColValue == nil ||
			len(ac.groupColSegs) < 2 || !outerSegs(ac.groupColSegs) {
			continue
		}
		quoted := make([]string, len(ac.groupColSegs))
		for k, seg := range ac.groupColSegs {
			quoted[k] = `"` + strings.ReplaceAll(seg, `"`, `""`) + `"`
		}
		expr, err := parser.ParseExpression(strings.Join(quoted, "."))
		if err != nil {
			return api.NewErrorf(api.ErrCodeInternalError, "correlated star column %s: %v", strings.Join(ac.groupColSegs, "."), err)
		}
		aggCols[i] = aggSelectCol{
			outName: ac.outName, selectOrdinal: ac.selectOrdinal, outExpr: expr,
			outputAliased: ac.outputAliased, outputInheritedName: ac.outputInheritedName, visible: true,
		}
	}
	return nil
}

// existsSubqueryPlanner plans subqueries for the walker (querySubqueries). It builds
// logical plans for EXISTS and scalar subqueries and collects the
// (alias, plan) pairs that the LogicalFilter/LogicalProject need to
// carry to the Cascades translator.
type existsSubqueryPlanner struct {
	bindings *bindingAllocator
	md       *recordlayer.RecordMetaData
	// templateName is the session schema's template name. EXISTS / scalar
	// subquery plans are built through buildLogicalPlanForQueryWithCTECatalog,
	// which threads this into the qualified-table demotion
	// (demoteQualifiedTableUnnest / normalizeQualifiedSelectSources): a `…
	// EXISTS (SELECT 1 FROM PA AS main, main.PB AS B)` over a template named
	// `main` resolves `main.PB` as the qualified TABLE against that template, not
	// the default. Empty falls back to defaultEmbeddedTemplate. RFC-142 (P2b).
	templateName string
	// outerScopes is a DUPLICATE-PRESERVING slice in FROM order — see
	// buildOuterScopeSources.
	outerScope                 *semantic.Scope
	outerScopes                []semantic.ScopeSource
	cteScopes                  map[string]semantic.ScopeSource
	cteOnScopes                map[string]semantic.ScopeSource // ON-resolution-only CTE schemas or underivable-body markers
	cteProducers               logical.CTERegistry
	subqueries                 []logical.ExistsSubquery
	scalarSubqueries           []logical.ScalarSubquery
	correlatedScalarSubqueries []logical.CorrelatedScalarSubquery
}

// visibleScopeNames is the upper-cased set of every user-visible SQL name a
// subquery-level mint must avoid: each outer scope's Alias AND
// CorrelationName (the latter carries enclosing mints and dup-alias binding
// ids) plus the CTE registry's names. The collision invariant ("no
// generated identity equals a user-visible name") is enforced by TWO
// mechanisms with disjoint jobs: this SET covers names that can co-occur in
// the binding's resolution/registration context — the scope CHAIN (parent
// scopes carry an enclosing mint via nestedOuterScopes' CorrelationName)
// plus the CTE registry — while counter MONOTONICITY covers generated-vs-
// generated (two mints from one strictly-increasing counter can never
// collide, skip loop included, since skipping only advances). A sibling
// subquery at another level is deliberately EXCLUDED from the set: its
// binding registers at its own parent select, which is not in this
// subquery's chain — no co-occurrence, no hazard; do not "fix" the set by
// stuffing sibling names in. An ALIASED outer CTE leg is dropped from
// p.outerScopes by addSrc's silent resolve-failure arm and so escapes this
// set — booked with the outer-CTE-leg scope-registration gap (loud today:
// correlated refs to such legs die 42703).
func (p *existsSubqueryPlanner) visibleScopeNames() map[string]struct{} {
	visible := map[string]struct{}{}
	for _, src := range p.outerScopes {
		if n := src.Alias.Name(); n != "" {
			visible[unicode15.ToUpperString(n)] = struct{}{}
		}
		if src.CorrelationName != "" {
			visible[unicode15.ToUpperString(src.CorrelationName)] = struct{}{}
		}
	}
	for name := range p.cteScopes {
		visible[unicode15.ToUpperString(name)] = struct{}{}
	}
	return visible
}

// mintSubqueryAlias mints the subquery binding identity (the esq / scalar /
// correlated-scalar Alias), skipping candidates a user-visible SQL name
// already spells. Without the skip, a quoted alias like `"Q$3"` regresses a
// VALID query to a loud planner failure whenever the process-global counter
// lands on it — and any counter-consuming change (e.g. the inner-correlation
// mint's own skip) SHIFTS which queries hit the alignment, so the failure
// set depends on planning history.
func (p *existsSubqueryPlanner) mintSubqueryAlias() values.CorrelationIdentifier {
	if p.bindings == nil {
		p.bindings = &bindingAllocator{}
	}
	for name := range p.visibleScopeNames() {
		p.bindings.reserve(name)
	}
	return p.bindings.mint()
}

func (p *subqueryClause) BuildExists(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	bound, err := p.bindQuery(q)
	if err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	lowered, err := lowerBoundExists(bound)
	if err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	if lowered.join != nil {
		lowered.plan = &logical.LogicalFilter{Input: lowered.plan, Predicate: lowered.join}
	}
	// A subquery reading the recursive declaration being built (its
	// self-reference, `NOT EXISTS (SELECT … FROM c …)` in the recursive leg)
	// is lowered by the translator inside the recursive translation, where
	// the self-reference is the temporary table scan; here it is only typed,
	// by the seed.
	if logical.ReadsBuildingCTE(lowered.plan) {
		row, err := query.ExactLogicalResultType(lowered.plan, p.md)
		if err != nil {
			return values.CorrelationIdentifier{}, nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"EXISTS over a recursive reference has no exact row: %v", err)
		}
		input, err := logical.NewDeferredExistsInput(row, nil)
		if err != nil {
			return values.CorrelationIdentifier{}, nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "%v", err)
		}
		alias := p.mintSubqueryAlias()
		p.subqueries = append(p.subqueries, logical.ExistsSubquery{
			Alias: alias, Plan: lowered.plan, Input: input, FlowedType: input.ResultType(),
			KnownTruth: lowered.truth, Constraint: lowered.constraint,
		})
		p.scalarSubqueries = append(p.scalarSubqueries, lowered.scalars...)
		return alias, values.WithNullability(input.ResultType(), true), nil
	}
	input, err := query.LowerExistsInput(lowered.plan, p.md, lowered.retained...)
	if err != nil {
		return values.CorrelationIdentifier{}, nil, err
	}
	alias := p.mintSubqueryAlias()
	p.subqueries = append(p.subqueries, logical.ExistsSubquery{
		Alias: alias, Plan: lowered.plan, Input: input, FlowedType: input.ResultType(),
		KnownTruth: lowered.truth, Constraint: lowered.constraint,
	})
	p.scalarSubqueries = append(p.scalarSubqueries, lowered.scalars...)
	// The existential quantifier's object is NULL when the input is empty (Java
	// Quantifier.Existential.getFlowedObjectType), so EXISTS reads it nullable.
	return alias, values.WithNullability(input.ResultType(), true), nil
}

// effectiveTemplateName is the planner's template name, falling back to
// defaultEmbeddedTemplate when unset — matching how buildLogicalPlanForQueryWithCTECatalog
// resolves p.templateName so the unnest table resolver classifies a
// qualified table source against the same template. RFC-142.
func (p *existsSubqueryPlanner) effectiveTemplateName() string {
	if p.templateName == "" {
		return defaultEmbeddedTemplate
	}
	return p.templateName
}

// splitOuterOnlyConjuncts partitions a subquery WHERE's top-level AND tree into
// (outerOnly, rest): a conjunct is OUTER-ONLY iff it references at least one
// correlation and none of them is an inner FROM source. A scalar-subquery
// alias counts as OUTER here — the pre-evaluated binding lives in the root
// evaluation context and is visible under the ∃, and the placement invariant
// (subquery conjuncts evaluate under the ∃, both polarities) applies to it
// like any other outer-only conjunct. Inner-only conjuncts, genuine
// correlation conjuncts, and reference-free constants stay in rest (the join
// predicate), preserving the existing routing. An OR tree is one conjunct,
// classified atomically by its whole correlation set.
func splitOuterOnlyConjuncts(pred predicates.QueryPredicate, innerAliases map[string]struct{}) (outerOnly, rest predicates.QueryPredicate) {
	if pred == nil {
		return nil, nil
	}
	var outer, keep []predicates.QueryPredicate
	var walk func(p predicates.QueryPredicate)
	walk = func(p predicates.QueryPredicate) {
		if and, ok := p.(*predicates.AndPredicate); ok {
			for _, sub := range and.SubPredicates {
				walk(sub)
			}
			return
		}
		corrs := predicates.GetCorrelatedToOfPredicate(p)
		if len(corrs) == 0 {
			keep = append(keep, p)
			return
		}
		for c := range corrs {
			name := unicode15.ToUpperString(c.Name())
			if _, isInner := innerAliases[name]; isInner {
				keep = append(keep, p)
				return
			}
		}
		outer = append(outer, p)
	}
	walk(pred)
	andOf := func(ps []predicates.QueryPredicate) predicates.QueryPredicate {
		switch len(ps) {
		case 0:
			return nil
		case 1:
			return ps[0]
		default:
			return predicates.NewAnd(ps...)
		}
	}
	return andOf(outer), andOf(keep)
}

// splitConjunctsByOuterRef partitions a walked ON's top-level AND tree into
// (refsOuter, innerOnly): a conjunct is refsOuter iff it references at least one
// correlation that is a REAL OUTER-SCOPE source (name in outerAliases) AND is NOT
// ALSO an inner source (name absent from innerAliases). Every other conjunct —
// referencing only inner sources, a generated (non-outer-scope) alias, an
// outer-scope name SHADOWED by a same-named inner source, or no correlation at
// all — is innerOnly. Two robustness boundaries live in this test:
//   - Membership in the outer-scope set (not mere ABSENCE from inner sources)
//     keeps a generated nested-subquery alias — which is neither outer-scope nor
//     inner — off the lift path.
//   - The `!isInner` guard handles ALIAS SHADOWING: when the outer query and the
//     inner FROM reuse the same alias (`c`), an inner reference `c.col` binds to
//     the inner source (inner shadows outer in the inner scope), so it must not be
//     misclassified as an outer correlation and over-decline a valid inner-only ON.
//
// This isolates a genuine correlation conjunct like `e.eid = p.id` (inner e +
// unshadowed outer p) into refsOuter so an INNER join's ON correlation can be
// lifted to the outer level while its inner-inner conjuncts stay on the join node.
// Either return may be nil.
func splitConjunctsByOuterRef(pred predicates.QueryPredicate, outerAliases, innerAliases map[string]struct{}) (refsOuter, innerOnly predicates.QueryPredicate) {
	if pred == nil {
		return nil, nil
	}
	var outer, inner []predicates.QueryPredicate
	var walk func(p predicates.QueryPredicate)
	walk = func(p predicates.QueryPredicate) {
		if and, ok := p.(*predicates.AndPredicate); ok {
			for _, sub := range and.SubPredicates {
				walk(sub)
			}
			return
		}
		hasOuter := false
		for c := range predicates.GetCorrelatedToOfPredicate(p) {
			name := unicode15.ToUpperString(c.Name())
			_, isOuter := outerAliases[name]
			_, isInner := innerAliases[name]
			if isOuter && !isInner {
				hasOuter = true
				break
			}
		}
		if hasOuter {
			outer = append(outer, p)
		} else {
			inner = append(inner, p)
		}
	}
	walk(pred)
	andOf := func(ps []predicates.QueryPredicate) predicates.QueryPredicate {
		switch len(ps) {
		case 0:
			return nil
		case 1:
			return ps[0]
		default:
			return predicates.NewAnd(ps...)
		}
	}
	return andOf(outer), andOf(inner)
}

// newSubqueryVisitor carries the complete lexical environment across a query
// boundary. Scalar and EXISTS builders share this owner, not schema-only rebuilds.
func (p *existsSubqueryPlanner) newSubqueryVisitor() (*PlanVisitor, error) {
	parent := p.outerScope
	if parent == nil && len(p.outerScopes) != 0 {
		// Programmatic planners can supply one explicit outer frame. SQL
		// producers retain their actual Scope, including all ancestor frames.
		parent = semantic.NewScope(nil)
		for _, source := range p.outerScopes {
			if err := parent.AddSource(source); err != nil {
				return nil, err
			}
		}
	}
	if p.bindings == nil {
		p.bindings = &bindingAllocator{}
	}
	visitor := NewPlanVisitorWithTemplate(p.md, p.templateName)
	visitor.bindings = p.bindings
	visitor.enclosingScope = parent
	visitor.cteScopes = maps.Clone(p.cteScopes)
	visitor.cteOnScopes = maps.Clone(p.cteOnScopes)
	visitor.cteProducers = p.cteProducers
	return visitor, nil
}
