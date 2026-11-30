// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

// PlanVisitor walks ANTLR parse tree nodes and builds a
// logical.LogicalOperator tree for the Cascades planner path.
//
// Architecture: Java's QueryVisitor.visitSimpleTable builds the plan in
// this order: FROM -> WHERE -> GROUP BY + SELECT + HAVING -> ORDER BY ->
// (final projection) -> DISTINCT. Each step takes the current operator and
// wraps it. SQL LIMIT/OFFSET is a Go-only extension Java's fdb-relational
// lacks; it is wrapped LAST (outermost), after DISTINCT, so it applies after
// dedup per SQL semantics (RFC-128).
//
// PlanVisitor mirrors this incremental wrapping: visitFrom builds the
// scan/join subtree, visitWhere wraps it with a filter, visitSelectGroupBy
// wraps it with aggregate/projection, visitOrderBy wraps it with sort,
// visitFinalProjection wraps it with the non-aggregate projection and
// DISTINCT, and finally visitLimit wraps the whole thing with the limit.
//
// The complex aggregate classification (SELECT element parsing, GROUP BY
// interaction, HAVING harvesting) delegates to classifySelectElements
// which returns a selectClassification — NOT a selectQuery. The operator
// tree is built directly by the visit methods. When metadata is available,
// a selectQuery is constructed from the selectClassification (which it
// embeds) + fromSource so the upgrade functions can run. The catalog-
// aware upgrades (predicate resolution, column validation, Value
// resolution, subquery planning) are inlined into VisitSimpleTable
// rather than delegated to the monolithic _postBuild function.
//
// The selectQuery parse path (extractFromSimpleTable) remains the other
// consumer of classifySelectElements; both builders share the same
// classification so their aggregate layouts agree.

import (
	"maps"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// PlanVisitor builds LogicalOperator trees from ANTLR parse nodes.
// It holds the metadata needed for catalog-aware resolution (predicate
// upgrade, column validation, sort-key resolution) and any CTE column
// schemas accumulated from WITH clause processing.
type PlanVisitor struct {
	// preparedQueryBodies is construction-only memoization for recursive seeds.
	// The seed used to establish the temporary row is reused in the final UNION.
	preparedQueryBodies map[antlrgen.IQueryExpressionBodyContext]logical.LogicalOperator
	bindings            *bindingAllocator
	enclosingScope      *semantic.Scope
	md                  *recordlayer.RecordMetaData
	cteScopes           map[string]semantic.ScopeSource
	cteProducers        logical.CTERegistry
	// cteOnScopes carries the ON-resolution-only sources for declared CTEs
	// whose schema derivation declined the global cteScopes (join/unnest
	// bodies) — consumed ONLY by upgradeJoinOnPredicates so an enclosing
	// explicit join's ON resolves (or fails LOUD via the nil-Table marker)
	// instead of being silently dropped. Prepared bodies publish exact schemas;
	// an unrepresentable row retains a nil-Table marker.
	cteOnScopes map[string]semantic.ScopeSource

	// templateName is the session schema's TEMPLATE name, the only qualifier a
	// table name may carry (functions.ResolveTargetTablePath). It is used to run
	// Java's table-first resolution order in the lateral-unnest classifier: a
	// dotted FROM source `templateName.Table` is a qualified TABLE, not a
	// correlated unnest, even when the qualifier also names a prior FROM-source
	// alias (`FROM PA AS s, s.PB`), and to resolve and name qualified sources.
	// RFC-142 (P2b).
	templateName string

	// inRecursiveCTEBody is set while building the body of a recursive
	// CTE so the union builder permits UNION DISTINCT (bare UNION)
	// which is valid for cycle detection. Outside of recursive CTEs,
	// UNION DISTINCT is rejected (only UNION ALL is supported).
	inRecursiveCTEBody bool
}

// NewPlanVisitor creates a PlanVisitor with the given metadata, defaulting the
// template name to defaultEmbeddedTemplate. md may be nil; all catalog-aware
// upgrades degrade to text fallback.
func NewPlanVisitor(md *recordlayer.RecordMetaData) *PlanVisitor {
	return &PlanVisitor{md: md, templateName: defaultEmbeddedTemplate}
}

// NewPlanVisitorWithTemplate creates a PlanVisitor bound to a specific schema
// template's name (the session schema's template on the session path,
// cascadesGenerator.sessionTemplate). RFC-142.
func NewPlanVisitorWithTemplate(md *recordlayer.RecordMetaData, templateName string) *PlanVisitor {
	if templateName == "" {
		templateName = defaultEmbeddedTemplate
	}
	return &PlanVisitor{md: md, templateName: templateName}
}

// VisitQuery is the top-level entry point. It handles WITH (CTE)
// wrapping and then delegates to VisitQueryBody for the main query.
//
// Mirrors buildLogicalPlanForQueryWithTemplate: pre-scans CTE
// definitions to extract column schemas, then recursively builds the
// main query body with CTE scopes in context.
func (v *PlanVisitor) VisitQuery(q antlrgen.IQueryContext) (logical.LogicalOperator, error) {
	if q == nil {
		return nil, nil
	}
	if v.md == nil {
		plan := buildLogicalPlanForQuery(q)
		logical.BindCTESources(plan, v.cteProducers)
		return plan, nil
	}
	declarations, err := v.declareViews(q)
	if err != nil {
		return nil, err
	}
	if ctesCtx := q.Ctes(); ctesCtx != nil {
		named, err := v.declareCTEs(ctesCtx)
		if err != nil {
			return nil, err
		}
		declarations = append(declarations, named...)
	}
	main, err := v.VisitQueryBody(q.QueryExpressionBody())
	if err != nil || main == nil {
		return main, err
	}
	logical.BindCTESources(main, v.cteProducers)
	for i := len(declarations) - 1; i >= 0; i-- {
		main = logical.NewCTEReference(declarations[i], main)
	}
	if err := bindExactCTEOutputMetadata(main, v.md); err != nil {
		return nil, err
	}
	return main, nil
}

// declareCTEs declares a WITH clause's named queries in order, each visible to
// the ones after it and to the query body, and returns their producers.
func (v *PlanVisitor) declareCTEs(ctesCtx antlrgen.ICtesContext) ([]*logical.CTEProducer, error) {
	var declarations []*logical.CTEProducer
	if v.cteScopes == nil {
		v.cteScopes = make(map[string]semantic.ScopeSource)
	}
	if v.cteOnScopes == nil {
		v.cteOnScopes = make(map[string]semantic.ScopeSource)
	}
	predeclared := make(map[string]struct{})
	for _, nq := range ctesCtx.AllNamedQuery() {
		name := functions.FullIdToName(nq.GetName())
		upper := unicode15.ToUpperString(name)
		if _, exists := predeclared[upper]; exists {
			return nil, api.NewErrorf(api.ErrCodeDuplicateAlias, "found '%s' more than once", name)
		}
		predeclared[upper] = struct{}{}
	}
	recursive := ctesCtx.RECURSIVE() != nil
	traversal := cteTraversalOrder(ctesCtx)
	for _, nq := range ctesCtx.AllNamedQuery() {
		producer, err := v.declareCTE(nq, recursive, traversal)
		if err != nil {
			return nil, err
		}
		declarations = append(declarations, producer)
	}
	return declarations, nil
}

// cteTraversalOrder reads the optional TRAVERSAL ORDER clause of a WITH.
func cteTraversalOrder(ctesCtx antlrgen.ICtesContext) logical.TraversalOrder {
	traversal := logical.TraversalAnyOrder
	if toc := ctesCtx.TraversalOrderClause(); toc != nil {
		traversal = logical.TraversalLevelOrder
		if toc.PRE_ORDER() != nil {
			traversal = logical.TraversalPreOrder
		} else if toc.POST_ORDER() != nil {
			traversal = logical.TraversalPostOrder
		}
	}
	return traversal
}

// recursiveCTESeed is the state a recursive named query's seed leaves behind
// for the producer's body build.
type recursiveCTESeed struct {
	seedContext  antlrgen.IQueryExpressionBodyContext
	seed         logical.LogicalOperator
	innerDecls   []*logical.CTEProducer
	restoreInner func()
}

// declareCTE declares one named query and publishes its scope sources.
func (v *PlanVisitor) declareCTE(nq antlrgen.INamedQueryContext, recursive bool, traversal logical.TraversalOrder) (*logical.CTEProducer, error) {
	name := functions.FullIdToName(nq.GetName())
	upper := unicode15.ToUpperString(name)
	var aliases []string
	if list, ok := nq.GetColumnAliases().(*antlrgen.FullIdListContext); ok && list != nil {
		for _, id := range list.AllFullId() {
			aliases = append(aliases, functions.FullIdToName(id))
		}
	}
	rs := recursiveCTESeed{restoreInner: func() {}}
	if recursive {
		var seedErr error
		rs, seedErr = v.declareRecursiveCTESeed(nq, name, upper, aliases)
		if seedErr != nil {
			return nil, seedErr
		}
	}

	producer, err := v.prepareCTEProducer(nq, name, upper, recursive, traversal, aliases, rs)
	rs.restoreInner()
	if err != nil {
		return nil, err
	}
	if producer.Body() == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "CTE body has no logical plan")
	}
	if err := v.publishCTEScopeSource(nq, producer, name, upper, aliases, recursive); err != nil {
		return nil, err
	}
	source, ok := v.cteScopes[upper]
	if ok {
		source.CTE = producer
		v.cteScopes[upper] = source
	}
	onSource, ok := v.cteOnScopes[upper]
	if ok {
		onSource.CTE = producer
		v.cteOnScopes[upper] = onSource
	}
	v.cteProducers = v.cteProducers.With(producer)
	return producer, nil
}

// declareRecursiveCTESeed declares a recursive named query's inner WITH, builds
// its seed leg and publishes the temporary self-reference scope source.
func (v *PlanVisitor) declareRecursiveCTESeed(nq antlrgen.INamedQueryContext, name, upper string, aliases []string) (recursiveCTESeed, error) {
	rs := recursiveCTESeed{restoreInner: func() {}}
	if !containsTableRef(nq.Query().QueryExpressionBody(), upper) {
		return rs, api.NewError(api.ErrCodeUnsupportedOperation, "condition is not met!")
	}
	if _, isSet := nq.Query().QueryExpressionBody().(*antlrgen.SetQueryContext); !isSet {
		return rs, api.NewError(api.ErrCodeUnsupportedOperation, "recursive CTE requires UNION ALL body")
	}
	// A WITH inside the recursive body (`WITH RECURSIVE x AS (WITH
	// RECURSIVE y AS (…) SELECT … FROM y UNION ALL …)`) is declared
	// first, so the seed and the recursive leg both see it; its
	// names leave scope with this named query.
	if inner := nq.Query().Ctes(); inner != nil {
		outerScopes, outerOn, outerProducers := maps.Clone(v.cteScopes), maps.Clone(v.cteOnScopes), v.cteProducers
		rs.restoreInner = func() {
			v.cteScopes, v.cteOnScopes, v.cteProducers = outerScopes, outerOn, outerProducers
		}
		var innerErr error
		rs.innerDecls, innerErr = v.declareCTEs(inner)
		if innerErr != nil {
			rs.restoreInner()
			return rs, innerErr
		}
	}
	setQuery := nq.Query().QueryExpressionBody().(*antlrgen.SetQueryContext)
	rs.seedContext = setQuery.GetLeft()
	previousRecursive := v.inRecursiveCTEBody
	v.inRecursiveCTEBody = true
	var seedErr error
	rs.seed, seedErr = v.visitUnionBranch(rs.seedContext)
	v.inRecursiveCTEBody = previousRecursive
	if seedErr != nil {
		return rs, seedErr
	}
	logical.BindCTESources(rs.seed, v.cteProducers)
	source, exact := exactVirtualScopeSource(name, rs.seed, v.md, nil, v.cteScopes)
	if exact {
		if len(aliases) > 0 && len(aliases) != len(source.Table.Columns()) {
			return rs, api.NewErrorf(api.ErrCodeInvalidColumnReference, "cte query has %d column(s), however %d aliases defined", len(source.Table.Columns()), len(aliases))
		}
		// The body's self-reference reads the seed's row through a
		// quantifier; the column list applies once the producer is
		// complete, below.
		v.cteScopes[upper] = quantifierNamedSource(source)
		delete(v.cteOnScopes, upper)
	} else {
		v.cteScopes[upper] = semantic.ScopeSource{}
		v.cteOnScopes[upper] = semantic.ScopeSource{}
	}
	return rs, nil
}

// prepareCTEProducer builds the CTE producer; the body is built lazily by the
// callback, which sees the recursive seed through rs.
func (v *PlanVisitor) prepareCTEProducer(nq antlrgen.INamedQueryContext, name, upper string, recursive bool, traversal logical.TraversalOrder, aliases []string, rs recursiveCTESeed) (*logical.CTEProducer, error) {
	return logical.PrepareCTE(name, recursive, v.cteProducers, func(registry logical.CTERegistry) (logical.LogicalOperator, error) {
		previous, wasRecursive, previousBodies := v.cteProducers, v.inRecursiveCTEBody, v.preparedQueryBodies
		v.cteProducers, v.inRecursiveCTEBody = registry, recursive
		if recursive {
			v.preparedQueryBodies = map[antlrgen.IQueryExpressionBodyContext]logical.LogicalOperator{rs.seedContext: rs.seed}
			source := v.cteScopes[upper]
			source.CTE = registry.Lookup(name, fullIDSegments(nq.GetName())...)
			if source.CTE != nil {
				source.CTE.SetBuildingSeed(rs.seed)
			}
			v.cteScopes[upper] = source
		}
		defer func() {
			v.cteProducers, v.inRecursiveCTEBody, v.preparedQueryBodies = previous, wasRecursive, previousBodies
		}()
		if len(rs.innerDecls) == 0 {
			return v.buildCTEBodyQuery(nq.Query())
		}
		body, err := v.VisitQueryBody(nq.Query().QueryExpressionBody())
		if err != nil || body == nil {
			return body, err
		}
		logical.BindCTESources(body, v.cteProducers)
		// The recursive union stays the body (seed and recursive leg are
		// its inputs); each leg carries the inner declarations it reads.
		wrap := func(op logical.LogicalOperator) logical.LogicalOperator {
			for i := len(rs.innerDecls) - 1; i >= 0; i-- {
				op = logical.NewCTEReference(rs.innerDecls[i], op)
			}
			return op
		}
		if union, ok := body.(*logical.LogicalUnion); ok {
			legs := make([]logical.LogicalOperator, len(union.Inputs))
			for i, leg := range union.Inputs {
				legs[i] = wrap(leg)
			}
			return logical.NewUnion(legs, union.Distinct), nil
		}
		return wrap(body), nil
	}, logical.CTEColumns(aliases...), logical.CTETraversal(traversal), logical.CTENamePath(fullIDSegments(nq.GetName())...))
}

// publishCTEScopeSource publishes the producer's exact scope source for the
// main query, or marks the name as ON-only when the schema is underivable.
func (v *PlanVisitor) publishCTEScopeSource(nq antlrgen.INamedQueryContext, producer *logical.CTEProducer, name, upper string, aliases []string, recursive bool) error {
	var source semantic.ScopeSource
	var exact bool
	if recursive {
		// The seed schema was only the temporary declaration used to
		// bind self-references. Main-query consumers must resolve against
		// the completed producer's common row, before their Values are
		// built (QueryVisitor.handleRecursiveNamedQuery publishes the
		// recursive union's quantifier, not the temporary scan).
		scan := logical.NewScan(name, "")
		scan.Source = logical.CTEScanSource(producer)
		row, typeErr := query.LogicalResultTypeAfterUnionPromotionWithCTEs(scan, v.md, nil)
		if typeErr != nil && v.md != nil {
			return api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"recursive CTE %q has no exact common result row: %v", name, typeErr)
		}
		if typeErr == nil {
			source, exact = virtualScopeSourceFromResultType(name, scan, v.md, row, aliases, v.cteScopes)
			if exact && len(aliases) == 0 {
				source = quantifierNamedSource(source)
			}
		}
	} else {
		source, exact = exactVirtualScopeSource(name, producer.Body(), v.md, nil, v.cteScopes)
	}
	if !exact {
		delete(v.cteScopes, upper)
		v.cteOnScopes[upper] = semantic.ScopeSource{}
	} else {
		if len(aliases) > 0 && len(aliases) != len(source.Table.Columns()) {
			return api.NewErrorf(api.ErrCodeInvalidColumnReference, "cte query has %d column(s), however %d aliases defined", len(source.Table.Columns()), len(aliases))
		}
		v.cteScopes[upper] = applyCTEColumnAliases(source, nq.GetColumnAliases())
		delete(v.cteOnScopes, upper)
	}
	return nil
}

// declareViews declares, as named queries, every schema view the query reaches
// (directly or through another view), in declaration order: Java compiles a
// view into a named logical operator its FROM clauses resolve.
func (v *PlanVisitor) declareViews(q antlr.Tree) ([]*logical.CTEProducer, error) {
	if v.md == nil {
		return nil, nil
	}
	views := v.md.Views()
	if len(views) == 0 {
		return nil, nil
	}
	parsed := make([]antlrgen.IQueryContext, len(views))
	needed := make([]bool, len(views))
	for changed := true; changed; {
		changed = false
		for i, vw := range views {
			if needed[i] {
				continue
			}
			upper := unicode15.ToUpperString(vw.GetName())
			if _, declared := v.cteScopes[upper]; declared {
				continue
			}
			if _, declared := v.cteOnScopes[upper]; declared {
				continue
			}
			reached := containsTableRef(q, upper)
			for j := range views {
				if !reached && needed[j] && parsed[j] != nil {
					reached = containsTableRef(parsed[j], upper)
				}
			}
			if !reached {
				continue
			}
			body, err := parseQueryWithFunctions(vw.GetDefinition(), metaDataFunctions(v.md))
			if err != nil {
				return nil, err
			}
			parsed[i], needed[i], changed = body, true, true
		}
	}
	if v.cteScopes == nil {
		v.cteScopes = make(map[string]semantic.ScopeSource)
	}
	if v.cteOnScopes == nil {
		v.cteOnScopes = make(map[string]semantic.ScopeSource)
	}
	var declarations []*logical.CTEProducer
	for i, vw := range views {
		if !needed[i] {
			continue
		}
		name := vw.GetName()
		upper := unicode15.ToUpperString(name)
		body := parsed[i]
		producer, err := logical.PrepareCTE(name, false, v.cteProducers, func(registry logical.CTERegistry) (logical.LogicalOperator, error) {
			previous := v.cteProducers
			v.cteProducers = registry
			defer func() { v.cteProducers = previous }()
			return v.buildCTEBodyQuery(body)
		}, logical.CTENamePath(name))
		if err != nil {
			return nil, err
		}
		if producer.Body() == nil {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "view %q has no logical plan", name)
		}
		if source, exact := exactVirtualScopeSource(name, producer.Body(), v.md, nil, v.cteScopes); exact {
			source.CTE = producer
			v.cteScopes[upper] = source
			delete(v.cteOnScopes, upper)
		} else {
			delete(v.cteScopes, upper)
			v.cteOnScopes[upper] = semantic.ScopeSource{CTE: producer}
		}
		v.cteProducers = v.cteProducers.With(producer)
		declarations = append(declarations, producer)
	}
	return declarations, nil
}

// VisitQueryBody dispatches simple SELECT vs UNION, threading
// metadata and CTE scopes through both arms.
func (v *PlanVisitor) VisitQueryBody(body antlrgen.IQueryExpressionBodyContext) (logical.LogicalOperator, error) {
	if prepared := v.preparedQueryBodies[body]; prepared != nil {
		return prepared, nil
	}
	if body == nil {
		return nil, nil
	}
	switch b := body.(type) {
	case *antlrgen.QueryTermDefaultContext:
		// A parenthesised query, `(SELECT …)` or `((…) UNION ALL …)`, is
		// the query it encloses, as in Java's visitParenthesisQuery.
		if paren, ok := b.QueryTerm().(*antlrgen.ParenthesisQueryContext); ok {
			if inner := paren.Query(); inner != nil {
				return v.buildCTEBodyQuery(inner)
			}
			return nil, nil
		}
		return v.VisitSimpleTable(b)
	case *antlrgen.SetQueryContext:
		return v.visitUnion(b)
	}
	return nil, nil
}

// VisitSimpleTable is the main SELECT visitor. It walks the ANTLR tree
// incrementally, building the LogicalOperator tree step by step in the
// same order as Java's QueryVisitor.visitSimpleTable:
//
//  1. FROM clause  → visitFrom     → scan/derived/join operator
//  2. WHERE clause → visitWhere    → wrap with filter
//  3. SELECT+GROUP BY+HAVING → visitSelectGroupBy → wrap with aggregate
//  4. ORDER BY     → visitOrderBy  → wrap with sort (ANTLR direct)
//  5. LIMIT/OFFSET → visitLimit    → wrap with limit (ANTLR direct)
//  6. Projection   → visitFinalProjection + DISTINCT (ANTLR direct)
//  7. Catalog-aware upgrades (inline) → predicate resolution, column
//     validation, Value resolution for projections/aggregates/sort keys,
//     qualified star expansion, EXISTS/scalar subquery planning.
//
// Aggregate classification delegates to classifySelectElements which
// returns a selectClassification. When metadata is available, the
// classification is bridged to a selectQuery for the upgrade functions
// that consume it — the operator tree itself is built directly by the
// visit methods.
func (v *PlanVisitor) VisitSimpleTable(termCtx *antlrgen.QueryTermDefaultContext) (logical.LogicalOperator, error) {
	if termCtx == nil {
		return nil, nil
	}
	simpleTable, ok := termCtx.QueryTerm().(*antlrgen.SimpleTableContext)
	if !ok {
		return nil, nil
	}
	return v.visitSimpleTableBody(simpleTable)
}

// VisitQueryTerm plans a bare queryTerm parse node — the shape a
// `CREATE INDEX … AS <queryTerm>` definition carries (RFC-202). It is the
// same planning path as VisitSimpleTable, entered without the enclosing
// queryExpressionBody wrapper a full query has. Mirrors Java's
// DdlVisitor.visitIndexAsSelectDefinition, where
// `indexDefinitionContext.queryTerm().accept(this)` reaches the ordinary
// query visitor (DdlVisitor.java:211).
func (v *PlanVisitor) VisitQueryTerm(qt antlrgen.IQueryTermContext) (logical.LogicalOperator, error) {
	simpleTable, ok := qt.(*antlrgen.SimpleTableContext)
	if !ok {
		return nil, nil
	}
	declarations, err := v.declareViews(qt)
	if err != nil {
		return nil, err
	}
	op, err := v.visitSimpleTableBody(simpleTable)
	if err != nil || op == nil {
		return op, err
	}
	logical.BindCTESources(op, v.cteProducers)
	for i := len(declarations) - 1; i >= 0; i-- {
		op = logical.NewCTEReference(declarations[i], op)
	}
	return op, nil
}

func (v *PlanVisitor) visitSimpleTableBody(simpleTable *antlrgen.SimpleTableContext) (logical.LogicalOperator, error) {
	op, err := v.visitSimpleTableBodyUnfolded(simpleTable)
	if err != nil {
		return nil, err
	}
	if simpleTable.QualifyClause() != nil {
		if err := retainQualifyProvenance(op); err != nil {
			return nil, err
		}
	}
	// The block's last step: an inner join's ON-clause EXISTS becomes a
	// WHERE-EXISTS (on_exists_fold.go), so no plan leaves the builder with a
	// join carrying its own existential.
	return foldInnerOnExistsIntoWhere(op)
}

// moveCorrelatedGroupColumns applies correlatedGroupColumnsToComputed to a
// grouped block with an enclosing one, the only block whose select list can
// read another block's source, resolving each reference in the block's own
// scope.
func (v *PlanVisitor) moveCorrelatedGroupColumns(cls *selectClassification, fs *fromSource, simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) {
	if simpleTable.GroupByClause() == nil || fs.enclosingScope == nil || len(cls.aggCols) == 0 {
		return
	}
	sq := selectQueryFromClassification(cls, fs)
	isOuter := outerColumnSegsFilter(sq, buildSelectScope(sq, v.md, v.templateName, v.cteScopes))
	if isOuter == nil {
		return
	}
	correlatedGroupColumnsToComputed(cls, selectOutputSlots(simpleTable, expandStar), isOuter)
}

// buildCTEBodyQuery builds a CTE body plan, PRESERVING the body's own WITH
// clause. A body that is itself `WITH inner AS (…) SELECT … FROM inner` must
// build as a FULL query: its nested CTEs register and wrap (LogicalCTE) with
// lexical shadowing — the inner name wins INSIDE the body, the enclosing
// query's same-named CTE stays bound outside it. Before this helper both
// body-build sites called VisitQueryBody(inner.QueryExpressionBody()),
// silently DROPPING the body's ctes: the nested WITH vanished, its filter
// with it, and `FROM c1` inside c2's body resolved to the ENCLOSING c1 —
// wrong rows (yamsql cte_error_codes: 9 rows for 6; Java's cte.yamsql pins
// the shadowing). The visitor's CTE maps are snapshotted and restored so the
// nested registrations stay scoped to the body build.
func (v *PlanVisitor) buildCTEBodyQuery(inner antlrgen.IQueryContext) (logical.LogicalOperator, error) {
	previousScopes, previousOn, previousRegistry := v.cteScopes, v.cteOnScopes, v.cteProducers
	v.cteScopes, v.cteOnScopes = maps.Clone(previousScopes), maps.Clone(previousOn)
	defer func() { v.cteScopes, v.cteOnScopes, v.cteProducers = previousScopes, previousOn, previousRegistry }()
	if inner.Ctes() == nil {
		body, err := v.VisitQueryBody(inner.QueryExpressionBody())
		if err == nil {
			logical.BindCTESources(body, v.cteProducers)
		}
		return body, err
	}
	return v.VisitQuery(inner)
}

// visitUnion handles UNION ALL queries, threading CTE scopes through
// both branches with the same retained producer registry.
// Inside a recursive CTE body, UNION DISTINCT (bare UNION) is also
// permitted for cycle detection.
func (v *PlanVisitor) visitUnion(setQ *antlrgen.SetQueryContext) (logical.LogicalOperator, error) {
	if setQ == nil {
		return nil, nil
	}
	// Branches are built by this same owner: schemas alone cannot preserve an
	// enclosing CTE definition or the lexical parent of a scalar in a branch.
	return v.buildLogicalPlanForUnion(setQ, v.inRecursiveCTEBody)
}
