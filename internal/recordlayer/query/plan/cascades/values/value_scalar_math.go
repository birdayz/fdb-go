// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"math"
	"strings"
	"time"
)

// datePartFromTime extracts an integer date-part from a time.Time value.
// DAYOFWEEK uses MySQL convention: Sunday=1 .. Saturday=7.
func datePartFromTime(name string, t time.Time) int64 {
	switch name {
	case "YEAR":
		return int64(t.Year())
	case "MONTH":
		return int64(t.Month())
	case "DAY", "DAYOFMONTH":
		return int64(t.Day())
	case "HOUR":
		return int64(t.Hour())
	case "MINUTE":
		return int64(t.Minute())
	case "SECOND":
		return int64(t.Second())
	case "DAYOFWEEK":
		return int64(t.Weekday()) + 1
	case "DAYOFYEAR":
		return int64(t.YearDay())
	}
	return 0
}

// compareScalar returns -1 / 0 / 1 for a < b / a == b / a > b under the
// package's numeric/string/bool comparison rules. Returns ok=false on
// cross-type pairs it can't compare (the runtime reports the
// CANNOT_CONVERT_TYPE error per Java alignment).
func compareScalar(a, b any) (int, bool) {
	switch av := a.(type) {
	case int64:
		switch bv := b.(type) {
		case int64:
			switch {
			case av < bv:
				return -1, true
			case av > bv:
				return 1, true
			}
			return 0, true
		case float64:
			af := float64(av)
			switch {
			case af < bv:
				return -1, true
			case af > bv:
				return 1, true
			}
			return 0, true
		}
	case float64:
		switch bv := b.(type) {
		case int64:
			bf := float64(bv)
			switch {
			case av < bf:
				return -1, true
			case av > bf:
				return 1, true
			}
			return 0, true
		case float64:
			switch {
			case av < bv:
				return -1, true
			case av > bv:
				return 1, true
			}
			return 0, true
		}
	case string:
		bv, ok := b.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(av, bv), true
	case bool:
		bv, ok := b.(bool)
		if !ok {
			return 0, false
		}
		switch {
		case !av && bv:
			return -1, true
		case av && !bv:
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// roundInt64DecimalPlaces rounds an integer at a negative decimal precision
// without converting through float64. Ties round away from zero, matching the
// exact-numeric SQL/MySQL ROUND contract. ok=false means the rounded magnitude
// no longer fits int64.
func roundInt64DecimalPlaces(value, decimals int64) (int64, bool) {
	if decimals >= 0 || value == 0 {
		return value, true
	}
	if decimals < -19 {
		return 0, true
	}

	places := -decimals // safe after the -19 bound above
	factor := uint64(1)
	for range places {
		factor *= 10
	}

	negative := value < 0
	magnitude := uint64(value)
	if negative {
		magnitude = -magnitude
	}
	quotient, remainder := magnitude/factor, magnitude%factor
	if remainder >= factor/2 {
		quotient++
	}
	roundedMagnitude := quotient * factor
	if negative {
		const minInt64Magnitude = uint64(1) << 63
		if roundedMagnitude > minInt64Magnitude {
			return 0, false
		}
		if roundedMagnitude == minInt64Magnitude {
			return math.MinInt64, true
		}
		return -int64(roundedMagnitude), true
	}
	if roundedMagnitude > math.MaxInt64 {
		return 0, false
	}
	return int64(roundedMagnitude), true
}

// roundFloat64DecimalPlaces applies MySQL's supported precision window and
// avoids turning a finite value into NaN/Inf solely because the temporary
// decimal scaling overflowed. A scale finer than the value's representable ULP
// is an identity at float64 precision.
func roundFloat64DecimalPlaces(value float64, decimals int64) float64 {
	const maxDecimalPlaces int64 = 30
	if decimals > maxDecimalPlaces {
		decimals = maxDecimalPlaces
	} else if decimals < -maxDecimalPlaces {
		decimals = -maxDecimalPlaces
	}

	if decimals > 0 {
		factor := math.Pow10(int(decimals))
		scaled := value * factor
		if math.IsInf(scaled, 0) && !math.IsInf(value, 0) {
			return value
		}
		return math.Round(scaled) / factor
	}

	factor := math.Pow10(int(-decimals))
	rounded := math.Round(value/factor) * factor
	if math.IsInf(rounded, 0) && !math.IsInf(value, 0) {
		return value
	}
	return rounded
}

// floorDivInt64 matches Java's Math.floorDiv: the largest int64 less than or
// equal to the algebraic quotient (truncating division adjusted toward
// negative infinity when the signs differ and there is a remainder).
func floorDivInt64(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// scalarFnInt64Arg coerces a numeric scalar-fn argument to int64.
// Float coercion only succeeds for whole-valued floats — non-integer
// floats decline so the fold path returns nil and the runtime
// evaluator (which can surface 22018 INVALID_CHARACTER_VALUE) handles
// the conversion error.
func scalarFnInt64Arg(v any) (int64, bool) {
	if i, ok := ToInt64(v); ok {
		return i, true
	}
	if f, _, ok := ToFloat64(v); ok && f == math.Trunc(f) && float64FitsInt64(f) {
		return int64(f), true
	}
	return 0, false
}

// twoPow63 is 2^63 — the smallest float64 strictly greater than math.MaxInt64.
// math.MaxInt64 (2^63-1) has no exact float64 representation and rounds UP to
// this value, so it cannot be used as an inclusive upper bound in a float guard.
const twoPow63 = 9223372036854775808.0

// float64FitsInt64 reports whether a float64 is safely convertible to int64
// (i.e. int64(f) does not overflow). The upper bound is EXCLUSIVE at 2^63: a
// `f <= math.MaxInt64` guard rounds the constant up to 2^63 and wrongly admits
// 2^63 itself, which overflows int64 (RFC-087). The lower bound
// math.MinInt64 (-2^63) IS exactly representable as float64, so it is inclusive.
func float64FitsInt64(f float64) bool {
	return f >= math.MinInt64 && f < twoPow63
}

// nullifEqual is the equality test used by NULLIF's plan-time fold. It handles
// int/float promotion while staying conservative on mixed-type comparisons
// the Type hierarchy cannot model.
func nullifEqual(a, b any) bool {
	switch av := a.(type) {
	case int64:
		switch bv := b.(type) {
		case int64:
			return av == bv
		case float64:
			return float64(av) == bv
		}
	case float64:
		switch bv := b.(type) {
		case int64:
			return av == float64(bv)
		case float64:
			return av == bv
		}
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	}
	return false
}
