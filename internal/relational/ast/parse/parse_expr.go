package parse

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

func (l *lowerer) lowerExpr(ctx antlrgen.IExpressionContext) (ast.Expr, error) {
	switch c := ctx.(type) {
	case *antlrgen.NotExpressionContext:
		op, err := l.lowerExpr(c.Expression())
		if err != nil {
			return nil, err
		}
		return ast.NewUnaryExpr(ast.UnaryExprParams{Op: ast.UnaryNot, Operand: op, Span: l.span(c)}), nil
	case *antlrgen.ExistsExpressionAtomContext:
		q, err := l.lowerQuery(c.Query())
		if err != nil {
			return nil, err
		}
		return ast.NewExistsExpr(ast.ExistsExprParams{Query: q, Span: l.span(c)}), nil
	case *antlrgen.PredicatedExpressionContext:
		atom, err := l.lowerExprAtom(c.ExpressionAtom())
		if err != nil {
			return nil, err
		}
		if c.Predicate() == nil {
			return atom, nil
		}
		return l.lowerPredicate(atom, c.Predicate(), l.span(c))
	case *antlrgen.LogicalExpressionContext:
		left, err := l.lowerExpr(c.Expression(0))
		if err != nil {
			return nil, err
		}
		right, err := l.lowerExpr(c.Expression(1))
		if err != nil {
			return nil, err
		}
		op, err := l.parseLogicalOp(c.LogicalOperator())
		if err != nil {
			return nil, err
		}
		return ast.NewBinaryExpr(ast.BinaryExprParams{Op: op, Left: left, Right: right, Span: l.span(c)}), nil
	default:
		return nil, l.unsupported("expression", ctx, fmt.Sprintf("unhandled %T", ctx))
	}
}

func (l *lowerer) lowerPredicate(base ast.Expr, pred antlrgen.IPredicateContext, span ast.Span) (ast.Expr, error) {
	switch p := pred.(type) {
	case *antlrgen.BetweenComparisonPredicateContext:
		low, err := l.lowerExprAtom(p.GetLeft())
		if err != nil {
			return nil, err
		}
		high, err := l.lowerExprAtom(p.GetRight())
		if err != nil {
			return nil, err
		}
		return ast.NewBetweenExpr(ast.BetweenExprParams{Not: p.NOT() != nil, Expr: base, Low: low, High: high, Span: span}), nil
	case *antlrgen.InPredicateContext:
		return liftExpr(l.lowerInPredicate(base, p, span))
	case *antlrgen.LikePredicateContext:
		pat, err := l.lowerConstant(p.GetPattern())
		if err != nil {
			return nil, err
		}
		var esc string
		hasEsc := false
		if p.ESCAPE() != nil && p.STRING_LITERAL() != nil {
			esc = stripStringQuotes(p.STRING_LITERAL().GetText())
			hasEsc = true
		}
		return ast.NewLikeExpr(ast.LikeExprParams{Not: p.NOT() != nil, Expr: base, Pattern: pat, Escape: esc, HasEscape: hasEsc, Span: span}), nil
	case *antlrgen.IsExpressionContext:
		var test ast.IsTestValue
		switch {
		case p.NULL_LITERAL() != nil:
			test = ast.IsNull
		case p.TRUE() != nil:
			test = ast.IsTrue
		case p.FALSE() != nil:
			test = ast.IsFalse
		default:
			return nil, l.unsupported("isExpression", p, p.GetText())
		}
		return ast.NewIsExpr(ast.IsExprParams{Not: p.NOT() != nil, Expr: base, Test: test, Span: span}), nil
	default:
		return nil, l.unsupported("predicate", pred, fmt.Sprintf("unhandled %T", pred))
	}
}

func (l *lowerer) lowerInPredicate(base ast.Expr, p *antlrgen.InPredicateContext, span ast.Span) (*ast.InExpr, error) {
	list := p.InList()
	if list == nil {
		return nil, l.unsupported("inList", p, "nil inList")
	}
	out := ast.InExprParams{Not: p.NOT() != nil, Expr: base, Span: span}
	switch {
	case list.PreparedStatementParameter() != nil:
		prm, err := l.lowerParam(list.PreparedStatementParameter())
		if err != nil {
			return nil, err
		}
		out.Param = prm
	case list.FullColumnName() != nil:
		col, err := l.lowerFullId(list.FullColumnName().FullId())
		if err != nil {
			return nil, err
		}
		out.Column = ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: col, Span: l.span(list.FullColumnName())})
	case list.QueryExpressionBody() != nil:
		q, err := l.lowerQueryBody(list.QueryExpressionBody())
		if err != nil {
			return nil, err
		}
		out.Query = q
	case list.Expressions() != nil:
		exprs := list.Expressions().AllExpression()
		out.List = make([]ast.Expr, len(exprs))
		for i, e := range exprs {
			var err error
			out.List[i], err = l.lowerExpr(e)
			if err != nil {
				return nil, err
			}
		}
	default:
		return nil, l.unsupported("inList", list, list.GetText())
	}
	return ast.NewInExpr(out), nil
}

func (l *lowerer) lowerExprAtom(atom antlrgen.IExpressionAtomContext) (ast.Expr, error) {
	switch a := atom.(type) {
	case *antlrgen.ConstantExpressionAtomContext:
		return liftExpr(l.lowerConstant(a.Constant()))
	case *antlrgen.FullColumnNameExpressionAtomContext:
		qn, err := l.lowerFullId(a.FullColumnName().FullId())
		if err != nil {
			return nil, err
		}
		return ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: qn, Span: l.span(a)}), nil
	case *antlrgen.FunctionCallExpressionAtomContext:
		return l.lowerFunctionCall(a.FunctionCall())
	case *antlrgen.PreparedStatementParameterAtomContext:
		return liftExpr(l.lowerParam(a.PreparedStatementParameter()))
	case *antlrgen.SubqueryExpressionAtomContext:
		q, err := l.lowerQuery(a.Query())
		if err != nil {
			return nil, err
		}
		return ast.NewSubqueryExpr(ast.SubqueryExprParams{Query: q, Span: l.span(a)}), nil
	case *antlrgen.RecordConstructorExpressionAtomContext:
		return l.lowerRecordConstructor(a.RecordConstructor())
	case *antlrgen.ArrayConstructorExpressionAtomContext:
		return liftExpr(l.lowerArrayConstructor(a.ArrayConstructor()))
	case *antlrgen.SubscriptExpressionContext:
		base, err := l.lowerExprAtom(a.GetBase())
		if err != nil {
			return nil, err
		}
		idx, err := l.lowerExprAtom(a.GetIndex())
		if err != nil {
			return nil, err
		}
		return ast.NewSubscriptExpr(ast.SubscriptExprParams{Base: base, Index: idx, Span: l.span(a)}), nil
	case *antlrgen.BitExpressionAtomContext:
		return liftExpr(l.lowerBinaryAtom(a.GetLeft(), a.GetRight(), a.BitOperator(), l.span(a)))
	case *antlrgen.MathExpressionAtomContext:
		return liftExpr(l.lowerBinaryAtom(a.GetLeft(), a.GetRight(), a.MathOperator(), l.span(a)))
	case *antlrgen.BinaryComparisonPredicateContext:
		return liftExpr(l.lowerBinaryAtom(a.GetLeft(), a.GetRight(), a.ComparisonOperator(), l.span(a)))
	default:
		return nil, l.unsupported("expressionAtom", atom, fmt.Sprintf("unhandled %T", atom))
	}
}

func (l *lowerer) lowerBinaryAtom(leftCtx, rightCtx antlrgen.IExpressionAtomContext, opCtx any, span ast.Span) (*ast.BinaryExpr, error) {
	left, err := l.lowerExprAtom(leftCtx)
	if err != nil {
		return nil, err
	}
	right, err := l.lowerExprAtom(rightCtx)
	if err != nil {
		return nil, err
	}
	var op ast.BinaryOp
	switch o := opCtx.(type) {
	case antlrgen.IBitOperatorContext:
		op, err = l.parseBitOp(o)
	case antlrgen.IMathOperatorContext:
		op, err = l.parseMathOp(o)
	case antlrgen.IComparisonOperatorContext:
		op, err = l.parseComparisonOp(o)
	default:
		return nil, l.unsupported("operator", nil, fmt.Sprintf("unhandled %T", opCtx))
	}
	if err != nil {
		return nil, err
	}
	return ast.NewBinaryExpr(ast.BinaryExprParams{Op: op, Left: left, Right: right, Span: span}), nil
}

func (l *lowerer) lowerConstant(c antlrgen.IConstantContext) (*ast.LiteralExpr, error) {
	switch v := c.(type) {
	case *antlrgen.StringConstantContext:
		return l.lowerStringLiteral(v.StringLiteral())
	case *antlrgen.DecimalConstantContext:
		return l.lowerDecimalLiteral(v.DecimalLiteral(), false)
	case *antlrgen.NegativeDecimalConstantContext:
		return l.lowerDecimalLiteralAt(v.DecimalLiteral(), true, l.span(v))
	case *antlrgen.BytesConstantContext:
		return l.lowerBytesLiteral(v.BytesLiteral())
	case *antlrgen.BooleanConstantContext:
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitBool, BoolVal: v.BooleanLiteral().TRUE() != nil, Span: l.span(v)}), nil
	case *antlrgen.BitStringConstantContext:
		text := v.BIT_STRING().GetText()
		if len(text) >= 3 && (text[0] == 'B' || text[0] == 'b') {
			text = stripStringQuotes(text[1:])
		}
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitBitString, StrVal: text, Span: l.span(v)}), nil
	case *antlrgen.NullConstantContext:
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitNull, NotNull: v.NOT() != nil, Span: l.span(v)}), nil
	default:
		return nil, l.unsupported("constant", c, fmt.Sprintf("unhandled %T", c))
	}
}

func (l *lowerer) lowerStringLiteral(sl antlrgen.IStringLiteralContext) (*ast.LiteralExpr, error) {
	if sl == nil {
		return nil, l.unsupported("stringLiteral", nil, "nil stringLiteral")
	}
	var b strings.Builder
	national := false
	charset := ""
	if nat := sl.START_NATIONAL_STRING_LITERAL(); nat != nil {
		national = true
		t := nat.GetText()
		if len(t) >= 3 {
			b.WriteString(stripStringQuotes(t[1:]))
		}
	} else if cs := sl.STRING_CHARSET_NAME(); cs != nil {
		charset = strings.TrimPrefix(cs.GetText(), "_")
	}
	for _, part := range sl.AllSTRING_LITERAL() {
		b.WriteString(stripStringQuotes(part.GetText()))
	}
	collate := ""
	if cl := sl.CollationName(); cl != nil {
		collate = cl.GetText()
	}
	return ast.NewLiteralExpr(ast.LiteralExprParams{
		Kind: ast.LitString, StrVal: b.String(),
		National: national, Charset: charset, Collate: collate, Span: l.span(sl),
	}), nil
}

func (l *lowerer) lowerDecimalLiteral(dl antlrgen.IDecimalLiteralContext, neg bool) (*ast.LiteralExpr, error) {
	return l.lowerDecimalLiteralAt(dl, neg, l.span(dl))
}

// lowerDecimalLiteralAt lowers dl with an explicit span, so a negative
// constant covers its '-' sign as well as the number.
func (l *lowerer) lowerDecimalLiteralAt(dl antlrgen.IDecimalLiteralContext, neg bool, span ast.Span) (*ast.LiteralExpr, error) {
	if dl == nil {
		return nil, l.unsupported("decimalLiteral", nil, "nil decimalLiteral")
	}
	kind := ast.LitInt
	text := dl.GetText()
	if dl.REAL_LITERAL() != nil {
		kind = ast.LitFloat
	}
	if neg {
		text = "-" + text
	}
	return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: kind, NumText: text, Span: span}), nil
}

func (l *lowerer) lowerBytesLiteral(bl antlrgen.IBytesLiteralContext) (*ast.LiteralExpr, error) {
	if bl == nil {
		return nil, l.unsupported("bytesLiteral", nil, "nil bytesLiteral")
	}
	text := bl.GetText()
	if len(text) < 3 {
		return nil, l.unsupported("bytesLiteral", bl, "malformed bytes literal "+text)
	}
	if bl.BASE64_LITERAL() != nil {
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitBytes, BytesKind: ast.BytesBase64, StrVal: stripStringQuotes(text[3:]), Span: l.span(bl)}), nil
	}
	return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitBytes, BytesKind: ast.BytesHex, StrVal: stripStringQuotes(text[1:]), Span: l.span(bl)}), nil
}

func (l *lowerer) lowerParam(pp antlrgen.IPreparedStatementParameterContext) (*ast.ParamExpr, error) {
	if pp == nil {
		return nil, l.unsupported("preparedStatementParameter", nil, "nil parameter")
	}
	if np := pp.NAMED_PARAMETER(); np != nil {
		text := np.GetText()
		if text == "" {
			return nil, l.unsupported("preparedStatementParameter", pp, "empty named parameter")
		}
		return ast.NewParamExpr(ast.ParamExprParams{Named: true, Prefix: text[0], Name: text[1:], Span: l.span(pp)}), nil
	}
	return ast.NewParamExpr(ast.ParamExprParams{Span: l.span(pp)}), nil
}

func (l *lowerer) lowerRecordConstructor(rc antlrgen.IRecordConstructorContext) (ast.Expr, error) {
	var typeName *ast.Ident
	if ot := rc.OfTypeClause(); ot != nil {
		id, err := l.lowerUid(ot.Uid())
		if err != nil {
			return nil, err
		}
		typeName = &id
	}
	if rc.STAR() != nil {
		var qual *ast.Ident
		if rc.Uid() != nil {
			q, err := l.lowerUid(rc.Uid())
			if err != nil {
				return nil, err
			}
			qual = &q
		}
		return ast.NewRecordConstructorExpr(ast.RecordConstructorExprParams{TypeName: typeName, Star: true, StarQualifier: qual, Span: l.span(rc)}), nil
	}
	fields, err := l.lowerNamedExprList(rc.AllExpressionWithOptionalName())
	if err != nil {
		return nil, err
	}
	if typeName == nil && len(fields) == 1 && !fields[0].HasAlias() {
		return ast.NewParenExpr(ast.ParenExprParams{Inner: fields[0].Expr(), Span: l.span(rc)}), nil
	}
	return ast.NewRecordConstructorExpr(ast.RecordConstructorExprParams{TypeName: typeName, Fields: fields, Span: l.span(rc)}), nil
}

func (l *lowerer) lowerArrayConstructor(ac antlrgen.IArrayConstructorContext) (*ast.ArrayConstructorExpr, error) {
	var elems []ast.Expr
	if exprs := ac.Expressions(); exprs != nil {
		all := exprs.AllExpression()
		elems = make([]ast.Expr, len(all))
		for i, e := range all {
			var err error
			elems[i], err = l.lowerExpr(e)
			if err != nil {
				return nil, err
			}
		}
	}
	return ast.NewArrayConstructorExpr(ast.ArrayConstructorExprParams{Elements: elems, Span: l.span(ac)}), nil
}

func (l *lowerer) lowerNamedExprList(list []antlrgen.IExpressionWithOptionalNameContext) ([]ast.NamedExpr, error) {
	out := make([]ast.NamedExpr, len(list))
	for i, item := range list {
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
		out[i] = ast.NewNamedExpr(ast.NamedExprParams{Expr: e, Alias: alias, HasAlias: hasAlias, Span: l.span(item)})
	}
	return out, nil
}

func (l *lowerer) parseComparisonOp(c antlrgen.IComparisonOperatorContext) (ast.BinaryOp, error) {
	switch {
	case c.IS() != nil:
		if c.NOT() != nil {
			return ast.OpIsNotDistinctFrom, nil
		}
		return ast.OpIsDistinctFrom, nil
	case c.LESS_SYMBOL() != nil && c.GREATER_SYMBOL() != nil:
		return ast.OpNeq, nil
	case c.EXCLAMATION_SYMBOL() != nil && c.EQUAL_SYMBOL() != nil:
		return ast.OpNeq, nil
	case c.LESS_SYMBOL() != nil && c.EQUAL_SYMBOL() != nil:
		return ast.OpLte, nil
	case c.GREATER_SYMBOL() != nil && c.EQUAL_SYMBOL() != nil:
		return ast.OpGte, nil
	case c.EQUAL_SYMBOL() != nil:
		return ast.OpEq, nil
	case c.LESS_SYMBOL() != nil:
		return ast.OpLt, nil
	case c.GREATER_SYMBOL() != nil:
		return ast.OpGt, nil
	default:
		return 0, l.unsupported("comparisonOperator", c, c.GetText())
	}
}

func (l *lowerer) parseMathOp(m antlrgen.IMathOperatorContext) (ast.BinaryOp, error) {
	switch {
	case m.PLUS() != nil:
		return ast.OpAdd, nil
	case m.MINUS() != nil:
		return ast.OpSub, nil
	case m.STAR() != nil:
		return ast.OpMul, nil
	case m.DIVIDE() != nil:
		return ast.OpDiv, nil
	case m.MODULE() != nil:
		return ast.OpMod, nil
	case m.DIV() != nil:
		return ast.OpIntDiv, nil
	case m.MOD() != nil:
		return ast.OpModWord, nil
	default:
		return 0, l.unsupported("mathOperator", m, m.GetText())
	}
}

func (l *lowerer) parseBitOp(b antlrgen.IBitOperatorContext) (ast.BinaryOp, error) {
	switch {
	case len(b.AllLESS_SYMBOL()) == 2:
		return ast.OpShiftLeft, nil
	case len(b.AllGREATER_SYMBOL()) == 2:
		return ast.OpShiftRight, nil
	case b.BIT_AND_OP() != nil:
		return ast.OpBitAnd, nil
	case b.BIT_OR_OP() != nil:
		return ast.OpBitOr, nil
	case b.BIT_XOR_OP() != nil:
		return ast.OpBitXor, nil
	default:
		return 0, l.unsupported("bitOperator", b, b.GetText())
	}
}

func (l *lowerer) parseLogicalOp(lo antlrgen.ILogicalOperatorContext) (ast.BinaryOp, error) {
	switch {
	case lo.AND() != nil || len(lo.AllBIT_AND_OP()) == 2:
		return ast.OpAnd, nil
	case lo.OR() != nil || len(lo.AllBIT_OR_OP()) == 2:
		return ast.OpOr, nil
	case lo.XOR() != nil:
		return ast.OpXor, nil
	default:
		return 0, l.unsupported("logicalOperator", lo, lo.GetText())
	}
}

func stripStringQuotes(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
	}
	return strings.ReplaceAll(s, "''", "'")
}
