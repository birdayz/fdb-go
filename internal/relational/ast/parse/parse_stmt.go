package parse

import (
	"fmt"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/unicode15"
)

func (l *lowerer) lowerDMLStatement(dml antlrgen.IDmlStatementContext) (ast.Statement, error) {
	switch {
	case dml.InsertStatement() != nil:
		return liftStmt(l.lowerInsert(dml.InsertStatement()))
	case dml.UpdateStatement() != nil:
		return liftStmt(l.lowerUpdate(dml.UpdateStatement()))
	case dml.DeleteStatement() != nil:
		return liftStmt(l.lowerDelete(dml.DeleteStatement()))
	default:
		return nil, l.unsupported("dmlStatement", dml, fmt.Sprintf("unhandled DML %T", dml))
	}
}

func (l *lowerer) lowerInsert(ins antlrgen.IInsertStatementContext) (*ast.InsertStmt, error) {
	tbl, err := l.lowerFullId(ins.TableName().FullId())
	if err != nil {
		return nil, err
	}
	var cols []ast.ColumnNestedName
	if colCtx := ins.UidListWithNestingsInParens(); colCtx != nil {
		cols, err = l.lowerNestedUidList(colCtx.UidListWithNestings())
		if err != nil {
			return nil, err
		}
	}
	opts, err := l.lowerStatementOptions(ins.StatementOptions())
	if err != nil {
		return nil, err
	}
	st := ast.InsertStmtParams{Table: tbl, Columns: cols, Options: opts, Span: l.span(ins)}
	switch val := ins.InsertStatementValue().(type) {
	case *antlrgen.InsertStatementValueSelectContext:
		q, err := l.lowerQueryBody(val.QueryExpressionBody())
		if err != nil {
			return nil, err
		}
		st.Query = q
	case *antlrgen.InsertStatementValueValuesContext:
		rowsCtx := val.AllRecordConstructorForInsert()
		st.Values = make([][]ast.NamedExpr, len(rowsCtx))
		for i, r := range rowsCtx {
			row, err := l.lowerNamedExprList(r.AllExpressionWithOptionalName())
			if err != nil {
				return nil, err
			}
			st.Values[i] = row
		}
	default:
		return nil, l.unsupported("insertStatementValue", ins.InsertStatementValue(), fmt.Sprintf("unhandled %T", ins.InsertStatementValue()))
	}
	return ast.NewInsertStmt(st), nil
}

func (l *lowerer) lowerUpdate(upd antlrgen.IUpdateStatementContext) (*ast.UpdateStmt, error) {
	tbl, err := l.lowerFullId(upd.TableName().FullId())
	if err != nil {
		return nil, err
	}
	var alias ast.Ident
	hasAlias := false
	if upd.Uid() != nil {
		alias, err = l.lowerUid(upd.Uid())
		if err != nil {
			return nil, err
		}
		hasAlias = true
	}
	allAssign := upd.AllUpdatedElement()
	assigns := make([]ast.Assignment, len(allAssign))
	for i, el := range allAssign {
		col, err := l.lowerFullId(el.FullColumnName().FullId())
		if err != nil {
			return nil, err
		}
		var val ast.Expr
		isDefault := el.DEFAULT() != nil
		if !isDefault {
			val, err = l.lowerExpr(el.Expression())
			if err != nil {
				return nil, err
			}
		}
		assigns[i] = ast.NewAssignment(ast.AssignmentParams{Column: col, Value: val, IsDefault: isDefault, Span: l.span(el)})
	}
	var where ast.Expr
	if upd.WhereExpr() != nil {
		where, err = l.lowerExpr(upd.WhereExpr().Expression())
		if err != nil {
			return nil, err
		}
	}
	var ret []ast.SelectItem
	if upd.RETURNING() != nil {
		ret, err = l.lowerSelectElements(upd.SelectElements())
		if err != nil {
			return nil, err
		}
	}
	opts, err := l.lowerStatementOptions(upd.StatementOptions())
	if err != nil {
		return nil, err
	}
	return ast.NewUpdateStmt(ast.UpdateStmtParams{
		Table: tbl, Alias: alias, HasAlias: hasAlias,
		Assignments: assigns, Where: where, Returning: ret,
		Options: opts, Span: l.span(upd),
	}), nil
}

func (l *lowerer) lowerDelete(del antlrgen.IDeleteStatementContext) (*ast.DeleteStmt, error) {
	tbl, err := l.lowerFullId(del.TableName().FullId())
	if err != nil {
		return nil, err
	}
	var where ast.Expr
	if del.WhereExpr() != nil {
		where, err = l.lowerExpr(del.WhereExpr().Expression())
		if err != nil {
			return nil, err
		}
	}
	orderBy, err := l.lowerOrderByClause(del.OrderByClause())
	if err != nil {
		return nil, err
	}
	limit, err := l.lowerLimitClause(del.LimitClause())
	if err != nil {
		return nil, err
	}
	var ret []ast.SelectItem
	if del.RETURNING() != nil {
		ret, err = l.lowerSelectElements(del.SelectElements())
		if err != nil {
			return nil, err
		}
	}
	opts, err := l.lowerStatementOptions(del.StatementOptions())
	if err != nil {
		return nil, err
	}
	return ast.NewDeleteStmt(ast.DeleteStmtParams{
		Table: tbl, Where: where, OrderBy: orderBy,
		Limit: limit, Returning: ret, Options: opts, Span: l.span(del),
	}), nil
}

func (l *lowerer) lowerTransactionStatement(txn antlrgen.ITransactionStatementContext) (ast.Statement, error) {
	switch {
	case txn.StartTransaction() != nil:
		return ast.NewStartTransactionStmt(ast.StartTransactionStmtParams{Span: l.span(txn)}), nil
	case txn.CommitStatement() != nil:
		return ast.NewCommitStmt(ast.CommitStmtParams{Span: l.span(txn)}), nil
	case txn.RollbackStatement() != nil:
		return ast.NewRollbackStmt(ast.RollbackStmtParams{Span: l.span(txn)}), nil
	default:
		return nil, l.unsupported("transactionStatement", txn, fmt.Sprintf("unhandled %T", txn))
	}
}

func (l *lowerer) lowerAdminStatement(adm antlrgen.IAdministrationStatementContext) (ast.Statement, error) {
	switch {
	case adm.ShowStatement() != nil:
		switch sh := adm.ShowStatement().(type) {
		case *antlrgen.ShowDatabasesStatementContext:
			var prefix ast.Ident
			hasPrefix := false
			if sh.Path() != nil {
				var err error
				prefix, err = l.lowerUid(sh.Path().Uid())
				if err != nil {
					return nil, err
				}
				hasPrefix = true
			}
			return ast.NewShowDatabasesStmt(ast.ShowDatabasesStmtParams{Prefix: prefix, HasPrefix: hasPrefix, Span: l.span(sh)}), nil
		case *antlrgen.ShowSchemaTemplatesStatementContext:
			return ast.NewShowSchemaTemplatesStmt(ast.ShowSchemaTemplatesStmtParams{Span: l.span(sh)}), nil
		default:
			return nil, l.unsupported("showStatement", adm.ShowStatement(), fmt.Sprintf("unhandled %T", adm.ShowStatement()))
		}
	case adm.ResetStatement() != nil:
		return ast.NewResetQueryCacheStmt(ast.ResetQueryCacheStmtParams{Span: l.span(adm.ResetStatement())}), nil
	case adm.ExecuteContinuationStatement() != nil:
		return liftStmt(l.lowerExecuteContinuation(adm.ExecuteContinuationStatement()))
	case adm.CopyStatement() != nil:
		return liftStmt(l.lowerCopyStatement(adm.CopyStatement()))
	default:
		return nil, l.unsupported("administrationStatement", adm, "SET/KILL statements are not supported")
	}
}

func (l *lowerer) lowerExecuteContinuation(ec antlrgen.IExecuteContinuationStatementContext) (*ast.ExecuteContinuationStmt, error) {
	opts, err := l.lowerStatementOptions(ec.StatementOptions())
	if err != nil {
		return nil, err
	}
	st := ast.ExecuteContinuationStmtParams{Options: opts, Span: l.span(ec)}
	atom := ec.ContinuationAtom()
	switch {
	case atom.BytesLiteral() != nil:
		lit, err := l.lowerBytesLiteral(atom.BytesLiteral())
		if err != nil {
			return nil, err
		}
		st.Bytes = lit
	case atom.PreparedStatementParameter() != nil:
		p, err := l.lowerParam(atom.PreparedStatementParameter())
		if err != nil {
			return nil, err
		}
		st.Param = p
	default:
		return nil, l.unsupported("continuationAtom", atom, "missing continuation atom")
	}
	return ast.NewExecuteContinuationStmt(st), nil
}

func (l *lowerer) lowerCopyStatement(cp antlrgen.ICopyStatementContext) (*ast.CopyStmt, error) {
	switch c := cp.(type) {
	case *antlrgen.CopyExportStatementContext:
		p, err := l.lowerUid(c.Path().Uid())
		if err != nil {
			return nil, err
		}
		return ast.NewCopyStmt(ast.CopyStmtParams{Path: p, Span: l.span(c)}), nil
	case *antlrgen.CopyImportStatementContext:
		p, err := l.lowerUid(c.Path().Uid())
		if err != nil {
			return nil, err
		}
		prm, err := l.lowerParam(c.PreparedStatementParameter())
		if err != nil {
			return nil, err
		}
		return ast.NewCopyStmt(ast.CopyStmtParams{Path: p, Param: prm, Span: l.span(c)}), nil
	default:
		return nil, l.unsupported("copyStatement", cp, fmt.Sprintf("unhandled %T", cp))
	}
}

func (l *lowerer) lowerUtilityStatement(ut antlrgen.IUtilityStatementContext) (ast.Statement, error) {
	switch {
	case ut.SimpleDescribeStatement() != nil:
		switch sd := ut.SimpleDescribeStatement().(type) {
		case *antlrgen.SimpleDescribeSchemaStatementContext:
			id, err := l.lowerUid(sd.SchemaId().Path().Uid())
			if err != nil {
				return nil, err
			}
			return ast.NewDescribeSchemaStmt(ast.DescribeSchemaStmtParams{
				Command: parseDescribeCommand(sd.GetCommand()),
				Target:  id,
				Span:    l.span(sd),
			}), nil
		case *antlrgen.SimpleDescribeSchemaTemplateStatementContext:
			id, err := l.lowerUid(sd.Uid())
			if err != nil {
				return nil, err
			}
			return ast.NewDescribeSchemaStmt(ast.DescribeSchemaStmtParams{
				Command:    parseDescribeCommand(sd.GetCommand()),
				Target:     id,
				IsTemplate: true,
				Span:       l.span(sd),
			}), nil
		default:
			return nil, l.unsupported("simpleDescribeStatement", ut.SimpleDescribeStatement(), fmt.Sprintf("unhandled %T", ut.SimpleDescribeStatement()))
		}
	case ut.FullDescribeStatement() != nil:
		return liftStmt(l.lowerFullDescribe(ut.FullDescribeStatement()))
	default:
		return nil, l.unsupported("utilityStatement", ut, "HELP statement is not supported")
	}
}

func (l *lowerer) lowerFullDescribe(fd antlrgen.IFullDescribeStatementContext) (*ast.ExplainStmt, error) {
	st := ast.ExplainStmtParams{Command: parseDescribeCommand(fd.GetCommand()), Span: l.span(fd)}
	if fd.GetFormatType() != nil {
		st.FormatType = unicode15.ToUpperString(fd.GetFormatType().GetText())
	}
	if fd.GetFormatValue() != nil {
		st.FormatValue = unicode15.ToUpperString(fd.GetFormatValue().GetText())
	}
	switch obj := fd.DescribeObjectClause().(type) {
	case *antlrgen.DescribeConnectionContext:
		id, err := l.lowerUid(obj.Uid())
		if err != nil {
			return nil, err
		}
		st.Connection = &id
		return ast.NewExplainStmt(st), nil
	case *antlrgen.DescribeStatementsContext:
		var inner ast.Statement
		var err error
		switch {
		case obj.Query() != nil:
			q, qErr := l.lowerQuery(obj.Query())
			if qErr != nil {
				return nil, qErr
			}
			opts, oErr := l.lowerStatementOptions(obj.StatementOptions())
			if oErr != nil {
				return nil, oErr
			}
			inner = ast.NewSelectStmt(ast.SelectStmtParams{Query: q, Options: opts, Span: l.span(obj)})
		case obj.DeleteStatement() != nil:
			inner, err = liftStmt(l.lowerDelete(obj.DeleteStatement()))
		case obj.InsertStatement() != nil:
			inner, err = liftStmt(l.lowerInsert(obj.InsertStatement()))
		case obj.UpdateStatement() != nil:
			inner, err = liftStmt(l.lowerUpdate(obj.UpdateStatement()))
		case obj.ExecuteContinuationStatement() != nil:
			inner, err = liftStmt(l.lowerExecuteContinuation(obj.ExecuteContinuationStatement()))
		default:
			return nil, l.unsupported("describeStatements", obj, "empty DESCRIBE statement")
		}
		if err != nil {
			return nil, err
		}
		st.Inner = inner
		return ast.NewExplainStmt(st), nil
	default:
		return nil, l.unsupported("describeObjectClause", fd.DescribeObjectClause(), fmt.Sprintf("unhandled %T", fd.DescribeObjectClause()))
	}
}

func parseDescribeCommand(tok antlr.Token) ast.DescribeCommand {
	if tok == nil {
		return ast.CmdExplain
	}
	switch unicode15.ToUpperString(tok.GetText()) {
	case "DESCRIBE":
		return ast.CmdDescribe
	case "DESC":
		return ast.CmdDesc
	default:
		return ast.CmdExplain
	}
}

func (l *lowerer) lowerStatementOptions(opts antlrgen.IStatementOptionsContext) ([]ast.StatementOption, error) {
	if opts == nil {
		return nil, nil
	}
	all := opts.AllStatementOption()
	out := make([]ast.StatementOption, len(all))
	for i, opt := range all {
		switch {
		case opt.NOCACHE() != nil:
			out[i] = ast.StmtOptNoCache
		case opt.LOG() != nil:
			out[i] = ast.StmtOptLogQuery
		case opt.DRY() != nil:
			out[i] = ast.StmtOptDryRun
		case opt.PLAN() != nil:
			out[i] = ast.StmtOptPlanRightDeep
		case opt.ISOLATION() != nil:
			out[i] = ast.StmtOptIsolationSnapshot
		default:
			return nil, l.unsupported("statementOption", opt, opt.GetText())
		}
	}
	return out, nil
}
