package parse

import (
	"fmt"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

func (l *lowerer) lowerQuery(q antlrgen.IQueryContext) (ast.QueryExpr, error) {
	if q == nil {
		return nil, l.unsupported("query", nil, "nil query context")
	}
	body, err := l.lowerQueryBody(q.QueryExpressionBody())
	if err != nil {
		return nil, err
	}
	if q.Ctes() == nil {
		return body, nil
	}
	return liftQuery(l.lowerCtes(q.Ctes(), body, l.span(q)))
}

func (l *lowerer) lowerCtes(ctesCtx antlrgen.ICtesContext, body ast.QueryExpr, span ast.Span) (*ast.WithQuery, error) {
	named := ctesCtx.AllNamedQuery()
	ctes := make([]ast.CTE, len(named))
	for i, nq := range named {
		name, err := l.lowerFullId(nq.GetName())
		if err != nil {
			return nil, err
		}
		var cols []ast.QualifiedName
		if colList := nq.GetColumnAliases(); colList != nil {
			fids := colList.AllFullId()
			cols = make([]ast.QualifiedName, len(fids))
			for j, fid := range fids {
				cols[j], err = l.lowerFullId(fid)
				if err != nil {
					return nil, err
				}
			}
		}
		q, err := l.lowerQuery(nq.Query())
		if err != nil {
			return nil, err
		}
		ctes[i] = ast.NewCTE(ast.CTEParams{Name: name, Columns: cols, Query: q, Span: l.span(nq)})
	}
	trav := ast.TraversalUnspecified
	if toc := ctesCtx.TraversalOrderClause(); toc != nil {
		switch {
		case toc.PRE_ORDER() != nil:
			trav = ast.TraversalPreOrder
		case toc.LEVEL_ORDER() != nil:
			trav = ast.TraversalLevelOrder
		case toc.POST_ORDER() != nil:
			trav = ast.TraversalPostOrder
		default:
			return nil, l.unsupported("traversalOrderClause", toc, toc.GetText())
		}
	}
	return ast.NewWithQuery(ast.WithQueryParams{
		Recursive: ctesCtx.RECURSIVE() != nil,
		Traversal: trav,
		CTEs:      ctes,
		Body:      body,
		Span:      span,
	}), nil
}

func (l *lowerer) lowerQueryBody(b antlrgen.IQueryExpressionBodyContext) (ast.QueryExpr, error) {
	switch q := b.(type) {
	case *antlrgen.QueryTermDefaultContext:
		return l.lowerQueryTerm(q.QueryTerm())
	case *antlrgen.SetQueryContext:
		left, err := l.lowerQueryBody(q.GetLeft())
		if err != nil {
			return nil, err
		}
		right, err := l.lowerQueryBody(q.GetRight())
		if err != nil {
			return nil, err
		}
		quant := ast.SetQuantifierDefault
		if q.ALL() != nil {
			quant = ast.SetQuantifierAll
		} else if q.DISTINCT() != nil {
			quant = ast.SetQuantifierDistinct
		}
		return ast.NewSetQuery(ast.SetQueryParams{
			Op:         ast.SetUnion,
			Quantifier: quant,
			Left:       left,
			Right:      right,
			Span:       l.span(q),
		}), nil
	default:
		return nil, l.unsupported("queryExpressionBody", b, fmt.Sprintf("unhandled %T", b))
	}
}

func (l *lowerer) lowerQueryTerm(qt antlrgen.IQueryTermContext) (ast.QueryExpr, error) {
	switch t := qt.(type) {
	case *antlrgen.SimpleTableContext:
		return liftQuery(l.lowerSimpleTable(t))
	case *antlrgen.ParenthesisQueryContext:
		inner, err := l.lowerQuery(t.Query())
		if err != nil {
			return nil, err
		}
		return ast.NewParenQuery(ast.ParenQueryParams{Inner: inner, Span: l.span(t)}), nil
	default:
		return nil, l.unsupported("queryTerm", qt, fmt.Sprintf("unhandled %T", qt))
	}
}

func (l *lowerer) lowerSimpleTable(st *antlrgen.SimpleTableContext) (*ast.SelectQuery, error) {
	items, err := l.lowerSelectElements(st.SelectElements())
	if err != nil {
		return nil, err
	}
	var from []ast.TableExpr
	var where ast.Expr
	if fc := st.FromClause(); fc != nil {
		from, err = l.lowerTableSources(fc.TableSources())
		if err != nil {
			return nil, err
		}
		if fc.WhereExpr() != nil {
			where, err = l.lowerExpr(fc.WhereExpr().Expression())
			if err != nil {
				return nil, err
			}
		}
	}
	groupBy, err := l.lowerGroupByClause(st.GroupByClause())
	if err != nil {
		return nil, err
	}
	var having ast.Expr
	if hc := st.HavingClause(); hc != nil {
		having, err = l.lowerExpr(hc.GetHavingExpr())
		if err != nil {
			return nil, err
		}
	}
	var qualify ast.Expr
	if qc := st.QualifyClause(); qc != nil {
		qualify, err = l.lowerExpr(qc.Expression())
		if err != nil {
			return nil, err
		}
	}
	orderBy, err := l.lowerOrderByClause(st.OrderByClause())
	if err != nil {
		return nil, err
	}
	limit, err := l.lowerLimitClause(st.LimitClause())
	if err != nil {
		return nil, err
	}
	return ast.NewSelectQuery(ast.SelectQueryParams{
		Distinct: st.DISTINCT() != nil,
		Items:    items,
		From:     from,
		Where:    where,
		GroupBy:  groupBy,
		Having:   having,
		Qualify:  qualify,
		OrderBy:  orderBy,
		Limit:    limit,
		Span:     l.span(st),
	}), nil
}

func (l *lowerer) lowerSelectElements(se antlrgen.ISelectElementsContext) ([]ast.SelectItem, error) {
	if se == nil {
		return nil, l.unsupported("selectElements", nil, "nil selectElements")
	}
	all := se.AllSelectElement()
	out := make([]ast.SelectItem, len(all))
	for i, el := range all {
		switch item := el.(type) {
		case *antlrgen.SelectStarElementContext:
			out[i] = ast.NewSelectStar(ast.SelectStarParams{Span: l.span(item)})
		case *antlrgen.SelectQualifierStarElementContext:
			q, err := l.lowerUid(item.Uid())
			if err != nil {
				return nil, err
			}
			out[i] = ast.NewSelectStar(ast.SelectStarParams{Qualifier: &q, Span: l.span(item)})
		case *antlrgen.SelectExpressionElementContext:
			e, err := l.lowerExpr(item.Expression())
			if err != nil {
				return nil, err
			}
			var alias ast.Ident
			hasAlias := false
			if item.Uid() != nil {
				alias, err = l.lowerUid(item.Uid())
				if err != nil {
					return nil, err
				}
				hasAlias = true
			}
			out[i] = ast.NewSelectExpr(ast.SelectExprParams{Expr: e, Alias: alias, HasAlias: hasAlias, Span: l.span(item)})
		default:
			return nil, l.unsupported("selectElement", el, fmt.Sprintf("unhandled %T", el))
		}
	}
	return out, nil
}

func (l *lowerer) lowerTableSources(ts antlrgen.ITableSourcesContext) ([]ast.TableExpr, error) {
	if ts == nil {
		return nil, nil
	}
	all := ts.AllTableSource()
	out := make([]ast.TableExpr, len(all))
	for i, src := range all {
		var err error
		out[i], err = l.lowerTableSource(src)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (l *lowerer) lowerTableSource(ts antlrgen.ITableSourceContext) (ast.TableExpr, error) {
	base, ok := ts.(*antlrgen.TableSourceBaseContext)
	if !ok {
		return nil, l.unsupported("tableSource", ts, fmt.Sprintf("unhandled %T", ts))
	}
	cur, err := l.lowerTableSourceItem(base.TableSourceItem())
	if err != nil {
		return nil, err
	}
	for _, jp := range base.AllJoinPart() {
		cur, err = l.lowerJoinPart(cur, jp)
		if err != nil {
			return nil, err
		}
	}
	return cur, nil
}

func (l *lowerer) lowerTableSourceItem(item antlrgen.ITableSourceItemContext) (ast.TableExpr, error) {
	switch t := item.(type) {
	case *antlrgen.AtomTableItemContext:
		return liftTable(l.lowerAtomTableItem(t))
	case *antlrgen.SubqueryTableItemContext:
		q, err := l.lowerQuery(t.Query())
		if err != nil {
			return nil, err
		}
		alias, err := l.lowerUid(t.GetAlias())
		if err != nil {
			return nil, err
		}
		return ast.NewSubqueryTable(ast.SubqueryTableParams{Query: q, Alias: alias, HasAlias: true, Span: l.span(t)}), nil
	case *antlrgen.InlineTableItemContext:
		return liftTable(l.lowerInlineTableItem(t))
	case *antlrgen.TableValuedFunctionContext:
		return liftTable(l.lowerTableValuedFunction(t))
	default:
		return nil, l.unsupported("tableSourceItem", item, fmt.Sprintf("unhandled %T", item))
	}
}

func (l *lowerer) lowerAtomTableItem(t *antlrgen.AtomTableItemContext) (*ast.TableRef, error) {
	name, err := l.lowerFullId(t.TableName().FullId())
	if err != nil {
		return nil, err
	}
	var alias, atAlias ast.Ident
	hasAlias, hasAt := false, false
	if t.GetAlias() != nil {
		alias, err = l.lowerUid(t.GetAlias())
		if err != nil {
			return nil, err
		}
		hasAlias = true
	}
	if t.GetAtAlias() != nil {
		atAlias, err = l.lowerUid(t.GetAtAlias())
		if err != nil {
			return nil, err
		}
		hasAt = true
	}
	var hints []ast.IndexHint
	for _, h := range t.AllIndexHint() {
		hint, err := l.lowerIndexHint(h)
		if err != nil {
			return nil, err
		}
		hints = append(hints, hint)
	}
	return ast.NewTableRef(ast.TableRefParams{
		Name: name, Alias: alias, HasAlias: hasAlias,
		AtAlias: atAlias, HasAtAlias: hasAt, IndexHints: hints, Span: l.span(t),
	}), nil
}

func (l *lowerer) lowerInlineTableItem(t *antlrgen.InlineTableItemContext) (*ast.InlineValuesTable, error) {
	rowsCtx := t.AllRecordConstructorForInlineTable()
	rows := make([][]ast.NamedExpr, len(rowsCtx))
	for i, r := range rowsCtx {
		var err error
		rows[i], err = l.lowerNamedExprList(r.AllExpressionWithOptionalName())
		if err != nil {
			return nil, err
		}
	}
	var alias ast.QualifiedName
	hasAlias := false
	var cols []ast.ColumnNestedName
	if def := t.InlineTableDefinition(); def != nil {
		var err error
		alias, err = l.lowerFullId(def.TableName().FullId())
		if err != nil {
			return nil, err
		}
		hasAlias = true
		cols, err = l.lowerNestedUidList(def.UidListWithNestingsInParens().UidListWithNestings())
		if err != nil {
			return nil, err
		}
	}
	return ast.NewInlineValuesTable(ast.InlineValuesTableParams{Rows: rows, Alias: alias, HasAlias: hasAlias, Columns: cols, Span: l.span(t)}), nil
}

func (l *lowerer) lowerTableValuedFunction(t *antlrgen.TableValuedFunctionContext) (*ast.TableFuncExpr, error) {
	tf := t.TableFunction()
	name, err := l.lowerFullId(tf.TableFunctionName().FullId())
	if err != nil {
		return nil, err
	}
	args, err := l.lowerNamedOrUnnamedArgs(tf.NamedOrUnnamedFunctionArgs())
	if err != nil {
		return nil, err
	}
	var inlineAlias ast.QualifiedName
	hasInlineAlias := false
	var inlineCols []ast.ColumnNestedName
	if def := tf.InlineTableDefinition(); def != nil {
		inlineAlias, err = l.lowerFullId(def.TableName().FullId())
		if err != nil {
			return nil, err
		}
		hasInlineAlias = true
		inlineCols, err = l.lowerNestedUidList(def.UidListWithNestingsInParens().UidListWithNestings())
		if err != nil {
			return nil, err
		}
	}
	var alias ast.Ident
	hasAlias := false
	if t.GetAlias() != nil {
		alias, err = l.lowerUid(t.GetAlias())
		if err != nil {
			return nil, err
		}
		hasAlias = true
	}
	return ast.NewTableFuncExpr(ast.TableFuncExprParams{
		Name: name, Args: args,
		InlineAlias: inlineAlias, HasInlineAlias: hasInlineAlias, InlineColumns: inlineCols,
		Alias: alias, HasAlias: hasAlias, Span: l.span(t),
	}), nil
}

func (l *lowerer) lowerIndexHint(h antlrgen.IIndexHintContext) (ast.IndexHint, error) {
	hc, ok := h.(*antlrgen.IndexHintContext)
	if !ok {
		return ast.IndexHint{}, l.unsupported("indexHint", h, fmt.Sprintf("unhandled %T", h))
	}
	var action ast.IndexHintAction
	switch {
	case hc.USE() != nil:
		action = ast.HintUse
	case hc.IGNORE() != nil:
		action = ast.HintIgnore
	case hc.FORCE() != nil:
		action = ast.HintForce
	default:
		return ast.IndexHint{}, l.unsupported("indexHint", hc, hc.GetText())
	}
	scope := ast.HintScopeNone
	if it := hc.IndexHintType(); it != nil {
		switch {
		case it.JOIN() != nil:
			scope = ast.HintScopeJoin
		case it.ORDER() != nil:
			scope = ast.HintScopeOrderBy
		case it.GROUP() != nil:
			scope = ast.HintScopeGroupBy
		default:
			return ast.IndexHint{}, l.unsupported("indexHintType", it, it.GetText())
		}
	}
	ids, err := l.lowerUidList(hc.UidList())
	if err != nil {
		return ast.IndexHint{}, err
	}
	return ast.NewIndexHint(ast.IndexHintParams{Action: action, IsKey: hc.KEY() != nil, Scope: scope, Indexes: ids, Span: l.span(hc)}), nil
}

func (l *lowerer) lowerJoinPart(left ast.TableExpr, jp antlrgen.IJoinPartContext) (ast.TableExpr, error) {
	join := ast.JoinExprParams{Left: left}
	var rightCtx antlrgen.ITableSourceItemContext
	var onCtx antlrgen.IExpressionContext
	var usingCtx antlrgen.IUidListContext
	switch j := jp.(type) {
	case *antlrgen.InnerJoinContext:
		if j.CROSS() != nil {
			join.Type = ast.JoinCross
		} else {
			join.Type = ast.JoinInner
		}
		rightCtx, onCtx, usingCtx = j.TableSourceItem(), j.Expression(), j.UidList()
	case *antlrgen.StraightJoinContext:
		join.Type = ast.JoinStraight
		rightCtx, onCtx = j.TableSourceItem(), j.Expression()
	case *antlrgen.OuterJoinContext:
		join.Outer = j.OUTER() != nil
		switch {
		case j.LEFT() != nil:
			join.Type = ast.JoinLeft
		case j.RIGHT() != nil:
			join.Type = ast.JoinRight
		case j.FULL() != nil:
			join.Type = ast.JoinFull
		default:
			return nil, l.unsupported("outerJoin", j, j.GetText())
		}
		rightCtx, onCtx, usingCtx = j.TableSourceItem(), j.Expression(), j.UidList()
	case *antlrgen.NaturalJoinContext:
		join.Natural = true
		join.Outer = j.OUTER() != nil
		join.Type = ast.JoinInner
		if j.LEFT() != nil {
			join.Type = ast.JoinLeft
		} else if j.RIGHT() != nil {
			join.Type = ast.JoinRight
		}
		rightCtx = j.TableSourceItem()
	default:
		return nil, l.unsupported("joinPart", jp, fmt.Sprintf("unhandled %T", jp))
	}
	var err error
	join.Right, err = l.lowerTableSourceItem(rightCtx)
	if err != nil {
		return nil, err
	}
	if onCtx != nil {
		join.On, err = l.lowerExpr(onCtx)
		if err != nil {
			return nil, err
		}
	} else if usingCtx != nil {
		join.Using, err = l.lowerUidList(usingCtx)
		if err != nil {
			return nil, err
		}
	}
	join.Span = ast.Span{Start: left.Pos().Start, End: l.span(jp).End}
	return ast.NewJoinExpr(join), nil
}

func (l *lowerer) lowerGroupByClause(gb antlrgen.IGroupByClauseContext) ([]ast.GroupByItem, error) {
	if gb == nil {
		return nil, nil
	}
	all := gb.AllGroupByItem()
	out := make([]ast.GroupByItem, len(all))
	for i, item := range all {
		e, err := l.lowerExpr(item.Expression())
		if err != nil {
			return nil, err
		}
		var alias ast.Ident
		hasAlias := false
		if item.Uid() != nil {
			alias, err = l.lowerUid(item.Uid())
			if err != nil {
				return nil, err
			}
			hasAlias = true
		}
		dir := ast.SortDefault
		if item.ASC() != nil {
			dir = ast.SortAsc
		} else if item.DESC() != nil {
			dir = ast.SortDesc
		}
		out[i] = ast.NewGroupByItem(ast.GroupByItemParams{Expr: e, Alias: alias, HasAlias: hasAlias, Order: dir, Span: l.span(item)})
	}
	return out, nil
}

func (l *lowerer) lowerOrderByClause(ob antlrgen.IOrderByClauseContext) ([]ast.OrderByItem, error) {
	if ob == nil {
		return nil, nil
	}
	return l.lowerOrderByExpressions(ob.AllOrderByExpression())
}

func (l *lowerer) lowerOrderByExpressions(all []antlrgen.IOrderByExpressionContext) ([]ast.OrderByItem, error) {
	if len(all) == 0 {
		return nil, nil
	}
	out := make([]ast.OrderByItem, len(all))
	for i, item := range all {
		e, err := l.lowerExpr(item.Expression())
		if err != nil {
			return nil, err
		}
		dir, nulls := parseOrderClause(item.OrderClause())
		out[i] = ast.NewOrderByItem(ast.OrderByItemParams{Expr: e, Dir: dir, Nulls: nulls, Span: l.span(item)})
	}
	return out, nil
}

func parseOrderClause(oc antlrgen.IOrderClauseContext) (ast.SortDir, ast.NullsOrder) {
	if oc == nil {
		return ast.SortDefault, ast.NullsDefault
	}
	dir := ast.SortDefault
	if oc.ASC() != nil {
		dir = ast.SortAsc
	} else if oc.DESC() != nil {
		dir = ast.SortDesc
	}
	nulls := ast.NullsDefault
	if oc.NULLS() != nil {
		if oc.FIRST() != nil {
			nulls = ast.NullsFirst
		} else if oc.LAST() != nil {
			nulls = ast.NullsLast
		}
	}
	return dir, nulls
}

func (l *lowerer) lowerLimitClause(lc antlrgen.ILimitClauseContext) (*ast.LimitClause, error) {
	if lc == nil {
		return nil, nil
	}
	lim, err := l.lowerLimitAtom(lc.GetLimit())
	if err != nil {
		return nil, err
	}
	var off ast.Expr
	if lc.GetOffset() != nil {
		off, err = l.lowerLimitAtom(lc.GetOffset())
		if err != nil {
			return nil, err
		}
	}
	out := ast.NewLimitClause(ast.LimitClauseParams{Limit: lim, Offset: off, Span: l.span(lc)})
	return &out, nil
}

func (l *lowerer) lowerLimitAtom(a antlrgen.ILimitClauseAtomContext) (ast.Expr, error) {
	if a == nil {
		return nil, l.unsupported("limitClauseAtom", nil, "nil limit atom")
	}
	if a.DecimalLiteral() != nil {
		return liftExpr(l.lowerDecimalLiteral(a.DecimalLiteral(), false))
	}
	if a.PreparedStatementParameter() != nil {
		return liftExpr(l.lowerParam(a.PreparedStatementParameter()))
	}
	return nil, l.unsupported("limitClauseAtom", a, a.GetText())
}
