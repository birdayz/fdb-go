// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import antlrgen "fdb.dev/internal/relational/parser/gen"

// projItemKind discriminates the three shapes of one SELECT-list output item.
type projItemKind uint8

const (
	// projItemColumn is a plain column reference, or an attribute already
	// bound by star expansion.
	projItemColumn projItemKind = iota
	// projItemComputed is an expression; projItem.expr is non-nil.
	projItemComputed
	// projItemStar is an unexpanded star slot (`*` beside other items, or
	// `<qualifier>.*`); projItem.starQualifier names the qualifier ("" = bare).
	projItemStar
)

// projItem is one item of the explicit SELECT list: the projected column
// (the name every naming consumer reads), its alias ("" = none, use the column
// name) and, per kind, the computed expression or the star qualifier.
type projItem struct {
	kind          projItemKind
	col           projCol
	alias         string
	expr          antlrgen.IExpressionContext // projItemComputed only
	starQualifier string                      // projItemStar only
}

func columnItem(col projCol, alias string) projItem {
	return projItem{kind: projItemColumn, col: col, alias: alias}
}

func computedItem(col projCol, alias string, expr antlrgen.IExpressionContext) projItem {
	return projItem{kind: projItemComputed, col: col, alias: alias, expr: expr}
}

func starItem(col projCol, qualifier string) projItem {
	return projItem{kind: projItemStar, col: col, starQualifier: qualifier}
}

// newProjItem is a computed item when expr is non-nil, else a column item.
func newProjItem(col projCol, alias string, expr antlrgen.IExpressionContext) projItem {
	if expr != nil {
		return computedItem(col, alias, expr)
	}
	return columnItem(col, alias)
}

func (it projItem) isStar() bool { return it.kind == projItemStar }

// columnItems wraps expanded columns as column items. A nil input stays nil:
// a nil projItems is the SELECT * marker, an empty one an explicit empty list.
func columnItems(cols []projCol, alias func(projCol) string) []projItem {
	if cols == nil {
		return nil
	}
	items := make([]projItem, len(cols))
	for i, col := range cols {
		a := ""
		if alias != nil {
			a = alias(col)
		}
		items[i] = columnItem(col, a)
	}
	return items
}

// hasStarItem reports whether any item is an unexpanded star slot.
func hasStarItem(items []projItem) bool {
	for _, item := range items {
		if item.isStar() {
			return true
		}
	}
	return false
}
