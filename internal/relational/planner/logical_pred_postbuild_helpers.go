// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// expandStarsAndRebuild expands the projection's stars and, when any expanded,
// rebuilds the logical plan. stop is true when the rebuild produced no plan.
func expandStarsAndRebuild(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource) (_ logical.LogicalOperator, stop bool, _ error) {
	// Expand qualified stars (a.*) in the projection list. Replaces each
	// qualified-star slot with explicit column names from the source.
	// Matches Java's SemanticAnalyzer.expandStar.
	//
	// Two shapes:
	//  1. projQualifier != "" && projItems == nil — `SELECT a.*` alone.
	//     The parser sets projQualifier but leaves projItems nil (which
	//     buildLogicalPlanForSelect treats as SELECT *, emitting no
	//     LogicalProject). For JOINs this is wrong — it must project
	//     only the qualifier's columns. Expand into explicit projItems.
	//  2. star items with a qualifier — `SELECT a.*, b.label` mixed.
	//     Handled by expandProjectionStars (rewrites star slots in-place).
	needRebuild := false
	if sq.projQualifier != "" && sq.projItems == nil {
		normalizeSoleQualifiedStar(sq)
		needRebuild = true
	}
	if expanded, err := expandBareStarFromScope(sq, md, templateName, queryCTEScopes); err != nil {
		return nil, false, err
	} else if expanded {
		needRebuild = true
	}
	if hasProjectionStar(sq) {
		if starErr := expandProjectionStars(sq, md, templateName, queryCTEScopes); starErr != nil {
			return nil, false, starErr
		}
		needRebuild = true
	}
	if needRebuild {
		sq.resolvesToTable = newUnnestTableResolver(md, templateName)
		op = buildLogicalPlanForSelect(sq)
		if op == nil {
			return op, true, nil
		}
	}
	return op, false, nil
}

// resolveProjectionColumns resolves the plain projection columns through the scope.
func resolveProjectionColumns(resolver *expr.Resolver, op logical.LogicalOperator, sq *selectQuery) error {
	proj := findProjection(op)
	for i, item := range sq.projItems {
		col := item.col
		if col.bound != nil {
			if proj == nil || i >= len(proj.Projections) {
				return api.NewError(api.ErrCodeInternalError, "star attribute has no logical projection slot")
			}
			if proj.ProjectedValues == nil {
				proj.ProjectedValues = make([]values.Value, len(proj.Projections))
			}
			proj.ProjectedValues[i] = col.bound
			continue
		}

		if item.expr != nil {
			if proj != nil {
				if err := bindProjectionExprValue(resolver, proj, sq, i); err != nil {
					return err
				}
			}
			continue
		}
		if col.bare != "" {
			if err := resolveColumnRefStructural(resolver, col.bare, col.qualifier, col.qualified, col.segs); err != nil {
				return err
			}
		} else if err := resolveColumnName(resolver, col.name); err != nil {
			return err
		}
		// A BARE column that binds to a lateral-unnest SHADOWING source
		// (`FROM t, t.arr AS v, …`) must be projected QUALIFIED to the unnest
		// correlation (`v.v`), not as a bare `v`. The unnest element flows the
		// merged row under both bare `v` and qualified `v.v`, but a LATER FROM
		// item with its own `v` overwrites the bare key last-leg-wins in
		// mergeRows; the qualified `v.v` survives (dotted keys preserved
		// verbatim). This is the SUBQUERY / DML / derived-table SELECT-build path,
		// the twin of the PlanVisitor's bare-projection step — both reuse
		// ResolveColumnShadowingQualified so the catalog and top-level paths shadow
		// identically. Without this a shadowed unnest projection inside a subquery
		// reads the wrong column (silent-wrong). RFC-142.
		if !col.qualified && col.bare != "" && proj != nil {
			if err := bindBareProjectionColumn(resolver, proj, i, col); err != nil {
				return err
			}
		}
		if col.qualified && proj != nil {
			if err := bindQualifiedProjectionColumn(resolver, proj, sq, i, col); err != nil {
				return err
			}
		}
	}
	return nil
}

// bindProjectionExprValue resolves one computed projection expression into its slot.
func bindProjectionExprValue(resolver *expr.Resolver, proj *logical.LogicalProject, sq *selectQuery, i int) error {
	item, err := sq.projectionItem(resolver, i)
	if err != nil {
		return err
	}
	v, walkErr := item.AsExpression()
	if walkErr != nil {
		if ie := internalWalkError(walkErr); ie != nil {
			return ie
		}
		var corrErr *CorrelatedExistsError
		if errors.As(walkErr, &corrErr) {
			return walkErr
		}
		var missing *semantic.ColumnNotFoundError
		if errors.As(walkErr, &missing) {
			return mapColumnResolveError(walkErr, missing.Reference())
		}
	}
	if walkErr == nil && v != nil {
		if proj.ProjectedValues == nil {
			proj.ProjectedValues = make([]values.Value, len(proj.Projections))
		}
		if i < len(proj.ProjectedValues) {
			proj.ProjectedValues[i] = v
		}
	}
	return nil
}

// bindBareProjectionColumn binds a bare projection column's value into its slot.
func bindBareProjectionColumn(resolver *expr.Resolver, proj *logical.LogicalProject, i int, col projCol) error {
	id := semantic.FromNormalized(col.bare)
	qv, ok, qerr := resolver.ResolveColumnShadowingQualified(semantic.Identifier{}, id)
	if qerr == nil && ok {
		if proj.ProjectedValues == nil {
			proj.ProjectedValues = make([]values.Value, len(proj.Projections))
		}
		if i < len(proj.ProjectedValues) {
			proj.ProjectedValues[i] = qv
		}
	}
	var unresShadow *expr.UnresolvableOrdinalError
	if errors.As(qerr, &unresShadow) {
		// Born-baked (slice 2): the scope bound the name but the
		// source cannot answer a plan-time ordinal — never fall
		// through to the name channel.
		return unresShadow
	}
	// A BARE non-shadowed column resolves through the scope so the
	// projection carries the construction-bound ordinal, by the SAME
	// shape rule as every other binding site (resolveBaked). An
	// unresolvable name or a lazy result keeps the translator's name
	// emission unchanged.
	//
	// This is the twin of the PlanVisitor's bare-projection bind. A
	// multi-source QOV-correlated resolution binds here too:
	// resolveBaked's child-bearing arm admits that shape (RFC-223).
	if proj.ProjectedValues == nil || (i < len(proj.ProjectedValues) && proj.ProjectedValues[i] == nil) {
		rv, rerr := resolveBareProjectionValue(resolver, col.bare)
		if rerr == nil {
			if resolved := resolveProjectionValue(rv); resolved != nil {
				if proj.ProjectedValues == nil {
					proj.ProjectedValues = make([]values.Value, len(proj.Projections))
				}
				if i < len(proj.ProjectedValues) {
					proj.ProjectedValues[i] = resolved
				}
			}
		}
		var unresIdent *expr.UnresolvableOrdinalError
		if errors.As(rerr, &unresIdent) {
			return unresIdent
		}
	}
	return nil
}

// bindQualifiedProjectionColumn binds a qualified projection column's value into its slot.
func bindQualifiedProjectionColumn(resolver *expr.Resolver, proj *logical.LogicalProject, sq *selectQuery, i int, col projCol) error {
	if proj.ProjectedValues == nil {
		proj.ProjectedValues = make([]values.Value, len(proj.Projections))
	}
	if len(sq.joins) > 0 {
		if i < len(proj.ProjectedValues) {
			// A qualified projection over a join
			// emits the resolver's QUANTIFIER-ADDRESSED
			// source-relative baked reference when resolvable (the
			// executor binds the leg window off the merged row's
			// own leg boundaries — rowLegsBinder); a flat dotted
			// "ALIAS.COL" name lookup does not run this path.
			// Twin of the PlanVisitor's qualified-projection bind
			// (incl. the DUPLICATED-bare-leaf qualified output pin).
			cr := colRef{table: col.qualifier, col: col.bare}
			if bv := resolveQualifiedProjectionValuePath(resolver,
				colRefIdentifiers(col.bare, col.qualifier, col.qualified, col.segs)); bv != nil {
				// A qualified projection's structural bake —
				// duplicated qualifiers included (per-attribute
				// resolution addresses one leg by its binding;
				// the display-keyed carve-out this arm once
				// deferred to is retired).
				proj.ProjectedValues[i] = bv
				if bareLeafDuplicated(sq.projItems, i) {
					mintQualifiedDatumKey(proj, i, col)
				}
			} else {
				// Born-baked (slice 3; the dup-alias flat-name
				// carve-out is RETIRED — a duplicated qualifier
				// bakes QOV(binding) per-attribute above, first
				// leg included, since only later duplicates were
				// renamed and QOV(alias) addresses exactly one
				// leg; ambiguous dup reads die 42702 upstream):
				// a validated qualified projection that cannot
				// bake a leg-window ordinal must fail the plan,
				// never mint a lazy name read.
				return &expr.UnresolvableOrdinalError{Field: cr.col, Source: cr.table}
			}
		}
	} else {
		if v, err := resolver.ResolveIdentifierPath(
			colRefIdentifiers(colBareOrName(col), col.qualifier, col.qualified, col.segs),
		); err == nil {
			if i < len(proj.ProjectedValues) {
				proj.ProjectedValues[i] = v
			}
		}
	}
	return nil
}

// rejectUnsupportedOrderByKeys rejects ORDER BY keys holding a scalar subquery or EXISTS.
func rejectUnsupportedOrderByKeys(sq *selectQuery) error {
	for _, ob := range sq.orderBy {
		if ob.rawExpr != nil {
			hasSubquery := false
			walkScalarSubqueries(ob.rawExpr, func(_ antlrgen.IQueryContext) {
				hasSubquery = true
			})
			if hasSubquery {
				return api.NewError(api.ErrCodeUnsupportedSort,
					"ORDER BY with scalar subquery is not supported")
			}
			// RFC-141 R4: EXISTS in an ORDER BY key is NOT a
			// directly-handled position. The sort-key resolver carries no
			// SubqueryPlanner, so the EXISTS would fail to resolve, the key would
			// keep its raw text form, and the existential would never be
			// evaluated → a silent WRONG ORDERING (all rows tie on a constant).
			// Reject cleanly rather than mis-order (mirrors the scalar-subquery
			// rejection above).
			hasExists, guardErr := containsExistsAtom(ob.rawExpr)
			if guardErr != nil {
				return guardErr
			}
			if hasExists {
				return api.NewError(api.ErrCodeUnsupportedQuery,
					"EXISTS in an ORDER BY clause is not yet supported")
			}
		}
	}
	return nil
}

// orderByWalkFailure is the error to return for a failed ORDER BY validation
// walk: the walk error mapped to its SQLSTATE (mapPredicateWalkError), as the
// sort-key stage maps the same walk. A declined expression shape, or an error
// with no mapping, is left to the sort-key stage, which resolves the key itself
// or rejects it with its own code, as before; a raw Go error is never returned.
func orderByWalkFailure(walkErr error) error {
	var shapeErr *expr.UnsupportedExpressionShapeError
	if errors.As(walkErr, &shapeErr) {
		return nil
	}
	if mapped := mapPredicateWalkError(walkErr); mapped != nil {
		return mapped
	}
	return nil
}

// validateOrderByReferences resolves each ORDER BY key through the clause resolver.
func validateOrderByReferences(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	if resolver := aggregateClauseResolver(resolver, sq, md); resolver != nil {
		for _, ob := range sq.orderBy {
			// Java resolves visible output aliases before consulting source scope,
			// including when the source has zero or one column with that name.
			if bare, matches := orderByOutputAliasBinding(ob.rawExpr, sq, resolver); bare && matches > 0 {
				if matches > 1 {
					name, _, _, _ := splitColumnRef(ob.rawExpr)
					return api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous alias %s", name)
				}
				continue
			}
			if ob.rawExpr != nil {
				if _, walkErr := walkExpression(resolver, ob.rawExpr); walkErr != nil {
					if ie := internalWalkError(walkErr); ie != nil {
						return ie
					}
					var ambigErr *semantic.AmbiguousColumnError
					if errors.As(walkErr, &ambigErr) {
						// Java's exact text, from the reference as written (M5).
						return api.NewErrorf(api.ErrCodeAmbiguousColumn,
							"Ambiguous reference %s", ambigErr.Reference())
					}
					var srcNotFound *semantic.SourceNotFoundError
					if errors.As(walkErr, &srcNotFound) {
						return unknownSourceError(srcNotFound)
					}
					var notFoundErr *semantic.ColumnNotFoundError
					if errors.As(walkErr, &notFoundErr) {
						// The ORDER BY rawExpr may reference a GROUP BY
						// alias (`ORDER BY z` where `GROUP BY x.col1 AS
						// z`). classifySelectElements rewrites ob.colName
						// to the underlying column, so colName now differs
						// from the rawExpr text. Try resolving the
						// rewritten colName through the scope; if it
						// resolves, the reference is valid.
						if ob.bare != "" {
							if resolveColumnRefStructural(resolver, ob.bare, ob.qualifier, ob.qualified, ob.segs) == nil {
								continue
							}
						} else if ob.colName != "" && resolveColumnName(resolver, ob.colName) == nil {
							continue
						}
						return api.NewErrorf(api.ErrCodeUndefinedColumn,
							"Attempting to query non existing column %s", ob.colName)
					}
					if err := orderByWalkFailure(walkErr); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// validateGroupByColumnRefs resolves each plain GROUP BY column through the clause resolver.
func validateGroupByColumnRefs(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	if resolver := aggregateClauseResolver(resolver, sq, md); resolver != nil {
		for _, gb := range sq.groupBy {
			if gb.expr != nil || gb.bound != nil {
				continue
			}
			if gb.bare != "" {
				if err := resolveColumnRefStructural(resolver, gb.bare, gb.qualifier, gb.qualified, gb.segs); err != nil {
					return err
				}
			} else if err := resolveColumnName(resolver, gb.display); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateAggregateArgRefs resolves each plain aggregate argument through the select-list resolvers.
func validateAggregateArgRefs(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	for _, resolver := range selectListResolvers(resolver, sq, md) {
		for _, ac := range sq.aggCols {
			if ac.aggArg != "" && ac.aggExpr == nil {
				if ac.aggArgBare != "" {
					if err := resolveColumnRefStructural(resolver, ac.aggArgBare, ac.aggArgQualifier, ac.aggArgQualified, ac.aggArgSegs); err != nil {
						return err
					}
				} else if err := resolveColumnName(resolver, ac.aggArg); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// validateAggregateGroupColRereads validates SELECT-list group-column re-reads through the scope.
func validateAggregateGroupColRereads(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	for _, resolver := range selectListResolvers(resolver, sq, md) {
		exprKeyDisplays := map[string]bool{}
		for _, gn := range sq.groupBy {
			if gn.expr != nil {
				exprKeyDisplays[gn.display] = true
			}
		}
		for _, ac := range sq.aggCols {
			if ac.groupCol == "" || ac.groupColBare == "" || ac.groupColValue != nil || exprKeyDisplays[ac.groupCol] {
				continue
			}
			if err := resolveColumnRefStructural(resolver, ac.groupColBare, ac.groupColQualifier, ac.groupColQualified, ac.groupColSegs); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateProjectionExprWalks detects overflow numeric literals and correlated-subquery
// rejections in projection expressions.
func validateProjectionExprWalks(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	return validateProjectionItems(selectListResolvers(resolver, sq, md), sq, false)
}

// validateProjectionItems walks the select list's expressions with each resolver
// as projections, and ends in the first fault a walk's failure is (projectionWalkFault).
// A list with no expression is not located.
func validateProjectionItems(resolvers []*expr.Resolver, sq *selectQuery, nestedExists bool) error {
	if len(resolvers) == 0 {
		return nil
	}
	walker, keys, err := sq.itemKeys(sq.projectionExprs(len(sq.projItems)))
	if err != nil {
		return err
	}
	for _, resolver := range resolvers {
		err := lower.Projection(walker, resolver, keys, func(_ int, item lower.Item) error {
			if !item.Present() {
				return nil
			}
			if _, walkErr := item.AsProjection(); walkErr != nil {
				return projectionWalkFault(walkErr, nestedExists)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// projectionWalkFault is the error a failed walk of a select item ends the validation
// in, nil when the walk's failure is left to the build. A NESTED EXISTS in an item
// is not foldable, and is rejected where nestedExists says so (RFC-141 R4).
func projectionWalkFault(walkErr error, nestedExists bool) error {
	if ie := internalWalkError(walkErr); ie != nil {
		return ie
	}
	var nfe *recordlayer.NumberFormatError
	if errors.As(walkErr, &nfe) {
		return walkErr
	}
	var binErr *expr.InvalidBinaryLiteralError
	if errors.As(walkErr, &binErr) {
		return api.NewError(api.ErrCodeInvalidBinaryRepresentation, binErr.Error())
	}
	var corrErr *CorrelatedExistsError
	if errors.As(walkErr, &corrErr) {
		// Consistent SQLSTATE with the WHERE-EXISTS path (genuine
		// resolution failure → 42703/42702; Unsupported decline → 0A000).
		if mapped := mapPredicateWalkError(walkErr); mapped != nil {
			return mapped
		}
		return api.NewError(api.ErrCodeUnsupportedOperation, corrErr.Error())
	}
	var nested *expr.NestedExistsProjectionError
	if nestedExists && errors.As(walkErr, &nested) {
		return api.NewError(api.ErrCodeUnsupportedQuery, nested.Error())
	}
	return nil
}

// newPostBuildExistsPlanner builds the unified SubqueryPlanner (nil without metadata).
func newPostBuildExistsPlanner(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, resolver *expr.Resolver, queryCTEScopes map[string]semantic.ScopeSource, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource, cteProducers []logical.CTERegistry) *existsSubqueryPlanner {
	var existsPlanner *existsSubqueryPlanner
	if md != nil {
		var bodies logical.CTERegistry
		if len(cteProducers) > 0 {
			bodies = cteProducers[0]
		}
		existsPlanner = &existsSubqueryPlanner{
			bindings:     sq.bindings,
			md:           md,
			templateName: templateName,
			outerScope:   resolverScope(resolver),
			outerScopes:  buildOuterScopeSources(sq, md, templateName, queryCTEScopes),
			cteScopes:    cteScopes,
			cteOnScopes:  cteOnScopes,
			cteProducers: bodies,
		}
	}
	return existsPlanner
}

// attachProjectionScalarSubqueries moves the planner's projection scalar subqueries onto the LogicalProject.
func attachProjectionScalarSubqueries(op logical.LogicalOperator, existsPlanner *existsSubqueryPlanner) {
	if existsPlanner != nil && len(existsPlanner.scalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.ScalarSubqueries = existsPlanner.scalarSubqueries
		}
		existsPlanner.scalarSubqueries = nil
	}
	if existsPlanner != nil && len(existsPlanner.correlatedScalarSubqueries) > 0 {
		if proj := findProjection(op); proj != nil {
			proj.CorrelatedScalarSubqueries = existsPlanner.correlatedScalarSubqueries
		}
		existsPlanner.correlatedScalarSubqueries = nil
	}
}

// attachProjectedExistsFilter synthesizes the filter holding projected-EXISTS subqueries.
func attachProjectedExistsFilter(op logical.LogicalOperator, sq *selectQuery, existsPlanner *existsSubqueryPlanner) logical.LogicalOperator {
	// RFC-141 Phase 2 (projected EXISTS, the hidden-blocker step): a projected
	// ExistsValue carries an existential alias but, unlike a WHERE-EXISTS, it is
	// not collected into the existential-subquery list the translator reads to
	// attach the NamedExistentialQuantifier. upgradeProjectionValues already ran
	// BuildExists for projected EXISTS (populating existsPlanner.subqueries via
	// the walk's walkExistsValue). When there is no WHERE clause to carry them,
	// synthesize a LogicalFilter (nil predicate) above the scan to hold the
	// projected-EXISTS subqueries so the translator attaches the existential
	// quantifier and builds the FlatMap; the existential boolean is then computed
	// by the projection's ExistsValue inside the SelectExpression's result value.
	if sq.whereExpr == nil && existsPlanner != nil && len(existsPlanner.subqueries) > 0 &&
		projectionHasExistsValue(op) {
		op = attachOrSynthesizeExistsFilter(op, existsPlanner.subqueries)
		existsPlanner.subqueries = nil
		// Fall through to QUALIFY handling below (the synthesized filter and a
		// QUALIFY predicate are independent).
	}
	return op
}

// attachPostBuildWherePredicate installs the WHERE (and QUALIFY) predicate on the plan.
func attachPostBuildWherePredicate(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource, resolver *expr.Resolver, existsPlanner *existsSubqueryPlanner) (logical.LogicalOperator, error) {
	if sq.whereExpr == nil {
		return attachQualifyOnlyFilter(op, sq, md, templateName, queryCTEScopes)
	}

	// RFC-141 R4: this select-build path (used for SUBQUERIES — scalar /
	// EXISTS / derived-table inner plans built via buildLogicalPlanForQueryWith*)
	// is a SECOND WHERE-build path, distinct from the PlanVisitor's
	// visitSelectQuery (which carries the same guard). An EXISTS buried in a SCALAR
	// expression in this subquery's WHERE (`(SELECT MAX(id) FROM t2 WHERE CASE WHEN
	// EXISTS(...) THEN 1 ELSE 0 END = 1)`) lowers to a constant-false Value with no
	// existential quantifier driving it — a silent wrong result for the subquery.
	// Detect it structurally and reject cleanly here too, so a nested subquery
	// behaves identically whether it runs standalone or embedded in an outer query
	// (the boundary stop makes the OUTER detector NOT pre-empt this — the
	// subquery owns its own clause; this guard is where that ownership is enforced).
	walker, key, err := sq.whereKey()
	if err != nil {
		return nil, err
	}
	if expr.WhereExistsInScalarPositionAST(key.Expr) {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"EXISTS nested in a scalar expression is not yet supported")
	}

	preWalkPred, err := preWalkWherePredicate(walker, key, resolver, existsPlanner)
	if err != nil {
		return nil, err
	}

	// When the pre-walk produced a subquery-bearing predicate (EXISTS
	// or scalar), use it directly. The buildWherePredicate functions
	// build their own resolvers without a SubqueryPlanner — they'd
	// decline these shapes and fall back to text, losing the plans.
	hasSubqueries := existsPlanner != nil &&
		(len(existsPlanner.subqueries) > 0 ||
			len(existsPlanner.scalarSubqueries) > 0 ||
			len(existsPlanner.correlatedScalarSubqueries) > 0)
	if hasSubqueries && preWalkPred != nil {
		return installSubqueryWherePredicate(op, sq, md, templateName, queryCTEScopes, existsPlanner, preWalkPred)
	}

	if preWalkPred != nil {
		return installPreWalkedWherePredicate(op, sq, md, templateName, queryCTEScopes, preWalkPred)
	}

	return installFallbackWherePredicate(op, sq, md, templateName, queryCTEScopes)
}

// attachQualifyOnlyFilter attaches the QUALIFY predicate when the query has no WHERE.
func attachQualifyOnlyFilter(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	// No WHERE, but a QUALIFY filter (the vector K-NN ROW_NUMBER() <= K
	// predicate) must still be attached — synthesize a LogicalFilter above
	// the scan rather than dropping it (an unpartitioned KNN query has no
	// WHERE, so no filter was built upstream).
	qualPred, qErr := buildQualifyPredicate(md, templateName, sq, queryCTEScopes)
	if qErr != nil {
		return nil, qErr
	}
	if qualPred != nil {
		op = attachOrSynthesizeFilter(op, qualPred)
		op = wrapGlobalRankVectorLimit(op, qualPred)
	}
	return op, nil
}

// preWalkWherePredicate walks the WHERE through the resolver (and the SubqueryPlanner).
func preWalkWherePredicate(walker astWalker, key lower.Key, resolver *expr.Resolver, existsPlanner *existsSubqueryPlanner) (predicates.QueryPredicate, error) {
	// Walk WHERE expression through the resolver to catch ambiguous/
	// undefined column references before the predicate builder. The
	// predicate builder swallows errors into text fallback — this
	// check ensures semantic errors surface with correct SQLSTATE.
	//
	// When the walk succeeds AND the SubqueryPlanner collected EXISTS
	// subqueries, use the pre-walk predicate directly — the
	// buildWherePredicate functions don't have a SubqueryPlanner and
	// would decline the EXISTS shape, falling back to text.
	var preWalkPred predicates.QueryPredicate
	if resolver != nil && key.Expr != nil {
		walked, walkErr := walkSubqueryClause(resolver, existsPlanner, lower.WhereWalk(walker, resolver, key))
		if walkErr != nil {
			// Classify the failure with its correct SQLSTATE (shared with the
			// JOIN-ON path). A bare ColumnNotFoundError maps to
			// ErrCodeUndefinedColumn so a correlated subquery's BuildExists falls
			// back to buildCorrelatedExists with its richer outer scope (RFC-142
			// P2c); a structured *api.Error from a nested subquery build (e.g.
			// RFC-141 R4's buried-scalar-EXISTS rejection) surfaces VERBATIM rather
			// than degrading to the text-fallback builder below (which would mask the
			// precise reason). An UNrecognized error falls through to that text
			// fallback, preserving the historical WHERE behavior.
			if apiErr := mapPredicateWalkError(walkErr); apiErr != nil {
				return nil, apiErr
			}
		} else {
			preWalkPred = walked
		}
	}
	return preWalkPred, nil
}

// installSubqueryWherePredicate installs a subquery-bearing pre-walked predicate and its subqueries.
func installSubqueryWherePredicate(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource, existsPlanner *existsSubqueryPlanner, preWalkPred predicates.QueryPredicate) (logical.LogicalOperator, error) {
	pred := preWalkPred

	combined, qErr := combineQualifyPred(md, templateName, sq, queryCTEScopes, pred)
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

// installPreWalkedWherePredicate installs a pre-walked predicate that carries no subqueries.
func installPreWalkedWherePredicate(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource, preWalkPred predicates.QueryPredicate) (logical.LogicalOperator, error) {
	// The resolved predicate owns the query-local source identities even
	// without subqueries. Rebuilding it from SQL aliases loses those IDs.
	pred := preWalkPred
	combined, qErr := combineQualifyPred(md, templateName, sq, queryCTEScopes, pred)
	if qErr != nil {
		return nil, qErr
	}
	if installErr := installFirstWherePredicate(op, combined); installErr != nil {
		return nil, installErr
	}
	op = wrapGlobalRankVectorLimit(op, combined)
	return op, nil
}

// installFallbackWherePredicate builds the WHERE predicate through the text-fallback builders.
func installFallbackWherePredicate(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, queryCTEScopes map[string]semantic.ScopeSource) (logical.LogicalOperator, error) {
	var pred predicates.QueryPredicate
	var ok bool
	if queryCTEScopes != nil && len(sq.joins) == 0 {
		if src, found := queryCTEScopes[unicode15.ToUpperString(sq.tableName)]; found && src.Table != nil {
			// A TOMBSTONE entry (nil Table: declared CTE, schema underivable)
			// must not reach scope construction — ResolveColumn nil-derefs.
			var err error
			if pred, ok, err = buildWherePredicateFromCTEScope(src, sq.tableAlias, sq, md); err != nil {
				return nil, err
			}
		}
	}
	if !ok && queryCTEScopes != nil && len(sq.joins) > 0 {
		var err error
		if pred, ok, err = buildWherePredicateForJoinsWithCTEScopes(md, templateName, sq, queryCTEScopes); err != nil {
			return nil, err
		}
	}
	if !ok {
		var err error
		if pred, ok, err = buildWherePredicate(md, templateName, sq); err != nil {
			return nil, err
		}
	}
	// QUALIFY (vector K-NN ROW_NUMBER() filter) is AND-combined with the WHERE
	// predicate onto the same LogicalFilter — upgradeFirstFilter replaces, so
	// both must be attached together.
	qualPred, qErr := buildQualifyPredicate(md, templateName, sq, queryCTEScopes)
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
	op = wrapGlobalRankVectorLimit(op, pred)
	return op, nil
}

// validateSelectClauseReferences validates the ORDER BY, GROUP BY, aggregate and
// projection references of the block in Java's diagnostic order.
func validateSelectClauseReferences(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) error {
	// ORDER BY: Java's ExpressionVisitor.visitOrderByExpression walks each
	// ORDER BY expression through the expression visitor. Do the same —
	// the resolver detects ambiguous/undefined column references.

	if err := rejectUnsupportedOrderByKeys(sq); err != nil {
		return err
	}
	if err := validateOrderByReferences(resolver, sq, md); err != nil {
		return err
	}
	if err := validateGroupByColumnRefs(resolver, sq, md); err != nil {
		return err
	}
	if err := validateAggregateArgRefs(resolver, sq, md); err != nil {
		return err
	}

	// (5b) Validate SELECT-list group-column re-reads through the scope: a
	// BARE re-read that is ambiguous across sources (GROUP BY po.id, pi.id
	// re-read as `id`) is 42702 (Java AMBIGUOUS_COLUMN) — the aggregate
	// output-name table matches keys qualifier-stripped, so an unvalidated
	// bare re-read would silently bind ONE leg's key last-wins.
	// Expression-redirected entries (groupCol = the GROUP BY expression's
	// display) carry no column reference and are skipped.
	if err := validateAggregateGroupColRereads(resolver, sq, md); err != nil {
		return err
	}

	if err := checkGrouping(sq, md, resolver); err != nil {
		return err
	}

	// Detect overflow numeric literals and correlated-subquery rejections
	// in projection expressions.
	if err := validateProjectionExprWalks(resolver, sq, md); err != nil {
		return err
	}
	return nil
}
