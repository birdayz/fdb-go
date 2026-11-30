// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// RecordLayerTable.java, TypeRepository.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package metadata

import (
	"maps"
	"slices"
	"strings"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// Builder constructs a RecordLayerSchemaTemplate from SQL-level table
// definitions without requiring a pre-compiled protobuf FileDescriptor.
//
// Mirrors Java's RecordLayerSchemaTemplate.Builder at the level needed
// for CREATE SCHEMA TEMPLATE DDL: name, version, tables with typed
// columns and primary keys, and store-level flags.
type Builder struct {
	name     string
	version  int
	tables   []tableSpec
	auxTypes []api.Named // CREATE TYPE AS STRUCT registrations (aux_types.go)
	errs     []error     // deferred errors from AddIndex
	// indexedTables is the table of each index added, in the order added: the
	// order of a DDL statement's index clauses, which MoveIndexedTablesToEnd
	// replays as Java's DdlVisitor does.
	indexedTables    []string
	intermingleTbls  bool
	enableLongRows   bool
	storeRowVersions bool
	views            []viewSpec
	functions        []functionSpec
	storedQueries    map[string]*metadatapb.PStoredQuery
	storedQueryOrder []string
}

type functionSpec struct {
	name string
	fn   *metadatapb.PUserDefinedFunction
}

type viewSpec struct{ name, definition string }

type tableSpec struct {
	name    string
	columns []ColumnSpec
	// primaryKey holds one PATH per key part: a plain column is a
	// one-element path, a nested key (id.a) its segments. Never a joined
	// dotted string — that form cannot distinguish the nested path id.a
	// from the single quoted column "a.b".
	primaryKey [][]string
	indexes    []indexSpec
}

// indexSpec describes a single index within a table.
type indexSpec struct {
	name      string
	columns   []string // field names in index key order
	unique    bool
	aggType   string // "SUM", "COUNT", etc. — empty for VALUE indexes
	aggColumn string // aggregated column (for SUM/MIN/MAX)

	// cardinalityColumn, when non-empty, makes this a CARDINALITY() value
	// index: the key is FunctionExpr("cardinality", field(col, Concatenate))
	// over the named array column (possibly dotted, e.g. "struct.int_arr").
	// Mutually exclusive with aggType/vector. Mirrors Java's value index whose
	// root is a CardinalityFunctionKeyExpression.
	cardinalityColumn string

	// fanOutColumn, when non-empty, makes this a VALUE index with a direct
	// FieldKeyExpression in FAN_OUT mode: one index entry per array element.
	fanOutColumn string

	// VECTOR (HNSW) index fields — set only when vector is true.
	vector           bool
	vectorMethod     string
	vectorColumn     string            // the indexed vector field
	partitionColumns []string          // HNSW partition prefix (independent graph per partition)
	numDimensions    int               // derived from the column's VECTOR type
	options          map[string]string // HNSW tuning options (metric, ef_construction, m, ...)
	optionOrder      []string          // vector options in DDL order

	// rootExpression, when non-nil, makes this an EXPLICIT index: the key
	// expression, type, options and predicate were produced by an index
	// generator (RFC-202's MaterializedViewIndexGenerator port) rather than
	// re-derived from column names at Build() time. Build() short-circuits to
	// recordlayer.NewIndex(name, rootExpression) plus indexType / options /
	// predicate / unique. Mirrors Java, where RecordLayerIndex always carries
	// the generator's KeyExpression verbatim and the builder never re-derives
	// shape from names.
	rootExpression recordlayer.KeyExpression
	indexType      string
	predicate      *metadatapb.Predicate
}

// ColumnSpec describes a single column within a table.
type ColumnSpec struct {
	name     string
	dt       api.DataType
	fieldNum int32
}

// NewColumnSpec constructs a ColumnSpec for use with Builder.AddTable.
func NewColumnSpec(name string, dt api.DataType, fieldNum int32) ColumnSpec {
	return ColumnSpec{name: name, dt: dt, fieldNum: fieldNum}
}

// Name returns the column's declared (normalized) name.
func (c ColumnSpec) Name() string { return c.name }

// DataType returns the column's declared type.
func (c ColumnSpec) DataType() api.DataType { return c.dt }

// NewSchemaTemplateBuilder returns a Builder with sensible defaults
// (enableLongRows=true, version=1). Matches Java's default.
func NewSchemaTemplateBuilder() *Builder {
	return &Builder{
		version:        1,
		enableLongRows: true,
	}
}

func (b *Builder) SetName(name string) *Builder {
	b.name = name
	return b
}

// Name is the name of the template being built.
func (b *Builder) Name() string { return b.name }

func (b *Builder) SetVersion(v int) *Builder {
	b.version = v
	return b
}

func (b *Builder) SetIntermingleTables(v bool) *Builder {
	b.intermingleTbls = v
	return b
}

func (b *Builder) SetEnableLongRows(v bool) *Builder {
	b.enableLongRows = v
	return b
}

func (b *Builder) SetStoreRowVersions(v bool) *Builder {
	b.storeRowVersions = v
	return b
}

// HasTable reports whether a table of that name was added.
func (b *Builder) HasTable(name string) bool {
	for _, t := range b.tables {
		if t.name == name {
			return true
		}
	}
	return false
}

// AddStoredQuery records a stored query; a repeated name replaces the query in
// place, as Java's HashMap put does.
func (b *Builder) AddStoredQuery(name, query string, tempFunctions []string) {
	if b.storedQueries == nil {
		b.storedQueries = map[string]*metadatapb.PStoredQuery{}
	}
	if _, ok := b.storedQueries[name]; !ok {
		b.storedQueryOrder = append(b.storedQueryOrder, name)
	}
	b.storedQueries[name] = &metadatapb.PStoredQuery{Name: &name, Query: &query, TempFunctions: tempFunctions}
}

// SetIndexPredicate sets the stored predicate of a table's index.
func (b *Builder) SetIndexPredicate(tableName, indexName string, p *metadatapb.Predicate) {
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		for j := range b.tables[i].indexes {
			if b.tables[i].indexes[j].name == indexName {
				b.tables[i].indexes[j].predicate = p
			}
		}
	}
}

// AddFunction records a SQL function as the template stores it.
func (b *Builder) AddFunction(name string, fn *metadatapb.PUserDefinedFunction) error {
	if err := b.verifyNameIsNotUsed(name); err != nil {
		return err
	}
	b.functions = append(b.functions, functionSpec{name: name, fn: fn})
	return nil
}

// AddView records a view: its name and its query text as written.
func (b *Builder) AddView(name, definition string) error {
	if err := b.verifyNameIsNotUsed(name); err != nil {
		return err
	}
	b.views = append(b.views, viewSpec{name: name, definition: definition})
	return nil
}

// AddTable registers a table definition. columns must be listed in
// declared order; primaryKey is the ordered slice of column names — a
// DOTTED element (id.a) is the nested-column convention, split into path
// segments here (see AddTablePrimaryKeyPaths for the unambiguous form a
// quoted identifier carrying a literal '.' needs).
//
// The name check is RECIPROCAL with AddAuxiliaryType's: Java's
// Builder.addTable calls the same verifyNameIsNotUsed
// (RecordLayerSchemaTemplate.java:465), so a table colliding with an
// already-registered struct type is rejected whichever side is seen first.
// Without it a `CREATE TYPE AS STRUCT s ... CREATE TABLE s ...` template
// builds two descriptors named s, one silently shadowing the other.
func (b *Builder) AddTable(name string, columns []ColumnSpec, primaryKey []string) *Builder {
	paths := make([][]string, len(primaryKey))
	for i, col := range primaryKey {
		paths[i] = strings.Split(col, ".")
	}
	return b.AddTablePrimaryKeyPaths(name, columns, paths)
}

// AddTablePrimaryKeyPaths registers a table whose primary key parts are
// given as PATH SEGMENTS rather than dotted strings — Java's
// RecordLayerTable.Builder.addPrimaryKeyPart, which takes a List<String>
// (RecordLayerTable.java:295) fed from Identifier.fullyQualifiedName
// (DdlVisitor.java:183-188). A joined string cannot tell the nested path
// id.a from the single quoted column "a.b"; the segment list can.
func (b *Builder) AddTablePrimaryKeyPaths(name string, columns []ColumnSpec, primaryKey [][]string) *Builder {
	if err := b.verifyNameIsNotUsed(name); err != nil {
		b.errs = append(b.errs, err)
		return b
	}
	// Java gives a table and its columns their protobuf storage names when
	// the table is defined (RecordLayerTable.Builder.build), so a name no
	// escape makes an identifier is refused before the template resolves its
	// types: `CREATE TABLE "$yay" (c s2 ARRAY …)` is 42602, not "could not
	// find type 'S2'" (Java corpus valid-identifiers.yamsql).
	if _, err := recordlayer.ToProtoBufCompliantName(name); err != nil {
		b.errs = append(b.errs, err)
		return b
	}
	for _, c := range columns {
		if _, err := recordlayer.ToProtoBufCompliantName(c.name); err != nil {
			b.errs = append(b.errs, err)
			return b
		}
	}
	b.tables = append(b.tables, tableSpec{name: name, columns: columns, primaryKey: primaryKey})
	return b
}

// AddIndex registers a VALUE index on the named table. columns is the ordered
// list of field names that form the index key. unique causes uniqueness
// enforcement to be wired into the recordlayer index.
// Must be called after the table is registered via AddTable.
// Returns the builder unchanged (and records a deferred error) if the table
// name is unknown or any column name is not present in the table definition.
func (b *Builder) AddIndex(tableName, indexName string, columns []string, unique bool) *Builder {
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		// Validate every index column exists in the table.
		colSet := make(map[string]bool, len(b.tables[i].columns))
		for _, c := range b.tables[i].columns {
			colSet[c.name] = true
		}
		for _, col := range columns {
			if !colSet[col] {
				b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
					"index %q on table %q: column %q not defined in table",
					indexName, tableName, col))
				return b
			}
		}
		b.indexedTables = append(b.indexedTables, tableName)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:    indexName,
			columns: columns,
			unique:  unique,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"index %q references unknown table %q", indexName, tableName))
	return b
}

// AddGeneratedIndex registers an index whose key expression, type, options and
// predicate were fully determined by an index generator (RFC-202). The builder
// stores the description verbatim and Build() materialises it without any
// name-based re-derivation — mirroring Java, where the DdlVisitor hands the
// generator's RecordLayerIndex straight to the schema-template builder.
//
// tableName is the generator's record-type name, the table's STORAGE name
// (the scan it read carries it, RFC-238 §7c), and the table is found by it,
// Java's findTableByStorageName (MaterializedViewIndexGenerator.java:102).
//
// rootExpression must be non-nil. indexType "" means VALUE. options may be
// nil. predicate may be nil (a full, non-sparse index).
func (b *Builder) AddGeneratedIndex(tableName, indexName string, rootExpression recordlayer.KeyExpression,
	indexType string, unique bool, options map[string]string, predicate *metadatapb.Predicate,
) *Builder {
	if rootExpression == nil {
		b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInternalError,
			"generated index %q on table %q: nil root expression", indexName, tableName))
		return b
	}
	for i := range b.tables {
		if storage, err := recordlayer.ToProtoBufCompliantName(b.tables[i].name); err != nil || storage != tableName {
			continue
		}
		// MoveIndexedTablesToEnd matches the table's own name, not the storage
		// name it was found by.
		b.indexedTables = append(b.indexedTables, b.tables[i].name)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:           indexName,
			unique:         unique,
			rootExpression: rootExpression,
			indexType:      indexType,
			options:        options,
			predicate:      predicate,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"index %q references unknown table %q", indexName, tableName))
	return b
}

// AddAggregateIndex registers an aggregate index (SUM, COUNT, MIN, MAX)
// on the named table. groupColumns are the GROUP BY columns; aggColumn
// is the aggregated column (empty for COUNT). aggType is one of "SUM",
// "COUNT", "MIN", "MAX".
func (b *Builder) AddAggregateIndex(tableName, indexName string, groupColumns []string, aggType, aggColumn string) *Builder {
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		colSet := make(map[string]bool, len(b.tables[i].columns))
		for _, c := range b.tables[i].columns {
			colSet[c.name] = true
		}
		for _, col := range groupColumns {
			if !colSet[col] {
				b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
					"aggregate index %q on table %q: grouping column %q not defined",
					indexName, tableName, col))
				return b
			}
		}
		if aggColumn != "" && !colSet[aggColumn] {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"aggregate index %q on table %q: aggregate column %q not defined",
				indexName, tableName, aggColumn))
			return b
		}
		b.indexedTables = append(b.indexedTables, tableName)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:      indexName,
			columns:   groupColumns,
			aggType:   aggType,
			aggColumn: aggColumn,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"aggregate index %q references unknown table %q", indexName, tableName))
	return b
}

// AddCardinalityIndex registers a CARDINALITY() value index on the named table.
// cardColumn is the array column whose element count forms the single key
// column (possibly dotted for an array nested in a struct, e.g.
// "struct.int_arr"). The index key is built as
// FunctionExpr("cardinality", field(col, Concatenate)) at materialise time.
// Must be called after the table is registered via AddTable.
func (b *Builder) AddCardinalityIndex(tableName, indexName, cardColumn string) *Builder {
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		// Validate the top-level column exists. A dotted reference
		// (struct.field) is validated by its head segment here; deeper
		// resolution happens when the key expression is built/evaluated.
		head := cardColumn
		if dot := strings.IndexByte(head, '.'); dot >= 0 {
			head = head[:dot]
		}
		found := false
		for _, c := range b.tables[i].columns {
			if c.name == head {
				found = true
				break
			}
		}
		if !found {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"cardinality index %q on table %q: column %q not defined",
				indexName, tableName, head))
			return b
		}
		b.indexedTables = append(b.indexedTables, tableName)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:              indexName,
			cardinalityColumn: cardColumn,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"cardinality index %q references unknown table %q", indexName, tableName))
	return b
}

// AddFanOutIndex registers a VALUE index that emits one key per element of the
// named direct array column. It is the programmatic metadata counterpart of
// Java's `field(column, FAN_OUT)` index root. Nested and composite fanout
// expressions continue to use the lower-level RecordMetaData API.
func (b *Builder) AddFanOutIndex(tableName, indexName, column string) *Builder {
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		found := false
		isArray := false
		for _, c := range b.tables[i].columns {
			if c.name == column {
				found = true
				isArray = c.dt != nil && c.dt.Code() == api.CodeArray
				break
			}
		}
		if !found {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"fanout index %q on table %q: column %q not defined",
				indexName, tableName, column))
			return b
		}
		if !isArray {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"fanout index %q on table %q: column %q is not an array",
				indexName, tableName, column))
			return b
		}
		b.indexedTables = append(b.indexedTables, tableName)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:         indexName,
			fanOutColumn: column,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"fanout index %q references unknown table %q", indexName, tableName))
	return b
}

// AddVectorIndex registers a VECTOR (HNSW) index on the named table.
// vectorColumn is the single indexed vector field; partitionColumns form
// the HNSW partition prefix (each distinct partition value gets its own
// independent graph). options carries the HNSW tuning keys (metric,
// ef_construction, m, ...). The vector column must be declared with a
// VECTOR(dims, ...) type; the dimension count is derived from it.
//
// Mirrors Java's DdlVisitor.visitVectorIndexDefinition, which requires
// exactly one indexed column of VECTOR type and derives
// HNSW_NUM_DIMENSIONS from the column's VectorType.
// AddVectorIndex registers an HNSW vector index (the default method).
func (b *Builder) AddVectorIndex(tableName, indexName, vectorColumn string, partitionColumns []string, options map[string]string) *Builder {
	return b.AddVectorIndexUsing("HNSW", tableName, indexName, vectorColumn, partitionColumns, options)
}

// AddVectorIndexUsing registers a vector index with an explicit method:
// "HNSW" (graph, Java-compatible wire format) or "SPFRESH" (RFC-094
// centroid+posting-list, Go-native). SPFresh does not support PARTITION BY.
func (b *Builder) AddVectorIndexUsing(method, tableName, indexName, vectorColumn string, partitionColumns []string, options map[string]string) *Builder {
	order := slices.Sorted(maps.Keys(options))
	return b.AddVectorIndexOrdered(method, tableName, indexName, vectorColumn, partitionColumns, options, order)
}

// AddVectorIndexOrdered is AddVectorIndexUsing with the options' DDL order,
// which decides the stored option order as Java's HashMap does.
func (b *Builder) AddVectorIndexOrdered(method, tableName, indexName, vectorColumn string, partitionColumns []string, options map[string]string, order []string) *Builder {
	// The method is case-sensitive everywhere downstream (buildVectorIndex
	// treats anything that is not "SPFRESH" as HNSW), so an unknown or
	// mis-cased method must fail loudly here — AddVectorIndexUsing("SPFresh",
	// …) silently building an HNSW index is exactly the kind of quiet
	// misroute a schema author cannot debug.
	// GUARDIANN is a VECTOR index like HNSW, told apart by its vectorEngine option.
	if method != "HNSW" && method != "GUARDIANN" && method != "SPFRESH" {
		b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"vector index %q: unknown method %q (want HNSW, GUARDIANN or SPFRESH)", indexName, method))
		return b
	}
	if method == "SPFRESH" && len(partitionColumns) > 0 {
		b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"vector index %q: PARTITION BY is not supported with USING SPFRESH", indexName))
		return b
	}
	for i := range b.tables {
		if b.tables[i].name != tableName {
			continue
		}
		colByName := make(map[string]ColumnSpec, len(b.tables[i].columns))
		for _, c := range b.tables[i].columns {
			colByName[c.name] = c
		}
		vc, ok := colByName[vectorColumn]
		if !ok {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"vector index %q on table %q: column %q not defined in table",
				indexName, tableName, vectorColumn))
			return b
		}
		vt, ok := vc.dt.(*api.VectorType)
		if !ok {
			b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"vector index %q: indexed column %q must be of vector type",
				indexName, vectorColumn))
			return b
		}
		for _, pc := range partitionColumns {
			if _, ok := colByName[pc]; !ok {
				b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
					"vector index %q on table %q: partition column %q not defined",
					indexName, tableName, pc))
				return b
			}
		}
		b.indexedTables = append(b.indexedTables, tableName)
		b.tables[i].indexes = append(b.tables[i].indexes, indexSpec{
			name:             indexName,
			vector:           true,
			vectorMethod:     method,
			vectorColumn:     vectorColumn,
			partitionColumns: partitionColumns,
			numDimensions:    vt.Dimensions(),
			options:          options,
			optionOrder:      order,
		})
		return b
	}
	b.errs = append(b.errs, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
		"vector index %q references unknown table %q", indexName, tableName))
	return b
}

// MoveIndexedTablesToEnd is Java's DdlVisitor.visitCreateSchemaTemplateStatement
// after it has generated every index (:559-564): for each index clause, in
// clause order, the index's table is extracted and added back
// (RecordLayerSchemaTemplate.Builder.extractTable then addTable), which MOVES it
// to the end of the builder's table order. Build numbers union fields, record
// type keys and descriptor messages in table order and registers each table's
// indexes in insertion order, so their versions follow: a table no index names
// keeps its declaration slot ahead of the indexed ones, which end in the order of
// each one's last index clause. Only the DDL front end calls it; a template
// built in code keeps the order its caller gave (RFC-257 WS-J section 4, F3).
func (b *Builder) MoveIndexedTablesToEnd() *Builder {
	for _, name := range b.indexedTables {
		for i := range b.tables {
			if b.tables[i].name != name {
				continue
			}
			tbl := b.tables[i]
			b.tables = append(append(b.tables[:i:i], b.tables[i+1:]...), tbl)
			break
		}
	}
	b.indexedTables = nil
	return b
}
