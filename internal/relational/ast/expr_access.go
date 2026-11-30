package ast

import "slices"

// LiteralExprParams carries the field values for NewLiteralExpr. Slices and
// pointer fields are copied on construction.
type LiteralExprParams struct {
	Kind      LiteralKind
	BoolVal   bool
	StrVal    string
	NumText   string
	BytesKind BytesKind
	National  bool
	Charset   string
	Collate   string
	NotNull   bool
	Span      Span
}

// NewLiteralExpr builds an immutable LiteralExpr from p.
func NewLiteralExpr(p LiteralExprParams) *LiteralExpr {
	return &LiteralExpr{
		kind:      p.Kind,
		boolVal:   p.BoolVal,
		strVal:    p.StrVal,
		numText:   p.NumText,
		bytesKind: p.BytesKind,
		national:  p.National,
		charset:   p.Charset,
		collate:   p.Collate,
		notNull:   p.NotNull,
		span:      p.Span,
	}
}

func (l *LiteralExpr) Kind() LiteralKind    { return l.kind }
func (l *LiteralExpr) BoolVal() bool        { return l.boolVal }
func (l *LiteralExpr) StrVal() string       { return l.strVal }
func (l *LiteralExpr) NumText() string      { return l.numText }
func (l *LiteralExpr) BytesKind() BytesKind { return l.bytesKind }
func (l *LiteralExpr) National() bool       { return l.national }
func (l *LiteralExpr) Charset() string      { return l.charset }
func (l *LiteralExpr) Collate() string      { return l.collate }
func (l *LiteralExpr) NotNull() bool        { return l.notNull }

// KeywordExprParams carries the field values for NewKeywordExpr. Slices and
// pointer fields are copied on construction.
type KeywordExprParams struct {
	Keyword string
	Span    Span
}

// NewKeywordExpr builds an immutable KeywordExpr from p.
func NewKeywordExpr(p KeywordExprParams) *KeywordExpr {
	return &KeywordExpr{
		keyword: p.Keyword,
		span:    p.Span,
	}
}

// Keyword returns the keyword text as written (upper-cased by lowering).
func (k *KeywordExpr) Keyword() string { return k.keyword }

// ColumnRefExprParams carries the field values for NewColumnRefExpr. Slices and
// pointer fields are copied on construction.
type ColumnRefExprParams struct {
	Name QualifiedName
	Span Span
}

// NewColumnRefExpr builds an immutable ColumnRefExpr from p.
func NewColumnRefExpr(p ColumnRefExprParams) *ColumnRefExpr {
	return &ColumnRefExpr{
		name: p.Name,
		span: p.Span,
	}
}

func (c *ColumnRefExpr) Name() QualifiedName { return c.name }

// ParamExprParams carries the field values for NewParamExpr. Slices and
// pointer fields are copied on construction.
type ParamExprParams struct {
	Name   string
	Named  bool
	Prefix byte
	Span   Span
}

// NewParamExpr builds an immutable ParamExpr from p.
func NewParamExpr(p ParamExprParams) *ParamExpr {
	return &ParamExpr{
		name:   p.Name,
		named:  p.Named,
		prefix: p.Prefix,
		span:   p.Span,
	}
}

func (p *ParamExpr) Name() string { return p.name }
func (p *ParamExpr) Named() bool  { return p.named }
func (p *ParamExpr) Prefix() byte { return p.prefix }

// ParenExprParams carries the field values for NewParenExpr. Slices and
// pointer fields are copied on construction.
type ParenExprParams struct {
	Inner Expr
	Span  Span
}

// NewParenExpr builds an immutable ParenExpr from p.
func NewParenExpr(p ParenExprParams) *ParenExpr {
	return &ParenExpr{
		inner: p.Inner,
		span:  p.Span,
	}
}

func (p *ParenExpr) Inner() Expr { return p.inner }

// UnaryExprParams carries the field values for NewUnaryExpr. Slices and
// pointer fields are copied on construction.
type UnaryExprParams struct {
	Op      UnaryOp
	Operand Expr
	Span    Span
}

// NewUnaryExpr builds an immutable UnaryExpr from p.
func NewUnaryExpr(p UnaryExprParams) *UnaryExpr {
	return &UnaryExpr{
		op:      p.Op,
		operand: p.Operand,
		span:    p.Span,
	}
}

func (u *UnaryExpr) Op() UnaryOp   { return u.op }
func (u *UnaryExpr) Operand() Expr { return u.operand }

// BinaryExprParams carries the field values for NewBinaryExpr. Slices and
// pointer fields are copied on construction.
type BinaryExprParams struct {
	Op    BinaryOp
	Left  Expr
	Right Expr
	Span  Span
}

// NewBinaryExpr builds an immutable BinaryExpr from p.
func NewBinaryExpr(p BinaryExprParams) *BinaryExpr {
	return &BinaryExpr{
		op:    p.Op,
		left:  p.Left,
		right: p.Right,
		span:  p.Span,
	}
}

func (b *BinaryExpr) Op() BinaryOp { return b.op }
func (b *BinaryExpr) Left() Expr   { return b.left }
func (b *BinaryExpr) Right() Expr  { return b.right }

// BetweenExprParams carries the field values for NewBetweenExpr. Slices and
// pointer fields are copied on construction.
type BetweenExprParams struct {
	Not  bool
	Expr Expr
	Low  Expr
	High Expr
	Span Span
}

// NewBetweenExpr builds an immutable BetweenExpr from p.
func NewBetweenExpr(p BetweenExprParams) *BetweenExpr {
	return &BetweenExpr{
		not:  p.Not,
		expr: p.Expr,
		low:  p.Low,
		high: p.High,
		span: p.Span,
	}
}

func (b *BetweenExpr) Not() bool  { return b.not }
func (b *BetweenExpr) Expr() Expr { return b.expr }
func (b *BetweenExpr) Low() Expr  { return b.low }
func (b *BetweenExpr) High() Expr { return b.high }

// InExprParams carries the field values for NewInExpr. Slices and
// pointer fields are copied on construction.
type InExprParams struct {
	Not    bool
	Expr   Expr
	List   []Expr
	Query  QueryExpr
	Param  *ParamExpr
	Column *ColumnRefExpr
	Span   Span
}

// NewInExpr builds an immutable InExpr from p.
func NewInExpr(p InExprParams) *InExpr {
	return &InExpr{
		not:    p.Not,
		expr:   p.Expr,
		list:   slices.Clone(p.List),
		query:  p.Query,
		param:  p.Param,
		column: p.Column,
		span:   p.Span,
	}
}

func (i *InExpr) Not() bool              { return i.not }
func (i *InExpr) Expr() Expr             { return i.expr }
func (i *InExpr) List() []Expr           { return slices.Clone(i.list) }
func (i *InExpr) Query() QueryExpr       { return i.query }
func (i *InExpr) Param() *ParamExpr      { return i.param }
func (i *InExpr) Column() *ColumnRefExpr { return i.column }

// LikeExprParams carries the field values for NewLikeExpr. Slices and
// pointer fields are copied on construction.
type LikeExprParams struct {
	Not       bool
	Expr      Expr
	Pattern   Expr
	Escape    string
	HasEscape bool
	Span      Span
}

// NewLikeExpr builds an immutable LikeExpr from p.
func NewLikeExpr(p LikeExprParams) *LikeExpr {
	return &LikeExpr{
		not:       p.Not,
		expr:      p.Expr,
		pattern:   p.Pattern,
		escape:    p.Escape,
		hasEscape: p.HasEscape,
		span:      p.Span,
	}
}

func (l *LikeExpr) Not() bool       { return l.not }
func (l *LikeExpr) Expr() Expr      { return l.expr }
func (l *LikeExpr) Pattern() Expr   { return l.pattern }
func (l *LikeExpr) Escape() string  { return l.escape }
func (l *LikeExpr) HasEscape() bool { return l.hasEscape }

// IsExprParams carries the field values for NewIsExpr. Slices and
// pointer fields are copied on construction.
type IsExprParams struct {
	Not  bool
	Expr Expr
	Test IsTestValue
	Span Span
}

// NewIsExpr builds an immutable IsExpr from p.
func NewIsExpr(p IsExprParams) *IsExpr {
	return &IsExpr{
		not:  p.Not,
		expr: p.Expr,
		test: p.Test,
		span: p.Span,
	}
}

func (i *IsExpr) Not() bool         { return i.not }
func (i *IsExpr) Expr() Expr        { return i.expr }
func (i *IsExpr) Test() IsTestValue { return i.test }

// ExistsExprParams carries the field values for NewExistsExpr. Slices and
// pointer fields are copied on construction.
type ExistsExprParams struct {
	Query QueryExpr
	Span  Span
}

// NewExistsExpr builds an immutable ExistsExpr from p.
func NewExistsExpr(p ExistsExprParams) *ExistsExpr {
	return &ExistsExpr{
		query: p.Query,
		span:  p.Span,
	}
}

func (e *ExistsExpr) Query() QueryExpr { return e.query }

// SubqueryExprParams carries the field values for NewSubqueryExpr. Slices and
// pointer fields are copied on construction.
type SubqueryExprParams struct {
	Query QueryExpr
	Span  Span
}

// NewSubqueryExpr builds an immutable SubqueryExpr from p.
func NewSubqueryExpr(p SubqueryExprParams) *SubqueryExpr {
	return &SubqueryExpr{
		query: p.Query,
		span:  p.Span,
	}
}

func (s *SubqueryExpr) Query() QueryExpr { return s.query }

// CaseWhenParams carries the field values for NewCaseWhen. Slices and
// pointer fields are copied on construction.
type CaseWhenParams struct {
	Cond Expr
	Then Expr
	Span Span
}

// NewCaseWhen builds an immutable CaseWhen from p.
func NewCaseWhen(p CaseWhenParams) CaseWhen {
	return CaseWhen{
		cond: p.Cond,
		then: p.Then,
		span: p.Span,
	}
}

func (c CaseWhen) Cond() Expr { return c.cond }
func (c CaseWhen) Then() Expr { return c.then }

// CaseExprParams carries the field values for NewCaseExpr. Slices and
// pointer fields are copied on construction.
type CaseExprParams struct {
	Subject Expr
	Whens   []CaseWhen
	Else    Expr
	Span    Span
}

// NewCaseExpr builds an immutable CaseExpr from p.
func NewCaseExpr(p CaseExprParams) *CaseExpr {
	return &CaseExpr{
		subject:  p.Subject,
		whens:    slices.Clone(p.Whens),
		elseExpr: p.Else,
		span:     p.Span,
	}
}

func (c *CaseExpr) Subject() Expr     { return c.subject }
func (c *CaseExpr) Whens() []CaseWhen { return slices.Clone(c.whens) }
func (c *CaseExpr) Else() Expr        { return c.elseExpr }

// CastExprParams carries the field values for NewCastExpr. Slices and
// pointer fields are copied on construction.
type CastExprParams struct {
	Expr         Expr
	TargetType   ColumnType
	IsConvert    bool
	UsingCharset string
	Span         Span
}

// NewCastExpr builds an immutable CastExpr from p.
func NewCastExpr(p CastExprParams) *CastExpr {
	return &CastExpr{
		expr:         p.Expr,
		targetType:   p.TargetType,
		isConvert:    p.IsConvert,
		usingCharset: p.UsingCharset,
		span:         p.Span,
	}
}

func (c *CastExpr) Expr() Expr             { return c.expr }
func (c *CastExpr) TargetType() ColumnType { return c.targetType }
func (c *CastExpr) IsConvert() bool        { return c.isConvert }
func (c *CastExpr) UsingCharset() string   { return c.usingCharset }

// FuncArgParams carries the field values for NewFuncArg. Slices and
// pointer fields are copied on construction.
type FuncArgParams struct {
	Name  *Ident
	Value Expr
	Span  Span
}

// NewFuncArg builds an immutable FuncArg from p.
func NewFuncArg(p FuncArgParams) FuncArg {
	return FuncArg{
		name:  clonePtr(p.Name),
		value: p.Value,
		span:  p.Span,
	}
}

// Name returns the Name value and whether it is present.
func (f FuncArg) Name() (Ident, bool) {
	if f.name == nil {
		var zero Ident
		return zero, false
	}
	return *f.name, true
}

func (f FuncArg) Value() Expr { return f.value }

// WindowSpecParams carries the field values for NewWindowSpec. Slices and
// pointer fields are copied on construction.
type WindowSpecParams struct {
	WindowName  *Ident
	PartitionBy []QualifiedName
	OrderBy     []OrderByItem
	EfSearch    []string
	HasParens   bool
	Span        Span
}

// NewWindowSpec builds an immutable WindowSpec from p.
func NewWindowSpec(p WindowSpecParams) WindowSpec {
	return WindowSpec{
		windowName:  clonePtr(p.WindowName),
		partitionBy: slices.Clone(p.PartitionBy),
		orderBy:     slices.Clone(p.OrderBy),
		efSearch:    slices.Clone(p.EfSearch),
		hasParens:   p.HasParens,
		span:        p.Span,
	}
}

// WindowName returns the WindowName value and whether it is present.
func (w WindowSpec) WindowName() (Ident, bool) {
	if w.windowName == nil {
		var zero Ident
		return zero, false
	}
	return *w.windowName, true
}

func (w WindowSpec) PartitionBy() []QualifiedName { return slices.Clone(w.partitionBy) }
func (w WindowSpec) OrderBy() []OrderByItem       { return slices.Clone(w.orderBy) }

// EfSearch returns the EF_SEARCH option values (decimal literal text) in
// source order; repeats are preserved so the binder can reject them.
func (w WindowSpec) EfSearch() []string { return slices.Clone(w.efSearch) }

func (w WindowSpec) HasParens() bool { return w.hasParens }

// FuncCallExprParams carries the field values for NewFuncCallExpr. Slices and
// pointer fields are copied on construction.
type FuncCallExprParams struct {
	Kind          FuncCallKind
	Name          Ident
	Niladic       bool
	Star          bool
	Distinct      bool
	All           bool
	Args          []FuncArg
	ArgList       bool
	NullTreatment NullTreatment
	OrderBy       []OrderByItem
	Limit         Expr
	Separator     string
	HasSeparator  bool
	UsingCharset  string
	Over          *WindowSpec
	Span          Span
}

// NewFuncCallExpr builds an immutable FuncCallExpr from p.
func NewFuncCallExpr(p FuncCallExprParams) *FuncCallExpr {
	return &FuncCallExpr{
		kind:          p.Kind,
		name:          p.Name,
		niladic:       p.Niladic,
		star:          p.Star,
		distinct:      p.Distinct,
		all:           p.All,
		args:          slices.Clone(p.Args),
		argList:       p.ArgList,
		nullTreatment: p.NullTreatment,
		orderBy:       slices.Clone(p.OrderBy),
		limit:         p.Limit,
		separator:     p.Separator,
		hasSeparator:  p.HasSeparator,
		usingCharset:  p.UsingCharset,
		over:          clonePtr(p.Over),
		span:          p.Span,
	}
}

func (f *FuncCallExpr) Kind() FuncCallKind { return f.kind }
func (f *FuncCallExpr) Name() Ident        { return f.name }
func (f *FuncCallExpr) Niladic() bool      { return f.niladic }
func (f *FuncCallExpr) Star() bool         { return f.star }
func (f *FuncCallExpr) Distinct() bool     { return f.distinct }
func (f *FuncCallExpr) All() bool          { return f.all }
func (f *FuncCallExpr) Args() []FuncArg    { return slices.Clone(f.args) }

// ArgList reports that the arguments were written with the grammar's
// functionArgs production (one or more comma-separated arguments) rather than
// a single functionArg or the named/unnamed form. COUNT(DISTINCT a) and
// GROUP_CONCAT use it, COUNT(a), COUNT(ALL a), SUM(a) and ARRAY_AGG(a) do not,
// and neither do a call without arguments, a user-defined function or a window
// function; builtin scalar calls with arguments and CHAR use it. A single
// argument is Args()[0] either way: this records the grammar form the ANTLR
// walker branches on (it reads only a direct functionArg of an aggregate).
func (f *FuncCallExpr) ArgList() bool                { return f.argList }
func (f *FuncCallExpr) NullTreatment() NullTreatment { return f.nullTreatment }
func (f *FuncCallExpr) OrderBy() []OrderByItem       { return slices.Clone(f.orderBy) }
func (f *FuncCallExpr) Limit() Expr                  { return f.limit }
func (f *FuncCallExpr) Separator() string            { return f.separator }
func (f *FuncCallExpr) HasSeparator() bool           { return f.hasSeparator }
func (f *FuncCallExpr) UsingCharset() string         { return f.usingCharset }

// Over returns the Over value and whether it is present.
func (f *FuncCallExpr) Over() (WindowSpec, bool) {
	if f.over == nil {
		var zero WindowSpec
		return zero, false
	}
	return *f.over, true
}

// PositionExprParams carries the field values for NewPositionExpr. Slices and
// pointer fields are copied on construction.
type PositionExprParams struct {
	Substr Expr
	Target Expr
	Span   Span
}

// NewPositionExpr builds an immutable PositionExpr from p.
func NewPositionExpr(p PositionExprParams) *PositionExpr {
	return &PositionExpr{
		substr: p.Substr,
		target: p.Target,
		span:   p.Span,
	}
}

func (p *PositionExpr) Substr() Expr { return p.substr }
func (p *PositionExpr) Target() Expr { return p.target }

// SubstrExprParams carries the field values for NewSubstrExpr. Slices and
// pointer fields are copied on construction.
type SubstrExprParams struct {
	Keyword string
	Source  Expr
	From    Expr
	For     Expr
	Span    Span
}

// NewSubstrExpr builds an immutable SubstrExpr from p.
func NewSubstrExpr(p SubstrExprParams) *SubstrExpr {
	return &SubstrExpr{
		keyword: p.Keyword,
		source:  p.Source,
		from:    p.From,
		forExpr: p.For,
		span:    p.Span,
	}
}

func (s *SubstrExpr) Keyword() string { return s.keyword }
func (s *SubstrExpr) Source() Expr    { return s.source }
func (s *SubstrExpr) From() Expr      { return s.from }
func (s *SubstrExpr) For() Expr       { return s.forExpr }

// TrimExprParams carries the field values for NewTrimExpr. Slices and
// pointer fields are copied on construction.
type TrimExprParams struct {
	Mode   TrimMode
	Char   Expr
	Target Expr
	Span   Span
}

// NewTrimExpr builds an immutable TrimExpr from p.
func NewTrimExpr(p TrimExprParams) *TrimExpr {
	return &TrimExpr{
		mode:   p.Mode,
		char:   p.Char,
		target: p.Target,
		span:   p.Span,
	}
}

func (t *TrimExpr) Mode() TrimMode { return t.mode }
func (t *TrimExpr) Char() Expr     { return t.char }
func (t *TrimExpr) Target() Expr   { return t.target }

// ExtractExprParams carries the field values for NewExtractExpr. Slices and
// pointer fields are copied on construction.
type ExtractExprParams struct {
	Unit   string
	Source Expr
	Span   Span
}

// NewExtractExpr builds an immutable ExtractExpr from p.
func NewExtractExpr(p ExtractExprParams) *ExtractExpr {
	return &ExtractExpr{
		unit:   p.Unit,
		source: p.Source,
		span:   p.Span,
	}
}

func (e *ExtractExpr) Unit() string { return e.unit }
func (e *ExtractExpr) Source() Expr { return e.source }

// ValuesFuncExprParams carries the field values for NewValuesFuncExpr. Slices and
// pointer fields are copied on construction.
type ValuesFuncExprParams struct {
	Column QualifiedName
	Span   Span
}

// NewValuesFuncExpr builds an immutable ValuesFuncExpr from p.
func NewValuesFuncExpr(p ValuesFuncExprParams) *ValuesFuncExpr {
	return &ValuesFuncExpr{
		column: p.Column,
		span:   p.Span,
	}
}

func (v *ValuesFuncExpr) Column() QualifiedName { return v.column }

// NamedExprParams carries the field values for NewNamedExpr. Slices and
// pointer fields are copied on construction.
type NamedExprParams struct {
	Expr     Expr
	Alias    Ident
	HasAlias bool
	Span     Span
}

// NewNamedExpr builds an immutable NamedExpr from p.
func NewNamedExpr(p NamedExprParams) NamedExpr {
	return NamedExpr{
		expr:     p.Expr,
		alias:    p.Alias,
		hasAlias: p.HasAlias,
		span:     p.Span,
	}
}

func (n NamedExpr) Expr() Expr     { return n.expr }
func (n NamedExpr) Alias() Ident   { return n.alias }
func (n NamedExpr) HasAlias() bool { return n.hasAlias }

// RecordConstructorExprParams carries the field values for NewRecordConstructorExpr. Slices and
// pointer fields are copied on construction.
type RecordConstructorExprParams struct {
	TypeName      *Ident
	Star          bool
	StarQualifier *Ident
	Fields        []NamedExpr
	Span          Span
}

// NewRecordConstructorExpr builds an immutable RecordConstructorExpr from p.
func NewRecordConstructorExpr(p RecordConstructorExprParams) *RecordConstructorExpr {
	return &RecordConstructorExpr{
		typeName:      clonePtr(p.TypeName),
		star:          p.Star,
		starQualifier: clonePtr(p.StarQualifier),
		fields:        slices.Clone(p.Fields),
		span:          p.Span,
	}
}

// TypeName returns the TypeName value and whether it is present.
func (r *RecordConstructorExpr) TypeName() (Ident, bool) {
	if r.typeName == nil {
		var zero Ident
		return zero, false
	}
	return *r.typeName, true
}

func (r *RecordConstructorExpr) Star() bool { return r.star }

// StarQualifier returns the StarQualifier value and whether it is present.
func (r *RecordConstructorExpr) StarQualifier() (Ident, bool) {
	if r.starQualifier == nil {
		var zero Ident
		return zero, false
	}
	return *r.starQualifier, true
}

func (r *RecordConstructorExpr) Fields() []NamedExpr { return slices.Clone(r.fields) }

// ArrayConstructorExprParams carries the field values for NewArrayConstructorExpr. Slices and
// pointer fields are copied on construction.
type ArrayConstructorExprParams struct {
	Elements []Expr
	Span     Span
}

// NewArrayConstructorExpr builds an immutable ArrayConstructorExpr from p.
func NewArrayConstructorExpr(p ArrayConstructorExprParams) *ArrayConstructorExpr {
	return &ArrayConstructorExpr{
		elements: slices.Clone(p.Elements),
		span:     p.Span,
	}
}

func (a *ArrayConstructorExpr) Elements() []Expr { return slices.Clone(a.elements) }

// SubscriptExprParams carries the field values for NewSubscriptExpr. Slices and
// pointer fields are copied on construction.
type SubscriptExprParams struct {
	Base  Expr
	Index Expr
	Span  Span
}

// NewSubscriptExpr builds an immutable SubscriptExpr from p.
func NewSubscriptExpr(p SubscriptExprParams) *SubscriptExpr {
	return &SubscriptExpr{
		base:  p.Base,
		index: p.Index,
		span:  p.Span,
	}
}

func (s *SubscriptExpr) Base() Expr  { return s.base }
func (s *SubscriptExpr) Index() Expr { return s.index }
