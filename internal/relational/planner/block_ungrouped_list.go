// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java), Copyright 2021-2025 Apple Inc. and the
// FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/relational/query/expr"
)

// checkUngroupedSelectList is the grouping rule (42803) of a block with no GROUP BY
// whose aggregates all belong to its HAVING or ORDER BY: it is one group, so a column
// the select list names outside an aggregate (a written-out column, or one a star
// expands to) is not a value of the group. The classifier refuses the same list when
// an aggregate stands in it (checkAggregatesNeedGroupBy); the aggregates of HAVING and
// ORDER BY are harvested after that check, so it is made here, behind the faults the
// block's FROM, WHERE, ON, select-list columns and aggregate operands hold, which are
// reported first. Java does not refuse such a block: it drops the HAVING and answers the
// rows unfiltered (DIVERGENCES.md, "HAVING without GROUP BY over a select list without an
// aggregate"). An expression of columns is judged where the aggregate output is bound,
// and a column of an enclosing block is a constant of the group.
func checkUngroupedSelectList(sq *selectQuery, resolver *expr.Resolver) error {
	if resolver == nil || len(sq.groupBy) > 0 || sq.countStar || !hasAggregateColumn(sq.aggCols) {
		return nil
	}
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

func hasAggregateColumn(aggCols []aggSelectCol) bool {
	for _, ac := range aggCols {
		if ac.aggFunc != "" {
			return true
		}
	}
	return false
}
