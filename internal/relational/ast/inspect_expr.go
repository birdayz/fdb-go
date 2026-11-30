package ast

// exprChildren handles the literal, operator, predicate and subquery
// expressions. It reports whether n is one of them.
func exprChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case *LiteralExpr, *KeywordExpr, *ParamExpr:
	case *ColumnRefExpr:
		yieldName(y, n.name)
	case *ParenExpr:
		y(n.inner)
	case *UnaryExpr:
		y(n.operand)
	case *BinaryExpr:
		y(n.left)
		y(n.right)
	case *BetweenExpr:
		y(n.expr)
		y(n.low)
		y(n.high)
	case *InExpr:
		y(n.expr)
		yieldExprs(y, n.list)
		yieldQuery(y, n.query)
		if n.param != nil {
			y(n.param)
		}
		if n.column != nil {
			y(n.column)
		}
	case *LikeExpr:
		y(n.expr)
		y(n.pattern)
	case *IsExpr:
		y(n.expr)
	case *ExistsExpr:
		y(n.query)
	case *SubqueryExpr:
		y(n.query)
	case CaseWhen:
		y(n.cond)
		y(n.then)
	case *CaseExpr:
		yieldExpr(y, n.subject)
		for _, w := range n.whens {
			y(w)
		}
		yieldExpr(y, n.elseExpr)
	case *CastExpr:
		y(n.expr)
		yieldType(y, n.targetType)
	default:
		return false
	}
	return true
}

// callChildren handles function calls, the keyword-syntax functions and the
// constructors. It reports whether n is one of them.
func callChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case FuncArg:
		y(n.value)
	case WindowSpec:
		yieldNames(y, n.partitionBy)
		yieldOrderBy(y, n.orderBy)
	case *FuncCallExpr:
		for _, a := range n.args {
			y(a)
		}
		yieldOrderBy(y, n.orderBy)
		yieldExpr(y, n.limit)
		if n.over != nil {
			y(*n.over)
		}
	case *PositionExpr:
		y(n.substr)
		y(n.target)
	case *SubstrExpr:
		y(n.source)
		y(n.from)
		yieldExpr(y, n.forExpr)
	case *TrimExpr:
		yieldExpr(y, n.char)
		y(n.target)
	case *ExtractExpr:
		y(n.source)
	case *ValuesFuncExpr:
		yieldName(y, n.column)
	case NamedExpr:
		y(n.expr)
	case *RecordConstructorExpr:
		for _, f := range n.fields {
			y(f)
		}
	case *ArrayConstructorExpr:
		yieldExprs(y, n.elements)
	case *SubscriptExpr:
		y(n.base)
		y(n.index)
	default:
		return false
	}
	return true
}
