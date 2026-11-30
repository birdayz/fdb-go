package ast

import "strings"

// TemplateOptionKind identifies a CREATE SCHEMA TEMPLATE WITH OPTIONS(...) key.
type TemplateOptionKind int

const (
	TmplOptEnableLongRows TemplateOptionKind = iota + 1
	TmplOptIntermingleTables
	TmplOptStoreRowVersions
)

// TemplateOption represents a single option in WITH OPTIONS(...).
type TemplateOption struct {
	kind  TemplateOptionKind
	value bool
	span  Span
}

// Pos returns the source span of o.
func (o TemplateOption) Pos() Span { return o.span }

func (o TemplateOption) formatTo(b *strings.Builder) {
	switch o.kind {
	case TmplOptEnableLongRows:
		b.WriteString("ENABLE_LONG_ROWS = ")
	case TmplOptIntermingleTables:
		b.WriteString("INTERMINGLE_TABLES = ")
	case TmplOptStoreRowVersions:
		b.WriteString("STORE_ROW_VERSIONS = ")
	}
	if o.value {
		b.WriteString("TRUE")
	} else {
		b.WriteString("FALSE")
	}
}

// ColumnTypeKind identifies a SQL column or cast target data type.
type ColumnTypeKind int

const (
	TypeBoolean ColumnTypeKind = iota + 1
	TypeInteger
	TypeBigInt
	TypeFloat
	TypeDouble
	TypeString
	TypeBytes
	TypeUUID
	TypeDate
	TypeTimestamp
	TypeVector
	TypeCustom
)

// VectorElementType identifies the element precision of a VECTOR(dims, elem) type.
type VectorElementType int

const (
	VecNone VectorElementType = iota
	VecFloat
	VecDouble
	VecHalf
)

// ColumnType represents a primitive, vector, custom struct/enum, or ARRAY type.
type ColumnType struct {
	kind        ColumnTypeKind
	customName  Ident
	typeKeyword bool
	vectorDims  int64
	vectorElem  VectorElementType
	array       bool
	span        Span
}

// WithArray returns a copy of t with the ARRAY flag set to array.
func (t ColumnType) WithArray(array bool) ColumnType {
	t.array = array
	return t
}

// WithSpan returns a copy of t carrying span.
func (t ColumnType) WithSpan(span Span) ColumnType {
	t.span = span
	return t
}

// Pos returns the source span of t.
func (t ColumnType) Pos() Span                   { return t.span }
func (t ColumnType) formatTo(b *strings.Builder) { formatColumnType(b, t) }

// ColumnDef represents a column definition in a table or struct definition.
type ColumnDef struct {
	name         Ident
	typ          ColumnType
	notNull      bool
	explicitNull bool
	span         Span
}

// Pos returns the source span of c.
func (c ColumnDef) Pos() Span { return c.span }

func (c ColumnDef) formatTo(b *strings.Builder) {
	b.WriteString(c.name.String())
	b.WriteByte(' ')
	c.typ.formatTo(b)
	if c.notNull {
		b.WriteString(" NOT NULL")
	} else if c.explicitNull {
		b.WriteString(" NULL")
	}
}

// IndexColumnSpec represents a column and optional sort order in an index definition.
type IndexColumnSpec struct {
	name  Ident
	dir   SortDir
	nulls NullsOrder
	span  Span
}

// Pos returns the source span of c.
func (c IndexColumnSpec) Pos() Span { return c.span }

func (c IndexColumnSpec) formatTo(b *strings.Builder) {
	b.WriteString(c.name.String())
	formatSortDir(b, c.dir)
	switch c.nulls {
	case NullsFirst:
		b.WriteString(" NULLS FIRST")
	case NullsLast:
		b.WriteString(" NULLS LAST")
	}
}

// IndexOption represents a flag or key=value option in an index OPTIONS(...) clause.
type IndexOption struct {
	name     Ident
	value    Expr
	hasValue bool
	span     Span
}

// Pos returns the source span of o.
func (o IndexOption) Pos() Span { return o.span }

func (o IndexOption) formatTo(b *strings.Builder) {
	b.WriteString(o.name.String())
	if o.hasValue && o.value != nil {
		b.WriteString(" = ")
		o.value.formatTo(b)
	}
}

// TemplateClause is the sealed marker interface for clauses inside CREATE SCHEMA TEMPLATE.
type TemplateClause interface {
	Node
	isTemplateClause()
}

// StructDef represents CREATE TYPE AS STRUCT name (columns...).
type StructDef struct {
	name    Ident
	columns []ColumnDef
	span    Span
}

func (d *StructDef) Pos() Span       { return d.span }
func (*StructDef) isTemplateClause() {}
func (d *StructDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE TYPE AS STRUCT ")
	b.WriteString(d.name.String())
	b.WriteString(" (")
	formatColumnDefs(b, d.columns)
	b.WriteByte(')')
}

// TableDef represents CREATE TABLE name (columns..., PRIMARY KEY(...) | SINGLE ROW ONLY).
type TableDef struct {
	name          Ident
	columns       []ColumnDef
	primaryKey    []QualifiedName
	singleRowOnly bool
	span          Span
}

func (d *TableDef) Pos() Span       { return d.span }
func (*TableDef) isTemplateClause() {}
func (d *TableDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE TABLE ")
	b.WriteString(d.name.String())
	b.WriteString(" (")
	formatColumnDefs(b, d.columns)
	if d.singleRowOnly {
		b.WriteString(", SINGLE ROW ONLY")
	} else if len(d.primaryKey) > 0 {
		b.WriteString(", PRIMARY KEY (")
		for i, pk := range d.primaryKey {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pk.String())
		}
		b.WriteByte(')')
	}
	b.WriteByte(')')
}

// EnumDef represents CREATE TYPE AS ENUM name ('v1', 'v2', ...).
type EnumDef struct {
	name   Ident
	values []string
	span   Span
}

func (d *EnumDef) Pos() Span       { return d.span }
func (*EnumDef) isTemplateClause() {}
func (d *EnumDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE TYPE AS ENUM ")
	b.WriteString(d.name.String())
	b.WriteString(" (")
	for i, val := range d.values {
		if i > 0 {
			b.WriteString(", ")
		}
		writeQuotedString(b, val)
	}
	b.WriteByte(')')
}

// IndexDef represents CREATE [UNIQUE|VECTOR|FULLTEXT] INDEX name ...
type IndexDef struct {
	unique      bool
	vector      bool
	fulltext    bool
	name        Ident
	engine      string
	source      QualifiedName
	asQuery     QueryExpr
	columns     []IndexColumnSpec
	include     []Ident
	partitionBy []IndexColumnSpec
	attributes  []string
	options     []IndexOption
	span        Span
}

func (d *IndexDef) Pos() Span                   { return d.span }
func (*IndexDef) isTemplateClause()             {}
func (d *IndexDef) formatTo(b *strings.Builder) { formatIndexDef(b, d) }

// ViewDef represents CREATE VIEW name AS query.
type ViewDef struct {
	name  QualifiedName
	query QueryExpr
	span  Span
}

func (d *ViewDef) Pos() Span       { return d.span }
func (*ViewDef) isTemplateClause() {}
func (d *ViewDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE VIEW ")
	b.WriteString(d.name.String())
	b.WriteString(" AS ")
	d.query.formatTo(b)
}

// DeclaredFunctionDef represents DECLARE FUNCTION name(params...) AS (query) in a stored query.
type DeclaredFunctionDef struct {
	name   Ident
	params []FuncParamDef
	query  QueryExpr
	span   Span
}

// Pos returns the source span of d.
func (d DeclaredFunctionDef) Pos() Span { return d.span }

func (d DeclaredFunctionDef) formatTo(b *strings.Builder) {
	b.WriteString("FUNCTION ")
	b.WriteString(d.name.String())
	formatFuncParams(b, d.params)
	b.WriteString(" AS (")
	d.query.formatTo(b)
	b.WriteByte(')')
}

// StoredQueryDef represents CREATE STORED QUERY name [DECLARE ...] AS query.
type StoredQueryDef struct {
	name     Ident
	declared []DeclaredFunctionDef
	query    QueryExpr
	span     Span
}

func (d *StoredQueryDef) Pos() Span       { return d.span }
func (*StoredQueryDef) isTemplateClause() {}
func (d *StoredQueryDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE STORED QUERY ")
	b.WriteString(d.name.String())
	if len(d.declared) > 0 {
		b.WriteString(" DECLARE ")
		for i, df := range d.declared {
			if i > 0 {
				b.WriteString("; ")
			}
			df.formatTo(b)
		}
	}
	b.WriteString(" AS ")
	d.query.formatTo(b)
}

// FuncParamMode identifies IN / OUT / INOUT on a SQL function parameter.
type FuncParamMode int

const (
	ParamModeDefault FuncParamMode = iota
	ParamModeIn
	ParamModeOut
	ParamModeInOut
)

// FuncParamDef represents a single parameter in a SQL function signature.
type FuncParamDef struct {
	mode       FuncParamMode
	name       *Ident
	typ        ColumnType
	defaultVal Expr
	span       Span
}

// Pos returns the source span of p.
func (p FuncParamDef) Pos() Span { return p.span }

func (p FuncParamDef) formatTo(b *strings.Builder) {
	switch p.mode {
	case ParamModeIn:
		b.WriteString("IN ")
	case ParamModeOut:
		b.WriteString("OUT ")
	case ParamModeInOut:
		b.WriteString("INOUT ")
	}
	if p.name != nil {
		b.WriteString(p.name.String())
		b.WriteByte(' ')
	}
	p.typ.formatTo(b)
	if p.defaultVal != nil {
		b.WriteString(" DEFAULT ")
		p.defaultVal.formatTo(b)
	}
}

// TableFuncColumn represents a column in RETURNS TABLE(...).
type TableFuncColumn struct {
	name Ident
	typ  ColumnType
	span Span
}

// Pos returns the source span of c.
func (c TableFuncColumn) Pos() Span { return c.span }

func (c TableFuncColumn) formatTo(b *strings.Builder) {
	b.WriteString(c.name.String())
	b.WriteByte(' ')
	c.typ.formatTo(b)
}

// FuncReturnType represents the RETURNS clause of a SQL function.
type FuncReturnType struct {
	dataType  *ColumnType
	tableCols []TableFuncColumn
	span      Span
}

// Pos returns the source span of r.
func (r FuncReturnType) Pos() Span { return r.span }

func (r FuncReturnType) formatTo(b *strings.Builder) {
	b.WriteString(" RETURNS ")
	if r.dataType != nil {
		r.dataType.formatTo(b)
		return
	}
	b.WriteString("TABLE (")
	for i, col := range r.tableCols {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(col.name.String())
		b.WriteByte(' ')
		col.typ.formatTo(b)
	}
	b.WriteByte(')')
}

// FunctionDef represents CREATE FUNCTION ... inside a schema template or temporary function.
type FunctionDef struct {
	name              QualifiedName
	params            []FuncParamDef
	returns           *FuncReturnType
	language          string
	paramStyle        string
	hasParamStyle     bool
	deterministic     *bool
	nullCall          string
	staticDispatch    bool
	onCommitDrop      bool
	bodyQuery         QueryExpr
	bodyExpr          Expr
	bodyReturnKeyword bool
	span              Span
}

func (d *FunctionDef) Pos() Span       { return d.span }
func (*FunctionDef) isTemplateClause() {}
func (d *FunctionDef) formatTo(b *strings.Builder) {
	b.WriteString("CREATE ")
	formatFuncDefBody(b, d)
}

// CreateDatabaseStmt represents CREATE DATABASE path.
type CreateDatabaseStmt struct {
	path Ident
	span Span
}

func (s *CreateDatabaseStmt) Pos() Span     { return s.span }
func (*CreateDatabaseStmt) isStatement()    {}
func (*CreateDatabaseStmt) isDDLStatement() {}
func (s *CreateDatabaseStmt) formatTo(b *strings.Builder) {
	b.WriteString("CREATE DATABASE ")
	b.WriteString(s.path.String())
}

// DropDatabaseStmt represents DROP DATABASE [IF EXISTS] path.
type DropDatabaseStmt struct {
	ifExists bool
	path     Ident
	span     Span
}

func (s *DropDatabaseStmt) Pos() Span     { return s.span }
func (*DropDatabaseStmt) isStatement()    {}
func (*DropDatabaseStmt) isDDLStatement() {}
func (s *DropDatabaseStmt) formatTo(b *strings.Builder) {
	b.WriteString("DROP DATABASE ")
	if s.ifExists {
		b.WriteString("IF EXISTS ")
	}
	b.WriteString(s.path.String())
}

// CreateSchemaStmt represents CREATE SCHEMA schema WITH TEMPLATE template.
type CreateSchemaStmt struct {
	schema   Ident
	template Ident
	span     Span
}

func (s *CreateSchemaStmt) Pos() Span     { return s.span }
func (*CreateSchemaStmt) isStatement()    {}
func (*CreateSchemaStmt) isDDLStatement() {}
func (s *CreateSchemaStmt) formatTo(b *strings.Builder) {
	b.WriteString("CREATE SCHEMA ")
	b.WriteString(s.schema.String())
	b.WriteString(" WITH TEMPLATE ")
	b.WriteString(s.template.String())
}

// DropSchemaStmt represents DROP SCHEMA [IF EXISTS] schema.
type DropSchemaStmt struct {
	ifExists bool
	schema   Ident
	span     Span
}

func (s *DropSchemaStmt) Pos() Span     { return s.span }
func (*DropSchemaStmt) isStatement()    {}
func (*DropSchemaStmt) isDDLStatement() {}
func (s *DropSchemaStmt) formatTo(b *strings.Builder) {
	b.WriteString("DROP SCHEMA ")
	if s.ifExists {
		b.WriteString("IF EXISTS ")
	}
	b.WriteString(s.schema.String())
}

// CreateSchemaTemplateStmt represents CREATE SCHEMA TEMPLATE name clauses... [WITH OPTIONS(...)].
type CreateSchemaTemplateStmt struct {
	name    Ident
	clauses []TemplateClause
	options []TemplateOption
	span    Span
}

func (s *CreateSchemaTemplateStmt) Pos() Span                   { return s.span }
func (*CreateSchemaTemplateStmt) isStatement()                  {}
func (*CreateSchemaTemplateStmt) isDDLStatement()               {}
func (s *CreateSchemaTemplateStmt) formatTo(b *strings.Builder) { formatCreateSchemaTemplate(b, s) }

// DropSchemaTemplateStmt represents DROP SCHEMA TEMPLATE [IF EXISTS] name.
type DropSchemaTemplateStmt struct {
	ifExists bool
	name     Ident
	span     Span
}

func (s *DropSchemaTemplateStmt) Pos() Span     { return s.span }
func (*DropSchemaTemplateStmt) isStatement()    {}
func (*DropSchemaTemplateStmt) isDDLStatement() {}
func (s *DropSchemaTemplateStmt) formatTo(b *strings.Builder) {
	b.WriteString("DROP SCHEMA TEMPLATE ")
	if s.ifExists {
		b.WriteString("IF EXISTS ")
	}
	b.WriteString(s.name.String())
}

// CreateTempFunctionStmt represents CREATE [OR REPLACE] TEMPORARY FUNCTION ...
type CreateTempFunctionStmt struct {
	orReplace bool
	funcVal   *FunctionDef
	span      Span
}

func (s *CreateTempFunctionStmt) Pos() Span     { return s.span }
func (*CreateTempFunctionStmt) isStatement()    {}
func (*CreateTempFunctionStmt) isDDLStatement() {}
func (s *CreateTempFunctionStmt) formatTo(b *strings.Builder) {
	b.WriteString("CREATE ")
	if s.orReplace {
		b.WriteString("OR REPLACE ")
	}
	b.WriteString("TEMPORARY ")
	if s.funcVal != nil {
		formatFuncDefBody(b, s.funcVal)
	}
}

// DropTempFunctionStmt represents DROP TEMPORARY FUNCTION [IF EXISTS] name.
type DropTempFunctionStmt struct {
	ifExists bool
	name     QualifiedName
	span     Span
}

func (s *DropTempFunctionStmt) Pos() Span     { return s.span }
func (*DropTempFunctionStmt) isStatement()    {}
func (*DropTempFunctionStmt) isDDLStatement() {}
func (s *DropTempFunctionStmt) formatTo(b *strings.Builder) {
	b.WriteString("DROP TEMPORARY FUNCTION ")
	if s.ifExists {
		b.WriteString("IF EXISTS ")
	}
	b.WriteString(s.name.String())
}

func formatColumnDefs(b *strings.Builder, cols []ColumnDef) {
	for i, c := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		c.formatTo(b)
	}
}

func formatFuncParams(b *strings.Builder, params []FuncParamDef) {
	b.WriteByte('(')
	for i, p := range params {
		if i > 0 {
			b.WriteString(", ")
		}
		p.formatTo(b)
	}
	b.WriteByte(')')
}
