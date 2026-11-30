package ast

import "slices"

// CTEParams carries the field values for NewCTE. Slices and
// pointer fields are copied on construction.
type CTEParams struct {
	Name    QualifiedName
	Columns []QualifiedName
	Query   QueryExpr
	Span    Span
}

// NewCTE builds an immutable CTE from p.
func NewCTE(p CTEParams) CTE {
	return CTE{
		name:    p.Name,
		columns: slices.Clone(p.Columns),
		query:   p.Query,
		span:    p.Span,
	}
}

func (c CTE) Name() QualifiedName      { return c.name }
func (c CTE) Columns() []QualifiedName { return slices.Clone(c.columns) }
func (c CTE) Query() QueryExpr         { return c.query }

// WithQueryParams carries the field values for NewWithQuery. Slices and
// pointer fields are copied on construction.
type WithQueryParams struct {
	Recursive bool
	Traversal TraversalOrder
	CTEs      []CTE
	Body      QueryExpr
	Span      Span
}

// NewWithQuery builds an immutable WithQuery from p.
func NewWithQuery(p WithQueryParams) *WithQuery {
	return &WithQuery{
		recursive: p.Recursive,
		traversal: p.Traversal,
		cTEs:      slices.Clone(p.CTEs),
		body:      p.Body,
		span:      p.Span,
	}
}

func (w *WithQuery) Recursive() bool           { return w.recursive }
func (w *WithQuery) Traversal() TraversalOrder { return w.traversal }
func (w *WithQuery) CTEs() []CTE               { return slices.Clone(w.cTEs) }
func (w *WithQuery) Body() QueryExpr           { return w.body }

// SelectQueryParams carries the field values for NewSelectQuery. Slices and
// pointer fields are copied on construction.
type SelectQueryParams struct {
	Distinct bool
	Items    []SelectItem
	From     []TableExpr
	Where    Expr
	GroupBy  []GroupByItem
	Having   Expr
	Qualify  Expr
	OrderBy  []OrderByItem
	Limit    *LimitClause
	Span     Span
}

// NewSelectQuery builds an immutable SelectQuery from p.
func NewSelectQuery(p SelectQueryParams) *SelectQuery {
	return &SelectQuery{
		distinct: p.Distinct,
		items:    slices.Clone(p.Items),
		from:     slices.Clone(p.From),
		where:    p.Where,
		groupBy:  slices.Clone(p.GroupBy),
		having:   p.Having,
		qualify:  p.Qualify,
		orderBy:  slices.Clone(p.OrderBy),
		limit:    clonePtr(p.Limit),
		span:     p.Span,
	}
}

func (s *SelectQuery) Distinct() bool         { return s.distinct }
func (s *SelectQuery) Items() []SelectItem    { return slices.Clone(s.items) }
func (s *SelectQuery) From() []TableExpr      { return slices.Clone(s.from) }
func (s *SelectQuery) Where() Expr            { return s.where }
func (s *SelectQuery) GroupBy() []GroupByItem { return slices.Clone(s.groupBy) }
func (s *SelectQuery) Having() Expr           { return s.having }
func (s *SelectQuery) Qualify() Expr          { return s.qualify }
func (s *SelectQuery) OrderBy() []OrderByItem { return slices.Clone(s.orderBy) }

// Limit returns the Limit value and whether it is present.
func (s *SelectQuery) Limit() (LimitClause, bool) {
	if s.limit == nil {
		var zero LimitClause
		return zero, false
	}
	return *s.limit, true
}

// SetQueryParams carries the field values for NewSetQuery. Slices and
// pointer fields are copied on construction.
type SetQueryParams struct {
	Op         SetOp
	Quantifier SetQuantifier
	Left       QueryExpr
	Right      QueryExpr
	Span       Span
}

// NewSetQuery builds an immutable SetQuery from p.
func NewSetQuery(p SetQueryParams) *SetQuery {
	return &SetQuery{
		op:         p.Op,
		quantifier: p.Quantifier,
		left:       p.Left,
		right:      p.Right,
		span:       p.Span,
	}
}

func (s *SetQuery) Op() SetOp                 { return s.op }
func (s *SetQuery) Quantifier() SetQuantifier { return s.quantifier }
func (s *SetQuery) Left() QueryExpr           { return s.left }
func (s *SetQuery) Right() QueryExpr          { return s.right }

// ParenQueryParams carries the field values for NewParenQuery. Slices and
// pointer fields are copied on construction.
type ParenQueryParams struct {
	Inner QueryExpr
	Span  Span
}

// NewParenQuery builds an immutable ParenQuery from p.
func NewParenQuery(p ParenQueryParams) *ParenQuery {
	return &ParenQuery{
		inner: p.Inner,
		span:  p.Span,
	}
}

func (p *ParenQuery) Inner() QueryExpr { return p.inner }

// SelectStarParams carries the field values for NewSelectStar. Slices and
// pointer fields are copied on construction.
type SelectStarParams struct {
	Qualifier *Ident
	Span      Span
}

// NewSelectStar builds an immutable SelectStar from p.
func NewSelectStar(p SelectStarParams) *SelectStar {
	return &SelectStar{
		qualifier: clonePtr(p.Qualifier),
		span:      p.Span,
	}
}

// Qualifier returns the Qualifier value and whether it is present.
func (s *SelectStar) Qualifier() (Ident, bool) {
	if s.qualifier == nil {
		var zero Ident
		return zero, false
	}
	return *s.qualifier, true
}

// SelectExprParams carries the field values for NewSelectExpr. Slices and
// pointer fields are copied on construction.
type SelectExprParams struct {
	Expr     Expr
	Alias    Ident
	HasAlias bool
	Span     Span
}

// NewSelectExpr builds an immutable SelectExpr from p.
func NewSelectExpr(p SelectExprParams) *SelectExpr {
	return &SelectExpr{
		expr:     p.Expr,
		alias:    p.Alias,
		hasAlias: p.HasAlias,
		span:     p.Span,
	}
}

func (s *SelectExpr) Expr() Expr     { return s.expr }
func (s *SelectExpr) Alias() Ident   { return s.alias }
func (s *SelectExpr) HasAlias() bool { return s.hasAlias }

// GroupByItemParams carries the field values for NewGroupByItem. Slices and
// pointer fields are copied on construction.
type GroupByItemParams struct {
	Expr     Expr
	Alias    Ident
	HasAlias bool
	Order    SortDir
	Span     Span
}

// NewGroupByItem builds an immutable GroupByItem from p.
func NewGroupByItem(p GroupByItemParams) GroupByItem {
	return GroupByItem{
		expr:     p.Expr,
		alias:    p.Alias,
		hasAlias: p.HasAlias,
		order:    p.Order,
		span:     p.Span,
	}
}

func (g GroupByItem) Expr() Expr     { return g.expr }
func (g GroupByItem) Alias() Ident   { return g.alias }
func (g GroupByItem) HasAlias() bool { return g.hasAlias }
func (g GroupByItem) Order() SortDir { return g.order }

// OrderByItemParams carries the field values for NewOrderByItem. Slices and
// pointer fields are copied on construction.
type OrderByItemParams struct {
	Expr  Expr
	Dir   SortDir
	Nulls NullsOrder
	Span  Span
}

// NewOrderByItem builds an immutable OrderByItem from p.
func NewOrderByItem(p OrderByItemParams) OrderByItem {
	return OrderByItem{
		expr:  p.Expr,
		dir:   p.Dir,
		nulls: p.Nulls,
		span:  p.Span,
	}
}

func (o OrderByItem) Expr() Expr        { return o.expr }
func (o OrderByItem) Dir() SortDir      { return o.dir }
func (o OrderByItem) Nulls() NullsOrder { return o.nulls }

// LimitClauseParams carries the field values for NewLimitClause. Slices and
// pointer fields are copied on construction.
type LimitClauseParams struct {
	Limit  Expr
	Offset Expr
	Span   Span
}

// NewLimitClause builds an immutable LimitClause from p.
func NewLimitClause(p LimitClauseParams) LimitClause {
	return LimitClause{
		limit:  p.Limit,
		offset: p.Offset,
		span:   p.Span,
	}
}

func (l LimitClause) Limit() Expr  { return l.limit }
func (l LimitClause) Offset() Expr { return l.offset }

// IndexHintParams carries the field values for NewIndexHint. Slices and
// pointer fields are copied on construction.
type IndexHintParams struct {
	Action  IndexHintAction
	IsKey   bool
	Scope   IndexHintScope
	Indexes []Ident
	Span    Span
}

// NewIndexHint builds an immutable IndexHint from p.
func NewIndexHint(p IndexHintParams) IndexHint {
	return IndexHint{
		action:  p.Action,
		isKey:   p.IsKey,
		scope:   p.Scope,
		indexes: slices.Clone(p.Indexes),
		span:    p.Span,
	}
}

func (i IndexHint) Action() IndexHintAction { return i.action }
func (i IndexHint) IsKey() bool             { return i.isKey }
func (i IndexHint) Scope() IndexHintScope   { return i.scope }
func (i IndexHint) Indexes() []Ident        { return slices.Clone(i.indexes) }

// TableRefParams carries the field values for NewTableRef. Slices and
// pointer fields are copied on construction.
type TableRefParams struct {
	Name       QualifiedName
	Alias      Ident
	HasAlias   bool
	AtAlias    Ident
	HasAtAlias bool
	IndexHints []IndexHint
	Span       Span
}

// NewTableRef builds an immutable TableRef from p.
func NewTableRef(p TableRefParams) *TableRef {
	return &TableRef{
		name:       p.Name,
		alias:      p.Alias,
		hasAlias:   p.HasAlias,
		atAlias:    p.AtAlias,
		hasAtAlias: p.HasAtAlias,
		indexHints: slices.Clone(p.IndexHints),
		span:       p.Span,
	}
}

func (t *TableRef) Name() QualifiedName     { return t.name }
func (t *TableRef) Alias() Ident            { return t.alias }
func (t *TableRef) HasAlias() bool          { return t.hasAlias }
func (t *TableRef) AtAlias() Ident          { return t.atAlias }
func (t *TableRef) HasAtAlias() bool        { return t.hasAtAlias }
func (t *TableRef) IndexHints() []IndexHint { return slices.Clone(t.indexHints) }

// SubqueryTableParams carries the field values for NewSubqueryTable. Slices and
// pointer fields are copied on construction.
type SubqueryTableParams struct {
	Query    QueryExpr
	Alias    Ident
	HasAlias bool
	Span     Span
}

// NewSubqueryTable builds an immutable SubqueryTable from p.
func NewSubqueryTable(p SubqueryTableParams) *SubqueryTable {
	return &SubqueryTable{
		query:    p.Query,
		alias:    p.Alias,
		hasAlias: p.HasAlias,
		span:     p.Span,
	}
}

func (s *SubqueryTable) Query() QueryExpr { return s.query }
func (s *SubqueryTable) Alias() Ident     { return s.alias }
func (s *SubqueryTable) HasAlias() bool   { return s.hasAlias }

// InlineValuesTableParams carries the field values for NewInlineValuesTable. Slices and
// pointer fields are copied on construction.
type InlineValuesTableParams struct {
	Rows     [][]NamedExpr
	Alias    QualifiedName
	HasAlias bool
	Columns  []ColumnNestedName
	Span     Span
}

// NewInlineValuesTable builds an immutable InlineValuesTable from p.
func NewInlineValuesTable(p InlineValuesTableParams) *InlineValuesTable {
	return &InlineValuesTable{
		rows:     cloneRows(p.Rows),
		alias:    p.Alias,
		hasAlias: p.HasAlias,
		columns:  slices.Clone(p.Columns),
		span:     p.Span,
	}
}

func (i *InlineValuesTable) Rows() [][]NamedExpr         { return cloneRows(i.rows) }
func (i *InlineValuesTable) Alias() QualifiedName        { return i.alias }
func (i *InlineValuesTable) HasAlias() bool              { return i.hasAlias }
func (i *InlineValuesTable) Columns() []ColumnNestedName { return slices.Clone(i.columns) }

// TableFuncExprParams carries the field values for NewTableFuncExpr. Slices and
// pointer fields are copied on construction.
type TableFuncExprParams struct {
	Name           QualifiedName
	Args           []FuncArg
	InlineAlias    QualifiedName
	HasInlineAlias bool
	InlineColumns  []ColumnNestedName
	Alias          Ident
	HasAlias       bool
	Span           Span
}

// NewTableFuncExpr builds an immutable TableFuncExpr from p.
func NewTableFuncExpr(p TableFuncExprParams) *TableFuncExpr {
	return &TableFuncExpr{
		name:           p.Name,
		args:           slices.Clone(p.Args),
		inlineAlias:    p.InlineAlias,
		hasInlineAlias: p.HasInlineAlias,
		inlineColumns:  slices.Clone(p.InlineColumns),
		alias:          p.Alias,
		hasAlias:       p.HasAlias,
		span:           p.Span,
	}
}

func (t *TableFuncExpr) Name() QualifiedName               { return t.name }
func (t *TableFuncExpr) Args() []FuncArg                   { return slices.Clone(t.args) }
func (t *TableFuncExpr) InlineAlias() QualifiedName        { return t.inlineAlias }
func (t *TableFuncExpr) HasInlineAlias() bool              { return t.hasInlineAlias }
func (t *TableFuncExpr) InlineColumns() []ColumnNestedName { return slices.Clone(t.inlineColumns) }
func (t *TableFuncExpr) Alias() Ident                      { return t.alias }
func (t *TableFuncExpr) HasAlias() bool                    { return t.hasAlias }

// JoinExprParams carries the field values for NewJoinExpr. Slices and
// pointer fields are copied on construction.
type JoinExprParams struct {
	Type    JoinType
	Natural bool
	Outer   bool
	Left    TableExpr
	Right   TableExpr
	On      Expr
	Using   []Ident
	Span    Span
}

// NewJoinExpr builds an immutable JoinExpr from p.
func NewJoinExpr(p JoinExprParams) *JoinExpr {
	return &JoinExpr{
		typ:     p.Type,
		natural: p.Natural,
		outer:   p.Outer,
		left:    p.Left,
		right:   p.Right,
		on:      p.On,
		using:   slices.Clone(p.Using),
		span:    p.Span,
	}
}

func (j *JoinExpr) Type() JoinType   { return j.typ }
func (j *JoinExpr) Natural() bool    { return j.natural }
func (j *JoinExpr) Outer() bool      { return j.outer }
func (j *JoinExpr) Left() TableExpr  { return j.left }
func (j *JoinExpr) Right() TableExpr { return j.right }
func (j *JoinExpr) On() Expr         { return j.on }
func (j *JoinExpr) Using() []Ident   { return slices.Clone(j.using) }
