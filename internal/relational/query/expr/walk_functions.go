// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"
	"math"
	"strconv"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// walkFunctionCall handles FunctionCall contexts. Only aggregate
// functions are wired today (COUNT/SUM/MIN/MAX/AVG); scalar function
// dispatch waits on the scalar-function catalogue port.
//
// Uses the Resolver's cached FunctionCatalog (built lazily on first
// use, or provided via NewWithFunctionCatalog) so the walker
// amortises catalog construction across calls.
func (r *Resolver) walkFunctionCall(fc antlrgen.IFunctionCallContext) (values.Value, error) {
	if fc == nil {
		return nil, fmt.Errorf("expr.walkFunctionCall: nil")
	}
	// SpecificFunctionCall covers CAST / CONVERT (DataTypeFunctionCall),
	// plus CASE / current_user / extract / etc. We only wire the
	// data-type conversions here — anything else returns an
	// UnsupportedExpressionShapeError so callers fall back cleanly.
	if spec, ok := fc.(*antlrgen.SpecificFunctionCallContext); ok {
		return r.walkSpecificFunction(spec.SpecificFunction())
	}
	if scalar, ok := fc.(*antlrgen.ScalarFunctionCallContext); ok {
		return r.walkScalarFunction(scalar)
	}
	if udf, ok := fc.(*antlrgen.UserDefinedScalarFunctionCallContext); ok {
		// `CARDINALITY(arr)` and other bare-ID function calls parse as a
		// UserDefinedScalarFunctionCall (the grammar's `ID '(' args ')'`
		// fallthrough). Route recognised by-name built-ins here through the
		// dedicated dispatch; everything else declines so the caller falls
		// back. This is the SINGLE by-name gate — not a
		// fourth hand-maintained keyword list.
		return r.walkUserDefinedScalarFunction(udf)
	}
	if nonAgg, ok := fc.(*antlrgen.NonAggregateFunctionCallContext); ok {
		return r.walkNonAggregateWindowedFunction(nonAgg)
	}
	agg, ok := fc.(*antlrgen.AggregateFunctionCallContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("non-aggregate function call %T", fc)}
	}
	awf := agg.AggregateWindowedFunction()
	if awf == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "AggregateFunctionCall without AggregateWindowedFunction"}
	}
	awfc, ok := awf.(*antlrgen.AggregateWindowedFunctionContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("AggregateWindowedFunction ctx %T", awf)}
	}
	if awfc.ARRAY_AGG() != nil {
		return r.walkArrayAgg(awfc)
	}
	name, ok := aggregateFunctionName(awfc)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: "AggregateWindowedFunction with unknown operator"}
	}
	fcat := r.functionCatalog()
	// COUNT(*) — the `STAR()` accessor, which I cross-checked earlier.
	isStar := awfc.STAR() != nil
	var args []values.Value
	if !isStar && awfc.FunctionArg() != nil {
		// FunctionArg wraps an expression or a * sentinel — we only
		// walk the expression form; the star path is the isStar flag.
		argCtx, ok := awfc.FunctionArg().(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("FunctionArg ctx %T", awfc.FunctionArg())}
		}
		if argCtx.Expression() == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "FunctionArg without Expression (star handled separately)"}
		}
		v, err := r.walkExpressionInner(argCtx.Expression(), posOperand)
		if err != nil {
			return nil, err
		}
		args = []values.Value{v}
	}
	return r.ResolveFunctionCall(fcat, semantic.NewUnquoted(name), isStar, args)
}

// walkSubscript is `base[index]`, Java's SubscriptValueFn: the index promotes
// to INT (22000 if it cannot) and the base must be an array.
func (r *Resolver) walkSubscript(ctx *antlrgen.SubscriptExpressionContext) (values.Value, error) {
	index, err := r.walkAtom(ctx.GetIndex())
	if err != nil {
		return nil, err
	}
	base, err := r.walkAtom(ctx.GetBase())
	if err != nil {
		return nil, err
	}
	if it := index.Type(); it != nil && it.Code() != values.TypeCodeUnknown && it.Code() != values.TypeCodeNull {
		if values.MaximumType(it, values.NotNullInt) == nil {
			return nil, api.NewError(api.ErrCodeCannotConvertType,
				"A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable.")
		}
	}
	if !values.IsArray(base.Type()) {
		return nil, api.NewError(api.ErrCodeInternalError, "subscript base is not an array")
	}
	elem := values.Type(values.UnknownType)
	if at, ok := base.Type().(*values.ArrayType); ok && at.ElementType != nil {
		elem = values.WithNullability(at.ElementType, true)
	}
	return values.NewSubscriptValue(base, index, elem), nil
}

// walkArrayAgg is ARRAY_AGG(expr ...); the call's shape was validated by the
// statement pre-pass.
func (r *Resolver) walkArrayAgg(awf *antlrgen.AggregateWindowedFunctionContext) (values.Value, error) {
	argCtx, ok := awf.FunctionArg().(*antlrgen.FunctionArgContext)
	if !ok || argCtx.Expression() == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "ARRAY_AGG without an argument"}
	}
	arg, err := r.walkExpressionInner(argCtx.Expression(), posOperand)
	if err != nil {
		return nil, err
	}
	ignore, limit, err := ArrayAggOptions(awf)
	if err != nil {
		return nil, err
	}
	return arrayAggValue(arg, ignore, limit)
}

// arrayAggValue is the ARRAY_AGG value over a walked argument; the argument's
// type must be known.
func arrayAggValue(arg values.Value, ignoreNulls bool, limit int) (values.Value, error) {
	if t := arg.Type(); t == nil || t.Code() == values.TypeCodeUnknown || t.Code() == values.TypeCodeNull {
		return nil, api.NewError(api.ErrCodeUnknownType, "Cannot resolve the argument type of ARRAY_AGG()")
	}
	return values.NewArrayAggValue(arg, ignoreNulls, limit), nil
}

// walkSpecificFunction dispatches the SpecificFunction subtypes.
// Handles CAST/CONVERT (DataTypeFunctionCall), CASE (CaseFunctionCall),
// and SQL-standard datetime/user functions (SimpleFunctionCall).
func (r *Resolver) walkSpecificFunction(sf antlrgen.ISpecificFunctionContext) (values.Value, error) {
	if sf == nil {
		return nil, fmt.Errorf("expr.walkSpecificFunction: nil")
	}
	if caseCtx, ok := sf.(*antlrgen.CaseFunctionCallContext); ok {
		return r.walkCaseFunctionCall(caseCtx)
	}
	if simpleCaseCtx, ok := sf.(*antlrgen.CaseExpressionFunctionCallContext); ok {
		return r.walkSimpleCaseFunctionCall(simpleCaseCtx)
	}
	if simple, ok := sf.(*antlrgen.SimpleFunctionCallContext); ok {
		return r.walkSimpleFunctionCall(simple)
	}
	cast, ok := sf.(*antlrgen.DataTypeFunctionCallContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("SpecificFunction ctx %T", sf)}
	}
	// CAST and CONVERT share the ctx; both have Expression() +
	// ConvertedDataType(). Differ only in surface syntax.
	if cast.CAST() == nil && cast.CONVERT() == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "DataTypeFunctionCall with no CAST/CONVERT token"}
	}
	exprCtx := cast.Expression()
	if exprCtx == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "CAST without Expression"}
	}
	inner, err := r.walkExpressionEntry(exprCtx)
	if err != nil {
		return nil, err
	}
	dt := cast.ConvertedDataType()
	if dt == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "CAST without ConvertedDataType"}
	}
	dtc, ok := dt.(*antlrgen.ConvertedDataTypeContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("ConvertedDataType ctx %T", dt)}
	}
	pt := dtc.PrimitiveType()
	if pt == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "ConvertedDataType without PrimitiveType"}
	}
	target, ok := primitiveTypeToValueType(pt)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{
			Shape: fmt.Sprintf("CAST target type not expressible by the walker; got %q", pt.GetText()),
		}
	}
	// `CAST(x AS <type> ARRAY)` — the grammar's convertedDataType takes an
	// optional ARRAY suffix (Java RelationalParser.g4 `convertedDataType :
	// typeName=primitiveType ARRAY?`). The target is then ARRAY(<type>);
	// dropping the suffix here used to cast the ARRAY operand to the bare
	// element type and die "No cast defined from ARRAY to STRING".
	if dtc.ARRAY() != nil {
		target = arrayCastTarget(target)
	}
	return r.ResolveCast(inner, target)
}

// arrayCastTarget is the target of CAST(x AS <type> ARRAY): ARRAY(<type>). The
// ELEMENT type is always NOT NULL (Java SemanticAnalyzer.lookupType:
// `ArrayType.from(type.withNullable(false), …)`, SemanticAnalyzer.java:739) —
// element nullability is part of the array-comparison type match, so a
// nullable element here made `arr = CAST([] AS INTEGER ARRAY)` reject 42804
// against a column whose element type is NOT NULL by the same Java rule.
func arrayCastTarget(target values.Type) values.Type {
	if target.Code() != values.TypeCodeUnknown && target.IsNullable() {
		target = values.WithNullability(target, false)
	}
	return values.NewArrayType(true, target)
}

// walkSimpleFunctionCall handles the SQL-standard no-argument datetime
// and user functions: CURRENT_TIMESTAMP, CURRENT_DATE, CURRENT_TIME,
// LOCALTIME, CURRENT_USER. These parse as SimpleFunctionCallContext
// (grammar: specificFunction → simpleFunctionCall). Each maps to a
// zero-arg ScalarFunctionValue whose Evaluate dispatches in
// evalScalarFunction.
func (r *Resolver) walkSimpleFunctionCall(ctx *antlrgen.SimpleFunctionCallContext) (values.Value, error) {
	name := ""
	switch {
	case ctx.CURRENT_TIMESTAMP() != nil:
		name = "CURRENT_TIMESTAMP"
	case ctx.CURRENT_DATE() != nil:
		name = "CURRENT_DATE"
	case ctx.CURRENT_TIME() != nil:
		name = "CURRENT_TIME"
	case ctx.LOCALTIME() != nil:
		name = "LOCALTIME"
	case ctx.CURRENT_USER() != nil:
		name = "CURRENT_USER"
	default:
		return nil, &UnsupportedExpressionShapeError{Shape: "unsupported SimpleFunctionCall"}
	}
	return simpleFunctionValue(name)
}

// simpleFunctionValue is the value of a no-argument SQL-standard function.
func simpleFunctionValue(name string) (values.Value, error) {
	if name == "CURRENT_USER" {
		return &values.ConstantValue{Value: "", Typ: values.NullableString}, nil
	}
	typ, ok := values.ScalarFunctionDeclaredResultType(name)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: "uncatalogued SimpleFunctionCall " + name}
	}
	return values.NewScalarFunctionValue(name, typ), nil
}

// unsupportedScalarFunctionRejection returns Java's encapsulation-time
// rejection for a named scalar call the Cascades planner has no catalogue entry
// for, or nil when the name is either supported or unknown to the catalogue
// altogether (an unknown name is a different diagnosis and keeps its own).
func unsupportedScalarFunctionRejection(name string) error {
	if values.IsCascadesSafeScalarFunction(name) {
		return nil
	}
	if _, known := values.ScalarFunctionResultType(name, nil); !known {
		return nil
	}
	return api.NewErrorf(api.ErrCodeUnsupportedQuery, "Unsupported operator %s", name)
}

// walkScalarFunction handles every generic scalar-call name registered in the
// values-owned scalar-function catalog. Unknown function names decline with
// UnsupportedExpressionShapeError so the logical-builder text
// fallback catches them; this keeps the walker conservative until
// the full scalar function catalogue ports.
//
// Args walk through the standard WalkExpression dispatch so nested
// expressions (`UPPER(name)`, `LENGTH(CAST(x AS STRING))`) compose
// without further plumbing.
func (r *Resolver) walkScalarFunction(s *antlrgen.ScalarFunctionCallContext) (values.Value, error) {
	if s == nil {
		return nil, fmt.Errorf("expr.walkScalarFunction: nil")
	}
	if s.ScalarFunctionName() == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "ScalarFunctionCall without ScalarFunctionName"}
	}
	name := unicode15.ToUpperString(s.ScalarFunctionName().GetText())
	args, err := r.walkScalarFunctionArgs(s, name)
	if err != nil {
		return nil, err
	}
	return r.resolveScalarCall(name, args)
}

// resolveScalarCall resolves a named scalar call over its walked arguments.
func (r *Resolver) resolveScalarCall(name string, args []values.Value) (values.Value, error) {
	// Vector distance functions (euclidean_distance, cosine_distance, ...)
	// build a DistanceValue — the K-NN ORDER BY operand inside an OVER clause.
	// Java models these as DistanceValue (an ArithmeticValue subclass).
	if op, isDistance := distanceOperatorForFunc(name); isDistance {
		if len(args) != 2 {
			return nil, &UnsupportedExpressionShapeError{
				Shape: fmt.Sprintf("%s requires exactly 2 arguments, got %d", name, len(args)),
			}
		}
		return values.NewDistanceValue(op, args[0], args[1]), nil
	}
	// The bitmap bucketing functions are unary at the SQL surface but binary
	// underneath: Java's SemanticAnalyzer appends the default entry size
	// 10000 as a literal second argument (SemanticAnalyzer.java:110,
	// :988-990) before resolving the two-argument built-in
	// (ArithmeticValue.java BITMAP_BUCKET_OFFSET / BITMAP_BIT_POSITION).
	//
	// The arity is EXACTLY one and must be enforced here. Java resolves these
	// through `argumentsCount -> BuiltInFunctionCatalog.resolve(name, 1 +
	// argumentsCount)` (SqlFunctionCatalogImpl.java:126-127), and the only
	// registered built-in is the binary one — so zero user arguments resolve
	// arity 1 and two resolve arity 3, both of which fail to resolve and reject
	// the query. Go once resolved these through a scalar catalogue entry with
	// a FIXED result type and no arity (since replaced by the ArithmeticValue
	// lanes), so without this check `BITMAP_BUCKET_OFFSET()` admitted and
	// evaluated to NULL, and `BITMAP_BUCKET_OFFSET(id, 5)` admitted with the
	// caller's 5 silently replacing the entry size the index was built with.
	if name == "BITMAP_BUCKET_OFFSET" || name == "BITMAP_BIT_POSITION" {
		return r.walkBitmapBucketFunction(name, args)
	}
	switch name {
	case "COALESCE", "GREATEST", "LEAST":
		// Java's VariadicFunctionValue.encapsulate verifies two or more
		// arguments (a VerifyException, XX000).
		if len(args) < 2 {
			return nil, api.NewErrorf(api.ErrCodeInternalError,
				"function %s requires at least 2 arguments, got %d", name, len(args))
		}
	}
	typ, ok := values.ScalarFunctionResultType(name, args)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("scalar function %q (not in seed catalogue)", name)}
	}
	// Java rejects a function call with no physical implementation for its
	// argument types during ENCAPSULATION, before a plan exists
	// (VariadicFunctionValue.java:208-212 →
	// FUNCTION_UNDEFINED_FOR_GIVEN_ARGUMENT_TYPES → 22F00). Rejecting here
	// keeps that shape: `least(struct_col, struct_col)` is a static type
	// error, not a query that plans and then fails partway through a scan
	// with a runtime carrier-mismatch message.
	switch values.DiagnoseScalarFunctionArguments(name, args) {
	case values.ScalarFunctionArgumentsIncompatible:
		return nil, api.NewError(api.ErrCodeCannotConvertType,
			"A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable.")
	case values.ScalarFunctionArgumentsNoOperator:
		return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction,
			"The function is not defined for the given argument types")
	}
	switch name {
	case "COALESCE", "GREATEST", "LEAST":
		args = promoteVariadicArguments(args, typ)
	}
	switch name {
	case "COALESCE", "GREATEST", "LEAST", "IFNULL":
		args = promoteTemporalBranches(args, typ)
	}
	return values.NewScalarFunctionValue(name, typ, args...), nil
}

// walkScalarFunctionArgs walks a scalar call's arguments through the standard
// dispatch, flattening one-field records.
func (r *Resolver) walkScalarFunctionArgs(s *antlrgen.ScalarFunctionCallContext, name string) ([]values.Value, error) {
	args := []values.Value{}
	if fa := s.FunctionArgs(); fa != nil {
		fac, ok := fa.(*antlrgen.FunctionArgsContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("FunctionArgs ctx %T", fa)}
		}
		for _, arg := range fac.AllFunctionArg() {
			argCtx, ok := arg.(*antlrgen.FunctionArgContext)
			if !ok {
				return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("FunctionArg ctx %T", arg)}
			}
			if argCtx.Expression() == nil {
				return nil, &UnsupportedExpressionShapeError{Shape: "FunctionArg without Expression"}
			}
			// A function argument is a value position: a comparison folds.
			v, err := r.walkExpressionInner(argCtx.Expression(), posOperand)
			if err != nil {
				// The function is the better explanation when this walker
				// cannot shape an argument AND the planner has no catalogue
				// entry for the call anyway. Java resolves the NAME first and
				// answers "Unsupported operator IF" without ever typing the
				// arguments; reporting the argument shape instead loses the
				// name entirely, because the call then resolves to nothing and
				// the only thing left downstream is a projection slot with no
				// value. Reached by `IF(price > 50, …)`, whose first argument
				// is a bare comparison in scalar position.
				if unsupportedScalarFunctionRejection(name) != nil {
					return nil, unsupportedScalarFunctionRejection(name)
				}
				return nil, err
			}
			// A named scalar call is a function call like any other, so its
			// arguments flatten too — `UPPER((name))` is UPPER of the string,
			// not of a one-field record (ExpressionVisitor.java:392/:401 go
			// through the same resolveFunction default).
			flat, err := functions.FlattenRecordWithOneField(v)
			if err != nil {
				return nil, err
			}
			args = append(args, flat)
		}
	}
	return args, nil
}

// walkBitmapBucketFunction resolves the unary bitmap bucketing functions as the
// binary built-in with the default entry size appended.
func (r *Resolver) walkBitmapBucketFunction(name string, args []values.Value) (values.Value, error) {
	if len(args) != 1 {
		return nil, &UnsupportedExpressionShapeError{
			Shape: fmt.Sprintf("%s requires exactly 1 argument, got %d", name, len(args)),
		}
	}
	// Java appends `new LiteralValue<>(BITMAP_DEFAULT_ENTRY_SIZE)` with an
	// int constant (SemanticAnalyzer.java:106,1115), so the entry size is
	// INT-typed. The index key expression stores it as int_value; a LONG
	// type here made Go store long_value, which Java cannot plan over.
	args = append(args, &values.ConstantValue{Value: int64(10000), Typ: values.NullableInt})
	// They are ArithmeticValues in Java (ArithmeticValue.java:375-377),
	// encapsulated like the arithmetic operators: the lane follows the
	// argument's type (INT over an INT, LONG over a LONG) and a type with
	// no lane is refused.
	op := values.OpBitmapBucketOffset
	if name == "BITMAP_BIT_POSITION" {
		op = values.OpBitmapBitPosition
	}
	return r.ResolveArithmetic(op, args[0], args[1])
}

// promoteVariadicArguments is VariadicFunctionValue.encapsulate's promotion of
// each argument to the common type with its own nullability
// (VariadicFunctionValue.java:263-268, PromoteValue.inject): an INT beside a
// DOUBLE evaluates as a DOUBLE, and for a record or record-array common type
// fields bind by position, so the result carries the common type's names
// whichever argument it came from. A NULL-typed argument is left as it is:
// Java retypes it in place (canResultInType), and it is NULL either way.
func promoteVariadicArguments(args []values.Value, common values.Type) []values.Value {
	out := make([]values.Value, len(args))
	for i, arg := range args {
		out[i] = arg
		argType := arg.Type()
		if argType == nil || values.IsNull(argType) || argType.Code() == values.TypeCodeUnknown {
			continue
		}
		target := values.WithNullability(common, argType.IsNullable())
		if needed, ok := values.IsPromotionNeeded(arg.Type(), target); !ok || !needed {
			continue
		}
		if promoted, err := values.NewPromoteValueChecked(arg, target); err == nil {
			out[i] = promoted
		}
	}
	return out
}

// IsBareNameBuiltin reports a built-in parsed through a bare scalar-call name.
func IsBareNameBuiltin(name string) bool {
	_, text := textFunctionType(unicode15.ToUpperString(name))
	return text || unicode15.EqualFold(name, "CARDINALITY")
}

// distanceOperatorForFunc maps a SQL distance-function name to its
// DistanceOperator. Returns (_, false) for non-distance functions.
func distanceOperatorForFunc(name string) (values.DistanceOperator, bool) {
	switch name {
	case "EUCLIDEAN_DISTANCE":
		return values.DistanceEuclidean, true
	case "EUCLIDEAN_SQUARE_DISTANCE":
		return values.DistanceEuclideanSquare, true
	case "COSINE_DISTANCE":
		return values.DistanceCosine, true
	case "DOT_PRODUCT_DISTANCE":
		return values.DistanceDotProduct, true
	default:
		return 0, false
	}
}

// primitiveTypeToValueType maps the PrimitiveType terminal to a
// values.Type, retaining VECTOR precision and dimensions.
func primitiveTypeToValueType(pt antlrgen.IPrimitiveTypeContext) (values.Type, bool) {
	ptc, ok := pt.(*antlrgen.PrimitiveTypeContext)
	if !ok {
		return values.TypeUnknown, false
	}
	switch {
	case ptc.VectorType() != nil:
		vt := ptc.VectorType().(*antlrgen.VectorTypeContext)
		dims, err := strconv.Atoi(vt.GetDimensions().GetText())
		if err != nil {
			return values.TypeUnknown, false
		}
		precision := 64
		elem := vt.GetElementType().(*antlrgen.VectorElementTypeContext)
		if elem.HALF() != nil {
			precision = 16
		} else if elem.FLOAT() != nil {
			precision = 32
		}
		return values.NewVectorType(true, precision, dims), true
	case ptc.INTEGER() != nil:
		return values.NullableInt, true
	case ptc.BIGINT() != nil:
		return values.NullableLong, true
	case ptc.STRING() != nil:
		return values.TypeString, true
	case ptc.BOOLEAN() != nil:
		return values.TypeBool, true
	case ptc.FLOAT() != nil:
		// FLOAT is binary32 and DOUBLE is binary64 — they are NOT the same CAST
		// target. Mapping both here to one DOUBLE-coded type made
		// `CAST(x AS FLOAT)` a no-op that never rounded, so it matched DOUBLE
		// rows the rounded value differs from and missed the FLOAT rows it
		// equals. CastValue's FLOAT arm does the binary32 rounding; it can only
		// run if the target actually says FLOAT.
		return values.NullableFloat, true
	case ptc.DOUBLE() != nil:
		return values.NullableDouble, true
	case ptc.DATE() != nil:
		return values.NullableDate, true
	case ptc.TIMESTAMP() != nil:
		return values.NullableTimestamp, true
	case ptc.UUID() != nil:
		// Java CastValue.STRING_TO_UUID (CastValue.java:249) — CAST('…' AS
		// UUID) is a supported comparand form (uuid-non-prepared.yamsql).
		return values.NullableUuid, true
	case ptc.BYTES() != nil:
		// Java defines NO cast operators to BYTES (CastValue.java's
		// castOperatorMap) — only the identity cast is legal. Expressing
		// the target here lets ResolveCast's plan-time pair gate reject
		// e.g. STRING→BYTES with its own 22F3H instead of the walk
		// failing as an unsupported shape and dying later as an opaque
		// 0AF00 "could not plan query".
		return values.NullableBytes, true
	}
	return values.TypeUnknown, false
}

// ArrayAggOptions reads ARRAY_AGG's null treatment (default RESPECT) and
// in-call LIMIT, a literal in [0, Integer.MAX_VALUE].
func ArrayAggOptions(awf *antlrgen.AggregateWindowedFunctionContext) (ignoreNulls bool, limit int, err error) {
	limit = values.ArrayAggNoLimit
	if nt, ok := awf.NullTreatmentClause().(*antlrgen.NullTreatmentClauseContext); ok && nt != nil {
		ignoreNulls = nt.IGNORE() != nil
	}
	if lc, ok := awf.AggregateLimitClause().(*antlrgen.AggregateLimitClauseContext); ok && lc != nil {
		if limit, err = arrayAggLimit(lc.GetLimit().GetText()); err != nil {
			return false, 0, err
		}
	}
	return ignoreNulls, limit, nil
}

// arrayAggLimit reads the in-call LIMIT of ARRAY_AGG from the text of its
// literal.
func arrayAggLimit(text string) (int, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt32 {
		return 0, api.NewError(api.ErrCodeInvalidParameter, "the LIMIT of an aggregate must be a non-negative integer")
	}
	return int(n), nil
}

// aggregateFunctionName reads which terminal is present on the
// AggregateWindowedFunction context and returns the canonical
// UPPER-case name.
func aggregateFunctionName(awf *antlrgen.AggregateWindowedFunctionContext) (string, bool) {
	switch {
	case awf.COUNT() != nil:
		return "COUNT", true
	case awf.SUM() != nil:
		return "SUM", true
	case awf.MIN() != nil:
		return "MIN", true
	case awf.MAX() != nil:
		return "MAX", true
	case awf.AVG() != nil:
		return "AVG", true
	}
	return "", false
}
