package ast

import "fmt"

// Inspect traverses the tree rooted at n depth-first, in source order, calling
// f for each node before its children. When f returns false, Inspect skips the
// node's children. A nil n visits nothing.
//
// Source order is the order the children's text appears in the statement. It
// is the order a left-to-right reader of the SQL meets them, and callers rely
// on it for positional parameter ordinals, the order of subquery callbacks and
// which of several errors is reported first.
//
// Every type with a Pos method is a Node: the statements, the query and table
// structures, the expressions, and the small value types (CaseWhen, FuncArg,
// QualifiedName, ...). Nodes with value receivers are passed by value, the
// others as pointers. Ident has no span and is not a Node. An absent optional
// child (a nil pointer, an unset interface, an empty QualifiedName or an unset
// ColumnType) is not visited.
//
// Inspect does not use reflection and does not copy slices. It panics on a
// Node type it does not know, which TestInspectCoversEveryNodeType prevents.
func Inspect(n Node, f func(Node) bool) {
	if n == nil || !f(n) {
		return
	}
	eachChild(n, func(c Node) { Inspect(c, f) })
}

// Children returns the direct children of n in source order.
func Children(n Node) []Node {
	var out []Node
	eachChild(n, func(c Node) { out = append(out, c) })
	return out
}

// eachChild calls y for each direct child of n in source order. The families
// are split only to keep each type switch under the function-size cap; a type
// in none of them is a bug in this file.
func eachChild(n Node, y func(Node)) {
	if n == nil {
		return
	}
	if exprChildren(n, y) || callChildren(n, y) || queryChildren(n, y) || tableChildren(n, y) ||
		stmtChildren(n, y) || ddlChildren(n, y) || ddlStmtChildren(n, y) {
		return
	}
	panic(fmt.Sprintf("ast.Inspect: unhandled node type %T; add it to inspect*.go", n))
}

func yieldExpr(y func(Node), e Expr) {
	if e != nil {
		y(e)
	}
}

func yieldQuery(y func(Node), q QueryExpr) {
	if q != nil {
		y(q)
	}
}

func yieldExprs(y func(Node), es []Expr) {
	for _, e := range es {
		y(e)
	}
}

// yieldName visits q unless it is the zero QualifiedName that stands for an
// absent optional name.
func yieldName(y func(Node), q QualifiedName) {
	if !q.IsZero() {
		y(q)
	}
}

func yieldNames(y func(Node), qs []QualifiedName) {
	for _, q := range qs {
		y(q)
	}
}

// yieldType visits t unless it is the zero ColumnType (an unset target type).
func yieldType(y func(Node), t ColumnType) {
	if t.kind != 0 {
		y(t)
	}
}

func yieldOrderBy(y func(Node), items []OrderByItem) {
	for _, o := range items {
		y(o)
	}
}

func yieldNamedRows(y func(Node), rows [][]NamedExpr) {
	for _, row := range rows {
		for _, e := range row {
			y(e)
		}
	}
}

func yieldNestedNames(y func(Node), cols []ColumnNestedName) {
	for _, c := range cols {
		y(c)
	}
}

func yieldSelectItems(y func(Node), items []SelectItem) {
	for _, it := range items {
		y(it)
	}
}
