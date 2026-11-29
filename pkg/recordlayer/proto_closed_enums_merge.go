// Portions derived from FoundationDB Record Layer (
// DynamicMessageRecordSerializer.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// merge decodes b into m occurrence by occurrence, as protobuf-java's parser
// reads it: a closed enum's undeclared number is set aside for m's unknown
// fields and never reaches the field, so the field keeps the last declared
// occurrence, a oneof keeps its member, and a message field whose type reaches
// a closed enum is decoded the same way one level down. Every other occurrence
// is merged by protobuf-go, which is Java's reading of it. remaining is the
// number of message levels b may open, m's included.
func (rule javaDecodeRule) merge(b []byte, m protoreflect.Message, r *closedEnumReach, remaining int) error {
	if remaining <= 0 {
		return errJavaRecursion
	}
	opts := proto.UnmarshalOptions{Merge: true, AllowPartial: true, RecursionLimit: remaining, Resolver: rule.resolver}
	md := m.Descriptor()
	plan, r, ok := r.planFor(md)
	if !ok {
		return opts.Unmarshal(b, m.Interface())
	}
	var moved [][]byte
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		vn := protowire.ConsumeFieldValue(num, typ, b[n:])
		if vn < 0 {
			return protowire.ParseError(vn)
		}
		occurrence := b[:n+vn]
		b = b[n+vn:]
		fd := plan.field(num)
		if fd == nil && plan.extensions {
			fd = plan.extensionField(md, num, rule.resolver)
		}
		if fd == nil {
			if err := opts.Unmarshal(occurrence, m.Interface()); err != nil {
				return err
			}
			continue
		}
		set, err := rule.mergeField(m, fd, num, typ, occurrence, occurrence[n:], r, remaining)
		if err != nil {
			return err
		}
		moved = append(moved, set...)
	}
	if len(moved) > 0 {
		unknown := []byte(m.GetUnknown())
		for _, f := range moved {
			unknown = insertUnknownField(unknown, f)
		}
		m.SetUnknown(unknown)
	}
	return nil
}

// mergeField merges one occurrence of a field a plan reads into m, returning
// the unknown fields it sets aside.
func (rule javaDecodeRule) mergeField(m protoreflect.Message, fd protoreflect.FieldDescriptor, num protowire.Number, typ protowire.Type,
	occurrence, value []byte, r *closedEnumReach, remaining int,
) ([][]byte, error) {
	opts := proto.UnmarshalOptions{Merge: true, AllowPartial: true, RecursionLimit: remaining, Resolver: rule.resolver}
	whole := func() ([][]byte, error) { return nil, opts.Unmarshal(occurrence, m.Interface()) }
	switch {
	case fd.IsMap():
		if typ != protowire.BytesType {
			return whole()
		}
		return rule.mergeMapEntry(m, fd, occurrence, value, r, remaining)
	case closedEnumField(fd):
		switch {
		case typ == protowire.VarintType:
			n, _ := protowire.ConsumeVarint(value)
			if declaredEnum(fd, enumNumber(n)) {
				return whole()
			}
			return [][]byte{appendUnknownEnum(nil, num, enumNumber(n))}, nil
		case typ == protowire.BytesType && fd.IsList():
			packed, _ := protowire.ConsumeBytes(value)
			var kept []byte
			var moved [][]byte
			for len(packed) > 0 {
				n, vn := protowire.ConsumeVarint(packed)
				if vn < 0 {
					return whole()
				}
				if declaredEnum(fd, enumNumber(n)) {
					kept = protowire.AppendVarint(kept, n)
				} else {
					moved = append(moved, appendUnknownEnum(nil, num, enumNumber(n)))
				}
				packed = packed[vn:]
			}
			if len(kept) > 0 {
				if err := opts.Unmarshal(protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), kept), m.Interface()); err != nil {
					return nil, err
				}
			}
			return moved, nil
		}
		return whole()
	case fd.Kind() == protoreflect.MessageKind && typ == protowire.BytesType,
		fd.Kind() == protoreflect.GroupKind && typ == protowire.StartGroupType:
		var body []byte
		if typ == protowire.BytesType {
			body, _ = protowire.ConsumeBytes(value)
		} else {
			body, _ = protowire.ConsumeGroup(num, value)
		}
		if fd.IsList() {
			list := m.Mutable(fd).List()
			e := list.NewElement()
			if err := rule.merge(body, e.Message(), r, remaining-1); err != nil {
				return nil, err
			}
			list.Append(e)
			return nil, nil
		}
		sub := m.NewField(fd)
		if err := rule.merge(body, sub.Message(), r, remaining-1); err != nil {
			return nil, err
		}
		if m.Has(fd) {
			proto.Merge(m.Mutable(fd).Message().Interface(), sub.Message().Interface())
		} else {
			m.Set(fd, sub)
		}
		return nil, nil
	}
	return whole()
}

// mergeMapEntry merges one entry of a map whose value is a closed enum or
// reaches one. The key is protobuf-go's reading of the entry; the value is
// Java's: a DynamicMessage entry's value field keeps its last declared
// occurrence and otherwise reads the default, and a message value is decoded
// as merge decodes; a generated class's entry whose last value is undeclared
// goes whole to the unknown fields.
func (rule javaDecodeRule) mergeMapEntry(m protoreflect.Message, fd protoreflect.FieldDescriptor,
	occurrence, value []byte, r *closedEnumReach, remaining int,
) ([][]byte, error) {
	opts := proto.UnmarshalOptions{AllowPartial: true, RecursionLimit: remaining, Resolver: rule.resolver}
	holder := m.New()
	if err := opts.Unmarshal(occurrence, holder.Interface()); err != nil {
		return nil, err
	}
	var key protoreflect.MapKey
	holder.Get(fd).Map().Range(func(k protoreflect.MapKey, _ protoreflect.Value) bool {
		key = k
		return false
	})
	vd := fd.MapValue()
	want := protowire.VarintType
	if vd.Message() != nil {
		want = protowire.BytesType
	}
	// The value occurrences, in order; one of another wire type is an unknown
	// field of the entry, in both engines.
	entry, _ := protowire.ConsumeBytes(value)
	var values [][]byte
	for len(entry) > 0 {
		num, typ, n := protowire.ConsumeTag(entry)
		if n < 0 {
			break
		}
		vn := protowire.ConsumeFieldValue(num, typ, entry[n:])
		if vn < 0 {
			break
		}
		if num == 2 && typ == want {
			values = append(values, entry[n:n+vn])
		}
		entry = entry[n+vn:]
	}
	mp := m.Mutable(fd).Map()
	if closedEnumField(vd) {
		if rule.generated {
			if len(values) > 0 {
				if last, _ := protowire.ConsumeVarint(values[len(values)-1]); !declaredEnum(vd, enumNumber(last)) {
					return [][]byte{append([]byte(nil), occurrence...)}, nil
				}
			}
			mp.Set(key, holder.Get(fd).Map().Get(key))
			return nil, nil
		}
		v := vd.Default()
		for _, raw := range values {
			if n, _ := protowire.ConsumeVarint(raw); declaredEnum(vd, enumNumber(n)) {
				v = protoreflect.ValueOfEnum(enumNumber(n))
			}
		}
		mp.Set(key, v)
		return nil, nil
	}
	v := mp.NewValue()
	for _, raw := range values {
		body, _ := protowire.ConsumeBytes(raw)
		if err := rule.merge(body, v.Message(), r, remaining-2); err != nil {
			return nil, err
		}
	}
	mp.Set(key, v)
	return nil, nil
}

// enumNumber is protobuf-java's readEnum of a varint: its low 32 bits, as an
// int32 (protobuf-go's decode truncates the same way).
func enumNumber(v uint64) protoreflect.EnumNumber {
	return protoreflect.EnumNumber(int32(v))
}

// closedEnumField is protobuf-java's FieldDescriptor.legacyEnumFieldTreatedAsClosed
// (Descriptors.java): an enum field is closed when its enum is, and, in a file
// with dependencies, also when the java feature legacy_closed_enum resolves to
// true for the field, which it does by default in a proto2 file: a proto2
// file's field of an open enum (one a proto3 file declares) is closed in Java.
func closedEnumField(fd protoreflect.FieldDescriptor) bool {
	if fd.Kind() != protoreflect.EnumKind || fd.Enum() == nil {
		return false
	}
	if fd.Enum().IsClosed() {
		return true
	}
	file := fd.ParentFile()
	if file == nil || file.Imports().Len() == 0 {
		return false
	}
	return javaLegacyClosedEnum(fd)
}

// javaFeaturesNumber is the java extension of FeatureSet (java_features.proto,
// "extend FeatureSet { optional JavaFeatures java = 1001; }"), whose field 1 is
// legacy_closed_enum.
const javaFeaturesNumber = 1001

// javaLegacyClosedEnum resolves the java feature legacy_closed_enum for fd: the
// nearest explicit setting on the field, its enclosing messages or its file,
// else the edition's default, true for proto2 and false for proto3 and every
// edition since 2023.
func javaLegacyClosedEnum(fd protoreflect.FieldDescriptor) bool {
	if v, ok := explicitLegacyClosedEnum(fd.Options()); ok {
		return v
	}
	for p := fd.Parent(); p != nil; p = p.Parent() {
		if v, ok := explicitLegacyClosedEnum(p.Options()); ok {
			return v
		}
		if _, isFile := p.(protoreflect.FileDescriptor); isFile {
			break
		}
	}
	return fd.ParentFile().Syntax() == protoreflect.Proto2
}

// explicitLegacyClosedEnum reads legacy_closed_enum from a descriptor's
// options' features, where the java extension (not registered in Go) is an
// unknown field.
func explicitLegacyClosedEnum(opts proto.Message) (bool, bool) {
	var features *descriptorpb.FeatureSet
	switch o := opts.(type) {
	case *descriptorpb.FieldOptions:
		features = o.GetFeatures()
	case *descriptorpb.MessageOptions:
		features = o.GetFeatures()
	case *descriptorpb.FileOptions:
		features = o.GetFeatures()
	}
	if features == nil {
		return false, false
	}
	value, found := false, false
	for raw := []byte(features.ProtoReflect().GetUnknown()); len(raw) > 0; {
		num, typ, n := protowire.ConsumeTag(raw)
		if n < 0 {
			break
		}
		vn := protowire.ConsumeFieldValue(num, typ, raw[n:])
		if vn < 0 {
			break
		}
		if num == javaFeaturesNumber && typ == protowire.BytesType {
			java, _ := protowire.ConsumeBytes(raw[n:])
			for len(java) > 0 {
				jn, jt, k := protowire.ConsumeTag(java)
				if k < 0 {
					break
				}
				jv := protowire.ConsumeFieldValue(jn, jt, java[k:])
				if jv < 0 {
					break
				}
				if jn == 1 && jt == protowire.VarintType {
					v, _ := protowire.ConsumeVarint(java[k:])
					value, found = v != 0, true
				}
				java = java[k+jv:]
			}
		}
		raw = raw[n+vn:]
	}
	return value, found
}

func declaredEnum(fd protoreflect.FieldDescriptor, n protoreflect.EnumNumber) bool {
	return fd.Enum().Values().ByNumber(n) != nil
}

// asJavaForSave is a save's two views of msg, the caller's message, which is
// not changed. read is Java's reading of the bytes the save writes: msg itself
// when it holds no closed enum's undeclared number, else a clone with Java's
// reading. It is what the save keys, counts and indexes, and returns. write is the message the
// save serializes: read, but with a DynamicMessage map value that holds an
// undeclared number still holding it. Java reads such an entry keeping the
// number in the entry's own unknown fields, which it writes back after the
// entry's value (measured: key, default, then the number), and a dynamicpb map
// has no per-entry unknown fields to hold it; so the number stays in write's map
// and the map rewrite writes the entry in Java's form (mergeMapEntries,
// canonicalEntry). Both are msg itself when it holds no undeclared number.
func (rt *RecordType) asJavaForSave(msg proto.Message) (read, write proto.Message) {
	if !rt.reachesClosedEnum || !holdsUndeclared(msg.ProtoReflect(), rt.closedEnumReach) {
		return msg, msg
	}
	write = proto.Clone(msg)
	if !closedEnumsAsJavaKeeping(write.ProtoReflect(), rt.closedEnumReach, false, true) {
		return write, write
	}
	read = proto.Clone(write)
	closedEnumsAsJava(read.ProtoReflect(), rt.closedEnumReach, false)
	return read, write
}

// holdsUndeclared reports whether m holds a closed enum's undeclared number
// where r's plans read.
func holdsUndeclared(m protoreflect.Message, r *closedEnumReach) bool {
	found := false
	walkClosedEnums(m, r, func(protoreflect.Message, protoreflect.FieldDescriptor) bool {
		found = true
		return false
	})
	return found
}

// walkClosedEnums calls visit for every populated field of m, at any depth,
// that holds a closed enum's undeclared number, until visit returns false.
func walkClosedEnums(m protoreflect.Message, r *closedEnumReach, visit func(protoreflect.Message, protoreflect.FieldDescriptor) bool) bool {
	plan, r, ok := r.planFor(m.Descriptor())
	if !ok {
		return true
	}
	fields := make([]protoreflect.FieldDescriptor, 0, len(plan.fields))
	for _, fd := range plan.fields {
		if m.Has(fd) {
			fields = append(fields, fd)
		}
	}
	if plan.extensions {
		m.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
			if fd.IsExtension() {
				fields = append(fields, fd)
			}
			return true
		})
	}
	for _, fd := range fields {
		v := m.Get(fd)
		switch {
		case fd.IsMap():
			value := fd.MapValue()
			more := true
			v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
				switch {
				case closedEnumField(value):
					if !declaredEnum(value, e.Enum()) {
						more = visit(m, fd)
						return false
					}
				case value.Message() != nil:
					more = walkClosedEnums(e.Message(), r, visit)
				}
				return more
			})
			if !more {
				return false
			}
		case fd.IsList():
			list := v.List()
			for i := 0; i < list.Len(); i++ {
				if closedEnumField(fd) {
					if !declaredEnum(fd, list.Get(i).Enum()) {
						if !visit(m, fd) {
							return false
						}
						break
					}
				} else if fd.Message() != nil && !walkClosedEnums(list.Get(i).Message(), r, visit) {
					return false
				}
			}
		case closedEnumField(fd):
			if !declaredEnum(fd, v.Enum()) && !visit(m, fd) {
				return false
			}
		case fd.Message() != nil:
			if !walkClosedEnums(v.Message(), r, visit) {
				return false
			}
		}
	}
	return true
}

// closedEnumsAsJava gives m, a message Go holds in memory, Java's reading of
// the bytes Go writes for it, in place: a closed enum field holding an
// undeclared number is written as that number and read by Java as an unknown
// field, so the number moves to m's unknown fields, at any depth, and a
// repeated field keeps its declared elements in order. A map value of a closed
// enum reads as the enum's default for a DynamicMessage (the entry is kept);
// for a generated class the entry goes to the unknown fields whole.
func closedEnumsAsJava(m protoreflect.Message, r *closedEnumReach, generated bool) {
	closedEnumsAsJavaKeeping(m, r, generated, false)
}

// closedEnumsAsJavaKeeping is closedEnumsAsJava, leaving a DynamicMessage map
// value that holds an undeclared number in place when keepMapValues
// (asJavaForSave's write view). It reports whether it left one.
func closedEnumsAsJavaKeeping(m protoreflect.Message, r *closedEnumReach, generated, keepMapValues bool) bool {
	type fix struct {
		m  protoreflect.Message
		fd protoreflect.FieldDescriptor
	}
	var fixes []fix
	walkClosedEnums(m, r, func(owner protoreflect.Message, fd protoreflect.FieldDescriptor) bool {
		fixes = append(fixes, fix{owner, fd})
		return true
	})
	kept := false
	for _, f := range fixes {
		if keepMapValues && !generated && f.fd.IsMap() {
			kept = true
			continue
		}
		moveUndeclared(f.m, f.fd, generated)
	}
	return kept
}

// moveUndeclared moves the undeclared numbers of one closed-enum field of m.
func moveUndeclared(m protoreflect.Message, fd protoreflect.FieldDescriptor, generated bool) {
	var moved [][]byte
	switch {
	case fd.IsMap():
		value := fd.MapValue()
		mp := m.Mutable(fd).Map()
		var keys []protoreflect.MapKey
		mp.Range(func(k protoreflect.MapKey, e protoreflect.Value) bool {
			if !declaredEnum(value, e.Enum()) {
				keys = append(keys, k)
			}
			return true
		})
		for _, k := range keys {
			if !generated {
				mp.Set(k, value.Default())
				continue
			}
			// The entry as Go writes it, moved whole.
			holder := m.New()
			holder.Mutable(fd).Map().Set(k, mp.Get(k))
			if entry, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(holder.Interface()); err == nil {
				moved = append(moved, entry)
			}
			mp.Clear(k)
		}
	case fd.IsList():
		list := m.Get(fd).List()
		var kept []protoreflect.EnumNumber
		for i := 0; i < list.Len(); i++ {
			if n := list.Get(i).Enum(); declaredEnum(fd, n) {
				kept = append(kept, n)
			} else {
				moved = append(moved, appendUnknownEnum(nil, fd.Number(), n))
			}
		}
		m.Clear(fd)
		if len(kept) > 0 {
			out := m.Mutable(fd).List()
			for _, n := range kept {
				out.Append(protoreflect.ValueOfEnum(n))
			}
		}
	default:
		moved = append(moved, appendUnknownEnum(nil, fd.Number(), m.Get(fd).Enum()))
		m.Clear(fd)
	}
	if len(moved) > 0 {
		unknown := []byte(m.GetUnknown())
		for _, f := range moved {
			unknown = insertUnknownField(unknown, f)
		}
		m.SetUnknown(unknown)
	}
}

// javaUnknownKind orders a field's unknown values as protobuf-java's
// UnknownFieldSet.Field writes them: varints, fixed32s, fixed64s,
// length-delimited values, groups.
func javaUnknownKind(t protowire.Type) int {
	switch t {
	case protowire.VarintType:
		return 0
	case protowire.Fixed32Type:
		return 1
	case protowire.Fixed64Type:
		return 2
	case protowire.BytesType:
		return 3
	}
	return 4
}

// insertUnknownField inserts the field f into the unknown fields raw where
// protobuf-java's UnknownFieldSet holds it: fields in number order and, within
// one number, by kind (javaUnknownKind), each kind in the order it arrived.
// Unknown fields Java wrote are in that order already, so a value set aside
// among them goes back where it was.
func insertUnknownField(raw, f []byte) []byte {
	num, ftyp, _ := protowire.ConsumeTag(f)
	for at := 0; at < len(raw); {
		n, typ, tl := protowire.ConsumeTag(raw[at:])
		if tl < 0 {
			break
		}
		vl := protowire.ConsumeFieldValue(n, typ, raw[at+tl:])
		if vl < 0 {
			break
		}
		if n > num || n == num && javaUnknownKind(typ) > javaUnknownKind(ftyp) {
			out := make([]byte, 0, len(raw)+len(f))
			return append(append(append(out, raw[:at]...), f...), raw[at:]...)
		}
		at += tl + vl
	}
	return append(raw, f...)
}

// appendUnknownEnum appends n as the unknown varint field protobuf-java keeps it
// as (UnknownFieldSet.mergeVarintField: the int32 sign-extended to 64 bits).
func appendUnknownEnum(b []byte, num protowire.Number, n protoreflect.EnumNumber) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), uint64(int64(n)))
}
