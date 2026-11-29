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
	"strconv"
	"strings"

	"github.com/google/uuid"

	"fdb.dev/internal/recordlayer/javanum"
	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/internal/unicode15"
)

// CastValue converts a child Value's result to a target Type.
// Go handles the trivial conversions our existing corpus needs:
// int ↔ string (via strconv-free formatting), bool ↔
// int (false=0, true=1). Unknown conversions return nil (UNKNOWN) —
// extend the Evaluate switch when a corpus query needs a new pair.
type CastValue struct {
	Child  Value
	Target Type
}

// NewCastValue constructs a CastValue.
func NewCastValue(child Value, target Type) *CastValue {
	return &CastValue{Child: child, Target: target}
}

func (c *CastValue) Children() []Value { return []Value{c.Child} }
func (c *CastValue) Name() string      { return "cast" }

// Type is the target, NULL only when the operand can be (Java's CastValue);
// an untyped operand's type says nothing, so its cast stays nullable.
func (c *CastValue) Type() Type {
	if c.Target == nil {
		return UnknownType
	}
	st := c.Child.Type()
	nullable := st == nil || st.Code() == TypeCodeUnknown || st.Code() == TypeCodeNull || st.IsNullable()
	return WithNullability(c.Target, nullable)
}

// trimJavaWhitespace strips leading/trailing characters the way Java's
// String.trim() does — ONLY code points <= U+0020 — not the full Unicode
// whitespace set strings.TrimSpace removes. Numeric CAST(string AS
// INT/LONG/DOUBLE) delegates to Integer/Long/Double.parseXxx(s.trim()) in Java
// (CastValue.java:187,195,211), so e.g. CAST(NBSP+"5" AS INT) must THROW (NBSP,
// U+00A0, is not stripped) rather than yield 5 as strings.TrimSpace would.
func trimJavaWhitespace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// javaMathRound mirrors Math.round(double): nearest integer, ties toward
// positive infinity, with saturation at signed-64 bounds. The integer result
// must not travel through float64: Long.MAX_VALUE would round up to 2^63.
func javaMathRound(a float64) int64 {
	// Integer bit-ops on the IEEE-754 representation, exactly as Java does —
	// floor(a+0.5) can't be patched up in float (the correcting subtraction
	// rounds too).
	const (
		significandWidth = 53
		expBias          = 1023
		expBitMask       = int64(0x7FF0000000000000)
		signifBitMask    = int64(0x000FFFFFFFFFFFFF)
	)
	longBits := int64(math.Float64bits(a))
	biasedExp := (longBits & expBitMask) >> (significandWidth - 1)
	shift := (significandWidth - 2 + expBias) - biasedExp
	if (shift & -64) == 0 { // 0 <= shift < 64
		r := (longBits & signifBitMask) | (signifBitMask + 1)
		if longBits < 0 {
			r = -r
		}
		return ((r >> uint(shift)) + 1) >> 1
	}
	// Java's fallback is a saturating floating-to-long conversion. The upper
	// comparison is inclusive: float64(MaxInt64) is exactly 2^63.
	if a >= 0x1p63 {
		return math.MaxInt64
	}
	if a <= -0x1p63 {
		return math.MinInt64
	}
	if math.IsNaN(a) {
		return 0
	}
	return int64(a)
}

func javaMathRoundFloat(a float32) int64 {
	// Widening binary32 to binary64 is exact, so nearest-integer rounding is
	// unchanged. Math.round(float) saturates to int, not long.
	rounded := javaMathRound(float64(a))
	return min(max(rounded, math.MinInt32), math.MaxInt32)
}

func castFloatingToInteger(v float64, source, target TypeCode) (any, error) {
	if source == TypeCodeFloat {
		v = float64(float32(v))
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast NaN or Infinite to %v", target)}
	}
	if source == TypeCodeFloat {
		// Java FLOAT_TO_LONG boxes Math.round(float)'s int as Integer, which
		// cannot populate a LONG result record (RFC-256). Preserve the numeric
		// operation while using the declared SQL target's canonical Go carrier.
		return javaMathRoundFloat(float32(v)), nil
	}
	rounded := javaMathRound(v)
	if target == TypeCodeInt {
		return int64(int32(rounded)), nil
	}
	return rounded, nil
}

// CastEvaluated applies CAST to a value whose declared SQL source type is known.
// A float64 carrier alone cannot distinguish FLOAT from DOUBLE. This shares the
// scalar/array conversion used by CastValue without constructing a child Value.
func CastEvaluated(v any, source, target Type) (any, error) {
	return (&CastValue{Target: target}).castEvaluated(v, source)
}

func (c *CastValue) Evaluate(evalCtx any) (any, error) {
	v, err := c.Child.Evaluate(evalCtx)
	if err != nil {
		return nil, err
	}
	return c.castEvaluated(v, c.Child.Type())
}

// castEvaluated applies the cast to an already-evaluated runtime value. The
// array arm re-enters it per element with the declared source element type: an
// element is ALREADY the evaluated value, so it needs neither a throwaway Value
// node nor an eval context, but its Go carrier alone cannot distinguish
// FLOAT/DOUBLE or INT/LONG.
func (c *CastValue) castEvaluated(v any, source Type) (any, error) {
	if source != nil && source.Code() != TypeCodeUnknown && c.Target != nil && !CastTypesDefined(source, c.Target) {
		return nil, &InvalidCastError{Message: fmt.Sprintf("No cast defined from %v to %v", source.Code(), c.Target.Code())}
	}
	if v == nil {
		return nil, nil
	}
	if c.Target == nil {
		return nil, nil
	}
	sourceCode := TypeCodeUnknown
	if source != nil {
		sourceCode = source.Code()
	}
	switch c.Target.Code() {
	case TypeCodeVector:
		target, ok := c.Target.(*VectorType)
		if !ok {
			return nil, &InvalidCastError{Message: "Invalid vector target type"}
		}
		if sourceCode == TypeCodeVector {
			return v, nil
		}
		array, ok := source.(*ArrayType)
		if !ok || array.ElementType == nil {
			return nil, &InvalidCastError{Message: "Source array element type cannot be null"}
		}
		list, ok := v.([]any)
		if !ok {
			return nil, &InvalidCastError{Message: "Source value is not an array"}
		}
		if len(list) != target.Dimensions {
			return nil, &InvalidCastError{Message: "Source array is not the same size of the vector"}
		}
		elem := array.ElementType.Code()
		if !elem.IsNumeric() || (target.Precision == 64 && elem == TypeCodeFloat) {
			return nil, &InvalidCastError{Message: fmt.Sprintf("can not cast array of %v to vector", array.ElementType)}
		}
		coords := make([]float64, len(list))
		for i, value := range list {
			f, _, numeric := ToFloat64(value)
			if !numeric {
				return nil, &InvalidCastError{Message: "Vector element is not numeric"}
			}
			if elem == TypeCodeFloat {
				f = float64(float32(f))
			}
			coords[i] = f
		}
		var ordinal byte
		switch target.Precision {
		case 16:
			ordinal = vectorcodec.TypeHalf
		case 32:
			ordinal = vectorcodec.TypeSingle
		case 64:
			ordinal = vectorcodec.TypeDouble
		default:
			return nil, &InvalidCastError{Message: "Unexpected vector precision"}
		}
		return vectorcodec.SerializeAs(ordinal, coords), nil
	case TypeCodeEnum:
		if enum, ok := c.Target.(*EnumType); ok {
			if name, isString := v.(string); isString {
				return stringToEnumValue(enum, name)
			}
			if sourceCode == TypeCodeEnum {
				return v, nil
			}
		}
		return nil, &InvalidCastError{Message: "Cannot cast value to ENUM"}
	case TypeCodeArray:
		// Java CastValue.castArrayToArray: cast element-wise, keeping NULL
		// elements as NULL and an empty array empty. Each element goes
		// through the same scalar cast machinery (Java re-injects a cast on
		// a per-element LiteralValue).
		at, ok := c.Target.(*ArrayType)
		if !ok || at.ElementType == nil {
			return nil, &InvalidCastError{Message: "Target array element type cannot be null"}
		}
		list, ok := v.([]any)
		if !ok {
			// A non-list carrier under an ARRAY target (the plan-time pair
			// gate rejects non-array sources, so only an untyped child gets
			// here). Never NULL: the cast is typed by its operand's
			// nullability.
			return nil, &InvalidCastError{Message: "Source value is not an array"}
		}
		// An EMPTY array casts to an empty array of the target type without
		// consulting the source element type at all — Java returns here
		// (CastValue.java:586-589) before anything reads it. It has to: the
		// only type an empty array literal can carry is an unknown element
		// type, so demanding a source element type up front would reject
		// `CAST([] AS INTEGER ARRAY)`, which is legal in both engines.
		if len(list) == 0 {
			return []any{}, nil
		}
		var sourceElement Type
		if sourceArray, isArray := source.(*ArrayType); isArray {
			sourceElement = sourceArray.ElementType
		}
		out := make([]any, 0, len(list))
		for _, e := range list {
			if e == nil {
				// A NULL element stays NULL and is never cast, so it never
				// needs a source element type either.
				out = append(out, nil)
				continue
			}
			if sourceElement != nil && sourceElement.Equals(at.ElementType) {
				// Identical element types: Java passes the element through
				// rather than re-entering the cast machinery.
				out = append(out, e)
				continue
			}
			if sourceElement == nil {
				// Only a REAL element cast needs the source type, which is
				// where Java raises (CastValue.java:599-602).
				return nil, &InvalidCastError{Message: "Source array element type cannot be null"}
			}
			ev, eerr := (&CastValue{Target: at.ElementType}).castEvaluated(e, sourceElement)
			if eerr != nil {
				return nil, eerr
			}
			out = append(out, ev)
		}
		return out, nil
	case TypeCodeInt:
		switch val := v.(type) {
		case int64:
			if val < math.MinInt32 || val > math.MaxInt32 {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Value out of range for INT: %d", val)}
			}
			return val, nil
		case bool:
			if val {
				return int64(1), nil
			}
			return int64(0), nil
		case float64:
			return castFloatingToInteger(val, sourceCode, TypeCodeInt)
		case float32:
			return castFloatingToInteger(float64(val), sourceCode, TypeCodeInt)
		case string:
			n, err := strconv.ParseInt(trimJavaWhitespace(val), 10, 32)
			if err != nil {
				// Java STRING_TO_INT wraps Integer.parseInt's
				// NumberFormatException — its message is the stock
				// `For input string: "X"` for syntax AND range failures
				// alike (CastValue.java:185-192), never Go's strconv text.
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to INT: For input string: \"%s\"", val, trimJavaWhitespace(val))}
			}
			return n, nil
		}
	case TypeCodeLong:
		switch val := v.(type) {
		case int64:
			return val, nil
		case bool:
			if val {
				return int64(1), nil
			}
			return int64(0), nil
		case float64:
			return castFloatingToInteger(val, sourceCode, TypeCodeLong)
		case float32:
			return castFloatingToInteger(float64(val), sourceCode, TypeCodeLong)
		case string:
			n, err := strconv.ParseInt(trimJavaWhitespace(val), 10, 64)
			if err != nil {
				// Java STRING_TO_LONG: Long.parseLong's stock message.
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to LONG: For input string: \"%s\"", val, trimJavaWhitespace(val))}
			}
			return n, nil
		}
	case TypeCodeBoolean:
		switch val := v.(type) {
		case bool:
			return val, nil
		case int64:
			// Java's cast table has INT_TO_BOOLEAN but NO
			// LONG/FLOAT/DOUBLE_TO_BOOLEAN (CastValue.java:230; missing
			// pairs fail resolution with "No cast defined from X to
			// BOOLEAN"). Dispatch on the CHILD's STATIC code: a genuine
			// INT converts (!= 0); LONG rejects like Java. An
			// UNKNOWN-typed child keeps the conversion — the static
			// widths now flow from the catalog, so unknown means an
			// internal untyped expression, not a BIGINT column.
			if sourceCode == TypeCodeLong {
				return nil, &InvalidCastError{Message: "No cast defined from LONG to BOOLEAN"}
			}
			return val != 0, nil
		case float64:
			if sourceCode == TypeCodeDouble || sourceCode == TypeCodeFloat {
				return nil, &InvalidCastError{Message: fmt.Sprintf("No cast defined from %v to BOOLEAN", sourceCode)}
			}
			return val != 0, nil
		case string:
			switch unicode15.ToLowerString(strings.TrimSpace(val)) {
			case "true", "1":
				return true, nil
			case "false", "0":
				return false, nil
			}
			return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to BOOLEAN", val)}
		}
	case TypeCodeString:
		if s, ok := v.(string); ok {
			return s, nil
		}
		if i, ok := v.(int64); ok {
			// strconv.FormatInt handles signed values correctly —
			// uitoa(uint64(i)) would reinterpret negative int64 as
			// the corresponding huge positive number (CAST(-5 AS
			// STRING) → "18446744073709551611").
			return strconv.FormatInt(i, 10), nil
		}
		if f, ok := v.(float64); ok {
			// Dispatch on the child's STATIC type code, like Java's
			// FLOAT_TO_STRING vs DOUBLE_TO_STRING operator rows:
			// FLOAT renders through the Float.toString contract
			// (32-bit shortest-repr), DOUBLE through Double.toString.
			if sourceCode == TypeCodeFloat {
				return javaFloatString(float64(float32(f)), 32), nil
			}
			return javaFloatString(f, 64), nil
		}
		if f32, ok := v.(float32); ok {
			return javaFloatString(float64(f32), 32), nil
		}
		if b, ok := v.(bool); ok {
			// Lowercase "true"/"false", Java's CastValue.BOOLEAN_TO_STRING.
			if b {
				return "true", nil
			}
			return "false", nil
		}
		if b, ok := v.([16]byte); ok {
			// A UUID flows through the engine as a neutral [16]byte (RFC-162);
			// CAST(uuid AS STRING) renders the canonical 36-char form, matching
			// Java's UUID.toString(). uuid.String() gives the lowercase 8-4-4-4-12
			// layout with zero-padding preserved.
			return uuid.UUID(b).String(), nil
		}
	case TypeCodeDate:
		if val, ok := v.(string); ok {
			t, err := ParseTemporalText(val)
			if err != nil {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to DATE: %s", val, err)}
			}
			return t.Format(dateLayout), nil
		}
	case TypeCodeTimestamp:
		switch val := v.(type) {
		case string:
			t, err := ParseTemporalText(val)
			if err != nil {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to TIMESTAMP: %s", val, err)}
			}
			return t.Format(timestampLayout), nil
		case int64:
			text, err := epochMillisTimestamp(val)
			if err != nil {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast %d to TIMESTAMP: %s", val, err)}
			}
			return text, nil
		}
	case TypeCodeFloat:
		// FLOAT is genuinely binary32 here — a FLOAT column's index entries
		// pack as tuple code 0x20 (single) — so a cast TO it must ROUND to
		// binary32, exactly like Java's DOUBLE_TO_FLOAT (`value.floatValue()`),
		// INT/LONG_TO_FLOAT (`Float.valueOf`) and STRING_TO_FLOAT
		// (`Float.parseFloat`) — CastValue.java:126-205. Sharing this arm with
		// DOUBLE returned the operand at binary64 precision and made the cast a
		// no-op, which is wrong in BOTH directions on a value binary32 cannot
		// hold: `d = CAST(0.1 AS FLOAT)` matched a DOUBLE 0.1 that the rounded
		// constant is not equal to, and `f = CAST(0.1 AS FLOAT)` missed the
		// FLOAT row that it IS equal to.
		//
		// The result stays a float64 CARRYING binary32 precision, the row
		// domain every FLOAT-typed value lives in (see tupleElementToRowValue);
		// coerceTupleElementForKey narrows it to a real float32 at the tuple-probe
		// boundary, where the wire type code is what matters.
		// A FLOAT-typed child makes this an IDENTITY cast, which Java short
		// circuits before any operator runs ("If the types are the same, no
		// cast is needed" — CastValue.inject, CastValue.java:441-446). It must
		// NOT re-apply the DOUBLE_TO_FLOAT checks: an already-FLOAT ±Infinity
		// (reachable via CAST('Infinity' AS FLOAT), which Float.parseFloat
		// accepts) would otherwise be rejected by casting it to its own type.
		// Dispatch on the child's STATIC type, since every FLOAT value is
		// carried as a float64 and the runtime type cannot tell the two apart.
		if sourceCode == TypeCodeFloat {
			return v, nil
		}
		switch val := v.(type) {
		case float64:
			if math.IsNaN(val) || math.IsInf(val, 0) {
				return nil, &InvalidCastError{Message: "Cannot cast NaN or Infinite to FLOAT"}
			}
			if val > math.MaxFloat32 || val < -math.MaxFloat32 {
				return nil, &InvalidCastError{
					Message: fmt.Sprintf("Value out of range for FLOAT: %s", javaFloatString(val, 64)),
				}
			}
			return float64(float32(val)), nil
		case float32:
			return float64(val), nil
		case int64:
			return float64(float32(val)), nil
		case string:
			// Float.parseFloat (CastValue.java:201-205): Java's grammar, rounded
			// once to binary32, an out-of-range magnitude ±Infinity or ±0, and
			// Float.NaN's bits, which the record and the index key carry.
			f, err := javanum.ParseFloat(val)
			if err != nil {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to FLOAT: %s", val, err)}
			}
			return float64(f), nil
		case bool:
			if val {
				return float64(1), nil
			}
			return float64(0), nil
		}
	case TypeCodeDouble:
		// CAST … AS DOUBLE — accept float64/float32 verbatim; promote
		// integral types to float64. Without this case, the walker's
		// CastValue{TypeDouble} path silently returns nil from Evaluate and
		// constant-fold of `CAST(5 AS DOUBLE) = 3.14` gets UNKNOWN instead of
		// FALSE. Every conversion here WIDENS, so unlike FLOAT above there is
		// no rounding step and no range that can overflow.
		switch val := v.(type) {
		case float64:
			return val, nil
		case float32:
			return float64(val), nil
		case int64:
			return float64(val), nil
		case string:
			// Double.parseDouble (CastValue.java:209-213): Java's grammar and
			// Double.NaN's bits (Go's math.NaN() packs to another key).
			f, err := javanum.ParseDouble(val)
			if err != nil {
				return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast string '%s' to DOUBLE: %s", val, err)}
			}
			return f, nil
		case bool:
			if val {
				return float64(1), nil
			}
			return float64(0), nil
		}
	case TypeCodeUuid:
		// Java CastValue.STRING_TO_UUID → PromoteValue.stringToUuidValue
		// (UUID.fromString; invalid → SemanticException INVALID_UUID_VALUE).
		// Same routine and wording as Go's PromoteValue UUID arm — Java
		// routes CAST and promotion through the one helper, so must we.
		// Every failure is a TYPED InvalidCastError (→ 22F3H): the codebase's
		// generic fall-through-NULL for unknown sources is wrong here — Java
		// has no non-string coercion to UUID at all, so CAST(bigint AS UUID)
		// silently NULLing every row was a silent-wrong.
		switch val := v.(type) {
		case string:
			u, ok := ParseJavaUUID(val)
			if !ok {
				return nil, &InvalidUUIDValueError{Value: val}
			}
			return u, nil
		case [16]byte:
			// Already the neutral UUID representation (RFC-162).
			return val, nil
		default:
			return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast %T to UUID", v)}
		}
	case TypeCodeBytes:
		// Java defines no cast operators TO bytes — only the identity
		// cast passes CastPairDefined. Anything non-[]byte here means an
		// unknown-typed child bypassed the plan-time pair gate; reject
		// like Java's construction-time "No cast defined" rather than
		// fall through to the silent-NULL tail below.
		switch val := v.(type) {
		case []byte:
			return val, nil
		default:
			return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast %T to BYTES", v)}
		}
	case TypeCodeRecord:
		// Java's CastValue.inject returns an operand of the target's own type
		// unchanged and has no RECORD operator for any other.
		if source != nil && source.Equals(c.Target) {
			return v, nil
		}
	}
	// Every arm above converts or raises, as each of Java's cast operators
	// does. An operand none of them converts is a cast error, never a NULL: a
	// CAST takes its operand's nullability (Type), so a NULL from a non-NULL
	// operand would break its NOT NULL type.
	if sourceCode != TypeCodeUnknown {
		return nil, &InvalidCastError{Message: fmt.Sprintf("No cast defined from %v to %v", sourceCode, c.Target.Code())}
	}
	return nil, &InvalidCastError{Message: fmt.Sprintf("Cannot cast %T to %v", v, c.Target.Code())}
}
