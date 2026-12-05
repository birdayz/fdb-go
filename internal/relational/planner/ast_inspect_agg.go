package planner

import (
	"strconv"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
)

// awfFields is what extractAwfFields returns for an aggregate call, as a struct.
type awfFields struct {
	funcName     string
	argCol       string
	argDisplay   string // argCol as the display name writes it
	argExpr      ast.Expr
	argOperand   string // expression text before any ARRAY_AGG option suffixes
	outName      string
	distinct     bool
	argQualified bool
	argBare      string
	argQualifier string
	argSegs      []string
}

// extractAwfFieldsAST is extractAwfFields for an AST aggregate call: the
// function name, the argument (a bare column reference or an expression), the
// DISTINCT flag and the default output name. It reports false for an aggregate
// the legacy extraction does not classify (BIT_AND, STDDEV, GROUP_CONCAT, ...).
//
// Only a column reference alone is a bare column: SUM(a IS NULL) is an
// expression over A, named and folded apart from SUM(a).
func (s astSource) extractAwfFieldsAST(f *ast.FuncCallExpr) (awfFields, bool) {
	var out awfFields
	if f.Kind() != ast.FuncAggregate {
		return out, false
	}
	out.distinct = f.Distinct()
	out.funcName = f.Name().Normalized()
	switch out.funcName {
	case "COUNT":
		if !f.Star() {
			out.resolveArg(f.Args())
		}
	case "SUM", "MIN", "MAX", "AVG", "MAX_EVER", "MIN_EVER", "BITMAP_CONSTRUCT_AGG", "ARRAY_AGG":
		out.resolveArg(f.Args())
	default:
		return awfFields{}, false
	}
	display := out.argDisplay
	if display == "" && out.argExpr != nil {
		out.argOperand = s.operandText(out.argExpr)
		display = out.argOperand
	}
	if out.funcName == "ARRAY_AGG" {
		// Distinct options are distinct aggregates, so they name apart.
		if ignore, limit, err := expr.ArrayAggOptionsAST(f); err == nil {
			if ignore {
				display += " IGNORE NULLS"
			}
			if limit != values.ArrayAggNoLimit {
				display += " LIMIT " + strconv.Itoa(limit)
			}
		}
	}
	switch {
	case display == "":
		out.outName = out.funcName + "(*)"
	case out.distinct:
		out.outName = out.funcName + "(DISTINCT " + display + ")"
	default:
		out.outName = out.funcName + "(" + display + ")"
	}
	return out, true
}

// resolveArg reads the first argument: a column reference alone fills the
// bare-column fields from its segments, anything else is the argument expression.
func (o *awfFields) resolveArg(args []ast.FuncArg) {
	if len(args) == 0 {
		return
	}
	arg := args[0].Value()
	if c, ok := astUnpredicatedAtom(arg).(*ast.ColumnRefExpr); ok {
		o.argCol = astFullIDName(c.Name())
		o.argDisplay = astOperandColumnText(c.Name())
		o.argBare, o.argQualifier, o.argQualified, o.argSegs = splitQualifiedName(c.Name())
		return
	}
	o.argExpr = arg
}

// astAggCol is the AST form of aggColFromAwf's aggSelectCol: the extracted
// fields and ARRAY_AGG's options and in-call ORDER BY expressions.
type astAggCol struct {
	call *ast.FuncCallExpr
	awfFields
	ignoreNulls bool
	limit       int
	orderBy     []ast.Expr
}

// arrayAggCallPartsAST is arrayAggCallParts: ARRAY_AGG's IGNORE NULLS flag, its
// LIMIT and its in-call ORDER BY expressions. An invalid LIMIT reads as the
// zero options, as the legacy code discards that error.
func arrayAggCallPartsAST(f *ast.FuncCallExpr) (ignore bool, limit int, orderBy []ast.Expr) {
	ignore, limit, _ = expr.ArrayAggOptionsAST(f)
	for _, item := range f.OrderBy() {
		orderBy = append(orderBy, item.Expr())
	}
	return ignore, limit, orderBy
}

// aggColFromCallAST is aggColFromAwf.
func (s astSource) aggColFromCallAST(f *ast.FuncCallExpr) (astAggCol, bool) {
	fields, ok := s.extractAwfFieldsAST(f)
	if !ok {
		return astAggCol{}, false
	}
	col := astAggCol{call: f, awfFields: fields}
	if fields.funcName == "ARRAY_AGG" {
		col.ignoreNulls, col.limit, col.orderBy = arrayAggCallPartsAST(f)
	}
	return col, true
}

// selectItemAggregateAST is the SELECT element unwrap of extractAggFunc and
// checkCountStar: the aggregate call an element consists of. It is nil for any
// other element, SUM(a) IS NULL included.
func selectItemAggregateAST(item *ast.SelectExpr) *ast.FuncCallExpr {
	f, _ := astUnpredicatedAtom(item.Expr()).(*ast.FuncCallExpr)
	if f == nil || f.Kind() != ast.FuncAggregate {
		return nil
	}
	return f
}

// extractAggFuncAST is extractAggFunc: the fields of an aggregate SELECT
// element, its output name overridden by an explicit AS alias.
func (s astSource) extractAggFuncAST(item *ast.SelectExpr, block *ast.SelectQuery) (awfFields, bool) {
	f := selectItemAggregateAST(item)
	if f == nil {
		return awfFields{}, false
	}
	fields, ok := s.extractAwfFieldsAST(f)
	if !ok {
		return awfFields{}, false
	}
	if alias := s.selectOutputAlias(item, block); alias != "" {
		fields.outName = alias
	}
	return fields, true
}

// checkCountStarAST is checkCountStar: whether the element is COUNT(*).
func checkCountStarAST(item *ast.SelectExpr) bool {
	f := selectItemAggregateAST(item)
	return f != nil && f.Name().Normalized() == "COUNT" && f.Star()
}

// containsAggregateAST is containsNestedAggregate: whether the subtree holds an
// aggregate call anywhere, subqueries included.
func containsAggregateAST(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(c ast.Node) bool {
		if found {
			return false
		}
		if f, ok := c.(*ast.FuncCallExpr); ok && f.Kind() == ast.FuncAggregate {
			found = true
		}
		return !found
	})
	return found
}

// hasNestedAggregateAST is hasNestedAggregateInTree: whether any aggregate call
// of the subtree contains another.
func hasNestedAggregateAST(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(c ast.Node) bool {
		if found {
			return false
		}
		f, ok := c.(*ast.FuncCallExpr)
		if !ok || f.Kind() != ast.FuncAggregate {
			return true
		}
		for _, child := range ast.Children(f) {
			if containsAggregateAST(child) {
				found = true
			}
		}
		return false
	})
	return found
}

// selectItemHasNestedAggregateAST is containsNestedAggregateInSelectElement for
// an aggregate element: argExpr is extractAwfFields' expression argument, and a
// bare-column or star argument is checked through the call's argument list.
func selectItemHasNestedAggregateAST(item *ast.SelectExpr, argExpr ast.Expr) bool {
	if argExpr != nil {
		return containsAggregateAST(argExpr)
	}
	f := selectItemAggregateAST(item)
	if f == nil {
		return false
	}
	for _, a := range f.Args() {
		if containsAggregateAST(a) {
			return true
		}
	}
	return false
}

// astOperandColumnText is aggOperandColumnText: a bare column operand's name in
// the aggregate's display name, a delimited segment rendered by
// ast.OperandDelimitedIdent.
func astOperandColumnText(q ast.QualifiedName) string {
	parts := q.Parts()
	out := make([]string, len(parts))
	for i, p := range parts {
		if p.Quoted {
			out[i] = ast.OperandDelimitedIdent(`"` + p.Name + `"`)
		} else {
			out[i] = p.Normalized()
		}
	}
	return strings.Join(out, ".")
}
