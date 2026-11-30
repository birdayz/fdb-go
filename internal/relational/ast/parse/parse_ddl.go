package parse

import (
	"fmt"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
)

func (l *lowerer) lowerDDLStatement(ddl antlrgen.IDdlStatementContext) (ast.DDLStatement, error) {
	switch {
	case ddl.CreateStatement() != nil:
		return l.lowerCreateStatement(ddl.CreateStatement())
	case ddl.DropStatement() != nil:
		return l.lowerDropStatement(ddl.DropStatement())
	case ddl.CreateTempFunction() != nil:
		return liftDDL(l.lowerCreateTempFunction(ddl.CreateTempFunction()))
	case ddl.DropTempFunction() != nil:
		return liftDDL(l.lowerDropTempFunction(ddl.DropTempFunction()))
	default:
		return nil, l.unsupported("ddlStatement", ddl, fmt.Sprintf("unhandled %T", ddl))
	}
}

func (l *lowerer) lowerCreateStatement(cs antlrgen.ICreateStatementContext) (ast.DDLStatement, error) {
	switch c := cs.(type) {
	case *antlrgen.CreateDatabaseStatementContext:
		p, err := l.lowerUid(c.Path().Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewCreateDatabaseStmt(ast.CreateDatabaseStmtParams{Path: p, Span: l.span(c)}), nil
	case *antlrgen.CreateSchemaStatementContext:
		sch, err := l.lowerUid(c.SchemaId().Path().Uid())
		if err != nil {
			return nil, err
		}
		tmpl, err := l.lowerUid(c.SchemaTemplateId().Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewCreateSchemaStmt(ast.CreateSchemaStmtParams{Schema: sch, Template: tmpl, Span: l.span(c)}), nil
	case *antlrgen.CreateSchemaTemplateStatementContext:
		return liftDDL(l.lowerCreateSchemaTemplate(c))
	default:
		return nil, l.unsupported("createStatement", cs, fmt.Sprintf("unhandled %T", cs))
	}
}

func (l *lowerer) lowerDropStatement(ds antlrgen.IDropStatementContext) (ast.DDLStatement, error) {
	switch d := ds.(type) {
	case *antlrgen.DropDatabaseStatementContext:
		p, err := l.lowerUid(d.Path().Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewDropDatabaseStmt(ast.DropDatabaseStmtParams{IfExists: d.IfExists() != nil, Path: p, Span: l.span(d)}), nil
	case *antlrgen.DropSchemaTemplateStatementContext:
		nm, err := l.lowerUid(d.Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewDropSchemaTemplateStmt(ast.DropSchemaTemplateStmtParams{IfExists: d.IfExists() != nil, Name: nm, Span: l.span(d)}), nil
	case *antlrgen.DropSchemaStatementContext:
		sch, err := l.lowerUid(d.Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewDropSchemaStmt(ast.DropSchemaStmtParams{IfExists: d.IfExists() != nil, Schema: sch, Span: l.span(d)}), nil
	default:
		return nil, l.unsupported("dropStatement", ds, fmt.Sprintf("unhandled %T", ds))
	}
}

func (l *lowerer) lowerCreateSchemaTemplate(c *antlrgen.CreateSchemaTemplateStatementContext) (*ast.CreateSchemaTemplateStmt, error) {
	name, err := l.lowerUid(c.SchemaTemplateId().Uid())
	if err != nil {
		return nil, err
	}
	allClauses := c.AllTemplateClause()
	clauses := make([]ast.TemplateClause, len(allClauses))
	for i, tc := range allClauses {
		clauses[i], err = l.lowerTemplateClause(tc)
		if err != nil {
			return nil, err
		}
	}
	var opts []ast.TemplateOption
	if oc := c.OptionsClause(); oc != nil {
		for _, opt := range oc.AllOption() {
			o, err := l.lowerTemplateOption(opt)
			if err != nil {
				return nil, err
			}
			opts = append(opts, o)
		}
	}
	return ast.NewCreateSchemaTemplateStmt(ast.CreateSchemaTemplateStmtParams{Name: name, Clauses: clauses, Options: opts, Span: l.span(c)}), nil
}

func (l *lowerer) lowerTemplateOption(opt antlrgen.IOptionContext) (ast.TemplateOption, error) {
	val := opt.BooleanLiteral().TRUE() != nil
	var kind ast.TemplateOptionKind
	switch {
	case opt.ENABLE_LONG_ROWS() != nil:
		kind = ast.TmplOptEnableLongRows
	case opt.INTERMINGLE_TABLES() != nil:
		kind = ast.TmplOptIntermingleTables
	case opt.STORE_ROW_VERSIONS() != nil:
		kind = ast.TmplOptStoreRowVersions
	default:
		return ast.TemplateOption{}, l.unsupported("option", opt, opt.GetText())
	}
	return ast.NewTemplateOption(ast.TemplateOptionParams{Kind: kind, Value: val, Span: l.span(opt)}), nil
}

func (l *lowerer) lowerTemplateClause(tc antlrgen.ITemplateClauseContext) (ast.TemplateClause, error) {
	switch {
	case tc.StructDefinition() != nil:
		sd := tc.StructDefinition()
		name, err := l.lowerUid(sd.Uid())
		if err != nil {
			return nil, err
		}
		cols, err := l.lowerColumnDefs(sd.AllColumnDefinition())
		if err != nil {
			return nil, err
		}
		return ast.NewStructDef(ast.StructDefParams{Name: name, Columns: cols, Span: l.span(tc)}), nil
	case tc.TableDefinition() != nil:
		return liftTemplate(l.lowerTableDef(tc.TableDefinition(), l.span(tc)))
	case tc.EnumDefinition() != nil:
		ed := tc.EnumDefinition()
		name, err := l.lowerUid(ed.Uid())
		if err != nil {
			return nil, err
		}
		strNodes := ed.AllSTRING_LITERAL()
		vals := make([]string, len(strNodes))
		for i, sn := range strNodes {
			vals[i] = stripStringQuotes(sn.GetText())
		}
		return ast.NewEnumDef(ast.EnumDefParams{Name: name, Values: vals, Span: l.span(tc)}), nil
	case tc.IndexDefinition() != nil:
		return liftTemplate(l.lowerIndexDef(tc.IndexDefinition(), l.span(tc)))
	case tc.ViewDefinition() != nil:
		vd := tc.ViewDefinition()
		name, err := l.lowerFullId(vd.GetViewName())
		if err != nil {
			return nil, err
		}
		q, err := l.lowerQuery(vd.GetViewQuery())
		if err != nil {
			return nil, err
		}
		return ast.NewViewDef(ast.ViewDefParams{Name: name, Query: q, Span: l.span(tc)}), nil
	case tc.SqlInvokedFunction() != nil:
		fn := tc.SqlInvokedFunction()
		return liftTemplate(l.lowerFunctionSpecAndBody(fn.FunctionSpecification(), fn.RoutineBody(), false, l.span(tc)))
	case tc.StoredQueryDefinition() != nil:
		return liftTemplate(l.lowerStoredQueryDef(tc.StoredQueryDefinition(), l.span(tc)))
	default:
		return nil, l.unsupported("templateClause", tc, fmt.Sprintf("unhandled %T", tc))
	}
}

func (l *lowerer) lowerTableDef(td antlrgen.ITableDefinitionContext, span ast.Span) (*ast.TableDef, error) {
	name, err := l.lowerUid(td.Uid())
	if err != nil {
		return nil, err
	}
	cols, err := l.lowerColumnDefs(td.AllColumnDefinition())
	if err != nil {
		return nil, err
	}
	pkd := td.PrimaryKeyDefinition()
	if pkd.SINGLE() != nil {
		return ast.NewTableDef(ast.TableDefParams{Name: name, Columns: cols, SingleRowOnly: true, Span: span}), nil
	}
	fids := pkd.FullIdList().AllFullId()
	pk := make([]ast.QualifiedName, len(fids))
	for i, fid := range fids {
		pk[i], err = l.lowerFullId(fid)
		if err != nil {
			return nil, err
		}
	}
	return ast.NewTableDef(ast.TableDefParams{Name: name, Columns: cols, PrimaryKey: pk, Span: span}), nil
}

func (l *lowerer) lowerIndexDef(id antlrgen.IIndexDefinitionContext, span ast.Span) (*ast.IndexDef, error) {
	switch d := id.(type) {
	case *antlrgen.IndexAsSelectDefinitionContext:
		name, err := l.lowerUid(d.GetIndexName())
		if err != nil {
			return nil, err
		}
		q, err := l.lowerQueryTerm(d.QueryTerm())
		if err != nil {
			return nil, err
		}
		var attrs []string
		if ia := d.IndexAttributes(); ia != nil {
			for _, a := range ia.AllIndexAttribute() {
				attrs = append(attrs, unicode15.ToUpperString(a.GetText()))
			}
		}
		return ast.NewIndexDef(ast.IndexDefParams{Unique: d.UNIQUE() != nil, Name: name, AsQuery: q, Attributes: attrs, Span: span}), nil
	case *antlrgen.IndexOnSourceDefinitionContext:
		return l.lowerOnSourceIndex(d, span)
	case *antlrgen.VectorIndexDefinitionContext:
		return l.lowerVectorIndex(d, span)
	case *antlrgen.TextIndexDefinitionContext:
		return l.lowerTextIndex(d, span)
	default:
		return nil, l.unsupported("indexDefinition", id, fmt.Sprintf("unhandled %T", id))
	}
}

func (l *lowerer) lowerOnSourceIndex(d *antlrgen.IndexOnSourceDefinitionContext, span ast.Span) (*ast.IndexDef, error) {
	name, err := l.lowerUid(d.GetIndexName())
	if err != nil {
		return nil, err
	}
	src, err := l.lowerFullId(d.GetSource())
	if err != nil {
		return nil, err
	}
	cols, err := l.lowerIndexColumnList(d.IndexColumnList())
	if err != nil {
		return nil, err
	}
	var inc []ast.Ident
	if ic := d.IncludeClause(); ic != nil {
		inc, err = l.lowerUidList(ic.UidList())
		if err != nil {
			return nil, err
		}
	}
	var opts []ast.IndexOption
	if io := d.IndexOptions(); io != nil {
		for _, o := range io.AllIndexOption() {
			opts = append(opts, ast.NewIndexOption(ast.IndexOptionParams{
				Name: ast.NewIdent(unicode15.ToUpperString(o.GetText()), false),
				Span: l.span(o),
			}))
		}
	}
	return ast.NewIndexDef(ast.IndexDefParams{
		Unique: d.UNIQUE() != nil, Name: name, Source: src,
		Columns: cols, Include: inc, Options: opts, Span: span,
	}), nil
}

func (l *lowerer) lowerVectorIndex(d *antlrgen.VectorIndexDefinitionContext, span ast.Span) (*ast.IndexDef, error) {
	name, err := l.lowerUid(d.GetIndexName())
	if err != nil {
		return nil, err
	}
	src, err := l.lowerFullId(d.GetSource())
	if err != nil {
		return nil, err
	}
	cols, err := l.lowerIndexColumnList(d.IndexColumnList())
	if err != nil {
		return nil, err
	}
	var inc []ast.Ident
	if ic := d.IncludeClause(); ic != nil {
		inc, err = l.lowerUidList(ic.UidList())
		if err != nil {
			return nil, err
		}
	}
	var part []ast.IndexColumnSpec
	if pc := d.IndexPartitionClause(); pc != nil {
		part, err = l.lowerIndexSpecs(pc.AllIndexColumnSpec())
		if err != nil {
			return nil, err
		}
	}
	var opts []ast.IndexOption
	if vo := d.VectorIndexOptions(); vo != nil {
		for _, o := range vo.AllVectorIndexOption() {
			optName := ast.NewIdent(o.GetOptionName().GetText(), false)
			valExpr, err := l.lowerVectorIndexOptionVal(o.GetOptionValue())
			if err != nil {
				return nil, err
			}
			opts = append(opts, ast.NewIndexOption(ast.IndexOptionParams{Name: optName, Value: valExpr, HasValue: true, Span: l.span(o)}))
		}
	}
	return ast.NewIndexDef(ast.IndexDefParams{
		Vector: true, Name: name, Engine: unicode15.ToUpperString(d.GetEngine().GetText()),
		Source: src, Columns: cols, Include: inc, PartitionBy: part, Options: opts, Span: span,
	}), nil
}

func (l *lowerer) lowerVectorIndexOptionVal(v antlrgen.IVectorIndexOptionValueContext) (ast.Expr, error) {
	switch {
	case v.DECIMAL_LITERAL() != nil:
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitInt, NumText: v.DECIMAL_LITERAL().GetText(), Span: l.span(v)}), nil
	case v.REAL_LITERAL() != nil:
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitFloat, NumText: v.REAL_LITERAL().GetText(), Span: l.span(v)}), nil
	case v.BooleanLiteral() != nil:
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitBool, BoolVal: v.BooleanLiteral().TRUE() != nil, Span: l.span(v)}), nil
	case v.HnswMetric() != nil:
		id := ast.NewIdent(unicode15.ToUpperString(v.HnswMetric().GetText()), false)
		return ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: ast.NewQualifiedName(l.span(v), id), Span: l.span(v)}), nil
	default:
		return nil, l.unsupported("vectorIndexOptionValue", v, v.GetText())
	}
}

func (l *lowerer) lowerTextIndex(d *antlrgen.TextIndexDefinitionContext, span ast.Span) (*ast.IndexDef, error) {
	name, err := l.lowerUid(d.GetIndexName())
	if err != nil {
		return nil, err
	}
	src, err := l.lowerFullId(d.GetSource())
	if err != nil {
		return nil, err
	}
	cols, err := l.lowerIndexColumnList(d.IndexColumnList())
	if err != nil {
		return nil, err
	}
	var part []ast.IndexColumnSpec
	if pc := d.IndexPartitionClause(); pc != nil {
		part, err = l.lowerIndexSpecs(pc.AllIndexColumnSpec())
		if err != nil {
			return nil, err
		}
	}
	var opts []ast.IndexOption
	if to := d.TextIndexOptions(); to != nil {
		for _, o := range to.AllTextIndexOption() {
			optName := ast.NewIdent(o.GetOptionName().GetText(), false)
			var valExpr ast.Expr
			if o.GetStringValue() != nil {
				valExpr = ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitString, StrVal: stripStringQuotes(o.GetStringValue().GetText()), Span: l.span(o)})
			} else if o.GetIntValue() != nil {
				valExpr = ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitInt, NumText: o.GetIntValue().GetText(), Span: l.span(o)})
			}
			opts = append(opts, ast.NewIndexOption(ast.IndexOptionParams{Name: optName, Value: valExpr, HasValue: true, Span: l.span(o)}))
		}
	}
	return ast.NewIndexDef(ast.IndexDefParams{
		Fulltext: true, Name: name, Source: src,
		Columns: cols, PartitionBy: part, Options: opts, Span: span,
	}), nil
}

func (l *lowerer) lowerIndexColumnList(cl antlrgen.IIndexColumnListContext) ([]ast.IndexColumnSpec, error) {
	if cl == nil {
		return nil, nil
	}
	return l.lowerIndexSpecs(cl.AllIndexColumnSpec())
}

func (l *lowerer) lowerIndexSpecs(specs []antlrgen.IIndexColumnSpecContext) ([]ast.IndexColumnSpec, error) {
	out := make([]ast.IndexColumnSpec, len(specs))
	for i, sp := range specs {
		name, err := l.lowerUid(sp.GetColumnName())
		if err != nil {
			return nil, err
		}
		dir, nulls := parseOrderClause(sp.OrderClause())
		out[i] = ast.NewIndexColumnSpec(ast.IndexColumnSpecParams{Name: name, Dir: dir, Nulls: nulls, Span: l.span(sp)})
	}
	return out, nil
}
