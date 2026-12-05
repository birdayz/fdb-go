// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"sync/atomic"

	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// classifySelectElements walks the SELECT, GROUP BY, HAVING, ORDER BY,
// and LIMIT clauses of a SimpleTableContext and returns a
// selectClassification. This is the pure parse-tree classification
// logic extracted from extractFromSimpleTable — it does NOT parse the
// FROM clause. Both extractFromSimpleTable (proto path) and
// PlanVisitor.VisitSimpleTable (Cascades path) delegate here.
func classifySelectElements(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectClassification, error) {
	if obs := listObserver.Load(); obs != nil {
		return (*obs)(simpleTable, expandStar, func(expand starExpander) (*selectClassification, error) {
			return classifyBlock(simpleTable, expand)
		})
	}
	return classifyBlock(simpleTable, expandStar)
}

// listObserver, when set, is handed every classification of a block and the means to make
// it, so that a test can hold the result to an oracle. It is nil in production.
var listObserver atomic.Pointer[func(*antlrgen.SimpleTableContext, starExpander, func(starExpander) (*selectClassification, error)) (*selectClassification, error)]

// noFromStarExpander is the expansion of a block with no FROM: a bare star is empty.
func noFromStarExpander(qualifier string) ([]projCol, bool) {
	return []projCol{}, qualifier == ""
}

func classifyBlock(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectClassification, error) {
	if expandStar == nil && simpleTable.FromClause() == nil {
		expandStar = noFromStarExpander
	}
	// The SELECT list: either *, a list of column name expressions, COUNT(*), or a GROUP
	// BY aggregate list (mix of group-by columns + aggregate functions).
	st := &selectClassifier{expandStar: expandStar, block: newBlockRef(simpleTable)}
	if err := st.bindSelectList(simpleTable); err != nil {
		return nil, err
	}
	return st.classifyClauses(simpleTable)
}

// classifyClauses classifies the clauses after the SELECT list, which st has classified.
func (st *selectClassifier) classifyClauses(simpleTable *antlrgen.SimpleTableContext) (*selectClassification, error) {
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
		if err := cls.rewriteGroupByAliases(aggOperandTextAST); err != nil {
			return nil, err
		}
	}

	if err := st.checkAggregatesNeedGroupBy(); err != nil {
		return nil, err
	}

	cls.applyHavingAndQualify(simpleTable)
	if err := st.redirectGroupColsToGroupByExprs(); err != nil {
		return nil, err
	}
	if err := st.routeOutExprsToGroupKeys(); err != nil {
		return nil, err
	}
	cls.demoteCountStarForGroupBy()

	if err := st.harvestHavingOrderByAggregates(); err != nil {
		return nil, err
	}

	return cls, nil
}

// selectClassifier holds the mutable state classifySelectElements threads
// through its stages.
type selectClassifier struct {
	block          *blockRef
	expandStar     starExpander
	slots          []selectOutputSlot
	projItems      []projItem
	countStar      bool
	countStarAlias string
	aggCols        []aggSelectCol
	projQualifier  string // non-empty when SELECT list is *only* <qualifier>.*
	// Snapshot of projItems taken right after the SELECT element loop, before
	// any reclassification clears them. Downstream GROUP BY / ORDER BY parsers
	// consult it to resolve alias references (e.g. `GROUP BY bucket` where
	// bucket is `v/10 AS bucket`).
	selectItemsSnapshot []projItem
	cls                 *selectClassification
	// sources are the texts of the statements the clauses' expressions are in, as the AST
	// inspectors read them.
	sources map[*astState]astSource
}

// namedSelectSlots returns slots when each one's output name is known, or nil
// when the list contains an unexpanded star, whose width is not known here.
func namedSelectSlots(slots []selectOutputSlot) []selectOutputSlot {
	for _, slot := range slots {
		if slot.column == nil {
			switch slot.element.(type) {
			case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
				return nil
			}
		}
	}
	return slots
}
