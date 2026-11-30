// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// parseOrderBy captures every ORDER BY key into cls.orderBy.
func (st *selectClassifier) parseOrderBy(orderByClauseCtx antlrgen.IOrderByClauseContext) error {
	// Capture all named keys. Duplicate-name validation follows semantic
	// resolution so an ambiguous alias wins over a repeated spelling,
	// matching Java's lookupAlias -> validateOrderByColumns sequence.
	for _, obExpr := range orderByClauseCtx.AllOrderByExpression() {
		if err := st.parseOrderByItem(obExpr); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) parseOrderByItem(obExpr antlrgen.IOrderByExpressionContext) error {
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
	posName, pos, isPos, posErr := resolveSelectListPosition("ORDER BY", obExpr.Expression(), st.selectCols, st.selectAliases, nil, false)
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
	colName, nameErr := columnNameFromExpr(obExpr.Expression(), "ORDER BY expression")
	if nameErr == nil {
		kb, kq, kqf, ksegs := splitColumnRef(obExpr.Expression())
		cls.orderBy = append(cls.orderBy, orderByClause{colName: colName, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression(), bareRef: exprIsBareColumnRef(obExpr.Expression()), bare: kb, qualifier: kq, qualified: kqf, segs: ksegs})
	} else {
		cls.orderBy = append(cls.orderBy, orderByClause{ascending: ascending, nullsFirst: nullsFirst, expr: obExpr.Expression(), rawExpr: obExpr.Expression()})
	}
	return nil
}

// parseGroupBy captures every GROUP BY item into cls.groupBy / cls.groupByAliases.
func (st *selectClassifier) parseGroupBy(groupByCtx antlrgen.IGroupByClauseContext) error {
	// Java alignment: `GROUP BY col AS alias` is a syntactic
	// extension that assigns a name to the group key. Java errors
	// 42702 (ambiguous-column) when the same alias appears twice
	// (groupby-tests.yamsql: `group by col1 as x, col2 as x`).
	// Track aliases across all items and reject duplicates; the
	// alias itself is otherwise unused at evaluation time — the
	// group key comes from the expression.
	seenAliases := make(map[string]bool)
	for _, item := range groupByCtx.AllGroupByItem() {
		if err := st.parseGroupByItem(item, seenAliases); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) parseGroupByItem(item antlrgen.IGroupByItemContext, seenAliases map[string]bool) error {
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
	posName, position, isPos, posErr := resolveSelectListPosition("GROUP BY", item.Expression(), st.selectCols, st.selectAliases, nil, false)
	if posErr != nil {
		return posErr
	}
	if isPos {
		key, err := st.groupByPositionKey(posName, position)
		if err != nil {
			return err
		}
		cls.groupBy = append(cls.groupBy, key)
		cls.recordGroupByAlias(aliasName)
		return nil
	}
	st.appendGroupByKey(item)
	cls.recordGroupByAlias(aliasName)
	return nil
}

// recordGroupByAlias maps a GROUP BY alias to the key appended last.
func (cls *selectClassification) recordGroupByAlias(aliasName string) {
	if aliasName != "" {
		if cls.groupByAliases == nil {
			cls.groupByAliases = make(map[string]int)
		}
		cls.groupByAliases[unicode15.ToUpperString(aliasName)] = len(cls.groupBy) - 1
	}
}

// groupByPositionKey resolves `GROUP BY N` to the key of the Nth SELECT slot.
func (st *selectClassifier) groupByPositionKey(posName string, position int) (groupKeyRef, error) {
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
				name, err := columnNameFromExpr(selectedExpr, "GROUP BY expression")
				if err != nil {
					return groupKeyRef{}, err
				}
				key = groupKeyRef{display: name, bare: bare, qualifier: qualifier, qualified: qualified, segs: segs}
			} else {
				key = groupKeyRef{display: canonicalTextOf(selectedExpr), expr: selectedExpr}
			}
		}
	}
	return key, nil
}

// appendGroupByKey appends the key of a non-positional GROUP BY item.
func (st *selectClassifier) appendGroupByKey(item antlrgen.IGroupByItemContext) {
	cls := st.cls
	colName, nameErr := columnNameFromExpr(item.Expression(), "GROUP BY expression")
	if nameErr == nil {
		// Postgres / MySQL: GROUP BY may reference a SELECT-list
		// alias (e.g. `SELECT v/10 AS bucket FROM t GROUP BY
		// bucket`). When the bare-column path resolves to a name
		// that matches a SELECT-list alias whose projExpr is a
		// non-trivial expression, redirect to the underlying
		// expression so per-row evaluation derives the group key.
		// Uses the snapshot taken right after the SELECT loop —
		// reclassification may have cleared projAliases.
		redirected := false
		for i, alias := range st.selectAliasesSnapshot {
			if alias != colName {
				continue
			}
			if i >= len(st.selectExprsSnapshot) || st.selectExprsSnapshot[i] == nil {
				break
			}
			cls.groupBy = append(cls.groupBy, groupKeyRef{
				display: canonicalTextOf(st.selectExprsSnapshot[i]),
				expr:    st.selectExprsSnapshot[i],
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

// SQL §7.10 General Rule 1 / Java alignment: when GROUP BY is present,
// every SELECT-list column reference must be in GROUP BY or wrapped in
// an aggregate.
//
// THE STAR IS EXPANDED FIRST, AND ONLY THEN VALIDATED — that order is the
// whole rule. Java expands against the FROM-side operators
// (ExpressionVisitor.java:145-147 → SemanticAnalyzer.expandStar:321-368)
// and validates each EXPANDED item against the grouping keys afterwards
// (LogicalOperator.java:436-439, isComposableFrom). Go ran the two in the
// opposite order: a blanket refusal here meant the star was NEVER expanded,
// so `select * from (select col1 from T1) as X group by col1` — whose
// expansion is exactly the grouping key, and which Java answers — was
// refused as if it were `select * from T1 group by col1`, which genuinely
// does expand to ungrouped columns. One shape's correct answer was standing
// in for the other's.
//
// After expansion the star is an ordinary explicit column list, so the
// per-column 42803 is minted where every other projection's is:
// validateGroupByProjection. Nothing downstream needs to know a star was
// ever here.
func (st *selectClassifier) expandWholeStarForGroupBy() error {
	cls := st.cls
	if len(cls.groupBy) > 0 && len(st.projCols) == 0 && !st.countStar && len(cls.aggCols) == 0 {
		// projCols == nil + projQualifier == "" → SELECT *
		// projCols == nil + projQualifier != "" → SELECT qualifier.*
		var expanded []projCol
		var ok bool
		if st.expandStar != nil {
			expanded, ok = st.expandStar(st.projQualifier)
		}
		if !ok {
			// An ASSERTED refusal, never a silent fall-through: with the
			// sources' columns unknown there is no expansion to validate, and
			// continuing would drop the GROUP BY and emit every source row.
			// This is the pre-expansion behaviour, kept for the parse-only
			// callers that hold no metadata.
			return api.NewError(api.ErrCodeGroupingError,
				"SELECT * cannot be used with GROUP BY (every column must be in GROUP BY or aggregated)")
		}
		// The expansion IS the SELECT list, so its positions are the SELECT-list
		// positions. selectOrdinal is one-based and load-bearing downstream: the
		// aggregate output contract asserts OutputSlots[i].SelectOrdinal == i+1
		// (validateExactAggregateProjectContract), so leaving it at the zero
		// value fails every expanded star with an internal 0AF00 rather than
		// answering it. The expander cannot set this itself — it does not know
		// whether it is filling the whole list or one slot of a mixed one.
		for i := range expanded {
			expanded[i].selectOrdinal = i + 1
		}
		st.projCols = expanded
		st.projAliases = make([]string, len(expanded))
		st.projExprs = make([]antlrgen.IExpressionContext, len(expanded))
		st.projStarQualifiers = make([]string, len(expanded))
		st.projQualifier = ""
		cls.projCols = st.projCols
		cls.projAliases = st.projAliases
		cls.projExprs = st.projExprs
		cls.projStarQualifiers = st.projStarQualifiers
		cls.projQualifier = ""
	}
	return nil
}

// GROUP BY without any aggregate function in the SELECT list (e.g.
// `SELECT a, b, a+b FROM t GROUP BY a, b`). Java permits this — the
// query is functionally a DISTINCT on (a, b) with optional projected
// expressions on the group-by columns. Pre-fix the aggregate path
// only fired when len(aggCols) > 0, so GROUP BY was silently ignored
// here and every source row was emitted (no dedup). Now we
// reclassify projCols into aggCols entries (groupCol for bare
// columns, outExpr for expressions) so the aggregate pipeline
// activates and emits one row per distinct group.
func (st *selectClassifier) groupByWithoutAggregates() error {
	cls := st.cls
	if len(cls.groupBy) > 0 && len(cls.aggCols) == 0 && len(st.projCols) > 0 {
		// A star beside other items (`SELECT a.*, b.* … GROUP BY …`) is
		// expanded in place against the scope, as the whole-list star above
		// is, and each expanded column is then validated like any other
		// (Java's expandStar before the grouping check): an outer source's
		// columns are fixed per group, a column of a grouped source that is
		// not a key is 42803.
		hasStar := false
		for _, col := range st.projCols {
			hasStar = hasStar || col.star
		}
		if hasStar {
			if err := st.expandMixedStarsForGroupBy(); err != nil {
				return err
			}
		}
		// Java 42803 validation per column: defer to runtime so that
		// undefined columns surface as 42703 first (Java's order). The
		// proto path's group-eval already handles unrecognized column
		// names; we don't reject at parse time without schema access.
		extra := make([]aggSelectCol, len(st.projCols))
		for i, c := range st.projCols {
			out := st.projAliases[i]
			if out == "" {
				out = c.name
			}
			var slotExpr antlrgen.IExpressionContext
			if i < len(st.projExprs) {
				slotExpr = st.projExprs[i]
			}
			switch {
			case slotExpr != nil:
				// Constant or column-referencing expression — both route
				// to outExpr and are evaluated post-aggregation against
				// the rowMap (which carries group-by column values).
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: st.projAliases[i] != "", visible: true}
			default:
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: st.projAliases[i] != "", visible: true}
			}
		}
		cls.aggCols = extra
		st.projCols = nil
		st.projAliases = nil
		st.projExprs = nil
		st.projStarQualifiers = nil
		cls.projCols = nil
		cls.projAliases = nil
		cls.projExprs = nil
		cls.projStarQualifiers = nil
	}
	return nil
}

func (st *selectClassifier) expandMixedStarsForGroupBy() error {
	cls := st.cls
	var cols []projCol
	var aliases []string
	var exprs []antlrgen.IExpressionContext
	var quals []string
	for i, col := range st.projCols {
		if !col.star {
			cols = append(cols, col)
			aliases = append(aliases, sliceAt(st.projAliases, i))
			var e antlrgen.IExpressionContext
			if i < len(st.projExprs) {
				e = st.projExprs[i]
			}
			exprs = append(exprs, e)
			quals = append(quals, sliceAt(st.projStarQualifiers, i))
			continue
		}
		var expanded []projCol
		ok := false
		if st.expandStar != nil {
			expanded, ok = st.expandStar(sliceAt(st.projStarQualifiers, i))
		}
		if !ok {
			return api.NewErrorf(api.ErrCodeGroupingError,
				"DBG expand %q nil=%v SELECT qualifier.* expands to columns not in GROUP BY", sliceAt(st.projStarQualifiers, i), st.expandStar == nil)
		}
		for _, e := range expanded {
			cols = append(cols, e)
			aliases = append(aliases, "")
			exprs = append(exprs, nil)
			quals = append(quals, "")
		}
	}
	for i := range cols {
		cols[i].selectOrdinal = i + 1
	}
	st.projCols, st.projAliases, st.projExprs, st.projStarQualifiers = cols, aliases, exprs, quals
	cls.projCols, cls.projAliases, cls.projExprs, cls.projStarQualifiers = cols, aliases, exprs, quals
	return nil
}

// rewriteGroupByAliases rewrites references to GROUP BY aliases in aggCols
// and ORDER BY to the underlying group keys.
func (cls *selectClassification) rewriteGroupByAliases() {
	// Java alignment (groupby-tests.yamsql): `SELECT x FROM t GROUP
	// BY col1 AS x` — the alias becomes a usable SELECT-list
	// reference. Rewrite each grouping reference that names a GROUP BY
	// alias to the underlying group-by column, preserving
	// the alias itself as the output column name. Computed keys retain
	// their expression tree, just as Java's ephemeral grouping expressions
	// resolve to the underlying Value rather than a synthetic column.
	cls.rewriteAggColsForGroupByAliases()
	cls.rewriteOrderByForGroupByAliases()
}

// aliasResolves maps a GROUP BY alias to its underlying key —
// the DISPLAY string for the name/datum channel AND the key's
// structural segments, so rewrites keep both channels in sync
// (a display like "X.COL1" is a rendered join, never a bare).
func (cls *selectClassification) groupByAliasKey(name string) (key groupKeyRef, outName string, ok bool) {
	idx, aliased := cls.groupByAliases[unicode15.ToUpperString(name)]
	if !aliased {
		return groupKeyRef{}, "", false
	}
	return cls.groupBy[idx], name, true
}

func (cls *selectClassification) rewriteAggColsForGroupByAliases() {
	// Grouped outputs have already been classified and retain their original
	// SELECT names. Rebase execution coordinates without inserting a SELECT
	// alias or replacing the inherited name.
	// Also rewrite aggregate arguments — `MAX(z)` where z is a
	// GROUP BY alias needs the arg resolved to the underlying col
	// before per-row evaluation.
	for i := range cls.aggCols {
		ac := &cls.aggCols[i]
		if ac.outExpr != nil {
			continue
		}
		// Ephemeral GROUP aliases resolve authored bare references, never
		// attributes already owned by a star or qualified source path.
		if ac.groupColValue == nil && ac.groupColBare != "" && !ac.groupColQualified {
			if key, outName, ok := cls.groupByAliasKey(ac.groupColBare); ok {
				ac.groupCol = key.display
				if key.expr != nil {
					ac.groupCol = ""
					ac.outExpr = key.expr
				}
				ac.groupColValue = key.bound
				ac.groupColBare = key.bare
				ac.groupColQualifier = key.qualifier
				ac.groupColQualified = key.qualified
				ac.groupColSegs = append([]string(nil), key.segs...)
				if ac.outName == "" {
					ac.outName = outName
				}
			}
		}
		if ac.aggFunc != "" && ac.aggArgBare != "" && !ac.aggArgQualified && ac.aggExpr == nil {
			// Rewrite arg only; aggregate's outName (e.g. `MAX(z)`)
			// is already set at parse time and shouldn't be
			// collapsed to the alias string.
			if key, _, ok := cls.groupByAliasKey(ac.aggArg); ok {
				ac.aggArg = key.display
				if key.expr != nil {
					ac.aggArg = ""
					ac.aggExpr = key.expr
				}
				ac.aggArgBare = key.bare
				ac.aggArgQualifier = key.qualifier
				ac.aggArgQualified = key.qualified
				ac.aggArgSegs = append([]string(nil), key.segs...)
			}
		}
	}
}

func (cls *selectClassification) rewriteOrderByForGroupByAliases() {
	// Rewrite ORDER BY entries that reference a GROUP BY alias
	// (`ORDER BY z` where `GROUP BY x.col1 AS z`) to the underlying
	// column. Without this the Cascades sort key references a field
	// name that doesn't exist in the aggregate output schema.
	for i := range cls.orderBy {
		ob := &cls.orderBy[i]
		if ob.expr != nil || ob.pos != 0 || ob.bare == "" || ob.qualified {
			continue
		}
		if key, _, ok := cls.groupByAliasKey(ob.bare); ok {
			ob.colName = key.display
			ob.expr = key.expr
			// The structural segments must follow the rewrite — a
			// stale pre-rewrite bare would re-validate the ALIAS
			// against the FROM scope and 42703; a display copied
			// into bare would re-split a qualified key. Both
			// channels come from the group KEY.
			ob.bare = key.bare
			ob.qualifier = key.qualifier
			ob.qualified = key.qualified
			ob.segs = append([]string(nil), key.segs...)
		}
	}
}
