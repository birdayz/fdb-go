// Portions derived from FoundationDB Record Layer (
// MetaDataEvolutionValidator.java, RecordMetaData.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"

	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/protoscope"
)

type descriptorPair struct {
	old, new protoreflect.MessageDescriptor
}

func (v *MetaDataEvolutionValidator) validateMessageDescriptor(
	oldDesc, newDesc protoreflect.MessageDescriptor,
	seen map[descriptorPair]bool,
) error {
	if oldDesc == newDesc {
		return nil
	}
	if oldDesc == nil || newDesc == nil {
		return &MetaDataEvolutionError{Message: "message descriptor presence changed"}
	}
	pair := descriptorPair{old: oldDesc, new: newDesc}
	if seen[pair] {
		return nil
	}
	seen[pair] = true

	// Check proto syntax/edition hasn't changed.
	// Matches Java's MetaDataEvolutionValidator.validateProtoSyntax() (lines 255-260).
	if err := validateProtoSyntax(oldDesc, newDesc); err != nil {
		return err
	}

	// Check all old fields still exist
	oldFields := oldDesc.Fields()
	newFields := newDesc.Fields()
	for i := 0; i < oldFields.Len(); i++ {
		oldField := oldFields.Get(i)
		newField := newFields.ByNumber(oldField.Number())
		if newField == nil {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("field removed from message descriptor (field=%q, number=%d, message=%q)",
					oldField.Name(), oldField.Number(), oldDesc.FullName()),
			}
		}

		if err := v.validateField(oldField, newField, oldDesc.FullName(), seen); err != nil {
			return err
		}
	}

	// Check for new required fields (proto2 only)
	for i := 0; i < newFields.Len(); i++ {
		newField := newFields.Get(i)
		if oldFields.ByNumber(newField.Number()) != nil {
			continue // Existing field
		}
		if newField.Cardinality() == protoreflect.Required {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("required field added to record type (field=%q, message=%q)",
					newField.Name(), newDesc.FullName()),
			}
		}
	}

	return nil
}

func (v *MetaDataEvolutionValidator) validateField(
	oldField, newField protoreflect.FieldDescriptor,
	msgName protoreflect.FullName,
	seen map[descriptorPair]bool,
) error {
	oldDeprecated := fieldDeprecated(oldField)
	newDeprecated := fieldDeprecated(newField)

	// Name check. A rename (same number, new name) is allowed only if we allow all
	// field renames, or we allow deprecated-field renames and either side is deprecated
	// (so a name change is fine both when deprecating and un-deprecating). Matches Java's
	// MetaDataEvolutionValidator.validateField lines 282-294.
	if string(oldField.Name()) != string(newField.Name()) {
		if !(v.allowFieldRenames || (v.allowDeprecatedFieldRenames && (oldDeprecated || newDeprecated))) {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("field renamed (old=%q, new=%q, message=%q)",
					oldField.Name(), newField.Name(), msgName),
			}
		}
	}

	// A field that was deprecated must stay deprecated unless explicitly allowed.
	// Matches Java's MetaDataEvolutionValidator.validateField line 296.
	if !v.allowUndeprecatingFields && oldDeprecated && !newDeprecated {
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("field is no longer deprecated (field=%q, message=%q)", oldField.Name(), msgName),
		}
	}

	// Then Java's order (MetaDataEvolutionValidator.java:300-328): the type,
	// then the label, then the enum values and the message. The type check
	// allows only int32 to int64 and sint32 to sint64 (validateTypeChange).
	if oldField.Kind() != newField.Kind() && !isSafeTypePromotion(oldField.Kind(), newField.Kind()) {
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("field type changed (field=%q, message=%q, old=%s, new=%s)",
				oldField.Name(), msgName, oldField.Kind(), newField.Kind()),
		}
	}

	// The label, as Java checks it: a required field must stay required and a
	// repeated one repeated, and a field must keep whether it tracks presence.
	// An optional field made required keeps its presence and is admitted, as
	// Java admits it; Go refused every change of cardinality.
	switch {
	case oldField.Cardinality() == protoreflect.Required && newField.Cardinality() != protoreflect.Required:
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("required field is no longer required (field=%q, message=%q, now %s)",
				oldField.Name(), msgName, cardinalityString(newField.Cardinality())),
		}
	case oldField.Cardinality() == protoreflect.Repeated && newField.Cardinality() != protoreflect.Repeated:
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("repeated field is no longer repeated (field=%q, message=%q, now %s)",
				oldField.Name(), msgName, cardinalityString(newField.Cardinality())),
		}
	case oldField.HasPresence() != newField.HasPresence():
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("field changed whether default values are stored if set explicitly (field=%q, message=%q)",
				oldField.Name(), msgName),
		}
	}

	// Enum validation
	if oldField.Kind() == protoreflect.EnumKind && newField.Kind() == protoreflect.EnumKind {
		if err := v.validateEnum(oldField.Enum(), newField.Enum()); err != nil {
			return err
		}
	}

	// Recurse into nested messages
	if (oldField.Kind() == protoreflect.MessageKind || oldField.Kind() == protoreflect.GroupKind) && newField.Message() != nil {
		return v.validateMessageDescriptor(oldField.Message(), newField.Message(), seen)
	}

	return nil
}

func (v *MetaDataEvolutionValidator) validateEnum(
	oldEnum, newEnum protoreflect.EnumDescriptor,
) error {
	oldValues := oldEnum.Values()
	newValues := newEnum.Values()

	for i := 0; i < oldValues.Len(); i++ {
		oldVal := oldValues.Get(i)
		newVal := newValues.ByNumber(oldVal.Number())
		if newVal == nil {
			return &MetaDataEvolutionError{
				Message: fmt.Sprintf("enum removes value (enum=%q, value=%q, number=%d)",
					protoscope.JavaFullName(oldEnum), oldVal.Name(), oldVal.Number()),
			}
		}
	}
	return nil
}

// isSafeTypePromotion checks if a field type change is safe (widening only).
// Matches Java's MetaDataEvolutionValidator.validateTypeChange().
func isSafeTypePromotion(old, new protoreflect.Kind) bool {
	// int32 → int64 is safe
	if old == protoreflect.Int32Kind && new == protoreflect.Int64Kind {
		return true
	}
	// sint32 → sint64 is safe
	if old == protoreflect.Sint32Kind && new == protoreflect.Sint64Kind {
		return true
	}
	return false
}

func cardinalityString(c protoreflect.Cardinality) string {
	switch c {
	case protoreflect.Required:
		return "required"
	case protoreflect.Optional:
		return "optional"
	case protoreflect.Repeated:
		return "repeated"
	default:
		return c.String()
	}
}

// validateProtoSyntax checks that the old and new message descriptors use the same
// proto syntax and edition. Matches Java's MetaDataEvolutionValidator.validateProtoSyntax().
func validateProtoSyntax(oldDesc, newDesc protoreflect.MessageDescriptor) error {
	oldFile := protodesc.ToFileDescriptorProto(oldDesc.ParentFile())
	newFile := protodesc.ToFileDescriptorProto(newDesc.ParentFile())
	if oldFile.GetSyntax() != newFile.GetSyntax() || oldFile.GetEdition() != newFile.GetEdition() {
		return &MetaDataEvolutionError{
			Message: fmt.Sprintf("message descriptor proto syntax changed (record type=%q)", oldDesc.Name()),
		}
	}
	return nil
}
