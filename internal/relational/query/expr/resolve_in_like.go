// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// ResolveLike builds `lhs LIKE pattern ESCAPE escape` as Java does: the
// pattern and escape wrap in a PatternForLikeValue, and the operand compares
// against it (LikeOperatorValue.toQueryPredicate, LikeOperatorValue.java:
// 245-248). Typing is Java's encapsulate: the operand, pattern and escape are
// each NULL-typed or STRING, else 22F00. A bad escape or escape sequence is
// found only when a row evaluates the pattern, as in Java.
//
// A DATE or TIMESTAMP operand is admitted too: Java has neither type, so this
// is a Go-only read-side extension.
func (r *Resolver) ResolveLike(lhs, pattern, escape values.Value) (predicates.QueryPredicate, error) {
	if lhs == nil || pattern == nil || escape == nil {
		return nil, fmt.Errorf("expr.ResolveLike: operand is nil")
	}
	patternValue, err := values.NewPatternForLikeValueChecked(pattern, escape)
	if err != nil {
		return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction, err.Error())
	}
	if lt := lhs.Type(); lt != nil {
		switch lt.Code() {
		case values.TypeCodeString, values.TypeCodeUnknown, values.TypeCodeNull,
			values.TypeCodeDate, values.TypeCodeTimestamp:
		default:
			return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction,
				(&values.LikeError{Kind: values.LikeOperandNotString}).Error())
		}
	}
	return predicates.NewComparisonPredicate(lhs, predicates.Comparison{
		Type:    predicates.ComparisonLike,
		Operand: patternValue,
	}), nil
}

// ResolveStartsWith builds `lhs STARTS_WITH prefix`. Prefix must be
// a constant string.
func (r *Resolver) ResolveStartsWith(lhs values.Value, prefix values.Value) (predicates.QueryPredicate, error) {
	if lhs == nil || prefix == nil {
		return nil, fmt.Errorf("expr.ResolveStartsWith: operand is nil")
	}
	lit, ok := values.EvaluateConstant(prefix)
	if !ok {
		return nil, fmt.Errorf("expr.ResolveStartsWith: prefix must be a constant in the seed; got %T", prefix)
	}
	s, ok := lit.(string)
	if !ok {
		return nil, fmt.Errorf("expr.ResolveStartsWith: prefix must be a string; got %T", lit)
	}
	return predicates.NewComparisonPredicate(lhs, predicates.Comparison{
		Type: predicates.ComparisonStartsWith, Operand: values.LiteralValue(s),
	}), nil
}

// ResolveIn builds a ComparisonPredicate{ComparisonIn} from a left
// Value and a list of constant RHS values. Every RHS must be a
// plan-time constant (per values.EvaluateConstant); non-constant
// elements return an error so callers lift the expression-based
// IN-list to the value-space form explicitly.
//
// The RHS Operand is a []any of evaluated literals.
func (r *Resolver) ResolveIn(left values.Value, rhs []values.Value) (predicates.QueryPredicate, error) {
	return r.resolveInList(left, rhs, false)
}

// resolveInList is ResolveIn for a parsed list; literal reports whether every
// item is a literal token (ParseHelpers.isConstant), the list Java parses as
// an array literal.
func (r *Resolver) resolveInList(left values.Value, rhs []values.Value, literal bool) (predicates.QueryPredicate, error) {
	if left == nil {
		return nil, fmt.Errorf("expr.ResolveIn: LHS is nil")
	}
	if err := checkInListOperandTypes(left, rhs); err != nil {
		return nil, err
	}
	co := inListCoercionsFor(left)
	if err := checkInListElementTypes(left, rhs, literal); err != nil {
		return nil, err
	}
	// A NON-CONSTANT element — a column, or arithmetic over one — makes this a
	// RUNTIME list rather than a plan-time one, and Java takes exactly that
	// fork: visitInList sends an all-constant list through its literal pipeline
	// and everything else through resolveFunction("__internal_array", items…)
	// (ExpressionVisitor.java:646-656). Go folded unconditionally and had no
	// other path, so the loop below answered "element N is not constant" and
	// `b IN (a, 999)` surfaced as 0AF00 "Cascades planner could not plan query"
	// while Java answered the rows.
	//
	// The runtime form needs no new machinery. ArrayConstructorValue.Evaluate
	// returns the []any the IN comparison already expects, and
	// ComparisonPredicate.Eval evaluates the RHS against the SAME row context
	// as the LHS, so a column-referencing element reads the current row.
	//
	// The SARG coercions below are deliberately NOT applied here. They exist so
	// an index sub-probe packs the right tuple type, and a non-constant list
	// never drives one: ComparisonIn is not scan-range compatible
	// (isScanRangeCompatible), and InComparisonToExplodeRule declines a
	// non-constant comparand, so no InJoin is built either. It stays a residual
	// filter, where cmpAny promotes across numeric widths anyway.
	//
	// Everything ABOVE this point still applies to both forks — the record
	// operand gate and the LHS-vs-element compatibility gate are type-based, so
	// `b IN (a, 'x')` is still 42804 and a NULL item is still rejected by the
	// caller before it reaches here.
	//
	// A constant item that folds to NULL (`CAST(NULL AS BIGINT)`) is not a
	// literal either: Java sends it through __internal_array too, whose
	// elements are never NULL, so the list fails with 0A000 when it is
	// EVALUATED — at plan open for an exploded IN, per row for a residual one.
	// Record constructors need their finalized descriptors before evaluation;
	// folding here would turn positional records into name-keyed maps.
	left, rhs = promoteTemporalInOperands(left, rhs)
	if values.IsRecord(left.Type()) || !allInListItemsConstant(rhs) || anyInListItemFoldsToNull(rhs) {
		items := promoteInListItemsToDeclaredType(left, rhs)
		return predicates.NewComparisonPredicate(left, predicates.Comparison{
			Type:    predicates.ComparisonIn,
			Operand: values.NewArrayConstructorValue(values.WithNullability(inListItemType(items), false), items),
		}), nil
	}
	return foldConstantInList(left, rhs, literal, co)
}

// checkInListOperandTypes gates the probe and the list items by type.
func checkInListOperandTypes(left values.Value, rhs []values.Value) error {
	// InOpValue.InFn accepts records, unlike RelOpValue: fields must be
	// primitive and have identical positional type codes (no field promotion).
	if probe, ok := left.Type().(*values.RecordType); ok {
		for _, item := range rhs {
			if item == nil {
				continue
			}
			element, ok := item.Type().(*values.RecordType)
			if !ok || len(probe.Fields) != len(element.Fields) {
				return api.NewError(api.ErrCodeDatatypeMismatch, "The operands of a comparison operator are not compatible.")
			}
			for i, field := range probe.Fields {
				other := element.Fields[i].FieldType
				if field.FieldType == nil || other == nil || !field.FieldType.Code().IsPrimitive() || field.FieldType.Code() != other.Code() {
					return api.NewError(api.ErrCodeDatatypeMismatch, "The operands of a comparison operator are not compatible.")
				}
			}
		}
	} else {
		if !comparisonOperandSupported(left.Type()) {
			return api.NewError(api.ErrCodeUnsupportedQuery, "a comparison operand of complex type (record) is not supported")
		}
		for _, item := range rhs {
			if item != nil && !comparisonOperandSupported(item.Type()) {
				return api.NewError(api.ErrCodeDatatypeMismatch, "The operands of a comparison operator are not compatible.")
			}
		}
	}
	return nil
}

// inListCoercions are the index-SARG coercions chosen by the probe's type,
// before temporal promotion can change the probe.
type inListCoercions struct {
	widenIntToDouble  bool
	narrowToFloat32   bool
	parseStringToUUID bool
}

// inListCoercionsFor picks the coercions for a probe.
func inListCoercionsFor(left values.Value) inListCoercions {
	// Same cross-type index-SARG fix as widenConstAgainstDoubleColumn, for IN: when
	// the LHS is a DOUBLE column, widen integer list elements to float64 so each
	// IN sub-probe packs the right tuple type (else `d IN (5,7)` over a DOUBLE
	// index misses everything — int and double tuple elements don't interleave).
	widenIntToDouble := left.Type() != nil && left.Type().Code() == values.TypeCodeDouble
	// Sibling fix for a FLOAT (32-bit) indexed column: narrow each element to
	// float32 IF exactly representable (same exactness rule as
	// narrowConstAgainstFloatColumn — a float32 index entry can never
	// byte-match a differently-type-coded comparand, so a non-exact element
	// is left as its original numeric type: the sub-probe naturally matches
	// nothing, which is correct since no float32 value could equal it anyway).
	narrowToFloat32 := left.Type() != nil && left.Type().Code() == values.TypeCodeFloat
	// Same SARG-type fix for a UUID column: parse each STRING element to the
	// neutral [16]byte the value layer carries UUIDs as, so `uuid_col IN
	// ('<u1>','<u2>')` packs a tuple.UUID per sub-probe (the InJoin binds each
	// element and the executor's scan packer converts [16]byte→tuple.UUID) and
	// the residual path compares [16]byte==[16]byte. Mirrors the equality
	// PromoteValue arm in promoteStringComparandToUuid.
	parseStringToUUID := left.Type() != nil && values.IsUuid(left.Type())
	return inListCoercions{widenIntToDouble: widenIntToDouble, narrowToFloat32: narrowToFloat32, parseStringToUUID: parseStringToUUID}
}

// checkInListElementTypes applies Java's list-element type rules to the raw
// item types.
func checkInListElementTypes(left values.Value, rhs []values.Value, literal bool) error {
	// Java's constant-array type unification (SemanticAnalyzer.
	// resolveArrayTypeFromElementTypes): all non-NULL elements must have ONE
	// type, else DATATYPE_MISMATCH — checked on the RAW literal types, before
	// any LHS-driven normalization, exactly where Java checks. Without this,
	// a mixed list (`id IN (1, 'two', 3)`) kept the string verbatim and the
	// point-probe silently matched nothing — silent wrong rows where Java
	// rejects at plan time.
	// Java's order (ExpressionVisitor.visitInList, then the IN function):
	//
	//  1. A list of literal tokens is an array literal, whose elements must
	//     have one identical type (Literals.finishArrayLiteral): `(1, 2.5)`
	//     and `(1, 3000000000)` are 42804 "Elements of array literal are not
	//     of identical type!".
	//  2. Any other list is __internal_array, whose elements promote to a
	//     common type; one that cannot is 22000 (INCOMPATIBLE_TYPE).
	//  3. The IN function promotes the probe to the element type; a probe
	//     that cannot is 22000 too (`s IN (1, 2)` over a STRING `s`),
	//     unlike `=`, which is 42804.
	//
	// Unknown-typed sides keep the runtime path. Measured against the JVM
	// (conformance InComparandSourceJavaProbe).
	if !values.IsRecord(left.Type()) {
		var elem values.Type
		for _, v := range rhs {
			if v == nil || v.Type() == nil || v.Type().Code() == values.TypeCodeUnknown {
				continue
			}
			et := v.Type()
			switch {
			case elem == nil:
				elem = et
			case literal:
				if et.Code() != elem.Code() {
					return api.NewError(api.ErrCodeDatatypeMismatch, "Elements of array literal are not of identical type!")
				}
			default:
				if elem = values.MaximumType(elem, et); elem == nil {
					return api.NewError(api.ErrCodeCannotConvertType, inListPromotionMessage)
				}
			}
		}
		if lt := left.Type(); elem != nil && lt != nil && lt.Code() != values.TypeCodeUnknown && values.MaximumType(lt, elem) == nil {
			return api.NewError(api.ErrCodeCannotConvertType, inListPromotionMessage)
		}
	}
	return nil
}

// inElemClass names the constant-array class of a literal.
func inElemClass(lit any) string {
	switch lit.(type) {
	case int64, int32, int:
		return "LONG"
	case float64, float32:
		return "DOUBLE"
	case string:
		return "STRING"
	case bool:
		return "BOOLEAN"
	case []byte:
		return "BYTES"
	}
	return fmt.Sprintf("%T", lit)
}

// foldConstantInList folds an all-constant list into one literal operand,
// applying the probe's index-SARG coercions.
func foldConstantInList(left values.Value, rhs []values.Value, literal bool, co inListCoercions) (predicates.QueryPredicate, error) {
	seenClass := ""
	list := make([]any, 0, len(rhs))
	for i, v := range rhs {
		lit, ok := values.EvaluateConstant(v)
		if !ok {
			return nil, fmt.Errorf("expr.ResolveIn: element %d is not constant (%T)", i, v)
		}
		// Java's constant-array type check applies to a literal list only; a
		// computed one (`(2 + 1, 2.5)`) promotes, as __internal_array does.
		if lit != nil && literal {
			if c := inElemClass(lit); seenClass == "" {
				seenClass = c
			} else if c != seenClass {
				// Java verbatim message (Assert.thatUnchecked, ErrorCode.DATATYPE_MISMATCH).
				return nil, api.NewError(api.ErrCodeDatatypeMismatch, "could not determine type of constant array")
			}
		}
		if co.widenIntToDouble {
			switch n := lit.(type) {
			case int64:
				lit = float64(n)
			case int32:
				lit = float64(n)
			case int:
				lit = float64(n)
			}
		}
		if co.narrowToFloat32 {
			if f, ok := constAsFloat64(lit); ok && !math.IsNaN(f) {
				if f32 := float32(f); float64(f32) == f {
					lit = f32
				}
			}
		}
		if co.parseStringToUUID {
			if s, sok := lit.(string); sok {
				u, ok := values.ParseJavaUUID(s)
				if !ok {
					return nil, &values.InvalidUUIDValueError{Value: s}
				}
				lit = u
			}
		}
		if values.IsEnum(left.Type()) && v.Type() != nil && v.Type().Code() == values.TypeCodeString {
			promoted, err := values.NewPromoteValue(&values.ConstantValue{Value: lit, Typ: v.Type()}, left.Type()).Evaluate(nil)
			if err != nil {
				return nil, err
			}
			lit = promoted
		}
		list = append(list, lit)
	}
	return predicates.NewComparisonPredicate(left, predicates.Comparison{
		Type:    predicates.ComparisonIn,
		Operand: &values.ConstantValue{Value: list, Typ: values.TypeUnknown},
	}), nil
}

// promoteTemporalInOperands is the DATE-to-TIMESTAMP promotion of Go's
// temporal extension for IN, applied before the constant and runtime forks
// so both see it (and the explode's equalities inherit it). The items take
// their common type, so a DATE item among TIMESTAMP items becomes its
// midnight's TIMESTAMP text; a DATE probe against such a list is promoted the
// same way, and against a TIMESTAMP probe every DATE item is. A STRING probe
// is never promoted to a temporal type: it compares text.
func promoteTemporalInOperands(left values.Value, rhs []values.Value) (values.Value, []values.Value) {
	var itemTypes []values.Type
	for _, v := range rhs {
		if v == nil || v.Type() == nil {
			continue
		}
		switch v.Type().Code() {
		case values.TypeCodeNull, values.TypeCodeUnknown:
			continue
		}
		itemTypes = append(itemTypes, v.Type())
	}
	if len(itemTypes) == 0 {
		return left, rhs
	}
	items := values.MaximumTypeOfMany(itemTypes...)
	if items == nil {
		return left, rhs
	}
	lt := left.Type()
	switch {
	case items.Code() == values.TypeCodeTimestamp:
		if lt != nil && lt.Code() == values.TypeCodeDate {
			left = promoteTemporalBranches([]values.Value{left}, items)[0]
		}
	case items.Code() == values.TypeCodeDate && lt != nil && lt.Code() == values.TypeCodeTimestamp:
		items = lt
	default:
		return left, rhs
	}
	return left, promoteTemporalBranches(rhs, items)
}

// promoteTemporalBranches promotes every DATE-typed value among vs to
// TIMESTAMP, keeping its nullability, when the type they merge to is
// TIMESTAMP; otherwise vs is returned as is. It is the injection site of Go's
// one temporal promotion (compilePromotion's DATE-to-TIMESTAMP arm: the
// TIMESTAMP text of the day's midnight) for comparisons, IN lists and the
// type-merging operators, as Java's RelOpValue.promoteOperands, InOpValue and
// PickValue/VariadicFunctionValue inject their promotions: after it the
// values agree on one type, so their texts compare in instant order.
func promoteTemporalBranches(vs []values.Value, merged values.Type) []values.Value {
	if merged == nil || merged.Code() != values.TypeCodeTimestamp {
		return vs
	}
	var out []values.Value
	for i, v := range vs {
		if v == nil || v.Type() == nil || v.Type().Code() != values.TypeCodeDate {
			continue
		}
		if out == nil {
			out = append([]values.Value(nil), vs...)
		}
		out[i] = values.NewPromoteValue(v, values.WithNullability(merged, v.Type().IsNullable()))
	}
	if out == nil {
		return vs
	}
	return out
}

// promoteInListItemsToDeclaredType wraps each item of a RUNTIME IN list in
// PromoteValue when the left operand is a UUID or ENUM. Both require a real
// STRING conversion (to UUID bytes or a declared enum number), unlike numeric
// widths that the residual comparator can compare directly.
//
// It exists because the constant fork below applies THREE coercions and only
// one of them survives the crossing to a runtime list:
//
//	widenIntToDouble / narrowToFloat32   index-probe TUPLE TYPING. A runtime
//	                                     list never drives a probe — ComparisonIn
//	                                     is not scan-range compatible and the
//	                                     explode rule declines a non-constant
//	                                     comparand — and cmpAny promotes across
//	                                     numeric widths anyway. No gap.
//	parseStringToUUID                    a real TYPE conversion, and cmpAny has
//	                                     no [16]byte-versus-string arm. Without
//	                                     it `u IN (s)` compares a [16]byte field
//	                                     against a string element, cmpAny
//	                                     declines the pair, and equal values are
//	                                     SILENTLY not matched — with NOT IN
//	                                     admitting the rows it should exclude.
//
// Every item is wrapped, not just the non-constant ones: a mixed list like
// `u IN (s, '…uuid literal…')` goes down this fork as a whole, so the literal
// needs the same conversion the constant fork would have given it.
// PromoteValue.Evaluate parses a bound string to [16]byte or a declared enum
// number and passes an already converted value through unchanged.
//
// Java's InOpValue injects a whole ARRAY<ENUM> promotion, but in 4.12.11.0
// PromoteValue.eval's descriptor selection asserts that this target is a
// RECORD. Promoting elements here deliberately avoids that upstream assertion;
// EnumTransportReference pins Java's failure separately from the Go row oracle.
func promoteInListItemsToDeclaredType(left values.Value, rhs []values.Value) []values.Value {
	lt := left.Type()
	if lt == nil || (!values.IsUuid(lt) && !values.IsEnum(lt)) {
		return rhs
	}
	out := make([]values.Value, len(rhs))
	for i, v := range rhs {
		out[i] = v
		if v == nil {
			continue
		}
		if vt := v.Type(); vt != nil && ((values.IsUuid(lt) && promotableToUuid(vt)) ||
			(values.IsEnum(lt) && (values.IsPromotable(vt, lt) || vt.Code() == values.TypeCodeUnknown))) {
			out[i] = values.NewPromoteValue(v, lt)
		}
	}
	return out
}

// inListPromotionMessage is Java's SemanticException text for a value that
// cannot be promoted (INCOMPATIBLE_TYPE, reported as 22000).
const inListPromotionMessage = "A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable."

// allInListItemsConstant reports whether every IN-list item can be folded at
// PLAN time. IsConstantValue recurses through children, so a composite holding
// a column reference — `a + 1`, or a one-field record around a column — is
// correctly not constant.
//
// A nil item is treated as constant: the caller rejects a NULL item before
// reaching here, so a nil that survives is a resolver bug rather than a runtime
// list, and routing it to the constant fork keeps it failing where it already
// fails instead of silently changing shape.
func allInListItemsConstant(rhs []values.Value) bool {
	for _, v := range rhs {
		if v == nil {
			continue
		}
		if !values.IsConstantValue(v) {
			return false
		}
	}
	return true
}

// anyInListItemFoldsToNull reports whether a constant IN-list item folds to
// NULL at plan time.
//
// An item that does not fold at all (`1 / 0`) is reported too: it is not a
// literal, so Java sends the list through __internal_array and the item
// raises when the list is evaluated, not at planning.
func anyInListItemFoldsToNull(rhs []values.Value) bool {
	for _, v := range rhs {
		if v == nil {
			continue
		}
		if lit, ok := values.EvaluateConstant(v); !ok || lit == nil {
			return true
		}
	}
	return false
}

// inListItemType is the element type for the runtime array: the maximum type
// over the items, which is what unifies a mixed but compatible list (an INT
// literal beside a LONG column). UNKNOWN when nothing types — the comparison
// falls back to cmpAny's runtime promotion, which is what a non-constant list
// relies on anyway.
func inListItemType(rhs []values.Value) values.Type {
	types := make([]values.Type, 0, len(rhs))
	for _, v := range rhs {
		if v == nil {
			continue
		}
		if t := v.Type(); t != nil {
			types = append(types, t)
		}
	}
	if len(types) == 0 {
		return values.UnknownType
	}
	if t := values.MaximumTypeOfMany(types...); t != nil {
		return t
	}
	return values.UnknownType
}
