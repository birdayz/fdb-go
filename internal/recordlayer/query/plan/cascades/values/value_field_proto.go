// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"encoding/binary"

	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/internal/unicode15"
)

// uuidProtoMessageName is the fully-qualified tuple_fields.UUID message —
// UUID columns store as this message and surface as a neutral [16]byte (see
// protoScalarToRowValue). Kept equal to the executor's constant of the same
// name (query_result.go); a mismatch is a lockstep break.
const uuidProtoMessageName = "com.apple.foundationdb.record.UUID"

// ProtoFieldReadsValue is the presence rule by which a query reads a record's
// field: a repeated field is always read (as its list), a singular one only
// when it is set, and is otherwise NULL. Set is protobuf-java's hasField for
// either kind of presence, so an implicit-presence (proto3) field at its
// default is NULL.
//
// An unset proto2 field that declares a default is NULL too, though Java's
// field reader, MessageHelpers.getFieldOnMessage (MessageHelpers.java:124-142),
// reads the default: a query never hands it the stored record.
// QueryResult.fromQueriedRecord (QueryResult.java:256-281) first copies the
// record into a message of the plan's type (MessageHelpers.deepCopyMessage,
// which copies getAllFields, the set fields), whose descriptor, generated from
// the type, declares no default. Measured through SQL on both engines
// (conformance "WS-J an unset field with a declared default reads as the
// target reads it"): SELECT *, a projection and a predicate all read NULL.
func ProtoFieldReadsValue(m protoreflect.Message, fd protoreflect.FieldDescriptor) bool {
	return fd.IsList() || fd.IsMap() || m.Has(fd)
}

// protoFieldByName reads one field of a proto message by SQL identifier,
// converting to the engine's row-value domain exactly as the executor's
// record→row layer (protoFieldToGo) does. found=false when the descriptor
// has no such field; a field ProtoFieldReadsValue does not read returns
// (nil, true), SQL NULL.
func protoFieldByName(m protoreflect.Message, name string) (any, bool) {
	fields := m.Descriptor().Fields()
	// Builder-emitted descriptors carry UPPER field names, Java's stored
	// protos lower/snake — try the SQL identifier verbatim, its lower-case,
	// then a full case-insensitive scan (both real shapes hit within these).
	fd := fields.ByName(protoreflect.Name(name))
	if fd == nil {
		fd = fields.ByName(protoreflect.Name(unicode15.ToLowerString(name)))
	}
	if fd == nil {
		for i := 0; i < fields.Len(); i++ {
			if f := fields.Get(i); unicode15.EqualFold(string(f.Name()), name) {
				fd = f
				break
			}
		}
	}
	if fd == nil {
		// The descriptor's field names are ESCAPED
		// (protoname.ToProtoBufCompliantName, applied wherever a descriptor is
		// emitted from a SQL identifier), and the escaping is not
		// case-insensitivity — it REWRITES characters: `a$b` is stored as
		// `a__1b`, `a.b` as `a__2b`, `a__b` as `a__0b`. None of the three
		// attempts above can reach those, so a field whose identifier the
		// escaper mangles would resolve to "no such field" and, for an
		// unpinned path, read back as a silent NULL.
		//
		// An escaper error means the identifier could never have produced a
		// field name in the first place, so there is nothing to match.
		if escaped, err := protoname.ToProtoBufCompliantName(name); err == nil && escaped != name {
			fd = fields.ByName(protoreflect.Name(escaped))
			if fd == nil {
				for i := 0; i < fields.Len(); i++ {
					if f := fields.Get(i); unicode15.EqualFold(string(f.Name()), escaped) {
						fd = f
						break
					}
				}
			}
		}
	}
	if fd == nil {
		return nil, false
	}
	if !ProtoFieldReadsValue(m, fd) {
		return nil, true
	}
	return ProtoFieldToRowValue(fd, m.Get(fd)), true
}

// ProtoFieldToRowValue converts one proto FIELD value to the engine's
// row-value domain — the SINGLE conversion both the executor's record→row
// materialization and this package's struct descent use (exported so the two
// cannot drift; the executor's protoFieldToGo delegates here). Repeated
// fields become []any (a downstream Explode's collection); a proto map stays
// its raw Go value; scalars and UUID/message leaves go through
// protoScalarToRowValue.
func ProtoFieldToRowValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	if fd.IsList() {
		list := v.List()
		out := make([]any, list.Len())
		for i := 0; i < list.Len(); i++ {
			out[i] = protoScalarToRowValue(fd, list.Get(i))
		}
		return out
	}
	if fd.IsMap() {
		return v.Interface()
	}
	// A NullableArrayWrapper column reads through the wrapper as the array
	// it stores: a PRESENT wrapper with an empty list is [] (distinct from
	// SQL NULL, which is the ABSENT field — the caller's presence check).
	if inner, wrapped, ok := EffectiveListField(fd); ok && wrapped {
		list := v.Message().Get(inner).List()
		out := make([]any, list.Len())
		for i := 0; i < list.Len(); i++ {
			out[i] = protoScalarToRowValue(inner, list.Get(i))
		}
		return out
	}
	return protoScalarToRowValue(fd, v)
}

// protoScalarToRowValue converts one proto value to the engine's row-value
// domain — the values-layer twin of the executor's fieldProtoToGo
// (query_result.go), kept in lockstep; a divergence surfaces as a
// comparison-type mismatch. Notably a UUID field surfaces as the neutral
// [16]byte (msb‖lsb) the executor uses so a struct-nested UUID compares and
// index-packs identically to a top-level UUID column; nested non-UUID
// messages stay raw for further descent; repeated fields are handled by the
// caller (protoFieldByName), which keeps them as lists for a downstream
// Explode.
func protoScalarToRowValue(fd protoreflect.FieldDescriptor, v protoreflect.Value) any {
	if k := fd.Kind(); k == protoreflect.MessageKind || k == protoreflect.GroupKind {
		msg := v.Message()
		if string(msg.Descriptor().FullName()) == uuidProtoMessageName {
			return uuidMessageToRowBytes(msg)
		}
		return msg.Interface()
	}
	return ProtoScalarKindToRowValue(fd.Kind(), v)
}

// ProtoScalarKindToRowValue is the kind-keyed scalar conversion (no UUID/
// message handling — that needs the descriptor, see protoScalarToRowValue).
// Exported as the single source of truth the executor's kind-based conversion
// calls directly, so the record→row and struct-descent conversions cannot drift
// on the scalar arms.
func ProtoScalarKindToRowValue(kind protoreflect.Kind, v protoreflect.Value) any {
	switch kind {
	case protoreflect.BoolKind:
		return v.Bool()
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return v.Int()
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		// protobuf-java hands Java a SIGNED Integer for a 32-bit unsigned field,
		// so a value >= 2^31 is negative in the target; the key evaluator reads it
		// the same way (recordlayer key_expression.go), and so does every row.
		return int64(int32(uint32(v.Uint()))) //nolint:gosec
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		// A signed Long in the target: the same 64 bits.
		return int64(v.Uint()) //nolint:gosec
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return v.Float()
	case protoreflect.StringKind:
		return v.String()
	case protoreflect.BytesKind:
		return v.Bytes()
	case protoreflect.EnumKind:
		return int64(v.Enum())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return v.Message().Interface()
	default:
		return v.Interface()
	}
}

// uuidMessageToRowBytes reads a tuple_fields.UUID message (most/least
// significant bits) into a neutral 16-byte array, msb‖lsb big-endian — the
// same layout the executor's uuidMessageToBytes produces (kept in lockstep).
func uuidMessageToRowBytes(msg protoreflect.Message) [16]byte {
	fields := msg.Descriptor().Fields()
	mostFD := fields.ByName("most_significant_bits")
	leastFD := fields.ByName("least_significant_bits")
	var b [16]byte
	if mostFD == nil || leastFD == nil {
		return b
	}
	binary.BigEndian.PutUint64(b[0:8], uint64(msg.Get(mostFD).Int()))   //nolint:gosec
	binary.BigEndian.PutUint64(b[8:16], uint64(msg.Get(leastFD).Int())) //nolint:gosec
	return b
}
