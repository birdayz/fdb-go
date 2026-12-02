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
	recordlayer "fdb.dev/pkg/recordlayer"
)

// validateSimpleTableColumns runs the ORDER BY, GROUP BY / aggregate and
// grouping / projection-expression validations in diagnostic order.
func validateSimpleTableColumns(env blockEnv, sq *selectQuery, resolver *expr.Resolver) error {
	if err := validateOrderByColumns(env, sq, resolver); err != nil {
		return err
	}
	if err := validateGroupAndAggregateColumns(env, sq, resolver); err != nil {
		return err
	}
	return validateGroupingAndProjectionExprs(env, sq, resolver)
}

// (3) Validate ORDER BY columns (ambiguous/undefined, scalar subquery rejection).
func validateOrderByColumns(env blockEnv, sq *selectQuery, resolver *expr.Resolver) error {
	if err := rejectUnsupportedOrderByKeys(sq); err != nil {
		return err
	}
	resolver = aggregateClauseResolver(resolver, sq, env.md)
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
func validateGroupAndAggregateColumns(env blockEnv, sq *selectQuery, resolver *expr.Resolver) error {
	if resolver := aggregateClauseResolver(resolver, sq, env.md); resolver != nil {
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
	for _, resolver := range selectListResolvers(resolver, sq, env.md) {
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
	for _, resolver := range selectListResolvers(resolver, sq, env.md) {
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
func validateGroupingAndProjectionExprs(env blockEnv, sq *selectQuery, resolver *expr.Resolver) error {
	if err := checkGrouping(sq, env.md, resolver); err != nil {
		return err
	}

	// (7) Detect overflow numeric literals and correlated-subquery
	// rejections in projection expressions, and a NESTED EXISTS in an item.
	return validateProjectionItems(selectListResolvers(resolver, sq, env.md), sq, !env.quirks.nestedExistsLate)
}

// rejectUnsupportedOrderByKeys rejects ORDER BY keys holding a scalar subquery or EXISTS.
func rejectUnsupportedOrderByKeys(sq *selectQuery) error {
	_, keys, err := sq.orderByKeys(sq.orderBy)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if key.Expr == nil {
			continue
		}
		if err := orderByKeyRefusal(key.Expr); err != nil {
			return err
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
