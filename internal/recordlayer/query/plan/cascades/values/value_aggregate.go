// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// --- AggregateValue -----------------------------------------------

// AggregateOp identifies an aggregate function. Mirrors the subset
// of Java's `AggregateValue` that the embedded engine currently
// lowers to a Record Layer aggregate-index query.
type AggregateOp int

// Enum of aggregate operators Go supports. Ordered to match
// Java's bi-map so serialised plans round-trip.
const (
	AggInvalid   AggregateOp = iota // unassigned — rejects if ever evaluated
	AggCount                        // COUNT(expr)
	AggCountStar                    // COUNT(*)
	AggSum                          // SUM(expr)
	AggMin                          // MIN(expr)
	AggMax                          // MAX(expr)
	AggAvg                          // AVG(expr) — rejects at Evaluate, no streaming impl
	// AggBitmapConstructAgg is BITMAP_CONSTRUCT_AGG(expr): Java's
	// NumericAggregationValue.BitmapConstructAgg, over an INT or LONG operand,
	// a BYTES bitmap. Go has no streaming accumulator for it; it reaches the
	// graph so an index definition can be built from it.
	AggBitmapConstructAgg
	// AggArrayAgg is ARRAY_AGG(expr [IGNORE|RESPECT NULLS] [LIMIT n]): Java's ArrayAggValue.
	AggArrayAgg
)

// ArrayAggNoLimit is Java's ArrayAggValue.NO_LIMIT.
const ArrayAggNoLimit = -1

// Symbol returns the canonical SQL function name.
func (op AggregateOp) Symbol() string {
	switch op {
	case AggCount:
		return "COUNT"
	case AggCountStar:
		return "COUNT(*)"
	case AggSum:
		return "SUM"
	case AggMin:
		return "MIN"
	case AggMax:
		return "MAX"
	case AggAvg:
		return "AVG"
	case AggBitmapConstructAgg:
		return "BITMAP_CONSTRUCT_AGG"
	case AggArrayAgg:
		return "ARRAY_AGG"
	default:
		return "?AGG?"
	}
}

// AggregateValue represents an aggregate function application —
// `COUNT(*)`, `SUM(col)`, `MIN(expr)`, etc. The Operand is the
// argument (nil for COUNT(*)); the Op identifies which aggregate.
//
// AggregateValue does NOT implement per-row Evaluate — aggregates
// span rows and need an accumulator. Evaluate returns nil to make
// the ignore-of-row-context explicit; rule code identifies
// AggregateValues by type-assertion and routes them to the aggregate
// operator (hash-agg, streaming-agg, index-backed agg) at build
// time.
type AggregateValue struct {
	Op      AggregateOp
	Operand Value // nil iff Op == AggCountStar
	// IgnoreNulls and Limit are ARRAY_AGG's null treatment and in-call LIMIT
	// (ArrayAggNoLimit when absent); zero for every other op.
	IgnoreNulls bool
	Limit       int
}

// NewArrayAggValue is ARRAY_AGG(operand) with its null treatment and limit.
func NewArrayAggValue(operand Value, ignoreNulls bool, limit int) *AggregateValue {
	return &AggregateValue{Op: AggArrayAgg, Operand: operand, IgnoreNulls: ignoreNulls, Limit: limit}
}

// WithOperand copies a with a new operand, keeping every option.
func (a *AggregateValue) WithOperand(operand Value) *AggregateValue {
	cp := *a
	cp.Operand = operand
	return &cp
}

// NewAggregateValue constructs an AggregateValue. Panics on
// inconsistent op/operand combos (AggCountStar with operand,
// non-CountStar without operand) — these are static programmer
// errors, not runtime data problems.
func NewAggregateValue(op AggregateOp, operand Value) *AggregateValue {
	if op == AggCountStar && operand != nil {
		panic("NewAggregateValue: COUNT(*) takes no operand")
	}
	if op != AggCountStar && op != AggInvalid && operand == nil {
		panic("NewAggregateValue: aggregate requires an operand (use COUNT(*) for star)")
	}
	return &AggregateValue{Op: op, Operand: operand}
}

// Children returns the operand as a single child (empty for
// COUNT(*)). Lets WalkValue traverse aggregate arguments.
func (a *AggregateValue) Children() []Value {
	if a.Operand == nil {
		return []Value{}
	}
	return []Value{a.Operand}
}

// Type returns the rich Type the aggregate produces, matching Java's
// per-operator resultTypeCode (NumericAggregationValue.PhysicalOperator):
//   - COUNT / COUNT(*): NullableLong. COUNT is non-null inside its own group,
//     but a GroupBy row can itself be null-supplied by an outer relational
//     edge; the exact flowed aggregate-row contract therefore carries the
//     widened nullable type.
//   - AVG: NullableDouble — AVG is real division, always DOUBLE
//     regardless of operand type (Java AVG_{I,L,F,D} → DOUBLE). NOT
//     operand-derived: AVG(BIGINT) is DOUBLE, not LONG.
//   - SUM / MIN / MAX: nullable; Type derived from the operand when
//     available, else NullableLong (Java SUM_L→LONG, MIN/MAX→operand).
func (a *AggregateValue) Type() Type {
	switch a.Op {
	case AggCount, AggCountStar:
		return NullableLong
	case AggAvg:
		return NullableDouble
	case AggBitmapConstructAgg:
		return NullableBytes
	case AggArrayAgg:
		// Always nullable: an empty ungrouped input yields NULL.
		elem := Type(UnknownType)
		if a.Operand != nil && a.Operand.Type() != nil {
			elem = a.Operand.Type()
		}
		if a.IgnoreNulls {
			elem = WithNullability(elem, false)
		}
		return NewArrayType(true, elem)
	case AggSum, AggMin, AggMax:
		if a.Operand != nil {
			ot := a.Operand.Type()
			if ot == nil {
				return NullableLong
			}
			return WithNullability(ot, true)
		}
		return NullableLong
	}
	return UnknownType
}

// Name returns the debug-print kind.
func (*AggregateValue) Name() string { return "agg" }

// Evaluate returns AggregateEvalError — aggregates are multi-row and have
// no single-row Evaluate semantics. Rule / plan code type-asserts
// AggregateValue and routes it to an accumulator instead of calling
// Evaluate. The misuse path (an aggregate in a per-row scalar position,
// e.g. WHERE COUNT(*) > 0) is reachable from user data, so it returns a
// typed error rather than panicking (RFC-087 residual-panic audit).
func (a *AggregateValue) Evaluate(any) (any, error) {
	// Reachable from user data: an aggregate misused on the per-row scalar
	// path (e.g. `WHERE COUNT(*) > 0`). Java rejects this at plan time; Go's
	// planner doesn't yet, so it reaches here — return an error (not a panic)
	// per the RFC-087 residual-panic audit. The correct aggregate path goes
	// through the aggregator, which never calls Evaluate.
	return nil, &AggregateEvalError{Message: "aggregate function is not allowed here (e.g. in WHERE); use HAVING or a subquery"}
}

// GetIndexTypeName returns the FDB index-type name that backs this
// aggregate when an aggregate index is available. Mirrors Java's
// `IndexableAggregateValue.getIndexTypeName()` (Java's interface
// marker; Go uses an accessor on AggregateValue itself).
//
// The mapping:
//
//	AggCount     → COUNT_NOT_NULL  (counts non-null values)
//	AggCountStar → COUNT           (counts all rows incl. NULL)
//	AggSum       → SUM
//	AggMin       → permuted_min    (current-extremum index, tracks deletes)
//	AggMax       → permuted_max    (current-extremum index, tracks deletes)
//	AggAvg       → ""              (no direct index — computed from
//	                                 SUM/COUNT pair instead)
//	AggInvalid   → ""
//
// Returns the empty string when no FDB index type backs this
// aggregate. The planner consults this to decide whether to lower
// to an index-aggregate scan (constant-cost lookup) or fall back
// to a streaming aggregator (linear-time row scan).
func (a *AggregateValue) GetIndexTypeName() string {
	switch a.Op {
	case AggCount:
		return "COUNT_NOT_NULL"
	case AggCountStar:
		return "COUNT"
	case AggSum:
		return "SUM"
	case AggMin:
		// permuted_min (the recordlayer IndexTypePermutedMin value; a string
		// literal here because the values package cannot import recordlayer).
		// Java NumericAggregationValue.Min.getIndexTypeName() = PERMUTED_MIN — a
		// current-extremum index that tracks deletes, NOT the monotone min_ever.
		return "permuted_min"
	case AggMax:
		return "permuted_max"
	case AggBitmapConstructAgg:
		// Java BitmapConstructAgg.getIndexTypeName() = IndexTypes.BITMAP_VALUE.
		return "bitmap_value"
	case AggAvg, AggInvalid:
		return ""
	}
	return ""
}

// IndexableAggregate is the Go-side counterpart to Java's
// IndexableAggregateValue interface. Any Value that has an index-
// backed aggregate form can implement this — currently only
// AggregateValue (when its Op has a non-empty index-type name).
//
// Planner / matcher code can type-assert against this interface to
// pick aggregates eligible for index-scan lowering:
//
//	if iav, ok := v.(IndexableAggregate); ok && iav.GetIndexTypeName() != "" {
//	    // can lower to index-aggregate scan
//	}
type IndexableAggregate interface {
	Value
	GetIndexTypeName() string
}

var _ IndexableAggregate = (*AggregateValue)(nil)

// IsNonEvaluable on AggregateValue returns true — aggregates are
// multi-row and can't be evaluated per-row by the standard
// Evaluate path. Implements NonEvaluable.
func (*AggregateValue) IsNonEvaluable() bool { return true }

var _ NonEvaluable = (*AggregateValue)(nil)
