// Portions derived from FoundationDB Record Layer (KeyBuilder.java,
// RecordTypeTable.java, RelationalDirectAccessStatement.java,
// EmbeddedRelationalStatement.java, and others),
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// buildDirectKey is Java's KeyBuilder.buildKey(Map, failOnIncompleteKey)
// (KeyBuilder.java:61-98): the key's (a primary key's or an index's; scannable
// names it in messages) components in order, the record
// type's key for a record-type component and the named column's value
// otherwise. With failOnIncompleteKey every component must be given; without
// it the given components must be a prefix. A name the key does not use is
// refused.
func buildDirectKey(rt *recordlayer.RecordType, keyExpr recordlayer.KeyExpression, scannable string, columns map[string]any, failOnIncompleteKey bool) (tuple.Tuple, error) {
	components, err := directKeyComponents(keyExpr)
	if err != nil {
		return nil, err
	}
	notPicked := make(map[string]bool, len(columns))
	for name := range columns {
		notPicked[name] = true
	}
	fields := make([]any, len(components))
	for i, component := range components {
		if component == "" {
			fields[i] = rt.GetRecordTypeKey()
			continue
		}
		if v, ok := columns[component]; ok && v != nil {
			delete(notPicked, component)
			fields[i] = directKeyValue(v)
		}
	}
	if failOnIncompleteKey {
		for i, f := range fields {
			if f == nil {
				return nil, api.NewErrorf(api.ErrCodeInvalidParameter, "Cannot form incomplete key: missing key at position <%d>", i)
			}
		}
	}
	if len(notPicked) > 0 {
		names := make([]string, 0, len(notPicked))
		for name := range notPicked {
			names = append(names, name)
		}
		return nil, api.NewErrorf(api.ErrCodeInvalidParameter, "Unknown keys for %s, unknown keys: <%s>",
			scannable, strings.Join(names, ","))
	}
	for len(fields) > 0 && fields[len(fields)-1] == nil {
		fields = fields[:len(fields)-1]
	}
	for i, f := range fields {
		if f == nil {
			return nil, api.NewErrorf(api.ErrCodeInvalidParameter, "Cannot form key: missing key at position <%d>", i)
		}
	}
	key := make(tuple.Tuple, len(fields))
	for i, f := range fields {
		key[i] = f
	}
	return key, nil
}

// directKeyComponents flattens a key into its components, the empty string
// standing for the record-type key (KeyBuilder.flattenKeys): a key-with-value
// key contributes the components before its split point, a grouping key all
// of its components. A nested key is refused: Java's flattenKeys re-pushes a
// NestingKeyExpression's normalization, itself, and never terminates.
func directKeyComponents(key recordlayer.KeyExpression) ([]string, error) {
	switch k := key.(type) {
	case *recordlayer.RecordTypeKeyExpression:
		return []string{""}, nil
	case *recordlayer.FieldKeyExpression:
		return k.FieldNames(), nil
	case *recordlayer.CompositeKeyExpression:
		var out []string
		for _, child := range k.SubKeyExpressions() {
			sub, err := directKeyComponents(child)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		return out, nil
	case *recordlayer.KeyWithValueExpression:
		return directNormalizedComponents(recordlayer.NormalizeKeyForPositions(k.InnerKey())[:k.SplitPoint()])
	case *recordlayer.GroupingKeyExpression:
		return directNormalizedComponents(recordlayer.NormalizeKeyForPositions(k))
	}
	return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation, "direct access over key %T", key)
}

func directNormalizedComponents(keys []recordlayer.KeyExpression) ([]string, error) {
	var out []string
	for _, child := range keys {
		sub, err := directKeyComponents(child)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

// directKeyValue is a key column's value as a tuple element.
func directKeyValue(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case float32:
		return float64(x)
	case uuid.UUID:
		return tuple.UUID(x)
	}
	return v
}

// structToRecord converts a struct to a record of desc: Java's
// RecordTypeTable.toDynamicMessage (RecordTypeTable.java:187-286). Each
// attribute names a field; a NULL attribute leaves its field unset; an enum
// takes its value's name; a UUID takes its two-word message (#4243); a struct
// converts recursively, an array element by element.
func structToRecord(st api.Struct, desc protoreflect.MessageDescriptor) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(desc)
	md := st.MetaData()
	for i := 1; i <= md.AttributeCount(); i++ {
		name, err := md.AttributeName(i)
		if err != nil {
			return nil, err
		}
		fd := directField(desc, name)
		if fd == nil {
			return nil, api.NewErrorf(api.ErrCodeInvalidParameter, "Cannot find column name: %s", name)
		}
		v, err := st.Attribute(i)
		if err != nil {
			return nil, err
		}
		if v == nil {
			continue
		}
		pv, err := directFieldValue(fd, v)
		if err != nil {
			if apiErr := (*api.Error)(nil); errors.As(err, &apiErr) {
				return nil, err
			}
			typeName, _ := md.AttributeTypeName(i)
			return nil, api.WrapErrorf(err, api.ErrCodeCannotConvertType,
				"Unexpected Column type %s for column %s", typeName, name)
		}
		msg.Set(fd, pv)
	}
	return msg, nil
}

// directField is the field an attribute name names: the field of that name,
// or of its storage name when the name needs escaping.
func directField(desc protoreflect.MessageDescriptor, name string) protoreflect.FieldDescriptor {
	if fd := desc.Fields().ByName(protoreflect.Name(name)); fd != nil {
		return fd
	}
	if stored, err := protoname.ToProtoBufCompliantName(name); err == nil {
		return desc.Fields().ByName(protoreflect.Name(stored))
	}
	return nil
}

// directFieldValue converts one non-NULL attribute to fd's value.
func directFieldValue(fd protoreflect.FieldDescriptor, v any) (protoreflect.Value, error) {
	if inner, wrapped, ok := values.EffectiveListField(fd); ok {
		var elems []any
		switch a := v.(type) {
		case api.Array:
			elems = a.Elements()
		case []any:
			elems = a
		default:
			return protoreflect.Value{}, api.NewErrorf(api.ErrCodeCannotConvertType,
				"Field Type expected to be of Type ARRAY but is actually %s", fd.Kind())
		}
		var list protoreflect.List
		var result protoreflect.Value
		if wrapped {
			wrapper, l := values.NewWrappedArrayMessage(fd)
			list, result = l, protoreflect.ValueOfMessage(wrapper)
		} else {
			lv := dynamicpb.NewMessage(fd.ContainingMessage()).NewField(fd)
			list, result = lv.List(), lv
		}
		for _, e := range elems {
			if e == nil {
				return protoreflect.Value{}, api.NewError(api.ErrCodeUnsupportedOperation, (&values.NullArrayElementError{}).Error())
			}
			pv, err := directElementValue(inner, e)
			if err != nil {
				return protoreflect.Value{}, err
			}
			list.Append(pv)
		}
		return result, nil
	}
	return directElementValue(fd, v)
}

// directElementValue converts one non-repeated value to fd's value.
func directElementValue(fd protoreflect.FieldDescriptor, v any) (protoreflect.Value, error) {
	if fd.Kind() == protoreflect.EnumKind {
		name, ok := v.(string)
		if !ok {
			return protoreflect.Value{}, fmt.Errorf("enum value %T", v)
		}
		n, err := values.StringToEnumNumber(fd.Enum(), name)
		if err != nil {
			return protoreflect.Value{}, api.NewErrorf(api.ErrCodeCannotConvertType, "Invalid enum value: %s", name)
		}
		return protoreflect.ValueOfEnum(protoreflect.EnumNumber(n)), nil
	}
	if st, ok := v.(api.Struct); ok {
		if fd.Kind() != protoreflect.MessageKind {
			return protoreflect.Value{}, fmt.Errorf("struct into a %s field", fd.Kind())
		}
		nested, err := structToRecord(st, fd.Message())
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfMessage(nested), nil
	}
	switch x := v.(type) {
	case uuid.UUID:
		v = [16]byte(x)
	case int:
		v = int64(x)
	case int32:
		v = int64(x)
	case int16:
		v = int64(x)
	case int8:
		v = int64(x)
	case float32:
		v = float64(x)
	}
	return functions.ConvertElementToProtoValue(fd, v)
}
