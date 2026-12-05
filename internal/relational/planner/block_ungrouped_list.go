// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java), Copyright 2021-2025 Apple Inc. and the
// FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/relational/query/expr"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// isUngroupedAggregate is whether sq is a block with no GROUP BY whose aggregates all
// belong to its HAVING or ORDER BY (the classifier refuses an aggregate in the list
// beside a column, checkAggregatesNeedGroupBy, and harvests these after that check). It
// is one group: a grouped block with no keys. A block whose list holds an aggregate is
// not one of these; the classifier has judged its list.
func (sq *selectQuery) isUngroupedAggregate() bool {
	if len(sq.groupBy) > 0 || sq.countStar || !hasAggregateColumn(sq.aggCols) {
		return false
	}
	for _, ac := range sq.aggCols {
		if !ac.visible {
			continue
		}
		if ac.aggFunc != "" {
			return false
		}
		if ac.outExpr != nil {
			tapAgg(siteHarvest, ac.outExpr, aggRead{wrapsAggregate: ac.selectExprHasAggregate})
			if ac.selectExprHasAggregate {
				return false
			}
		}
	}
	return true
}

// validateUngroupedProjection is the grouping check (42803) of such a block, in the
// order of its GROUP BY twin's (validateGroupByProjection) with no key to cover
// anything: HAVING, then ORDER BY, then the select list. The QUALIFY has been judged
// before them (validateQualifyOverAggregate). Java does not refuse such a block: it
// drops the HAVING and answers the rows unfiltered (DIVERGENCES.md, "HAVING without
// GROUP BY over a select list without an aggregate").
func validateUngroupedProjection(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	if resolver == nil {
		return nil
	}
	isOuter := outerColumnNameFilter(sq, resolver)
	c := newGroupByProjectionCheck(sq, md)
	c.resolver = resolver
	if err := c.validateHavingCoverage(sq, nil, isOuter); err != nil {
		return err
	}
	if err := c.validateOrderByCoverage(sq, nil, isOuter); err != nil {
		return err
	}
	return checkUngroupedSelectList(sq, resolver)
}

// checkUngroupedSelectList is the grouping rule of the select list of such a block: a
// column it names outside an aggregate (a written-out column, or one a star expands
// to) is not a value of the group, behind the faults the block's FROM, WHERE, ON,
// select-list columns and aggregate operands hold, which are reported first. An
// expression of columns is judged where the aggregate output is bound, and a column of
// an enclosing block is a constant of the group.
func checkUngroupedSelectList(sq *selectQuery, resolver *expr.Resolver) error {
	outer := outerColumnSegsFilter(sq, resolver)
	isOuter := func(segs []string) bool { return outer != nil && len(segs) > 0 && outer(segs) }
	for _, ac := range sq.aggCols {
		if ac.aggFunc != "" || !ac.visible || ac.outExpr != nil || ac.groupCol == "" || isOuter(ac.groupColSegs) {
			continue
		}
		// A column the scope does not resolve (a source that is not there) is the
		// fault of a later step, as it was.
		if ac.groupColValue == nil && resolveColumnRefStructural(resolver, ac.groupColBare, ac.groupColQualifier, ac.groupColQualified, ac.groupColSegs) != nil {
			continue
		}
		return ungroupedColumnError(ac.groupCol)
	}
	// A star the expansion made columns of stays in the list, beside the aggregates.
	for _, item := range sq.projItems {
		if item.isStar() || item.expr != nil || isOuter(item.col.segs) {
			continue
		}
		return ungroupedColumnError(item.col.name)
	}
	if sq.projItems != nil || sq.projQualifier != "" || !writesStar(&sq.selectClassification) {
		return nil
	}
	// A bare star the expansion left as it was: the list is the sources' columns.
	columns, ok := starColumnsFromScope(resolver, "")
	if !ok {
		return nil // the sources' columns are not known: a later step reports the source
	}
	for _, column := range columns {
		if !isOuter(column.segs) {
			return ungroupedColumnError(column.name)
		}
	}
	return nil
}

// starOutputNames are the names of the columns the select list's star contributes to its
// output, which a bare ORDER BY name may be: in the twin with a GROUP BY the classifier
// has expanded the star into the list's columns, each named as it inherits, and an ORDER
// BY name that is one of them is that output column, not a column of the source (nor an
// ambiguous one of a join's). Here the expansion has run later (or left the star as it
// was), so the names are read off it.
func starOutputNames(sq *selectQuery, resolver *expr.Resolver) []string {
	var names []string
	for _, item := range sq.projItems {
		if !item.isStar() && item.expr == nil {
			names = append(names, colBareOrName(item.col))
		}
	}
	if sq.projItems == nil && sq.projQualifier == "" && writesStar(&sq.selectClassification) {
		if columns, ok := starColumnsFromScope(resolver, ""); ok {
			for _, column := range columns {
				names = append(names, colBareOrName(column))
			}
		}
	}
	return names
}

func hasAggregateColumn(aggCols []aggSelectCol) bool {
	for _, ac := range aggCols {
		if ac.aggFunc != "" {
			return true
		}
	}
	return false
}
