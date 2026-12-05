// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// recordGroupByAlias maps a GROUP BY alias to the key appended last.
func (cls *selectClassification) recordGroupByAlias(aliasName string) {
	if aliasName != "" {
		if cls.groupByAliases == nil {
			cls.groupByAliases = make(map[string]int)
		}
		cls.groupByAliases[unicode15.ToUpperString(aliasName)] = len(cls.groupBy) - 1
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
	if len(cls.groupBy) > 0 && len(st.projItems) == 0 && !st.countStar && len(cls.aggCols) == 0 {
		// projItems == nil + projQualifier == "" → SELECT *
		// projItems == nil + projQualifier != "" → SELECT qualifier.*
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
		st.projItems = columnItems(expanded, nil)
		st.projQualifier = ""
		cls.projItems = st.projItems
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
// reclassify projItems into aggCols entries (groupCol for bare
// columns, outExpr for expressions) so the aggregate pipeline
// activates and emits one row per distinct group.
func (st *selectClassifier) groupByWithoutAggregates() error {
	cls := st.cls
	if len(cls.groupBy) > 0 && len(cls.aggCols) == 0 && len(st.projItems) > 0 {
		// A star beside other items (`SELECT a.*, b.* … GROUP BY …`) is
		// expanded in place against the scope, as the whole-list star above
		// is, and each expanded column is then validated like any other
		// (Java's expandStar before the grouping check): an outer source's
		// columns are fixed per group, a column of a grouped source that is
		// not a key is 42803.
		if hasStarItem(st.projItems) {
			if err := st.expandMixedStarsForGroupBy(); err != nil {
				return err
			}
		}
		// Java 42803 validation per column: defer to runtime so that
		// undefined columns surface as 42703 first (Java's order). The
		// proto path's group-eval already handles unrecognized column
		// names; we don't reject at parse time without schema access.
		extra := make([]aggSelectCol, len(st.projItems))
		for i, item := range st.projItems {
			c := item.col
			out := item.alias
			if out == "" {
				out = c.name
			}
			slotExpr := item.expr
			switch {
			case slotExpr != nil:
				// Constant or column-referencing expression — both route
				// to outExpr and are evaluated post-aggregation against
				// the rowMap (which carries group-by column values).
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: item.alias != "", visible: true}
			default:
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: item.alias != "", visible: true}
			}
		}
		cls.aggCols = extra
		st.projItems = nil
		cls.projItems = nil
	}
	return nil
}

func (st *selectClassifier) expandMixedStarsForGroupBy() error {
	cls := st.cls
	var items []projItem
	for _, item := range st.projItems {
		if !item.isStar() {
			items = append(items, item)
			continue
		}
		var expanded []projCol
		ok := false
		if st.expandStar != nil {
			expanded, ok = st.expandStar(item.starQualifier)
		}
		if !ok {
			// Like the whole-list star above: with the columns unknown there is no
			// expansion to validate, and the GROUP BY must not be dropped silently.
			return api.NewError(api.ErrCodeGroupingError,
				"SELECT qualifier.* beside other items cannot be used with GROUP BY (its columns cannot be expanded)")
		}
		for _, e := range expanded {
			items = append(items, columnItem(e, ""))
		}
	}
	for i := range items {
		items[i].col.selectOrdinal = i + 1
	}
	st.projItems = items
	cls.projItems = items
	return nil
}

// rewriteGroupByAliases rewrites references to GROUP BY aliases in aggCols
// and ORDER BY to the underlying group keys.
func (cls *selectClassification) rewriteGroupByAliases(operandText func(antlrgen.IExpressionContext) (string, error)) error {
	// Java alignment (groupby-tests.yamsql): `SELECT x FROM t GROUP
	// BY col1 AS x` — the alias becomes a usable SELECT-list
	// reference. Rewrite each grouping reference that names a GROUP BY
	// alias to the underlying group-by column, preserving
	// the alias itself as the output column name. Computed keys retain
	// their expression tree, just as Java's ephemeral grouping expressions
	// resolve to the underlying Value rather than a synthetic column.
	if err := cls.rewriteAggColsForGroupByAliases(operandText); err != nil {
		return err
	}
	cls.rewriteOrderByForGroupByAliases()
	return nil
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

func (cls *selectClassification) rewriteAggColsForGroupByAliases(operandText func(antlrgen.IExpressionContext) (string, error)) error {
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
					text, err := operandText(key.expr)
					if err != nil {
						return err
					}
					ac.aggArg = ""
					ac.aggExpr = key.expr
					ac.aggOperand = text
				}
				ac.aggArgBare = key.bare
				ac.aggArgQualifier = key.qualifier
				ac.aggArgQualified = key.qualified
				ac.aggArgSegs = append([]string(nil), key.segs...)
			}
		}
	}
	return nil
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
