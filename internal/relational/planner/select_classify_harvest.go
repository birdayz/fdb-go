// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fmt"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// SQL §7.10 GR1: when a SELECT list contains aggregates, every
// non-aggregate column reference must appear in GROUP BY. With no
// GROUP BY at all, the query is implicitly one group and bare
// column references violate the rule. Java errors 42803. Matches
// Java's groupby-tests.yamsql 42803 pattern extended to the
// no-GROUP-BY-at-all variant.
//
// The SELECT loop silently reclassifies a bare-column element as
// `aggSelectCol{groupCol: ...}` when aggregates are in the list —
// checking projItems alone misses those. Walk cls.aggCols for entries
// that are neither aggregates nor outExprs (bare group column
// references) and for outExprs that reference columns: both are GR1
// violations when there's no GROUP BY.
func (st *selectClassifier) checkAggregatesNeedGroupBy() error {
	cls := st.cls
	hasAggregates := cls.countStar
	for _, ac := range cls.aggCols {
		if ac.aggFunc != "" {
			hasAggregates = true
			break
		}
	}
	if hasAggregates && len(cls.groupBy) == 0 {
		for _, ac := range cls.aggCols {
			if ac.aggFunc != "" {
				continue // aggregate — fine
			}
			if ac.outExpr != nil {
				// Expression entries are fine if they either have no
				// column references (constants) or wrap aggregates (the
				// column refs are inside a SUM/MAX/... call). An outExpr
				// that references columns but contains no aggregates is a
				// bare-column expression (e.g. `v + 1`) and violates GR1.
				node, src, err := st.nodeOf(ac.outExpr)
				if err != nil {
					return err
				}
				if !exprReferencesColumnAST(node) {
					continue
				}
				if len(src.harvestAggregatesAST(node)) > 0 {
					continue
				}
			}
			// Bare column reference or column-referencing expression
			// without any aggregate — GR1 violation.
			offender := ac.groupCol
			if offender == "" {
				offender = ac.outName
			}
			return ungroupedColumnError(offender)
		}
	}
	return nil
}

// ungroupedColumnError is the 42803 of a column written outside an aggregate in a
// block that is one group.
func ungroupedColumnError(column string) error {
	return api.NewErrorf(api.ErrCodeGroupingError,
		"column %q must appear in the GROUP BY clause or be used in an aggregate function", column)
}

func (cls *selectClassification) applyHavingAndQualify(simpleTable *antlrgen.SimpleTableContext) {
	// Parse HAVING clause (only meaningful with GROUP BY).
	havingCtx := simpleTable.HavingClause()
	if havingCtx != nil {
		cls.havingExpr = havingCtx.GetHavingExpr()
	}
	// QUALIFY joins WHERE in a plain block but HAVING in an aggregated one,
	// filtering the aggregate's output rows (Java QueryVisitor.visitSimpleTable
	// conjoins it with whichever filter the select carries).
	if cls.qualifyExpr != nil && (cls.countStar || len(cls.aggCols) > 0 || len(cls.groupBy) > 0) {
		if cls.havingExpr == nil {
			cls.havingExpr = cls.qualifyExpr
			cls.havingIsQualify = true
		} else {
			cls.qualifyAfterAggregate = cls.qualifyExpr
		}
		cls.qualifyExpr = nil
	}
}

// Redirect aggCols groupCol entries that came from a SELECT-list
// expression (`v/10 AS bucket`) to point at the matching GROUP BY
// expression text, so the proto path's groupExprByName check fires
// and skips the FD lookup. Walks selectItemsSnapshot to find the
// original projExpr for each groupCol entry; matches against
// cls.groupBy[] by source text. Idempotent — runs once after both
// SELECT-list reclassification (if any) and GROUP BY parsing.
func (st *selectClassifier) redirectGroupColsToGroupByExprs() error {
	cls := st.cls
	if len(cls.aggCols) > 0 && len(cls.groupBy) > 0 && len(st.selectItemsSnapshot) > 0 {
		for ai, ac := range cls.aggCols {
			if ac.groupCol == "" {
				continue
			}
			// Look up the original projExpr by alias / position in the snapshot.
			var origExpr antlrgen.IExpressionContext
			for _, snap := range st.selectItemsSnapshot {
				if snap.alias != ac.groupCol {
					continue
				}
				origExpr = snap.expr
				break
			}
			if origExpr == nil {
				continue
			}
			projText, err := st.textOf(origExpr)
			if err != nil {
				return err
			}
			for _, gn := range cls.groupBy {
				if gn.expr != nil && projText == gn.display {
					cls.aggCols[ai].groupCol = gn.display
					cls.aggCols[ai].groupColBare = gn.display
					break
				}
			}
		}
	}
	return nil
}

// Post-GROUP-BY: when a SELECT-list outExpr (an expression that
// references columns but contains no aggregates) was routed to
// outExpr by the SELECT-loop classification but its text matches a
// GROUP BY entry exactly, switch back to a groupCol reference so
// the groupExprByName mechanism evaluates it once per group from
// gs.groupVals. Without this, expression-shaped GROUP BY keys
// (e.g. SELECT CASE WHEN amt<200 THEN 'low' ELSE 'high' END FROM t
// GROUP BY CASE WHEN amt<200 THEN 'low' ELSE 'high' END) would try
// to evaluate the expression against a per-row map at outExpr emit
// time — and the underlying column ('amt') is not in the rowMap
// because GROUP BY summarized the rows. Symmetric with the alias
// redirect just above.
func (st *selectClassifier) routeOutExprsToGroupKeys() error {
	cls := st.cls
	if len(cls.aggCols) > 0 && len(cls.groupBy) > 0 {
		for ai, ac := range cls.aggCols {
			if ac.outExpr == nil || ac.aggFunc != "" {
				continue
			}
			outExprText, err := st.textOf(ac.outExpr)
			if err != nil {
				return err
			}
			for _, gn := range cls.groupBy {
				if gn.expr != nil && outExprText == gn.display {
					cls.aggCols[ai].outExpr = nil
					cls.aggCols[ai].selectExprHasAggregate = false
					cls.aggCols[ai].groupCol = gn.display
					cls.aggCols[ai].groupColBare = gn.display
					break
				}
			}
		}
	}
	return nil
}

// countStar fast path assumes a single synthetic row. With GROUP BY
// present we need a per-group COUNT(*), so demote to aggCols. The
// alias (if any) propagates so `SELECT COUNT(*) AS n FROM t GROUP BY g`
// emits the column as `n`. The visible aggCol is the complete public-output
// contract: buildSelectShell records its native aggregate ordinal and builds
// the one reshaping projection. Synthesizing a projItems entry here
// would add a second, ordinary projection without aggregate ordinals and
// sever that exact slot contract (notably inside a UNION-derived table).
func (cls *selectClassification) demoteCountStarForGroupBy() {
	if cls.countStar && len(cls.groupBy) > 0 {
		cls.countStar = false
		outName := "COUNT(*)"
		if cls.countStarAlias != "" {
			outName = cls.countStarAlias
		}
		cls.aggCols = append(cls.aggCols, aggSelectCol{outName: outName, outputAliased: cls.countStarAlias != "", selectOrdinal: 1, aggFunc: "COUNT", visible: true})
	}
}

// Go extension: Java's fdb-relational 4.11.1.0 does not support ORDER BY on
// aggregate expressions (e.g. ORDER BY SUM(v)); its planner never reaches this path.
//
// Harvest aggregates referenced in HAVING and ORDER BY that aren't
// already in aggCols. Otherwise queries like
//
//	SELECT grp FROM t GROUP BY grp HAVING SUM(v) > 0
//	SELECT grp FROM t GROUP BY grp ORDER BY SUM(v) DESC
//
// have aggCols == nil -> the executor never runs the aggregate pipeline
// -> GROUP BY is silently ignored. The HAVING / ORDER BY resolver already
// looks up aggregates by their reconstructed output name ("COUNT(*)",
// "SUM(v)"), so matching aggCols entries make the evaluation round-trip.
// If projItems still holds plain columns at this point, reclassify them
// as group-by references in aggCols (mirror of the SELECT-list-aggregate
// path's existing reclassification).
func (st *selectClassifier) harvestHavingOrderByAggregates() error {
	cls := st.cls
	harvestExprs := cls.harvestExpressions()
	if len(harvestExprs) > 0 {
		newAggs, err := st.harvestNewAggregates(harvestExprs)
		if err != nil {
			return err
		}
		if newAggs, err = st.appendOrderByWrapperAggregates(newAggs); err != nil {
			return err
		}
		if len(newAggs) > 0 {
			if err := st.demoteProjColsForHarvest(); err != nil {
				return err
			}
			cls.aggCols = append(cls.aggCols, newAggs...)
		}
	}
	return nil
}

func (cls *selectClassification) harvestExpressions() []antlrgen.IExpressionContext {
	var harvestExprs []antlrgen.IExpressionContext
	if cls.havingExpr != nil {
		harvestExprs = append(harvestExprs, cls.havingExpr)
	}
	for _, ob := range cls.orderBy {
		if ob.rawExpr != nil {
			harvestExprs = append(harvestExprs, ob.rawExpr)
		}
	}
	return harvestExprs
}

func (st *selectClassifier) harvestNewAggregates(harvestExprs []antlrgen.IExpressionContext) ([]aggSelectCol, error) {
	cls := st.cls
	existing := make(map[string]struct{}, len(cls.aggCols))
	for _, ac := range cls.aggCols {
		existing[ac.outName] = struct{}{}
	}
	var newAggs []aggSelectCol
	for _, hexpr := range harvestExprs {
		node, src, err := st.nodeOf(hexpr)
		if err != nil {
			return nil, err
		}
		if hasNestedAggregateAST(node) {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation,
				"unsupported nested aggregate(s)")
		}
		var ec *elementCtxs
		for _, h := range src.harvestAggregatesAST(node) {
			if _, ok := existing[h.outName]; ok {
				continue
			}
			existing[h.outName] = struct{}{}
			if ec == nil {
				ec = ctxsOfTree(astStateOf(hexpr), hexpr)
			}
			ac, err := aggColOfCall(ec, h)
			if err != nil {
				return nil, err
			}
			// ac.visible stays false — not in user's SELECT list.
			newAggs = append(newAggs, ac)
		}
	}
	return newAggs, nil
}

func (st *selectClassifier) appendOrderByWrapperAggregates(newAggs []aggSelectCol) ([]aggSelectCol, error) {
	cls := st.cls
	// ORDER BY items that wrap aggregates in an expression (e.g.
	// `ORDER BY SUM(v) * 2`) get their own non-visible outExpr
	// aggCols entry. The proto sort path can then look up the entry
	// via colIdx and find a per-group value evaluated from the
	// wrapping expression. Inner aggregates were harvested above so
	// the rowMap at outExpr eval time has them available. Clear
	// colName so the Value-based sort resolver picks up rawExpr.
	obAggIdx := 0
	for obIdx, ob := range cls.orderBy {
		if ob.expr == nil {
			continue
		}
		wraps, err := st.hasAggregate(ob.expr)
		if err != nil {
			return nil, err
		}
		if !wraps {
			continue
		}
		outName := ""
		if obAggIdx > 0 {
			outName = fmt.Sprintf("__ob_agg_%d__", obAggIdx)
		}
		newAggs = append(newAggs, aggSelectCol{
			outExpr: ob.expr,
			outName: outName,
		})
		cls.orderBy[obIdx].colName = outName
		// Synthetic aggregate output name — not a source column
		// reference; clear the segments so validation never resolves
		// it against the FROM scope.
		cls.orderBy[obIdx].bare = ""
		cls.orderBy[obIdx].qualifier = ""
		cls.orderBy[obIdx].qualified = false
		cls.orderBy[obIdx].expr = nil
		obAggIdx++
	}
	return newAggs, nil
}

func (st *selectClassifier) demoteProjColsForHarvest() error {
	cls := st.cls
	if len(cls.aggCols) == 0 && len(st.projItems) > 0 {
		// No SELECT-list aggregates yet; demote the plain projItems
		// to group-by references so the aggregate pipeline knows
		// how to surface them in each output row. When the projExpr
		// matches a GROUP BY expression by text (e.g. `SELECT v/10
		// AS bucket ... GROUP BY v/10`), point groupCol at the
		// matching groupBy[] string so the proto path's
		// groupExprByName check fires and skips the FD lookup.
		prepended := make([]aggSelectCol, 0, len(st.projItems)+len(cls.aggCols))
		for _, item := range st.projItems {
			c := item.col
			out := item.alias
			if out == "" {
				out = c.name
			}
			gc := c.name
			gcBare := colBareOrName(c)
			inheritedName := gcBare
			gcQual, gcQualified := c.qualifier, c.qualified
			gcSegs := c.segs
			if item.expr != nil {
				inheritedName = ""
				projText, err := st.textOf(item.expr)
				if err != nil {
					return err
				}
				matched := false
				for _, gn := range cls.groupBy {
					if gn.expr != nil && projText == gn.display {
						gc = gn.display
						gcBare = gn.display
						gcQual, gcQualified, gcSegs = "", false, nil
						matched = true
						break
					}
				}
				if !matched {
					// A constant or another expression is evaluated over the
					// aggregated row, as at the SELECT-list and GROUP BY sites.
					prepended = append(prepended, aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: item.expr, outputAliased: item.alias != "", visible: true})
					continue
				}
			}
			prepended = append(prepended, aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: gc, groupColValue: c.bound, outputInheritedName: inheritedName, groupColBare: gcBare, groupColQualifier: gcQual, groupColQualified: gcQualified, groupColSegs: gcSegs, outputAliased: item.alias != "", visible: true})
		}
		cls.aggCols = append(prepended, cls.aggCols...)
		cls.projItems = nil
	}
	return nil
}
