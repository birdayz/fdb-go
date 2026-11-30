// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"math"
)

func evalScalarAbs(_ string, args []any) (any, error) {
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	switch n := args[0].(type) {
	case int64:
		// MinInt64 abs overflows (two's-complement: -MinInt64 wraps
		// back to MinInt64). Surface 22003 NUMERIC_VALUE_OUT_OF_RANGE.
		if n == math.MinInt64 {
			return nil, &ArithmeticOverflowError{}
		}
		if n < 0 {
			return -n, nil
		}
		return n, nil
	case float64:
		return math.Abs(n), nil
	}
	return nil, nil
}

func evalScalarFloor(_ string, args []any) (any, error) {
	return evalScalarRounding(scalarFunctionFloor, args)
}

func evalScalarCeil(_ string, args []any) (any, error) {
	return evalScalarRounding(scalarFunctionCeil, args)
}

func evalScalarRound(_ string, args []any) (any, error) {
	return evalScalarRounding(scalarFunctionRound, args)
}

// evalScalarRounding is the shared FLOOR / CEIL / ROUND body; operator selects
// among them.
func evalScalarRounding(operator scalarFunctionOperator, args []any) (any, error) {
	if len(args) < 1 || args[0] == nil {
		return nil, nil
	}
	if operator == scalarFunctionRound {
		if len(args) > 2 {
			return nil, nil
		}
	} else if len(args) != 1 {
		return nil, nil
	}
	decimals := int64(0)
	if len(args) == 2 {
		if args[1] == nil {
			return nil, nil
		}
		d, ok := scalarFnInt64Arg(args[1])
		if !ok {
			return nil, nil
		}
		decimals = d
	}
	var f float64
	switch n := args[0].(type) {
	case int64:
		if operator != scalarFunctionRound || decimals >= 0 {
			// FLOOR, CEIL, and non-negative-precision ROUND are identities
			// on integers.
			return n, nil
		}
		rounded, ok := roundInt64DecimalPlaces(n, decimals)
		if !ok {
			return nil, &ArithmeticOverflowError{}
		}
		return rounded, nil
	case float64:
		f = n
	default:
		return nil, nil
	}
	var result float64
	switch operator {
	case scalarFunctionFloor:
		result = math.Floor(f)
	case scalarFunctionCeil:
		result = math.Ceil(f)
	case scalarFunctionRound:
		if decimals == 0 {
			result = math.Round(f)
		} else {
			result = roundFloat64DecimalPlaces(f, decimals)
		}
	}
	// Keep floating inputs floating: an integer carrier would erase -0
	// before declared-type coercion or constant folding can preserve it.
	return result, nil
}

func evalScalarPi(_ string, args []any) (any, error) {
	// Zero-argument constant.
	if len(args) != 0 {
		return nil, nil
	}
	return math.Pi, nil
}

func evalScalarSqrt(_ string, args []any) (any, error) {
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	f, _, ok := ToFloat64(args[0])
	if !ok {
		return nil, nil
	}
	if f < 0 {
		// SQL §6.27: SQRT of a negative argument raises 22023
		// INVALID_PARAMETER_VALUE.
		return nil, &InvalidArgumentError{
			Message: fmt.Sprintf("SQRT of negative number: %v", f),
		}
	}
	return math.Sqrt(f), nil
}

func evalScalarPower(_ string, args []any) (any, error) {
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	base, _, bok := ToFloat64(args[0])
	exp, _, eok := ToFloat64(args[1])
	if !bok || !eok {
		return nil, nil
	}
	result := math.Pow(base, exp)
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return nil, nil
	}
	return result, nil
}

func evalScalarSign(_ string, args []any) (any, error) {
	// SIGN(numeric) — -1 / 0 / 1 in the input's numeric type.
	// Non-numeric input declines so the runtime evaluator surfaces 22018.
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	switch n := args[0].(type) {
	case int64:
		switch {
		case n > 0:
			return int64(1), nil
		case n < 0:
			return int64(-1), nil
		}
		return int64(0), nil
	case float64:
		switch {
		case n > 0:
			return float64(1), nil
		case n < 0:
			return float64(-1), nil
		}
		return float64(0), nil
	}
	return nil, nil
}

func evalScalarMod(_ string, args []any) (any, error) {
	// MOD() is a Go function spelling for the infix remainder operator.
	// Keep the scalar API's argument admission, but share arithmetic
	// evaluation so zero divisors raise 22012 only in the integral lane.
	if len(args) != 2 || args[0] == nil || args[1] == nil {
		return nil, nil
	}
	ai, aIsInt := toInt64ForArith(args[0])
	bi, bIsInt := toInt64ForArith(args[1])
	op := ArithmeticValue{Op: OpMod}
	if aIsInt && bIsInt {
		return op.evaluateOperands(ai, bi)
	}
	af, _, aok := ToFloat64(args[0])
	bf, _, bok := ToFloat64(args[1])
	if !aok || !bok {
		return nil, nil
	}
	return op.evaluateOperands(af, bf)
}

func evalScalarExp(_ string, args []any) (any, error) {
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	f, _, ok := ToFloat64(args[0])
	if !ok {
		return nil, nil
	}
	result := math.Exp(f)
	// Overflow (e.g. EXP(1000) → +Inf) and NaN degrade to SQL NULL,
	// matching the POWER/SQRT out-of-domain convention above.
	if math.IsInf(result, 0) || math.IsNaN(result) {
		return nil, nil
	}
	return result, nil
}

func evalScalarLn(_ string, args []any) (any, error) {
	// Natural log. Domain: x > 0. Out-of-domain (≤ 0) declines to
	// SQL NULL; SQRT<0 is the typed-error math-domain edge.
	if len(args) != 1 || args[0] == nil {
		return nil, nil
	}
	f, _, ok := ToFloat64(args[0])
	if !ok || f <= 0 {
		return nil, nil
	}
	return math.Log(f), nil
}

func evalScalarLog(_ string, args []any) (any, error) {
	// 1-arg LOG(x) = log10(x). 2-arg LOG(base, x) = ln(x)/ln(base).
	// Out-of-domain inputs decline to SQL NULL.
	switch len(args) {
	case 1:
		if args[0] == nil {
			return nil, nil
		}
		f, _, ok := ToFloat64(args[0])
		if !ok || f <= 0 {
			return nil, nil
		}
		return math.Log10(f), nil
	case 2:
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}
		base, _, baseOK := ToFloat64(args[0])
		x, _, xOK := ToFloat64(args[1])
		if !baseOK || !xOK || base <= 0 || base == 1 || x <= 0 {
			return nil, nil
		}
		return math.Log(x) / math.Log(base), nil
	}
	return nil, nil
}
