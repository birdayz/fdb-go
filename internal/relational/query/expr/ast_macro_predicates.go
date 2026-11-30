package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// macroPredicateAST is macroPredicate: the grammar predicate p over its atom's
// value.
func (r *Resolver) macroPredicateAST(operand values.Value, p ast.Expr) (values.Value, error) {
	operand, err := functions.FlattenRecordWithOneField(operand)
	if err != nil {
		return nil, err
	}
	switch c := p.(type) {
	case *ast.IsExpr:
		return r.macroIsAST(operand, c)
	case *ast.InExpr:
		return r.macroInAST(operand, c)
	case *ast.LikeExpr:
		return r.macroLikeAST(operand, c)
	case *ast.BetweenExpr:
		return r.macroBetweenAST(operand, c)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("grammar Predicate %T", p)}
}

// macroIsAST lowers `x IS [NOT] NULL | TRUE | FALSE`.
func (r *Resolver) macroIsAST(operand values.Value, c *ast.IsExpr) (values.Value, error) {
	if c.Test() == ast.IsNull {
		r.macroHit(MacroShapeIsNull)
		if c.Not() {
			return relOp(values.RelOpNotNull, operand, nil)
		}
		return relOp(values.RelOpIsNull, operand, nil)
	}
	r.macroHit(MacroShapeIsBool)
	// visitIsExpression: `x IS [NOT] b` is `x IS NOT NULL AND x = b`, or
	// negated `x IS NULL OR x = NOT b`.
	literal := c.Test() == ast.IsTrue
	nullCheck, combine := values.RelOpNotNull, values.AndOrAnd
	if c.Not() {
		literal, nullCheck, combine = !literal, values.RelOpIsNull, values.AndOrOr
	}
	check, err := relOp(nullCheck, operand, nil)
	if err != nil {
		return nil, err
	}
	eq, err := relOp(values.RelOpEquals, operand, values.NewBooleanValue(literal))
	if err != nil {
		return nil, err
	}
	return values.NewAndOrValue(combine, check, eq), nil
}

// macroInAST lowers `x [NOT] IN (...)` over an item list or an array column.
func (r *Resolver) macroInAST(operand values.Value, c *ast.InExpr) (values.Value, error) {
	var array values.Value
	switch {
	case c.Query() != nil:
		r.macroHit(MacroShapeInQuery)
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "IN predicate does not support nested SELECT")
	case len(c.List()) > 0:
		r.macroHit(MacroShapeInList)
		arr, err := r.macroInItemsAST(c.List())
		if err != nil {
			return nil, err
		}
		array = arr
	case c.Column() != nil:
		r.macroHit(MacroShapeInColumn)
		col, err := r.walkColumnRefAST(c.Column())
		if err != nil {
			return nil, err
		}
		if _, isArray := col.Type().(*values.ArrayType); !isArray {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"IN list with column reference must be of array type, but got: %v", col.Type())
		}
		array = col
	default:
		r.macroHit(MacroShapeInParam)
		return nil, macroUnsupported("IN over a parameter")
	}
	in, err := values.NewJavaInOpValue(operand, array)
	if err != nil {
		return nil, incompatible(err)
	}
	if c.Not() {
		return values.NewNotValue(in), nil
	}
	return in, nil
}

// macroInItemsAST is the `__internal_array` of an IN item list: an item is
// checked for a bare NULL before it is built.
func (r *Resolver) macroInItemsAST(list []ast.Expr) (values.Value, error) {
	items := make([]values.Value, 0, len(list))
	for _, e := range list {
		if isBareNullLiteralAST(e) {
			return nil, &InListNullError{}
		}
		item, err := r.macroOperandAST(e)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	arr, err := values.NewLightArrayConstructorValue(items)
	if err != nil {
		return nil, incompatible(err)
	}
	return arr, nil
}

// macroLikeAST lowers `x [NOT] LIKE pattern [ESCAPE e]`.
func (r *Resolver) macroLikeAST(operand values.Value, c *ast.LikeExpr) (values.Value, error) {
	r.macroHit(MacroShapeLike)
	literal, ok := c.Pattern().(*ast.LiteralExpr)
	if !ok {
		return nil, unsupportedShape(c.Pattern())
	}
	pattern, err := r.walkLiteralAST(literal)
	if err != nil {
		return nil, err
	}
	// An absent ESCAPE is `new LiteralValue<>(null)`: a NULL-typed literal.
	escape := values.Value(&values.ConstantValue{Typ: values.NullType})
	if c.HasEscape() {
		escape = &values.ConstantValue{Value: c.Escape(), Typ: values.NotNullString}
	}
	patternValue, err := values.NewPatternForLikeValueChecked(pattern, escape)
	if err != nil {
		return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction, err.Error())
	}
	like, err := values.NewLikeOperatorValueChecked(operand, patternValue)
	if err != nil {
		return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction, err.Error())
	}
	if c.Not() {
		return values.NewNotValue(like), nil
	}
	return like, nil
}

// macroBetweenAST lowers `x [NOT] BETWEEN lo AND hi`.
func (r *Resolver) macroBetweenAST(operand values.Value, c *ast.BetweenExpr) (values.Value, error) {
	r.macroHit(MacroShapeBetween)
	lo, err := r.macroAtomOperandAST(c.Low())
	if err != nil {
		return nil, err
	}
	hi, err := r.macroAtomOperandAST(c.High())
	if err != nil {
		return nil, err
	}
	if !c.Not() {
		lower, err := relOp(values.RelOpLessThanOrEquals, lo, operand)
		if err != nil {
			return nil, err
		}
		upper, err := relOp(values.RelOpLessThanOrEquals, operand, hi)
		if err != nil {
			return nil, err
		}
		return values.NewAndOrValue(values.AndOrAnd, lower, upper), nil
	}
	below, err := relOp(values.RelOpLessThan, operand, lo)
	if err != nil {
		return nil, err
	}
	above, err := relOp(values.RelOpGreaterThan, operand, hi)
	if err != nil {
		return nil, err
	}
	return values.NewAndOrValue(values.AndOrOr, below, above), nil
}
