package ast

import "slices"

// ColumnNestedNameParams carries the field values for NewColumnNestedName. Slices and
// pointer fields are copied on construction.
type ColumnNestedNameParams struct {
	Name     Ident
	Children []ColumnNestedName
	Span     Span
}

// NewColumnNestedName builds an immutable ColumnNestedName from p.
func NewColumnNestedName(p ColumnNestedNameParams) ColumnNestedName {
	return ColumnNestedName{
		name:     p.Name,
		children: slices.Clone(p.Children),
		span:     p.Span,
	}
}

func (c ColumnNestedName) Name() Ident                  { return c.name }
func (c ColumnNestedName) Children() []ColumnNestedName { return slices.Clone(c.children) }

// BatchStmtParams carries the field values for NewBatchStmt. Slices and
// pointer fields are copied on construction.
type BatchStmtParams struct {
	Stmts []Statement
	Span  Span
}

// NewBatchStmt builds an immutable BatchStmt from p.
func NewBatchStmt(p BatchStmtParams) *BatchStmt {
	return &BatchStmt{
		stmts: slices.Clone(p.Stmts),
		span:  p.Span,
	}
}

func (b *BatchStmt) Stmts() []Statement { return slices.Clone(b.stmts) }

// SelectStmtParams carries the field values for NewSelectStmt. Slices and
// pointer fields are copied on construction.
type SelectStmtParams struct {
	Query   QueryExpr
	Options []StatementOption
	Span    Span
}

// NewSelectStmt builds an immutable SelectStmt from p.
func NewSelectStmt(p SelectStmtParams) *SelectStmt {
	return &SelectStmt{
		query:   p.Query,
		options: slices.Clone(p.Options),
		span:    p.Span,
	}
}

func (s *SelectStmt) Query() QueryExpr           { return s.query }
func (s *SelectStmt) Options() []StatementOption { return slices.Clone(s.options) }

// InsertStmtParams carries the field values for NewInsertStmt. Slices and
// pointer fields are copied on construction.
type InsertStmtParams struct {
	Table   QualifiedName
	Columns []ColumnNestedName
	Values  [][]NamedExpr
	Query   QueryExpr
	Options []StatementOption
	Span    Span
}

// NewInsertStmt builds an immutable InsertStmt from p.
func NewInsertStmt(p InsertStmtParams) *InsertStmt {
	return &InsertStmt{
		table:   p.Table,
		columns: slices.Clone(p.Columns),
		values:  cloneRows(p.Values),
		query:   p.Query,
		options: slices.Clone(p.Options),
		span:    p.Span,
	}
}

func (i *InsertStmt) Table() QualifiedName        { return i.table }
func (i *InsertStmt) Columns() []ColumnNestedName { return slices.Clone(i.columns) }
func (i *InsertStmt) Values() [][]NamedExpr       { return cloneRows(i.values) }
func (i *InsertStmt) Query() QueryExpr            { return i.query }
func (i *InsertStmt) Options() []StatementOption  { return slices.Clone(i.options) }

// AssignmentParams carries the field values for NewAssignment. Slices and
// pointer fields are copied on construction.
type AssignmentParams struct {
	Column    QualifiedName
	Value     Expr
	IsDefault bool
	Span      Span
}

// NewAssignment builds an immutable Assignment from p.
func NewAssignment(p AssignmentParams) Assignment {
	return Assignment{
		column:    p.Column,
		value:     p.Value,
		isDefault: p.IsDefault,
		span:      p.Span,
	}
}

func (a Assignment) Column() QualifiedName { return a.column }
func (a Assignment) Value() Expr           { return a.value }
func (a Assignment) IsDefault() bool       { return a.isDefault }

// UpdateStmtParams carries the field values for NewUpdateStmt. Slices and
// pointer fields are copied on construction.
type UpdateStmtParams struct {
	Table       QualifiedName
	Alias       Ident
	HasAlias    bool
	Assignments []Assignment
	Where       Expr
	Returning   []SelectItem
	Options     []StatementOption
	Span        Span
}

// NewUpdateStmt builds an immutable UpdateStmt from p.
func NewUpdateStmt(p UpdateStmtParams) *UpdateStmt {
	return &UpdateStmt{
		table:       p.Table,
		alias:       p.Alias,
		hasAlias:    p.HasAlias,
		assignments: slices.Clone(p.Assignments),
		where:       p.Where,
		returning:   slices.Clone(p.Returning),
		options:     slices.Clone(p.Options),
		span:        p.Span,
	}
}

func (u *UpdateStmt) Table() QualifiedName       { return u.table }
func (u *UpdateStmt) Alias() Ident               { return u.alias }
func (u *UpdateStmt) HasAlias() bool             { return u.hasAlias }
func (u *UpdateStmt) Assignments() []Assignment  { return slices.Clone(u.assignments) }
func (u *UpdateStmt) Where() Expr                { return u.where }
func (u *UpdateStmt) Returning() []SelectItem    { return slices.Clone(u.returning) }
func (u *UpdateStmt) Options() []StatementOption { return slices.Clone(u.options) }

// DeleteStmtParams carries the field values for NewDeleteStmt. Slices and
// pointer fields are copied on construction.
type DeleteStmtParams struct {
	Table     QualifiedName
	Where     Expr
	OrderBy   []OrderByItem
	Limit     *LimitClause
	Returning []SelectItem
	Options   []StatementOption
	Span      Span
}

// NewDeleteStmt builds an immutable DeleteStmt from p.
func NewDeleteStmt(p DeleteStmtParams) *DeleteStmt {
	return &DeleteStmt{
		table:     p.Table,
		where:     p.Where,
		orderBy:   slices.Clone(p.OrderBy),
		limit:     clonePtr(p.Limit),
		returning: slices.Clone(p.Returning),
		options:   slices.Clone(p.Options),
		span:      p.Span,
	}
}

func (d *DeleteStmt) Table() QualifiedName   { return d.table }
func (d *DeleteStmt) Where() Expr            { return d.where }
func (d *DeleteStmt) OrderBy() []OrderByItem { return slices.Clone(d.orderBy) }

// Limit returns the Limit value and whether it is present.
func (d *DeleteStmt) Limit() (LimitClause, bool) {
	if d.limit == nil {
		var zero LimitClause
		return zero, false
	}
	return *d.limit, true
}

func (d *DeleteStmt) Returning() []SelectItem    { return slices.Clone(d.returning) }
func (d *DeleteStmt) Options() []StatementOption { return slices.Clone(d.options) }

// ShowDatabasesStmtParams carries the field values for NewShowDatabasesStmt. Slices and
// pointer fields are copied on construction.
type ShowDatabasesStmtParams struct {
	Prefix    Ident
	HasPrefix bool
	Span      Span
}

// NewShowDatabasesStmt builds an immutable ShowDatabasesStmt from p.
func NewShowDatabasesStmt(p ShowDatabasesStmtParams) *ShowDatabasesStmt {
	return &ShowDatabasesStmt{
		prefix:    p.Prefix,
		hasPrefix: p.HasPrefix,
		span:      p.Span,
	}
}

func (s *ShowDatabasesStmt) Prefix() Ident   { return s.prefix }
func (s *ShowDatabasesStmt) HasPrefix() bool { return s.hasPrefix }

// ShowSchemaTemplatesStmtParams carries the field values for NewShowSchemaTemplatesStmt. Slices and
// pointer fields are copied on construction.
type ShowSchemaTemplatesStmtParams struct {
	Span Span
}

// NewShowSchemaTemplatesStmt builds an immutable ShowSchemaTemplatesStmt from p.
func NewShowSchemaTemplatesStmt(p ShowSchemaTemplatesStmtParams) *ShowSchemaTemplatesStmt {
	return &ShowSchemaTemplatesStmt{
		span: p.Span,
	}
}

// DescribeSchemaStmtParams carries the field values for NewDescribeSchemaStmt. Slices and
// pointer fields are copied on construction.
type DescribeSchemaStmtParams struct {
	Command    DescribeCommand
	Target     Ident
	IsTemplate bool
	Span       Span
}

// NewDescribeSchemaStmt builds an immutable DescribeSchemaStmt from p.
func NewDescribeSchemaStmt(p DescribeSchemaStmtParams) *DescribeSchemaStmt {
	return &DescribeSchemaStmt{
		command:    p.Command,
		target:     p.Target,
		isTemplate: p.IsTemplate,
		span:       p.Span,
	}
}

func (d *DescribeSchemaStmt) Command() DescribeCommand { return d.command }
func (d *DescribeSchemaStmt) Target() Ident            { return d.target }
func (d *DescribeSchemaStmt) IsTemplate() bool         { return d.isTemplate }

// ExplainStmtParams carries the field values for NewExplainStmt. Slices and
// pointer fields are copied on construction.
type ExplainStmtParams struct {
	Command     DescribeCommand
	FormatType  string
	FormatValue string
	Inner       Statement
	Connection  *Ident
	Span        Span
}

// NewExplainStmt builds an immutable ExplainStmt from p.
func NewExplainStmt(p ExplainStmtParams) *ExplainStmt {
	return &ExplainStmt{
		command:     p.Command,
		formatType:  p.FormatType,
		formatValue: p.FormatValue,
		inner:       p.Inner,
		connection:  clonePtr(p.Connection),
		span:        p.Span,
	}
}

func (e *ExplainStmt) Command() DescribeCommand { return e.command }
func (e *ExplainStmt) FormatType() string       { return e.formatType }
func (e *ExplainStmt) FormatValue() string      { return e.formatValue }
func (e *ExplainStmt) Inner() Statement         { return e.inner }

// Connection returns the Connection value and whether it is present.
func (e *ExplainStmt) Connection() (Ident, bool) {
	if e.connection == nil {
		var zero Ident
		return zero, false
	}
	return *e.connection, true
}

// ExecuteContinuationStmtParams carries the field values for NewExecuteContinuationStmt. Slices and
// pointer fields are copied on construction.
type ExecuteContinuationStmtParams struct {
	Bytes   *LiteralExpr
	Param   *ParamExpr
	Options []StatementOption
	Span    Span
}

// NewExecuteContinuationStmt builds an immutable ExecuteContinuationStmt from p.
func NewExecuteContinuationStmt(p ExecuteContinuationStmtParams) *ExecuteContinuationStmt {
	return &ExecuteContinuationStmt{
		bytes:   p.Bytes,
		param:   p.Param,
		options: slices.Clone(p.Options),
		span:    p.Span,
	}
}

func (e *ExecuteContinuationStmt) Bytes() *LiteralExpr        { return e.bytes }
func (e *ExecuteContinuationStmt) Param() *ParamExpr          { return e.param }
func (e *ExecuteContinuationStmt) Options() []StatementOption { return slices.Clone(e.options) }

// ResetQueryCacheStmtParams carries the field values for NewResetQueryCacheStmt. Slices and
// pointer fields are copied on construction.
type ResetQueryCacheStmtParams struct {
	Span Span
}

// NewResetQueryCacheStmt builds an immutable ResetQueryCacheStmt from p.
func NewResetQueryCacheStmt(p ResetQueryCacheStmtParams) *ResetQueryCacheStmt {
	return &ResetQueryCacheStmt{
		span: p.Span,
	}
}

// CopyStmtParams carries the field values for NewCopyStmt. Slices and
// pointer fields are copied on construction.
type CopyStmtParams struct {
	Path  Ident
	Param *ParamExpr
	Span  Span
}

// NewCopyStmt builds an immutable CopyStmt from p.
func NewCopyStmt(p CopyStmtParams) *CopyStmt {
	return &CopyStmt{
		path:  p.Path,
		param: p.Param,
		span:  p.Span,
	}
}

func (c *CopyStmt) Path() Ident       { return c.path }
func (c *CopyStmt) Param() *ParamExpr { return c.param }

// StartTransactionStmtParams carries the field values for NewStartTransactionStmt. Slices and
// pointer fields are copied on construction.
type StartTransactionStmtParams struct {
	Span Span
}

// NewStartTransactionStmt builds an immutable StartTransactionStmt from p.
func NewStartTransactionStmt(p StartTransactionStmtParams) *StartTransactionStmt {
	return &StartTransactionStmt{
		span: p.Span,
	}
}

// CommitStmtParams carries the field values for NewCommitStmt. Slices and
// pointer fields are copied on construction.
type CommitStmtParams struct {
	Span Span
}

// NewCommitStmt builds an immutable CommitStmt from p.
func NewCommitStmt(p CommitStmtParams) *CommitStmt {
	return &CommitStmt{
		span: p.Span,
	}
}

// RollbackStmtParams carries the field values for NewRollbackStmt. Slices and
// pointer fields are copied on construction.
type RollbackStmtParams struct {
	Span Span
}

// NewRollbackStmt builds an immutable RollbackStmt from p.
func NewRollbackStmt(p RollbackStmtParams) *RollbackStmt {
	return &RollbackStmt{
		span: p.Span,
	}
}
