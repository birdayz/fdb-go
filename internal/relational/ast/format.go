package ast

import (
	"reflect"
	"strconv"
	"strings"
)

// Format renders any AST node into canonical SQL text. A nil Node, including
// a typed nil pointer such as (*SelectQuery)(nil), formats as the empty string.
//
// The text is a rendering of the AST, not of the source: it folds spellings and
// drops whitespace. Do not use it for text a golden, an explain string or a
// plan-cache key can see; Tokens.SourceText and Tokens.TokenText reproduce the
// planner's texts byte for byte.
func Format(n Node) string {
	if n == nil {
		return ""
	}
	if v := reflect.ValueOf(n); v.Kind() == reflect.Pointer && v.IsNil() {
		return ""
	}
	var b strings.Builder
	n.formatTo(&b)
	return b.String()
}

func formatSelectItems(b *strings.Builder, items []SelectItem) {
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		item.formatTo(b)
	}
}

func formatOrderBy(b *strings.Builder, items []OrderByItem) {
	if len(items) == 0 {
		return
	}
	b.WriteString(" ORDER BY ")
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		item.formatTo(b)
	}
}

func formatSortDir(b *strings.Builder, d SortDir) {
	switch d {
	case SortAsc:
		b.WriteString(" ASC")
	case SortDesc:
		b.WriteString(" DESC")
	}
}

func formatLiteral(b *strings.Builder, l *LiteralExpr) {
	switch l.kind {
	case LitNull:
		if l.notNull {
			b.WriteString("NOT NULL")
			return
		}
		b.WriteString("NULL")
	case LitBool:
		if l.boolVal {
			b.WriteString("TRUE")
			return
		}
		b.WriteString("FALSE")
	case LitInt, LitFloat:
		b.WriteString(l.numText)
	case LitString:
		if l.national {
			b.WriteByte('N')
		} else if l.charset != "" {
			b.WriteByte('_')
			b.WriteString(l.charset)
			b.WriteByte(' ')
		}
		writeQuotedString(b, l.strVal)
		if l.collate != "" {
			b.WriteString(" COLLATE ")
			b.WriteString(l.collate)
		}
	case LitBytes:
		if l.bytesKind == BytesBase64 {
			b.WriteString("B64")
		} else {
			b.WriteByte('X')
		}
		writeQuotedString(b, l.strVal)
	case LitBitString:
		b.WriteByte('B')
		writeQuotedString(b, l.strVal)
	}
}

func writeQuotedString(b *strings.Builder, s string) {
	b.WriteByte('\'')
	b.WriteString(strings.ReplaceAll(s, "'", "''"))
	b.WriteByte('\'')
}

func formatParam(b *strings.Builder, p *ParamExpr) {
	if !p.named {
		b.WriteByte('?')
		return
	}
	prefix := p.prefix
	if prefix != '$' && prefix != '?' {
		prefix = '?'
	}
	b.WriteByte(prefix)
	b.WriteString(p.name)
}

func formatUnary(b *strings.Builder, u *UnaryExpr) {
	if u.op == UnaryNot {
		b.WriteString("NOT ")
	}
	u.operand.formatTo(b)
}

func formatBinary(b *strings.Builder, bin *BinaryExpr) {
	bin.left.formatTo(b)
	b.WriteByte(' ')
	b.WriteString(binaryOpSQL(bin.op))
	b.WriteByte(' ')
	bin.right.formatTo(b)
}

func binaryOpSQL(op BinaryOp) string {
	switch op {
	case OpAdd:
		return "+"
	case OpSub:
		return "-"
	case OpMul:
		return "*"
	case OpDiv:
		return "/"
	case OpMod:
		return "%"
	case OpIntDiv:
		return "DIV"
	case OpModWord:
		return "MOD"
	case OpEq:
		return "="
	case OpNeq:
		return "<>"
	case OpLt:
		return "<"
	case OpLte:
		return "<="
	case OpGt:
		return ">"
	case OpGte:
		return ">="
	case OpIsDistinctFrom:
		return "IS DISTINCT FROM"
	case OpIsNotDistinctFrom:
		return "IS NOT DISTINCT FROM"
	case OpAnd:
		return "AND"
	case OpOr:
		return "OR"
	case OpXor:
		return "XOR"
	case OpBitAnd:
		return "&"
	case OpBitOr:
		return "|"
	case OpBitXor:
		return "^"
	case OpShiftLeft:
		return "<<"
	case OpShiftRight:
		return ">>"
	default:
		return "?"
	}
}

func formatIn(b *strings.Builder, in *InExpr) {
	in.expr.formatTo(b)
	if in.not {
		b.WriteString(" NOT")
	}
	b.WriteString(" IN ")
	switch {
	case in.param != nil:
		in.param.formatTo(b)
	case in.column != nil:
		in.column.formatTo(b)
	case in.query != nil:
		b.WriteByte('(')
		in.query.formatTo(b)
		b.WriteByte(')')
	default:
		b.WriteByte('(')
		for i, elem := range in.list {
			if i > 0 {
				b.WriteString(", ")
			}
			elem.formatTo(b)
		}
		b.WriteByte(')')
	}
}

func formatIs(b *strings.Builder, is *IsExpr) {
	is.expr.formatTo(b)
	b.WriteString(" IS ")
	if is.not {
		b.WriteString("NOT ")
	}
	switch is.test {
	case IsNull:
		b.WriteString("NULL")
	case IsTrue:
		b.WriteString("TRUE")
	case IsFalse:
		b.WriteString("FALSE")
	}
}

func formatCase(b *strings.Builder, c *CaseExpr) {
	b.WriteString("CASE")
	if c.subject != nil {
		b.WriteByte(' ')
		c.subject.formatTo(b)
	}
	for _, w := range c.whens {
		b.WriteString(" WHEN ")
		w.cond.formatTo(b)
		b.WriteString(" THEN ")
		w.then.formatTo(b)
	}
	if c.elseExpr != nil {
		b.WriteString(" ELSE ")
		c.elseExpr.formatTo(b)
	}
	b.WriteString(" END")
}

func formatCast(b *strings.Builder, c *CastExpr) {
	if c.isConvert {
		b.WriteString("CONVERT(")
		c.expr.formatTo(b)
		if c.usingCharset != "" {
			b.WriteString(" USING ")
			b.WriteString(c.usingCharset)
		} else {
			b.WriteString(", ")
			c.targetType.formatTo(b)
		}
		b.WriteByte(')')
		return
	}
	b.WriteString("CAST(")
	c.expr.formatTo(b)
	b.WriteString(" AS ")
	c.targetType.formatTo(b)
	b.WriteByte(')')
}

func formatFuncCall(b *strings.Builder, fn *FuncCallExpr) {
	b.WriteString(fn.name.String())
	if fn.niladic {
		return
	}
	b.WriteByte('(')
	if fn.star {
		b.WriteByte('*')
	} else {
		if fn.distinct {
			b.WriteString("DISTINCT ")
		} else if fn.all {
			b.WriteString("ALL ")
		}
		for i, arg := range fn.args {
			if i > 0 {
				b.WriteString(", ")
			}
			arg.formatTo(b)
		}
	}
	switch fn.nullTreatment {
	case NullTreatmentIgnore:
		b.WriteString(" IGNORE NULLS")
	case NullTreatmentRespect:
		b.WriteString(" RESPECT NULLS")
	}
	formatOrderBy(b, fn.orderBy)
	if fn.limit != nil {
		b.WriteString(" LIMIT ")
		fn.limit.formatTo(b)
	}
	if fn.hasSeparator {
		b.WriteString(" SEPARATOR ")
		writeQuotedString(b, fn.separator)
	}
	if fn.usingCharset != "" {
		b.WriteString(" USING ")
		b.WriteString(fn.usingCharset)
	}
	b.WriteByte(')')
	if fn.over != nil {
		formatWindowSpec(b, fn.over)
	}
}

func formatWindowSpec(b *strings.Builder, w *WindowSpec) {
	b.WriteString(" OVER ")
	if !w.hasParens && w.windowName != nil {
		b.WriteString(w.windowName.String())
		return
	}
	b.WriteByte('(')
	needSpace := false
	if w.windowName != nil {
		b.WriteString(w.windowName.String())
		needSpace = true
	}
	if len(w.partitionBy) > 0 {
		if needSpace {
			b.WriteByte(' ')
		}
		b.WriteString("PARTITION BY ")
		for i, p := range w.partitionBy {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(p.String())
		}
		needSpace = true
	}
	if len(w.orderBy) > 0 {
		if !needSpace {
			b.WriteString("ORDER BY ")
			for i, item := range w.orderBy {
				if i > 0 {
					b.WriteString(", ")
				}
				item.formatTo(b)
			}
		} else {
			formatOrderBy(b, w.orderBy)
		}
		needSpace = true
	}
	for i, v := range w.efSearch {
		switch {
		case i > 0:
			b.WriteString(", ")
		case needSpace:
			b.WriteString(" OPTIONS ")
		default:
			b.WriteString("OPTIONS ")
		}
		b.WriteString("EF_SEARCH = ")
		b.WriteString(v)
	}
	b.WriteByte(')')
}

func formatSubstr(b *strings.Builder, s *SubstrExpr) {
	kw := s.keyword
	if kw == "" {
		kw = "SUBSTRING"
	}
	b.WriteString(kw)
	b.WriteByte('(')
	s.source.formatTo(b)
	b.WriteString(" FROM ")
	s.from.formatTo(b)
	if s.forExpr != nil {
		b.WriteString(" FOR ")
		s.forExpr.formatTo(b)
	}
	b.WriteByte(')')
}

func formatTrim(b *strings.Builder, t *TrimExpr) {
	b.WriteString("TRIM(")
	switch t.mode {
	case TrimBoth:
		b.WriteString("BOTH ")
	case TrimLeading:
		b.WriteString("LEADING ")
	case TrimTrailing:
		b.WriteString("TRAILING ")
	}
	if t.char != nil {
		t.char.formatTo(b)
		b.WriteByte(' ')
	}
	b.WriteString("FROM ")
	t.target.formatTo(b)
	b.WriteByte(')')
}

func formatRecordCtor(b *strings.Builder, r *RecordConstructorExpr) {
	if r.typeName != nil {
		b.WriteString("STRUCT ")
		b.WriteString(r.typeName.String())
		b.WriteByte(' ')
	}
	b.WriteByte('(')
	if r.star {
		if r.starQualifier != nil {
			b.WriteString(r.starQualifier.String())
			b.WriteByte('.')
		}
		b.WriteByte('*')
	} else {
		for i, fld := range r.fields {
			if i > 0 {
				b.WriteString(", ")
			}
			fld.formatTo(b)
		}
	}
	b.WriteByte(')')
}

func formatIndexCols(b *strings.Builder, cols []IndexColumnSpec) {
	for i, c := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		c.formatTo(b)
	}
}

func formatIndexDef(b *strings.Builder, d *IndexDef) {
	b.WriteString("CREATE ")
	if d.unique {
		b.WriteString("UNIQUE ")
	} else if d.vector {
		b.WriteString("VECTOR ")
	} else if d.fulltext {
		b.WriteString("FULLTEXT ")
	}
	b.WriteString("INDEX ")
	b.WriteString(d.name.String())
	if d.asQuery != nil {
		b.WriteString(" AS ")
		d.asQuery.formatTo(b)
		if len(d.attributes) > 0 {
			b.WriteString(" WITH ATTRIBUTES ")
			b.WriteString(strings.Join(d.attributes, ", "))
		}
		return
	}
	if d.vector && d.engine != "" {
		b.WriteString(" USING ")
		b.WriteString(d.engine)
	}
	b.WriteString(" ON ")
	b.WriteString(d.source.String())
	b.WriteString(" (")
	formatIndexCols(b, d.columns)
	b.WriteByte(')')
	if len(d.include) > 0 {
		b.WriteString(" INCLUDE (")
		for i, id := range d.include {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(id.String())
		}
		b.WriteByte(')')
	}
	if len(d.partitionBy) > 0 {
		b.WriteString(" PARTITION BY (")
		formatIndexCols(b, d.partitionBy)
		b.WriteByte(')')
	}
	if len(d.options) > 0 {
		b.WriteString(" OPTIONS (")
		for i, opt := range d.options {
			if i > 0 {
				b.WriteString(", ")
			}
			opt.formatTo(b)
		}
		b.WriteByte(')')
	}
}

func formatFuncDefBody(b *strings.Builder, d *FunctionDef) {
	b.WriteString("FUNCTION ")
	b.WriteString(d.name.String())
	formatFuncParams(b, d.params)
	if d.returns != nil {
		d.returns.formatTo(b)
	}
	if d.language != "" {
		b.WriteString(" LANGUAGE ")
		b.WriteString(d.language)
	}
	if d.hasParamStyle {
		b.WriteString(" PARAMETER STYLE")
		if d.paramStyle != "" {
			b.WriteByte(' ')
			b.WriteString(d.paramStyle)
		}
	}
	if d.deterministic != nil {
		if !*d.deterministic {
			b.WriteString(" NOT")
		}
		b.WriteString(" DETERMINISTIC")
	}
	if d.nullCall != "" {
		b.WriteByte(' ')
		b.WriteString(d.nullCall)
	}
	if d.staticDispatch {
		b.WriteString(" STATIC DISPATCH")
	}
	if d.onCommitDrop {
		b.WriteString(" ON COMMIT DROP FUNCTION")
	}
	if d.bodyQuery != nil {
		b.WriteString(" AS ")
		d.bodyQuery.formatTo(b)
	} else if d.bodyExpr != nil {
		if d.bodyReturnKeyword {
			b.WriteString(" RETURN ")
		} else {
			b.WriteString(" AS ")
		}
		d.bodyExpr.formatTo(b)
	}
}

func formatCreateSchemaTemplate(b *strings.Builder, s *CreateSchemaTemplateStmt) {
	b.WriteString("CREATE SCHEMA TEMPLATE ")
	b.WriteString(s.name.String())
	for _, cl := range s.clauses {
		b.WriteByte(' ')
		cl.formatTo(b)
	}
	if len(s.options) > 0 {
		b.WriteString(" WITH OPTIONS (")
		for i, opt := range s.options {
			if i > 0 {
				b.WriteString(", ")
			}
			opt.formatTo(b)
		}
		b.WriteByte(')')
	}
}

var columnTypeNames = map[ColumnTypeKind]string{
	TypeBoolean:   "BOOLEAN",
	TypeInteger:   "INTEGER",
	TypeBigInt:    "BIGINT",
	TypeFloat:     "FLOAT",
	TypeDouble:    "DOUBLE",
	TypeString:    "STRING",
	TypeBytes:     "BYTES",
	TypeUUID:      "UUID",
	TypeDate:      "DATE",
	TypeTimestamp: "TIMESTAMP",
}

func formatColumnType(b *strings.Builder, t ColumnType) {
	if name, ok := columnTypeNames[t.kind]; ok {
		b.WriteString(name)
	} else if t.kind == TypeVector {
		b.WriteString("VECTOR(")
		b.WriteString(strconv.FormatInt(t.vectorDims, 10))
		b.WriteString(", ")
		switch t.vectorElem {
		case VecHalf:
			b.WriteString("HALF")
		case VecDouble:
			b.WriteString("DOUBLE")
		default:
			b.WriteString("FLOAT")
		}
		b.WriteByte(')')
	} else if t.kind == TypeCustom {
		if t.typeKeyword {
			b.WriteString("TYPE ")
		}
		b.WriteString(t.customName.String())
	}
	if t.array {
		b.WriteString(" ARRAY")
	}
}
