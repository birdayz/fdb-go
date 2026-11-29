// Portions derived from FoundationDB Record Layer (FieldValue.java),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func resolveFieldAccess(child Value, requests []*fieldRequest) (Value, error) {
	switch typed := child.(type) {
	case *quantifiedObjectValue:
		if typed == nil || typed.flowed == nil || typed.correlation.IsZero() {
			return nil, resolutionError(FieldUnsupportedChild, "field.child", "malformed quantified object child")
		}
		return resolveAgainstQOV(typed, nil, requests)
	case *fieldValue:
		if !isAdmittedFieldValue(typed) {
			return nil, resolutionError(FieldUnsupportedChild, "field.child", "malformed field child")
		}
		base := typed.Child.(*quantifiedObjectValue)
		prefix := make([]resolvedAccessor, len(typed.Resolved.Accessors))
		copy(prefix, typed.Resolved.Accessors)
		resolved, err := resolveAgainstQOV(base, prefix, requests)
		if err != nil || !typed.Resolved.FrontierPinned {
			return resolved, err
		}
		fused, ok := resolved.(*fieldValue)
		if !ok || !isAdmittedFieldValue(fused) {
			return nil, resolutionError(FieldUnsupportedChild, "field.child", "pinned suffix resolution did not produce an exact field")
		}
		pathCopy := *fused.Resolved
		pathCopy.Accessors = append([]resolvedAccessor(nil), fused.Resolved.Accessors...)
		pathCopy.FrontierPinned = true
		resultCopy := *fused
		resultCopy.Resolved = &pathCopy
		return &resultCopy, nil
	case *RecordConstructorValue:
		return resolveAgainstRecordConstructor(typed, requests)
	case *PromoteValue:
		// A promoted record literal (a struct argument bound to a macro's
		// typed parameter): read the field through the per-field promotion.
		if pushed, ok := promoteIntoRecordConstructor(typed.Child, typed.Target); ok {
			return resolveAgainstRecordConstructor(pushed, requests)
		}
		return nil, resolutionError(FieldUnsupportedChild, "field.child", "field child is a promotion of a non-constructor")
	default:
		// Do not call an open Value method at this admission boundary.
		return nil, resolutionError(FieldUnsupportedChild, "field.child", "field child is not a QOV, admitted FieldValue, or record constructor")
	}
}

func resolveAgainstQOV(
	qov *quantifiedObjectValue,
	prefix []resolvedAccessor,
	requests []*fieldRequest,
) (Value, error) {
	root := qov.flowed
	current := root
	nullable := root.nullable
	accessors := make([]resolvedAccessor, 0, len(prefix)+len(requests))
	if len(prefix) != 0 {
		for i := range prefix {
			resolved, next, stepNullable, err := resolveOrdinalStep(current, prefix[i].Ordinal, fmt.Sprintf("field.prefix[%d]", i))
			if err != nil {
				return nil, resolutionError(FieldIncompatibleRoot, fmt.Sprintf("field.prefix[%d]", i), err.Error())
			}
			// Preserve display metadata from the already-admitted inner path.
			resolved.Field = prefix[i].Field
			accessors = append(accessors, resolved)
			current = next
			nullable = nullable || stepNullable
		}
	}
	for i, request := range requests {
		resolved, next, stepNullable, err := resolveRequestStep(current, request, len(requests)-i > 1, fmt.Sprintf("field.path[%d]", i))
		if err != nil {
			return nil, err
		}
		accessors = append(accessors, resolved)
		current = next
		nullable = nullable || stepNullable
	}
	result := exactWithNullability(current, nullable)
	// The QOV's captured exact root is the only authority for the physical
	// ordinal domain.  Callers never supply this token: deriving it here makes
	// every admitted FieldValue domain-complete while keeping the initial path
	// source-relative (unpinned).
	path := &fieldPath{
		Accessors: accessors,
		// thawShared, not thaw: the graph is read for its column names and
		// discarded on the next line. A defensive copy here allocated a whole
		// Type graph per resolution to answer a question about an immutable
		// handle, and field resolution is on the planner's inner loop.
		Domain: ordinalDomainOfExact(root),
	}
	return &fieldValue{
		Field:      accessors[len(accessors)-1].Field,
		Typ:        result.thaw(),
		Child:      qov,
		Resolved:   path,
		rootType:   root,
		resultType: result,
	}, nil
}

func resolveRequestStep(
	current *exactType,
	request *fieldRequest,
	mustDescend bool,
	location string,
) (resolvedAccessor, *exactType, bool, error) {
	if current == nil || current.code != TypeCodeRecord {
		return resolvedAccessor{}, nil, false, resolutionError(FieldNonRecord, location, "field step does not address a record")
	}
	if current.anyRecord {
		return resolvedAccessor{}, nil, false, resolutionError(TypeErased, location, "field layout of AnyRecord is erased")
	}
	ordinal := -1
	switch request.kind {
	case fieldRequestByOrdinal:
		ordinal = request.ordinal
	case fieldRequestByNameAndOrdinal:
		// BOTH authorities are stated, so the ORDINAL SELECTS and the NAME
		// VERIFIES.
		//
		// Name AMBIGUITY is therefore not an error on this kind; it is the
		// situation the kind exists for. A row may legitimately carry two
		// same-named columns — `GROUP BY ot.k, it.k` produces an aggregate whose
		// output row is [K, K, COUNT(*)] — and "the K at slot 1" is a complete
		// question. Routing it through the by-name scan answered AMBIGUOUS for a
		// request that names exactly one field, which left the aggregate unable
		// to state its own provided ordering: HintOrdering declined, the ORDER BY
		// it already satisfies stopped matching, and the planner stacked a SECOND
		// InMemorySort above it. Rows stay correct, so only a plan assertion can
		// see that.
		ordinal = request.ordinal
		if ordinal >= 0 && ordinal < len(current.fields) {
			if current.fields[ordinal].name != request.name {
				return resolvedAccessor{}, nil, false, resolutionError(FieldNameOrdinalMismatch, location, "field name and ordinal select different fields")
			}
			break
		}
		// The ordinal cannot address this record. When the NAME can, the two
		// authorities disagree and that is the sharper diagnosis — the same one
		// this kind reported before the ordinal became the selector. Otherwise
		// fall through to the ordinal range errors below.
		for i := range current.fields {
			if current.fields[i].name == request.name {
				return resolvedAccessor{}, nil, false, resolutionError(FieldNameOrdinalMismatch, location, "field name and ordinal select different fields")
			}
		}
	case fieldRequestByName:
		matches := 0
		for i := range current.fields {
			if current.fields[i].name == request.name {
				matches++
				ordinal = i
			}
		}
		if matches == 0 {
			return resolvedAccessor{}, nil, false, resolutionError(FieldUnknownName, location, "record contains no field with the requested semantic name")
		}
		if matches > 1 {
			return resolvedAccessor{}, nil, false, resolutionError(FieldAmbiguousName, location, "record contains multiple fields with the requested semantic name")
		}
	default:
		return resolvedAccessor{}, nil, false, resolutionError(FieldInvalidRequest, location, "malformed field request kind")
	}
	if ordinal < 0 {
		return resolvedAccessor{}, nil, false, resolutionError(FieldNegativeOrdinal, location, "field ordinal is negative")
	}
	if ordinal >= len(current.fields) {
		return resolvedAccessor{}, nil, false, resolutionError(FieldOutOfRange, location, "field ordinal is outside the record")
	}
	field := current.fields[ordinal]
	if mustDescend {
		if field.typ.code != TypeCodeRecord {
			return resolvedAccessor{}, nil, false, resolutionError(FieldNonRecord, location, "non-final field step selects a scalar")
		}
		if field.typ.anyRecord {
			return resolvedAccessor{}, nil, false, resolutionError(TypeErased, location, "non-final field step selects an AnyRecord with erased layout")
		}
	}
	return resolvedAccessor{
		Field:     field.name,
		Ordinal:   ordinal,
		fieldType: field.typ,
	}, field.typ, field.typ.nullable, nil
}

func resolveOrdinalStep(current *exactType, ordinal int, location string) (resolvedAccessor, *exactType, bool, error) {
	return resolveRequestStep(current, &fieldRequest{kind: fieldRequestByOrdinal, ordinal: ordinal}, false, location)
}

func resolveAgainstRecordConstructor(constructor *RecordConstructorValue, requests []*fieldRequest) (Value, error) {
	if constructor == nil {
		return nil, resolutionError(FieldNilChild, "field.child", "record constructor is typed nil")
	}
	root, err := exactRecordConstructorType(constructor)
	if err != nil {
		return nil, err
	}
	first, next, stepNullable, err := resolveRequestStep(root, requests[0], len(requests) > 1, "field.path[0]")
	if err != nil {
		return nil, err
	}
	selected := constructor.Fields[first.Ordinal].Value
	if selected == nil {
		return nil, resolutionError(FieldUnsupportedChild, "field.child.record", "selected record-constructor child is nil")
	}
	selectedType, err := exactTypeOfKnownValue(selected)
	if err != nil {
		return nil, err
	}
	accessResult := exactWithNullability(next, root.nullable || stepNullable)
	if len(requests) == 1 {
		if !exactTypesEqual(selectedType, accessResult) {
			return nil, resolutionError(FieldIncompatibleRoot, "field.child.record", "record-constructor collapse would change result nullability or type")
		}
		return selected, nil
	}
	resolved, err := resolveFieldAccess(selected, requests[1:])
	if err != nil {
		return nil, err
	}
	resolvedType, err := exactTypeOfKnownValue(resolved)
	if err != nil {
		return nil, err
	}
	// The outer constructor can only collapse when it does not widen the nested
	// result.  Otherwise a bound QOV is required to preserve Java's OR rule.
	if root.nullable && !resolvedType.nullable {
		return nil, resolutionError(FieldIncompatibleRoot, "field.child.record", "nullable record constructor requires a QOV boundary")
	}
	return resolved, nil
}

func exactRecordConstructorType(constructor *RecordConstructorValue) (*exactType, error) {
	srcFields := make([]Field, len(constructor.Fields))
	children := make([]*exactType, len(constructor.Fields))
	for i := range constructor.Fields {
		fieldType, err := exactTypeOfKnownValue(constructor.Fields[i].Value)
		if err != nil {
			return nil, err
		}
		name := constructor.Fields[i].Name
		if name == "" {
			name = OrdinalFieldName(i)
		}
		srcFields[i] = Field{Name: name, Ordinal: i, FieldType: nil}
		children[i] = fieldType
	}
	// Interned like every other exact node. It is not merely an optimisation
	// here: the intern probe compares CHILDREN BY POINTER, which is only exact
	// while every path yields an interned node, so a record built outside the
	// table would compare unequal to an identical interned one and silently
	// defeat the sharing of everything above it.
	probe := exactProbe{
		code:      TypeCodeRecord,
		name:      constructor.typeName,
		srcFields: srcFields,
		children:  children,
	}
	return internedExactType(&probe, func() *exactType {
		fields := make([]exactField, len(srcFields))
		for i := range srcFields {
			fields[i] = exactField{name: srcFields[i].Name, ordinal: i, typ: children[i]}
		}
		return &exactType{code: TypeCodeRecord, name: constructor.typeName, fields: fields}
	}), nil
}

func exactTypeOfKnownValue(value Value) (*exactType, error) {
	switch typed := value.(type) {
	case *quantifiedObjectValue:
		if typed == nil || typed.flowed == nil {
			return nil, resolutionError(FieldUnsupportedChild, "field.child", "malformed QOV")
		}
		return typed.flowed, nil
	case *fieldValue:
		if !isAdmittedFieldValue(typed) {
			return nil, resolutionError(FieldUnsupportedChild, "field.child", "malformed FieldValue")
		}
		return typed.resultType, nil
	case *RecordConstructorValue:
		return exactRecordConstructorType(typed)
	case nil:
		return nil, resolutionError(FieldUnsupportedChild, "field.child", "nil record-constructor child")
	default:
		// Any other column is a scalar computed from its inputs (a function, a
		// CARDINALITY, a comparison); its declared type is its exact type, and
		// a type that does not snapshot fails here.
		handle, err := SnapshotExactType(value.Type())
		if err != nil {
			return nil, err
		}
		return handle.(*exactType), nil
	}
}

func exactWithNullability(source *exactType, nullable bool) *exactType {
	if source == nil || source.nullable == nullable || source.code == TypeCodeRelation {
		return source
	}
	// Field-by-field rather than `*source`: the struct carries memos whose answers
	// belong to the handle that derived them. Copying them wholesale would hand
	// the derived handle an answer it never computed — and this function exists
	// precisely to produce a handle that DIFFERS from its source, so the two are
	// not interchangeable by construction. The interned build below starts from
	// zero memos for the same reason, and sharing one node per distinct
	// (shape, nullability) is what makes filling them once enough.
	//
	// A PRIMITIVE'S SHARED NODE LIVES IN THE STATIC TABLE, which is deliberately
	// never inserted into the intern shards. Probing the dynamic table for one
	// therefore mints a SECOND object for a (code, nullable) sharedPrimitiveExactTypes
	// already owns — same intern hash, exactTypesEqual, different pointer. That is
	// not a wrong type, and it is worse than it looks: children compare BY POINTER,
	// so a record whose field child came from here stops matching the identical
	// record whose child came from snapshotExactType, and the duplication propagates
	// upward through every composite built over it.
	//
	// Widening a resolved field path is exactly where primitives arrive, so this was
	// the hot case, not an edge one. Route them back to the same table
	// snapshotExactType's primitive arm uses. The structural guards are belt and
	// braces: a code in that table cannot carry fields, an element or enum values.
	if _, isPrimitive := sharedPrimitiveExactTypes[source.code]; isPrimitive &&
		len(source.fields) == 0 && source.element == nil &&
		len(source.enumValues) == 0 && !source.anyRecord {
		return sharedPrimitiveExactType(source.code, nullable)
	}
	// Everything below is a composite. Interned like every other exact node, because
	// the probe compares CHILDREN BY POINTER: a widened record built outside the
	// table would compare unequal to an identical interned one and defeat the
	// sharing of everything above it.
	//
	// These two slices are heap-allocated per call, where snapshotExactType's record
	// arm deliberately gathers its children into a stack array "so the common call
	// allocates NOTHING". The arms differ on purpose, and now defensibly: with
	// primitives returning above, every call that reaches here is widening a
	// COMPOSITE, which is rare next to snapshotting one — exactWithNullability never
	// appeared as a term in the allocation profiles that drove this campaign, while
	// snapshotExactType ran 243.8 million times. Copy the stack-buffer trick over if
	// a profile ever disagrees; do not do it for symmetry.
	srcFields := make([]Field, len(source.fields))
	children := make([]*exactType, len(source.fields))
	for i := range source.fields {
		srcFields[i] = Field{Name: source.fields[i].name, Ordinal: source.fields[i].ordinal}
		children[i] = source.fields[i].typ
	}
	probe := exactProbe{
		code:      source.code,
		precision: source.precision, dimensions: source.dimensions,
		nullable:   nullable,
		anyRecord:  source.anyRecord,
		name:       source.name,
		srcFields:  srcFields,
		children:   children,
		element:    source.element,
		enumValues: source.enumValues,
	}
	return internedExactType(&probe, func() *exactType {
		return &exactType{
			code:      source.code,
			precision: source.precision, dimensions: source.dimensions,
			nullable:   nullable,
			anyRecord:  source.anyRecord,
			name:       source.name,
			fields:     source.fields,
			element:    source.element,
			enumValues: source.enumValues,
		}
	})
}

// protoShapeVerdict is one memoized answer from protoRecordShapeCompatible,
// stored whole so a reader can never see a descriptor paired with a different
// descriptor's verdict. See exactType.protoShape for why it is a single entry.
type protoShapeVerdict struct {
	descriptor  protoreflect.MessageDescriptor
	compatible  bool
	unambiguous bool
}

// protoShapeCompatibleCached is protoRecordShapeCompatible with its answer
// remembered per (descriptor, expected). The underlying question is a pure
// function of two immutable things — a descriptor and a captured exact type —
// but it was being re-answered on every column read of every row, which made a
// full scan pay O(fields²) per row for a verdict that cannot change within one
// scan.
func protoShapeCompatibleCached(descriptor protoreflect.MessageDescriptor, expected *exactType) bool {
	verdict := protoShapeVerdictCached(descriptor, expected)
	return verdict != nil && verdict.compatible
}

func protoShapeVerdictCached(descriptor protoreflect.MessageDescriptor, expected *exactType) *protoShapeVerdict {
	if descriptor == nil || expected == nil {
		return nil
	}
	if cached := expected.protoShape.Load(); cached != nil && cached.descriptor == descriptor {
		return cached
	}
	verdict := &protoShapeVerdict{
		descriptor:  descriptor,
		compatible:  protoRecordShapeCompatible(descriptor, expected),
		unambiguous: protoFieldNamesUnambiguous(expected),
	}
	expected.protoShape.Store(verdict)
	return verdict
}

func readProtoOrdinal(message protoreflect.Message, expected *exactType, ordinal, depth int) (any, error) {
	if !protoShapeCompatibleCached(message.Descriptor(), expected) {
		return nil, resolutionError(LayoutRuntimeShape, fmt.Sprintf("field.path[%d]", depth), "protobuf descriptor disagrees with the captured exact record shape")
	}
	fields := message.Descriptor().Fields()
	if ordinal < 0 || ordinal >= fields.Len() {
		return nil, resolutionError(LayoutRuntimeShape, fmt.Sprintf("field.path[%d]", depth), "protobuf descriptor is shorter than the resolved path")
	}
	field := fields.Get(ordinal)
	if !ProtoFieldReadsValue(message, field) {
		return nil, nil
	}
	return ProtoFieldToRowValue(field, message.Get(field)), nil
}

// ProtoRecordDescriptorCompatible admits a protobuf-backed output carrier
// against an exact logical declaration. Storage is addressed by ordinal, not
// logical field names. Logical scalar/record nullability is not descriptor
// presence; nullable arrays may also read an already-unwrapped repeated field.
// Duplicate declared names are not representable as a protobuf record type;
// machinery-owned duplicate columns retain their ordinal-row representation.
func ProtoRecordDescriptorCompatible(descriptor protoreflect.MessageDescriptor, declared ExactTypeHandle) bool {
	handle, ok := AsExactTypeHandle(declared)
	if !ok {
		return false
	}
	verdict := protoShapeVerdictCached(descriptor, handle.(*exactType))
	return verdict != nil && verdict.compatible && verdict.unambiguous
}

// Name unambiguity is also a pure function of the captured type. Memoize it
// with descriptor admission so each output row does not rebuild a name set.
func protoFieldNamesUnambiguous(typ *exactType) bool {
	if typ == nil {
		return true
	}
	seen := make(map[string]struct{}, len(typ.fields))
	for _, field := range typ.fields {
		if field.name != "" {
			if _, exists := seen[field.name]; exists {
				return false
			}
			seen[field.name] = struct{}{}
		}
		if !protoFieldNamesUnambiguous(field.typ) {
			return false
		}
	}
	return protoFieldNamesUnambiguous(typ.element)
}

func protoRecordShapeCompatible(descriptor protoreflect.MessageDescriptor, expected *exactType) bool {
	if descriptor == nil || expected == nil || expected.code != TypeCodeRecord || expected.anyRecord || descriptor.Fields().Len() != len(expected.fields) {
		return false
	}
	for i := 0; i < descriptor.Fields().Len(); i++ {
		if !protoFieldShapeCompatible(descriptor.Fields().Get(i), expected.fields[i].typ) {
			return false
		}
	}
	return true
}

func protoFieldShapeCompatible(field protoreflect.FieldDescriptor, expected *exactType) bool {
	if field == nil || expected == nil {
		return false
	}
	if list, wrapped, ok := EffectiveListField(field); ok {
		return expected.code == TypeCodeArray && expected.element != nil &&
			(!wrapped || expected.nullable) &&
			protoScalarShapeCompatible(list, expected.element)
	}
	if field.IsMap() {
		return false
	}
	return protoScalarShapeCompatible(field, expected)
}

// protoScalarShapeCompatible answers whether a captured exact type can read the
// value a descriptor stores. The scalar answer is DELEGATED to
// ScalarTypeForProtoKind — the one authority that types stored columns — rather
// than restated as a switch here.
//
// It was restated, and the two copies had drifted. The mapper carries every
// unsigned and fixed integer kind as LONG (the runtime materializer emits
// int64 for them) and carries an alias-bearing enum as LONG too, because the
// engine's EnumType refuses number aliases. This switch had no case for either,
// so both fell to `default: return false` — and the caller reads false as "this
// descriptor disagrees with the captured shape", which rejects the WHOLE
// protobuf row before any ordinal can be read. A table with a `uint64` column
// was unreadable through this path, which matters most for exactly the records
// this port exists to share: Java writes them.
//
// NULLABILITY IS DELIBERATELY NOT COMPARED, and that is not an oversight to fix
// later. The DDL emitter never emits proto2 `required`
// (metadata.TestDDLEmitterNeverEmitsRequired pins it), so every column this
// engine creates is `optional` and protoFieldNullable reports true for it —
// NOT NULL columns and primary keys included. Requiring the captured
// nullability to equal the descriptor's presence would therefore reject every
// primary key in every table. The captured type is the authority on
// nullability; the descriptor is the authority on the value's SHAPE, and this
// function answers only the second question.
func protoScalarShapeCompatible(field protoreflect.FieldDescriptor, expected *exactType) bool {
	if field == nil || expected == nil {
		return false
	}
	switch field.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		// A record's compatibility is STRUCTURAL and stays here: comparing type
		// codes alone would accept any record for any other.
		if string(field.Message().FullName()) == uuidProtoMessageName {
			return expected.code == TypeCodeUuid
		}
		if expected.code == TypeCodeRecord && expected.anyRecord {
			return true
		}
		return expected.code == TypeCodeRecord && protoRecordShapeCompatible(field.Message(), expected)
	}
	// The CODE, not the Type. This runs per field read per row, and building the
	// Type here allocated one per scalar — plus a value slice and a number set
	// for every enum — to answer a question about an int. ScalarCodeForProtoKind
	// is the same authority with the construction left out, so delegation is
	// preserved and the allocation is not.
	mapped, ok := ScalarCodeForProtoKind(field)
	if !ok || mapped == TypeCodeUnknown {
		return false
	}
	if mapped == expected.code {
		if mapped == TypeCodeVector {
			v := vectorTypeForProtoField(field)
			return v != nil && v.Precision == expected.precision && v.Dimensions == expected.dimensions
		}
		return true
	}
	// The two STORAGE ALIASES, kept explicitly: a SQL type whose stored carrier
	// is a different code. Everything else must match the mapper exactly.
	switch expected.code {
	case TypeCodeVersion:
		return mapped == TypeCodeLong
	case TypeCodeDate, TypeCodeTimestamp:
		return mapped == TypeCodeString
	}
	return false
}

// promoteIntoRecordConstructor distributes a record promotion over a record
// constructor's fields, renaming them to the target's.
func promoteIntoRecordConstructor(child Value, target Type) (*RecordConstructorValue, bool) {
	rcv, ok := child.(*RecordConstructorValue)
	rt, isRecord := target.(*RecordType)
	if !ok || !isRecord || len(rcv.Fields) != len(rt.Fields) {
		return nil, false
	}
	fields := make([]RecordConstructorField, len(rcv.Fields))
	for i, f := range rcv.Fields {
		want := rt.Fields[i].FieldType
		v := f.Value
		if !v.Type().Equals(want) {
			if nested, ok := promoteIntoRecordConstructor(v, want); ok {
				v = nested
			} else {
				v = NewPromoteValue(v, want)
			}
		}
		fields[i] = RecordConstructorField{Name: rt.Fields[i].Name, Value: v}
	}
	return NewRawRecordConstructorValue(fields...), true
}
