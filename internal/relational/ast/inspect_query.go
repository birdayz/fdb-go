package ast

// queryChildren handles the query expressions and the pieces of a SELECT.
// It reports whether n is one of them.
func queryChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case CTE:
		y(n.name)
		yieldNames(y, n.columns)
		y(n.query)
	case *WithQuery:
		for _, c := range n.cTEs {
			y(c)
		}
		y(n.body)
	case *SelectQuery:
		yieldSelectItems(y, n.items)
		for _, t := range n.from {
			y(t)
		}
		yieldExpr(y, n.where)
		for _, g := range n.groupBy {
			y(g)
		}
		yieldExpr(y, n.having)
		yieldExpr(y, n.qualify)
		yieldOrderBy(y, n.orderBy)
		if n.limit != nil {
			y(*n.limit)
		}
	case *SetQuery:
		y(n.left)
		y(n.right)
	case *ParenQuery:
		y(n.inner)
	case *SelectStar, IndexHint:
	case *SelectExpr:
		y(n.expr)
	case GroupByItem:
		y(n.expr)
	case OrderByItem:
		y(n.expr)
	case LimitClause:
		yieldExpr(y, n.limit)
		yieldExpr(y, n.offset)
	default:
		return false
	}
	return true
}

// tableChildren handles the FROM-clause table expressions. It reports whether
// n is one of them.
func tableChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case *TableRef:
		y(n.name)
		for _, h := range n.indexHints {
			y(h)
		}
	case *SubqueryTable:
		y(n.query)
	case *InlineValuesTable:
		yieldNamedRows(y, n.rows)
		yieldName(y, n.alias)
		yieldNestedNames(y, n.columns)
	case *TableFuncExpr:
		y(n.name)
		for _, a := range n.args {
			y(a)
		}
		yieldName(y, n.inlineAlias)
		yieldNestedNames(y, n.inlineColumns)
	case *JoinExpr:
		y(n.left)
		y(n.right)
		yieldExpr(y, n.on)
	case QualifiedName:
	default:
		return false
	}
	return true
}
