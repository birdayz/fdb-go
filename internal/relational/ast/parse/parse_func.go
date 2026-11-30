package parse

import (
	"fmt"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
)

func (l *lowerer) lowerFunctionCall(fc antlrgen.IFunctionCallContext) (ast.Expr, error) {
	switch f := fc.(type) {
	case *antlrgen.AggregateFunctionCallContext:
		return liftExpr(l.lowerAggregateFunc(f.AggregateWindowedFunction()))
	case *antlrgen.NonAggregateFunctionCallContext:
		return liftExpr(l.lowerNonAggregateFunc(f.NonAggregateWindowedFunction()))
	case *antlrgen.SpecificFunctionCallContext:
		return l.lowerSpecificFunction(f.SpecificFunction())
	case *antlrgen.ScalarFunctionCallContext:
		args, err := l.lowerFunctionArgs(f.FunctionArgs())
		if err != nil {
			return nil, err
		}
		name := ast.NewIdent(unicode15.ToUpperString(f.ScalarFunctionName().GetText()), false)
		return ast.NewFuncCallExpr(ast.FuncCallExprParams{
			Kind: ast.FuncBuiltin, Name: name, Args: args, ArgList: f.FunctionArgs() != nil, Span: l.span(f),
		}), nil
	case *antlrgen.UserDefinedScalarFunctionCallContext:
		nameNode := f.UserDefinedScalarFunctionName()
		var name ast.Ident
		if nameNode.DOUBLE_QUOTE_ID() != nil {
			text := nameNode.DOUBLE_QUOTE_ID().GetText()
			name = ast.NewIdent(text[1:len(text)-1], true)
		} else {
			name = ast.NewIdent(nameNode.GetText(), false)
		}
		args, err := l.lowerNamedOrUnnamedArgs(f.NamedOrUnnamedFunctionArgs())
		if err != nil {
			return nil, err
		}
		return ast.NewFuncCallExpr(ast.FuncCallExprParams{Kind: ast.FuncUserDefined, Name: name, Args: args, Span: l.span(f)}), nil
	default:
		return nil, l.unsupported("functionCall", fc, fmt.Sprintf("unhandled %T", fc))
	}
}

func (l *lowerer) lowerAggregateFunc(awf antlrgen.IAggregateWindowedFunctionContext) (*ast.FuncCallExpr, error) {
	if awf == nil {
		return nil, l.unsupported("aggregateWindowedFunction", nil, "nil aggregate")
	}
	name := ast.NewIdent(unicode15.ToUpperString(awf.GetFunctionName().GetText()), false)
	fn := ast.FuncCallExprParams{
		Kind:     ast.FuncAggregate,
		Name:     name,
		Star:     awf.GetStarArg() != nil,
		Distinct: awf.DISTINCT() != nil,
		All:      awf.ALL() != nil,
		Span:     l.span(awf),
	}
	if awf.FunctionArg() != nil {
		v, err := l.lowerExpr(awf.FunctionArg().Expression())
		if err != nil {
			return nil, err
		}
		fn.Args = []ast.FuncArg{ast.NewFuncArg(ast.FuncArgParams{Value: v, Span: l.span(awf.FunctionArg())})}
	} else if awf.FunctionArgs() != nil {
		var err error
		fn.ArgList = true
		fn.Args, err = l.lowerFunctionArgs(awf.FunctionArgs())
		if err != nil {
			return nil, err
		}
	}
	if nt := awf.NullTreatmentClause(); nt != nil {
		if nt.IGNORE() != nil {
			fn.NullTreatment = ast.NullTreatmentIgnore
		} else if nt.RESPECT() != nil {
			fn.NullTreatment = ast.NullTreatmentRespect
		}
	}
	var err error
	if awf.OrderByClause() != nil {
		fn.OrderBy, err = l.lowerOrderByClause(awf.OrderByClause())
	} else if len(awf.AllOrderByExpression()) > 0 {
		fn.OrderBy, err = l.lowerOrderByExpressions(awf.AllOrderByExpression())
	}
	if err != nil {
		return nil, err
	}
	if al := awf.AggregateLimitClause(); al != nil {
		fn.Limit, err = l.lowerDecimalLiteral(al.DecimalLiteral(), false)
		if err != nil {
			return nil, err
		}
	}
	if awf.SEPARATOR() != nil && awf.STRING_LITERAL() != nil {
		fn.HasSeparator = true
		fn.Separator = stripStringQuotes(awf.STRING_LITERAL().GetText())
	}
	if awf.OverClause() != nil {
		fn.Over, err = l.lowerOverClause(awf.OverClause())
		if err != nil {
			return nil, err
		}
	}
	return ast.NewFuncCallExpr(fn), nil
}

func (l *lowerer) lowerNonAggregateFunc(nawf antlrgen.INonAggregateWindowedFunctionContext) (*ast.FuncCallExpr, error) {
	name := ast.NewIdent(unicode15.ToUpperString(nawf.GetFunctionName().GetText()), false)
	var args []ast.FuncArg
	if nawf.Expression() != nil {
		e, err := l.lowerExpr(nawf.Expression())
		if err != nil {
			return nil, err
		}
		args = append(args, ast.NewFuncArg(ast.FuncArgParams{Value: e, Span: e.Pos()}))
	}
	for _, dl := range nawf.AllDecimalLiteral() {
		lit, err := l.lowerDecimalLiteral(dl, false)
		if err != nil {
			return nil, err
		}
		args = append(args, ast.NewFuncArg(ast.FuncArgParams{Value: lit, Span: lit.Pos()}))
	}
	over, err := l.lowerOverClause(nawf.OverClause())
	if err != nil {
		return nil, err
	}
	return ast.NewFuncCallExpr(ast.FuncCallExprParams{Kind: ast.FuncWindow, Name: name, Args: args, Over: over, Span: l.span(nawf)}), nil
}

func (l *lowerer) lowerOverClause(oc antlrgen.IOverClauseContext) (*ast.WindowSpec, error) {
	if oc == nil {
		return nil, nil
	}
	if oc.WindowSpec() == nil {
		wn, err := l.lowerUid(oc.WindowName().Uid())
		if err != nil {
			return nil, err
		}
		spec := ast.NewWindowSpec(ast.WindowSpecParams{WindowName: &wn, Span: l.span(oc)})
		return &spec, nil
	}
	ws := oc.WindowSpec()
	out := ast.WindowSpecParams{HasParens: true, Span: l.span(oc)}
	if ws.WindowName() != nil {
		wn, err := l.lowerUid(ws.WindowName().Uid())
		if err != nil {
			return nil, err
		}
		out.WindowName = &wn
	}
	if pc := ws.PartitionClause(); pc != nil {
		fids := pc.AllFullId()
		out.PartitionBy = make([]ast.QualifiedName, len(fids))
		for i, fid := range fids {
			var err error
			out.PartitionBy[i], err = l.lowerFullId(fid)
			if err != nil {
				return nil, err
			}
		}
	}
	var err error
	out.OrderBy, err = l.lowerOrderByClause(ws.OrderByClause())
	if err != nil {
		return nil, err
	}
	if wo := ws.WindowOptionsClause(); wo != nil {
		for _, opt := range wo.AllWindowOption() {
			if opt.EF_SEARCH() == nil || opt.GetEfSearch() == nil {
				return nil, l.unsupported("windowOption", opt, opt.GetText())
			}
			out.EfSearch = append(out.EfSearch, opt.GetEfSearch().GetText())
		}
	}
	spec := ast.NewWindowSpec(out)
	return &spec, nil
}

func (l *lowerer) lowerSpecificFunction(sf antlrgen.ISpecificFunctionContext) (ast.Expr, error) {
	switch s := sf.(type) {
	case *antlrgen.SimpleFunctionCallContext:
		name := ast.NewIdent(unicode15.ToUpperString(s.GetStart().GetText()), false)
		return ast.NewFuncCallExpr(ast.FuncCallExprParams{Kind: ast.FuncSpecific, Name: name, Niladic: true, Span: l.span(s)}), nil
	case *antlrgen.DataTypeFunctionCallContext:
		return liftExpr(l.lowerDataTypeFunc(s))
	case *antlrgen.ValuesFunctionCallContext:
		col, err := l.lowerFullId(s.FullColumnName().FullId())
		if err != nil {
			return nil, err
		}
		return ast.NewValuesFuncExpr(ast.ValuesFuncExprParams{Column: col, Span: l.span(s)}), nil
	case *antlrgen.CaseFunctionCallContext:
		return liftExpr(l.lowerCaseExpr(nil, s.AllCaseFuncAlternative(), s.GetElseArg(), l.span(s)))
	case *antlrgen.CaseExpressionFunctionCallContext:
		subj, err := l.lowerExpr(s.Expression())
		if err != nil {
			return nil, err
		}
		return liftExpr(l.lowerCaseExpr(subj, s.AllCaseFuncAlternative(), s.GetElseArg(), l.span(s)))
	case *antlrgen.CharFunctionCallContext:
		args, err := l.lowerFunctionArgs(s.FunctionArgs())
		if err != nil {
			return nil, err
		}
		cs := ""
		if s.CharsetName() != nil {
			cs = s.CharsetName().GetText()
		}
		return ast.NewFuncCallExpr(ast.FuncCallExprParams{Kind: ast.FuncSpecific, Name: ast.NewIdent("CHAR", false), Args: args, ArgList: true, UsingCharset: cs, Span: l.span(s)}), nil
	case *antlrgen.PositionFunctionCallContext:
		sub, err := l.lowerStrOrExpr(s.GetPositionString(), s.GetPositionExpression())
		if err != nil {
			return nil, err
		}
		tgt, err := l.lowerStrOrExpr(s.GetInString(), s.GetInExpression())
		if err != nil {
			return nil, err
		}
		return ast.NewPositionExpr(ast.PositionExprParams{Substr: sub, Target: tgt, Span: l.span(s)}), nil
	case *antlrgen.SubstrFunctionCallContext:
		return liftExpr(l.lowerSubstrFunc(s))
	case *antlrgen.TrimFunctionCallContext:
		return liftExpr(l.lowerTrimFunc(s))
	case *antlrgen.ExtractFunctionCallContext:
		src, err := l.lowerStrOrExpr(s.GetSourceString(), s.GetSourceExpression())
		if err != nil {
			return nil, err
		}
		return ast.NewExtractExpr(ast.ExtractExprParams{Unit: unicode15.ToUpperString(s.IntervalType().GetText()), Source: src, Span: l.span(s)}), nil
	default:
		return nil, l.unsupported("specificFunction", sf, fmt.Sprintf("unhandled %T", sf))
	}
}

func (l *lowerer) lowerDataTypeFunc(s *antlrgen.DataTypeFunctionCallContext) (*ast.CastExpr, error) {
	inner, err := l.lowerExpr(s.Expression())
	if err != nil {
		return nil, err
	}
	isConvert := s.CONVERT() != nil
	if isConvert && s.USING() != nil {
		return ast.NewCastExpr(ast.CastExprParams{
			Expr: inner, IsConvert: true,
			UsingCharset: s.CharsetName().GetText(), Span: l.span(s),
		}), nil
	}
	dt := s.ConvertedDataType()
	typ, err := l.lowerPrimitiveType(dt.PrimitiveType())
	if err != nil {
		return nil, err
	}
	typ = typ.WithArray(dt.ARRAY() != nil).WithSpan(l.span(dt))
	return ast.NewCastExpr(ast.CastExprParams{Expr: inner, TargetType: typ, IsConvert: isConvert, Span: l.span(s)}), nil
}

func (l *lowerer) lowerCaseExpr(subj ast.Expr, alts []antlrgen.ICaseFuncAlternativeContext, elseArg antlrgen.IFunctionArgContext, span ast.Span) (*ast.CaseExpr, error) {
	whens := make([]ast.CaseWhen, len(alts))
	for i, alt := range alts {
		cond, err := l.lowerExpr(alt.GetCondition().Expression())
		if err != nil {
			return nil, err
		}
		then, err := l.lowerExpr(alt.GetConsequent().Expression())
		if err != nil {
			return nil, err
		}
		whens[i] = ast.NewCaseWhen(ast.CaseWhenParams{Cond: cond, Then: then, Span: l.span(alt)})
	}
	var elseExpr ast.Expr
	if elseArg != nil {
		var err error
		elseExpr, err = l.lowerExpr(elseArg.Expression())
		if err != nil {
			return nil, err
		}
	}
	return ast.NewCaseExpr(ast.CaseExprParams{Subject: subj, Whens: whens, Else: elseExpr, Span: span}), nil
}

func (l *lowerer) lowerSubstrFunc(s *antlrgen.SubstrFunctionCallContext) (*ast.SubstrExpr, error) {
	src, err := l.lowerStrOrExpr(s.GetSourceString(), s.GetSourceExpression())
	if err != nil {
		return nil, err
	}
	from, err := l.lowerDecOrExpr(s.GetFromDecimal(), s.GetFromExpression())
	if err != nil {
		return nil, err
	}
	var forExpr ast.Expr
	if s.GetForDecimal() != nil || s.GetForExpression() != nil {
		forExpr, err = l.lowerDecOrExpr(s.GetForDecimal(), s.GetForExpression())
		if err != nil {
			return nil, err
		}
	}
	kw := unicode15.ToUpperString(s.GetStart().GetText())
	return ast.NewSubstrExpr(ast.SubstrExprParams{Keyword: kw, Source: src, From: from, For: forExpr, Span: l.span(s)}), nil
}

func (l *lowerer) lowerTrimFunc(s *antlrgen.TrimFunctionCallContext) (*ast.TrimExpr, error) {
	mode := ast.TrimDefault
	switch {
	case s.BOTH() != nil:
		mode = ast.TrimBoth
	case s.LEADING() != nil:
		mode = ast.TrimLeading
	case s.TRAILING() != nil:
		mode = ast.TrimTrailing
	}
	var ch ast.Expr
	var err error
	if s.GetSourceString() != nil || s.GetSourceExpression() != nil {
		ch, err = l.lowerStrOrExpr(s.GetSourceString(), s.GetSourceExpression())
		if err != nil {
			return nil, err
		}
	}
	tgt, err := l.lowerStrOrExpr(s.GetFromString(), s.GetFromExpression())
	if err != nil {
		return nil, err
	}
	return ast.NewTrimExpr(ast.TrimExprParams{Mode: mode, Char: ch, Target: tgt, Span: l.span(s)}), nil
}

func (l *lowerer) lowerStrOrExpr(sl antlrgen.IStringLiteralContext, ex antlrgen.IExpressionContext) (ast.Expr, error) {
	if sl != nil {
		return liftExpr(l.lowerStringLiteral(sl))
	}
	return l.lowerExpr(ex)
}

func (l *lowerer) lowerDecOrExpr(dl antlrgen.IDecimalLiteralContext, ex antlrgen.IExpressionContext) (ast.Expr, error) {
	if dl != nil {
		return liftExpr(l.lowerDecimalLiteral(dl, false))
	}
	return l.lowerExpr(ex)
}

func (l *lowerer) lowerFunctionArgs(fa antlrgen.IFunctionArgsContext) ([]ast.FuncArg, error) {
	if fa == nil {
		return nil, nil
	}
	all := fa.AllFunctionArg()
	out := make([]ast.FuncArg, len(all))
	for i, a := range all {
		e, err := l.lowerExpr(a.Expression())
		if err != nil {
			return nil, err
		}
		out[i] = ast.NewFuncArg(ast.FuncArgParams{Value: e, Span: l.span(a)})
	}
	return out, nil
}

func (l *lowerer) lowerNamedOrUnnamedArgs(ctx antlrgen.INamedOrUnnamedFunctionArgsContext) ([]ast.FuncArg, error) {
	if ctx == nil {
		return nil, nil
	}
	if named := ctx.AllNamedFunctionArg(); len(named) > 0 {
		out := make([]ast.FuncArg, len(named))
		for i, na := range named {
			k, err := l.lowerUid(na.GetKey())
			if err != nil {
				return nil, err
			}
			v, err := l.lowerExpr(na.GetValue())
			if err != nil {
				return nil, err
			}
			out[i] = ast.NewFuncArg(ast.FuncArgParams{Name: &k, Value: v, Span: l.span(na)})
		}
		return out, nil
	}
	pos := ctx.AllFunctionArg()
	out := make([]ast.FuncArg, len(pos))
	for i, a := range pos {
		e, err := l.lowerExpr(a.Expression())
		if err != nil {
			return nil, err
		}
		out[i] = ast.NewFuncArg(ast.FuncArgParams{Value: e, Span: l.span(a)})
	}
	return out, nil
}
