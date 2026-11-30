package ast

// ddlChildren handles the definitions that appear inside DDL statements. It
// reports whether n is one of them.
func ddlChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case TemplateOption, ColumnType, IndexColumnSpec, *EnumDef:
	case ColumnDef:
		yieldType(y, n.typ)
	case IndexOption:
		yieldExpr(y, n.value)
	case *StructDef:
		for _, c := range n.columns {
			y(c)
		}
	case *TableDef:
		for _, c := range n.columns {
			y(c)
		}
		yieldNames(y, n.primaryKey)
	case *IndexDef:
		yieldName(y, n.source)
		yieldQuery(y, n.asQuery)
		for _, c := range n.columns {
			y(c)
		}
		for _, c := range n.partitionBy {
			y(c)
		}
		for _, o := range n.options {
			y(o)
		}
	case *ViewDef:
		y(n.name)
		y(n.query)
	case DeclaredFunctionDef:
		for _, p := range n.params {
			y(p)
		}
		y(n.query)
	case *StoredQueryDef:
		for _, d := range n.declared {
			y(d)
		}
		y(n.query)
	case FuncParamDef:
		yieldType(y, n.typ)
		yieldExpr(y, n.defaultVal)
	case TableFuncColumn:
		yieldType(y, n.typ)
	case FuncReturnType:
		if n.dataType != nil {
			yieldType(y, *n.dataType)
		}
		for _, c := range n.tableCols {
			y(c)
		}
	case *FunctionDef:
		y(n.name)
		for _, p := range n.params {
			y(p)
		}
		if n.returns != nil {
			y(*n.returns)
		}
		yieldQuery(y, n.bodyQuery)
		yieldExpr(y, n.bodyExpr)
	default:
		return false
	}
	return true
}

// ddlStmtChildren handles the DDL statements. It reports whether n is one.
func ddlStmtChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case *CreateDatabaseStmt, *DropDatabaseStmt, *CreateSchemaStmt, *DropSchemaStmt, *DropSchemaTemplateStmt:
	case *CreateSchemaTemplateStmt:
		for _, c := range n.clauses {
			y(c)
		}
		for _, o := range n.options {
			y(o)
		}
	case *CreateTempFunctionStmt:
		if n.funcVal != nil {
			y(n.funcVal)
		}
	case *DropTempFunctionStmt:
		y(n.name)
	default:
		return false
	}
	return true
}
