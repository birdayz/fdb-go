// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// classifySelectElements walks the SELECT, GROUP BY, HAVING, ORDER BY,
// and LIMIT clauses of a SimpleTableContext and returns a
// selectClassification. This is the pure parse-tree classification
// logic extracted from extractFromSimpleTable — it does NOT parse the
// FROM clause. Both extractFromSimpleTable (proto path) and
// PlanVisitor.VisitSimpleTable (Cascades path) delegate here.
func classifySelectElements(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectClassification, error) {
	if expandStar == nil && simpleTable.FromClause() == nil {
		expandStar = func(qualifier string) ([]projCol, bool) {
			return []projCol{}, qualifier == ""
		}
	}
	// Parse SELECT list: either *, a list of column name expressions, COUNT(*), or
	// a GROUP BY aggregate list (mix of group-by columns + aggregate functions).
	selElems := simpleTable.SelectElements()
	st := &selectClassifier{expandStar: expandStar}
	st.slots = selectOutputSlots(simpleTable, expandStar)
	st.selectCols, st.selectAliases = selectColsAndAliases(st.slots)
	if selElems != nil {
		if err := st.classifySelectList(); err != nil {
			return nil, err
		}
	}

	cls := &selectClassification{
		selectSlots:        st.slots,
		selectCols:         st.selectCols,
		selectAliases:      st.selectAliases,
		projCols:           st.projCols,
		projAliases:        st.projAliases,
		projExprs:          st.projExprs,
		projStarQualifiers: st.projStarQualifiers,
		projQualifier:      st.projQualifier,
		countStar:          st.countStar,
		countStarAlias:     st.countStarAlias,
		aggCols:            st.aggCols,
		distinct:           simpleTable.DISTINCT() != nil,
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
		if err := st.parseOrderBy(orderByClauseCtx); err != nil {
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
		if err := st.parseGroupBy(groupByCtx); err != nil {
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
		cls.rewriteGroupByAliases()
	}

	if err := cls.checkAggregatesNeedGroupBy(); err != nil {
		return nil, err
	}

	cls.applyHavingAndQualify(simpleTable)
	st.redirectGroupColsToGroupByExprs()
	cls.routeOutExprsToGroupKeys()
	cls.demoteCountStarForGroupBy()

	if err := st.harvestHavingOrderByAggregates(); err != nil {
		return nil, err
	}

	return cls, nil
}

// selectClassifier holds the mutable state classifySelectElements threads
// through its stages. The proj* slices are parallel (index-aligned).
type selectClassifier struct {
	expandStar         starExpander
	slots              []selectOutputSlot
	selectCols         []string
	selectAliases      []string
	projCols           []projCol
	projAliases        []string                      // parallel to projCols
	projExprs          []antlrgen.IExpressionContext // parallel to projCols; nil entry = plain column
	projStarQualifiers []string                      // parallel to projCols; non-empty = <qualifier>.* slot
	countStar          bool
	countStarAlias     string
	aggCols            []aggSelectCol
	projQualifier      string // non-empty when SELECT list is *only* <qualifier>.*
	// Snapshots of projAliases / projExprs taken right after the SELECT
	// element loop, before any reclassification clears them. Downstream
	// GROUP BY / ORDER BY parsers consult these to resolve alias
	// references (e.g. `GROUP BY bucket` where bucket is `v/10 AS bucket`).
	selectAliasesSnapshot []string
	selectExprsSnapshot   []antlrgen.IExpressionContext
	cls                   *selectClassification
}

// selectColsAndAliases returns the SELECT output names and aliases, or nil
// slices when the list contains a star.
func selectColsAndAliases(slots []selectOutputSlot) (selectCols, selectAliases []string) {
	selectCols, selectAliases = make([]string, len(slots)), make([]string, len(slots))
	for i, slot := range slots {
		if slot.column == nil {
			switch slot.element.(type) {
			case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
				selectCols, selectAliases = nil, nil
			}
		}
		if selectCols == nil {
			break
		}
		selectCols[i], selectAliases[i] = slot.name, slot.alias
	}
	return selectCols, selectAliases
}
