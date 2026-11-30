// Portions derived from FoundationDB Record Layer (Type.java,
// PlanSerializationContext.java, Value.java, LiteralValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"math"
	"strings"

	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
)

// DerivedStorageName is the protobuf spelling Java gives a name that states
// none (Field.of, EnumValue.from: ProtoUtils.toProtoBufCompliantName).
func DerivedStorageName(name string) string {
	if name == "" {
		return ""
	}
	s, err := protoname.ToProtoBufCompliantName(name)
	if err != nil {
		return name
	}
	return s
}

// ExplicitStorageName is storage when name does not already imply it.
func ExplicitStorageName(name, storage string) string {
	if storage == DerivedStorageName(name) {
		return ""
	}
	return storage
}

// SerializationContext is Java's PlanSerializationContext for types: a record
// type is written in full once and by reference id afterwards, record types
// being the same when their names and structure are
// (RecordTypeWithNameEquivalence).
type SerializationContext struct {
	recordIDs map[string]int32
	records   map[int32]*RecordType
}

func NewSerializationContext() *SerializationContext {
	return &SerializationContext{recordIDs: map[string]int32{}, records: map[int32]*RecordType{}}
}

var primitiveTypeCodes = map[TypeCode]metadatapb.PType_PTypeCode{
	TypeCodeBoolean: metadatapb.PType_BOOLEAN,
	TypeCodeBytes:   metadatapb.PType_BYTES,
	TypeCodeDouble:  metadatapb.PType_DOUBLE,
	TypeCodeFloat:   metadatapb.PType_FLOAT,
	TypeCodeInt:     metadatapb.PType_INT,
	TypeCodeLong:    metadatapb.PType_LONG,
	TypeCodeString:  metadatapb.PType_STRING,
	TypeCodeVersion: metadatapb.PType_VERSION,
	TypeCodeUnknown: metadatapb.PType_UNKNOWN,
}

// TypeToProto is Java's Type.toTypeProto.
func (c *SerializationContext) TypeToProto(t Type) (*metadatapb.PType, error) {
	switch tt := t.(type) {
	case *VectorType:
		return &metadatapb.PType{SpecificType: &metadatapb.PType_VectorType{VectorType: &metadatapb.PType_PVectorType{IsNullable: proto.Bool(tt.Nullable), Precision: proto.Int32(int32(tt.Precision)), Dimensions: proto.Int32(int32(tt.Dimensions))}}}, nil
	case *RecordType:
		key := recordIdentityKey(tt)
		if id, ok := c.recordIDs[key]; ok {
			return &metadatapb.PType{SpecificType: &metadatapb.PType_RecordType{RecordType: &metadatapb.PType_PRecordType{ReferenceId: proto.Int32(id)}}}, nil
		}
		id := int32(len(c.recordIDs))
		c.recordIDs[key] = id
		c.records[id] = tt
		rt := &metadatapb.PType_PRecordType{ReferenceId: proto.Int32(id), IsNullable: proto.Bool(tt.Nullable)}
		if tt.RecordName != "" {
			rt.Name = proto.String(tt.RecordName)
		}
		if tt.StorageName != "" && tt.StorageName != tt.RecordName {
			rt.StorageName = proto.String(tt.StorageName)
		}
		for i, f := range tt.Fields {
			pf, err := c.fieldToProto(f, i)
			if err != nil {
				return nil, err
			}
			rt.Fields = append(rt.Fields, pf)
		}
		return &metadatapb.PType{SpecificType: &metadatapb.PType_RecordType{RecordType: rt}}, nil
	case *EnumType:
		// Type.Enum.toProto: the members, then the name and a differing
		// storage name.
		et := &metadatapb.PType_PEnumType{IsNullable: proto.Bool(tt.Nullable)}
		for _, v := range tt.Values {
			pv := &metadatapb.PType_PEnumType_PEnumValue{Name: proto.String(v.Name), Number: proto.Int32(v.Number)}
			storage := v.StorageName
			if storage == "" {
				storage = DerivedStorageName(v.Name)
			}
			if storage != v.Name {
				pv.StorageName = proto.String(storage)
			}
			et.EnumValues = append(et.EnumValues, pv)
		}
		if tt.EnumName != "" {
			et.Name = proto.String(tt.EnumName)
		}
		if tt.StorageName != "" && tt.StorageName != tt.EnumName {
			et.StorageName = proto.String(tt.StorageName)
		}
		return &metadatapb.PType{SpecificType: &metadatapb.PType_EnumType{EnumType: et}}, nil
	case *ArrayType:
		elem, err := c.TypeToProto(tt.ElementType)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PType{SpecificType: &metadatapb.PType_ArrayType{ArrayType: &metadatapb.PType_PArrayType{
			IsNullable: proto.Bool(tt.Nullable), ElementType: elem,
		}}}, nil
	}
	if t == nil {
		return nil, fmt.Errorf("serialize type: nil")
	}
	switch t.Code() {
	case TypeCodeNull:
		return &metadatapb.PType{SpecificType: &metadatapb.PType_NullType{NullType: &metadatapb.PType_PNullType{}}}, nil
	case TypeCodeUuid:
		return &metadatapb.PType{SpecificType: &metadatapb.PType_UuidType{UuidType: &metadatapb.PType_PUuidType{IsNullable: proto.Bool(t.IsNullable())}}}, nil
	}
	code, ok := primitiveTypeCodes[t.Code()]
	if !ok {
		return nil, fmt.Errorf("serialize type: unsupported %s", t)
	}
	return &metadatapb.PType{SpecificType: &metadatapb.PType_PrimitiveType{PrimitiveType: &metadatapb.PType_PPrimitiveType{
		TypeCode: code.Enum(), IsNullable: proto.Bool(t.IsNullable()),
	}}}, nil
}

// fieldToProto is Java's Type.Record.Field.toProto: a descriptor-derived
// field keeps its protobuf number and storage name; a constructed one is
// numbered by position from 1 (Type.Record.normalizeFields).
func (c *SerializationContext) fieldToProto(f Field, ordinal int) (*metadatapb.PType_PRecordType_PField, error) {
	ft, err := c.TypeToProto(f.FieldType)
	if err != nil {
		return nil, err
	}
	index := f.Index
	if index == 0 {
		index = int32(ordinal + 1)
	}
	pf := &metadatapb.PType_PRecordType_PField{FieldType: ft, FieldIndex: proto.Int32(index)}
	if f.Name != "" {
		pf.FieldName = proto.String(f.Name)
	}
	storage := f.StorageName
	if storage == "" {
		storage = DerivedStorageName(f.Name)
	}
	if storage != f.Name {
		pf.FieldStorageName = proto.String(storage)
	}
	return pf, nil
}

// declared is the record type written or read under t's identity: a
// quantified object's exact type drops field numbers and storage names the
// declared type keeps.
func (c *SerializationContext) declared(t Type) Type {
	if id, ok := c.recordIDs[recordIdentityKey(t)]; ok {
		if rt, ok := c.records[id]; ok {
			return rt
		}
	}
	return t
}

// recordIdentityKey renders a record type with its names and structure.
func recordIdentityKey(t Type) string {
	var b strings.Builder
	var walk func(Type)
	walk = func(t Type) {
		switch tt := t.(type) {
		case *VectorType:
			fmt.Fprintf(&b, "V(%t,%d,%d)", tt.Nullable, tt.Precision, tt.Dimensions)
		case *RecordType:
			fmt.Fprintf(&b, "R(%q,%t", tt.RecordName, tt.Nullable)
			for _, f := range tt.Fields {
				fmt.Fprintf(&b, ",%q:", f.Name)
				walk(f.FieldType)
			}
			b.WriteByte(')')
		case *EnumType:
			// Type.Enum.equals: nullability and the members.
			fmt.Fprintf(&b, "E(%t", tt.Nullable)
			for _, v := range tt.Values {
				fmt.Fprintf(&b, ",%q=%d", v.Name, v.Number)
			}
			b.WriteByte(')')
		case *ArrayType:
			fmt.Fprintf(&b, "A(%t,", tt.Nullable)
			walk(tt.ElementType)
			b.WriteByte(')')
		case nil:
			b.WriteString("nil")
		default:
			fmt.Fprintf(&b, "P(%d,%t)", t.Code(), t.IsNullable())
		}
	}
	walk(t)
	return b.String()
}

// TypeFromProto is Java's Type.fromTypeProto.
func (c *SerializationContext) TypeFromProto(p *metadatapb.PType) (Type, error) {
	switch {
	case p.GetVectorType() != nil:
		v := p.GetVectorType()
		if v.IsNullable == nil {
			return nil, fmt.Errorf("deserialize vector type: missing isNullable")
		}
		return NewVectorType(v.GetIsNullable(), int(v.GetPrecision()), int(v.GetDimensions())), nil
	case p.GetRecordType() != nil:
		rt := p.GetRecordType()
		if len(rt.GetFields()) == 0 && rt.Name == nil && rt.IsNullable == nil {
			if t, ok := c.records[rt.GetReferenceId()]; ok {
				return t, nil
			}
		}
		fields := make([]Field, len(rt.GetFields()))
		for i, pf := range rt.GetFields() {
			ft, err := c.TypeFromProto(pf.GetFieldType())
			if err != nil {
				return nil, err
			}
			fields[i] = Field{Name: pf.GetFieldName(), FieldType: ft, Ordinal: i, Index: pf.GetFieldIndex()}
			if pf.FieldStorageName != nil {
				fields[i].StorageName = ExplicitStorageName(fields[i].Name, pf.GetFieldStorageName())
			} else if DerivedStorageName(fields[i].Name) != fields[i].Name {
				fields[i].StorageName = fields[i].Name
			}
		}
		t := NewRecordType(rt.GetName(), rt.GetIsNullable(), fields)
		t.StorageName = rt.GetStorageName()
		c.records[rt.GetReferenceId()] = t
		c.recordIDs[recordIdentityKey(t)] = rt.GetReferenceId()
		return t, nil
	case p.GetArrayType() != nil:
		elem, err := c.TypeFromProto(p.GetArrayType().GetElementType())
		if err != nil {
			return nil, err
		}
		return NewArrayType(p.GetArrayType().GetIsNullable(), elem), nil
	case p.GetEnumType() != nil:
		et := p.GetEnumType()
		if et.IsNullable == nil || len(et.GetEnumValues()) == 0 {
			return nil, fmt.Errorf("deserialize enum type: missing isNullable or members")
		}
		t := &EnumType{EnumName: et.GetName(), Nullable: et.GetIsNullable()}
		if et.StorageName != nil && et.GetStorageName() != et.GetName() {
			t.StorageName = et.GetStorageName()
		}
		for _, pv := range et.GetEnumValues() {
			v := EnumValue{Name: pv.GetName(), Number: pv.GetNumber()}
			if pv.StorageName != nil {
				v.StorageName = ExplicitStorageName(v.Name, pv.GetStorageName())
			} else if DerivedStorageName(v.Name) != v.Name {
				v.StorageName = v.Name
			}
			t.Values = append(t.Values, v)
		}
		return t, nil
	case p.GetNullType() != nil:
		return NullType, nil
	case p.GetUuidType() != nil:
		return NewPrimitiveType(TypeCodeUuid, p.GetUuidType().GetIsNullable()), nil
	case p.GetPrimitiveType() != nil:
		pt := p.GetPrimitiveType()
		for code, pc := range primitiveTypeCodes {
			if pc == pt.GetTypeCode() {
				return NewPrimitiveType(code, pt.GetIsNullable()), nil
			}
		}
	}
	return nil, fmt.Errorf("deserialize type: unsupported %v", p)
}

var javaTypeCodeNames = map[TypeCode]string{
	TypeCodeNull: "NULL", TypeCodeBoolean: "BOOLEAN", TypeCodeInt: "INT", TypeCodeLong: "LONG",
	TypeCodeFloat: "FLOAT", TypeCodeDouble: "DOUBLE", TypeCodeString: "STRING", TypeCodeBytes: "BYTES",
	TypeCodeVersion: "VERSION", TypeCodeEnum: "ENUM", TypeCodeUuid: "UUID", TypeCodeArray: "ARRAY",
	TypeCodeRecord: "RECORD", TypeCodeVector: "VECTOR",
}

// promotionTrie is PromoteValue.computePromotionsTrie
// (PromoteValue.java:353-405) for primitive and array types: an array node
// carries an ArrayCoercionBiFunction and, when the elements need one, the
// element trie under index -1.
func (c *SerializationContext) promotionTrie(from, to Type) (*metadatapb.PCoercionTrieNode, error) {
	fa, fromArray := from.(*ArrayType)
	ta, toArray := to.(*ArrayType)
	if !fromArray || !toArray {
		return primitivePromotionTrie(from, to)
	}
	elems, err := c.promotionTrie(fa.ElementType, ta.ElementType)
	if err != nil {
		return nil, err
	}
	if elems == nil && fa.Nullable == ta.Nullable {
		return nil, nil
	}
	fromType, err := c.TypeToProto(fa)
	if err != nil {
		return nil, err
	}
	toType, err := c.TypeToProto(ta)
	if err != nil {
		return nil, err
	}
	node := &metadatapb.PCoercionTrieNode{
		ChildrenMapIsNull: proto.Bool(elems == nil),
		Value: &metadatapb.PCoercionBiFunction{SpecificFunction: &metadatapb.PCoercionBiFunction_ArrayCoercionBiFunction{
			ArrayCoercionBiFunction: &metadatapb.PArrayCoercionBiFunction{FromArrayType: fromType, ToArrayType: toType, ElementsTrie: elems},
		}},
	}
	if elems != nil {
		node.ChildPair = []*metadatapb.PCoercionTrieNode_IntChildPair{{Index: proto.Int32(-1), ChildCoercionTrieNode: elems}}
	}
	return node, nil
}

// primitivePromotionTrie is PromoteValue.computePromotionsTrie for a
// primitive (or NULL) source: a leaf naming the physical coercion, or none
// when only nullability differs.
func primitivePromotionTrie(from, to Type) (*metadatapb.PCoercionTrieNode, error) {
	if from == nil || to == nil {
		return nil, fmt.Errorf("serialize promotion: untyped")
	}
	if from.Code() == to.Code() {
		return nil, nil
	}
	if !from.Code().IsPrimitive() && from.Code() != TypeCodeNull {
		return nil, fmt.Errorf("serialize promotion: unsupported %s to %s", from, to)
	}
	name := javaTypeCodeNames[from.Code()] + "_TO_" + javaTypeCodeNames[to.Code()]
	op, ok := metadatapb.PPrimitiveCoercionBiFunction_PPhysicalOperator_value[name]
	if !ok {
		return nil, fmt.Errorf("serialize promotion: no coercion %s", name)
	}
	return &metadatapb.PCoercionTrieNode{
		Value: &metadatapb.PCoercionBiFunction{SpecificFunction: &metadatapb.PCoercionBiFunction_PrimitiveCoercionBiFunction{
			PrimitiveCoercionBiFunction: &metadatapb.PPrimitiveCoercionBiFunction{Operator: metadatapb.PPrimitiveCoercionBiFunction_PPhysicalOperator(op).Enum()},
		}},
		ChildrenMapIsNull: proto.Bool(true),
	}, nil
}

func literalToProto(v any, typ Type) (*metadatapb.PComparableObject, error) {
	// SQL uses wide Go carriers even for INT/FLOAT literals. Java restores
	// the runtime box from the value field, not PLiteralValue.result_type;
	// writing the wide carrier would break Integer/Float arithmetic casts.
	if typ != nil {
		switch typ.Code() {
		case TypeCodeInt, TypeCodeLong:
			var n int64
			switch x := v.(type) {
			case int:
				n = int64(x)
			case int32:
				n = int64(x)
			case int64:
				n = x
			default:
				return nil, fmt.Errorf("serialize %s literal: incompatible carrier %T", typ, v)
			}
			v = n
			if typ.Code() == TypeCodeInt {
				if n < math.MinInt32 || n > math.MaxInt32 {
					return nil, fmt.Errorf("serialize INT literal: %d is out of range", n)
				}
				v = int32(n)
			}
		case TypeCodeFloat, TypeCodeDouble:
			var n float64
			switch x := v.(type) {
			case float32:
				n = float64(x)
			case float64:
				n = x
			default:
				return nil, fmt.Errorf("serialize %s literal: incompatible carrier %T", typ, v)
			}
			v = n
			if typ.Code() == TypeCodeFloat {
				v = float32(n)
			}
		}
	}
	pv := &metadatapb.Value{}
	switch x := v.(type) {
	case nil:
		// LiteralKeyExpression.toProtoValue(null): an empty Value.
	case int64:
		pv.LongValue = proto.Int64(x)
	case int32:
		pv.IntValue = proto.Int32(x)
	case float64:
		pv.DoubleValue = proto.Float64(x)
	case float32:
		pv.FloatValue = proto.Float32(x)
	case bool:
		pv.BoolValue = proto.Bool(x)
	case string:
		pv.StringValue = proto.String(x)
	case []byte:
		pv.BytesValue = x
	default:
		return nil, fmt.Errorf("serialize literal: unsupported %T", v)
	}
	return &metadatapb.PComparableObject{SpecificObject: &metadatapb.PComparableObject_PrimitiveObject{PrimitiveObject: pv}}, nil
}

func literalFromProto(p *metadatapb.PComparableObject) (any, error) {
	pv := p.GetPrimitiveObject()
	switch {
	case pv == nil:
		return nil, fmt.Errorf("deserialize literal: unsupported %v", p)
	case pv.LongValue != nil:
		return pv.GetLongValue(), nil
	case pv.IntValue != nil:
		return pv.GetIntValue(), nil
	case pv.DoubleValue != nil:
		return pv.GetDoubleValue(), nil
	case pv.FloatValue != nil:
		return pv.GetFloatValue(), nil
	case pv.BoolValue != nil:
		return pv.GetBoolValue(), nil
	case pv.StringValue != nil:
		return pv.GetStringValue(), nil
	case pv.BytesValue != nil:
		return pv.GetBytesValue(), nil
	}
	return nil, nil
}

// relOpSuperToProto is RelOpValue.toRelOpValueProto.
func (c *SerializationContext) relOpSuperToProto(name string, comparison RelOpComparison, children ...Value) (*metadatapb.PRelOpValue, error) {
	ct, ok := relOpComparisonProto[comparison]
	if !ok {
		return nil, fmt.Errorf("serialize rel op: comparison %d", comparison)
	}
	// Comparisons.Type.toProto writes PComparisonType.
	p := &metadatapb.PRelOpValue{FunctionName: proto.String(name), ComparisonType: ct.Enum()}
	for _, child := range children {
		pc, err := c.ValueToProto(child)
		if err != nil {
			return nil, err
		}
		p.Children = append(p.Children, pc)
	}
	return p, nil
}

func (c *SerializationContext) relOpSuperFromProto(p *metadatapb.PRelOpValue, arity int) (string, RelOpComparison, []Value, error) {
	var comparison RelOpComparison
	for k, v := range relOpComparisonProto {
		if v == p.GetComparisonType() {
			comparison = k
		}
	}
	if comparison == 0 || len(p.GetChildren()) != arity {
		return "", 0, nil, fmt.Errorf("deserialize rel op: %v over %d children", p.GetComparisonType(), len(p.GetChildren()))
	}
	children := make([]Value, arity)
	for i, pc := range p.GetChildren() {
		v, err := c.ValueFromProto(pc)
		if err != nil {
			return "", 0, nil, err
		}
		children[i] = v
	}
	return p.GetFunctionName(), comparison, children, nil
}
