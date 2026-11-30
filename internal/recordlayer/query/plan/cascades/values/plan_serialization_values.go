// Portions derived from FoundationDB Record Layer (Type.java,
// PlanSerializationContext.java, Value.java, LiteralValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"

	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// ValueToProto is Java's Value.toValueProto for the values a SQL macro body
// is built from.
func (c *SerializationContext) ValueToProto(v Value) (*metadatapb.PValue, error) {
	if qov, ok := AsQuantifiedObjectValue(v); ok {
		return c.quantifiedObjectValueToProto(qov)
	}
	if fv, ok := v.(FieldValue); ok {
		return c.fieldValueToProto(fv)
	}
	switch vv := v.(type) {
	case *ArithmeticValue:
		return c.arithmeticValueToProto(vv)
	case *NullValue:
		t, err := c.TypeToProto(vv.Typ)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_NullValue{NullValue: &metadatapb.PNullValue{ResultType: t}}}, nil
	case *ConstantValue:
		return c.constantValueToProto(vv)
	case *RecordConstructorValue:
		return c.recordConstructorValueToProto(vv)
	case *SubscriptValue:
		return c.subscriptValueToProto(vv)
	case TautologicalValue:
		// TautologicalValue.toValueProto packs the empty PTautologicalValue.
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_AdditionalValues{AdditionalValues: &anypb.Any{TypeUrl: tautologicalValueTypeURL}}}, nil
	case *ConditionSelectorValue:
		return c.conditionSelectorValueToProto(vv)
	case *PickValue:
		return c.pickValueToProto(vv)
	case *InOpValue:
		probe, err := c.ValueToProto(vv.Probe)
		if err != nil {
			return nil, err
		}
		list, err := c.ValueToProto(vv.List)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_InOpValue{InOpValue: &metadatapb.PInOpValue{ProbeValue: probe, InArrayValue: list}}}, nil
	case *BooleanValue:
		return c.booleanValueToProto(vv)
	case *LikeOperatorValue:
		return c.likeOperatorValueToProto(vv)
	case *BinaryRelOpValue:
		// BinaryRelOpValue.toProto: the PRelOpValue super and the operator.
		super, err := c.relOpSuperToProto(vv.FunctionName, vv.Comparison, vv.Left, vv.Right)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_BinaryRelOpValue{BinaryRelOpValue: &metadatapb.PBinaryRelOpValue{
			Super: super, Operator: vv.PhysicalOperator().Enum(),
		}}}, nil
	case *UnaryRelOpValue:
		super, err := c.relOpSuperToProto(vv.FunctionName, vv.Comparison, vv.Child)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_UnaryRelOpValue{UnaryRelOpValue: &metadatapb.PUnaryRelOpValue{
			Super: super, Operator: vv.PhysicalOperator().Enum(),
		}}}, nil
	case *AndOrValue:
		return c.andOrValueToProto(vv)
	case *NotValue:
		child, err := c.ValueToProto(vv.Child)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_NotValue{NotValue: &metadatapb.PNotValue{Child: child}}}, nil
	case *PatternForLikeValue:
		return c.patternForLikeValueToProto(vv)
	case *ArrayConstructorValue:
		return c.arrayConstructorValueToProto(vv)
	}
	if pv, ok := v.(*PromoteValue); ok {
		return c.promoteValueToProto(pv)
	}
	return nil, fmt.Errorf("serialize value: unsupported %T", v)
}

func (c *SerializationContext) subscriptValueToProto(vv *SubscriptValue) (*metadatapb.PValue, error) {
	index, err := c.ValueToProto(vv.Index)
	if err != nil {
		return nil, err
	}
	source, err := c.ValueToProto(vv.Source)
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_SubscriptValue{SubscriptValue: &metadatapb.PSubscriptValue{
		Index: index, Source: source,
	}}}, nil
}

func (c *SerializationContext) conditionSelectorValueToProto(vv *ConditionSelectorValue) (*metadatapb.PValue, error) {
	cs := &metadatapb.PConditionSelectorValue{}
	for _, impl := range vv.Implications {
		p, err := c.ValueToProto(impl)
		if err != nil {
			return nil, err
		}
		cs.Implications = append(cs.Implications, p)
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_ConditionSelectorValue{ConditionSelectorValue: cs}}, nil
}

func (c *SerializationContext) likeOperatorValueToProto(vv *LikeOperatorValue) (*metadatapb.PValue, error) {
	src, err := c.ValueToProto(vv.Probe)
	if err != nil {
		return nil, err
	}
	pattern, err := c.ValueToProto(vv.Pattern)
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_LikeOperatorValue{LikeOperatorValue: &metadatapb.PLikeOperatorValue{
		SrcChild: src, PatternChild: pattern,
	}}}, nil
}

func (c *SerializationContext) patternForLikeValueToProto(vv *PatternForLikeValue) (*metadatapb.PValue, error) {
	pattern, err := c.ValueToProto(vv.PatternChild)
	if err != nil {
		return nil, err
	}
	escape, err := c.ValueToProto(vv.EscapeChild)
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_PatternForLikeValue{PatternForLikeValue: &metadatapb.PPatternForLikeValue{
		PatternChild: pattern, EscapeChild: escape,
	}}}, nil
}

func (c *SerializationContext) quantifiedObjectValueToProto(qov QuantifiedObjectValue) (*metadatapb.PValue, error) {
	t, err := c.TypeToProto(qov.FlowedType())
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_QuantifiedObjectValue{QuantifiedObjectValue: &metadatapb.PQuantifiedObjectValue{
		Alias: proto.String(qov.Correlation().Name()), ResultType: t,
	}}}, nil
}

func (c *SerializationContext) fieldValueToProto(fv FieldValue) (*metadatapb.PValue, error) {
	child, err := c.ValueToProto(fv.ChildValue())
	if err != nil {
		return nil, err
	}
	path := &metadatapb.PFieldPath{}
	parent := fv.ChildValue().Type()
	for i := 0; i < fv.Path().Len(); i++ {
		acc, _ := fv.Path().Accessor(i)
		if _, err := c.TypeToProto(parent); err != nil {
			return nil, err
		}
		rt, ok := c.declared(parent).(*RecordType)
		if !ok || acc.Ordinal() >= len(rt.Fields) {
			return nil, fmt.Errorf("serialize field path: %s has no field %d", parent, acc.Ordinal())
		}
		f := rt.Fields[acc.Ordinal()]
		pa := &metadatapb.PFieldPath_PResolvedAccessor{Name: proto.String(f.Name), Ordinal: proto.Int32(int32(acc.Ordinal()))}
		if pa.Type, err = c.TypeToProto(f.FieldType); err != nil {
			return nil, err
		}
		if pa.Field, err = c.fieldToProto(f, acc.Ordinal()); err != nil {
			return nil, err
		}
		path.FieldAccessors = append(path.FieldAccessors, pa)
		parent = f.FieldType
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_FieldValue{FieldValue: &metadatapb.PFieldValue{ChildValue: child, FieldPath: path}}}, nil
}

func (c *SerializationContext) arithmeticValueToProto(vv *ArithmeticValue) (*metadatapb.PValue, error) {
	lane, ok := vv.Lane()
	if !ok {
		return nil, fmt.Errorf("serialize arithmetic: no physical operator")
	}
	op, ok := arithmeticLaneProtoOperator(lane)
	if !ok {
		return nil, fmt.Errorf("serialize arithmetic: unknown operator %v", lane)
	}
	left, err := c.ValueToProto(vv.Left)
	if err != nil {
		return nil, err
	}
	right, err := c.ValueToProto(vv.Right)
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_ArithmeticValue{ArithmeticValue: &metadatapb.PArithmeticValue{
		Operator: op.Enum(), LeftChild: left, RightChild: right,
	}}}, nil
}

func (c *SerializationContext) constantValueToProto(vv *ConstantValue) (*metadatapb.PValue, error) {
	obj, err := literalToProto(vv.Value, vv.Typ)
	if err != nil {
		return nil, err
	}
	// The literal's type, NOT NULL unless it is NULL (Type.fromObject).
	t, err := c.TypeToProto(vv.Type())
	if err != nil {
		return nil, err
	}
	if vv.Typ.Code() == TypeCodeVector {
		// Java's comparable-object decoder needs this nested tag to restore
		// RealVector rather than byte[], independently of the literal type.
		obj.Type = t
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_LiteralValue{LiteralValue: &metadatapb.PLiteralValue{Value: obj, ResultType: t}}}, nil
}

func (c *SerializationContext) recordConstructorValueToProto(vv *RecordConstructorValue) (*metadatapb.PValue, error) {
	rc := &metadatapb.PRecordConstructorValue{}
	for i, f := range vv.Fields {
		pf, err := c.fieldToProto(Field{Name: f.Name, FieldType: f.Value.Type()}, i)
		if err != nil {
			return nil, err
		}
		pv, err := c.ValueToProto(f.Value)
		if err != nil {
			return nil, err
		}
		rc.Columns = append(rc.Columns, &metadatapb.PRecordConstructorValue_PColumn{Field: pf, Value: pv})
	}
	t, err := c.TypeToProto(vv.Type())
	if err != nil {
		return nil, err
	}
	rc.ResultType = t
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_RecordConstructorValue{RecordConstructorValue: rc}}, nil
}

func (c *SerializationContext) pickValueToProto(vv *PickValue) (*metadatapb.PValue, error) {
	selector, err := c.ValueToProto(vv.Selector)
	if err != nil {
		return nil, err
	}
	pick := &metadatapb.PPickValue{SelectorValue: selector}
	for _, alt := range vv.Alternatives {
		p, err := c.ValueToProto(alt)
		if err != nil {
			return nil, err
		}
		pick.AlternativeValues = append(pick.AlternativeValues, p)
	}
	if pick.ResultType, err = c.TypeToProto(vv.Typ); err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_PickValue{PickValue: pick}}, nil
}

func (c *SerializationContext) booleanValueToProto(vv *BooleanValue) (*metadatapb.PValue, error) {
	// Java's boolean literal is a LiteralValue (LiteralValue.toProto).
	obj := &metadatapb.PComparableObject{SpecificObject: &metadatapb.PComparableObject_PrimitiveObject{PrimitiveObject: &metadatapb.Value{}}}
	if vv.Value != nil {
		obj.GetPrimitiveObject().BoolValue = proto.Bool(*vv.Value)
	}
	t, err := c.TypeToProto(vv.Type())
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_LiteralValue{LiteralValue: &metadatapb.PLiteralValue{Value: obj, ResultType: t}}}, nil
}

func (c *SerializationContext) andOrValueToProto(vv *AndOrValue) (*metadatapb.PValue, error) {
	// AndOrValue.toProto: the function name is the operator's ("and"/"or").
	left, err := c.ValueToProto(vv.Left)
	if err != nil {
		return nil, err
	}
	right, err := c.ValueToProto(vv.Right)
	if err != nil {
		return nil, err
	}
	op, name := metadatapb.PAndOrValue_AND, "and"
	if vv.Op == AndOrOr {
		op, name = metadatapb.PAndOrValue_OR, "or"
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_AndOrValue{AndOrValue: &metadatapb.PAndOrValue{
		FunctionName: proto.String(name), LeftChild: left, RightChild: right, Operator: op.Enum(),
	}}}, nil
}

func (c *SerializationContext) arrayConstructorValueToProto(vv *ArrayConstructorValue) (*metadatapb.PValue, error) {
	ac := &metadatapb.PAbstractArrayConstructorValue{}
	for _, e := range vv.Elements {
		pe, err := c.ValueToProto(e)
		if err != nil {
			return nil, err
		}
		ac.Children = append(ac.Children, pe)
	}
	t, err := c.TypeToProto(vv.ElementType)
	if err != nil {
		return nil, err
	}
	ac.ElementType = t
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_LightArrayConstructorValue{
		LightArrayConstructorValue: &metadatapb.PLightArrayConstructorValue{Super: ac},
	}}, nil
}

func (c *SerializationContext) promoteValueToProto(pv *PromoteValue) (*metadatapb.PValue, error) {
	in, err := c.ValueToProto(pv.Child)
	if err != nil {
		return nil, err
	}
	to, err := c.TypeToProto(pv.Target)
	if err != nil {
		return nil, err
	}
	trie, err := c.promotionTrie(pv.Child.Type(), pv.Target)
	if err != nil {
		return nil, err
	}
	return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_PromoteValue{PromoteValue: &metadatapb.PPromoteValue{
		InValue: in, PromoteToType: to, PromotionTrie: trie,
	}}}, nil
}

// ValueFromProto is Java's Value.fromValueProto for the same values.
func (c *SerializationContext) ValueFromProto(p *metadatapb.PValue) (Value, error) {
	switch {
	case p.GetQuantifiedObjectValue() != nil:
		return c.quantifiedObjectValueFromProto(p)
	case p.GetFieldValue() != nil:
		return c.fieldValueFromProto(p)
	case p.GetArithmeticValue() != nil:
		return c.arithmeticValueFromProto(p)
	case p.GetNullValue() != nil:
		t, err := c.TypeFromProto(p.GetNullValue().ResultType)
		if err != nil {
			return nil, err
		}
		return NewNullValue(t), nil
	case p.GetLiteralValue() != nil:
		return c.literalValueFromProto(p)
	case p.GetRecordConstructorValue() != nil:
		return c.recordConstructorValueFromProto(p)
	case p.GetSubscriptValue() != nil:
		return c.subscriptValueFromProto(p)
	case p.GetLightArrayConstructorValue() != nil:
		return c.arrayConstructorValueFromProto(p)
	case p.GetAdditionalValues() != nil:
		if p.GetAdditionalValues().GetTypeUrl() == tautologicalValueTypeURL {
			return TautologicalValue{}, nil
		}
		return nil, fmt.Errorf("deserialize value: unsupported %s", p.GetAdditionalValues().GetTypeUrl())
	case p.GetConditionSelectorValue() != nil:
		var implications []Value
		for _, pi := range p.GetConditionSelectorValue().GetImplications() {
			v, err := c.ValueFromProto(pi)
			if err != nil {
				return nil, err
			}
			implications = append(implications, v)
		}
		return NewConditionSelectorValue(implications), nil
	case p.GetPickValue() != nil:
		return c.pickValueFromProto(p)
	case p.GetInOpValue() != nil:
		probe, err := c.ValueFromProto(p.GetInOpValue().GetProbeValue())
		if err != nil {
			return nil, err
		}
		list, err := c.ValueFromProto(p.GetInOpValue().GetInArrayValue())
		if err != nil {
			return nil, err
		}
		return &InOpValue{Probe: probe, List: list}, nil
	case p.GetLikeOperatorValue() != nil:
		src, err := c.ValueFromProto(p.GetLikeOperatorValue().GetSrcChild())
		if err != nil {
			return nil, err
		}
		pattern, err := c.ValueFromProto(p.GetLikeOperatorValue().GetPatternChild())
		if err != nil {
			return nil, err
		}
		return NewLikeOperatorValue(src, pattern), nil
	case p.GetBinaryRelOpValue() != nil:
		return c.binaryRelOpValueFromProto(p)
	case p.GetUnaryRelOpValue() != nil:
		return c.unaryRelOpValueFromProto(p)
	case p.GetAndOrValue() != nil:
		return c.andOrValueFromProto(p)
	case p.GetNotValue() != nil:
		child, err := c.ValueFromProto(p.GetNotValue().GetChild())
		if err != nil {
			return nil, err
		}
		return NewNotValue(child), nil
	case p.GetPatternForLikeValue() != nil:
		pattern, err := c.ValueFromProto(p.GetPatternForLikeValue().GetPatternChild())
		if err != nil {
			return nil, err
		}
		escape, err := c.ValueFromProto(p.GetPatternForLikeValue().GetEscapeChild())
		if err != nil {
			return nil, err
		}
		return NewPatternForLikeValue(pattern, escape), nil
	case p.GetPromoteValue() != nil:
		in, err := c.ValueFromProto(p.GetPromoteValue().GetInValue())
		if err != nil {
			return nil, err
		}
		to, err := c.TypeFromProto(p.GetPromoteValue().GetPromoteToType())
		if err != nil {
			return nil, err
		}
		return NewPromoteValue(in, to), nil
	}
	return nil, fmt.Errorf("deserialize value: unsupported %v", p)
}

func (c *SerializationContext) quantifiedObjectValueFromProto(p *metadatapb.PValue) (Value, error) {
	q := p.GetQuantifiedObjectValue()
	t, err := c.TypeFromProto(q.ResultType)
	if err != nil {
		return nil, err
	}
	return NewQuantifiedObjectValue(NamedCorrelationIdentifier(q.GetAlias()), t)
}

func (c *SerializationContext) fieldValueFromProto(p *metadatapb.PValue) (Value, error) {
	child, err := c.ValueFromProto(p.GetFieldValue().GetChildValue())
	if err != nil {
		return nil, err
	}
	var ordinals []int
	for _, a := range p.GetFieldValue().GetFieldPath().GetFieldAccessors() {
		if a.GetType() != nil {
			if _, err := c.TypeFromProto(a.GetType()); err != nil {
				return nil, err
			}
		}
		ordinals = append(ordinals, int(a.GetOrdinal()))
	}
	return ResolveFieldOrdinals(child, ordinals)
}

func (c *SerializationContext) arithmeticValueFromProto(p *metadatapb.PValue) (Value, error) {
	a := p.GetArithmeticValue()
	lane, ok := arithmeticLaneForProto(a.GetOperator())
	if !ok {
		return nil, fmt.Errorf("deserialize arithmetic: unknown operator %v", a.GetOperator())
	}
	left, err := c.ValueFromProto(a.GetLeftChild())
	if err != nil {
		return nil, err
	}
	right, err := c.ValueFromProto(a.GetRightChild())
	if err != nil {
		return nil, err
	}
	op, ok := ArithmeticOpForLogicalName(lane.Function)
	if !ok {
		return nil, fmt.Errorf("deserialize arithmetic: unknown function %s", lane.Function)
	}
	return NewArithmeticValue(op, left, right)
}

func (c *SerializationContext) literalValueFromProto(p *metadatapb.PValue) (Value, error) {
	t, err := c.TypeFromProto(p.GetLiteralValue().ResultType)
	if err != nil {
		return nil, err
	}
	v, err := literalFromProto(p.GetLiteralValue().GetValue())
	if err != nil {
		return nil, err
	}
	if t.Code() == TypeCodeBoolean {
		// A boolean literal is Go's BooleanValue, which a WHERE folds to a
		// constant predicate.
		switch b := v.(type) {
		case bool:
			return NewBooleanValue(b), nil
		case nil:
			return &BooleanValue{}, nil
		}
		return nil, fmt.Errorf("deserialize BOOLEAN literal: carrier %T", v)
	}
	return &ConstantValue{Value: v, Typ: t}, nil
}

func (c *SerializationContext) recordConstructorValueFromProto(p *metadatapb.PValue) (Value, error) {
	rc := p.GetRecordConstructorValue()
	fields := make([]RecordConstructorField, len(rc.GetColumns()))
	for i, col := range rc.GetColumns() {
		if _, err := c.TypeFromProto(col.GetField().GetFieldType()); err != nil {
			return nil, err
		}
		v, err := c.ValueFromProto(col.GetValue())
		if err != nil {
			return nil, err
		}
		fields[i] = RecordConstructorField{Name: col.GetField().GetFieldName(), Value: v}
	}
	if _, err := c.TypeFromProto(rc.ResultType); err != nil {
		return nil, err
	}
	return NewRawRecordConstructorValue(fields...), nil
}

func (c *SerializationContext) subscriptValueFromProto(p *metadatapb.PValue) (Value, error) {
	index, err := c.ValueFromProto(p.GetSubscriptValue().GetIndex())
	if err != nil {
		return nil, err
	}
	source, err := c.ValueFromProto(p.GetSubscriptValue().GetSource())
	if err != nil {
		return nil, err
	}
	array, ok := source.Type().(*ArrayType)
	if !ok || array.ElementType == nil {
		return nil, fmt.Errorf("deserialize subscript: source is %v, not an array", source.Type())
	}
	return NewSubscriptValue(source, index, WithNullability(array.ElementType, true)), nil
}

func (c *SerializationContext) arrayConstructorValueFromProto(p *metadatapb.PValue) (Value, error) {
	ac := p.GetLightArrayConstructorValue().GetSuper()
	elems := make([]Value, len(ac.GetChildren()))
	for i, e := range ac.GetChildren() {
		v, err := c.ValueFromProto(e)
		if err != nil {
			return nil, err
		}
		elems[i] = v
	}
	t, err := c.TypeFromProto(ac.GetElementType())
	if err != nil {
		return nil, err
	}
	return NewArrayConstructorValue(t, elems), nil
}

func (c *SerializationContext) pickValueFromProto(p *metadatapb.PValue) (Value, error) {
	pick := p.GetPickValue()
	selector, err := c.ValueFromProto(pick.GetSelectorValue())
	if err != nil {
		return nil, err
	}
	alternatives := make([]Value, len(pick.GetAlternativeValues()))
	for i, pa := range pick.GetAlternativeValues() {
		if alternatives[i], err = c.ValueFromProto(pa); err != nil {
			return nil, err
		}
	}
	t, err := c.TypeFromProto(pick.GetResultType())
	if err != nil {
		return nil, err
	}
	return NewPickValue(selector, alternatives, t), nil
}

func (c *SerializationContext) binaryRelOpValueFromProto(p *metadatapb.PValue) (Value, error) {
	b := p.GetBinaryRelOpValue()
	name, comparison, children, err := c.relOpSuperFromProto(b.GetSuper(), 2)
	if err != nil {
		return nil, err
	}
	op, ok := binaryRelOpByProto[b.GetOperator()]
	if !ok || binaryRelOpOperators[op].comparison != comparison {
		return nil, fmt.Errorf("deserialize binary rel op: operator %v for %v", b.GetOperator(), comparison)
	}
	return &BinaryRelOpValue{FunctionName: name, Comparison: comparison, Left: children[0], Right: children[1], operator: op}, nil
}

func (c *SerializationContext) unaryRelOpValueFromProto(p *metadatapb.PValue) (Value, error) {
	u := p.GetUnaryRelOpValue()
	name, comparison, children, err := c.relOpSuperFromProto(u.GetSuper(), 1)
	if err != nil {
		return nil, err
	}
	op, ok := unaryRelOpByProto[u.GetOperator()]
	if !ok || unaryRelOpOperators[op].comparison != comparison {
		return nil, fmt.Errorf("deserialize unary rel op: operator %v for %v", u.GetOperator(), comparison)
	}
	return &UnaryRelOpValue{FunctionName: name, Comparison: comparison, Child: children[0], operator: op}, nil
}

func (c *SerializationContext) andOrValueFromProto(p *metadatapb.PValue) (Value, error) {
	a := p.GetAndOrValue()
	left, err := c.ValueFromProto(a.GetLeftChild())
	if err != nil {
		return nil, err
	}
	right, err := c.ValueFromProto(a.GetRightChild())
	if err != nil {
		return nil, err
	}
	switch a.GetOperator() {
	case metadatapb.PAndOrValue_AND:
		return NewAndOrValue(AndOrAnd, left, right), nil
	case metadatapb.PAndOrValue_OR:
		return NewAndOrValue(AndOrOr, left, right), nil
	}
	return nil, fmt.Errorf("deserialize and/or: operator %v", a.GetOperator())
}
