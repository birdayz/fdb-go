// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// RecordLayerTable.java, TypeRepository.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package metadata

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// Build materialises the schema template. Returns an error when no
// tables are registered or types cannot be mapped to proto field types.
//
// A name no escape makes a protobuf identifier (ProtoUtils.InvalidNameException,
// from a table, column, type, enum or enum value) is refused as Java's
// PlanGenerator refuses it for every statement it generates, DDL included:
// 42602 INVALID_NAME with the exception's own message (PlanGenerator.java:270).
func (b *Builder) Build() (*RecordLayerSchemaTemplate, error) {
	tmpl, err := b.build()
	var invalidName *recordlayer.InvalidNameError
	if err != nil && errors.As(err, &invalidName) {
		return nil, api.WrapStatedError(api.ErrCodeInvalidName, invalidName.Message, err)
	}
	return tmpl, err
}

func (b *Builder) build() (*RecordLayerSchemaTemplate, error) {
	if err := b.validateForBuild(); err != nil {
		return nil, err
	}

	// Resolve forward type references (CREATE TYPE AS STRUCT used before
	// declaration) before any descriptor is emitted — Java's build() runs
	// resolveTypes when any table or auxiliary type is unresolved.
	if b.needsTypeResolution() {
		if rerr := b.resolveTypes(); rerr != nil {
			return nil, rerr
		}
	}

	fd, fdp, containsNullableArray, err := b.buildFileDescriptor()
	if err != nil {
		return nil, api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "build file descriptor")
	}

	mdBuilder := b.newMetaDataBuilder(fd, fdp)
	// NO record count key: the stored template bytes must match Java's, and
	// Java's RecordMetadataSerializer never sets one — Java core marks
	// getRecordCountKey @API(DEPRECATED), superseded by COUNT-type indexes.
	// (Setting one here also bumped the metadata version past Java's.)
	// Byte-golden-pinned. The cost model's per-type row counts went with
	// it; the COUNT-index + CardinalitiesProperty replacement is booked in
	// TODO.md.

	for tableIdx, tbl := range b.tables {
		if terr := b.registerTable(mdBuilder, tableIdx, tbl, containsNullableArray); terr != nil {
			return nil, terr
		}
	}

	md, err := mdBuilder.Build()
	if err != nil {
		code := api.ErrCodeInternalError
		// Java's ExceptionUtil maps InvalidExpressionException itself to UNKNOWN.
		// Do not inspect causes: a containing MetaDataException is a different class.
		if _, ok := err.(*recordlayer.KeyExpressionError); ok {
			code = api.ErrCodeUnknown
		}
		return nil, api.WrapErrorf(err, code, "build RecordMetaData")
	}

	return NewRecordLayerSchemaTemplateWithVersion(b.name, md, b.version)
}

// validateForBuild reports the deferred builder error, or a template that has
// no tables or no name.
func (b *Builder) validateForBuild() error {
	if len(b.errs) > 0 {
		// The first deferred error is the one Java throws, as it is: its code
		// and message, not its rendering folded into another's.
		var first *api.Error
		if errors.As(b.errs[0], &first) {
			return first
		}
		return api.WrapError(api.ErrCodeInvalidSchemaTemplate, b.errs[0].Error(), b.errs[0])
	}
	if len(b.tables) == 0 {
		return api.NewError(api.ErrCodeInvalidSchemaTemplate, "schema template contains no tables")
	}
	if b.name == "" {
		return api.NewError(api.ErrCodeInvalidSchemaTemplate, "schema template name is required")
	}
	return nil
}

// newMetaDataBuilder starts the RecordMetaData builder over the file
// descriptor and registers the template's views, functions and stored queries.
func (b *Builder) newMetaDataBuilder(fd protoreflect.FileDescriptor, fdp *descriptorpb.FileDescriptorProto) *recordlayer.RecordMetaDataBuilder {
	// The union is Java's relational shape: a "RecordTypeUnion" message with
	// the usage=UNION option (FileDescriptorSerializer.java:77-79). The
	// ORIGINAL FileDescriptorProto is retained so RecordMetaData.ToProto()
	// emits Java's exact bytes (relative type names, no json_name) instead of
	// the protodesc.ToFileDescriptorProto normalization.
	mdBuilder := recordlayer.NewRecordMetaDataBuilder().SetRecordsWithUnionName(fd, relationalUnionName)
	mdBuilder.SetRecordsSourceProto(fdp)
	mdBuilder.SetSplitLongRecords(b.enableLongRows)
	mdBuilder.SetStoreRecordVersions(b.storeRowVersions)
	mdBuilder.SetVersion(b.version)
	// Java keeps views in a HashMap keyed by name and stores its iteration order.
	viewDef := make(map[string]string, len(b.views))
	viewNames := make([]string, len(b.views))
	for i, v := range b.views {
		viewDef[v.name] = v.definition
		viewNames[i] = v.name
	}
	for _, name := range javaHashMapOrder(nil, viewNames) {
		mdBuilder.AddView(name, viewDef[name])
	}
	fnDef := make(map[string]*metadatapb.PUserDefinedFunction, len(b.functions))
	fnNames := make([]string, len(b.functions))
	for i, f := range b.functions {
		fnDef[f.name] = f.fn
		fnNames[i] = f.name
	}
	for _, name := range javaHashMapOrder(nil, fnNames) {
		mdBuilder.AddUserDefinedFunction(fnDef[name])
	}
	for _, name := range javaHashMapOrder(nil, b.storedQueryOrder) {
		mdBuilder.AddStoredQuery(b.storedQueries[name])
	}
	return mdBuilder
}

// registerTable sets a table's record type key and primary key and registers
// its indexes on the metadata builder.
func (b *Builder) registerTable(mdBuilder *recordlayer.RecordMetaDataBuilder, tableIdx int, tbl tableSpec, containsNullableArray bool) error {
	// Record type names are STORAGE names (Java: the Type.Record storage
	// name, ProtoUtils.toProtoBufCompliantName of the user name — they
	// differ only for quoted identifiers carrying '$', '.' or "__").
	storageName, nameErr := recordlayer.ToProtoBufCompliantName(tbl.name)
	if nameErr != nil {
		return api.WrapErrorf(nameErr, api.ErrCodeInvalidSchemaTemplate,
			"table %q", tbl.name)
	}
	// buildFileDescriptor() derives the proto message types from b.tables, so
	// every table storage name should be present after SetRecords. Check
	// existence via the nil-returning GetRecordTypes() map rather than
	// GetRecordType(), which panics on a missing type: a name mismatch here is
	// a descriptor-build bug, and Build() (which already returns an error)
	// must surface it as a typed error — not a panic that the db/sql boundary
	// recover turns into a generic "internal error" with no context.
	if mdBuilder.GetRecordTypes()[storageName] == nil {
		return api.NewErrorf(api.ErrCodeInternalError,
			"record type %q not found after SetRecords", storageName)
	}
	rt := mdBuilder.GetRecordType(storageName)
	// Explicit record type key = the table's 0-based position in the
	// builder's table order, exactly Java's RecordMetadataSerializer
	// visit(Table): setRecordTypeKey(recordTypeCounter++). For DDL that
	// order is Java's (MoveIndexedTablesToEnd), not declaration order.
	// Stored metadata (and the record-store key prefix for
	// non-intermingled tables), so it must match byte-for-byte.
	rt.SetRecordTypeKey(int64(tableIdx))
	reg := tableIndexRegistrar{
		mdBuilder:             mdBuilder,
		storageName:           storageName,
		tableName:             tbl.name,
		rtDesc:                mdBuilder.GetRecordTypes()[storageName].Descriptor,
		containsNullableArray: containsNullableArray,
	}
	pkExpr, err := buildPrimaryKeyExpression(tbl, b.intermingleTbls)
	if err != nil {
		return api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
			"table %q primary key", tbl.name)
	}
	rt.SetPrimaryKey(pkExpr)

	for _, idx := range tbl.indexes {
		rl, ierr := buildTableIndex(tbl, idx)
		if ierr != nil {
			return ierr
		}
		if aerr := reg.add(rl); aerr != nil {
			return aerr
		}
	}
	return nil
}

// tableIndexRegistrar registers one table's indexes on the metadata builder.
//
// Index key expressions must match the stored descriptor shape: with the
// NullableArrayWrapper emitted, any field path through a nullable array gains
// the `values` hop (Java's NullableArrayUtils.wrapArray, applied by both of its
// index generators). Applied uniformly to every index root right before
// registration.
type tableIndexRegistrar struct {
	mdBuilder             *recordlayer.RecordMetaDataBuilder
	storageName           string
	tableName             string
	rtDesc                protoreflect.MessageDescriptor
	containsNullableArray bool
}

func (g tableIndexRegistrar) add(rl *recordlayer.Index) error {
	if g.containsNullableArray {
		wrapped, werr := recordlayer.KeyExpressionFromProto(
			wrapArrayInternal(rl.RootExpression.ToKeyExpression(), g.rtDesc))
		if werr != nil {
			return api.WrapErrorf(werr, api.ErrCodeInvalidSchemaTemplate,
				"table %q index %q: nullable-array wrap", g.tableName, rl.Name)
		}
		rl.RootExpression = wrapped
	}
	g.mdBuilder.AddIndex(g.storageName, rl)
	return nil
}

// buildTableIndex materialises the record-layer index for one index spec of a
// table, by the spec's kind.
func buildTableIndex(tbl tableSpec, idx indexSpec) (*recordlayer.Index, error) {
	switch {
	case idx.rootExpression != nil:
		rl := recordlayer.NewIndex(idx.name, idx.rootExpression)
		if idx.indexType != "" {
			rl.Type = idx.indexType
		}
		// Java's generator builder ALWAYS writes the unique option —
		// setUnique(isUnique) stores "true"/"false" alike
		// (RecordLayerIndex.java:216-218, called unconditionally by
		// both generators through MaterializedViewIndexGenerator.java:107).
		// An omitted-when-false option is a stored-metadata divergence
		// the D11 cross-engine comparison catches: Java's index carries
		// unique=false where Go's carried nothing. It is written FIRST:
		// the options are stored in insertion order, and the generator
		// calls setUnique before the type-specific options (the permuted
		// size, :174), so a permuted min/max index stores
		// [unique, permutedSize].
		rl.SetOption(recordlayer.IndexOptionUnique, strconv.FormatBool(idx.unique))
		setOptionsSorted(rl, idx.options)
		if idx.predicate != nil {
			if perr := rl.SetPredicateProto(idx.predicate); perr != nil {
				return nil, api.WrapErrorf(perr, api.ErrCodeInvalidSchemaTemplate,
					"table %q index %q predicate", tbl.name, idx.name)
			}
		}
		return rl, nil
	case idx.vector:
		rl, idxErr := buildVectorIndex(idx)
		if idxErr != nil {
			return nil, api.WrapErrorf(idxErr, api.ErrCodeInvalidSchemaTemplate,
				"table %q vector index %q", tbl.name, idx.name)
		}
		return rl, nil
	case idx.aggType != "":
		rl, idxErr := buildAggregateIndex(idx)
		if idxErr != nil {
			return nil, api.WrapErrorf(idxErr, api.ErrCodeInvalidSchemaTemplate,
				"table %q aggregate index %q", tbl.name, idx.name)
		}
		return rl, nil
	case idx.cardinalityColumn != "":
		rl, idxErr := buildCardinalityIndex(idx)
		if idxErr != nil {
			return nil, api.WrapErrorf(idxErr, api.ErrCodeInvalidSchemaTemplate,
				"table %q cardinality index %q", tbl.name, idx.name)
		}
		if idx.unique {
			rl.SetUnique()
		}
		return rl, nil
	case idx.fanOutColumn != "":
		return recordlayer.NewIndex(idx.name, recordlayer.FanOut(idx.fanOutColumn)), nil
	}
	keyExpr, idxErr := buildIndexKeyExpression(idx.columns)
	if idxErr != nil {
		return nil, api.WrapErrorf(idxErr, api.ErrCodeInvalidSchemaTemplate,
			"table %q index %q", tbl.name, idx.name)
	}
	rl := recordlayer.NewIndex(idx.name, keyExpr)
	if idx.unique {
		rl.SetUnique()
	}
	return rl, nil
}

// buildIndexKeyExpression combines index columns in their declared order.
func buildIndexKeyExpression(columns []string) (recordlayer.KeyExpression, error) {
	if len(columns) == 0 {
		return nil, api.NewError(api.ErrCodeInvalidSchemaTemplate,
			"index must have at least one column")
	}
	if len(columns) == 1 {
		return recordlayer.Field(columns[0]), nil
	}
	exprs := make([]recordlayer.KeyExpression, len(columns))
	for i, col := range columns {
		exprs[i] = recordlayer.Field(col)
	}
	return recordlayer.Concat(exprs...), nil
}

// buildVectorIndex materialises a VECTOR (HNSW) index from its spec.
// The root is a KeyWithValueExpression whose key part is the partition
// prefix and whose value part is the single vector column — identical to
// Java's vector index layout (cols before the split point = partition
// prefix, first col after = the indexed vector). The split point is the
// number of partition columns (0 for an unpartitioned index).
func buildVectorIndex(idx indexSpec) (*recordlayer.Index, error) {
	cols := make([]string, 0, len(idx.partitionColumns)+1)
	cols = append(cols, idx.partitionColumns...)
	cols = append(cols, idx.vectorColumn)

	var inner recordlayer.KeyExpression
	if len(cols) == 1 {
		inner = recordlayer.Field(cols[0])
	} else {
		exprs := make([]recordlayer.KeyExpression, len(cols))
		for i, col := range cols {
			exprs[i] = recordlayer.Field(col)
		}
		inner = recordlayer.Concat(exprs...)
	}
	root := recordlayer.KeyWithValue(inner, len(idx.partitionColumns))

	if idx.vectorMethod == "SPFRESH" {
		rl := recordlayer.NewIndex(idx.name, root)
		rl.Type = recordlayer.IndexTypeVectorSPFresh
		rl.SetOption(recordlayer.IndexOptionSPFreshNumDimensions, fmt.Sprintf("%d", idx.numDimensions))
		setOptionsSorted(rl, idx.options)
		return rl, nil
	}
	// Java's generator writes unique first, then its option HashMap: the
	// clause options put in order, then the dimension count.
	rl := recordlayer.NewIndex(idx.name, root)
	rl.Type = recordlayer.IndexTypeVector
	rl.SetOption(recordlayer.IndexOptionUnique, "false")
	dims := fmt.Sprintf("%d", idx.numDimensions)
	for _, k := range javaHashMapOrder(idx.optionOrder, []string{recordlayer.IndexOptionVectorNumDimensions}) {
		if k == recordlayer.IndexOptionVectorNumDimensions {
			rl.SetOption(k, dims)
		} else {
			rl.SetOption(k, idx.options[k])
		}
	}
	if idx.predicate != nil {
		if err := rl.SetPredicateProto(idx.predicate); err != nil {
			return nil, err
		}
	}
	return rl, nil
}

// setOptionsSorted sets a DDL option map on an index in key order, so the stored
// option list is a function of the DDL.
func setOptionsSorted(rl *recordlayer.Index, options map[string]string) {
	keys := make([]string, 0, len(options))
	for k := range options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rl.SetOption(k, options[k])
	}
}

func buildAggregateIndex(idx indexSpec) (*recordlayer.Index, error) {
	groupByExprs := make([]recordlayer.KeyExpression, len(idx.columns))
	for i, col := range idx.columns {
		groupByExprs[i] = recordlayer.Field(col)
	}

	var gke *recordlayer.GroupingKeyExpression
	if idx.aggColumn != "" {
		gke = recordlayer.GroupBy(recordlayer.Field(idx.aggColumn), groupByExprs...)
	} else if len(groupByExprs) == 0 {
		gke = recordlayer.GroupAll(recordlayer.EmptyKey())
	} else if len(groupByExprs) == 1 {
		// COUNT(*): GroupingKeyExpression(grouping, 0) with the grouping AS
		// the whole key — Java never stores an Empty child inside the concat
		// (MaterializedViewIndexGenerator.java:408-412; the generated-index
		// golden count_star_grouped pins the byte shape).
		gke = recordlayer.GroupAll(groupByExprs[0])
	} else {
		gke = recordlayer.GroupAll(recordlayer.Concat(groupByExprs...))
	}

	switch unicode15.ToUpperString(idx.aggType) {
	case "SUM":
		return recordlayer.NewSumIndex(idx.name, gke), nil
	case "COUNT":
		return recordlayer.NewCountIndex(idx.name, gke), nil
	case "COUNT_NOT_NULL":
		return recordlayer.NewCountNotNullIndex(idx.name, gke), nil
	case "MAX":
		// Plain SQL MAX(col) is a PERMUTED_MAX index, matching Java's
		// NumericAggregationValue.Max.getIndexTypeName() == IndexTypes.PERMUTED_MAX.
		// It tracks the TRUE current maximum under deletes/updates (a MIN_EVER/
		// MAX_EVER index is monotone and goes stale). With no ORDER BY on the
		// aggregate, Java sets the permuted size to 0 (MaterializedViewIndexGenerator:
		// permutedSize = aggregateOrderIndex < 0 ? 0 : ...). The SEPARATE max_ever()
		// SQL function maps to the _EVER indexes below.
		return recordlayer.NewPermutedMaxIndex(idx.name, gke, 0), nil
	case "MIN":
		return recordlayer.NewPermutedMinIndex(idx.name, gke, 0), nil
	case "MAX_EVER_TUPLE":
		return recordlayer.NewMaxEverTupleIndex(idx.name, gke), nil
	case "MIN_EVER_TUPLE":
		return recordlayer.NewMinEverTupleIndex(idx.name, gke), nil
	default:
		return nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"unsupported aggregate index type %q", idx.aggType)
	}
}

// buildCardinalityIndex materialises a CARDINALITY() value index. The root is
// CardinalityExpr over the array column accessed with FanType.Concatenate (so
// the whole array materialises into one Key.Evaluated whose element count is
// the key). A dotted column (struct.int_arr) nests through the struct field.
// Mirrors Java's function("cardinality", field("arr", Concatenate)) /
// field("struct").nest(field("int_arr", Concatenate)).
//
// The argument built HERE is always field(col, Concatenate). That is not the
// final shape for a NULLABLE array column: Go now writes those wrapped, and
// wrapArrayInternal (NullableArrayUtils.wrapArray's body, applied under the
// same containsNullableArray gate by registerIndex) rewrites the argument
// through its function arm into the Java wrapper shape
// field(col).nest(field("values", Concatenate)) before the template is built.
// A NOT NULL array column is a flat repeated field in both engines, so its
// argument survives that pass unchanged — and an empty one keys 0, not NULL,
// because a repeated field is always an array.
func buildCardinalityIndex(idx indexSpec) (*recordlayer.Index, error) {
	segments := strings.Split(idx.cardinalityColumn, ".")
	if len(segments) == 0 || segments[len(segments)-1] == "" {
		return nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"cardinality index %q: empty column reference", idx.name)
	}
	// Innermost: the array field with Concatenate fan-out.
	arg := recordlayer.FieldConcatenate(segments[len(segments)-1])
	// Wrap each preceding segment as a nesting (left-to-right struct descent).
	for i := len(segments) - 2; i >= 0; i-- {
		arg = recordlayer.Nest(segments[i], arg)
	}
	root := recordlayer.CardinalityExpr(arg)
	return recordlayer.NewIndex(idx.name, root), nil
}

// buildPrimaryKeyExpression builds the record layer primary key expression.
// In intermingled mode it's just the column fields; in non-intermingled mode
// a RecordType prefix is prepended (matching Java).
func buildPrimaryKeyExpression(tbl tableSpec, intermingle bool) (recordlayer.KeyExpression, error) {
	if len(tbl.primaryKey) == 0 {
		return nil, api.NewError(api.ErrCodeInvalidSchemaTemplate,
			"no primary key columns specified")
	}

	exprs := make([]recordlayer.KeyExpression, 0, len(tbl.primaryKey)+1)
	if !intermingle {
		exprs = append(exprs, recordlayer.RecordTypeKey())
	}
	for _, segments := range tbl.primaryKey {
		// Key expressions address proto STORAGE names (Java:
		// RecordLayerTable.Builder.toKeyExpression via getFieldStorageName) —
		// identical to the user name except for quoted identifiers carrying
		// '$', '.' or "__". A MULTI-SEGMENT part (id.a — a primary key over
		// a struct column's field) walks the segments into
		// field(storage).nest(child), Java's toKeyExpression recursion
		// (RecordLayerTable.java:313-329). The segmentation is decided by
		// the parse tree, not by re-splitting a joined name, so a quoted
		// identifier carrying a literal '.' stays ONE segment and escapes
		// to a single field(...) on its storage name.
		colName := strings.Join(segments, ".")
		var expr recordlayer.KeyExpression
		for i := len(segments) - 1; i >= 0; i-- {
			storage, err := recordlayer.ToProtoBufCompliantName(segments[i])
			if err != nil {
				return nil, api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
					"primary key column %q", colName)
			}
			if expr == nil {
				expr = recordlayer.Field(storage)
			} else {
				expr = recordlayer.Nest(storage, expr)
			}
		}
		exprs = append(exprs, expr)
	}
	if len(exprs) == 1 {
		return exprs[0], nil
	}
	return recordlayer.Concat(exprs...), nil
}
