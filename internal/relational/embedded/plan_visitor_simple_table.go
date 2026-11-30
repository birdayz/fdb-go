// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// visitSimpleTableBodyUnfolded builds the block; visitSimpleTableBody folds
// its ON-clause EXISTS afterwards.
func (v *PlanVisitor) visitSimpleTableBodyUnfolded(simpleTable *antlrgen.SimpleTableContext) (_ logical.LogicalOperator, err error) {
	fs, cls, unknownFn, err := v.classifySimpleTable(simpleTable)
	if err != nil {
		return nil, err
	}

	resolvesToTable := newUnnestTableResolver(v.md, v.templateName)
	op, err := v.visitSimpleTableSource(simpleTable, fs)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, nil
	}

	op, err = v.visitSimpleTableClauses(op, simpleTable, cls, fs)
	if err != nil {
		return nil, err
	}

	if v.md == nil {
		return op, nil
	}

	// --- Catalog-aware upgrades (inlined from _postBuild) ---
	//
	// Build a selectQuery from the classification + FROM source for the
	// upgrade functions. The operator tree was already built by the
	// visit methods above; the selectQuery carries parse-tree metadata
	// that the upgrade functions need for semantic resolution.
	sq := selectQueryFromClassification(cls, fs)
	sq.enclosingScope = v.enclosingScope
	rememberTemplateAliasTableQualifiers(sq, resolvesToTable)
	queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, v.cteScopes, v.cteOnScopes)

	// Build the semantic scope once. All identifier resolution goes
	// through this scope — same architecture as Java's QueryVisitor
	// holding a SemanticAnalyzer.
	resolver := buildSelectScope(sq, v.md, v.templateName, queryCTEScopes)
	// Java resolves the WHERE before the select list (QueryVisitor.java:
	// 272-274 before :283-322): a fault in both reports the WHERE's.
	defer func() { err = whereFaultFirst(resolver, sq, err) }()
	if unknownFn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+unknownFn)
	}

	op, done, err := v.expandStarsAndRebuild(op, sq, simpleTable, queryCTEScopes)
	if err != nil {
		return nil, err
	}
	if done {
		return op, nil
	}

	if err := v.resolveProjectionColumns(op, sq, resolver); err != nil {
		return nil, err
	}
	if err := v.validateSimpleTableColumns(sq, resolver); err != nil {
		return nil, err
	}

	// (8) Derived-table references resolve to the OUTPUT column name verbatim;
	// the projection already emits under that name — nothing to rewrite.

	// (9) Upgrade JOIN ON predicates.
	if len(sq.joins) > 0 {
		if err := upgradeJoinOnPredicates(op, sq, v.md, v.templateName, queryCTEScopes, v.cteOnScopes, v.cteProducers); err != nil {
			return nil, err
		}
	}

	// (10) Upgrade aggregate operands + GROUP BY key values.
	if len(sq.aggCols) > 0 {
		if uerr := upgradeAggregateOperands(op, sq, v.md, v.templateName, queryCTEScopes); uerr != nil {
			return nil, uerr
		}
	}

	// (11) Create a unified SubqueryPlanner for EXISTS/scalar subqueries.
	existsPlanner := &existsSubqueryPlanner{
		bindings:     v.bindings,
		md:           v.md,
		templateName: v.templateName,
		outerScope:   resolverScope(resolver),
		outerScopes:  buildOuterScopeSources(sq, v.md, v.templateName, queryCTEScopes),
		cteScopes:    v.cteScopes,
		cteOnScopes:  v.cteOnScopes,
		cteProducers: v.cteProducers,
	}

	op, err = v.upgradeProjectionAndSortValues(op, sq, resolver, existsPlanner, queryCTEScopes)
	if err != nil {
		return nil, err
	}
	return v.upgradeWherePredicate(op, sq, resolver, existsPlanner, queryCTEScopes)
}

// classifySimpleTable parses the FROM source and classifies the SELECT list,
// GROUP BY, HAVING and ORDER BY clauses.
func (v *PlanVisitor) classifySimpleTable(simpleTable *antlrgen.SimpleTableContext) (*fromSource, *selectClassification, string, error) {
	// Step 1: parse the source before classifying the SELECT list. An absent
	// FROM yields a singleton with no visible attributes, as in QueryVisitor.
	fs, err := parseFromSource(simpleTable)
	if err != nil {
		return nil, nil, "", err
	}
	fs.enclosingScope = v.enclosingScope
	v.resolveEnclosingAliasSources(fs)
	v.assignDerivedSourceBindings(fs)
	if err := v.prepareDerivedSourceBodies(fs); err != nil {
		return nil, nil, "", err
	}

	// Classify SELECT elements, GROUP BY, HAVING, ORDER BY.
	//
	// The classifier is handed a star expander built from the FROM clause
	// alone. A `SELECT *` under GROUP BY has to be expanded BEFORE the
	// grouping rules are applied to it — Java generates the select-where
	// operator first (QueryVisitor.java:275) and expands the star against it
	// (QueryVisitor.java:286) before generateGroupBy validates the expansion
	// (LogicalOperator.java:436-439). Everything else in the classifier is
	// still pure parse-tree work.
	// The expander is built only when the branch that consumes it can be
	// reached at all, and even then it builds its scope LAZILY.
	//
	// GROUP BY, positional ORDER BY, and mixed star/ordinary SELECT slots
	// consume the expander. Gate its construction on those typed parse-tree
	// shapes: laziness alone still allocates a closure on every SELECT,
	// including star-free joins. A nil expander is the classifier's "cannot
	// expand" signal; branches outside these shapes do not consult it.
	var expandStar starExpander
	if simpleTable.GroupByClause() != nil || hasPositionalOrderBy(simpleTable) || hasMixedSelectStar(simpleTable) {
		expandStar = starExpanderFor(fs, v.md, v.templateName, v.cteScopes, v.enclosingScope)
	}
	unknownFn := unknownScalarFunction(simpleTable.SelectElements(), v.md)
	cls, err := classifySelectElements(simpleTable, expandStar)
	if err != nil {
		return nil, nil, "", err
	}
	v.moveCorrelatedGroupColumns(cls, fs, simpleTable, expandStar)

	// Validate unsupported functions before building the plan.
	for _, expr := range cls.projExprs {
		if fn := findUnsupportedFunctionInParseTree(expr); fn != "" {
			return nil, nil, "", api.NewError(api.ErrCodeUnsupportedQuery,
				"Unsupported operator "+fn)
		}
	}
	return fs, cls, unknownFn, nil
}

// visitSimpleTableSource rewrites USING joins and builds the FROM operator.
// It returns a nil operator when the FROM visit produced none.
func (v *PlanVisitor) visitSimpleTableSource(simpleTable *antlrgen.SimpleTableContext, fs *fromSource) (logical.LogicalOperator, error) {
	if err := retargetUsingJoins(fs.tableName, fs.tableAlias,
		fs.derivedQuery == nil && fs.inlineValues == nil && fs.tableName != "",
		fs.derivedQuery, fs.catalogAwareInnerPlan, fs.joins, v.md, v.templateName,
		cteNamePredicate(v.cteScopes), v.cteScopes, v.unnestLegDescriber(fs)); err != nil {
		return nil, err
	}

	op, err := v.visitFrom(simpleTable, fs)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, nil
	}

	// AT-on-a-table rejection (Java's generateAccess, at FROM-source analysis
	// time): a comma source carrying an AT ordinal alias that is in truth a TABLE /
	// non-array source (`FROM T1, U AT O`, `FROM T1, T1.ID AS X AT O`, …) is
	// WRONG_OBJECT_TYPE. Surfacing it HERE — before the SELECT/WHERE column
	// resolution below — prevents a scope-level undefined-column (the AT source's
	// virtual unnest binding shadows the real table, so a `U.ID` reference fails to
	// resolve) from MASKING the intended 42809. Mirrors the translator's
	// translateUnnestJoin AT-rejection exactly. RFC-142.
	if v.md != nil {
		if err := rejectAtOrdinalityOnTableWithCTEs(op, v.md, v.cteProducers, v.enclosingScope); err != nil {
			return nil, err
		}
	}
	// Repeated SQL labels (including AS X AT X) are legal here. Resolution
	// reports ambiguity only when a reference selects competing attributes;
	// the element and ordinal retain separate physical slots. RFC-256.
	return op, nil
}

// visitSimpleTableClauses wraps the FROM operator with WHERE, SELECT/GROUP BY,
// ORDER BY, projection, DISTINCT and LIMIT.
func (v *PlanVisitor) visitSimpleTableClauses(op logical.LogicalOperator, simpleTable *antlrgen.SimpleTableContext, cls *selectClassification, fs *fromSource) (logical.LogicalOperator, error) {
	// Step 2: WHERE → wrap with filter directly from ANTLR.
	op = v.visitWhere(op, simpleTable)

	// Step 3: SELECT + GROUP BY + HAVING → aggregate classification
	// and operator building.
	op, stripPrefix, err := v.visitSelectGroupBy(op, cls, fs)
	if err != nil {
		return nil, err
	}

	// Positional consumers share the classifier's expanded visible slots.
	selectCols, selectAliases := cls.selectCols, cls.selectAliases

	// Step 4: ORDER BY → wrap with sort directly from ANTLR. Reads
	// simpleTable.OrderByClause() and resolves positional references
	// against the SELECT column list.
	hasAggregate := cls.countStar || len(cls.aggCols) > 0
	op = v.visitOrderBy(op, simpleTable, selectCols, selectAliases, cls.aggCols, stripPrefix, groupKeyRefDisplays(cls.groupBy), cls.groupByAliases, cls.postSortStripProj, cls.postSortSQLNames, cls.postSortAggregateOutputOrdinals)

	// Post-sort strip projection: when hasSortOnly is true in the
	// aggregate path, the visible-only projection is deferred past
	// Sort so sort-key columns remain accessible.
	if len(cls.postSortStripProj) > 0 {
		proj := logical.NewProject(op, cls.postSortStripProj, cls.postSortStripAliases)
		proj.AggregateOutputOrdinals = append([]int(nil), cls.postSortAggregateOutputOrdinals...)
		proj.IsComputed = append([]bool(nil), cls.postSortIsComputed...)
		proj.SQLNames = append([]string(nil), cls.postSortSQLNames...)
		op = proj
	}

	// Step 5: Projection (non-aggregate) + DISTINCT → directly from
	// ANTLR. Only builds a projection for non-aggregate queries;
	// aggregate queries have their projection handled in visitSelectGroupBy.
	op = v.visitFinalProjection(op, cls, hasAggregate, stripPrefix)
	if simpleTable.DISTINCT() != nil {
		op = logical.NewDistinct(op)
	}

	// Step 6: LIMIT/OFFSET → wrap with limit directly from ANTLR. The LIMIT
	// is the OUTERMOST operator so it applies LAST — after the final
	// projection AND DISTINCT — matching SQL semantics (FROM→WHERE→GROUP BY→
	// HAVING→SELECT/DISTINCT→ORDER BY→LIMIT). RFC-128: with the LIMIT now a
	// real RecordQueryLimitPlan operator at its built position (no
	// post-execution hoist), stacking it below DISTINCT would dedup AFTER the
	// cap and return the wrong rows. It must wrap everything.
	op, limitErr := v.visitLimit(op, simpleTable)
	if limitErr != nil {
		return nil, limitErr
	}
	return op, nil
}

// expandStarsAndRebuild expands qualified and bare stars in sq and rebuilds op
// when needed. done reports that op is final (a nil rebuild result).
func (v *PlanVisitor) expandStarsAndRebuild(op logical.LogicalOperator, sq *selectQuery, simpleTable *antlrgen.SimpleTableContext, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, bool, error) {
	// (1) Expand qualified stars (a.*) in the projection list.
	needRebuild := false
	if sq.projQualifier != "" && sq.projCols == nil {
		normalizeSoleQualifiedStar(sq)
		needRebuild = true
	}
	// A bare `SELECT *` over version-storing base tables expands into an
	// explicit non-ephemeral projection (the __ROW_VERSION pseudo-field must
	// not surface through the star — Java's nonEphemeralVisible star over the
	// ephemeral table-access attribute).
	if expanded, err := expandBareStarFromScope(sq, v.md, v.templateName, queryCTEScopes); err != nil {
		return nil, false, err
	} else if expanded {
		needRebuild = true
	}
	if hasProjectionStar(sq) {
		if starErr := expandProjectionStars(sq, v.md, v.templateName, queryCTEScopes); starErr != nil {
			return nil, false, starErr
		}
		needRebuild = true
	}
	if needRebuild {
		// The rebuild REPLACES op, discarding the LIMIT wrapper visitLimit
		// applied above — and sq (from selectQueryFromClassification) carries
		// limit:-1. Carry the clause's LIMIT/OFFSET into sq so buildSelectShell
		// re-applies it (RFC-128: with the post-execution hoist removed, the
		// in-tree operator is the only carrier; without this `SELECT a.* … LIMIT
		// 5` returned all rows). Only the rebuild path needs it — the non-rebuild
		// path keeps the visitLimit wrapper.
		// visitLimit above already validated the clause (a bad literal would
		// have returned early), so this re-read cannot error — but propagate
		// it rather than discard, keeping the reject total.
		var limitErr error
		if sq.limit, sq.offset, limitErr = parseLimitClause(simpleTable); limitErr != nil {
			return nil, false, limitErr
		}
		sq.resolvesToTable = newUnnestTableResolver(v.md, v.templateName)
		op = buildLogicalPlanForSelect(sq)
		if op == nil {
			return op, true, nil
		}
	}
	if err := bindLateralCollections(op, sq, v.md, v.templateName, queryCTEScopes); err != nil {
		return nil, false, err
	}
	return op, false, nil
}
