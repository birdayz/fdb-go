// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// upgradeProjectionAndSortValues upgrades projection, HAVING and sort-key
// values and attaches the planner's subqueries.
func upgradeProjectionAndSortValues(env blockEnv, op logical.LogicalOperator, sq *selectQuery, resolver *expr.Resolver, existsPlanner *existsSubqueryPlanner, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	// (12) Upgrade projection values.
	if len(sq.projItems) > 0 || len(sq.postAggExprs) > 0 {
		if err := upgradeProjectionValues(op, sq, env.md, env.templateName, queryCTEScopes, existsPlanner); err != nil {
			return nil, err
		}
	}
	// (13) Attach scalar subqueries from projections.
	if len(existsPlanner.scalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.ScalarSubqueries = existsPlanner.scalarSubqueries
		}
		existsPlanner.scalarSubqueries = nil
	}
	if len(existsPlanner.correlatedScalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.CorrelatedScalarSubqueries = existsPlanner.correlatedScalarSubqueries
		}
		existsPlanner.correlatedScalarSubqueries = nil
	}

	// (14) Upgrade HAVING predicate.
	if sq.havingExpr != nil {
		if herr := bindHaving(op, sq, env.md, env.templateName, queryCTEScopes, existsPlanner); herr != nil {
			return nil, herr
		}
	}

	// (15) Upgrade sort key values.
	if err := upgradeSortKeyValues(op, sq, env.md, env.templateName, queryCTEScopes); err != nil {
		return nil, err
	}

	// (15a) RFC-142 (P2a): a BARE ORDER BY sort key that binds to a
	// lateral-unnest SHADOWING source (`FROM t, t.arr AS v, …`) must sort by the
	// key QUALIFIED to the unnest correlation (`v.v`), exactly as the bare
	// PROJECTION column is qualified at step (2) above. The unnest element flows
	// the merged row under both bare `v` and qualified `v.v`, but a LATER FROM item
	// with its own `v` overwrites the bare sort key last-leg-wins in mergeRows; the
	// qualified `v.v` survives (dotted keys preserved verbatim). Without this the
	// SORT reads the wrong column (the projection reads `v.v`, the sort reads the
	// clobbered bare key) → rows in the WRONG ORDER (silent-wrong). Reuses the same
	// scope resolver and ResolveColumnShadowingQualified helper as the projection
	// path, so the two never diverge. RFC-142.
	if resolver != nil {
		if qerr := qualifyShadowedSortKeys(op, resolver); qerr != nil {
			return nil, qerr
		}
	}

	// (15b) RFC-141 Phase 2: register projected-EXISTS subqueries so the
	// translator attaches the existential quantifier and builds the FlatMap
	// even with no WHERE clause. upgradeProjectionValues already ran BuildExists
	// for projected EXISTS (populating existsPlanner.subqueries); synthesize a
	// filter to hold them. The existential boolean is computed by the
	// projection's ExistsValue inside the SelectExpression result value.
	if sq.whereExpr == nil && len(existsPlanner.subqueries) > 0 && projectionHasExistsValue(op) {
		op = attachOrSynthesizeExistsFilter(op, existsPlanner.subqueries)
		existsPlanner.subqueries = nil
	}
	return op, nil
}

// upgradeWherePredicate installs the WHERE (and QUALIFY) predicate on op.
func upgradeWherePredicate(env blockEnv, op logical.LogicalOperator, sq *selectQuery, resolver *expr.Resolver, existsPlanner *existsSubqueryPlanner, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	// (16) Upgrade WHERE predicate.
	if sq.whereExpr == nil {
		// No WHERE, but a QUALIFY filter (vector K-NN ROW_NUMBER() <= K) must
		// still be attached — synthesize a filter above the scan if none exists.
		qualPred, qErr := buildQualifyPredicate(env.md, env.templateName, sq, queryCTEScopes)
		if qErr != nil {
			return nil, qErr
		}
		if qualPred != nil {
			op = attachOrSynthesizeFilter(op, qualPred)
			op = wrapGlobalRankVectorLimit(op, qualPred)
		}
		return op, nil
	}

	// RFC-141 R4: an EXISTS atom in the WHERE clause is directly-handled
	// only when it is a top-level boolean term (the whole WHERE, an AND conjunct,
	// or a single-NOT). An EXISTS nested inside a SCALAR expression — `WHERE CASE
	// WHEN EXISTS(...) THEN 1 ELSE 0 END = 1`, `WHERE (EXISTS(...)) = true`,
	// `WHERE f(EXISTS(...))` — is lowered into a scalar Value (a CASE / comparison
	// operand) with no existential quantifier driving it, so it evaluates to a
	// constant false → a silent wrong result (every row dropped). Detect such a
	// buried EXISTS structurally on the parse tree (the WHERE companion to the
	// projected nested-EXISTS guard) and reject cleanly.
	walker, key, err := sq.whereKey()
	if err != nil {
		return nil, err
	}
	if expr.WhereExistsInScalarPositionAST(key.Expr) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"EXISTS nested in a scalar expression is not yet supported")
	}

	preWalkPred, err := walkWherePredicate(walker, key, resolver, existsPlanner)
	if err != nil {
		return nil, err
	}
	return installWherePredicate(env, op, sq, existsPlanner, preWalkPred, queryCTEScopes)
}

// walkWherePredicate pre-walks the WHERE expression through the scope; a nil
// predicate means the text-fallback builders must run.
func walkWherePredicate(walker astWalker, key lower.Key, resolver *expr.Resolver, existsPlanner *existsSubqueryPlanner) (predicates.QueryPredicate, error) {
	var preWalkPred predicates.QueryPredicate
	if resolver != nil && key.Expr != nil {
		walked, walkErr := walkSubqueryClause(resolver, existsPlanner, lower.WhereWalk(walker, resolver, key))
		if walkErr != nil {
			// Classify the walk failure through the SHARED mapper (the same one the
			// projected-EXISTS path and every mapPredicateWalkError caller use) so
			// every path agrees on the SQLSTATE: a genuine resolution error
			// (Ambiguous/ColumnNotFound/SourceNotFound/Shadow/…) → 42703/42702, a
			// deliberate unsupported-shape decline → 0A000, and a structured
			// *api.Error (a nested subquery build's own already-classified rejection,
			// e.g. RFC-141 R4's ErrCodeUnsupportedQuery) verbatim rather than the
			// generic "could not plan" of the text-fallback below. A single ladder
			// so a new arm can never reach one EXISTS path but not the other.
			if mapped := mapPredicateWalkError(walkErr); mapped != nil {
				return nil, mapped
			}
		} else {
			preWalkPred = walked
		}
	}
	return preWalkPred, nil
}

func installWherePredicate(env blockEnv, op logical.LogicalOperator, sq *selectQuery, existsPlanner *existsSubqueryPlanner, preWalkPred predicates.QueryPredicate, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	hasSubqueries := len(existsPlanner.subqueries) > 0 ||
		len(existsPlanner.scalarSubqueries) > 0 ||
		len(existsPlanner.correlatedScalarSubqueries) > 0
	if hasSubqueries && preWalkPred != nil {
		pred := preWalkPred
		combined, qErr := combineQualifyPred(env.md, env.templateName, sq, queryCTEScopes, pred)
		if qErr != nil {
			return nil, qErr
		}
		if installErr := installFirstWherePredicate(op, combined); installErr != nil {
			return nil, installErr
		}
		if len(existsPlanner.subqueries) > 0 {
			if !upgradeFirstFilterExistsSubqueries(op, existsPlanner.subqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE subqueries could not be installed on the logical plan")
			}
		}
		if len(existsPlanner.scalarSubqueries) > 0 {
			if !upgradeFirstFilterScalarSubqueries(op, existsPlanner.scalarSubqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE scalar subqueries could not be installed on the logical plan")
			}
		}
		if len(existsPlanner.correlatedScalarSubqueries) > 0 {
			if !upgradeFirstFilterCorrelatedScalarSubqueries(op, existsPlanner.correlatedScalarSubqueries) {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"WHERE correlated scalar subqueries could not be installed on the logical plan")
			}
		}
		op = wrapGlobalRankVectorLimit(op, combined)
		return op, nil
	}

	if preWalkPred != nil {
		pred := preWalkPred
		combined, qErr := combineQualifyPred(env.md, env.templateName, sq, queryCTEScopes, pred)
		if qErr != nil {
			return nil, qErr
		}
		if installErr := installFirstWherePredicate(op, combined); installErr != nil {
			return nil, installErr
		}
		op = wrapGlobalRankVectorLimit(op, combined)
		return op, nil
	}

	var pred predicates.QueryPredicate
	var predOk bool
	if queryCTEScopes != nil && len(sq.joins) == 0 {
		if src, found := queryCTEScopes[unicode15.ToUpperString(sq.tableName)]; found && src.Table != nil {
			// A TOMBSTONE entry (nil Table: declared CTE, schema underivable)
			// must not reach scope construction — ResolveColumn nil-derefs.
			var err error
			if pred, predOk, err = buildWherePredicateFromCTEScope(src, sq.tableAlias, sq, env.md); err != nil {
				return nil, err
			}
		}
	}
	if !predOk && queryCTEScopes != nil && len(sq.joins) > 0 {
		var err error
		if pred, predOk, err = buildWherePredicateForJoinsWithCTEScopes(env.md, env.templateName, sq, queryCTEScopes); err != nil {
			return nil, err
		}
	}
	if !predOk {
		var err error
		if pred, predOk, err = buildWherePredicate(env.md, env.templateName, sq); err != nil {
			return nil, err
		}
	}
	if env.quirks.qualifyInFallback {
		return installFallbackWithQualify(env, op, sq, queryCTEScopes, pred, predOk)
	}
	if !predOk {
		// Keep the canonical text filter created by visitWhere. The Cascades
		// translator deliberately declines text-only filters, so this remains
		// fail closed while downstream table/CTE validation can report a more
		// specific SQLSTATE for an unresolved source.
		return op, nil
	}
	if installErr := installFirstWherePredicate(op, pred); installErr != nil {
		return nil, installErr
	}
	return op, nil
}

// installFallbackWithQualify installs the WHERE the text builders made, if they
// made one, together with the QUALIFY (the vector K-NN ROW_NUMBER() filter):
// upgradeFirstFilter replaces, so both are attached at once.
func installFallbackWithQualify(env blockEnv, op logical.LogicalOperator, sq *selectQuery, queryCTEScopes map[string]semantic.ScopeSource, pred predicates.QueryPredicate, ok bool) (logical.LogicalOperator, error) {
	qualPred, qErr := buildQualifyPredicate(env.md, env.templateName, sq, queryCTEScopes)
	if qErr != nil {
		return nil, qErr
	}
	if qualPred != nil {
		if ok {
			pred = predicates.NewAnd(pred, qualPred)
		} else {
			pred, ok = qualPred, true
		}
	}
	if !ok {
		return op, nil
	}
	if installErr := installFirstWherePredicate(op, pred); installErr != nil {
		return nil, installErr
	}
	return wrapGlobalRankVectorLimit(op, pred), nil
}
