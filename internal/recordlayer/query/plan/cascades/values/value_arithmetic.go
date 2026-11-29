// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// ArithmeticOp is a subset of SQL arithmetic — enough to build a
// non-trivial matcher.
type ArithmeticOp int

const (
	OpAdd ArithmeticOp = iota
	OpSub
	OpMul
	OpDiv
	OpMod
	// The bit and bitmap operators are ArithmeticValue's logical operators
	// too (Java's LogicalOperator, ArithmeticValue.java:366-378), resolved
	// through the same lane table.
	OpBitOr
	OpBitAnd
	OpBitXor
	OpBitmapBucketNumber
	OpBitmapBucketOffset
	OpBitmapBitPosition
)

// LogicalOperatorName is Java's LogicalOperator name in lower case: the name
// the lane table (arithmetic_lanes.go) and a key expression's function carry
// (getLogicalOperator().name().toLowerCase()).
func (o ArithmeticOp) LogicalOperatorName() string {
	switch o {
	case OpAdd:
		return "add"
	case OpSub:
		return "sub"
	case OpMul:
		return "mul"
	case OpDiv:
		return "div"
	case OpMod:
		return "mod"
	case OpBitOr:
		return "bitor"
	case OpBitAnd:
		return "bitand"
	case OpBitXor:
		return "bitxor"
	case OpBitmapBucketNumber:
		return "bitmap_bucket_number"
	case OpBitmapBucketOffset:
		return "bitmap_bucket_offset"
	case OpBitmapBitPosition:
		return "bitmap_bit_position"
	}
	return ""
}

// isBitOrBitmap reports whether o is one of the integer-only operators, the
// bit operators and the bitmap functions.
func (o ArithmeticOp) isBitOrBitmap() bool {
	return o >= OpBitOr && o <= OpBitmapBitPosition
}

// EncapsulateArithmeticLane is ArithmeticValue.encapsulate's decision over two
// operand type codes, in Java's order: each operand's type must be primitive
// (ArithmeticComplexOperandError, the left checked first), then the operator
// must have a lane over the pair (ArithmeticLaneMismatchError).
func EncapsulateArithmeticLane(function string, left, right TypeCode) (ArithmeticLane, error) {
	if !ArithmeticOperandIsPrimitive(left) || !ArithmeticOperandIsPrimitive(right) {
		return ArithmeticLane{}, &ArithmeticComplexOperandError{}
	}
	lane, ok := LookupArithmeticLane(function, left, right)
	if !ok {
		return ArithmeticLane{}, &ArithmeticLaneMismatchError{}
	}
	return lane, nil
}

// ArithmeticValue is a binary arithmetic over two child Values.
// Evaluate recurses left + right and applies the op with numeric
// promotion (float arithmetic when either operand is float64, else
// int64; mixed non-numeric operands are a ScalarTypeMismatchError).
// NULL on either side propagates (SQL semantics). Division by zero
// returns nil (UNKNOWN).
type ArithmeticValue struct {
	Op    ArithmeticOp
	Left  Value
	Right Value
	// lane is the physical operator NewArithmeticValue resolved from the
	// operand types, as Java's ArithmeticValue holds its PhysicalOperator; it
	// fixes the result type, and a rebuild keeps it (WithOperands, Java's
	// withChildren). Of the arithmetic, it decides only the bit and bitmap
	// operators' (evalBitLane); ADD through MOD still pick their arithmetic
	// from the operands' types when evaluated, which agree with the lane while
	// no rebuild changes a child's type. Nil when an operand's type was
	// unknown at construction (Go's type derivation does not reach every
	// Value yet): the value then types by promotion and picks its arithmetic
	// from the runtime operands.
	lane *ArithmeticLane
}

// NewArithmeticValue is Java's ArithmeticValue.encapsulate (ArithmeticValue.
// java:213-231): the lane is resolved once, here, from the operand types, and
// an operand pair Java refuses is refused (EncapsulateArithmeticLane). An
// operand of unknown type defers the lane to the runtime operands, since Go
// cannot know what Java would have typed it; a known complex operand is
// refused even then, as Java checks each operand before the lane.
func NewArithmeticValue(op ArithmeticOp, left, right Value) (*ArithmeticValue, error) {
	lc, rc := arithOperandCode(left), arithOperandCode(right)
	if !ArithmeticOperandIsPrimitive(lc) || !ArithmeticOperandIsPrimitive(rc) {
		return nil, &ArithmeticComplexOperandError{}
	}
	if lc == TypeCodeUnknown || rc == TypeCodeUnknown {
		return &ArithmeticValue{Op: op, Left: left, Right: right}, nil
	}
	lane, err := EncapsulateArithmeticLane(op.LogicalOperatorName(), lc, rc)
	if err != nil {
		return nil, err
	}
	return &ArithmeticValue{Op: op, Left: left, Right: right, lane: &lane}, nil
}

// WithOperands is a with the operands replaced and its lane kept, as Java's
// withChildren keeps the physical operator (ArithmeticValue.java:138-143).
func (a *ArithmeticValue) WithOperands(left, right Value) *ArithmeticValue {
	cp := *a
	cp.Left, cp.Right = left, right
	return &cp
}

// Lane is the physical operator the value was constructed with, and false
// when its operands' types were unknown then.
func (a *ArithmeticValue) Lane() (ArithmeticLane, bool) {
	if a.lane == nil {
		return ArithmeticLane{}, false
	}
	return *a.lane, true
}

func (a *ArithmeticValue) Children() []Value { return []Value{a.Left, a.Right} }
func (a *ArithmeticValue) Name() string      { return "arith" }

// Type returns the arithmetic result Type by numeric promotion of the
// operand types: DOUBLE if either operand is DOUBLE, else FLOAT if either is
// FLOAT, else INT when BOTH are INT (Java's ADD_II/DIV_II/MOD_II declare
// result INT — without this the static property re-erases the width the
// lane dispatch keys on, and `(a+b)+c` over INT columns escapes the int32
// bounds at the outer op), else LONG (the conservative integer default,
// also used when an operand type is unknown). NULL propagates through
// Evaluate, so the result is nullable.
func (a *ArithmeticValue) Type() Type {
	if a.lane != nil {
		return arithmeticLaneResultType(a.lane.Result)
	}
	lc, rc := arithOperandCode(a.Left), arithOperandCode(a.Right)
	if a.Op.isBitOrBitmap() {
		// No lane (an operand's type unknown): the bit and bitmap lanes are
		// integer-only, INT over two INTs and LONG otherwise.
		if lc == TypeCodeInt && rc == TypeCodeInt {
			return NullableInt
		}
		return NullableLong
	}
	if a.Op == OpAdd && (lc == TypeCodeString || rc == TypeCodeString) {
		// Java's ADD_*S/S* operators CONCATENATE: any + with a STRING
		// operand (against INT/LONG/FLOAT/DOUBLE/STRING) yields STRING
		// (ArithmeticValue.java ADD_IS..ADD_SS) — string wins over the
		// numeric promotions for ADD.
		return NullableString
	}
	if lc == TypeCodeDouble || rc == TypeCodeDouble {
		return NullableDouble
	}
	if lc == TypeCodeFloat || rc == TypeCodeFloat {
		return NullableFloat
	}
	if lc == TypeCodeInt && rc == TypeCodeInt {
		return NullableInt
	}
	return NullableLong
}

// arithmeticLaneResultType is the nullable Type of a lane's result code: an
// arithmetic value is NULL when an operand is.
func arithmeticLaneResultType(code TypeCode) Type {
	switch code {
	case TypeCodeInt:
		return NullableInt
	case TypeCodeLong:
		return NullableLong
	case TypeCodeFloat:
		return NullableFloat
	case TypeCodeDouble:
		return NullableDouble
	case TypeCodeString:
		return NullableString
	}
	return NullableLong
}

func arithOperandCode(v Value) TypeCode {
	if v == nil {
		return TypeCodeUnknown
	}
	if t := v.Type(); t != nil {
		return t.Code()
	}
	return TypeCodeUnknown
}

func (a *ArithmeticValue) Evaluate(evalCtx any) (any, error) {
	l, err := a.Left.Evaluate(evalCtx)
	if err != nil {
		return nil, err
	}
	r, err := a.Right.Evaluate(evalCtx)
	if err != nil {
		return nil, err
	}
	return a.evaluateOperands(l, r)
}
