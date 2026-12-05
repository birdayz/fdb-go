// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// The clauses after a block's SELECT list (GROUP BY, HAVING, QUALIFY, ORDER BY) are
// classified from the nodes the block's AST holds for them: a key's alias, an ORDER BY
// item's direction and NULLS order, whether an item names a position, a column or an
// expression, the aggregates an expression wraps, the text that names an expression. The
// planner's lists still carry the parse-tree contexts of those expressions, so each
// context a classification reads is paired with the node of the AST that spans it; a
// context or an item that does not pair is the planner's own defect and fails the plan
// (errNoAST). The classification keeps the order of the old one, so its diagnostics keep
// theirs: ORDER BY positions, GROUP BY aliases and positions, the star and grouping
// checks, then the aggregates the later clauses harvest.

// located is the block's AST, located the first time a clause reads it.
func (st *selectClassifier) located() (*boundBlock, error) {
	return st.block.get()
}

// sourceOf is the text of the statement s as the AST inspectors read it.
func (st *selectClassifier) sourceOf(s *astState) (astSource, error) {
	if src, ok := st.sources[s]; ok {
		return src, nil
	}
	toks := s.doc.tokensOf()
	if toks == nil {
		return astSource{}, errNoAST("the tokens of a block")
	}
	if st.sources == nil {
		st.sources = map[*astState]astSource{}
	}
	src := newASTSource(toks, s.table())
	st.sources[s] = src
	return src, nil
}

// nodeOf is the AST expression ctx spans, with the source of its statement.
func (st *selectClassifier) nodeOf(ctx antlr.ParserRuleContext) (ast.Expr, astSource, error) {
	s := astStateOf(ctx)
	if s == nil {
		return nil, astSource{}, unpaired(ctx)
	}
	node := s.exprOf(ctx)
	if node == nil {
		return nil, astSource{}, unpaired(ctx)
	}
	src, err := st.sourceOf(s)
	return node, src, err
}

// textOf is the source text of the expression ctx spans.
func (st *selectClassifier) textOf(ctx antlr.ParserRuleContext) (string, error) {
	node, src, err := st.nodeOf(ctx)
	if err != nil {
		return "", err
	}
	return src.canonicalText(node), nil
}

// hasAggregate reports whether the expression ctx spans wraps an aggregate call of its own
// query scope.
func (st *selectClassifier) hasAggregate(ctx antlr.ParserRuleContext) (bool, error) {
	node, src, err := st.nodeOf(ctx)
	if err != nil {
		return false, err
	}
	return len(src.harvestAggregatesAST(node)) > 0, nil
}

// orderByItems is the AST of the items of the ORDER BY clause, paired with its items.
func (st *selectClassifier) orderByItems(clause antlrgen.IOrderByClauseContext) ([]ast.OrderByItem, astSource, error) {
	bb, err := st.located()
	if err != nil {
		return nil, astSource{}, err
	}
	items, exprs := bb.block.Query.OrderBy(), clause.AllOrderByExpression()
	if len(items) != len(exprs) {
		return nil, astSource{}, unpaired(clause)
	}
	for i, e := range exprs {
		if pairedExpr(bb.state, e.Expression()) != items[i].Expr() {
			return nil, astSource{}, unpaired(e.Expression())
		}
	}
	src, err := st.sourceOf(bb.state)
	return items, src, err
}

// groupByItems is the AST of the items of the GROUP BY clause, paired with its items.
func (st *selectClassifier) groupByItems(clause antlrgen.IGroupByClauseContext) ([]ast.GroupByItem, astSource, error) {
	bb, err := st.located()
	if err != nil {
		return nil, astSource{}, err
	}
	items, ctxs := bb.block.GroupBy, clause.AllGroupByItem()
	if len(items) != len(ctxs) {
		return nil, astSource{}, unpaired(clause)
	}
	for i, c := range ctxs {
		if pairedExpr(bb.state, c.Expression()) != items[i].Expr() || (c.Uid() != nil) != items[i].HasAlias() {
			return nil, astSource{}, unpaired(c.Expression())
		}
	}
	src, err := st.sourceOf(bb.state)
	return items, src, err
}

// parseOrderBy captures every ORDER BY key into cls.orderBy.
func (st *selectClassifier) parseOrderBy(clause antlrgen.IOrderByClauseContext) error {
	items, src, err := st.orderByItems(clause)
	if err != nil {
		return err
	}
	// Capture all named keys. Duplicate-name validation follows semantic
	// resolution so an ambiguous alias wins over a repeated spelling,
	// matching Java's lookupAlias -> validateOrderByColumns sequence.
	for i, obExpr := range clause.AllOrderByExpression() {
		if err := st.parseOrderByItem(obExpr, items[i], src); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) parseOrderByItem(obExpr antlrgen.IOrderByExpressionContext, item ast.OrderByItem, src astSource) error {
	cls := st.cls
	ascending := item.Dir() != ast.SortDesc
	// NULLS FIRST / NULLS LAST overrides the direction-implied default.
	var nullsFirst *bool
	switch item.Nulls() {
	case ast.NullsFirst:
		nullsFirst = new(bool)
		*nullsFirst = true
	case ast.NullsLast:
		nullsFirst = new(bool)
	}
	// Handle positional references `ORDER BY N` (SQL-92): N is a
	// 1-indexed position into the SELECT list. Resolve to the
	// matching output column's name so the downstream colIdx
	// lookup in the sort path works uniformly.
	posName, pos, isPos, posErr := resolveSelectListPositionAST("ORDER BY", item.Expr(), namedSelectSlots(st.slots), nil, false)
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
	colName, nameErr := src.columnNameFromExprAST(item.Expr(), "ORDER BY expression")
	if nameErr == nil {
		kb, kq, kqf, ksegs := splitColumnRefAST(item.Expr())
		cls.orderBy = append(cls.orderBy, orderByClause{colName: colName, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression(), bareRef: exprIsBareColumnRefAST(item.Expr()), bare: kb, qualifier: kq, qualified: kqf, segs: ksegs})
	} else {
		cls.orderBy = append(cls.orderBy, orderByClause{ascending: ascending, nullsFirst: nullsFirst, expr: obExpr.Expression(), rawExpr: obExpr.Expression()})
	}
	return nil
}

// parseGroupBy captures every GROUP BY item into cls.groupBy / cls.groupByAliases.
func (st *selectClassifier) parseGroupBy(clause antlrgen.IGroupByClauseContext) error {
	items, src, err := st.groupByItems(clause)
	if err != nil {
		return err
	}
	// Java alignment: `GROUP BY col AS alias` is a syntactic
	// extension that assigns a name to the group key. Java errors
	// 42702 (ambiguous-column) when the same alias appears twice
	// (groupby-tests.yamsql: `group by col1 as x, col2 as x`).
	// Track aliases across all items and reject duplicates; the
	// alias itself is otherwise unused at evaluation time — the
	// group key comes from the expression.
	seenAliases := make(map[string]bool)
	for i, ctx := range clause.AllGroupByItem() {
		if err := st.parseGroupByItem(ctx, items[i], src, seenAliases); err != nil {
			return err
		}
	}
	return nil
}

func (st *selectClassifier) parseGroupByItem(ctx antlrgen.IGroupByItemContext, item ast.GroupByItem, src astSource, seenAliases map[string]bool) error {
	cls := st.cls
	aliasName := ""
	if item.HasAlias() {
		aliasName = item.Alias().Normalized()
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
	posName, position, isPos, posErr := resolveSelectListPositionAST("GROUP BY", item.Expr(), namedSelectSlots(st.slots), nil, false)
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
	if err := st.appendGroupByKey(ctx, item, src); err != nil {
		return err
	}
	cls.recordGroupByAlias(aliasName)
	return nil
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
		node, src, err := st.nodeOf(selectedExpr)
		if err != nil {
			return groupKeyRef{}, err
		}
		if len(src.harvestAggregatesAST(node)) == 0 {
			if bare, qualifier, qualified, segs := splitColumnRefAST(node); bare != "" {
				name, err := src.columnNameFromExprAST(node, "GROUP BY expression")
				if err != nil {
					return groupKeyRef{}, err
				}
				key = groupKeyRef{display: name, bare: bare, qualifier: qualifier, qualified: qualified, segs: segs}
			} else {
				key = groupKeyRef{display: src.canonicalText(node), expr: selectedExpr}
			}
		}
	}
	key.element = slot.source
	return key, nil
}

// appendGroupByKey appends the key of a non-positional GROUP BY item.
func (st *selectClassifier) appendGroupByKey(ctx antlrgen.IGroupByItemContext, item ast.GroupByItem, src astSource) error {
	cls := st.cls
	colName, nameErr := src.columnNameFromExprAST(item.Expr(), "GROUP BY expression")
	if nameErr != nil {
		// Synthesize a display name from the expression text; the
		// value used for grouping comes from evaluating the expr.
		cls.groupBy = append(cls.groupBy, groupKeyRef{
			display: src.canonicalText(item.Expr()),
			expr:    ctx.Expression(),
		})
		return nil
	}
	// Postgres / MySQL: GROUP BY may reference a SELECT-list
	// alias (e.g. `SELECT v/10 AS bucket FROM t GROUP BY
	// bucket`). When the bare-column path resolves to a name
	// that matches a SELECT-list alias whose projExpr is a
	// non-trivial expression, redirect to the underlying
	// expression so per-row evaluation derives the group key.
	// Uses the snapshot taken right after the SELECT loop —
	// reclassification may have cleared projItems.
	for _, snap := range st.selectItemsSnapshot {
		if snap.alias != colName {
			continue
		}
		if snap.expr == nil {
			break
		}
		display, err := st.textOf(snap.expr)
		if err != nil {
			return err
		}
		cls.groupBy = append(cls.groupBy, groupKeyRef{display: display, expr: snap.expr})
		return nil
	}
	bare, qualifier, qualified, segs := splitColumnRefAST(item.Expr())
	cls.groupBy = append(cls.groupBy, groupKeyRef{
		display:   colName,
		bare:      bare,
		qualifier: qualifier,
		qualified: qualified,
		segs:      segs,
	})
	return nil
}
