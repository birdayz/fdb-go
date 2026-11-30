package ast

// stmtChildren handles the DML and utility statements. It reports whether n
// is one of them.
func stmtChildren(n Node, y func(Node)) bool {
	switch n := n.(type) {
	case ColumnNestedName:
		yieldNestedNames(y, n.children)
	case *BatchStmt:
		for _, s := range n.stmts {
			y(s)
		}
	case *SelectStmt:
		y(n.query)
	case *InsertStmt:
		y(n.table)
		yieldNestedNames(y, n.columns)
		yieldNamedRows(y, n.values)
		yieldQuery(y, n.query)
	case Assignment:
		y(n.column)
		yieldExpr(y, n.value)
	case *UpdateStmt:
		y(n.table)
		for _, a := range n.assignments {
			y(a)
		}
		yieldExpr(y, n.where)
		yieldSelectItems(y, n.returning)
	case *DeleteStmt:
		y(n.table)
		yieldExpr(y, n.where)
		yieldOrderBy(y, n.orderBy)
		if n.limit != nil {
			y(*n.limit)
		}
		yieldSelectItems(y, n.returning)
	case *ShowDatabasesStmt, *ShowSchemaTemplatesStmt, *DescribeSchemaStmt, *ResetQueryCacheStmt,
		*StartTransactionStmt, *CommitStmt, *RollbackStmt:
	case *ExplainStmt:
		if n.inner != nil { // EXPLAIN FOR CONNECTION has no inner statement
			y(n.inner)
		}
	case *ExecuteContinuationStmt:
		if n.bytes != nil {
			y(n.bytes)
		}
		if n.param != nil {
			y(n.param)
		}
	case *CopyStmt:
		if n.param != nil {
			y(n.param)
		}
	default:
		return false
	}
	return true
}
