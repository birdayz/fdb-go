package ast

import "slices"

// TemplateOptionParams carries the field values for NewTemplateOption. Slices and
// pointer fields are copied on construction.
type TemplateOptionParams struct {
	Kind  TemplateOptionKind
	Value bool
	Span  Span
}

// NewTemplateOption builds an immutable TemplateOption from p.
func NewTemplateOption(p TemplateOptionParams) TemplateOption {
	return TemplateOption{
		kind:  p.Kind,
		value: p.Value,
		span:  p.Span,
	}
}

func (t TemplateOption) Kind() TemplateOptionKind { return t.kind }
func (t TemplateOption) Value() bool              { return t.value }

// ColumnTypeParams carries the field values for NewColumnType. Slices and
// pointer fields are copied on construction.
type ColumnTypeParams struct {
	Kind        ColumnTypeKind
	CustomName  Ident
	TypeKeyword bool
	VectorDims  int64
	VectorElem  VectorElementType
	Array       bool
	Span        Span
}

// NewColumnType builds an immutable ColumnType from p.
func NewColumnType(p ColumnTypeParams) ColumnType {
	return ColumnType{
		kind:        p.Kind,
		customName:  p.CustomName,
		typeKeyword: p.TypeKeyword,
		vectorDims:  p.VectorDims,
		vectorElem:  p.VectorElem,
		array:       p.Array,
		span:        p.Span,
	}
}

func (c ColumnType) Kind() ColumnTypeKind          { return c.kind }
func (c ColumnType) CustomName() Ident             { return c.customName }
func (c ColumnType) TypeKeyword() bool             { return c.typeKeyword }
func (c ColumnType) VectorDims() int64             { return c.vectorDims }
func (c ColumnType) VectorElem() VectorElementType { return c.vectorElem }
func (c ColumnType) Array() bool                   { return c.array }

// ColumnDefParams carries the field values for NewColumnDef. Slices and
// pointer fields are copied on construction.
type ColumnDefParams struct {
	Name         Ident
	Type         ColumnType
	NotNull      bool
	ExplicitNull bool
	Span         Span
}

// NewColumnDef builds an immutable ColumnDef from p.
func NewColumnDef(p ColumnDefParams) ColumnDef {
	return ColumnDef{
		name:         p.Name,
		typ:          p.Type,
		notNull:      p.NotNull,
		explicitNull: p.ExplicitNull,
		span:         p.Span,
	}
}

func (c ColumnDef) Name() Ident        { return c.name }
func (c ColumnDef) Type() ColumnType   { return c.typ }
func (c ColumnDef) NotNull() bool      { return c.notNull }
func (c ColumnDef) ExplicitNull() bool { return c.explicitNull }

// IndexColumnSpecParams carries the field values for NewIndexColumnSpec. Slices and
// pointer fields are copied on construction.
type IndexColumnSpecParams struct {
	Name  Ident
	Dir   SortDir
	Nulls NullsOrder
	Span  Span
}

// NewIndexColumnSpec builds an immutable IndexColumnSpec from p.
func NewIndexColumnSpec(p IndexColumnSpecParams) IndexColumnSpec {
	return IndexColumnSpec{
		name:  p.Name,
		dir:   p.Dir,
		nulls: p.Nulls,
		span:  p.Span,
	}
}

func (i IndexColumnSpec) Name() Ident       { return i.name }
func (i IndexColumnSpec) Dir() SortDir      { return i.dir }
func (i IndexColumnSpec) Nulls() NullsOrder { return i.nulls }

// IndexOptionParams carries the field values for NewIndexOption. Slices and
// pointer fields are copied on construction.
type IndexOptionParams struct {
	Name     Ident
	Value    Expr
	HasValue bool
	Span     Span
}

// NewIndexOption builds an immutable IndexOption from p.
func NewIndexOption(p IndexOptionParams) IndexOption {
	return IndexOption{
		name:     p.Name,
		value:    p.Value,
		hasValue: p.HasValue,
		span:     p.Span,
	}
}

func (i IndexOption) Name() Ident    { return i.name }
func (i IndexOption) Value() Expr    { return i.value }
func (i IndexOption) HasValue() bool { return i.hasValue }

// StructDefParams carries the field values for NewStructDef. Slices and
// pointer fields are copied on construction.
type StructDefParams struct {
	Name    Ident
	Columns []ColumnDef
	Span    Span
}

// NewStructDef builds an immutable StructDef from p.
func NewStructDef(p StructDefParams) *StructDef {
	return &StructDef{
		name:    p.Name,
		columns: slices.Clone(p.Columns),
		span:    p.Span,
	}
}

func (s *StructDef) Name() Ident          { return s.name }
func (s *StructDef) Columns() []ColumnDef { return slices.Clone(s.columns) }

// TableDefParams carries the field values for NewTableDef. Slices and
// pointer fields are copied on construction.
type TableDefParams struct {
	Name          Ident
	Columns       []ColumnDef
	PrimaryKey    []QualifiedName
	SingleRowOnly bool
	Span          Span
}

// NewTableDef builds an immutable TableDef from p.
func NewTableDef(p TableDefParams) *TableDef {
	return &TableDef{
		name:          p.Name,
		columns:       slices.Clone(p.Columns),
		primaryKey:    slices.Clone(p.PrimaryKey),
		singleRowOnly: p.SingleRowOnly,
		span:          p.Span,
	}
}

func (t *TableDef) Name() Ident                 { return t.name }
func (t *TableDef) Columns() []ColumnDef        { return slices.Clone(t.columns) }
func (t *TableDef) PrimaryKey() []QualifiedName { return slices.Clone(t.primaryKey) }
func (t *TableDef) SingleRowOnly() bool         { return t.singleRowOnly }

// EnumDefParams carries the field values for NewEnumDef. Slices and
// pointer fields are copied on construction.
type EnumDefParams struct {
	Name   Ident
	Values []string
	Span   Span
}

// NewEnumDef builds an immutable EnumDef from p.
func NewEnumDef(p EnumDefParams) *EnumDef {
	return &EnumDef{
		name:   p.Name,
		values: slices.Clone(p.Values),
		span:   p.Span,
	}
}

func (e *EnumDef) Name() Ident      { return e.name }
func (e *EnumDef) Values() []string { return slices.Clone(e.values) }

// IndexDefParams carries the field values for NewIndexDef. Slices and
// pointer fields are copied on construction.
type IndexDefParams struct {
	Unique      bool
	Vector      bool
	Fulltext    bool
	Name        Ident
	Engine      string
	Source      QualifiedName
	AsQuery     QueryExpr
	Columns     []IndexColumnSpec
	Include     []Ident
	PartitionBy []IndexColumnSpec
	Attributes  []string
	Options     []IndexOption
	Span        Span
}

// NewIndexDef builds an immutable IndexDef from p.
func NewIndexDef(p IndexDefParams) *IndexDef {
	return &IndexDef{
		unique:      p.Unique,
		vector:      p.Vector,
		fulltext:    p.Fulltext,
		name:        p.Name,
		engine:      p.Engine,
		source:      p.Source,
		asQuery:     p.AsQuery,
		columns:     slices.Clone(p.Columns),
		include:     slices.Clone(p.Include),
		partitionBy: slices.Clone(p.PartitionBy),
		attributes:  slices.Clone(p.Attributes),
		options:     slices.Clone(p.Options),
		span:        p.Span,
	}
}

func (i *IndexDef) Unique() bool                   { return i.unique }
func (i *IndexDef) Vector() bool                   { return i.vector }
func (i *IndexDef) Fulltext() bool                 { return i.fulltext }
func (i *IndexDef) Name() Ident                    { return i.name }
func (i *IndexDef) Engine() string                 { return i.engine }
func (i *IndexDef) Source() QualifiedName          { return i.source }
func (i *IndexDef) AsQuery() QueryExpr             { return i.asQuery }
func (i *IndexDef) Columns() []IndexColumnSpec     { return slices.Clone(i.columns) }
func (i *IndexDef) Include() []Ident               { return slices.Clone(i.include) }
func (i *IndexDef) PartitionBy() []IndexColumnSpec { return slices.Clone(i.partitionBy) }
func (i *IndexDef) Attributes() []string           { return slices.Clone(i.attributes) }
func (i *IndexDef) Options() []IndexOption         { return slices.Clone(i.options) }

// ViewDefParams carries the field values for NewViewDef. Slices and
// pointer fields are copied on construction.
type ViewDefParams struct {
	Name  QualifiedName
	Query QueryExpr
	Span  Span
}

// NewViewDef builds an immutable ViewDef from p.
func NewViewDef(p ViewDefParams) *ViewDef {
	return &ViewDef{
		name:  p.Name,
		query: p.Query,
		span:  p.Span,
	}
}

func (v *ViewDef) Name() QualifiedName { return v.name }
func (v *ViewDef) Query() QueryExpr    { return v.query }

// DeclaredFunctionDefParams carries the field values for NewDeclaredFunctionDef. Slices and
// pointer fields are copied on construction.
type DeclaredFunctionDefParams struct {
	Name   Ident
	Params []FuncParamDef
	Query  QueryExpr
	Span   Span
}

// NewDeclaredFunctionDef builds an immutable DeclaredFunctionDef from p.
func NewDeclaredFunctionDef(p DeclaredFunctionDefParams) DeclaredFunctionDef {
	return DeclaredFunctionDef{
		name:   p.Name,
		params: slices.Clone(p.Params),
		query:  p.Query,
		span:   p.Span,
	}
}

func (d DeclaredFunctionDef) Name() Ident            { return d.name }
func (d DeclaredFunctionDef) Params() []FuncParamDef { return slices.Clone(d.params) }
func (d DeclaredFunctionDef) Query() QueryExpr       { return d.query }

// StoredQueryDefParams carries the field values for NewStoredQueryDef. Slices and
// pointer fields are copied on construction.
type StoredQueryDefParams struct {
	Name     Ident
	Declared []DeclaredFunctionDef
	Query    QueryExpr
	Span     Span
}

// NewStoredQueryDef builds an immutable StoredQueryDef from p.
func NewStoredQueryDef(p StoredQueryDefParams) *StoredQueryDef {
	return &StoredQueryDef{
		name:     p.Name,
		declared: slices.Clone(p.Declared),
		query:    p.Query,
		span:     p.Span,
	}
}

func (s *StoredQueryDef) Name() Ident                     { return s.name }
func (s *StoredQueryDef) Declared() []DeclaredFunctionDef { return slices.Clone(s.declared) }
func (s *StoredQueryDef) Query() QueryExpr                { return s.query }

// FuncParamDefParams carries the field values for NewFuncParamDef. Slices and
// pointer fields are copied on construction.
type FuncParamDefParams struct {
	Mode    FuncParamMode
	Name    *Ident
	Type    ColumnType
	Default Expr
	Span    Span
}

// NewFuncParamDef builds an immutable FuncParamDef from p.
func NewFuncParamDef(p FuncParamDefParams) FuncParamDef {
	return FuncParamDef{
		mode:       p.Mode,
		name:       clonePtr(p.Name),
		typ:        p.Type,
		defaultVal: p.Default,
		span:       p.Span,
	}
}

func (f FuncParamDef) Mode() FuncParamMode { return f.mode }

// Name returns the Name value and whether it is present.
func (f FuncParamDef) Name() (Ident, bool) {
	if f.name == nil {
		var zero Ident
		return zero, false
	}
	return *f.name, true
}

func (f FuncParamDef) Type() ColumnType { return f.typ }
func (f FuncParamDef) Default() Expr    { return f.defaultVal }

// TableFuncColumnParams carries the field values for NewTableFuncColumn. Slices and
// pointer fields are copied on construction.
type TableFuncColumnParams struct {
	Name Ident
	Type ColumnType
	Span Span
}

// NewTableFuncColumn builds an immutable TableFuncColumn from p.
func NewTableFuncColumn(p TableFuncColumnParams) TableFuncColumn {
	return TableFuncColumn{
		name: p.Name,
		typ:  p.Type,
		span: p.Span,
	}
}

func (t TableFuncColumn) Name() Ident      { return t.name }
func (t TableFuncColumn) Type() ColumnType { return t.typ }

// FuncReturnTypeParams carries the field values for NewFuncReturnType. Slices and
// pointer fields are copied on construction.
type FuncReturnTypeParams struct {
	DataType  *ColumnType
	TableCols []TableFuncColumn
	Span      Span
}

// NewFuncReturnType builds an immutable FuncReturnType from p.
func NewFuncReturnType(p FuncReturnTypeParams) FuncReturnType {
	return FuncReturnType{
		dataType:  clonePtr(p.DataType),
		tableCols: slices.Clone(p.TableCols),
		span:      p.Span,
	}
}

// DataType returns the DataType value and whether it is present.
func (f FuncReturnType) DataType() (ColumnType, bool) {
	if f.dataType == nil {
		var zero ColumnType
		return zero, false
	}
	return *f.dataType, true
}

func (f FuncReturnType) TableCols() []TableFuncColumn { return slices.Clone(f.tableCols) }

// FunctionDefParams carries the field values for NewFunctionDef. Slices and
// pointer fields are copied on construction.
type FunctionDefParams struct {
	Name              QualifiedName
	Params            []FuncParamDef
	Returns           *FuncReturnType
	Language          string
	ParamStyle        string
	HasParamStyle     bool
	Deterministic     *bool
	NullCall          string
	StaticDispatch    bool
	OnCommitDrop      bool
	BodyQuery         QueryExpr
	BodyExpr          Expr
	BodyReturnKeyword bool
	Span              Span
}

// NewFunctionDef builds an immutable FunctionDef from p.
func NewFunctionDef(p FunctionDefParams) *FunctionDef {
	return &FunctionDef{
		name:              p.Name,
		params:            slices.Clone(p.Params),
		returns:           clonePtr(p.Returns),
		language:          p.Language,
		paramStyle:        p.ParamStyle,
		hasParamStyle:     p.HasParamStyle,
		deterministic:     clonePtr(p.Deterministic),
		nullCall:          p.NullCall,
		staticDispatch:    p.StaticDispatch,
		onCommitDrop:      p.OnCommitDrop,
		bodyQuery:         p.BodyQuery,
		bodyExpr:          p.BodyExpr,
		bodyReturnKeyword: p.BodyReturnKeyword,
		span:              p.Span,
	}
}

func (f *FunctionDef) Name() QualifiedName    { return f.name }
func (f *FunctionDef) Params() []FuncParamDef { return slices.Clone(f.params) }

// Returns returns the Returns value and whether it is present.
func (f *FunctionDef) Returns() (FuncReturnType, bool) {
	if f.returns == nil {
		var zero FuncReturnType
		return zero, false
	}
	return *f.returns, true
}

func (f *FunctionDef) Language() string    { return f.language }
func (f *FunctionDef) ParamStyle() string  { return f.paramStyle }
func (f *FunctionDef) HasParamStyle() bool { return f.hasParamStyle }

// Deterministic returns the Deterministic value and whether it is present.
func (f *FunctionDef) Deterministic() (bool, bool) {
	if f.deterministic == nil {
		var zero bool
		return zero, false
	}
	return *f.deterministic, true
}

func (f *FunctionDef) NullCall() string        { return f.nullCall }
func (f *FunctionDef) StaticDispatch() bool    { return f.staticDispatch }
func (f *FunctionDef) OnCommitDrop() bool      { return f.onCommitDrop }
func (f *FunctionDef) BodyQuery() QueryExpr    { return f.bodyQuery }
func (f *FunctionDef) BodyExpr() Expr          { return f.bodyExpr }
func (f *FunctionDef) BodyReturnKeyword() bool { return f.bodyReturnKeyword }

// CreateDatabaseStmtParams carries the field values for NewCreateDatabaseStmt. Slices and
// pointer fields are copied on construction.
type CreateDatabaseStmtParams struct {
	Path Ident
	Span Span
}

// NewCreateDatabaseStmt builds an immutable CreateDatabaseStmt from p.
func NewCreateDatabaseStmt(p CreateDatabaseStmtParams) *CreateDatabaseStmt {
	return &CreateDatabaseStmt{
		path: p.Path,
		span: p.Span,
	}
}

func (c *CreateDatabaseStmt) Path() Ident { return c.path }

// DropDatabaseStmtParams carries the field values for NewDropDatabaseStmt. Slices and
// pointer fields are copied on construction.
type DropDatabaseStmtParams struct {
	IfExists bool
	Path     Ident
	Span     Span
}

// NewDropDatabaseStmt builds an immutable DropDatabaseStmt from p.
func NewDropDatabaseStmt(p DropDatabaseStmtParams) *DropDatabaseStmt {
	return &DropDatabaseStmt{
		ifExists: p.IfExists,
		path:     p.Path,
		span:     p.Span,
	}
}

func (d *DropDatabaseStmt) IfExists() bool { return d.ifExists }
func (d *DropDatabaseStmt) Path() Ident    { return d.path }

// CreateSchemaStmtParams carries the field values for NewCreateSchemaStmt. Slices and
// pointer fields are copied on construction.
type CreateSchemaStmtParams struct {
	Schema   Ident
	Template Ident
	Span     Span
}

// NewCreateSchemaStmt builds an immutable CreateSchemaStmt from p.
func NewCreateSchemaStmt(p CreateSchemaStmtParams) *CreateSchemaStmt {
	return &CreateSchemaStmt{
		schema:   p.Schema,
		template: p.Template,
		span:     p.Span,
	}
}

func (c *CreateSchemaStmt) Schema() Ident   { return c.schema }
func (c *CreateSchemaStmt) Template() Ident { return c.template }

// DropSchemaStmtParams carries the field values for NewDropSchemaStmt. Slices and
// pointer fields are copied on construction.
type DropSchemaStmtParams struct {
	IfExists bool
	Schema   Ident
	Span     Span
}

// NewDropSchemaStmt builds an immutable DropSchemaStmt from p.
func NewDropSchemaStmt(p DropSchemaStmtParams) *DropSchemaStmt {
	return &DropSchemaStmt{
		ifExists: p.IfExists,
		schema:   p.Schema,
		span:     p.Span,
	}
}

func (d *DropSchemaStmt) IfExists() bool { return d.ifExists }
func (d *DropSchemaStmt) Schema() Ident  { return d.schema }

// CreateSchemaTemplateStmtParams carries the field values for NewCreateSchemaTemplateStmt. Slices and
// pointer fields are copied on construction.
type CreateSchemaTemplateStmtParams struct {
	Name    Ident
	Clauses []TemplateClause
	Options []TemplateOption
	Span    Span
}

// NewCreateSchemaTemplateStmt builds an immutable CreateSchemaTemplateStmt from p.
func NewCreateSchemaTemplateStmt(p CreateSchemaTemplateStmtParams) *CreateSchemaTemplateStmt {
	return &CreateSchemaTemplateStmt{
		name:    p.Name,
		clauses: slices.Clone(p.Clauses),
		options: slices.Clone(p.Options),
		span:    p.Span,
	}
}

func (c *CreateSchemaTemplateStmt) Name() Ident               { return c.name }
func (c *CreateSchemaTemplateStmt) Clauses() []TemplateClause { return slices.Clone(c.clauses) }
func (c *CreateSchemaTemplateStmt) Options() []TemplateOption { return slices.Clone(c.options) }

// DropSchemaTemplateStmtParams carries the field values for NewDropSchemaTemplateStmt. Slices and
// pointer fields are copied on construction.
type DropSchemaTemplateStmtParams struct {
	IfExists bool
	Name     Ident
	Span     Span
}

// NewDropSchemaTemplateStmt builds an immutable DropSchemaTemplateStmt from p.
func NewDropSchemaTemplateStmt(p DropSchemaTemplateStmtParams) *DropSchemaTemplateStmt {
	return &DropSchemaTemplateStmt{
		ifExists: p.IfExists,
		name:     p.Name,
		span:     p.Span,
	}
}

func (d *DropSchemaTemplateStmt) IfExists() bool { return d.ifExists }
func (d *DropSchemaTemplateStmt) Name() Ident    { return d.name }

// CreateTempFunctionStmtParams carries the field values for NewCreateTempFunctionStmt. Slices and
// pointer fields are copied on construction.
type CreateTempFunctionStmtParams struct {
	OrReplace bool
	Func      *FunctionDef
	Span      Span
}

// NewCreateTempFunctionStmt builds an immutable CreateTempFunctionStmt from p.
func NewCreateTempFunctionStmt(p CreateTempFunctionStmtParams) *CreateTempFunctionStmt {
	return &CreateTempFunctionStmt{
		orReplace: p.OrReplace,
		funcVal:   p.Func,
		span:      p.Span,
	}
}

func (c *CreateTempFunctionStmt) OrReplace() bool    { return c.orReplace }
func (c *CreateTempFunctionStmt) Func() *FunctionDef { return c.funcVal }

// DropTempFunctionStmtParams carries the field values for NewDropTempFunctionStmt. Slices and
// pointer fields are copied on construction.
type DropTempFunctionStmtParams struct {
	IfExists bool
	Name     QualifiedName
	Span     Span
}

// NewDropTempFunctionStmt builds an immutable DropTempFunctionStmt from p.
func NewDropTempFunctionStmt(p DropTempFunctionStmtParams) *DropTempFunctionStmt {
	return &DropTempFunctionStmt{
		ifExists: p.IfExists,
		name:     p.Name,
		span:     p.Span,
	}
}

func (d *DropTempFunctionStmt) IfExists() bool      { return d.ifExists }
func (d *DropTempFunctionStmt) Name() QualifiedName { return d.name }
