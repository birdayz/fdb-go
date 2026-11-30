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
		t, err := c.TypeToProto(qov.FlowedType())
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_QuantifiedObjectValue{QuantifiedObjectValue: &metadatapb.PQuantifiedObjectValue{
			Alias: proto.String(qov.Correlation().Name()), ResultType: t,
		}}}, nil
	}
	if fv, ok := v.(FieldValue); ok {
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
	switch vv := v.(type) {
	case *ArithmeticValue:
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
	case *NullValue:
		t, err := c.TypeToProto(vv.Typ)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_NullValue{NullValue: &metadatapb.PNullValue{ResultType: t}}}, nil
	case *ConstantValue:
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
	case *RecordConstructorValue:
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
	case *SubscriptValue:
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
	case TautologicalValue:
		// TautologicalValue.toValueProto packs the empty PTautologicalValue.
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_AdditionalValues{AdditionalValues: &anypb.Any{TypeUrl: tautologicalValueTypeURL}}}, nil
	case *ConditionSelectorValue:
		cs := &metadatapb.PConditionSelectorValue{}
		for _, impl := range vv.Implications {
			p, err := c.ValueToProto(impl)
			if err != nil {
				return nil, err
			}
			cs.Implications = append(cs.Implications, p)
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_ConditionSelectorValue{ConditionSelectorValue: cs}}, nil
	case *PickValue:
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
	case *LikeOperatorValue:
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
	case *NotValue:
		child, err := c.ValueToProto(vv.Child)
		if err != nil {
			return nil, err
		}
		return &metadatapb.PValue{SpecificValue: &metadatapb.PValue_NotValue{NotValue: &metadatapb.PNotValue{Child: child}}}, nil
	case *PatternForLikeValue:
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
	case *ArrayConstructorValue:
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
	if pv, ok := v.(*PromoteValue); ok {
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
	return nil, fmt.Errorf("serialize value: unsupported %T", v)
}

// ValueFromProto is Java's Value.fromValueProto for the same values.
func (c *SerializationContext) ValueFromProto(p *metadatapb.PValue) (Value, error) {
	switch {
	case p.GetQuantifiedObjectValue() != nil:
		q := p.GetQuantifiedObjectValue()
		t, err := c.TypeFromProto(q.ResultType)
		if err != nil {
			return nil, err
		}
		return NewQuantifiedObjectValue(NamedCorrelationIdentifier(q.GetAlias()), t)
	case p.GetFieldValue() != nil:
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
	case p.GetArithmeticValue() != nil:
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
	case p.GetNullValue() != nil:
		t, err := c.TypeFromProto(p.GetNullValue().ResultType)
		if err != nil {
			return nil, err
		}
		return NewNullValue(t), nil
	case p.GetLiteralValue() != nil:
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
	case p.GetRecordConstructorValue() != nil:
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
	case p.GetSubscriptValue() != nil:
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
	case p.GetLightArrayConstructorValue() != nil:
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
	case p.GetUnaryRelOpValue() != nil:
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
	case p.GetAndOrValue() != nil:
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
