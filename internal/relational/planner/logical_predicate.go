// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

// Catalog-aware logical-builder seam.
//
// logical_builder.go ports parse trees into LogicalOperator trees with
// WHERE clauses carried as canonical source text — adequate for the
// pre-cascades Explain output but blind to identifier resolution and
// type information.
//
// This file is the catalog-aware variant: when a *recordlayer.RecordMetaData
// is in scope, WHERE clauses walk through the expression walker (via
// rlcatalog → semantic.Analyzer + Scope) and produce a real
// predicates.QueryPredicate tree on LogicalFilter.Predicate alongside
// the source text. Best-effort throughout — any walker error,
// catalog miss, ambiguous column ref, or shape outside the walker's
// support degrades to text fallback rather than failing the build.
//
// Wiring map (catalog-aware → text fallback):
//
//   buildLogicalPlanForSelectWithCatalog → buildLogicalPlanForSelect
//   buildLogicalPlanForDeleteWithCatalog → buildLogicalPlanForDelete
//   buildLogicalPlanForUpdateWithCatalog → buildLogicalPlanForUpdate
//   buildLogicalPlanForInsertWithCatalog → buildLogicalPlanForInsert
//   buildLogicalPlanForQueryWithTemplate (CTE/UNION/SELECT recursion)
//
// Predicate-extraction helpers:
//
//   buildWherePredicate          (selectQuery shape, dispatches)
//   buildWherePredicateForTable  (single source — primary table)
//   buildWherePredicateForJoins  (multi source — JOIN chain)
//
// Plumbed into the connection's Explain path via
// EmbeddedConnection.cachedMetaData() — when the session schema cache
// already holds the active schema, Explain upgrades to predicate-tree
// rendering; cold cache stays on the text-builder path so EXPLAIN
// remains deterministic and IO-free.

import (
	"maps"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// buildLogicalPlanForSelectWithCatalog is the catalog-aware variant
// of buildLogicalPlanForSelect. It walks the WHERE predicate through
// the expr package and attaches a predicates.QueryPredicate tree to
// LogicalFilter when the walker succeeds; on any walker failure the
// filter falls back to the canonical source text (identical output
// to buildLogicalPlanForSelect for the WHERE shape alone).
//
// All non-WHERE operators (Scan / Join / Aggregate / Sort / Limit /
// Project) are identical to the text-only builder — only the
// LogicalFilter node differs when the walker succeeds. Passing md=nil
// is equivalent to calling buildLogicalPlanForSelect: every WHERE
// degrades to text.
func buildLogicalPlanForSelectWithCatalog(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, error) {
	return buildLogicalPlanForSelectWithCTECatalog(sq, md, templateName, nil, nil)
}

func buildLogicalPlanForSelectWithCTECatalog(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	if templateName == "" {
		templateName = defaultEmbeddedTemplate
	}
	if sq == nil {
		return nil, nil
	}
	visitor := NewPlanVisitorWithTemplate(md, templateName)
	visitor.bindings = sq.bindings
	visitor.enclosingScope = sq.enclosingScope
	visitor.cteScopes, visitor.cteOnScopes = maps.Clone(cteScopes), maps.Clone(cteOnScopes)
	visitor.cteProducers = *cteRegistryFromScopes(cteScopes, cteOnScopes)
	return visitor.buildLogicalPlanForSelect(sq)
}

// buildBlock runs the upgrades of a block the sub-build has built, and finishes it.
func (visitor *PlanVisitor) buildBlock(op logical.LogicalOperator, sq *selectQuery, stars starPass) (logical.LogicalOperator, error) {
	env := blockEnv{
		md: visitor.md, templateName: visitor.templateName,
		cteScopes: visitor.cteScopes, cteOnScopes: visitor.cteOnScopes, cteProducers: visitor.cteProducers,
		bindings: sq.bindings, unknownFn: unknownSelectListFunction(sq, visitor.md),
		quirks: blockQuirks{castAfterOn: true, nestedExistsLate: true, qualifyInFallback: true, onWithoutCTEBodies: true},
	}
	built, err := buildBlockUpgrades(op, sq, stars, env)
	if err != nil {
		return nil, err
	}
	return finishBlock(built, sq.qualifyExpr != nil)
}

func (visitor *PlanVisitor) buildLogicalPlanForSelect(sq *selectQuery) (logical.LogicalOperator, error) {
	if sq == nil {
		return nil, nil
	}
	md, templateName := visitor.md, visitor.templateName
	cteScopes, cteOnScopes := visitor.cteScopes, visitor.cteOnScopes
	sq.enclosingScope = visitor.enclosingScope
	fs := &fromSource{
		bindings:  sq.bindings,
		tableName: sq.tableName, tableAlias: sq.tableAlias, tableAliasExplicit: sq.tableAliasExplicit, tableAtAlias: sq.tableAtAlias,
		bindingID: sq.bindingID, sourceSegments: sq.sourceSegments,
		tableNamePath: sq.tableNamePath,
		derivedQuery:  sq.derivedQuery, catalogAwareInnerPlan: sq.catalogAwareInnerPlan,
		inlineValues: sq.inlineValues, resolvedSource: sq.resolvedSource,
		joins: sq.joins, enclosingScope: sq.enclosingScope,
	}
	visitor.assignDerivedSourceBindings(fs)
	if err := visitor.prepareDerivedSourceBodies(fs); err != nil {
		return nil, err
	}
	sq.bindings = fs.bindings
	sq.bindingID, sq.catalogAwareInnerPlan = fs.bindingID, fs.catalogAwareInnerPlan
	resolvesToTable := newUnnestTableResolver(md, templateName)
	if err := retargetUsingJoins(sq.tableName, sq.tableAlias,
		sq.derivedQuery == nil && sq.inlineValues == nil && sq.tableName != "",
		sq.derivedQuery, sq.catalogAwareInnerPlan, sq.joins, md, templateName,
		cteNamePredicate(cteScopes), cteScopes, visitor.unnestLegDescriber(fs)); err != nil {
		return nil, err
	}
	rememberTemplateAliasTableQualifiers(sq, resolvesToTable)
	if sq.derivedQuery != nil && md != nil && len(sq.joins) == 0 {
		queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, cteScopes, cteOnScopes)
		stars := expandStars(sq, md, templateName, queryCTEScopes)
		op := buildOuterPlanOnDerived(sq, sq.catalogAwareInnerPlan)
		if op == nil {
			return nil, nil
		}
		stars.observe(op, &sq.selectClassification, md, templateName, queryCTEScopes, sq.limit, sq.offset)
		return visitor.buildBlock(op, sq, stars)
	}

	// Strip the qualifier (the schema template's name) off the parser's qualified
	// FROM sources (`s.PB` → `PB`) BEFORE the logical tree is built. The semantic
	// analyzer's ResolveTable does not strip a template qualifier, so without this a
	// template-qualified table inside a SUBQUERY fails to register a scope source, the
	// projection resolver degrades to nil, and translation fails (the same class
	// demoteQualifiedTableUnnest / resolveQualifiedTableNames cover for the logical
	// tree). This is the catalog sub-build path (subqueries, derived tables) only —
	// the top-level query builds its scope through the PlanVisitor, untouched.
	//
	// Running BEFORE buildLogicalPlanForSelect (not after) is the ROOT fix for the
	// alias desync: a no-alias template-qualified source `s.PB` parses with
	// alias == tableName == "S.PB", so the built LogicalScan would carry Alias
	// "S.PB" while normalize strips sq's source alias to "PB". The post-build SCOPE
	// (which reads the normalized sq) then resolves a predicate `PB.ID = PA.ID` to
	// QOV(PB) while the scan binds under "S.PB" → the predicate reads NULL and
	// misfilters rows. Normalizing FIRST makes the scan carry the SAME alias "PB"
	// the resolver uses, so resolver and scan never disagree. RFC-142.
	normalizeQualifiedSelectSources(sq, templateName, md)

	if md != nil {
		sq.resolvesToTable = newUnnestTableResolver(md, templateName)
		clause := primaryUnnestClause(sq.tableName, sq.tableAlias, sq.tableAliasExplicit, sq.tableAtAlias, sq.sourceSegments, sq.bindingID)
		if err := visitor.rejectPrimaryAtOnTable(sq.tableName, sq.sourceSegments, sq.tableAtAlias,
			sq.derivedQuery != nil || primaryIsCorrelatedUnnest(sq.enclosingScope, clause, sq.resolvesToTable), sq.enclosingScope); err != nil {
			return nil, err
		}
	}
	// The stars are expanded before the block is built, so it is built once; a star
	// that cannot be expanded is reported by the post-build, where it always was.
	queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, cteScopes, cteOnScopes)
	stars := expandStars(sq, md, templateName, queryCTEScopes)
	op := buildLogicalPlanForSelect(sq)
	if op == nil || md == nil {
		// Returned WITHOUT the ON-EXISTS fold (buildBlock) — sound only because
		// the fold has nothing to do here: the one producer of a parked
		// ON-EXISTS, bindJoinOns, runs inside buildBlockUpgrades and needs
		// the catalog, so a plan built with no md never carries one. Should a
		// producer ever run before this point, route this return through the
		// fold too; the translator's translateJoin assertion refuses an unfolded
		// join rather than planning it without its quantifier.
		return op, nil
	}
	// Java's generateAccess resolves a FROM identifier table-first at EVERY
	// FROM-source point. buildLogicalPlanForSelect (no metadata in scope) runs the
	// lateral-unnest classifier with a nil resolver, so a template-qualified table
	// whose qualifier also names a prior alias (`FROM PA AS s, s.PB`) is tentatively
	// emitted as a LogicalUnnest. Demote it back to a Scan HERE — with metadata in
	// scope — BEFORE the post-build scope/projection-value resolution runs, so the
	// subquery's projections resolve against the correct table cross join rather than
	// degrading on the would-be unnest. This is the subquery analog of the
	// top-level demoteQualifiedTableUnnest pass (which mutates the logical tree only
	// — too late to recover the projection Values this nested build computes).
	// RFC-142 (P2: template-qualified table inside a subquery).
	if err := demoteQualifiedTableUnnest(op, templateName, md); err != nil {
		return nil, err
	}
	// Reject AT-ordinality on a TABLE / non-array source (`FROM t, U AT O`, a
	// present-scalar correlated field, …) HERE — at FROM-source analysis time,
	// before buildBlockUpgrades resolves this (sub)query's WHERE / projection columns. This
	// is the catalog SELECT-build path's copy of the top-level PlanVisitor's early
	// pass (plan_visitor.go's rejectAtOrdinalityOnTableWithCTEs after visitFrom): a
	// subquery / derived-table / INSERT…SELECT body whose OWN predicate resolves
	// first masks the intended WRONG_OBJECT_TYPE (42809) with a scope-level
	// undefined-column (42703) — the AT source registers a virtual unnest binding
	// that SHADOWS the real table, so `U.ID` fails to resolve during the
	// predicate walk of buildBlockUpgrades. The post-attach backstop (cascades_generator.go) only walks an
	// already-attached subquery tree, so it never sees a subquery whose construction
	// fails first; running the same early rejection on the built FROM tree here, in
	// EVERY SELECT build path, surfaces 42809 regardless of which path plans the
	// SELECT. Reuses the same source resolver as PlanVisitor. RFC-142.
	if err := rejectAtOrdinalityOnTableWithCTEs(op, md, visitor.cteProducers, sq.enclosingScope); err != nil {
		return nil, err
	}
	stars.observe(op, &sq.selectClassification, md, templateName, queryCTEScopes, sq.limit, sq.offset)
	return visitor.buildBlock(op, sq, stars)
}

// normalizeQualifiedSelectSources strips the qualifier (the schema template's
// name) off a selectQuery's primary + join FROM-source table names AND, in
// lockstep, off the matching join leg's un-flattened uid segments, when the
// source is a real qualified table (`s.PB` where `s` is the template's name and
// `PB` resolves); an unaliased source keeps its qualified identifier as its SQL
// name (tableNamePath, namePath). It mirrors resolveQualifiedTableNames (which strips the logical
// scan's `schema.`), applied to the parser struct the scope builders AND the
// (metadata-less) rebuild classifier read. The segments MUST move with the
// tableName: the lateral-unnest classifier resolves segment 0 against the
// visible FROM aliases, and a leftover `[schema, table]` segment slice whose
// schema also happens to name a prior alias would mis-classify the real table
// as a correlated unnest on a later rebuild (`SELECT B.*` etc.).
// Sources that do not resolve to a template-qualified table are left untouched —
// in particular a dotted reference whose qualifier is a prior FROM alias (a
// lateral unnest candidate) is NOT a `[schema, table]` pair the resolver
// matches, so its segments survive for the unnest classifier. RFC-142.
func normalizeQualifiedSelectSources(sq *selectQuery, templateName string, md *recordlayer.RecordMetaData) {
	if sq == nil || md == nil {
		return
	}
	resolvesToTable := newUnnestTableResolver(md, templateName)
	strip := func(name string, path []string) string {
		segs := selectSourceSegments(name, path)
		if len(segs) == 2 && resolvesToTable(segs) {
			return segs[1]
		}
		return name
	}
	if sq.derivedQuery == nil {
		bare := strip(sq.tableName, sq.sourceSegments)
		if bare != sq.tableName {
			sq.qualifiedSources = true
			if sq.tableAlias == sq.tableName {
				// Unaliased: SQL names the source by the qualified identifier
				// (tableNamePath); the alias keeps the bare name, which is the
				// source's correlation.
				sq.tableNamePath = selectSourceSegments(sq.tableName, sq.sourceSegments)
				sq.tableAlias = bare
			}
			sq.tableName = bare
			if len(sq.sourceSegments) == 2 && sq.sourceSegments[0] == templateName {
				sq.sourceSegments = sq.sourceSegments[1:]
			}
		}
	}
	for i := range sq.joins {
		j := &sq.joins[i]
		if j.derivedQuery != nil || j.catalogAwareInnerPlan != nil {
			continue
		}
		bare := strip(j.tableName, j.segments)
		if bare != j.tableName {
			sq.qualifiedSources = true
			if j.alias == j.tableName {
				j.namePath = selectSourceSegments(j.tableName, j.segments)
				j.alias = bare
			}
			j.tableName = bare
			// Drop the leading schema segment in LOCKSTEP with the tableName
			// strip. The lateral-unnest classifier reads j.segments — NOT
			// j.tableName — so leaving `['main','PB']` here while tableName
			// became the bare `PB` would let a later metadata-less REBUILD
			// (`buildLogicalPlanForSelect`, e.g. forced by `SELECT B.*`)
			// see segment 0 (`main`) as a visible FROM alias (the alias of
			// `PA AS main`) and reclassify the real template-qualified table
			// `main.PB` as a correlated unnest of `MAIN.PB`. The strip ran
			// IFF the dotted name was `[schema, table]` (resolvesToTable),
			// so segment 0 is the template qualifier, not a prior FROM alias:
			// dropping it yields the single-segment table name the rebuild
			// classifier reads as a plain table. A genuine lateral unnest
			// `alias.field` (segment 0 a prior FROM alias) does not resolve
			// to a table, never enters this branch, and keeps its segments.
			// RFC-142.
			if len(j.segments) == 2 && j.segments[0] == templateName {
				j.segments = j.segments[1:]
			}
		}
	}
}

// buildLogicalPlanForQueryWithTemplate is the catalog-aware variant of
// buildLogicalPlanForQuery, for a connection whose schema template is named
// templateName (the only qualifier its tables take). Recurses into CTE bodies
// and the query body so WHERE clauses anywhere in the tree pick up the
// metadata when available. md=nil collapses to the text builder.
func buildLogicalPlanForQueryWithTemplate(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, error) {
	return NewPlanVisitorWithTemplate(md, templateName).VisitQuery(q)
}

// buildOuterPlanOnDerived builds the Aggregate/Sort/Limit/Project/Distinct
// shell from a selectQuery on top of an already-built inner plan (derived
// table). Delegates to buildSelectShell with the derived table qualifier
// as the strip prefix.
func buildOuterPlanOnDerived(sq *selectQuery, innerOp logical.LogicalOperator) logical.LogicalOperator {
	// Keep the derived alias on the logical tree — the same LogicalCTE
	// wrapper the visitor path uses (the tree's one alias carrier for
	// derived tables). A bare innerOp loses the alias: sourceAlias() walks
	// to the BASE table and a correlated EXISTS on the derived alias binds
	// the outer row under the wrong name.
	var op logical.LogicalOperator = derivedSourceCarrier(sq.tableName, sq.bindingID, innerOp)
	if sq.whereExpr != nil {
		op = logical.NewFilter(op, canonicalTextOf(sq.whereExpr))
	}
	return buildSelectShell(op, sq, unicode15.ToUpperString(sq.tableName)+".")
}

// buildFromOnlySelectScope builds the semantic scope from the FROM clause
// ALONE, before the SELECT list is classified.
//
// Star expansion needs the sources' columns, and classification needs the star
// expansion, so the scope has to exist first. buildSelectScope reads only the
// FROM-derived fields of its selectQuery (tableName, tableAlias, derivedQuery,
// joins), so a classification-free shell is a complete input — this is not a
// partial build that later grows. Java has the same ordering: the select-where
// operator is generated (QueryVisitor.java:275) before visitSelectElements
// expands the star against it (QueryVisitor.java:286).
func buildFromOnlySelectScope(fs *fromSource, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, enclosing *semantic.Scope) *expr.Resolver {
	if fs == nil || md == nil {
		return nil
	}
	sq := selectQueryFromClassification(&selectClassification{}, fs)
	// The enclosing query's sources are visible to a correlated star
	// (`SELECT a.*, outer.* … GROUP BY …`), as in Java's resolveIdentifier.
	sq.enclosingScope = enclosing
	return buildSelectScope(sq, md, templateName, cteScopes)
}
