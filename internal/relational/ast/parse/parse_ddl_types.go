package parse

import (
	"fmt"
	"strconv"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
)

func (l *lowerer) lowerColumnDefs(defs []antlrgen.IColumnDefinitionContext) ([]ast.ColumnDef, error) {
	out := make([]ast.ColumnDef, len(defs))
	for i, cd := range defs {
		name, err := l.lowerUid(cd.Uid())
		if err != nil {
			return nil, err
		}
		typ, err := l.lowerColumnType(cd.ColumnType(), cd.ARRAY() != nil)
		if err != nil {
			return nil, err
		}
		notNull, explicitNull := false, false
		if cc := cd.ColumnConstraint(); cc != nil {
			if nc, ok := cc.(*antlrgen.NullColumnConstraintContext); ok && nc.NullNotnull() != nil {
				if nc.NullNotnull().NOT() != nil {
					notNull = true
				} else {
					explicitNull = true
				}
			}
		}
		out[i] = ast.NewColumnDef(ast.ColumnDefParams{Name: name, Type: typ, NotNull: notNull, ExplicitNull: explicitNull, Span: l.span(cd)})
	}
	return out, nil
}

func (l *lowerer) lowerColumnType(ct antlrgen.IColumnTypeContext, isArray bool) (ast.ColumnType, error) {
	if ct == nil {
		return ast.ColumnType{}, l.unsupported("columnType", nil, "nil columnType")
	}
	if ct.PrimitiveType() != nil {
		typ, err := l.lowerPrimitiveType(ct.PrimitiveType())
		if err != nil {
			return ast.ColumnType{}, err
		}
		return typ.WithArray(isArray).WithSpan(l.span(ct)), nil
	}
	custom, err := l.lowerUid(ct.GetCustomType())
	if err != nil {
		return ast.ColumnType{}, err
	}
	return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeCustom, CustomName: custom, Array: isArray, Span: l.span(ct)}), nil
}

func (l *lowerer) lowerFunctionColumnType(ct antlrgen.IFunctionColumnTypeContext) (ast.ColumnType, error) {
	if ct == nil {
		return ast.ColumnType{}, l.unsupported("functionColumnType", nil, "nil type")
	}
	isArray := ct.ARRAY() != nil
	if ct.PrimitiveType() != nil {
		typ, err := l.lowerPrimitiveType(ct.PrimitiveType())
		if err != nil {
			return ast.ColumnType{}, err
		}
		return typ.WithArray(isArray).WithSpan(l.span(ct)), nil
	}
	custom, err := l.lowerUid(ct.GetCustomType())
	if err != nil {
		return ast.ColumnType{}, err
	}
	return ast.NewColumnType(ast.ColumnTypeParams{
		Kind: ast.TypeCustom, CustomName: custom,
		TypeKeyword: ct.TYPE() != nil, Array: isArray, Span: l.span(ct),
	}), nil
}

func (l *lowerer) lowerPrimitiveType(pt antlrgen.IPrimitiveTypeContext) (ast.ColumnType, error) {
	switch {
	case pt.BOOLEAN() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeBoolean, Span: l.span(pt)}), nil
	case pt.INTEGER() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeInteger, Span: l.span(pt)}), nil
	case pt.BIGINT() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeBigInt, Span: l.span(pt)}), nil
	case pt.FLOAT() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeFloat, Span: l.span(pt)}), nil
	case pt.DOUBLE() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeDouble, Span: l.span(pt)}), nil
	case pt.STRING() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeString, Span: l.span(pt)}), nil
	case pt.BYTES() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeBytes, Span: l.span(pt)}), nil
	case pt.UUID() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeUUID, Span: l.span(pt)}), nil
	case pt.DATE() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeDate, Span: l.span(pt)}), nil
	case pt.TIMESTAMP() != nil:
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeTimestamp, Span: l.span(pt)}), nil
	case pt.VectorType() != nil:
		vt := pt.VectorType()
		dims, err := strconv.ParseInt(vt.GetDimensions().GetText(), 10, 64)
		if err != nil {
			return ast.ColumnType{}, l.unsupported("vectorType", vt, err.Error())
		}
		elem := ast.VecFloat
		et := vt.VectorElementType()
		switch {
		case et.HALF() != nil:
			elem = ast.VecHalf
		case et.DOUBLE() != nil:
			elem = ast.VecDouble
		case et.FLOAT() != nil:
			elem = ast.VecFloat
		default:
			return ast.ColumnType{}, l.unsupported("vectorElementType", et, et.GetText())
		}
		return ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeVector, VectorDims: dims, VectorElem: elem, Span: l.span(pt)}), nil
	default:
		return ast.ColumnType{}, l.unsupported("primitiveType", pt, pt.GetText())
	}
}

func (l *lowerer) lowerStoredQueryDef(sq antlrgen.IStoredQueryDefinitionContext, span ast.Span) (*ast.StoredQueryDef, error) {
	name, err := l.lowerUid(sq.GetQueryName())
	if err != nil {
		return nil, err
	}
	var decls []ast.DeclaredFunctionDef
	if db := sq.DeclareBlock(); db != nil {
		for _, df := range db.AllDeclaredFunction() {
			fname, err := l.lowerUid(df.GetFunctionName())
			if err != nil {
				return nil, err
			}
			params, err := l.lowerFuncParams(df.SqlParameterDeclarationList())
			if err != nil {
				return nil, err
			}
			q, err := l.lowerQuery(df.GetFunctionBody())
			if err != nil {
				return nil, err
			}
			decls = append(decls, ast.NewDeclaredFunctionDef(ast.DeclaredFunctionDefParams{Name: fname, Params: params, Query: q, Span: l.span(df)}))
		}
	}
	q, err := l.lowerQuery(sq.GetStoredQuery())
	if err != nil {
		return nil, err
	}
	return ast.NewStoredQueryDef(ast.StoredQueryDefParams{Name: name, Declared: decls, Query: q, Span: span}), nil
}

func (l *lowerer) lowerCreateTempFunction(c antlrgen.ICreateTempFunctionContext) (*ast.CreateTempFunctionStmt, error) {
	tf := c.TempSqlInvokedFunction()
	fn, err := l.lowerFunctionSpecAndBody(tf.FunctionSpecification(), tf.RoutineBody(), true, l.span(tf))
	if err != nil {
		return nil, err
	}
	return ast.NewCreateTempFunctionStmt(ast.CreateTempFunctionStmtParams{OrReplace: c.OR() != nil, Func: fn, Span: l.span(c)}), nil
}

func (l *lowerer) lowerDropTempFunction(d antlrgen.IDropTempFunctionContext) (*ast.DropTempFunctionStmt, error) {
	name, err := l.lowerFullId(d.GetSchemaQualifiedRoutineName())
	if err != nil {
		return nil, err
	}
	return ast.NewDropTempFunctionStmt(ast.DropTempFunctionStmtParams{IfExists: d.IF() != nil, Name: name, Span: l.span(d)}), nil
}

func (l *lowerer) lowerFunctionSpecAndBody(spec antlrgen.IFunctionSpecificationContext, body antlrgen.IRoutineBodyContext, onCommitDrop bool, span ast.Span) (*ast.FunctionDef, error) {
	name, err := l.lowerFullId(spec.GetSchemaQualifiedRoutineName())
	if err != nil {
		return nil, err
	}
	params, err := l.lowerFuncParams(spec.SqlParameterDeclarationList())
	if err != nil {
		return nil, err
	}
	ret, err := l.lowerReturnsClause(spec.ReturnsClause())
	if err != nil {
		return nil, err
	}
	fn := ast.FunctionDefParams{
		Name: name, Params: params, Returns: ret,
		StaticDispatch: spec.DispatchClause() != nil, OnCommitDrop: onCommitDrop, Span: span,
	}
	applyRoutineCharacteristics(&fn, spec.RoutineCharacteristics())
	switch b := body.(type) {
	case *antlrgen.StatementBodyContext:
		fn.BodyQuery, err = l.lowerQueryTerm(b.QueryTerm())
		if err != nil {
			return nil, err
		}
	case *antlrgen.UserDefinedMacroFunctionStatementBodyContext:
		fn.BodyReturnKeyword = b.RETURN() != nil
		fn.BodyExpr, err = l.lowerExpr(b.Expression())
		if err != nil {
			return nil, err
		}
	default:
		return nil, l.unsupported("routineBody", body, fmt.Sprintf("unhandled %T", body))
	}
	return ast.NewFunctionDef(fn), nil
}

func applyRoutineCharacteristics(fn *ast.FunctionDefParams, rc antlrgen.IRoutineCharacteristicsContext) {
	if rc == nil {
		return
	}
	if lc := rc.LanguageClause(); lc != nil && lc.LanguageName() != nil {
		fn.Language = unicode15.ToUpperString(lc.LanguageName().GetText())
	}
	if ps := rc.ParameterStyle(); ps != nil {
		fn.HasParamStyle = true
		if ps.SQL() != nil {
			fn.ParamStyle = "SQL"
		} else if ps.GENERAL() != nil {
			fn.ParamStyle = "GENERAL"
		}
	}
	if dc := rc.DeterministicCharacteristic(); dc != nil {
		det := dc.NOT() == nil
		fn.Deterministic = &det
	}
	if nc := rc.NullCallClause(); nc != nil {
		if nc.RETURNS() != nil {
			fn.NullCall = "RETURNS NULL ON NULL INPUT"
		} else if nc.CALLED() != nil {
			fn.NullCall = "CALLED ON NULL INPUT"
		}
	}
}

func (l *lowerer) lowerFuncParams(list antlrgen.ISqlParameterDeclarationListContext) ([]ast.FuncParamDef, error) {
	if list == nil || list.SqlParameterDeclarations() == nil {
		return nil, nil
	}
	all := list.SqlParameterDeclarations().AllSqlParameterDeclaration()
	out := make([]ast.FuncParamDef, len(all))
	for i, pd := range all {
		mode := ast.ParamModeDefault
		if pm := pd.ParameterMode(); pm != nil {
			switch {
			case pm.IN() != nil:
				mode = ast.ParamModeIn
			case pm.OUT() != nil:
				mode = ast.ParamModeOut
			case pm.INOUT() != nil:
				mode = ast.ParamModeInOut
			}
		}
		var namePtr *ast.Ident
		if pd.GetSqlParameterName() != nil {
			id, err := l.lowerUid(pd.GetSqlParameterName())
			if err != nil {
				return nil, err
			}
			namePtr = &id
		}
		typ, err := l.lowerFunctionColumnType(pd.GetParameterType())
		if err != nil {
			return nil, err
		}
		var defExpr ast.Expr
		if pd.GetParameterDefault() != nil {
			defExpr, err = l.lowerExpr(pd.GetParameterDefault())
			if err != nil {
				return nil, err
			}
		}
		out[i] = ast.NewFuncParamDef(ast.FuncParamDefParams{Mode: mode, Name: namePtr, Type: typ, Default: defExpr, Span: l.span(pd)})
	}
	return out, nil
}

func (l *lowerer) lowerReturnsClause(rc antlrgen.IReturnsClauseContext) (*ast.FuncReturnType, error) {
	if rc == nil {
		return nil, nil
	}
	rt := rc.ReturnsType()
	if rt.ReturnsTableType() != nil {
		els := rt.ReturnsTableType().TableFunctionColumnList().AllTableFunctionColumnListElement()
		cols := make([]ast.TableFuncColumn, len(els))
		for i, el := range els {
			name, err := l.lowerUid(el.GetColumnName())
			if err != nil {
				return nil, err
			}
			typ, err := l.lowerColumnType(el.GetColumnDataType(), false)
			if err != nil {
				return nil, err
			}
			cols[i] = ast.NewTableFuncColumn(ast.TableFuncColumnParams{Name: name, Type: typ, Span: l.span(el)})
		}
		rt := ast.NewFuncReturnType(ast.FuncReturnTypeParams{TableCols: cols, Span: l.span(rc)})
		return &rt, nil
	}
	typ, err := l.lowerColumnType(rt.GetReturnsDataType(), rt.ARRAY() != nil)
	if err != nil {
		return nil, err
	}
	out := ast.NewFuncReturnType(ast.FuncReturnTypeParams{DataType: &typ, Span: l.span(rc)})
	return &out, nil
}
