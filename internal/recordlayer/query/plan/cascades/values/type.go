// Portions derived from FoundationDB Record Layer (Type.java and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

// The Type hierarchy.
//
// Mirrors Java's
// `com.apple.foundationdb.record.query.plan.cascades.typing.Type` —
// the rich type system used throughout the planner, and the ONLY type
// representation in the package (the legacy `ValueType` enum +
// `FromValueType` / `ToValueType` / `ValueRichType` bridges are
// retired). Each Value impl's `Type()` returns a rich Type directly.
//
// File layout across values/type*.go:
//   - type.go: TypeCode enum, Type interface, shape predicates, PrimitiveType,
//     canonical primitive singletons, erased AnyRecord, and WithNullability.
//   - type_record.go: RecordType, Field, RecordTypeLeg, field lookup.
//   - type_structured.go: ArrayType, EnumType, RelationType.
//   - type_vector.go: VectorType.
//   - type_promotion.go: IsPromotable, MaximumType, MaximumTypeOfMany.
//   - type_repository.go: TypeRepository for named-type lookup.
//
// Status:
//   - Structured types: RecordType, ArrayType, EnumType, RelationType ✅
//   - Primitive singletons: NullableX / NotNullX for every primitive,
//     plus NullType, UnknownType, NoneType, AnyType ✅
//   - Promotion lattice: IsPromotable, MaximumType, MaximumTypeOfMany ✅
//   - TypeRepository (named-type registry) ✅
//   - Erased types: AnyRecord, ArrayType.IsErased, RelationType.IsErased ✅
//   - Value.Type() returns rich Type (legacy enum retired) ✅
//
// Still ahead:
//   - Plan-serialisation hooks (proto encoding for plan-cache).
//
// The type hierarchy stays in cascades/values/ split across focused
// type_*.go files (see file layout above).

// TypeCode enumerates the well-known SQL types. Mirrors Java's
// `Type.TypeCode`; numeric values are NOT wire-stable (we don't
// serialise plans yet — RFC-024 punts on hash compatibility).
type TypeCode int

const (
	// TypeCodeUnknown is the zero value — represents "type not yet
	// inferred" rather than the SQL NULL type. Distinct from
	// TypeCodeNull which is "the NULL literal's type".
	TypeCodeUnknown TypeCode = iota
	TypeCodeNull
	TypeCodeBoolean
	TypeCodeInt
	TypeCodeLong
	TypeCodeFloat
	TypeCodeDouble
	TypeCodeString
	TypeCodeBytes
	TypeCodeVersion
	TypeCodeEnum
	TypeCodeRecord
	TypeCodeArray
	TypeCodeRelation
	TypeCodeNone
	TypeCodeAny
	TypeCodeUuid
	TypeCodeDate
	TypeCodeTimestamp
	TypeCodeVector
)

// String renders the code as the SQL-ish type name ("INT", "STRING",
// "BOOLEAN", …). Used by EXPLAIN output and error messages so the
// rendered surface matches Java's TypeCode.name() output.
func (tc TypeCode) String() string {
	switch tc {
	case TypeCodeNull:
		return "NULL"
	case TypeCodeBoolean:
		return "BOOLEAN"
	case TypeCodeInt:
		return "INT"
	case TypeCodeLong:
		return "LONG"
	case TypeCodeFloat:
		return "FLOAT"
	case TypeCodeDouble:
		return "DOUBLE"
	case TypeCodeString:
		return "STRING"
	case TypeCodeBytes:
		return "BYTES"
	case TypeCodeVersion:
		return "VERSION"
	case TypeCodeEnum:
		return "ENUM"
	case TypeCodeRecord:
		return "RECORD"
	case TypeCodeArray:
		return "ARRAY"
	case TypeCodeRelation:
		return "RELATION"
	case TypeCodeAny:
		return "ANY"
	case TypeCodeNone:
		return "NONE"
	case TypeCodeUuid:
		return "UUID"
	case TypeCodeDate:
		return "DATE"
	case TypeCodeTimestamp:
		return "TIMESTAMP"
	case TypeCodeVector:
		return "VECTOR"
	}
	return "UNKNOWN"
}

// IsPrimitive reports whether tc names a scalar (vs structured) type.
// Mirrors Java's `TypeCode.isPrimitive()`. Composite shapes (RECORD,
// ARRAY, RELATION) and the special placeholders (UNKNOWN, ANY, NONE,
// FUNCTION) all return false.
func (tc TypeCode) IsPrimitive() bool {
	switch tc {
	case TypeCodeBoolean, TypeCodeInt, TypeCodeLong,
		TypeCodeFloat, TypeCodeDouble,
		TypeCodeString, TypeCodeBytes, TypeCodeVersion,
		TypeCodeUuid, TypeCodeDate, TypeCodeTimestamp, TypeCodeVector:
		return true
	}
	return false
}

// IsNumeric reports whether tc is one of the numeric types
// (arithmetic + comparison promotion targets).
func (tc TypeCode) IsNumeric() bool {
	switch tc {
	case TypeCodeInt, TypeCodeLong, TypeCodeFloat, TypeCodeDouble:
		return true
	}
	return false
}

// Type is the rich type-system handle replacing ValueType. Carries
// the type code plus nullability; concrete impls add structure
// (RecordType.Fields, ArrayType.Element, …) as the port lands them.
//
// Equals tests structural equality — two distinct PrimitiveType
// instances with the same Code + Nullable are equal. Pointer-
// equality is NOT a substitute (the helper constants below exist
// precisely so callers can share a canonical pointer per
// (code, nullable) pair when they need to).
type Type interface {
	// Code returns this type's TypeCode.
	Code() TypeCode

	// IsNullable reports whether the type allows NULL values. SQL
	// columns default to nullable; PRIMARY KEY columns and explicit
	// NOT NULL columns are non-nullable.
	IsNullable() bool

	// Equals reports structural equality with other. Implementations
	// MUST compare Code + Nullable AT MINIMUM; structured types
	// extend the contract to compare child fields / element types.
	Equals(other Type) bool

	// String renders the type in SQL-ish form ("INT NOT NULL",
	// "STRING NULL"). Used by EXPLAIN output.
	String() string
}

// PrimitiveType is the Type impl for scalar types (INT, BOOLEAN,
// STRING, …). Two PrimitiveType values are Equal iff their Code +
// Nullable match.
type PrimitiveType struct {
	TypeCode TypeCode
	Nullable bool
}

// NewPrimitiveType constructs a PrimitiveType. Panics if code is a
// structured code (RECORD / ARRAY / ENUM / RELATION) — those have
// dedicated constructors (NewRecordType / NewArrayType / NewEnumType /
// NewRelationType). UNKNOWN / ANY / NONE / NULL are accepted because
// they're frequently useful as placeholder Types even though they're
// not "primitive" per IsPrimitive's sense.
func NewPrimitiveType(code TypeCode, nullable bool) *PrimitiveType {
	switch code {
	case TypeCodeRecord, TypeCodeArray, TypeCodeRelation, TypeCodeEnum, TypeCodeVector:
		panic("NewPrimitiveType: structured TypeCode " + code.String() +
			" requires its dedicated constructor (NewRecordType / NewArrayType / NewEnumType / NewRelationType)")
	}
	return &PrimitiveType{TypeCode: code, Nullable: nullable}
}

// Code implements Type.
func (p *PrimitiveType) Code() TypeCode { return p.TypeCode }

// IsNullable implements Type.
func (p *PrimitiveType) IsNullable() bool { return p.Nullable }

// Equals implements Type. Structural — Code + Nullable.
func (p *PrimitiveType) Equals(other Type) bool {
	if other == nil {
		return false
	}
	op, ok := other.(*PrimitiveType)
	if !ok {
		return false
	}
	return p.TypeCode == op.TypeCode && p.Nullable == op.Nullable
}

// String implements Type. Renders as "INT NOT NULL", "STRING NULL", …
func (p *PrimitiveType) String() string {
	if p.Nullable {
		return p.TypeCode.String() + " NULL"
	}
	return p.TypeCode.String() + " NOT NULL"
}

// Canonical singletons for the most common (code, nullable) pairs.
// Callers that need to share a pointer (e.g. for fast equality
// checks via `==`) use these. Mirrors Java's Type.NULL / NONE /
// UUID_NULL_INSTANCE constants.
var (
	// NullableInt is INT NULL — INT column with no NOT NULL constraint.
	NullableInt Type = &PrimitiveType{TypeCode: TypeCodeInt, Nullable: true}
	// NotNullInt is INT NOT NULL — typical PRIMARY KEY column shape.
	NotNullInt Type = &PrimitiveType{TypeCode: TypeCodeInt, Nullable: false}

	// NullableLong is LONG NULL (BIGINT default).
	NullableLong Type = &PrimitiveType{TypeCode: TypeCodeLong, Nullable: true}
	// NotNullLong is LONG NOT NULL.
	NotNullLong Type = &PrimitiveType{TypeCode: TypeCodeLong, Nullable: false}

	// NullableFloat is FLOAT NULL.
	NullableFloat Type = &PrimitiveType{TypeCode: TypeCodeFloat, Nullable: true}
	// NotNullFloat is FLOAT NOT NULL.
	NotNullFloat Type = &PrimitiveType{TypeCode: TypeCodeFloat, Nullable: false}

	// NullableDouble is DOUBLE NULL.
	NullableDouble Type = &PrimitiveType{TypeCode: TypeCodeDouble, Nullable: true}
	// NotNullDouble is DOUBLE NOT NULL.
	NotNullDouble Type = &PrimitiveType{TypeCode: TypeCodeDouble, Nullable: false}

	// NullableString is STRING NULL (VARCHAR default).
	NullableString Type = &PrimitiveType{TypeCode: TypeCodeString, Nullable: true}
	// NotNullString is STRING NOT NULL.
	NotNullString Type = &PrimitiveType{TypeCode: TypeCodeString, Nullable: false}

	// NullableBoolean is BOOLEAN NULL.
	NullableBoolean Type = &PrimitiveType{TypeCode: TypeCodeBoolean, Nullable: true}
	// NotNullBoolean is BOOLEAN NOT NULL.
	NotNullBoolean Type = &PrimitiveType{TypeCode: TypeCodeBoolean, Nullable: false}

	// NullableBytes is BYTES NULL.
	NullableBytes Type = &PrimitiveType{TypeCode: TypeCodeBytes, Nullable: true}
	// NotNullBytes is BYTES NOT NULL.
	NotNullBytes Type = &PrimitiveType{TypeCode: TypeCodeBytes, Nullable: false}

	// NullableUuid is UUID NULL — 16-byte primitive, NOT a structured
	// type in fdb-relational's grammar (RelationalParser.g4 lists UUID
	// among primitiveType siblings).
	NullableUuid Type = &PrimitiveType{TypeCode: TypeCodeUuid, Nullable: true}
	// NotNullUuid is UUID NOT NULL.
	NotNullUuid Type = &PrimitiveType{TypeCode: TypeCodeUuid, Nullable: false}

	// NullableVersion is VERSION NULL — fdb-record-layer's 12-byte
	// FDBRecordVersion (10-byte global versionstamp + 2-byte local).
	NullableVersion Type = &PrimitiveType{TypeCode: TypeCodeVersion, Nullable: true}
	// NotNullVersion is VERSION NOT NULL.
	NotNullVersion Type = &PrimitiveType{TypeCode: TypeCodeVersion, Nullable: false}

	// NullableDate is DATE NULL.
	NullableDate Type = &PrimitiveType{TypeCode: TypeCodeDate, Nullable: true}
	// NotNullDate is DATE NOT NULL.
	NotNullDate Type = &PrimitiveType{TypeCode: TypeCodeDate, Nullable: false}

	// NullableTimestamp is TIMESTAMP NULL.
	NullableTimestamp Type = &PrimitiveType{TypeCode: TypeCodeTimestamp, Nullable: true}
	// NotNullTimestamp is TIMESTAMP NOT NULL.
	NotNullTimestamp Type = &PrimitiveType{TypeCode: TypeCodeTimestamp, Nullable: false}

	// NullType is the type of the NULL literal — always nullable
	// (a NULL is by definition not a value of a specific type, but
	// can be assigned to any nullable column). Distinct from
	// UnknownType: NULL has a concrete code, UNKNOWN doesn't.
	NullType Type = &PrimitiveType{TypeCode: TypeCodeNull, Nullable: true}

	// UnknownType is the placeholder for "type not yet inferred" —
	// used by Value impls that don't yet have a real type computed.
	UnknownType Type = &PrimitiveType{TypeCode: TypeCodeUnknown, Nullable: true}

	// NoneType is the type of the untyped empty array literal `[]`.
	// Identity-promotes to any ARRAY type without changing
	// nullability — when an empty array appears in a context that
	// expects ARRAY<T>, NONE adopts T as its element type.
	// Always non-nullable. Mirrors Java's `Type.NONE`.
	NoneType Type = &PrimitiveType{TypeCode: TypeCodeNone, Nullable: false}

	// AnyType is the universal supertype — every Type is assignable
	// to it. Used by quantifiers and pre-resolution placeholders
	// where a concrete type isn't known at construction. Always
	// nullable. Mirrors Java's `Type.ANY`.
	AnyType Type = &PrimitiveType{TypeCode: TypeCodeAny, Nullable: true}
)

// --- AnyRecord -----------------------------------------------------

// anyRecordType is Java's Type.AnyRecord: an exact, erased RECORD type used
// when a scan can return records of more than one concrete shape. It is a
// distinct concrete type rather than an empty RecordType: RECORD<> says the
// row is known to have zero fields, while AnyRecord says its field layout is
// deliberately unavailable until a type filter above the scan refines it.
//
// The concrete type and its sole field are private, and the implementation is
// a value, not a pointer. A Type handed to a caller is therefore immutable by
// construction rather than merely protected by defensive slice copies.
type anyRecordType struct {
	nullable bool
}

// NewAnyRecordType constructs an exact erased RECORD type. Unlike AnyType and
// UnknownType, AnyRecord has a fully decided identity (RECORD plus
// nullability), so exact type snapshots and QOV boundaries can safely admit
// it. Its erased field layout still cannot be used to resolve a FieldValue.
func NewAnyRecordType(nullable bool) Type {
	return anyRecordType{nullable: nullable}
}

// Code implements Type. AnyRecord is a RECORD, matching Java's
// Type.AnyRecord.getTypeCode().
func (anyRecordType) Code() TypeCode { return TypeCodeRecord }

// IsNullable implements Type.
func (a anyRecordType) IsNullable() bool { return a.nullable }

// Equals implements Type. The private concrete-kind check is load-bearing:
// an AnyRecord is never equal to a concrete RecordType, including RECORD<>.
func (a anyRecordType) Equals(other Type) bool {
	o, ok := other.(anyRecordType)
	return ok && a.nullable == o.nullable
}

// String implements Type. Java renders Type.AnyRecord as RECORD because the
// absent shape, rather than a synthetic field list, is the salient fact.
func (anyRecordType) String() string { return TypeCodeRecord.String() }

// --- Shape predicates (free functions over Type) ------------------
//
// Mirror Java's default methods on Type (isNull, isPrimitive,
// isArray, isRecord, isEnum, isUuid). Free functions so callers can
// compose without forcing every Type impl to gain a default-method
// implementation. nil t safely returns false.

// IsNull reports whether t is the NULL literal's type (TypeCodeNull).
// Mirrors Java's `Type.isNull()`.
func IsNull(t Type) bool {
	return t != nil && t.Code() == TypeCodeNull
}

// IsNone reports whether t is the NONE type (untyped empty array).
// Mirrors Java's `Type.isNone()`.
func IsNone(t Type) bool {
	return t != nil && t.Code() == TypeCodeNone
}

// IsAny reports whether t is the universal supertype.
// Mirrors Java's `Type.isAny()`.
func IsAny(t Type) bool {
	return t != nil && t.Code() == TypeCodeAny
}

// IsUnresolved reports whether t is one of the placeholder types
// (UNKNOWN / NULL / NONE / ANY) — i.e. the type isn't a concrete
// shape that can carry data on its own. Mirrors Java's
// `Type.isUnresolved()`.
func IsUnresolved(t Type) bool {
	if t == nil {
		return true
	}
	switch t.Code() {
	case TypeCodeUnknown, TypeCodeNull, TypeCodeNone, TypeCodeAny:
		return true
	}
	return false
}

// IsArray reports whether t is an ARRAY (concrete or erased).
// Mirrors Java's `Type.isArray()`.
func IsArray(t Type) bool {
	return t != nil && t.Code() == TypeCodeArray
}

// IsRecord reports whether t is a RECORD.
// Mirrors Java's `Type.isRecord()`.
func IsRecord(t Type) bool {
	return t != nil && t.Code() == TypeCodeRecord
}

// IsEnum reports whether t is an ENUM.
// Mirrors Java's `Type.isEnum()`.
func IsEnum(t Type) bool {
	return t != nil && t.Code() == TypeCodeEnum
}

// IsUuid reports whether t is a UUID.
// Mirrors Java's `Type.isUuid()`.
func IsUuid(t Type) bool {
	return t != nil && t.Code() == TypeCodeUuid
}

// IsRelation reports whether t is a RELATION.
// Mirrors Java's `Type.isRelation()`.
func IsRelation(t Type) bool {
	return t != nil && t.Code() == TypeCodeRelation
}

// --- Nullability helpers ------------------------------------------

// WithNullability returns a Type with the same shape as t but the
// given nullability. For PrimitiveType it returns one of the
// canonical singletons; for structured types it returns a new
// instance. nil t returns nil. Mirrors Java's
// Type.withNullability(boolean).
//
// Used by callers that derive a Type from a parent context (e.g.
// "the result of LEFT JOIN's right side is the right table's row
// type but nullable") without having to manually clone-and-mutate.
func WithNullability(t Type, nullable bool) Type {
	if t == nil {
		return nil
	}
	if t.IsNullable() == nullable {
		return t
	}
	switch tt := t.(type) {
	case anyRecordType:
		return anyRecordType{nullable: nullable}
	case *PrimitiveType:
		// Canonical singleton when one exists, else a fresh
		// PrimitiveType.
		switch tt.TypeCode {
		case TypeCodeBoolean:
			if nullable {
				return NullableBoolean
			}
			return NotNullBoolean
		case TypeCodeInt:
			if nullable {
				return NullableInt
			}
			return NotNullInt
		case TypeCodeLong:
			if nullable {
				return NullableLong
			}
			return NotNullLong
		case TypeCodeFloat:
			if nullable {
				return NullableFloat
			}
			return NotNullFloat
		case TypeCodeDouble:
			if nullable {
				return NullableDouble
			}
			return NotNullDouble
		case TypeCodeString:
			if nullable {
				return NullableString
			}
			return NotNullString
		case TypeCodeBytes:
			if nullable {
				return NullableBytes
			}
			return NotNullBytes
		case TypeCodeUuid:
			if nullable {
				return NullableUuid
			}
			return NotNullUuid
		case TypeCodeVersion:
			if nullable {
				return NullableVersion
			}
			return NotNullVersion
		case TypeCodeNone:
			// NONE is the type of the untyped empty array `[]` —
			// always non-nullable per Java's contract. Asking for a
			// nullable NONE is a programming error.
			if nullable {
				panic("WithNullability: NONE type cannot be nullable")
			}
			return NoneType
		case TypeCodeAny:
			// ANY is always nullable per Java's contract. Asking for
			// a non-nullable ANY is a programming error.
			if !nullable {
				panic("WithNullability: ANY type must be nullable")
			}
			return AnyType
		}
		return &PrimitiveType{TypeCode: tt.TypeCode, Nullable: nullable}
	case *RecordType:
		// Legs carries the buried-leg boundary metadata — dropping
		// it on the nullability flip silently strips a clustered outer-join
		// leg's dotted-read windows (the null-supplying wrap is exactly
		// where the flip happens).
		return &RecordType{RecordName: tt.RecordName, Nullable: nullable, Fields: tt.Fields, Legs: tt.Legs}
	case *VectorType:
		return NewVectorType(nullable, tt.Precision, tt.Dimensions)
	case *ArrayType:
		return &ArrayType{Nullable: nullable, ElementType: tt.ElementType}
	case *EnumType:
		return &EnumType{EnumName: tt.EnumName, Nullable: nullable, Values: tt.Values, StorageName: tt.StorageName}
	case *RelationType:
		// RELATION is always non-nullable per Java's contract. Asking
		// to flip to nullable is a programming error — fail loud.
		if nullable {
			panic("WithNullability: RelationType cannot be nullable")
		}
		return tt
	}
	// Unknown impl — fall back to whatever the original was. Future
	// impls should add their own arm here.
	return t
}
