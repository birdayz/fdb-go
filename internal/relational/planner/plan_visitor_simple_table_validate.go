// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// validateSimpleTableColumns runs the ORDER BY, GROUP BY / aggregate and
// grouping / projection-expression validations in diagnostic order.
func (v *PlanVisitor) validateSimpleTableColumns(sq *selectQuery, resolver *expr.Resolver) error {
	if err := v.validateOrderByColumns(sq, resolver); err != nil {
		return err
	}
	if err := v.validateGroupAndAggregateColumns(sq, resolver); err != nil {
		return err
	}
	return v.validateGroupingAndProjectionExprs(sq, resolver)
}

// (3) Validate ORDER BY columns (ambiguous/undefined, scalar subquery rejection).
func (v *PlanVisitor) validateOrderByColumns(sq *selectQuery, resolver *expr.Resolver) error {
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
			// SubqueryPlanner, so the EXISTS fails to resolve, the key keeps its
			// raw text form, and the existential is never evaluated → a silent
			// WRONG ORDERING (every row ties on a constant). Reject cleanly rather
			// than mis-order (mirrors the scalar-subquery rejection above).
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
	if resolver := aggregateClauseResolver(resolver, sq, v.md); resolver != nil {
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
						// Java's exact SemanticAnalyzer text — the reference as
						// written, byte-equal in the conformance harness
						// (verified for duplicate AND distinct aliases).
						return api.NewErrorf(api.ErrCodeAmbiguousColumn,
							"Ambiguous reference %s", ambigErr.Reference())
					}
					var srcNotFound *semantic.SourceNotFoundError
					if errors.As(walkErr, &srcNotFound) {
						return unknownSourceError(srcNotFound)
					}
					var notFoundErr *semantic.ColumnNotFoundError
					if errors.As(walkErr, &notFoundErr) {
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

// (4) Validate GROUP BY columns.
func (v *PlanVisitor) validateGroupAndAggregateColumns(sq *selectQuery, resolver *expr.Resolver) error {
	if resolver := aggregateClauseResolver(resolver, sq, v.md); resolver != nil {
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

	// (5) Validate aggregate argument columns.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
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

	// (5b) Validate SELECT-list group-column re-reads through the scope: a
	// BARE re-read that is ambiguous across sources (GROUP BY po.id, pi.id
	// re-read as `id`) is 42702 (Java AMBIGUOUS_COLUMN) — the aggregate
	// output-name table matches keys qualifier-stripped, so an unvalidated
	// bare re-read would silently bind ONE leg's key last-wins.
	// Expression-redirected entries (groupCol = the GROUP BY expression's
	// display) carry no column reference and are skipped.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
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

// (6) Validate GROUP BY projection constraints (42803), the QUALIFY of
// an aggregated block first (42703).
func (v *PlanVisitor) validateGroupingAndProjectionExprs(sq *selectQuery, resolver *expr.Resolver) error {
	if err := validateQualifyOverAggregate(sq, resolver); err != nil {
		return err
	}
	if len(sq.groupBy) > 0 && !sq.countStar {
		if err := validateGroupByProjection(sq, v.md, resolver); err != nil {
			return err
		}
	}

	// (7) Detect overflow numeric literals and correlated-subquery
	// rejections in projection expressions.
	for _, resolver := range selectListResolvers(resolver, sq, v.md) {
		for _, item := range sq.projItems {
			e := item.expr
			if e == nil {
				continue
			}
			if _, walkErr := walkProjection(resolver, e); walkErr != nil {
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
					// Route through the SAME classifier the WHERE-EXISTS path uses so
					// both forms agree on the SQLSTATE: a GENUINE resolution failure in
					// the ON (missing column/source) unwraps to 42703/42702, while only a
					// DELIBERATE Unsupported decline (nested-subquery / OUTER-ON /
					// collision / RIGHT-FULL) reports 0A000. Without this the projected
					// path reported 0A000 for a genuine missing column, diverging from the
					// WHERE-EXISTS path's 42703.
					if mapped := mapPredicateWalkError(walkErr); mapped != nil {
						return mapped
					}
					return api.NewError(api.ErrCodeUnsupportedOperation, corrErr.Error())
				}
				// RFC-141 R4 (P1b): a SELECT item with a NESTED EXISTS is
				// not foldable; reject cleanly (never a silent constant-false / NULL).
				var nestedExists *expr.NestedExistsProjectionError
				if errors.As(walkErr, &nestedExists) {
					return api.NewError(api.ErrCodeUnsupportedQuery, nestedExists.Error())
				}
			}
		}
	}
	return nil
}
