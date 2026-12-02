// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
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
	if err := rejectUnsupportedOrderByKeys(sq); err != nil {
		return err
	}
	resolver = aggregateClauseResolver(resolver, sq, v.md)
	if resolver == nil {
		return nil
	}
	walker, keys, err := sq.orderByKeys(sq.orderBy)
	if err != nil {
		return err
	}
	return lower.OrderBy(walker, resolver, keys, func(i int, item lower.Item) error {
		return validateOrderByKeyColumn(resolver, sq, sq.orderBy[i], keys[i].Expr, item)
	})
}

// validateOrderByKeyColumn resolves the ORDER BY key ob, whose node is key, through
// the clause resolver.
func validateOrderByKeyColumn(resolver *expr.Resolver, sq *selectQuery, ob orderByClause, key ast.Expr, item lower.Item) error {
	// Java resolves visible output aliases before consulting source scope,
	// including when the source has zero or one column with that name.
	if key != nil {
		if bare, matches := orderByOutputAliasBindingAST(key, sq, resolver); bare && matches > 0 {
			if matches > 1 {
				name, _, _, _ := splitColumnRefAST(key)
				return api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous alias %s", name)
			}
			return nil
		}
	}
	if !item.Present() {
		return nil
	}
	_, walkErr := item.AsExpression()
	if walkErr == nil {
		return nil
	}
	if ie := internalWalkError(walkErr); ie != nil {
		return ie
	}
	var ambigErr *semantic.AmbiguousColumnError
	if errors.As(walkErr, &ambigErr) {
		// Java's exact SemanticAnalyzer text — the reference as written,
		// byte-equal in the conformance harness (verified for duplicate AND
		// distinct aliases).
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
				return nil
			}
		} else if ob.colName != "" && resolveColumnName(resolver, ob.colName) == nil {
			return nil
		}
		return api.NewErrorf(api.ErrCodeUndefinedColumn,
			"Attempting to query non existing column %s", ob.colName)
	}
	return orderByWalkFailure(walkErr)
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
	if err := checkGrouping(sq, v.md, resolver); err != nil {
		return err
	}

	// (7) Detect overflow numeric literals and correlated-subquery
	// rejections in projection expressions, and a NESTED EXISTS in an item.
	return validateProjectionItems(selectListResolvers(resolver, sq, v.md), sq, true)
}
