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
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// arrayAggValue is the ARRAY_AGG value over a walked argument; the argument's
// type must be known.
func arrayAggValue(arg values.Value, ignoreNulls bool, limit int) (values.Value, error) {
	if t := arg.Type(); t == nil || t.Code() == values.TypeCodeUnknown || t.Code() == values.TypeCodeNull {
		return nil, api.NewError(api.ErrCodeUnknownType, "Cannot resolve the argument type of ARRAY_AGG()")
	}
	return values.NewArrayAggValue(arg, ignoreNulls, limit), nil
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

// ArrayAggLimit reads the in-call LIMIT of ARRAY_AGG from the text of its
// literal.
func ArrayAggLimit(text string) (int, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt32 {
		return 0, api.NewError(api.ErrCodeInvalidParameter, "the LIMIT of an aggregate must be a non-negative integer")
	}
	return int(n), nil
}
