package ast

import "strings"

// SetOp identifies a binary set operation on queries.
type SetOp int

const (
	SetUnion SetOp = iota + 1
	SetIntersect
	SetExcept
)

// SetQuantifier specifies ALL or DISTINCT on a set query.
type SetQuantifier int

const (
	SetQuantifierDefault SetQuantifier = iota
	SetQuantifierAll
	SetQuantifierDistinct
)

// TraversalOrder specifies the recursive CTE traversal order clause.
type TraversalOrder int

const (
	TraversalUnspecified TraversalOrder = iota
	TraversalPreOrder
	TraversalLevelOrder
	TraversalPostOrder
)

// SortDir specifies ASC/DESC ordering.
type SortDir int

const (
	SortDefault SortDir = iota
	SortAsc
	SortDesc
)

// NullsOrder specifies NULLS FIRST/LAST ordering.
type NullsOrder int

const (
	NullsDefault NullsOrder = iota
	NullsFirst
	NullsLast
)

// JoinType identifies the kind of join between two TableExprs.
type JoinType int

const (
	JoinInner JoinType = iota + 1
	JoinCross
	JoinStraight
	JoinLeft
	JoinRight
	JoinFull
)

// IndexHintAction identifies USE / IGNORE / FORCE index hint actions.
type IndexHintAction int

const (
	HintUse IndexHintAction = iota + 1
	HintIgnore
	HintForce
)

// IndexHintScope identifies optional FOR JOIN / ORDER BY / GROUP BY hint scope.
type IndexHintScope int

const (
	HintScopeNone IndexHintScope = iota
	HintScopeJoin
	HintScopeOrderBy
	HintScopeGroupBy
)

// CTE represents a single common table expression inside a WITH clause.
type CTE struct {
	name    QualifiedName
	columns []QualifiedName
	query   QueryExpr
	span    Span
}

// Pos returns the source span of c.
func (c CTE) Pos() Span { return c.span }

func (c CTE) formatTo(b *strings.Builder) {
	b.WriteString(c.name.String())
	if len(c.columns) > 0 {
		b.WriteString(" (")
		for j, col := range c.columns {
			if j > 0 {
				b.WriteString(", ")
			}
			b.WriteString(col.String())
		}
		b.WriteByte(')')
	}
	b.WriteString(" AS (")
	c.query.formatTo(b)
	b.WriteByte(')')
}

// WithQuery wraps a query body with one or more CTEs.
type WithQuery struct {
	recursive bool
	traversal TraversalOrder
	cTEs      []CTE
	body      QueryExpr
	span      Span
}

func (q *WithQuery) Pos() Span  { return q.span }
func (*WithQuery) isQueryExpr() {}
func (q *WithQuery) formatTo(b *strings.Builder) {
	b.WriteString("WITH ")
	if q.recursive {
		b.WriteString("RECURSIVE ")
	}
	for i, cte := range q.cTEs {
		if i > 0 {
			b.WriteString(", ")
		}
		cte.formatTo(b)
	}
	switch q.traversal {
	case TraversalPreOrder:
		b.WriteString(" TRAVERSAL ORDER PRE_ORDER")
	case TraversalLevelOrder:
		b.WriteString(" TRAVERSAL ORDER LEVEL_ORDER")
	case TraversalPostOrder:
		b.WriteString(" TRAVERSAL ORDER POST_ORDER")
	}
	b.WriteByte(' ')
	q.body.formatTo(b)
}

// SelectQuery represents a SELECT query block.
type SelectQuery struct {
	distinct bool
	items    []SelectItem
	from     []TableExpr
	where    Expr
	groupBy  []GroupByItem
	having   Expr
	qualify  Expr
	orderBy  []OrderByItem
	limit    *LimitClause
	span     Span
}

func (q *SelectQuery) Pos() Span  { return q.span }
func (*SelectQuery) isQueryExpr() {}
func (q *SelectQuery) formatTo(b *strings.Builder) {
	b.WriteString("SELECT ")
	if q.distinct {
		b.WriteString("DISTINCT ")
	}
	formatSelectItems(b, q.items)
	if len(q.from) > 0 {
		b.WriteString(" FROM ")
		for i, tbl := range q.from {
			if i > 0 {
				b.WriteString(", ")
			}
			tbl.formatTo(b)
		}
	}
	if q.where != nil {
		b.WriteString(" WHERE ")
		q.where.formatTo(b)
	}
	if len(q.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		for i, g := range q.groupBy {
			if i > 0 {
				b.WriteString(", ")
			}
			g.formatTo(b)
		}
	}
	if q.having != nil {
		b.WriteString(" HAVING ")
		q.having.formatTo(b)
	}
	if q.qualify != nil {
		b.WriteString(" QUALIFY ")
		q.qualify.formatTo(b)
	}
	formatOrderBy(b, q.orderBy)
	if q.limit != nil {
		q.limit.formatTo(b)
	}
}

// SetQuery represents a binary set query (e.g. UNION [ALL|DISTINCT]).
type SetQuery struct {
	op         SetOp
	quantifier SetQuantifier
	left       QueryExpr
	right      QueryExpr
	span       Span
}

func (q *SetQuery) Pos() Span  { return q.span }
func (*SetQuery) isQueryExpr() {}
func (q *SetQuery) formatTo(b *strings.Builder) {
	q.left.formatTo(b)
	switch q.op {
	case SetIntersect:
		b.WriteString(" INTERSECT")
	case SetExcept:
		b.WriteString(" EXCEPT")
	default:
		b.WriteString(" UNION")
	}
	switch q.quantifier {
	case SetQuantifierAll:
		b.WriteString(" ALL")
	case SetQuantifierDistinct:
		b.WriteString(" DISTINCT")
	}
	b.WriteByte(' ')
	if _, isRightSet := q.right.(*SetQuery); isRightSet {
		b.WriteByte('(')
		q.right.formatTo(b)
		b.WriteByte(')')
		return
	}
	q.right.formatTo(b)
}

// ParenQuery represents a parenthesized query expression: (query).
type ParenQuery struct {
	inner QueryExpr
	span  Span
}

func (q *ParenQuery) Pos() Span  { return q.span }
func (*ParenQuery) isQueryExpr() {}
func (q *ParenQuery) formatTo(b *strings.Builder) {
	b.WriteByte('(')
	q.inner.formatTo(b)
	b.WriteByte(')')
}

// SelectItem is the sealed marker interface for SELECT-list projections.
type SelectItem interface {
	Node
	isSelectItem()
}

// SelectStar represents * or qualifier.*.
type SelectStar struct {
	qualifier *Ident
	span      Span
}

func (s *SelectStar) Pos() Span   { return s.span }
func (*SelectStar) isSelectItem() {}
func (s *SelectStar) formatTo(b *strings.Builder) {
	if s.qualifier != nil {
		b.WriteString(s.qualifier.String())
		b.WriteByte('.')
	}
	b.WriteByte('*')
}

// SelectExpr represents expr [[AS] alias].
type SelectExpr struct {
	expr     Expr
	alias    Ident
	hasAlias bool
	span     Span
}

func (s *SelectExpr) Pos() Span   { return s.span }
func (*SelectExpr) isSelectItem() {}
func (s *SelectExpr) formatTo(b *strings.Builder) {
	s.expr.formatTo(b)
	if s.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(s.alias.String())
	}
}

// GroupByItem represents a single GROUP BY key with optional alias and sort direction.
type GroupByItem struct {
	expr     Expr
	alias    Ident
	hasAlias bool
	order    SortDir
	span     Span
}

// Pos returns the source span of g.
func (g GroupByItem) Pos() Span { return g.span }

func (g GroupByItem) formatTo(b *strings.Builder) {
	g.expr.formatTo(b)
	if g.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(g.alias.String())
	}
	formatSortDir(b, g.order)
}

// OrderByItem represents an ORDER BY item with direction and NULLS ordering.
type OrderByItem struct {
	expr  Expr
	dir   SortDir
	nulls NullsOrder
	span  Span
}

// Pos returns the source span of o.
func (o OrderByItem) Pos() Span { return o.span }

func (o OrderByItem) formatTo(b *strings.Builder) {
	o.expr.formatTo(b)
	formatSortDir(b, o.dir)
	switch o.nulls {
	case NullsFirst:
		b.WriteString(" NULLS FIRST")
	case NullsLast:
		b.WriteString(" NULLS LAST")
	}
}

// LimitClause represents LIMIT n [OFFSET m].
type LimitClause struct {
	limit  Expr
	offset Expr
	span   Span
}

// Pos returns the source span of l.
func (l LimitClause) Pos() Span { return l.span }

func (l LimitClause) formatTo(b *strings.Builder) {
	b.WriteString(" LIMIT ")
	l.limit.formatTo(b)
	if l.offset != nil {
		b.WriteString(" OFFSET ")
		l.offset.formatTo(b)
	}
}

// IndexHint represents USE|IGNORE|FORCE INDEX|KEY [FOR ...] (names...).
type IndexHint struct {
	action  IndexHintAction
	isKey   bool
	scope   IndexHintScope
	indexes []Ident
	span    Span
}

// Pos returns the source span of h.
func (h IndexHint) Pos() Span { return h.span }

func (h IndexHint) formatTo(b *strings.Builder) {
	switch h.action {
	case HintUse:
		b.WriteString("USE ")
	case HintIgnore:
		b.WriteString("IGNORE ")
	case HintForce:
		b.WriteString("FORCE ")
	}
	if h.isKey {
		b.WriteString("KEY")
	} else {
		b.WriteString("INDEX")
	}
	switch h.scope {
	case HintScopeJoin:
		b.WriteString(" FOR JOIN")
	case HintScopeOrderBy:
		b.WriteString(" FOR ORDER BY")
	case HintScopeGroupBy:
		b.WriteString(" FOR GROUP BY")
	}
	b.WriteString(" (")
	for i, idx := range h.indexes {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(idx.String())
	}
	b.WriteByte(')')
}

// TableRef represents a table, CTE, view, or correlated array unnest reference
// (with optional AS alias and AT ordinality alias).
type TableRef struct {
	name       QualifiedName
	alias      Ident
	hasAlias   bool
	atAlias    Ident
	hasAtAlias bool
	indexHints []IndexHint
	span       Span
}

func (t *TableRef) Pos() Span  { return t.span }
func (*TableRef) isTableExpr() {}
func (t *TableRef) formatTo(b *strings.Builder) {
	b.WriteString(t.name.String())
	if t.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(t.alias.String())
	}
	if t.hasAtAlias {
		b.WriteString(" AT ")
		b.WriteString(t.atAlias.String())
	}
	for i, h := range t.indexHints {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte(' ')
		h.formatTo(b)
	}
}

// SubqueryTable represents (query) [[AS] alias] in a FROM clause.
type SubqueryTable struct {
	query    QueryExpr
	alias    Ident
	hasAlias bool
	span     Span
}

func (t *SubqueryTable) Pos() Span  { return t.span }
func (*SubqueryTable) isTableExpr() {}
func (t *SubqueryTable) formatTo(b *strings.Builder) {
	b.WriteByte('(')
	t.query.formatTo(b)
	b.WriteByte(')')
	if t.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(t.alias.String())
	}
}

// InlineValuesTable represents VALUES (...), (...) [[AS] tbl(cols...)] in FROM.
type InlineValuesTable struct {
	rows     [][]NamedExpr
	alias    QualifiedName
	hasAlias bool
	columns  []ColumnNestedName
	span     Span
}

func (t *InlineValuesTable) Pos() Span  { return t.span }
func (*InlineValuesTable) isTableExpr() {}
func (t *InlineValuesTable) formatTo(b *strings.Builder) {
	b.WriteString("VALUES ")
	for i, row := range t.rows {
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
	if t.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(t.alias.String())
		b.WriteString(" (")
		for i, col := range t.columns {
			if i > 0 {
				b.WriteString(", ")
			}
			col.formatTo(b)
		}
		b.WriteByte(')')
	}
}

// TableFuncExpr represents a table-valued function call in FROM, e.g. range(1, 10) AS r.
type TableFuncExpr struct {
	name           QualifiedName
	args           []FuncArg
	inlineAlias    QualifiedName
	hasInlineAlias bool
	inlineColumns  []ColumnNestedName
	alias          Ident
	hasAlias       bool
	span           Span
}

func (t *TableFuncExpr) Pos() Span  { return t.span }
func (*TableFuncExpr) isTableExpr() {}
func (t *TableFuncExpr) formatTo(b *strings.Builder) {
	b.WriteString(t.name.String())
	b.WriteByte('(')
	for i, arg := range t.args {
		if i > 0 {
			b.WriteString(", ")
		}
		arg.formatTo(b)
	}
	b.WriteByte(')')
	if t.hasInlineAlias {
		b.WriteString(" AS ")
		b.WriteString(t.inlineAlias.String())
		b.WriteString(" (")
		for i, col := range t.inlineColumns {
			if i > 0 {
				b.WriteString(", ")
			}
			col.formatTo(b)
		}
		b.WriteByte(')')
	}
	if t.hasAlias {
		b.WriteString(" AS ")
		b.WriteString(t.alias.String())
	}
}

// JoinExpr represents a binary join between Left and Right table expressions.
type JoinExpr struct {
	typ     JoinType
	natural bool
	outer   bool
	left    TableExpr
	right   TableExpr
	on      Expr
	using   []Ident
	span    Span
}

func (j *JoinExpr) Pos() Span  { return j.span }
func (*JoinExpr) isTableExpr() {}
func (j *JoinExpr) formatTo(b *strings.Builder) {
	j.left.formatTo(b)
	if j.natural {
		b.WriteString(" NATURAL")
	}
	switch j.typ {
	case JoinCross:
		b.WriteString(" CROSS JOIN ")
	case JoinStraight:
		b.WriteString(" STRAIGHT_JOIN ")
	case JoinLeft:
		b.WriteString(" LEFT")
		if j.outer {
			b.WriteString(" OUTER")
		}
		b.WriteString(" JOIN ")
	case JoinRight:
		b.WriteString(" RIGHT")
		if j.outer {
			b.WriteString(" OUTER")
		}
		b.WriteString(" JOIN ")
	case JoinFull:
		b.WriteString(" FULL")
		if j.outer {
			b.WriteString(" OUTER")
		}
		b.WriteString(" JOIN ")
	default:
		if j.natural {
			b.WriteString(" JOIN ")
		} else {
			b.WriteString(" INNER JOIN ")
		}
	}
	j.right.formatTo(b)
	if j.on != nil {
		b.WriteString(" ON ")
		j.on.formatTo(b)
	} else if len(j.using) > 0 {
		b.WriteString(" USING (")
		for i, col := range j.using {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(col.String())
		}
		b.WriteByte(')')
	}
}
