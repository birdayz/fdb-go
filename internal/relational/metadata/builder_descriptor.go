// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// RecordLayerTable.java, TypeRepository.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package metadata

import (
	"fmt"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/google/uuid"

	storagepb "fdb.dev/internal/pb/storage"
	"fdb.dev/internal/recordlayer/protoscope"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// uuidProtoTypeName is the RELATIVE fully-qualified proto message name for
// the tuple_fields.UUID record (sfixed64 most/least bits) — no leading dot,
// exactly as Java's Type.Uuid.addProtoField stores it. Matches Java's
// Type.uuidType lowering; fdb-relational stores UUID column values as
// TupleFieldsProto.UUID instances.
const uuidProtoTypeName = "com.apple.foundationdb.record.UUID"

// relationalUnionName is the union message name Java's relational layer
// writes ("RecordTypeUnion" with the usage=UNION option —
// FileDescriptorSerializer's unionDescriptorBuilder).
const relationalUnionName = "RecordTypeUnion"

// buildFileDescriptor constructs the schema template's file descriptor in
// Java's EXACT stored shape (FileDescriptorSerializer +
// Type.Record.defineProtoType / Type.addProtoField), because the catalog
// persists these bytes (RecordMetaData.toProto().records) and a Java client
// must open a Go-created template byte-for-byte. The measured contract
// (live-JVM probe, pinned by the RFC-204 conformance byte-goldens):
//
//   - file name = template name verbatim (no ".proto", no syntax field);
//   - dependencies = "tuple_fields.proto", "record_metadata_options.proto";
//   - per TABLE (declaration order), the closure of message types the table
//     needs — the table message, struct types, nullable-array wrappers — is
//     appended in ALPHABETICAL name order (Java iterates a TreeSet,
//     TypeRepository.getMessageTypes), deduplicated template-wide by name
//     (a struct shared by two tables is emitted once, under the FIRST
//     table's batch);
//   - every non-array field is LABEL_OPTIONAL regardless of SQL nullability
//     (Type.Record.defineProtoType passes LABEL_OPTIONAL always; Java has
//     no way to express non-null scalars in RecordMetaData — the
//     RecordLayerTable.calculateDataType TODO);
//   - message-typed fields carry only type_name (no explicit TYPE_MESSAGE),
//     with RELATIVE names ("S1", "com.apple.foundationdb.record.UUID");
//   - a NON-nullable array is a flat LABEL_REPEATED field; a NULLABLE array
//     is an OPTIONAL message field referencing a synthetic single-field
//     wrapper `message W { repeated E values = 1; }` (NullableArrayWrapper);
//   - the union message "RecordTypeUnion" comes last, usage=UNION option,
//     one field per table named "<TYPE>_0" (generation 0), numbered by
//     declaration order, TYPE_MESSAGE + relative type_name + empty
//     FieldOptions and NO label.
//
// The second return value is the ORIGINAL FileDescriptorProto, retained so
// RecordMetaData.ToProto() emits these bytes verbatim instead of the
// protodesc.ToFileDescriptorProto normalization (which absolutizes type
// names and adds json_name — both byte divergences vs Java). The third is
// Java's containsNullableArray flag (DdlVisitor accumulates it over column
// definitions): whether any NullableArrayWrapper was emitted, gating the
// index key-expression wrap pass.
//
// The flag's SCOPE matches Java's, and this is CHECKED rather than assumed —
// an earlier note here recorded a suspicion that it might not, on the reasoning
// that Java accumulates the flag while visiting columns in declaration order
// and so could build an index while it was still false. Reading
// DdlVisitor.visitCreateSchemaTemplateStatement settles it the other way: the
// visitor first partitions every templateClause into per-kind lists, then
// visits structs and tables (`:422-423`, which is where `:162` sets the flag),
// and only afterwards visits the index clauses (`:434`), whose generator reads
// it at `:218`. So by the time ANY index is built the flag has accumulated over
// every column in the template — template-wide, exactly like Go's.
//
// The suspicion's named reproducer (a type with both a nullable array and a
// NOT NULL repeated field called `values`) therefore cannot separate the two
// engines on the index path, and no schema needs to be built to find that out.
func (b *Builder) buildFileDescriptor() (protoreflect.FileDescriptor, *descriptorpb.FileDescriptorProto, bool, error) {
	fdp := b.templateFileProto()

	unionOpts := &descriptorpb.MessageOptions{}
	proto.SetExtension(unionOpts, metadatapb.E_Record, &metadatapb.RecordTypeOptions{
		Usage: metadatapb.RecordTypeOptions_UNION.Enum(),
	})
	unionMsg := &descriptorpb.DescriptorProto{
		Name:    proto.String(relationalUnionName),
		Options: unionOpts,
	}

	em := &fileEmitter{
		seen:        map[string]bool{},
		seenEnums:   map[string]bool{},
		structTypes: map[string]*api.StructType{},
	}
	for i, tbl := range b.tables {
		storageName, err := em.emitTableClosure(tbl)
		if err != nil {
			return nil, nil, false, api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
				"table %q", tbl.name)
		}
		// One union entry per table generation; DDL-built templates have
		// exactly generation 0. Java sets type AND type_name here (unlike
		// ordinary message fields, which carry only type_name), an empty
		// FieldOptions, and no label — measured against the live JVM.
		unionMsg.Field = append(unionMsg.Field, &descriptorpb.FieldDescriptorProto{
			Name:     proto.String(storageName + "_0"),
			Number:   proto.Int32(int32(i + 1)), //nolint:gosec
			Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
			TypeName: proto.String(storageName),
			Options:  &descriptorpb.FieldOptions{},
		})
	}
	fdp.MessageType = append(em.messages, unionMsg)
	fdp.EnumType = em.enums
	fd, err := newTemplateFile(fdp)
	if err != nil {
		return nil, nil, false, err
	}
	return fd, fdp, em.containsNullableArray, nil
}

// templateFileProto is a template file holding no messages yet.
func (b *Builder) templateFileProto() *descriptorpb.FileDescriptorProto {
	return &descriptorpb.FileDescriptorProto{
		Name: proto.String(b.name),
		Dependency: []string{
			storagepb.File_tuple_fields_proto.Path(),
			metadatapb.File_record_metadata_options_proto.Path(),
		},
	}
}

// AuxiliaryStructDescriptor is the message the template's struct type name is
// stored as when a table uses it, or nil when name is no struct type. Java's
// DdlVisitor resolves a function's types through Builder.findType, which also
// sees an auxiliary type no table stores and the stored file therefore lacks.
func (b *Builder) AuxiliaryStructDescriptor(name string) (protoreflect.MessageDescriptor, error) {
	dt, ok := b.FindType(name)
	st, isStruct := dt.(*api.StructType)
	if !ok || !isStruct || !st.IsResolved() {
		return nil, nil
	}
	carrier := "AuxiliaryTypeCarrier"
	for _, taken := b.FindType(carrier); taken; _, taken = b.FindType(carrier) {
		carrier += "_"
	}
	em := &fileEmitter{seen: map[string]bool{}, seenEnums: map[string]bool{}, structTypes: map[string]*api.StructType{}}
	if _, err := em.emitTableClosure(tableSpec{name: carrier, columns: []ColumnSpec{NewColumnSpec("value", st, 1)}}); err != nil {
		return nil, err
	}
	fdp := b.templateFileProto()
	fdp.MessageType = em.messages
	fdp.EnumType = em.enums
	fd, err := newTemplateFile(fdp)
	if err != nil {
		return nil, err
	}
	storage, err := recordlayer.ToProtoBufCompliantName(name)
	if err != nil {
		return nil, err
	}
	return fd.Messages().ByName(protoreflect.Name(storage)), nil
}

// newTemplateFile builds the in-memory descriptor of a template file proto.
func newTemplateFile(fdp *descriptorpb.FileDescriptorProto) (protoreflect.FileDescriptor, error) {
	// Build a resolver that includes the two dependency files.
	// RegisterFile returns an error on duplicate registration; ignore it since
	// the global registry already has these files and we just want them
	// available to the local resolver.
	resolver := &protoregistry.Files{}
	_ = resolver.RegisterFile(storagepb.File_tuple_fields_proto)
	_ = resolver.RegisterFile(metadatapb.File_record_metadata_options_proto)

	// The RETAINED proto keeps Java's RELATIVE type_name references
	// ("com.apple.foundationdb.record.UUID"); protodesc's resolver wants
	// absolute names, so the in-memory descriptor builds from an
	// absolutized CLONE — the same bridge FromProto applies to
	// Java-authored files (recordlayer.AbsolutizeFieldTypeNames).
	buildable := proto.Clone(fdp).(*descriptorpb.FileDescriptorProto)
	recordlayer.AbsolutizeFieldTypeNames(buildable)
	// Two enums of the template may share a value name, as Java's DDL
	// allows (protobuf-java scopes a value under its enum); the in-memory
	// descriptor scopes them, the stored proto (fdp) does not change.
	protoscope.ScopeEnumValuesAsJava(buildable)
	fd, err := protodesc.NewFile(buildable, resolver)
	if err != nil {
		return nil, api.WrapErrorf(err, api.ErrCodeInternalError, "protodesc.NewFile")
	}
	return fd, nil
}

// fileEmitter accumulates the template's top-level messages with
// template-wide name deduplication — the Go counterpart of Java's
// FileDescriptorSerializer.registerTypeDescriptors' descriptorNames set.
type fileEmitter struct {
	messages []*descriptorpb.DescriptorProto
	seen     map[string]bool
	// enums and seenEnums are the enum half of the same rule
	// (registerTypeDescriptors' enumNames set): per table, the enums its
	// closure reaches, in name order, each emitted once, under the FIRST
	// table that reaches it. An enum no table reaches is never stored.
	enums     []*descriptorpb.EnumDescriptorProto
	seenEnums map[string]bool
	// structTypes enforces one-storage-name-one-shape template-wide. The
	// comparison normalizes the struct's OWN nullability away: a struct
	// column's nullability lives on the referencing column, not the shared
	// descriptor (Java's nullability collapse, the
	// RecordLayerTable.calculateDataType TODO — nullable and non-nullable
	// uses of one named struct share ONE descriptor; reproduced, not fixed,
	// because the collapsed descriptor is the wire shape).
	structTypes map[string]*api.StructType
	// containsNullableArray: any NullableArrayWrapper emitted (Java's
	// DdlVisitor.containsNullableArray equivalent, gating wrapArray).
	containsNullableArray bool
}

// emitTableClosure builds the table's message-type closure in a per-table
// namespace (Java: one TypeRepository per table visit), sorts it
// alphabetically, and appends the not-yet-seen names to the file. Returns
// the table's storage name.
//
// The per-table scope is measured Java behavior, not an approximation: a
// nullable array inside a struct SHARED by two tables makes Java's second
// table define a fresh wrapper (its repo cannot see the first's), whose
// message is then copied into the file even though the deduplicated struct
// still references the first wrapper — an orphan message. Byte compat means
// reproducing that, so wrapper identity is deliberately per-table.
func (em *fileEmitter) emitTableClosure(tbl tableSpec) (string, error) {
	storageName, err := recordlayer.ToProtoBufCompliantName(tbl.name)
	if err != nil {
		return "", api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "table name %q", tbl.name)
	}
	r := &tableTypeRepo{
		em:        em,
		tableName: storageName,
		msgs:      map[string]*descriptorpb.DescriptorProto{},
		enums:     map[string]*descriptorpb.EnumDescriptorProto{},
		wrappers:  map[string]string{},
		byShape:   map[string]string{},
	}
	msg := &descriptorpb.DescriptorProto{Name: proto.String(storageName)}
	// Register before walking fields: a column typed as its own table (legal
	// to EXPRESS — cycles die later in type resolution) must not recurse
	// forever here.
	r.msgs[storageName] = msg
	for _, col := range tbl.columns {
		if err := r.addField(msg, col.name, col.fieldNum, col.dt); err != nil {
			return "", api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
				"column %q", col.name)
		}
	}

	names := make([]string, 0, len(r.msgs))
	for n := range r.msgs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if em.seen[n] {
			continue
		}
		em.seen[n] = true
		em.messages = append(em.messages, r.msgs[n])
	}
	// The table's enums, the same way (TypeRepository.getEnumTypes is a
	// TreeSet too).
	enumNames := make([]string, 0, len(r.enums))
	for n := range r.enums {
		enumNames = append(enumNames, n)
	}
	sort.Strings(enumNames)
	for _, n := range enumNames {
		if em.seenEnums[n] {
			continue
		}
		em.seenEnums[n] = true
		em.enums = append(em.enums, r.enums[n])
	}
	return storageName, nil
}

// tableTypeRepo is the per-table type namespace: the closure of message
// descriptors this table's type needs, plus wrapper dedup by element type
// (Java: TypeRepository's Type->name BiMap makes equal Array types share
// one wrapper within a repo).
type tableTypeRepo struct {
	em        *fileEmitter
	tableName string // wrapper-name derivation input (per-table wrapper identity)
	msgs      map[string]*descriptorpb.DescriptorProto
	enums     map[string]*descriptorpb.EnumDescriptorProto
	wrappers  map[string]string // element type's javaTypeKey -> wrapper message name
	// byShape is TypeRepository.Builder's typeToNameMap: a struct or enum
	// type's javaTypeKey to the name of the first type of that shape this
	// table's closure registered. A later type of the same shape is not
	// defined; its fields reference the first's name (addTypeIfNeeded,
	// TypeRepository.java:497-510).
	byShape map[string]string
}

// javaTypeKey is the identity Java's TypeRepository keys a table's types by:
// Type.equals over the type with its own nullability canonicalized
// (TypeRepository.canonicalizeNullability). That equality is structural and
// name-blind: an enum is its values, name and number (Type.java:1895-1910,
// :2071-2080), a record its fields, each by name, index and type
// (:2395-2411, :2824-2838), an array its element, all recursively, and a
// nested type's own nullability counts. So two enums declared with the same
// values are ONE type to Java, and so are two structs with the same fields.
func javaTypeKey(dt api.DataType) string {
	var b strings.Builder
	writeJavaTypeKey(&b, dt, true, map[*api.StructType]bool{})
	return b.String()
}

func writeJavaTypeKey(b *strings.Builder, dt api.DataType, top bool, visiting map[*api.StructType]bool) {
	fmt.Fprintf(b, "%d", dt.Code())
	if top || dt.IsNullable() {
		b.WriteString("?")
	}
	switch t := dt.(type) {
	case *api.EnumType:
		b.WriteString("[")
		for _, v := range t.Values() {
			fmt.Fprintf(b, "%q=%d,", v.Name(), v.Number())
		}
		b.WriteString("]")
	case *api.StructType:
		if visiting[t] {
			// A struct reaching itself: the cycle is keyed by name, which is
			// all a recursive reference can compare by here.
			fmt.Fprintf(b, "<%q>", t.Name())
			return
		}
		visiting[t] = true
		defer delete(visiting, t)
		b.WriteString("{")
		for i := 0; i < t.NumFields(); i++ {
			f := t.Field(i)
			fmt.Fprintf(b, "%q#%d:", f.Name(), f.Index())
			writeJavaTypeKey(b, f.Type(), false, visiting)
			b.WriteString(";")
		}
		b.WriteString("}")
	case *api.ArrayType:
		b.WriteString("(")
		writeJavaTypeKey(b, t.ElementType(), false, visiting)
		b.WriteString(")")
	case *api.VectorType:
		fmt.Fprintf(b, "<%d,%d>", t.Dimensions(), t.Precision())
	}
}

// addField appends one field to msg following Java's addProtoField
// dispatch: LABEL_OPTIONAL for everything except flat non-nullable arrays
// (LABEL_REPEATED) — nullability of scalars/structs does NOT reach the
// label.
func (r *tableTypeRepo) addField(msg *descriptorpb.DescriptorProto, userName string, number int32, dt api.DataType) error {
	fieldName, err := recordlayer.ToProtoBufCompliantName(userName)
	if err != nil {
		return api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "field name %q", userName)
	}
	f := &descriptorpb.FieldDescriptorProto{
		Name:   proto.String(fieldName),
		Number: proto.Int32(number),
	}
	if at, ok := dt.(*api.ArrayType); ok {
		if at.IsNullable() {
			wrapperName, werr := r.wrapperFor(at.ElementType())
			if werr != nil {
				return werr
			}
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
			f.TypeName = proto.String(wrapperName)
		} else {
			if serr := r.setFieldType(f, at.ElementType()); serr != nil {
				return serr
			}
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}
	} else {
		if serr := r.setFieldType(f, dt); serr != nil {
			return serr
		}
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	}
	msg.Field = append(msg.Field, f)
	return nil
}

// setFieldType fills the field's type or type_name (never both for message
// kinds — Java's Record/Uuid addProtoField set only type_name; the union
// entry is the one deliberate exception, handled by the caller).
func (r *tableTypeRepo) setFieldType(f *descriptorpb.FieldDescriptorProto, dt api.DataType) error {
	setScalar := func(t descriptorpb.FieldDescriptorProto_Type) {
		f.Type = t.Enum()
	}
	switch dt.Code() {
	case api.CodeBoolean:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_BOOL)
	case api.CodeInteger:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_INT32)
	case api.CodeLong:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_INT64)
	case api.CodeFloat:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_FLOAT)
	case api.CodeDouble:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_DOUBLE)
	case api.CodeString:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_STRING)
	case api.CodeBytes:
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_BYTES)
	case api.CodeDate, api.CodeTimestamp:
		// Go extension (Java's relational grammar has no DATE/TIMESTAMP
		// primitive); stored as ISO strings.
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_STRING)
	case api.CodeVector:
		// TYPE_BYTES plus the vectorOptions field extension carrying
		// precision and dimensions — measured Java shape
		// ([com.apple.foundationdb.record.field] { vectorOptions {...} }).
		vt := dt.(*api.VectorType)
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_BYTES)
		opts := &descriptorpb.FieldOptions{}
		proto.SetExtension(opts, metadatapb.E_Field, &metadatapb.FieldOptions{
			VectorOptions: &metadatapb.FieldOptions_VectorOptions{
				Precision:  proto.Int32(int32(vt.Precision())),  //nolint:gosec
				Dimensions: proto.Int32(int32(vt.Dimensions())), //nolint:gosec
			},
		})
		f.Options = opts
	case api.CodeUUID:
		// Java emits the RELATIVE fully-qualified name (no leading dot) and
		// no explicit TYPE_MESSAGE — measured.
		f.TypeName = proto.String(uuidProtoTypeName)
	case api.CodeStruct:
		st := dt.(*api.StructType)
		name, err := r.defineStruct(st)
		if err != nil {
			return err
		}
		f.TypeName = proto.String(name)
	case api.CodeEnum:
		// Type.Enum.addProtoField sets the proto type AND the type name
		// (unlike a message field, which carries only the type name).
		name, err := r.defineEnum(dt.(*api.EnumType))
		if err != nil {
			return err
		}
		setScalar(descriptorpb.FieldDescriptorProto_TYPE_ENUM)
		f.TypeName = proto.String(name)
	case api.CodeArray:
		// An array element that is itself an array — inexpressible in the
		// SQL grammar (columnDefinition has a single ARRAY suffix).
		return api.NewError(api.ErrCodeUnsupportedOperation,
			"array-of-array column types are not supported")
	default:
		return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"unsupported DataType code %v", dt.Code())
	}
	return nil
}

// defineStruct registers the struct's message descriptor (and recursively
// its field types) in the per-table namespace, returning its storage name.
// Mirrors Type.Record.defineProtoType: field numbers are declaration index
// + 1, every field LABEL_OPTIONAL unless an array.
func (r *tableTypeRepo) defineStruct(st *api.StructType) (string, error) {
	if st.Name() == "" {
		return "", api.NewError(api.ErrCodeInvalidSchemaTemplate,
			"struct column type must be named")
	}
	storage, err := recordlayer.ToProtoBufCompliantName(st.Name())
	if err != nil {
		return "", api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "struct name %q", st.Name())
	}
	// One name, one shape — template-wide. Nullability normalized away (the
	// collapse described on fileEmitter.structTypes). Identity short-circuits
	// first so a self-referential struct re-entering mid-build is accepted
	// rather than mis-flagged against a still-empty descriptor.
	if prev, seenShape := r.em.structTypes[storage]; seenShape {
		if !(prev == st || prev.WithNullable(false).Equal(st.WithNullable(false))) {
			return "", api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"struct type %q declared twice with different shapes", st.Name())
		}
	} else {
		r.em.structTypes[storage] = st
	}
	if _, ok := r.msgs[storage]; ok {
		return storage, nil
	}
	// A struct of a shape this table already defined under another name is
	// that type to Java: the field references the first name.
	key := javaTypeKey(st)
	if first, ok := r.byShape[key]; ok {
		return first, nil
	}
	r.byShape[key] = storage
	msg := &descriptorpb.DescriptorProto{Name: proto.String(storage)}
	r.msgs[storage] = msg // register BEFORE recursing (self-reference guard)
	for i := 0; i < st.NumFields(); i++ {
		fld := st.Field(i)
		if err := r.addField(msg, fld.Name(), int32(fld.Index()+1), fld.Type()); err != nil { //nolint:gosec
			return "", api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
				"struct %q field %q", st.Name(), fld.Name())
		}
	}
	return storage, nil
}

// defineEnum registers the enum's descriptor in the per-table namespace,
// returning its storage name: Type.Enum.defineProtoType over
// DataTypeUtils.toRecordLayerType's Type.Enum.fromValuesWithName, so the
// enum's name and each value's go through toProtoBufCompliantName, and the
// numbers are the declared ones (0..n-1 from DDL).
func (r *tableTypeRepo) defineEnum(et *api.EnumType) (string, error) {
	storage, err := recordlayer.ToProtoBufCompliantName(et.Name())
	if err != nil {
		return "", api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "enum name %q", et.Name())
	}
	if _, ok := r.enums[storage]; ok {
		return storage, nil
	}
	// An enum with the values of one this table already defined is that
	// type to Java: the field references the first name, and this one is
	// not stored unless another table reaches it first.
	key := javaTypeKey(et)
	if first, ok := r.byShape[key]; ok {
		return first, nil
	}
	r.byShape[key] = storage
	ed := &descriptorpb.EnumDescriptorProto{Name: proto.String(storage)}
	for _, v := range et.Values() {
		valueName, verr := recordlayer.ToProtoBufCompliantName(v.Name())
		if verr != nil {
			return "", api.WrapErrorf(verr, api.ErrCodeInvalidSchemaTemplate, "enum %q value %q", et.Name(), v.Name())
		}
		ed.Value = append(ed.Value, &descriptorpb.EnumValueDescriptorProto{
			Name:   proto.String(valueName),
			Number: proto.Int32(int32(v.Number())), //nolint:gosec
		})
	}
	r.enums[storage] = ed
	return storage, nil
}

// wrapperFor returns (defining on first use) the per-table NullableArrayWrapper
// message for the given element type: message W { repeated E values = 1; }.
//
// NAME divergence, deliberate and documented: Java names the wrapper
// ProtoUtils.uniqueTypeName() = "__type__" + UUID.randomUUID() — a fresh
// RANDOM name on every serialization (measured: two identical templates get
// different wrapper names). Every reader is structural
// (NullableArrayUtils.isWrappedArrayDescriptor checks shape, never the
// name), so any name is wire-valid; Go keeps Java's exact FORMAT but
// derives the UUID deterministically from (table, element type) so that
// identical DDL produces identical bytes. The byte-goldens compare with
// wrapper names normalized on both sides — Java's own nondeterminism makes
// literal equality on this one token unpinnable.
func (r *tableTypeRepo) wrapperFor(elem api.DataType) (string, error) {
	sig := elem.String()
	r.em.containsNullableArray = true
	// One wrapper per element type as Java's repository sees it (javaTypeKey:
	// arrays of two same-valued enums share one); the name still derives from
	// the first element type's rendering.
	key := javaTypeKey(elem)
	if name, ok := r.wrappers[key]; ok {
		return name, nil
	}
	name := "__type__" + strings.ReplaceAll(
		uuid.NewSHA1(uuid.NameSpaceOID, []byte(r.tableName+"\x00"+sig)).String(), "-", "_")
	r.wrappers[key] = name
	msg := &descriptorpb.DescriptorProto{Name: proto.String(name)}
	vf := &descriptorpb.FieldDescriptorProto{
		Name:   proto.String(wrappedArrayFieldName),
		Number: proto.Int32(1),
		Label:  descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
	}
	if err := r.setFieldType(vf, elem); err != nil {
		return "", err
	}
	msg.Field = append(msg.Field, vf)
	r.msgs[name] = msg
	return name, nil
}
