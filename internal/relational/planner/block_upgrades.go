// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// blockEnv is what the steps that upgrade a block read beside the block itself:
// the catalog, the CTE scopes and producers it sees, the subquery planner's
// bindings, and the unknown function its select list names, if any.
type blockEnv struct {
	md           *recordlayer.RecordMetaData
	templateName string
	cteScopes    map[string]semantic.ScopeSource
	cteOnScopes  map[string]semantic.ScopeSource
	cteProducers logical.CTERegistry
	bindings     *bindingAllocator
	unknownFn    string
}

// finishBlock is the block's last steps, after buildBlockUpgrades: the QUALIFY's
// provenance is kept, and an inner join's ON-clause EXISTS becomes a WHERE-EXISTS
// (on_exists_fold.go), so no plan leaves the builder with a join carrying its own
// existential.
func finishBlock(op logical.LogicalOperator, hasQualify bool) (logical.LogicalOperator, error) {
	if hasQualify {
		if err := retainQualifyProvenance(op); err != nil {
			return nil, err
		}
	}
	return foldInnerOnExistsIntoWhere(op)
}

// buildBlockUpgrades runs the upgrades over op, which the caller built over the
// block's expanded select list (stars is how the expansion ended: its fault, when
// it had one, or the rebuild it still owes). It is the one list of steps of every
// block, whoever built it: the visitor, for the top-level block, a derived table, a
// CTE, an EXISTS and a scalar subquery; the sub-build, for the right branch of a
// UNION ALL and the SELECT of an INSERT.
func buildBlockUpgrades(op logical.LogicalOperator, sq *selectQuery, stars starPass, env blockEnv) (_ logical.LogicalOperator, err error) {
	md, templateName := env.md, env.templateName
	queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, env.cteScopes, env.cteOnScopes)
	// Build the semantic scope once. All identifier resolution below goes
	// through this scope, as Java's QueryVisitor holds one SemanticAnalyzer.
	resolver := buildSelectScope(sq, md, templateName, queryCTEScopes)
	// Java resolves the WHERE before the select list (QueryVisitor.java:
	// 272-274 before :283-322): a fault in both reports the WHERE's.
	defer func() { err = whereFaultFirst(resolver, sq, err) }()
	// Java refuses an unknown function while it resolves the select list, before
	// any grouping rule.
	if env.unknownFn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+env.unknownFn)
	}

	// A star the block could not expand is reported here, behind the WHERE's and
	// ON's faults (the deferred fallback above).
	if stars.err != nil {
		return nil, stars.err
	}
	if stars.deferred != nil {
		if op = stars.rebuild(sq, md, templateName, queryCTEScopes); op == nil {
			return nil, nil
		}
	}
	if err := bindLateralCollections(op, sq, md, templateName, queryCTEScopes); err != nil {
		return nil, err
	}

	if err := resolveProjectionColumns(env, op, sq, resolver); err != nil {
		return nil, err
	}
	if err := validateSimpleTableColumns(env, sq, resolver); err != nil {
		return nil, err
	}

	// Derived-table references resolve to the OUTPUT column name verbatim; the
	// projection already emits under that name, so nothing is rewritten back.
	if needsBinding(sq) {
		if err := bindBlock(sq); err != nil {
			return nil, err
		}
	}

	if len(sq.joins) > 0 {
		if err := bindJoinOns(sq, md, templateName, queryCTEScopes, env.cteOnScopes, env.cteProducers); err != nil {
			return nil, err
		}
	}
	if len(sq.aggCols) > 0 {
		if err := bindAggregate(op, sq, md, templateName, queryCTEScopes); err != nil {
			return nil, err
		}
	}

	// One SubqueryPlanner for the EXISTS and scalar subqueries of the projection,
	// the HAVING and the WHERE.
	existsPlanner := &existsSubqueryPlanner{
		bindings:     env.bindings,
		md:           md,
		templateName: templateName,
		outerScope:   resolverScope(resolver),
		outerScopes:  buildOuterScopeSources(sq, md, templateName, queryCTEScopes),
		cteScopes:    env.cteScopes,
		cteOnScopes:  env.cteOnScopes,
		cteProducers: env.cteProducers,
	}
	op, err = upgradeProjectionAndSortValues(env, op, sq, resolver, existsPlanner, queryCTEScopes)
	if err != nil {
		return nil, err
	}
	return upgradeWherePredicate(env, op, sq, resolver, existsPlanner, queryCTEScopes)
}
