// Portions derived from FoundationDB Record Layer (Type.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// --- ArrayType -----------------------------------------------------

// ArrayType is the Type impl for ordered collections. Mirrors Java's
// Array nested type. Carries an ElementType (the type of the array's
// values) plus a Nullable flag (whether the array column itself can
// be NULL).
//
// Two ArrayType instances are Equal iff their Nullable + ElementType
// match. nil ElementType represents an array whose element type isn't
// inferred yet (e.g. an empty array literal pre-type-inference) and
// is equal only to another ArrayType with nil ElementType.
type ArrayType struct {
	// Nullable reports whether the array column allows NULL.
	Nullable bool
	// ElementType is the type of the array's values. May be nil
	// when type inference hasn't filled it in (typically transient
	// during plan-time analysis; runtime arrays always have a
	// concrete element type by the time they're evaluated).
	ElementType Type
}

// NewArrayType constructs an ArrayType. nil elementType is allowed
// for the "type not yet inferred" case; callers can fill it in via
// WithElementType once inference produces a concrete type.
func NewArrayType(nullable bool, elementType Type) *ArrayType {
	return &ArrayType{Nullable: nullable, ElementType: elementType}
}

// Code implements Type — always TypeCodeArray.
func (*ArrayType) Code() TypeCode { return TypeCodeArray }

// IsNullable implements Type.
func (a *ArrayType) IsNullable() bool { return a.Nullable }

// IsErased reports whether the array's element type isn't filled
// in yet. Mirrors Java's `Type.Array.isErased()` — typically true
// for the empty-array literal `[]` before inference resolves what
// it should adopt from context (target column / sibling expression).
func (a *ArrayType) IsErased() bool {
	return a.ElementType == nil
}

// Equals implements Type. Structural — Nullable + ElementType.Equals.
// Two ArrayTypes both with nil ElementType are equal; one nil + one
// non-nil are not.
func (a *ArrayType) Equals(other Type) bool {
	if other == nil {
		return false
	}
	oa, ok := other.(*ArrayType)
	if !ok {
		return false
	}
	if a.Nullable != oa.Nullable {
		return false
	}
	if a.ElementType == nil || oa.ElementType == nil {
		return a.ElementType == oa.ElementType
	}
	return a.ElementType.Equals(oa.ElementType)
}

// String implements Type. Renders as `ARRAY<INT NOT NULL> NULL` /
// `ARRAY<?>` (when ElementType is nil).
func (a *ArrayType) String() string {
	elemStr := "?"
	if a.ElementType != nil {
		elemStr = a.ElementType.String()
	}
	suffix := " NOT NULL"
	if a.Nullable {
		suffix = " NULL"
	}
	return "ARRAY<" + elemStr + ">" + suffix
}

// --- EnumType ------------------------------------------------------

// EnumValue is one member of an EnumType. Mirrors Java's
// Enum.EnumValue — a Name + Number pair where the Number is the
// declared ordinal (matches the protobuf enum-value semantics).
type EnumValue struct {
	// Name is the enum member's identifier.
	Name string
	// Number is the declared ordinal (matches protobuf semantics —
	// stable across schema evolution; renames are forbidden but
	// repurposing a number is a hard breaking change).
	Number int32
	// StorageName is the protobuf spelling when Name does not imply it; empty
	// means DerivedStorageName(Name) (Java's EnumValue.storageName).
	StorageName string
}

// Equals reports structural equality — Name + Number.
func (e EnumValue) Equals(other EnumValue) bool {
	return e.Name == other.Name && e.Number == other.Number
}

// EnumType is the Type impl for SQL ENUM columns. Mirrors Java's
// Enum nested type. Carries an EnumName (the enum's type identifier)
// plus an ordered list of EnumValues.
//
// Like Java Type.Enum (unlike relational DataType.EnumType), Equals ignores
// the nominal name and compares nullability plus the ordered member list.
type EnumType struct {
	// EnumName is the enum's type identifier — empty string for
	// anonymous enums (rare in real schemas but legal).
	EnumName string
	// Nullable reports whether the enum column allows NULL.
	Nullable bool
	// Values are the declared enum members in declared order.
	Values []EnumValue
	// StorageName is the protobuf spelling when it differs from EnumName;
	// empty means EnumName (Java's Type.Enum.storageName).
	StorageName string
}

// NewEnumType constructs an EnumType. The Values slice is
// defensively copied. Panics on duplicate Name OR duplicate Number
// within Values — both are schema-level errors per Java + protobuf.
func NewEnumType(name string, nullable bool, values []EnumValue) *EnumType {
	seenNames := make(map[string]struct{}, len(values))
	seenNumbers := make(map[int32]struct{}, len(values))
	out := make([]EnumValue, len(values))
	for i, v := range values {
		if _, dup := seenNames[v.Name]; dup {
			panic("NewEnumType: duplicate enum value name " + v.Name)
		}
		seenNames[v.Name] = struct{}{}
		if _, dup := seenNumbers[v.Number]; dup {
			panic("NewEnumType: duplicate enum value number")
		}
		seenNumbers[v.Number] = struct{}{}
		out[i] = v
	}
	return &EnumType{
		EnumName: name,
		Nullable: nullable,
		Values:   out,
	}
}

// Code implements Type — always TypeCodeEnum.
func (*EnumType) Code() TypeCode { return TypeCodeEnum }

// IsNullable implements Type.
func (e *EnumType) IsNullable() bool { return e.Nullable }

// Equals implements Type. Structural — nullable + ordered values.
func (e *EnumType) Equals(other Type) bool {
	if other == nil {
		return false
	}
	oe, ok := other.(*EnumType)
	if !ok {
		return false
	}
	// EnumName is provenance, not identity — same rule and same reason as
	// RecordType.Equals; Java's Type.Enum.equals compares (typeCode, isNullable,
	// enumValues) only.
	if e.Nullable != oe.Nullable {
		return false
	}
	if len(e.Values) != len(oe.Values) {
		return false
	}
	for i := range e.Values {
		if !e.Values[i].Equals(oe.Values[i]) {
			return false
		}
	}
	return true
}

// String implements Type. Renders as
// `[name] ENUM<v1=0, v2=1> [NOT NULL | NULL]`.
func (e *EnumType) String() string {
	var b []byte
	if e.EnumName != "" {
		b = append(b, e.EnumName...)
		b = append(b, ' ')
	}
	b = append(b, "ENUM<"...)
	for i, v := range e.Values {
		if i > 0 {
			b = append(b, ',', ' ')
		}
		b = append(b, v.Name...)
		b = append(b, '=')
		b = append(b, intToDec(int64(v.Number))...)
	}
	b = append(b, '>')
	if e.Nullable {
		b = append(b, " NULL"...)
	} else {
		b = append(b, " NOT NULL"...)
	}
	return string(b)
}

// LookupValueByName returns the enum value matching name plus a
// found flag. Empty string returns (zero, false).
func (e *EnumType) LookupValueByName(name string) (EnumValue, bool) {
	if name == "" {
		return EnumValue{}, false
	}
	for _, v := range e.Values {
		if v.Name == name {
			return v, true
		}
	}
	return EnumValue{}, false
}

// LookupValueByNumber returns the enum value matching number plus
// a found flag.
func (e *EnumType) LookupValueByNumber(number int32) (EnumValue, bool) {
	for _, v := range e.Values {
		if v.Number == number {
			return v, true
		}
	}
	return EnumValue{}, false
}

// --- RelationType -------------------------------------------------

// RelationType is the type of a stream of rows — typically the
// result of SELECT, the materialised value of a CTE, or the type
// of a subquery. Mirrors Java's `Type.Relation`.
//
// Always non-nullable: a relation is always defined as a stream of
// rows, even if that stream happens to be empty. NULL relations
// don't exist in the type system. WithNullability(true) on a
// RelationType panics.
//
// InnerType is the type of each row in the stream — typically a
// RecordType. nil InnerType means "erased" — Java treats this as
// "the inner type was once known but has been intentionally
// dropped" (e.g. when crossing an API boundary that doesn't preserve
// it). Two erased relations compare equal regardless of what their
// inner types USED to be.
type RelationType struct {
	// InnerType is the row type. nil for erased relations.
	InnerType Type
}

// NewRelationType constructs a RelationType with the given inner
// row type. nil inner is allowed and produces an erased relation.
func NewRelationType(inner Type) *RelationType {
	return &RelationType{InnerType: inner}
}

// Code implements Type — always TypeCodeRelation.
func (*RelationType) Code() TypeCode { return TypeCodeRelation }

// IsNullable implements Type — always false. RELATION is never
// nullable per Java's contract.
func (*RelationType) IsNullable() bool { return false }

// Equals implements Type. Two RelationTypes are equal iff their
// inner types are structurally equal (or both erased).
func (r *RelationType) Equals(other Type) bool {
	if other == nil {
		return false
	}
	or, ok := other.(*RelationType)
	if !ok {
		return false
	}
	if r.IsErased() != or.IsErased() {
		return false
	}
	if r.IsErased() {
		return true
	}
	return r.InnerType.Equals(or.InnerType)
}

// String implements Type. Renders as `RELATION<inner>` for typed
// relations and `RELATION<?>` for erased ones.
func (r *RelationType) String() string {
	if r.IsErased() {
		return "RELATION<?>"
	}
	return "RELATION<" + r.InnerType.String() + ">"
}

// IsErased reports whether the relation has no concrete inner row
// type. Mirrors Java's Type.Erasable.isErased().
func (r *RelationType) IsErased() bool {
	return r.InnerType == nil
}
