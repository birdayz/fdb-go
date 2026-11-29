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
	"strings"
	"time"
	"unicode/utf8"

	"fdb.dev/internal/unicode15"
)

// evalScalarFunction dispatches catalogued scalar operators, including the
// internal IF/NULLIF forms that are deliberately excluded from Cascades SQL
// admission. NULL argument propagates to NULL result (SQL standard), returned
// as (nil, nil). Genuine decline edges — unknown function, wrong arity, a
// non-coercible arg type, or an out-of-domain math input that SQL degrades to
// NULL — also return (nil, nil): the value becomes SQL NULL rather than
// erroring. The data-dependent error edges return a typed error so the
// executor maps it to a SQLSTATE:
//
//   - ABS(MinInt64)             → *ArithmeticOverflowError       (22003)
//   - integral MOD(x, 0)        → *ArithmeticDivisionByZeroError (22012)
//   - SQRT(negative)            → *InvalidArgumentError          (22023)
//   - GREATEST/LEAST mixed type → *ScalarTypeMismatchError       (22000)
//
// (nil, nil) is SQL NULL; (nil, err) is a runtime error — the two are now
// unambiguous, which is the whole point of the error channel.
func evalScalarFunction(name string, args []any) (any, error) {
	definition, ok := scalarFunctionDefinitionFor(name)
	if !ok {
		return nil, nil
	}

	switch definition.operator {
	case scalarFunctionUpper:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return unicode15.ToUpperString(s), nil
	case scalarFunctionLower:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return unicode15.ToLowerString(s), nil
	case scalarFunctionLength:
		// Rune count. Go accepts []byte for symmetry with OCTET_LENGTH
		// (byte count there, rune count here).
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		switch v := args[0].(type) {
		case string:
			return int64(utf8.RuneCountInString(v)), nil
		case []byte:
			return int64(utf8.RuneCount(v)), nil
		}
		return nil, nil
	case scalarFunctionOctetLength:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		switch v := args[0].(type) {
		case string:
			return int64(len(v)), nil
		case []byte:
			return int64(len(v)), nil
		}
		return nil, nil
	case scalarFunctionAbs:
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
	case scalarFunctionFloor, scalarFunctionCeil, scalarFunctionRound:
		if len(args) < 1 || args[0] == nil {
			return nil, nil
		}
		if definition.operator == scalarFunctionRound {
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
			if definition.operator != scalarFunctionRound || decimals >= 0 {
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
		switch definition.operator {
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
	case scalarFunctionPi:
		// Zero-argument constant.
		if len(args) != 0 {
			return nil, nil
		}
		return math.Pi, nil
	case scalarFunctionSqrt:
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
	case scalarFunctionPower:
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
	case scalarFunctionCoalesce:
		// First non-nil argument wins; all nil → nil. Empty argument
		// list also folds to nil so a degenerate `COALESCE()` doesn't
		// error at plan time (the parser rejects zero-arg COALESCE
		// anyway, so this is just a defensive default).
		for _, a := range args {
			if a != nil {
				return a, nil
			}
		}
		return nil, nil
	case scalarFunctionNullIf:
		// NULLIF(a, b) → NULL when a == b; otherwise a. Compare via
		// nullifEqual so int/float values compare after numeric promotion.
		if len(args) != 2 {
			return nil, nil
		}
		if args[0] == nil {
			return nil, nil
		}
		if args[1] != nil && nullifEqual(args[0], args[1]) {
			return nil, nil
		}
		return args[0], nil
	case scalarFunctionTrim:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return strings.TrimSpace(s), nil
	case scalarFunctionLTrim:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return strings.TrimLeft(s, " \t\n\r"), nil
	case scalarFunctionRTrim:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return strings.TrimRight(s, " \t\n\r"), nil
	case scalarFunctionConcat:
		// Postgres CONCAT semantics — NULL skips, doesn't poison (unlike
		// MySQL CONCAT, which returns NULL if any arg is NULL).
		// Pinned by trim_concat.yaml.
		var b strings.Builder
		for _, a := range args {
			if a == nil {
				continue
			}
			b.WriteString(scalarArgString(a))
		}
		return b.String(), nil
	case scalarFunctionConcatWS:
		// CONCAT With Separator — MySQL semantics: first arg is the
		// separator (NULL → result is NULL); remaining args are
		// concatenated with the separator between non-NULL values.
		// NULL elements are skipped.
		if len(args) < 1 || args[0] == nil {
			return nil, nil
		}
		sep, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		var b strings.Builder
		first := true
		for _, a := range args[1:] {
			if a == nil {
				continue
			}
			if !first {
				b.WriteString(sep)
			}
			b.WriteString(scalarArgString(a))
			first = false
		}
		return b.String(), nil
	case scalarFunctionSubstring:
		// SUBSTRING(s, pos[, len]) — 1-based position per SQL standard.
		// pos < 1 normalises to 1.
		if len(args) < 2 || args[0] == nil || args[1] == nil {
			return nil, nil
		}
		s := scalarArgString(args[0])
		pos, ok := scalarFnInt64Arg(args[1])
		if !ok {
			return nil, nil
		}
		if pos < 1 {
			pos = 1
		}
		runes := []rune(s)
		start := int(pos) - 1
		if start >= len(runes) {
			return "", nil
		}
		if len(args) >= 3 {
			if args[2] == nil {
				return nil, nil
			}
			n, ok := scalarFnInt64Arg(args[2])
			if !ok {
				return nil, nil
			}
			end := start + int(n)
			if end > len(runes) {
				end = len(runes)
			}
			if end < start {
				return "", nil
			}
			return string(runes[start:end]), nil
		}
		return string(runes[start:]), nil
	case scalarFunctionReplace:
		// REPLACE(s, from, to). NULL `to` is treated as empty.
		// Non-string args coerce via fmt.Sprintf("%v", v).
		if len(args) != 3 || args[0] == nil || args[1] == nil {
			return nil, nil
		}
		toStr := ""
		if args[2] != nil {
			toStr = scalarArgString(args[2])
		}
		return strings.ReplaceAll(scalarArgString(args[0]), scalarArgString(args[1]), toStr), nil
	case scalarFunctionSign:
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
	case scalarFunctionMod:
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
	case scalarFunctionIfNull:
		// IFNULL(a, b) — `a` if non-null, else `b`. 2-arg COALESCE alias
		// (MySQL/SQLite spelling).
		if len(args) != 2 {
			return nil, nil
		}
		if args[0] != nil {
			return args[0], nil
		}
		return args[1], nil
	case scalarFunctionIf:
		// IF(cond, then, else) — evaluates condition first; returns
		// `then` if truthy, `else` otherwise. Truthy: non-zero numeric,
		// non-empty string, true bool.
		if len(args) != 3 {
			return nil, nil
		}
		if branch, ok := scalarIfBranch(args[0]); ok {
			return args[branch], nil
		}
		// Unsupported condition type — decline so runtime can error.
		return nil, nil
	case scalarFunctionGreatest, scalarFunctionLeast:
		// GREATEST/LEAST — Java conformance: any NULL arg → NULL result
		// (Postgres skips, Oracle and Java propagate). Cross-type comparisons
		// error with 22000 CANNOT_CONVERT_TYPE.
		if len(args) == 0 {
			return nil, nil
		}
		isGreatest := definition.operator == scalarFunctionGreatest
		best := args[0]
		if best == nil {
			return nil, nil
		}
		for _, a := range args[1:] {
			if a == nil {
				return nil, nil
			}
			cmp, ok := compareScalar(best, a)
			if !ok {
				return nil, &ScalarTypeMismatchError{
					Message: fmt.Sprintf("incompatible types for %s: %T vs %T", name, best, a),
				}
			}
			if (isGreatest && cmp < 0) || (!isGreatest && cmp > 0) {
				best = a
			}
		}
		return best, nil
	case scalarFunctionExp:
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
	case scalarFunctionLn:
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
	case scalarFunctionLog:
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
	case scalarFunctionReverse:
		// String reverse — rune-aware so multibyte UTF-8 stays valid.
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s := scalarArgString(args[0])
		runes := []rune(s)
		for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
			runes[i], runes[j] = runes[j], runes[i]
		}
		return string(runes), nil
	case scalarFunctionPosition:
		// POSITION(substr, str) — 1-based rune index of first match,
		// 0 if not found (not the `POSITION(substr IN str)` SQL-standard
		// grammar shape).
		if len(args) != 2 || args[0] == nil || args[1] == nil {
			return nil, nil
		}
		needle := scalarArgString(args[0])
		haystack := scalarArgString(args[1])
		byteIdx := strings.Index(haystack, needle)
		if byteIdx < 0 {
			return int64(0), nil
		}
		return int64(utf8.RuneCountInString(haystack[:byteIdx]) + 1), nil
	case scalarFunctionLeft:
		// LEFT(str, n) — first n runes; whole string if n ≥ length.
		if len(args) != 2 || args[0] == nil || args[1] == nil {
			return nil, nil
		}
		s := scalarArgString(args[0])
		n, ok := scalarFnInt64Arg(args[1])
		if !ok {
			return nil, nil
		}
		if n < 0 {
			n = 0
		}
		runes := []rune(s)
		if int(n) >= len(runes) {
			return s, nil
		}
		return string(runes[:n]), nil
	case scalarFunctionRight:
		// RIGHT(str, n) — last n runes; whole string if n ≥ length.
		if len(args) != 2 || args[0] == nil || args[1] == nil {
			return nil, nil
		}
		s := scalarArgString(args[0])
		n, ok := scalarFnInt64Arg(args[1])
		if !ok {
			return nil, nil
		}
		if n < 0 {
			n = 0
		}
		runes := []rune(s)
		if int(n) >= len(runes) {
			return s, nil
		}
		return string(runes[len(runes)-int(n):]), nil
	case scalarFunctionDatePart:
		if len(args) != 1 || args[0] == nil {
			return nil, nil
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		// The texts a CAST reads, and a time of day for HOUR/MINUTE/SECOND.
		t, err := ParseTemporalText(s)
		if err != nil {
			if tod, todErr := time.Parse("15:04:05", strings.TrimSpace(s)); todErr == nil {
				t, err = tod, nil
			}
		}
		if err != nil {
			// A non-NULL string that parses as NO supported date/time
			// layout is DATA-DEPENDENT garbage input — a typed 22023,
			// like SQRT(negative), never a silent NULL. The NULL-degrade
			// contract covers TYPE declines (non-string, wrong arity),
			// not malformed data: folding a typo to NULL silently
			// corrupts an INSERT.
			return nil, &InvalidArgumentError{Message: fmt.Sprintf("cannot extract %s from %q: not a date/time value", name, s)}
		}
		return datePartFromTime(name, t.UTC()), nil
		// CURRENT_TIMESTAMP / CURRENT_DATE / CURRENT_TIME / LOCALTIME
		// live in evalScalarFunctionCtx — they need the evalCtx's
		// StatementClock; a single authority so the strict path can
		// never fork the timestamp semantics.
	}
	return nil, nil
}
