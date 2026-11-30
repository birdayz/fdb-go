package ast

import "strings"

// Node is implemented by every AST node. Implementations are immutable once constructed.
type Node interface {
	Pos() Span
	formatTo(b *strings.Builder)
}

// Statement is the sealed marker interface for top-level SQL statements.
type Statement interface {
	Node
	isStatement()
}

// QueryExpr is the sealed marker interface for query expressions (SELECT, WITH, UNION, ...).
type QueryExpr interface {
	Node
	isQueryExpr()
}

// TableExpr is the sealed marker interface for FROM-clause table expressions.
type TableExpr interface {
	Node
	isTableExpr()
}

// Expr is the sealed marker interface for scalar/boolean SQL expressions.
type Expr interface {
	Node
	isExpr()
}

// DDLStatement is the sealed marker interface for DDL statements.
type DDLStatement interface {
	Statement
	isDDLStatement()
}

// StatementOption represents a per-statement OPTIONS(...) directive.
type StatementOption int

const (
	StmtOptNoCache StatementOption = iota + 1
	StmtOptLogQuery
	StmtOptDryRun
	StmtOptPlanRightDeep
	StmtOptIsolationSnapshot
)

// ColumnNestedName represents a nested column name list in INSERT or VALUES aliases,
// e.g. (a, b(c, d)).
type ColumnNestedName struct {
	name     Ident
	children []ColumnNestedName
	span     Span
}

// Pos returns the source span of c.
func (c ColumnNestedName) Pos() Span { return c.span }

func (c ColumnNestedName) formatTo(b *strings.Builder) {
	b.WriteString(c.name.String())
	if len(c.children) == 0 {
		return
	}
	b.WriteByte('(')
	for i, ch := range c.children {
		if i > 0 {
			b.WriteString(", ")
		}
		ch.formatTo(b)
	}
	b.WriteByte(')')
}

// BatchStmt represents multiple semicolon-separated statements.
type BatchStmt struct {
	stmts []Statement
	span  Span
}

func (s *BatchStmt) Pos() Span  { return s.span }
func (*BatchStmt) isStatement() {}
func (s *BatchStmt) formatTo(b *strings.Builder) {
	for i, child := range s.stmts {
		if i > 0 {
			b.WriteString("; ")
		}
		child.formatTo(b)
	}
}

// SelectStmt represents a top-level SELECT query with optional statement options.
type SelectStmt struct {
	query   QueryExpr
	options []StatementOption
	span    Span
}

func (s *SelectStmt) Pos() Span  { return s.span }
func (*SelectStmt) isStatement() {}
func (s *SelectStmt) formatTo(b *strings.Builder) {
	s.query.formatTo(b)
	formatStmtOptions(b, s.options)
}

// InsertStmt represents INSERT [INTO] table [(cols...)] (VALUES ... | query) [OPTIONS(...)].
type InsertStmt struct {
	table   QualifiedName
	columns []ColumnNestedName
	values  [][]NamedExpr
	query   QueryExpr
	options []StatementOption
	span    Span
}

func (s *InsertStmt) Pos() Span  { return s.span }
func (*InsertStmt) isStatement() {}
func (s *InsertStmt) formatTo(b *strings.Builder) {
	b.WriteString("INSERT INTO ")
	b.WriteString(s.table.String())
	if len(s.columns) > 0 {
		b.WriteString(" (")
		for i, c := range s.columns {
			if i > 0 {
				b.WriteString(", ")
			}
			c.formatTo(b)
		}
		b.WriteByte(')')
	}
	if s.query != nil {
		b.WriteByte(' ')
		s.query.formatTo(b)
	} else {
		b.WriteString(" VALUES ")
		for i, row := range s.values {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteByte('(')
			for j, cell := range row {
				if j > 0 {
					b.WriteString(", ")
				}
				cell.formatTo(b)
			}
			b.WriteByte(')')
		}
	}
	formatStmtOptions(b, s.options)
}

// Assignment represents a single column = expr|DEFAULT assignment in UPDATE ... SET.
type Assignment struct {
	column    QualifiedName
	value     Expr
	isDefault bool
	span      Span
}

// Pos returns the source span of a.
func (a Assignment) Pos() Span { return a.span }

func (a Assignment) formatTo(b *strings.Builder) {
	b.WriteString(a.column.String())
	b.WriteString(" = ")
	if a.isDefault {
		b.WriteString("DEFAULT")
		return
	}
	a.value.formatTo(b)
}

// UpdateStmt represents UPDATE table [[AS] alias] SET ... [WHERE ...] [RETURNING ...] [OPTIONS(...)].
type UpdateStmt struct {
	table       QualifiedName
	alias       Ident
	hasAlias    bool
	assignments []Assignment
	where       Expr
	returning   []SelectItem
	options     []StatementOption
	span        Span
}

func (s *UpdateStmt) Pos() Span  { return s.span }
func (*UpdateStmt) isStatement() {}
func (s *UpdateStmt) formatTo(b *strings.Builder) {
	b.WriteString("UPDATE ")
	b.WriteString(s.table.String())
	if s.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(s.alias.String())
	}
	b.WriteString(" SET ")
	for i, a := range s.assignments {
		if i > 0 {
			b.WriteString(", ")
		}
		a.formatTo(b)
	}
	if s.where != nil {
		b.WriteString(" WHERE ")
		s.where.formatTo(b)
	}
	formatReturning(b, s.returning)
	formatStmtOptions(b, s.options)
}

// DeleteStmt represents DELETE FROM table [WHERE ...] [ORDER BY ...] [LIMIT ...] [RETURNING ...] [OPTIONS(...)].
type DeleteStmt struct {
	table     QualifiedName
	where     Expr
	orderBy   []OrderByItem
	limit     *LimitClause
	returning []SelectItem
	options   []StatementOption
	span      Span
}

func (s *DeleteStmt) Pos() Span  { return s.span }
func (*DeleteStmt) isStatement() {}
func (s *DeleteStmt) formatTo(b *strings.Builder) {
	b.WriteString("DELETE FROM ")
	b.WriteString(s.table.String())
	if s.where != nil {
		b.WriteString(" WHERE ")
		s.where.formatTo(b)
	}
	formatOrderBy(b, s.orderBy)
	if s.limit != nil {
		s.limit.formatTo(b)
	}
	formatReturning(b, s.returning)
	formatStmtOptions(b, s.options)
}

// ShowDatabasesStmt represents SHOW DATABASES [WITH PREFIX path].
type ShowDatabasesStmt struct {
	prefix    Ident
	hasPrefix bool
	span      Span
}

func (s *ShowDatabasesStmt) Pos() Span  { return s.span }
func (*ShowDatabasesStmt) isStatement() {}
func (s *ShowDatabasesStmt) formatTo(b *strings.Builder) {
	b.WriteString("SHOW DATABASES")
	if s.hasPrefix {
		b.WriteString(" WITH PREFIX ")
		b.WriteString(s.prefix.String())
	}
}

// ShowSchemaTemplatesStmt represents SHOW SCHEMA TEMPLATES.
type ShowSchemaTemplatesStmt struct {
	span Span
}

func (s *ShowSchemaTemplatesStmt) Pos() Span  { return s.span }
func (*ShowSchemaTemplatesStmt) isStatement() {}
func (s *ShowSchemaTemplatesStmt) formatTo(b *strings.Builder) {
	b.WriteString("SHOW SCHEMA TEMPLATES")
}

// DescribeCommand identifies the EXPLAIN / DESCRIBE / DESC keyword used.
type DescribeCommand int

const (
	CmdExplain DescribeCommand = iota + 1
	CmdDescribe
	CmdDesc
)

func (c DescribeCommand) String() string {
	switch c {
	case CmdDescribe:
		return "DESCRIBE"
	case CmdDesc:
		return "DESC"
	default:
		return "EXPLAIN"
	}
}

// DescribeSchemaStmt represents EXPLAIN|DESCRIBE|DESC SCHEMA [TEMPLATE] name.
type DescribeSchemaStmt struct {
	command    DescribeCommand
	target     Ident
	isTemplate bool
	span       Span
}

func (s *DescribeSchemaStmt) Pos() Span  { return s.span }
func (*DescribeSchemaStmt) isStatement() {}
func (s *DescribeSchemaStmt) formatTo(b *strings.Builder) {
	b.WriteString(s.command.String())
	b.WriteString(" SCHEMA ")
	if s.isTemplate {
		b.WriteString("TEMPLATE ")
	}
	b.WriteString(s.target.String())
}

// ExplainStmt represents EXPLAIN|DESCRIBE|DESC [format=value] (stmt | FOR CONNECTION uid).
type ExplainStmt struct {
	command     DescribeCommand
	formatType  string
	formatValue string
	inner       Statement
	connection  *Ident
	span        Span
}

func (s *ExplainStmt) Pos() Span  { return s.span }
func (*ExplainStmt) isStatement() {}
func (s *ExplainStmt) formatTo(b *strings.Builder) {
	b.WriteString(s.command.String())
	b.WriteByte(' ')
	if s.formatType != "" {
		b.WriteString(s.formatType)
		b.WriteString(" = ")
		b.WriteString(s.formatValue)
		b.WriteByte(' ')
	}
	if s.connection != nil {
		b.WriteString("FOR CONNECTION ")
		b.WriteString(s.connection.String())
		return
	}
	if s.inner != nil {
		s.inner.formatTo(b)
	}
}

// ExecuteContinuationStmt represents EXECUTE CONTINUATION <bytes|param> [OPTIONS(...)].
type ExecuteContinuationStmt struct {
	bytes   *LiteralExpr
	param   *ParamExpr
	options []StatementOption
	span    Span
}

func (s *ExecuteContinuationStmt) Pos() Span  { return s.span }
func (*ExecuteContinuationStmt) isStatement() {}
func (s *ExecuteContinuationStmt) formatTo(b *strings.Builder) {
	b.WriteString("EXECUTE CONTINUATION ")
	if s.param != nil {
		s.param.formatTo(b)
	} else if s.bytes != nil {
		s.bytes.formatTo(b)
	}
	formatStmtOptions(b, s.options)
}

// ResetQueryCacheStmt represents RESET QUERY CACHE.
type ResetQueryCacheStmt struct {
	span Span
}

func (s *ResetQueryCacheStmt) Pos() Span                 { return s.span }
func (*ResetQueryCacheStmt) isStatement()                {}
func (*ResetQueryCacheStmt) formatTo(b *strings.Builder) { b.WriteString("RESET QUERY CACHE") }

// CopyStmt represents COPY path [FROM param].
type CopyStmt struct {
	path  Ident
	param *ParamExpr
	span  Span
}

func (s *CopyStmt) Pos() Span  { return s.span }
func (*CopyStmt) isStatement() {}
func (s *CopyStmt) formatTo(b *strings.Builder) {
	b.WriteString("COPY ")
	b.WriteString(s.path.String())
	if s.param != nil {
		b.WriteString(" FROM ")
		s.param.formatTo(b)
	}
}

// StartTransactionStmt represents START TRANSACTION.
type StartTransactionStmt struct {
	span Span
}

func (s *StartTransactionStmt) Pos() Span                 { return s.span }
func (*StartTransactionStmt) isStatement()                {}
func (*StartTransactionStmt) formatTo(b *strings.Builder) { b.WriteString("START TRANSACTION") }

// CommitStmt represents COMMIT.
type CommitStmt struct {
	span Span
}

func (s *CommitStmt) Pos() Span                 { return s.span }
func (*CommitStmt) isStatement()                {}
func (*CommitStmt) formatTo(b *strings.Builder) { b.WriteString("COMMIT") }

// RollbackStmt represents ROLLBACK.
type RollbackStmt struct {
	span Span
}

func (s *RollbackStmt) Pos() Span                 { return s.span }
func (*RollbackStmt) isStatement()                {}
func (*RollbackStmt) formatTo(b *strings.Builder) { b.WriteString("ROLLBACK") }

func formatReturning(b *strings.Builder, items []SelectItem) {
	if len(items) == 0 {
		return
	}
	b.WriteString(" RETURNING ")
	formatSelectItems(b, items)
}

func formatStmtOptions(b *strings.Builder, opts []StatementOption) {
	if len(opts) == 0 {
		return
	}
	b.WriteString(" OPTIONS (")
	for i, opt := range opts {
		if i > 0 {
			b.WriteString(", ")
		}
		switch opt {
		case StmtOptNoCache:
			b.WriteString("NOCACHE")
		case StmtOptLogQuery:
			b.WriteString("LOG QUERY")
		case StmtOptDryRun:
			b.WriteString("DRY RUN")
		case StmtOptPlanRightDeep:
			b.WriteString("PLAN RIGHT DEEP")
		case StmtOptIsolationSnapshot:
			b.WriteString("ISOLATION LEVEL SNAPSHOT")
		}
	}
	b.WriteByte(')')
}
