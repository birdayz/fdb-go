package planner

import (
	"fmt"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// The clauses after the SELECT list (GROUP BY, HAVING, QUALIFY, ORDER BY) were classified
// from the parse tree by the functions below. They are kept as they were, as the oracle of
// the binder's classification (select_list_oracle_test.go): every block of the whole binary
// is classified both ways and the two classifications are held to be the same, field by
// field. The steps that read no tree (the star expansion, the alias rewrites) are the
// classification's own and are shared.

// legacyClassifyClauses classifies the clauses after the SELECT list, which st has classified.
func (st *selectClassifier) legacyClassifyClauses(simpleTable *antlrgen.SimpleTableContext) (*selectClassification, error) {
	cls := &selectClassification{
		block:          st.block,
		selectSlots:    st.slots,
		projItems:      st.projItems,
		projQualifier:  st.projQualifier,
		countStar:      st.countStar,
		countStarAlias: st.countStarAlias,
		aggCols:        st.aggCols,
		distinct:       simpleTable.DISTINCT() != nil,
	}
	st.cls = cls

	// Parse QUALIFY clause (window-function filter; carries the vector
	// K-NN ROW_NUMBER() OVER (...) <= K predicate).
	if qc, ok := simpleTable.QualifyClause().(*antlrgen.QualifyClauseContext); ok && qc != nil {
		cls.qualifyExpr = qc.Expression()
	}

	// Parse ORDER BY clause.
	orderByClauseCtx := simpleTable.OrderByClause()
	if orderByClauseCtx != nil {
		if err := st.legacyParseOrderBy(orderByClauseCtx); err != nil {
			return nil, err
		}
	}

	// Go extension: LIMIT / OFFSET accepted (most-requested feature).
	// Java's fdb-relational 4.11.1.0 rejects them. Go applies them via a
	// uniform RecordQueryLimitPlan operator at the LIMIT's pipeline position
	// (RFC-128) — not post-execution.

	// Parse GROUP BY clause. Bare column references go through the
	// columnNameFromExpr fast path (used by the proto-scan field-descriptor
	// and the map-row name lookup); positional references `GROUP BY N`
	// resolve to the Nth SELECT-list output name; anything else is
	// captured as an IExpressionContext evaluated per row at aggregation
	// time.
	groupByCtx := simpleTable.GroupByClause()
	if groupByCtx != nil {
		if err := st.legacyParseGroupBy(groupByCtx); err != nil {
			return nil, err
		}
	}

	if err := st.expandWholeStarForGroupBy(); err != nil {
		return nil, err
	}

	if err := st.groupByWithoutAggregates(); err != nil {
		return nil, err
	}

	if len(cls.groupByAliases) > 0 {
		if err := cls.rewriteGroupByAliases(func(ctx antlrgen.IExpressionContext) (string, error) {
			return aggOperandCanonicalText(ctx), nil
		}); err != nil {
			return nil, err
		}
	}

	if err := cls.legacyCheckAggregatesNeedGroupBy(); err != nil {
		return nil, err
	}

	cls.legacyApplyHavingAndQualify(simpleTable)
	st.legacyRedirectGroupColsToGroupByExprs()
	cls.legacyRouteOutExprsToGroupKeys()
	cls.demoteCountStarForGroupBy()

	if err := st.legacyHarvestHavingOrderByAggregates(); err != nil {
		return nil, err
	}

	return cls, nil
}

// legacyParseOrderBy captures every ORDER BY key into cls.orderBy.
func (st *selectClassifier) legacyParseOrderBy(orderByClauseCtx antlrgen.IOrderByClauseContext) error {
	// Capture all named keys. Duplicate-name validation follows semantic
	// resolution so an ambiguous alias wins over a repeated spelling,
	// matching Java's lookupAlias -> validateOrderByColumns sequence.
	for _, obExpr := range orderByClauseCtx.AllOrderByExpression() {
		if err := st.legacyParseOrderByItem(obExpr); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) legacyParseOrderByItem(obExpr antlrgen.IOrderByExpressionContext) error {
	cls := st.cls
	ascending := true
	var nullsFirst *bool
	if oc := obExpr.OrderClause(); oc != nil {
		if oc.DESC() != nil {
			ascending = false
		}
		// NULLS FIRST / NULLS LAST overrides the direction-implied
		// default. Grammar: orderClause: (ASC|DESC)? (NULLS (FIRST|LAST))?
		if oc.NULLS() != nil {
			f := oc.FIRST() != nil
			nullsFirst = &f
		}
	}
	// Handle positional references `ORDER BY N` (SQL-92): N is a
	// 1-indexed position into the SELECT list. Resolve to the
	// matching output column's name so the downstream colIdx
	// lookup in the sort path works uniformly.
	posName, pos, isPos, posErr := resolveSelectListPosition("ORDER BY", obExpr.Expression(), namedSelectSlots(st.slots), nil, false)
	if posErr != nil {
		return posErr
	}
	if isPos {
		// Repeated positions are duplicates independently of their
		// labels. Distinct positions are compared after binding, when
		// source identity is available (not by their output labels).
		for _, previous := range cls.orderBy {
			if previous.pos == pos {
				return api.NewErrorf(api.ErrCodeColumnAlreadyExists,
					"duplicate column %q in ORDER BY", posName)
			}
		}
		cls.orderBy = append(cls.orderBy, orderByClause{colName: posName, pos: pos, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression()})
		return nil
	}
	// Prefer plain column / aggregate lookup (works in all sort paths,
	// including the proto single-table path). Fall back to storing the
	// expression for CTE / JOIN sort keys like `ORDER BY a + b`.
	colName, nameErr := legacyColumnNameFromExpr(obExpr.Expression(), "ORDER BY expression")
	if nameErr == nil {
		kb, kq, kqf, ksegs := splitColumnRef(obExpr.Expression())
		cls.orderBy = append(cls.orderBy, orderByClause{colName: colName, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression(), bareRef: exprIsBareColumnRef(obExpr.Expression()), bare: kb, qualifier: kq, qualified: kqf, segs: ksegs})
	} else {
		cls.orderBy = append(cls.orderBy, orderByClause{ascending: ascending, nullsFirst: nullsFirst, expr: obExpr.Expression(), rawExpr: obExpr.Expression()})
	}
	return nil
}

// legacyParseGroupBy captures every GROUP BY item into cls.groupBy / cls.groupByAliases.
func (st *selectClassifier) legacyParseGroupBy(groupByCtx antlrgen.IGroupByClauseContext) error {
	// Java alignment: `GROUP BY col AS alias` is a syntactic
	// extension that assigns a name to the group key. Java errors
	// 42702 (ambiguous-column) when the same alias appears twice
	// (groupby-tests.yamsql: `group by col1 as x, col2 as x`).
	// Track aliases across all items and reject duplicates; the
	// alias itself is otherwise unused at evaluation time — the
	// group key comes from the expression.
	seenAliases := make(map[string]bool)
	for _, item := range groupByCtx.AllGroupByItem() {
		if err := st.legacyParseGroupByItem(item, seenAliases); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) legacyParseGroupByItem(item antlrgen.IGroupByItemContext, seenAliases map[string]bool) error {
	cls := st.cls
	aliasName := ""
	if item.Uid() != nil {
		aliasName = functions.NormalizeIdentifier(item.Uid().GetText())
		// SQL identifiers are case-insensitive, so `GROUP BY
		// col1 AS x, col2 AS X` must error 42702 even though
		// the two aliases differ only in case. groupByAliases
		// below uses uppercase keys for lookup; the dedup
		// check uses the same normalisation.
		aliasKey := unicode15.ToUpperString(aliasName)
		if seenAliases[aliasKey] {
			return api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"duplicate alias %q in GROUP BY", aliasName)
		}
		seenAliases[aliasKey] = true
	}
	posName, position, isPos, posErr := resolveSelectListPosition("GROUP BY", item.Expression(), namedSelectSlots(st.slots), nil, false)
	if posErr != nil {
		return posErr
	}
	if isPos {
		key, err := st.legacyGroupByPositionKey(posName, position)
		if err != nil {
			return err
		}
		cls.groupBy = append(cls.groupBy, key)
		cls.recordGroupByAlias(aliasName)
		return nil
	}
	st.legacyAppendGroupByKey(item)
	cls.recordGroupByAlias(aliasName)
	return nil
}

// legacyGroupByPositionKey resolves `GROUP BY N` to the key of the Nth SELECT slot.
func (st *selectClassifier) legacyGroupByPositionKey(posName string, position int) (groupKeyRef, error) {
	key := groupKeyRef{display: posName, bare: posName}
	// Bind the selected source expression, not its output alias or the
	// syntax item that happened to occupy this index before expansion.
	slot := st.slots[position-1]
	if col := slot.column; col != nil {
		key = groupKeyRef{display: col.name, bare: col.bare, qualifier: col.qualifier, qualified: col.qualified, segs: col.segs, bound: col.bound}
	} else if selected, ok := slot.element.(*antlrgen.SelectExpressionElementContext); ok {
		selectedExpr := selected.Expression()
		if len(harvestAggregates(selectedExpr)) == 0 {
			if bare, qualifier, qualified, segs := splitColumnRef(selectedExpr); bare != "" {
				name, err := legacyColumnNameFromExpr(selectedExpr, "GROUP BY expression")
				if err != nil {
					return groupKeyRef{}, err
				}
				key = groupKeyRef{display: name, bare: bare, qualifier: qualifier, qualified: qualified, segs: segs}
			} else {
				key = groupKeyRef{display: canonicalTextOf(selectedExpr), expr: selectedExpr}
			}
		}
	}
	key.element = slot.source
	return key, nil
}

// legacyAppendGroupByKey appends the key of a non-positional GROUP BY item.
func (st *selectClassifier) legacyAppendGroupByKey(item antlrgen.IGroupByItemContext) {
	cls := st.cls
	colName, nameErr := legacyColumnNameFromExpr(item.Expression(), "GROUP BY expression")
	if nameErr == nil {
		// Postgres / MySQL: GROUP BY may reference a SELECT-list
		// alias (e.g. `SELECT v/10 AS bucket FROM t GROUP BY
		// bucket`). When the bare-column path resolves to a name
		// that matches a SELECT-list alias whose projExpr is a
		// non-trivial expression, redirect to the underlying
		// expression so per-row evaluation derives the group key.
		// Uses the snapshot taken right after the SELECT loop —
		// reclassification may have cleared projItems.
		redirected := false
		for _, snap := range st.selectItemsSnapshot {
			if snap.alias != colName {
				continue
			}
			if snap.expr == nil {
				break
			}
			cls.groupBy = append(cls.groupBy, groupKeyRef{
				display: canonicalTextOf(snap.expr),
				expr:    snap.expr,
			})
			redirected = true
			break
		}
		if !redirected {
			bare, qualifier, qualified, segs := splitColumnRef(item.Expression())
			cls.groupBy = append(cls.groupBy, groupKeyRef{
				display:   colName,
				bare:      bare,
				qualifier: qualifier,
				qualified: qualified,
				segs:      segs,
			})
		}
	} else {
		// Synthesize a display name from the expression text; the
		// value used for grouping comes from evaluating the expr.
		cls.groupBy = append(cls.groupBy, groupKeyRef{
			display: canonicalTextOf(item.Expression()),
			expr:    item.Expression(),
		})
	}
}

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
func (cls *selectClassification) legacyCheckAggregatesNeedGroupBy() error {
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
				if !exprReferencesColumn(ac.outExpr) {
					continue
				}
				if len(harvestAggregates(ac.outExpr)) > 0 {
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

func (cls *selectClassification) legacyApplyHavingAndQualify(simpleTable *antlrgen.SimpleTableContext) {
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
// cls.groupBy[] by GetText. Idempotent — runs once after both
// SELECT-list reclassification (if any) and GROUP BY parsing.
func (st *selectClassifier) legacyRedirectGroupColsToGroupByExprs() {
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
			projText := canonicalTextOf(origExpr)
			for _, gn := range cls.groupBy {
				if gn.expr != nil && projText == gn.display {
					cls.aggCols[ai].groupCol = gn.display
					cls.aggCols[ai].groupColBare = gn.display
					break
				}
			}
		}
	}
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
func (cls *selectClassification) legacyRouteOutExprsToGroupKeys() {
	if len(cls.aggCols) > 0 && len(cls.groupBy) > 0 {
		for ai, ac := range cls.aggCols {
			if ac.outExpr == nil || ac.aggFunc != "" {
				continue
			}
			outExprText := canonicalTextOf(ac.outExpr)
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
func (st *selectClassifier) legacyHarvestHavingOrderByAggregates() error {
	cls := st.cls
	harvestExprs := cls.legacyHarvestExpressions()
	if len(harvestExprs) > 0 {
		newAggs, err := cls.legacyHarvestNewAggregates(harvestExprs)
		if err != nil {
			return err
		}
		newAggs = cls.legacyAppendOrderByWrapperAggregates(newAggs)
		if len(newAggs) > 0 {
			st.legacyDemoteProjColsForHarvest()
			cls.aggCols = append(cls.aggCols, newAggs...)
		}
	}
	return nil
}

func (cls *selectClassification) legacyHarvestExpressions() []antlrgen.IExpressionContext {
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

func (cls *selectClassification) legacyHarvestNewAggregates(harvestExprs []antlrgen.IExpressionContext) ([]aggSelectCol, error) {
	existing := make(map[string]struct{}, len(cls.aggCols))
	for _, ac := range cls.aggCols {
		existing[ac.outName] = struct{}{}
	}
	var newAggs []aggSelectCol
	for _, hexpr := range harvestExprs {
		if hasNestedAggregateInTree(hexpr) {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation,
				"unsupported nested aggregate(s)")
		}
		for _, ac := range harvestAggregates(hexpr) {
			if _, ok := existing[ac.outName]; ok {
				continue
			}
			existing[ac.outName] = struct{}{}
			// ac.visible stays false — not in user's SELECT list.
			newAggs = append(newAggs, ac)
		}
	}
	return newAggs, nil
}

func (cls *selectClassification) legacyAppendOrderByWrapperAggregates(newAggs []aggSelectCol) []aggSelectCol {
	// ORDER BY items that wrap aggregates in an expression (e.g.
	// `ORDER BY SUM(v) * 2`) get their own non-visible outExpr
	// aggCols entry. The proto sort path can then look up the entry
	// via colIdx and find a per-group value evaluated from the
	// wrapping expression. Inner aggregates were harvested above so
	// the rowMap at outExpr eval time has them available. Clear
	// colName so the Value-based sort resolver picks up rawExpr.
	obAggIdx := 0
	for obIdx, ob := range cls.orderBy {
		if ob.expr == nil || len(harvestAggregates(ob.expr)) == 0 {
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
	return newAggs
}

func (st *selectClassifier) legacyDemoteProjColsForHarvest() {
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
				projText := canonicalTextOf(item.expr)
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
}
