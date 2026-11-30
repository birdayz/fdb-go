package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/query/semantic"
)

// walkFunctionCallAST is walkAtomInner's FunctionCallExpressionAtom arm, and
// the specific functions of the grammar that the ANTLR walker refuses. The
// calls of a user-defined function, a window function and a vector distance
// belong to a later PR and stop the walk with their own family.
func (r *Resolver) walkFunctionCallAST(e ast.Expr, pos walkPos) (values.Value, error) {
	switch c := e.(type) {
	case *ast.CastExpr:
		r.hit(famCast, pos)
		return r.walkCastAST(c)
	case *ast.FuncCallExpr:
		switch c.Kind() {
		case ast.FuncAggregate:
			r.hit(famAggregate, pos)
			return r.walkAggregateAST(c)
		case ast.FuncBuiltin:
			if _, distance := distanceOperatorForFunc(c.Name().Name); distance {
				return nil, notPorted(famVectorDistance, c)
			}
			r.hit(famFunction, pos)
			return r.walkScalarFunctionAST(c)
		case ast.FuncSpecific:
			// CURRENT_DATE and the other no-argument functions; CHAR is no
			// SimpleFunctionCall and the ANTLR walker refuses it.
			if !c.Niladic() {
				return nil, unsupportedShape(c)
			}
			r.hit(famFunction, pos)
			return simpleFunctionValue(c.Name().Name)
		}
		return nil, notPorted(exprFamily(c), c)
	}
	// POSITION, SUBSTR, TRIM, EXTRACT and VALUES(col) are SpecificFunctions the
	// ANTLR walker has no arm for.
	return nil, unsupportedShape(e)
}

// walkScalarFunctionAST is walkScalarFunction: the arguments walk in order as
// operands, each flattened, and the call resolves over them.
func (r *Resolver) walkScalarFunctionAST(f *ast.FuncCallExpr) (values.Value, error) {
	name := f.Name().Name
	args := []values.Value{}
	for _, a := range f.Args() {
		v, err := r.walkExpressionInnerAST(a.Value(), posOperand)
		if err != nil {
			// The function is the better explanation for an argument this walker
			// cannot shape when the planner has no catalogue entry for the call
			// (walkScalarFunctionArgs); a node not walked yet says nothing about it.
			if rej := unsupportedScalarFunctionRejection(name); rej != nil && !isNotPorted(err) {
				return nil, rej
			}
			return nil, err
		}
		args = append(args, functions.FlattenRecordWithOneField(v))
	}
	return r.resolveScalarCall(name, args)
}

// walkCastAST is the CAST and CONVERT arm of walkSpecificFunction: the operand
// walks first, in a boolean context, and then the target type is read.
func (r *Resolver) walkCastAST(c *ast.CastExpr) (values.Value, error) {
	inner, err := r.walkExpressionInnerAST(c.Expr(), posPredicate)
	if err != nil {
		return nil, err
	}
	if c.UsingCharset() != "" {
		// CONVERT(x USING charset) has no data type to convert to.
		return nil, &UnsupportedExpressionShapeError{Shape: "CAST without ConvertedDataType"}
	}
	typ := c.TargetType()
	target, ok := columnTypeToValueType(typ)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("CAST target type not expressible by the walker; got kind %d", typ.Kind())}
	}
	if typ.Array() {
		target = arrayCastTarget(target)
	}
	return r.ResolveCast(inner, target)
}

// columnTypeToValueType is primitiveTypeToValueType for the AST: the CAST
// target, retaining VECTOR precision and dimensions.
func columnTypeToValueType(t ast.ColumnType) (values.Type, bool) {
	switch t.Kind() {
	case ast.TypeVector:
		precision := 64
		switch t.VectorElem() {
		case ast.VecHalf:
			precision = 16
		case ast.VecFloat:
			precision = 32
		}
		return values.NewVectorType(true, precision, int(t.VectorDims())), true
	case ast.TypeInteger:
		return values.NullableInt, true
	case ast.TypeBigInt:
		return values.NullableLong, true
	case ast.TypeString:
		return values.TypeString, true
	case ast.TypeBoolean:
		return values.TypeBool, true
	case ast.TypeFloat:
		return values.NullableFloat, true
	case ast.TypeDouble:
		return values.NullableDouble, true
	case ast.TypeDate:
		return values.NullableDate, true
	case ast.TypeTimestamp:
		return values.NullableTimestamp, true
	case ast.TypeUUID:
		return values.NullableUuid, true
	case ast.TypeBytes:
		return values.NullableBytes, true
	}
	return values.TypeUnknown, false
}

// walkAggregateAST is the aggregate arm of walkFunctionCall. The OVER clause is
// not read here (the statement guards refuse a windowed aggregate), and neither
// are DISTINCT and ALL.
func (r *Resolver) walkAggregateAST(f *ast.FuncCallExpr) (values.Value, error) {
	name := f.Name().Name
	if name == "ARRAY_AGG" {
		return r.walkArrayAggAST(f)
	}
	switch name {
	case "COUNT", "SUM", "MIN", "MAX", "AVG":
	default:
		return nil, &UnsupportedExpressionShapeError{Shape: "AggregateWindowedFunction with unknown operator"}
	}
	fcat := r.functionCatalog()
	var args []values.Value
	// Only the grammar's single functionArg is read: COUNT(DISTINCT a) writes
	// its argument as a functionArgs list, which the ANTLR walker does not look
	// at, so that call resolves with no argument.
	if !f.Star() && !f.ArgList() && len(f.Args()) > 0 {
		v, err := r.walkExpressionInnerAST(f.Args()[0].Value(), posOperand)
		if err != nil {
			return nil, err
		}
		args = []values.Value{v}
	}
	return r.ResolveFunctionCall(fcat, semantic.NewUnquoted(name), f.Star(), args)
}

// walkArrayAggAST is walkArrayAgg.
func (r *Resolver) walkArrayAggAST(f *ast.FuncCallExpr) (values.Value, error) {
	args := f.Args()
	if f.ArgList() || len(args) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "ARRAY_AGG without an argument"}
	}
	arg, err := r.walkExpressionInnerAST(args[0].Value(), posOperand)
	if err != nil {
		return nil, err
	}
	ignore, limit, err := ArrayAggOptionsAST(f)
	if err != nil {
		return nil, err
	}
	return arrayAggValue(arg, ignore, limit)
}

// ArrayAggOptionsAST is ArrayAggOptions for the AST.
func ArrayAggOptionsAST(f *ast.FuncCallExpr) (ignoreNulls bool, limit int, err error) {
	limit = values.ArrayAggNoLimit
	ignoreNulls = f.NullTreatment() == ast.NullTreatmentIgnore
	if lim := f.Limit(); lim != nil {
		text := ""
		if lit, ok := lim.(*ast.LiteralExpr); ok {
			text = lit.NumText()
		}
		if limit, err = arrayAggLimit(text); err != nil {
			return false, 0, err
		}
	}
	return ignoreNulls, limit, nil
}
