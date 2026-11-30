// Portions derived from FoundationDB Record Layer (FieldValue.java),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// FieldValue is the immutable read view of one completely resolved field
// access.  The concrete implementation is package-private so neither a zero
// value nor partially initialized path can enter a Value graph.
type FieldValue interface {
	Value
	ChildValue() Value
	Path() FieldPathView
	DisplayName() string
	ResultType() Type
	isFieldValueView()
}

// FieldPathView exposes only defensive/read-only path information.
type FieldPathView interface {
	Len() int
	Ordinals() []int
	Accessor(int) (ResolvedAccessorView, bool)
	// Transitional physical-addressing read views. They remain read-only while
	// RFC-232's OrdinalLayout migration removes OrdinalDomain/pin state from
	// logical Values.
	RootDomain() OrdinalDomain
	IsFrontierPinned() bool
	isFieldPathView()
}

// ResolvedAccessorView is one ordinal resolved against its enclosing exact
// record type.  DisplayName is diagnostic metadata only.
type ResolvedAccessorView interface {
	Ordinal() int
	DisplayName() (string, bool)
	FieldType() Type
	isResolvedAccessorView()
}

func (*fieldValue) isFieldValueView() {}
func (*fieldPath) isFieldPathView()   {}

type resolvedAccessorView struct {
	accessor *resolvedAccessor
}

func (*resolvedAccessorView) isResolvedAccessorView() {}

func (f *fieldValue) ChildValue() Value {
	if f == nil {
		return nil
	}
	return f.Child
}

func (f *fieldValue) Path() FieldPathView {
	if !isAdmittedFieldValue(f) {
		return nil
	}
	return f.Resolved
}

func (f *fieldValue) DisplayName() string {
	if f == nil {
		return ""
	}
	return f.Field
}

func (f *fieldValue) ResultType() Type {
	if f == nil || f.resultType == nil {
		return nil
	}
	return f.resultType.thaw()
}

func (p *fieldPath) Len() int {
	if p == nil {
		return 0
	}
	return len(p.Accessors)
}

func (p *fieldPath) Ordinals() []int {
	if p == nil {
		return nil
	}
	ordinals := make([]int, len(p.Accessors))
	for i := range p.Accessors {
		ordinals[i] = p.Accessors[i].Ordinal
	}
	return ordinals
}

func (p *fieldPath) Accessor(index int) (ResolvedAccessorView, bool) {
	if p == nil || index < 0 || index >= len(p.Accessors) {
		return nil, false
	}
	return &resolvedAccessorView{accessor: &p.Accessors[index]}, true
}

func (p *fieldPath) RootDomain() OrdinalDomain {
	if p == nil {
		return OrdinalDomain{}
	}
	return p.Domain
}

func (p *fieldPath) IsFrontierPinned() bool {
	return p != nil && p.FrontierPinned
}

func (a *resolvedAccessorView) Ordinal() int {
	if a == nil || a.accessor == nil {
		return -1
	}
	return a.accessor.Ordinal
}

func (a *resolvedAccessorView) DisplayName() (string, bool) {
	if a == nil || a.accessor == nil || a.accessor.Field == "" {
		return "", false
	}
	return a.accessor.Field, true
}

func (a *resolvedAccessorView) FieldType() Type {
	if a == nil || a.accessor == nil || a.accessor.fieldType == nil {
		return nil
	}
	return a.accessor.fieldType.thaw()
}

// FieldRequest is a sealed, exactly-one-step semantic access request.
type FieldRequest interface {
	isFieldRequest()
}

type fieldRequestKind uint8

const (
	fieldRequestByName fieldRequestKind = iota + 1
	fieldRequestByOrdinal
	fieldRequestByNameAndOrdinal
)

type fieldRequest struct {
	kind    fieldRequestKind
	name    string
	ordinal int
}

func (*fieldRequest) isFieldRequest() {}

// FieldByName constructs one semantic-name request.  It never splits dots.
func FieldByName(semanticName string) (FieldRequest, error) {
	if semanticName == "" {
		return nil, resolutionError(FieldInvalidRequest, "field.request", "field name is empty")
	}
	return &fieldRequest{kind: fieldRequestByName, name: semanticName}, nil
}

// FieldByOrdinal constructs one non-negative ordinal request.
func FieldByOrdinal(ordinal int) (FieldRequest, error) {
	if ordinal < 0 {
		return nil, resolutionError(FieldNegativeOrdinal, "field.request", "field ordinal is negative")
	}
	return &fieldRequest{kind: fieldRequestByOrdinal, ordinal: ordinal}, nil
}

// FieldByNameAndOrdinal constructs a request whose two authorities must agree.
func FieldByNameAndOrdinal(semanticName string, ordinal int) (FieldRequest, error) {
	if semanticName == "" {
		return nil, resolutionError(FieldInvalidRequest, "field.request", "field name is empty")
	}
	if ordinal < 0 {
		return nil, resolutionError(FieldNegativeOrdinal, "field.request", "field ordinal is negative")
	}
	return &fieldRequest{kind: fieldRequestByNameAndOrdinal, name: semanticName, ordinal: ordinal}, nil
}

// AsFieldValue exact-recognizes only the values-owned immutable concrete node.
// Embedded and nil-embedded interface impostors are rejected without invoking
// any of their methods.
func AsFieldValue(value Value) (FieldValue, bool) {
	field, ok := value.(*fieldValue)
	if !ok || !isAdmittedFieldValue(field) {
		return nil, false
	}
	return field, true
}

func isAdmittedFieldValue(field *fieldValue) bool {
	if field == nil || field.rootType == nil || field.resultType == nil ||
		field.Resolved == nil || len(field.Resolved.Accessors) == 0 {
		return false
	}
	child, ok := field.Child.(*quantifiedObjectValue)
	if !ok || child == nil || child.flowed == nil || !exactTypesEqual(child.flowed, field.rootType) {
		return false
	}
	for i := range field.Resolved.Accessors {
		accessor := &field.Resolved.Accessors[i]
		if accessor.Ordinal < 0 || accessor.fieldType == nil {
			return false
		}
	}
	return true
}

// ResolveFieldAccess resolves the complete request path atomically.  It
// returns Value because resolving through a record constructor may collapse to
// the constructor's selected child rather than allocating a FieldValue.
func ResolveFieldAccess(child Value, path []FieldRequest) (Value, error) {
	if child == nil {
		return nil, resolutionError(FieldNilChild, "field.child", "field child is nil")
	}
	if len(path) == 0 {
		return nil, resolutionError(FieldEmptyPath, "field.path", "field path is empty")
	}
	requests := make([]*fieldRequest, len(path))
	for i, request := range path {
		exact, ok := request.(*fieldRequest)
		if !ok || exact == nil || exact.kind < fieldRequestByName || exact.kind > fieldRequestByNameAndOrdinal {
			return nil, resolutionError(FieldInvalidRequest, fmt.Sprintf("field.path[%d]", i), "foreign or malformed field request")
		}
		requests[i] = &fieldRequest{kind: exact.kind, name: exact.name, ordinal: exact.ordinal}
	}
	return resolveFieldAccess(child, requests)
}

// ResolveFieldOrdinals is the compact purpose API for code which already owns
// a proven ordinal vector. It still validates the entire vector against the
// child's exact type before publishing a Value.
func ResolveFieldOrdinals(child Value, ordinals []int) (Value, error) {
	requests := make([]FieldRequest, len(ordinals))
	for i, ordinal := range ordinals {
		request, err := FieldByOrdinal(ordinal)
		if err != nil {
			return nil, err
		}
		requests[i] = request
	}
	return ResolveFieldAccess(child, requests)
}

// ResolveOrdinalSeedField constructs the one-field access used by ordinal
// join/gather seed machinery. Unlike an ordinary semantic field access, the
// root ordinal is final for the exact QOV layout captured here, so the path is
// stamped FrontierPinned together with the domain derived from that same
// immutable exact root. Callers cannot supply either marker independently.
//
// This is deliberately narrower than ResolveFieldOrdinals: a physical seed is
// always one top-level slot of one exact quantified object. Nested semantic
// access, record-constructor collapse, and already-built FieldValues must use
// the ordinary resolver and cannot acquire a seed contract accidentally.
func ResolveOrdinalSeedField(child Value, ordinal int) (Value, error) {
	qov, ok := child.(*quantifiedObjectValue)
	if !ok || qov == nil || qov.flowed == nil || qov.correlation.IsZero() {
		return nil, resolutionError(FieldUnsupportedChild, "field.seed.child", "ordinal seed child is not an exact quantified object")
	}
	resolved, err := ResolveFieldOrdinals(qov, []int{ordinal})
	if err != nil {
		return nil, err
	}
	field, ok := resolved.(*fieldValue)
	if !ok || !isAdmittedFieldValue(field) {
		return nil, resolutionError(FieldUnsupportedChild, "field.seed.child", "ordinal seed resolution did not produce an exact field")
	}

	pathCopy := *field.Resolved
	pathCopy.Accessors = append([]resolvedAccessor(nil), field.Resolved.Accessors...)
	pathCopy.FrontierPinned = true
	copy := *field
	copy.Resolved = &pathCopy
	return &copy, nil
}

// PinValueToExactFrontier marks every admitted field path rooted at carrier as
// a machinery-owned read of that exact physical frontier.  The pointer check is
// the authority: another current QOV with the same record shape represents a
// different producer phase and is left unchanged, as are named outer/source
// correlations.
//
// A materializing plan uses this after it has checked-reanchored an evaluation
// program onto its selected child's output carrier.  The pin tells the runtime
// evaluator to read the already-materialized flat row directly rather than
// routing the unpinned path through retained join-leg windows.  It is excluded
// from Value equality/hash/explain, so this changes only the evaluation
// contract, not memo identity.
func PinValueToExactFrontier(value Value, carrier QuantifiedObjectValue) (Value, error) {
	if value == nil {
		return nil, resolutionError(FieldUnsupportedChild, "field.pin.value", "value is nil")
	}
	exactCarrier, ok := carrier.(*quantifiedObjectValue)
	if !ok || exactCarrier == nil || exactCarrier.flowed == nil || !exactCarrier.correlation.isCurrent() {
		return nil, resolutionError(FieldUnsupportedChild, "field.pin.carrier", "carrier is not an exact current QOV")
	}

	var pin func(Value) (Value, error)
	pin = func(node Value) (Value, error) {
		if node == nil {
			return nil, resolutionError(RewriteNilReplacement, "field.pin.value", "value tree contains nil")
		}
		if field, isField := node.(*fieldValue); isField {
			if !isAdmittedFieldValue(field) {
				return nil, resolutionError(FieldUnsupportedChild, "field.pin.value", "value tree contains a malformed field")
			}
			if field.Child != exactCarrier || field.Resolved.FrontierPinned {
				return field, nil
			}
			pathCopy := *field.Resolved
			pathCopy.Accessors = append([]resolvedAccessor(nil), field.Resolved.Accessors...)
			pathCopy.FrontierPinned = true
			fieldCopy := *field
			fieldCopy.Resolved = &pathCopy
			return &fieldCopy, nil
		}

		children := node.Children()
		if len(children) == 0 {
			return node, nil
		}
		var rebuilt []Value
		for index, child := range children {
			pinned, err := pin(child)
			if err != nil {
				return nil, err
			}
			if pinned != child {
				if rebuilt == nil {
					rebuilt = append([]Value(nil), children...)
				}
				rebuilt[index] = pinned
			}
		}
		if rebuilt == nil {
			return node, nil
		}
		return withChildrenChecked(node, rebuilt)
	}
	return pin(value)
}

// ResolveOrdinalSeedAccess constructs a machinery-owned seed access whose
// first component is a top-level physical slot and whose remaining components
// are ordinary semantic descent requests. The root pin is derived here from
// the exact QOV and cannot be supplied independently; suffixes never acquire a
// second physical offset. This is the fused collection form used by lateral
// unnest over a nested record column.
func ResolveOrdinalSeedAccess(child Value, ordinal int, suffix []FieldRequest) (Value, error) {
	root, err := ResolveOrdinalSeedField(child, ordinal)
	if err != nil {
		return nil, err
	}
	if len(suffix) == 0 {
		return root, nil
	}
	return ResolveFieldAccess(root, suffix)
}

// resolveFieldOrdinalInDomain is the values-internal bridge for legacy
// physical-domain consumers while OrdinalLayout replaces OrdinalDomain. The
// semantic FV remains fully resolved/exact; the domain is non-semantic
// transitional metadata and is never exposed through FieldPathView.
func resolveFieldOrdinalInDomain(child Value, ordinal int, domain OrdinalDomain) (Value, error) {
	resolved, err := ResolveFieldOrdinals(child, []int{ordinal})
	if err != nil {
		return nil, err
	}
	field, ok := resolved.(*fieldValue)
	if !ok {
		return resolved, nil
	}
	pathCopy := *field.Resolved
	pathCopy.Domain = domain
	copy := *field
	copy.Resolved = &pathCopy
	return &copy, nil
}

// TryResolveFieldAccess converts only the RFC's documented optional-candidate
// resolution misses into an inapplicable result.
func TryResolveFieldAccess(child Value, path []FieldRequest) (Value, bool, error) {
	resolved, err := ResolveFieldAccess(child, path)
	if err == nil {
		return resolved, true, nil
	}
	var coded interface{ Code() ResolutionErrorCode }
	if !asResolutionCode(err, &coded) {
		return nil, false, err
	}
	switch coded.Code() {
	case FieldUnknownName, FieldAmbiguousName, FieldNonRecord, FieldOutOfRange:
		return nil, false, nil
	default:
		return nil, false, err
	}
}

func asResolutionCode(err error, target *interface{ Code() ResolutionErrorCode }) bool {
	for err != nil {
		if coded, ok := err.(interface{ Code() ResolutionErrorCode }); ok {
			*target = coded
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}

// RebuildFieldValue retains an admitted FieldValue's resolved path on the same
// exact root type, otherwise re-resolving it and refusing type/nullability drift.
func RebuildFieldValue(field FieldValue, child Value) (Value, error) {
	original, ok := field.(*fieldValue)
	if !ok || !isAdmittedFieldValue(original) {
		return nil, resolutionError(FieldUnsupportedChild, "field.rebuild", "foreign or malformed FieldValue")
	}
	// Java's withNewChild reuses the immutable FieldPath. Pointer equality also
	// preserves nominal type metadata, which semantic type equality excludes.
	if root, ok := child.(*quantifiedObjectValue); ok && root != nil &&
		!root.correlation.IsZero() && root.flowed == original.rootType &&
		original.Resolved.Domain == ordinalDomainOfExact(root.flowed) {
		copy := *original
		copy.Child = root
		return &copy, nil
	}
	requests := make([]*fieldRequest, len(original.Resolved.Accessors))
	for i := range original.Resolved.Accessors {
		requests[i] = &fieldRequest{kind: fieldRequestByOrdinal, ordinal: original.Resolved.Accessors[i].Ordinal}
	}
	rebuilt, err := resolveFieldAccess(child, requests)
	if err != nil {
		return nil, resolutionError(FieldIncompatibleRoot, "field.rebuild", err.Error())
	}
	rebuiltType, err := exactTypeOfKnownValue(rebuilt)
	if err != nil || !exactTypesEqual(original.resultType, rebuiltType) {
		return nil, resolutionError(FieldIncompatibleRoot, "field.rebuild", "replacement child changes the field result type")
	}
	if rebuiltField, ok := rebuilt.(*fieldValue); ok {
		if !isAdmittedFieldValue(rebuiltField) {
			return nil, resolutionError(FieldUnsupportedChild, "field.rebuild", "rebuild produced a malformed FieldValue")
		}
		pathCopy := *rebuiltField.Resolved
		pathCopy.Accessors = append([]resolvedAccessor(nil), rebuiltField.Resolved.Accessors...)
		pathCopy.FrontierPinned = original.Resolved.FrontierPinned
		copy := *rebuiltField
		copy.Resolved = &pathCopy
		return &copy, nil
	}
	return rebuilt, nil
}

// rebuildFieldValueOnChangedChild is the generic rewrite spine's exact
// FieldValue reconstruction. A changed child is resolved atomically; no copy of
// display/path metadata is publishable until the replacement proves the same
// exact result type.
//
// A FieldValue replacement is the TranslationMap merge shape. Resolving the
// outer path against that admitted child canonicalizes both paths onto the
// replacement's QOV root, preserving its frontier pin and exact metadata. A
// QOV/record-constructor replacement uses the ordinary checked rebuild.
func rebuildFieldValueOnChangedChild(original *fieldValue, child Value) (Value, error) {
	if !isAdmittedFieldValue(original) {
		return nil, resolutionError(FieldUnsupportedChild, "field.rebuild", "foreign or malformed FieldValue")
	}
	if child == nil {
		return nil, resolutionError(RewriteNilReplacement, "field.rebuild.child", "replacement child is nil")
	}
	if inner, ok := child.(*fieldValue); ok {
		if !isAdmittedFieldValue(inner) {
			return nil, resolutionError(FieldUnsupportedChild, "field.rebuild.child", "replacement FieldValue is malformed")
		}
		requests := make([]*fieldRequest, len(original.Resolved.Accessors))
		for i := range original.Resolved.Accessors {
			requests[i] = &fieldRequest{kind: fieldRequestByOrdinal, ordinal: original.Resolved.Accessors[i].Ordinal}
		}
		rebuilt, err := resolveFieldAccess(inner, requests)
		if err != nil {
			return nil, resolutionError(FieldIncompatibleRoot, "field.rebuild", err.Error())
		}
		rebuiltField, ok := rebuilt.(*fieldValue)
		if !ok || !isAdmittedFieldValue(rebuiltField) ||
			!exactTypesEqual(original.resultType, rebuiltField.resultType) {
			return nil, resolutionError(FieldIncompatibleRoot, "field.rebuild", "fused replacement changes the field result type")
		}
		pathCopy := *rebuiltField.Resolved
		pathCopy.Accessors = append([]resolvedAccessor(nil), rebuiltField.Resolved.Accessors...)
		pathCopy.FrontierPinned = inner.Resolved.FrontierPinned
		copy := *rebuiltField
		copy.Resolved = &pathCopy
		return &copy, nil
	}
	return RebuildFieldValue(original, child)
}

// evaluateResolved evaluates the child exactly once and walks the complete
// ordinal vector.  Field display names are never consulted at runtime.
func (f *fieldValue) evaluateResolved(evalCtx any) (any, error) {
	childResult, err := f.Child.Evaluate(evalCtx)
	if err != nil || childResult == nil {
		return childResult, err
	}
	current := childResult
	expected := f.rootType
	for i := range f.Resolved.Accessors {
		if current == nil {
			return nil, nil
		}
		accessor := &f.Resolved.Accessors[i]
		switch carrier := current.(type) {
		case OrdinalRow:
			value, ok := carrier.Get(accessor.Ordinal)
			if !ok {
				return nil, resolutionError(LayoutRuntimeShape, fmt.Sprintf("field.path[%d]", i), "ordinal row is shorter than the resolved path")
			}
			current = value
		case proto.Message:
			value, readErr := readProtoOrdinal(carrier.ProtoReflect(), expected, accessor.Ordinal, i)
			if readErr != nil {
				return nil, readErr
			}
			current = value
		case protoreflect.Message:
			value, readErr := readProtoOrdinal(carrier, expected, accessor.Ordinal, i)
			if readErr != nil {
				return nil, readErr
			}
			current = value
		default:
			// Java FieldValue returns NULL for a non-Message child.
			return nil, nil
		}
		expected = accessor.fieldType
	}
	return current, nil
}
