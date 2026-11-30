package ast

import "strings"

// LiteralKind identifies the kind of SQL literal in LiteralExpr.
type LiteralKind int

const (
	LitNull LiteralKind = iota + 1
	LitBool
	LitInt
	LitFloat
	LitString
	LitBytes
	LitBitString
)

// BytesKind distinguishes hexadecimal vs base64 byte literals.
type BytesKind int

const (
	BytesHex BytesKind = iota + 1
	BytesBase64
)

// UnaryOp identifies a unary operator. The grammar's only prefix operator on
// expressions is NOT (or !); a leading '-' is part of a numeric literal.
type UnaryOp int

const (
	UnaryNot UnaryOp = iota + 1
)

// BinaryOp identifies a binary operator.
type BinaryOp int

const (
	OpAdd BinaryOp = iota + 1
	OpSub
	OpMul
	OpDiv
	OpMod
	OpIntDiv
	OpModWord
	OpEq
	OpNeq
	OpLt
	OpLte
	OpGt
	OpGte
	OpIsDistinctFrom
	OpIsNotDistinctFrom
	OpAnd
	OpOr
	OpXor
	OpBitAnd
	OpBitOr
	OpBitXor
	OpShiftLeft
	OpShiftRight
)

// IsTestValue identifies the right-hand test target of an IS [NOT] expression.
type IsTestValue int

const (
	IsNull IsTestValue = iota + 1
	IsTrue
	IsFalse
)

// NullTreatment identifies IGNORE/RESPECT NULLS on ARRAY_AGG.
type NullTreatment int

const (
	NullTreatmentDefault NullTreatment = iota
	NullTreatmentIgnore
	NullTreatmentRespect
)

// TrimMode identifies BOTH / LEADING / TRAILING in TRIM(...).
type TrimMode int

const (
	TrimDefault TrimMode = iota
	TrimBoth
	TrimLeading
	TrimTrailing
)

// LiteralExpr represents a SQL literal value.
type LiteralExpr struct {
	kind      LiteralKind
	boolVal   bool
	strVal    string
	numText   string
	bytesKind BytesKind
	national  bool
	charset   string
	collate   string
	notNull   bool
	span      Span
}

func (e *LiteralExpr) Pos() Span                   { return e.span }
func (*LiteralExpr) isExpr()                       {}
func (e *LiteralExpr) formatTo(b *strings.Builder) { formatLiteral(b, e) }

// KeywordExpr is a bare keyword used as an option value (for example the
// HNSW metric COSINE_METRIC). It is never a column reference.
type KeywordExpr struct {
	keyword string
	span    Span
}

func (e *KeywordExpr) Pos() Span                   { return e.span }
func (*KeywordExpr) isExpr()                       {}
func (e *KeywordExpr) formatTo(b *strings.Builder) { b.WriteString(e.keyword) }

// ColumnRefExpr represents a bare or qualified column reference.
type ColumnRefExpr struct {
	name QualifiedName
	span Span
}

func (e *ColumnRefExpr) Pos() Span                   { return e.span }
func (*ColumnRefExpr) isExpr()                       {}
func (e *ColumnRefExpr) formatTo(b *strings.Builder) { b.WriteString(e.name.String()) }

// ParamExpr represents a positional (?) or named (?name / $name) parameter.
type ParamExpr struct {
	name   string
	named  bool
	prefix byte
	span   Span
}

func (e *ParamExpr) Pos() Span                   { return e.span }
func (*ParamExpr) isExpr()                       {}
func (e *ParamExpr) formatTo(b *strings.Builder) { formatParam(b, e) }

// ParenExpr represents a parenthesized scalar/boolean expression: (expr).
type ParenExpr struct {
	inner Expr
	span  Span
}

func (e *ParenExpr) Pos() Span { return e.span }
func (*ParenExpr) isExpr()     {}
func (e *ParenExpr) formatTo(b *strings.Builder) {
	b.WriteByte('(')
	e.inner.formatTo(b)
	b.WriteByte(')')
}

// UnaryExpr represents a unary operation such as NOT expr.
type UnaryExpr struct {
	op      UnaryOp
	operand Expr
	span    Span
}

func (e *UnaryExpr) Pos() Span                   { return e.span }
func (*UnaryExpr) isExpr()                       {}
func (e *UnaryExpr) formatTo(b *strings.Builder) { formatUnary(b, e) }

// BinaryExpr represents a binary arithmetic, comparison, logical, or bitwise expression.
type BinaryExpr struct {
	op    BinaryOp
	left  Expr
	right Expr
	span  Span
}

func (e *BinaryExpr) Pos() Span                   { return e.span }
func (*BinaryExpr) isExpr()                       {}
func (e *BinaryExpr) formatTo(b *strings.Builder) { formatBinary(b, e) }

// BetweenExpr represents expr [NOT] BETWEEN low AND high.
type BetweenExpr struct {
	not  bool
	expr Expr
	low  Expr
	high Expr
	span Span
}

func (e *BetweenExpr) Pos() Span { return e.span }
func (*BetweenExpr) isExpr()     {}
func (e *BetweenExpr) formatTo(b *strings.Builder) {
	e.expr.formatTo(b)
	if e.not {
		b.WriteString(" NOT")
	}
	b.WriteString(" BETWEEN ")
	e.low.formatTo(b)
	b.WriteString(" AND ")
	e.high.formatTo(b)
}

// InExpr represents expr [NOT] IN (list | subquery | param | column).
type InExpr struct {
	not    bool
	expr   Expr
	list   []Expr
	query  QueryExpr
	param  *ParamExpr
	column *ColumnRefExpr
	span   Span
}

func (e *InExpr) Pos() Span                   { return e.span }
func (*InExpr) isExpr()                       {}
func (e *InExpr) formatTo(b *strings.Builder) { formatIn(b, e) }

// LikeExpr represents expr [NOT] LIKE pattern [ESCAPE escape].
type LikeExpr struct {
	not       bool
	expr      Expr
	pattern   Expr
	escape    string
	hasEscape bool
	span      Span
}

func (e *LikeExpr) Pos() Span { return e.span }
func (*LikeExpr) isExpr()     {}
func (e *LikeExpr) formatTo(b *strings.Builder) {
	e.expr.formatTo(b)
	if e.not {
		b.WriteString(" NOT")
	}
	b.WriteString(" LIKE ")
	e.pattern.formatTo(b)
	if e.hasEscape {
		b.WriteString(" ESCAPE ")
		writeQuotedString(b, e.escape)
	}
}

// IsExpr represents expr IS [NOT] NULL|TRUE|FALSE.
type IsExpr struct {
	not  bool
	expr Expr
	test IsTestValue
	span Span
}

func (e *IsExpr) Pos() Span                   { return e.span }
func (*IsExpr) isExpr()                       {}
func (e *IsExpr) formatTo(b *strings.Builder) { formatIs(b, e) }

// ExistsExpr represents EXISTS (query).
type ExistsExpr struct {
	query QueryExpr
	span  Span
}

func (e *ExistsExpr) Pos() Span { return e.span }
func (*ExistsExpr) isExpr()     {}
func (e *ExistsExpr) formatTo(b *strings.Builder) {
	b.WriteString("EXISTS (")
	e.query.formatTo(b)
	b.WriteByte(')')
}

// SubqueryExpr represents a scalar subquery (query).
type SubqueryExpr struct {
	query QueryExpr
	span  Span
}

func (e *SubqueryExpr) Pos() Span { return e.span }
func (*SubqueryExpr) isExpr()     {}
func (e *SubqueryExpr) formatTo(b *strings.Builder) {
	b.WriteByte('(')
	e.query.formatTo(b)
	b.WriteByte(')')
}

// CaseWhen represents a single WHEN cond THEN then branch inside CASE.
type CaseWhen struct {
	cond Expr
	then Expr
	span Span
}

// Pos returns the source span of w.
func (w CaseWhen) Pos() Span { return w.span }

func (w CaseWhen) formatTo(b *strings.Builder) {
	b.WriteString("WHEN ")
	w.cond.formatTo(b)
	b.WriteString(" THEN ")
	w.then.formatTo(b)
}

// CaseExpr represents CASE [subject] WHEN ... THEN ... [ELSE ...] END.
type CaseExpr struct {
	subject  Expr
	whens    []CaseWhen
	elseExpr Expr
	span     Span
}

func (e *CaseExpr) Pos() Span                   { return e.span }
func (*CaseExpr) isExpr()                       {}
func (e *CaseExpr) formatTo(b *strings.Builder) { formatCase(b, e) }

// CastExpr represents CAST(expr AS type) or CONVERT(expr, type) / CONVERT(expr USING charset).
type CastExpr struct {
	expr         Expr
	targetType   ColumnType
	isConvert    bool
	usingCharset string
	span         Span
}

func (e *CastExpr) Pos() Span                   { return e.span }
func (*CastExpr) isExpr()                       {}
func (e *CastExpr) formatTo(b *strings.Builder) { formatCast(b, e) }

// FuncArg represents an argument in a function call, optionally named via key => value.
type FuncArg struct {
	name  *Ident
	value Expr
	span  Span
}

// Pos returns the source span of a.
func (a FuncArg) Pos() Span { return a.span }

func (a FuncArg) formatTo(b *strings.Builder) {
	if a.name != nil {
		b.WriteString(a.name.String())
		b.WriteString(" => ")
	}
	a.value.formatTo(b)
}

// WindowSpec represents an OVER (...) or OVER window_name specification.
type WindowSpec struct {
	windowName  *Ident
	partitionBy []QualifiedName
	orderBy     []OrderByItem
	efSearch    []string
	hasParens   bool
	span        Span
}

// Pos returns the source span of w.
func (w WindowSpec) Pos() Span { return w.span }

func (w WindowSpec) formatTo(b *strings.Builder) { formatWindowSpec(b, &w) }

// FuncCallKind records which functionCall grammar alternative produced a
// FuncCallExpr, so a binder never has to guess from the name: a user-defined
// function may share its name with a built-in (written "upper"(x)).
type FuncCallKind int

const (
	// FuncBuiltin is a built-in scalar function (scalarFunctionCall).
	FuncBuiltin FuncCallKind = iota + 1
	// FuncUserDefined is a user-defined scalar function (userDefinedScalarFunctionCall).
	FuncUserDefined
	// FuncAggregate is an aggregate, optionally windowed (aggregateWindowedFunction).
	FuncAggregate
	// FuncWindow is a window-only function such as LAG or ROW_NUMBER (nonAggregateWindowedFunction).
	FuncWindow
	// FuncSpecific is a specificFunction spelled as a call: CURRENT_DATE and friends, and CHAR.
	FuncSpecific
)

func (k FuncCallKind) String() string {
	switch k {
	case FuncBuiltin:
		return "builtin"
	case FuncUserDefined:
		return "user-defined"
	case FuncAggregate:
		return "aggregate"
	case FuncWindow:
		return "window"
	case FuncSpecific:
		return "specific"
	default:
		return "unknown"
	}
}

// FuncCallExpr represents scalar, aggregate, window, and niladic SQL function calls.
type FuncCallExpr struct {
	kind          FuncCallKind
	name          Ident
	niladic       bool
	star          bool
	distinct      bool
	all           bool
	args          []FuncArg
	argList       bool
	nullTreatment NullTreatment
	orderBy       []OrderByItem
	limit         Expr
	separator     string
	hasSeparator  bool
	usingCharset  string
	over          *WindowSpec
	span          Span
}

func (e *FuncCallExpr) Pos() Span                   { return e.span }
func (*FuncCallExpr) isExpr()                       {}
func (e *FuncCallExpr) formatTo(b *strings.Builder) { formatFuncCall(b, e) }

// PositionExpr represents POSITION(substr IN target).
type PositionExpr struct {
	substr Expr
	target Expr
	span   Span
}

func (e *PositionExpr) Pos() Span { return e.span }
func (*PositionExpr) isExpr()     {}
func (e *PositionExpr) formatTo(b *strings.Builder) {
	b.WriteString("POSITION(")
	e.substr.formatTo(b)
	b.WriteString(" IN ")
	e.target.formatTo(b)
	b.WriteByte(')')
}

// SubstrExpr represents SUBSTR|SUBSTRING(source FROM from [FOR for]).
type SubstrExpr struct {
	keyword string
	source  Expr
	from    Expr
	forExpr Expr
	span    Span
}

func (e *SubstrExpr) Pos() Span                   { return e.span }
func (*SubstrExpr) isExpr()                       {}
func (e *SubstrExpr) formatTo(b *strings.Builder) { formatSubstr(b, e) }

// TrimExpr represents TRIM([BOTH|LEADING|TRAILING] [char] FROM target).
type TrimExpr struct {
	mode   TrimMode
	char   Expr
	target Expr
	span   Span
}

func (e *TrimExpr) Pos() Span                   { return e.span }
func (*TrimExpr) isExpr()                       {}
func (e *TrimExpr) formatTo(b *strings.Builder) { formatTrim(b, e) }

// ExtractExpr represents EXTRACT(unit FROM source).
type ExtractExpr struct {
	unit   string
	source Expr
	span   Span
}

func (e *ExtractExpr) Pos() Span { return e.span }
func (*ExtractExpr) isExpr()     {}
func (e *ExtractExpr) formatTo(b *strings.Builder) {
	b.WriteString("EXTRACT(")
	b.WriteString(e.unit)
	b.WriteString(" FROM ")
	e.source.formatTo(b)
	b.WriteByte(')')
}

// ValuesFuncExpr represents VALUES(column) in specificFunction.
type ValuesFuncExpr struct {
	column QualifiedName
	span   Span
}

func (e *ValuesFuncExpr) Pos() Span { return e.span }
func (*ValuesFuncExpr) isExpr()     {}
func (e *ValuesFuncExpr) formatTo(b *strings.Builder) {
	b.WriteString("VALUES(")
	b.WriteString(e.column.String())
	b.WriteByte(')')
}

// NamedExpr represents expr [AS alias] in record constructors and VALUES rows.
type NamedExpr struct {
	expr     Expr
	alias    Ident
	hasAlias bool
	span     Span
}

// Pos returns the source span of n.
func (n NamedExpr) Pos() Span { return n.span }

func (n NamedExpr) formatTo(b *strings.Builder) {
	n.expr.formatTo(b)
	if n.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(n.alias.String())
	}
}

// RecordConstructorExpr represents [STRUCT type] (fields... | * | uid.*).
type RecordConstructorExpr struct {
	typeName      *Ident
	star          bool
	starQualifier *Ident
	fields        []NamedExpr
	span          Span
}

func (e *RecordConstructorExpr) Pos() Span                   { return e.span }
func (*RecordConstructorExpr) isExpr()                       {}
func (e *RecordConstructorExpr) formatTo(b *strings.Builder) { formatRecordCtor(b, e) }

// ArrayConstructorExpr represents [elem1, elem2, ...].
type ArrayConstructorExpr struct {
	elements []Expr
	span     Span
}

func (e *ArrayConstructorExpr) Pos() Span { return e.span }
func (*ArrayConstructorExpr) isExpr()     {}
func (e *ArrayConstructorExpr) formatTo(b *strings.Builder) {
	b.WriteByte('[')
	for i, elem := range e.elements {
		if i > 0 {
			b.WriteString(", ")
		}
		elem.formatTo(b)
	}
	b.WriteByte(']')
}

// SubscriptExpr represents base[index].
type SubscriptExpr struct {
	base  Expr
	index Expr
	span  Span
}

func (e *SubscriptExpr) Pos() Span { return e.span }
func (*SubscriptExpr) isExpr()     {}
func (e *SubscriptExpr) formatTo(b *strings.Builder) {
	e.base.formatTo(b)
	b.WriteByte('[')
	e.index.formatTo(b)
	b.WriteByte(']')
}
