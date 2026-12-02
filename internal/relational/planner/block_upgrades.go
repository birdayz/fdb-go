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

func buildLogicalPlanForSelectWithCTECatalog_postBuild(op logical.LogicalOperator, sq *selectQuery, stars starPass, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource, cteProducers ...logical.CTERegistry) (logical.LogicalOperator, error) {
	built, err := buildLogicalPlanForSelectWithCTECatalog_postBuildUnfolded(op, sq, stars, md, templateName, cteScopes, cteOnScopes, cteProducers...)
	if err != nil {
		return nil, err
	}
	// The block's last step: an inner join's ON-clause EXISTS becomes a
	// WHERE-EXISTS (on_exists_fold.go), so no plan leaves the builder with a
	// join carrying its own existential.
	if sq.qualifyExpr != nil {
		if err := retainQualifyProvenance(built); err != nil {
			return nil, err
		}
	}
	return foldInnerOnExistsIntoWhere(built)
}

// buildLogicalPlanForSelectWithCTECatalog_postBuildUnfolded runs the upgrades over
// op, which the caller built over the block's expanded select list (stars is how
// the expansion ended: its fault, when it had one, or the rebuild it still owes);
// buildLogicalPlanForSelectWithCTECatalog_postBuild folds the block's
// ON-clause EXISTS afterwards.
func buildLogicalPlanForSelectWithCTECatalog_postBuildUnfolded(op logical.LogicalOperator, sq *selectQuery, stars starPass, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource, cteProducers ...logical.CTERegistry) (_ logical.LogicalOperator, err error) {
	queryCTEScopes := singleSourceQueryBlockCTEScopes(sq, cteScopes, cteOnScopes)
	// Build the semantic scope once. All identifier resolution below
	// goes through this scope — same architecture as Java's
	// QueryVisitor holding a SemanticAnalyzer.
	resolver := buildSelectScope(sq, md, templateName, queryCTEScopes)
	// Java resolves the WHERE before the select list (QueryVisitor.java:
	// 272-274 before :283-322): a fault in both reports the WHERE's.
	defer func() { err = whereFaultFirst(resolver, sq, err) }()
	// Java refuses an unknown function while it resolves the select list, before
	// any grouping rule; the visitor checks it at this point too.
	if fn := unknownSelectListFunction(sq, md); fn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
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

	// Resolve projection columns through the scope. Only plain column
	// references (projItems[i].expr == nil) are resolved — computed
	// expressions / literals have non-nil expr entries and go
	// through the expression walker instead. Skip aggregate queries
	// (aggCols / countStar) — their projection names are aggregate
	// output labels, not column references.
	if resolver := aggregateClauseResolver(resolver, sq, md); resolver != nil && sq.projItems != nil && len(sq.aggCols) == 0 && !sq.countStar {
		if err := resolveProjectionColumns(resolver, op, sq); err != nil {
			return nil, err
		}
	}

	if err := validateSelectClauseReferences(resolver, sq, md); err != nil {
		return nil, err
	}

	// Derived-table/CTE references resolve to the OUTPUT column name verbatim
	// (Java semantics); the projection already emits under that name, so there
	// is nothing to rewrite back to a source column.

	if needsBinding(sq) {
		if err := bindBlock(sq); err != nil {
			return nil, err
		}
	}

	if len(sq.joins) > 0 {
		if err := bindJoinOns(op, sq, md, templateName, queryCTEScopes, cteOnScopes); err != nil {
			return nil, err
		}
	}

	if len(sq.aggCols) > 0 {
		if uerr := bindAggregate(op, sq, md, templateName, queryCTEScopes); uerr != nil {
			return nil, uerr
		}
	}

	// Create a unified SubqueryPlanner early so both projection and
	// WHERE walks can build inner plans for EXISTS and scalar subqueries.
	existsPlanner := newPostBuildExistsPlanner(sq, md, templateName, resolver, queryCTEScopes, cteScopes, cteOnScopes, cteProducers)

	if len(sq.projItems) > 0 || len(sq.postAggExprs) > 0 {
		if err := upgradeProjectionValues(op, sq, md, templateName, queryCTEScopes, existsPlanner); err != nil {
			return nil, err
		}
	}

	// Attach scalar subqueries from projections to the LogicalProject.
	attachProjectionScalarSubqueries(op, existsPlanner)

	if sq.havingExpr != nil {
		if herr := bindHaving(op, sq, md, templateName, queryCTEScopes, existsPlanner); herr != nil {
			return nil, herr
		}
	}

	if err := upgradeSortKeyValues(op, sq, md, templateName, queryCTEScopes); err != nil {
		return nil, err
	}

	// A BARE ORDER BY sort key that binds to a lateral-unnest SHADOWING source
	// (`FROM t, t.arr AS v, …`) must sort by the key QUALIFIED to the unnest
	// correlation (`v.v`), exactly as the bare PROJECTION column above. A LATER FROM
	// item with its own `v` overwrites the bare sort key last-leg-wins in mergeRows;
	// the qualified `v.v` survives. Without this the SORT reads the clobbered bare
	// key → rows in the WRONG ORDER (silent-wrong). This is the SUBQUERY / DML /
	// derived-table SELECT-build twin of the PlanVisitor's step (15a), reusing the
	// SAME qualifyShadowedSortKeys / ResolveColumnShadowingQualified helpers so the
	// catalog and top-level paths shadow ORDER BY identically. RFC-142.
	if resolver != nil {
		if qerr := qualifyShadowedSortKeys(op, resolver); qerr != nil {
			return nil, qerr
		}
	}

	op = attachProjectedExistsFilter(op, sq, existsPlanner)

	return attachPostBuildWherePredicate(op, sq, md, templateName, queryCTEScopes, resolver, existsPlanner)
}
