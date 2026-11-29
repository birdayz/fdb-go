// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/protoname"
)

// --- PromoteValue --------------------------------------------------

// PromoteValue wraps a child Value to coerce it to a target SQL type
// when the analyzer inserts an implicit conversion. E.g.
// `int_col = 5.0` rewrites to `PromoteValue(int_col, FLOAT) = 5.0`
// so the comparison sees two FLOATs.
//
// Distinct from CastValue: Cast is an explicit `CAST(x AS T)` that
// the user wrote; Promote is machine-inserted and cost-modelled
// separately. Mirrors Java's `PromoteValue`.
//
// Evaluate converts numeric carriers to the target width and handles the
// STRING→UUID representation change. Other promotion families remain
// representation-preserving.
type PromoteValue struct {
	Child      Value
	Target     Type
	prepared   *preparedPromotion
	prepareErr error
}

// NewPromoteValue constructs a PromoteValue. Rejects nil child and
// nil / Unknown Target — both are programmer errors.
func NewPromoteValue(child Value, target Type) *PromoteValue {
	if child == nil {
		panic("NewPromoteValue: child is nil")
	}
	if target == nil || target.Code() == TypeCodeUnknown {
		panic("NewPromoteValue: target is UnknownType; use CastValue if target is genuinely unknown")
	}
	p, err := NewPromoteValueChecked(child, target)
	if err != nil {
		return &PromoteValue{Child: child, Target: target, prepareErr: err}
	}
	return p
}

// Children returns the single child as a one-element slice.
func (p *PromoteValue) Children() []Value { return []Value{p.Child} }

// Type returns the declared target including its nullability, as Java's
// PromoteValue.getResultType does. Source nullability is not substituted.
func (p *PromoteValue) Type() Type {
	if p.Target == nil {
		return UnknownType
	}
	return p.Target
}

func (*PromoteValue) Name() string { return "promote" }

// stringToEnumValue is shared by CastValue and PromoteValue, as in Java.
func stringToEnumValue(enum *EnumType, name string) (any, error) {
	member, found := enum.LookupValueByName(name)
	if !found {
		return nil, &InvalidEnumValueError{Value: name}
	}
	// ProtoScalarKindToRowValue and the index tuple both carry an enum's
	// declared number as int64, not its name or position in the declaration.
	return int64(member.Number), nil
}

// StringToEnumNumber is Java's PromoteValue.stringToEnumValue over a stored
// enum descriptor (PromoteValue.java:151-161): the first declared value whose
// user identifier (ProtoUtils.toUserIdentifier of its name) equals name, else
// INVALID_ENUM_VALUE. It is what writes a string into an enum column, where
// Java's STRING_TO_ENUM promotion runs; no other type promotes to an enum.
func StringToEnumNumber(ed protoreflect.EnumDescriptor, name string) (int64, error) {
	vals := ed.Values()
	for i := 0; i < vals.Len(); i++ {
		if v := vals.Get(i); protoname.ToUserIdentifier(string(v.Name())) == name {
			return int64(v.Number()), nil
		}
	}
	return 0, &InvalidEnumValueError{Value: name}
}
