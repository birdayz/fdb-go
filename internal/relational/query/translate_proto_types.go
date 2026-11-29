// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
)

// TargetTypeForFD is the DML TARGET type of a column: the type a row
// constructor is pushed down against, Java's `targetField.getFieldType()`
// in ExpressionVisitor.parseRecordField (ExpressionVisitor.java:969). Unlike
// FieldTypeForFD (below) it descends: a struct column states its
// values.RecordType (named after the declared struct, fields in descriptor
// order), an array column its values.ArrayType with a real element type.
//
// The two are separate on purpose and the separation is temporary in the
// design, not in intent: FieldTypeForFD types the FLOWED scan row, where
// collapsing structs and arrays to UnknownType is load-bearing today (the
// anchored-leg column types, index-on-source, derived unnest all read that
// collapse). RFC-204 §4.4/§4.5 unify them by making the flowed row carry the
// nested types; until the query surface and metadata pipeline can consume
// that, widening FieldTypeForFD would change plan-time typing for every
// query rather than for DML alone.
func TargetTypeForFD(fd protoreflect.FieldDescriptor) values.Type {
	if list, wrapped, ok := values.EffectiveListField(fd); ok {
		// A NULLABLE array is stored wrapped; the ELEMENT type comes from
		// the wrapper's repeated field either way, so both shapes state the
		// same SQL type. Nullability follows the storage shape: a flat
		// repeated field is the NOT NULL array.
		//
		// The element is typed by TargetElementType, NOT by recursing into
		// TargetTypeForFD: the repeated field IS its own effective list
		// field, so recursing would descend forever.
		return values.NewArrayType(wrapped, TargetElementType(list))
	}
	return TargetElementType(fd)
}

// TargetElementType types what a field descriptor's VALUE is, with
// repetition already accounted for by the caller: applied to an array
// column's repeated field it yields the ELEMENT type, applied to a scalar or
// struct field it yields that field's type. Struct fields recurse through
// TargetTypeForFD, because a struct's fields are slots (an array field
// inside a struct is an array), not elements.
func TargetElementType(fd protoreflect.FieldDescriptor) values.Type {
	if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() {
		if msg := fd.Message(); msg != nil &&
			string(msg.FullName()) != functions.UUIDProtoMessageName &&
			!values.IsWrappedArrayDescriptor(msg) {
			fields := make([]values.Field, msg.Fields().Len())
			for i := range fields {
				sub := msg.Fields().Get(i)
				fields[i] = TargetField(sub, i)
			}
			return values.NewRecordType(string(msg.Name()), true, fields)
		}
	}
	return scalarTypeForKind(fd)
}

// TargetField is a struct field as Java's Type.Record.Field.fromDescriptor
// (preserving names) has it: the user identifier, the protobuf number and the
// storage name.
func TargetField(fd protoreflect.FieldDescriptor, ordinal int) values.Field {
	f := values.Field{
		Name:      values.FieldNameForProtoField(fd),
		FieldType: TargetTypeForFD(fd),
		Ordinal:   ordinal,
		Index:     int32(fd.Number()),
	}
	f.StorageName = values.ExplicitStorageName(f.Name, string(fd.Name()))
	return f
}

// FieldTypeForFD maps a protoreflect.FieldDescriptor to a values.Type, mirroring
// jdbcTypeNameForFD (internal/relational/embedded/select_helpers.go). Repeated/map
// and non-UUID message fields collapse to values.UnknownType — 7.6 doesn't model
// nested/array element types for the anchored leg columns. Columns are nullable
// (the flowed leg row doesn't carry per-column NOT NULL constraints).
//
// Delegates to values.FieldTypeForProtoField — see that function for why
// exactly one copy of this mapping may exist. The scan leaf typed here and
// the sargable match candidate's layout (executor.PositionalTypeForDescriptor)
// describe the same stored columns and feed the same planner decisions, so
// they must not be able to disagree.
func FieldTypeForFD(fd protoreflect.FieldDescriptor) values.Type {
	return values.FieldTypeForProtoField(fd)
}

// scalarTypeForKind maps a field descriptor's proto KIND to the SQL scalar
// type, ignoring repetition. Shared by FieldTypeForFD (which collapses
// repeated fields before asking) and TargetElementType (which asks about an
// array's element, where the repetition belongs to the array, not the type).
// It is the SAME mapping FieldTypeForFD uses, entered one step earlier —
// values owns both halves so the two can never drift apart.
func scalarTypeForKind(fd protoreflect.FieldDescriptor) values.Type {
	return values.ScalarTypeForProtoKind(fd)
}
