// Portions derived from FoundationDB Record Layer (KeyBuilder.java,
// RecordTypeTable.java, RelationalDirectAccessStatement.java,
// EmbeddedRelationalStatement.java, and others),
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"

	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/rowstruct"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// directResultSet is a direct access's rows, materialized: each a record read
// positionally over its descriptor (RecordTypeTable's MessageTuple rows).
type directResultSet struct {
	md      *directResultSetMetaData
	rows    []directRow
	after   *directContinuation
	pos     int
	wasNull bool
	closed  bool
}

func newDirectResultSet(rows directRows) (api.ResultSet, error) {
	st := rows.st
	if st == nil {
		var err error
		if st, err = metadata.StructTypeFromDescriptor(rows.desc, false); err != nil {
			return nil, err
		}
	}
	rs := &directResultSet{md: &directResultSetMetaData{st: st}, after: rows.after}
	for _, rec := range rows.records {
		row, err := rowstruct.New(rec.ProtoReflect())
		if err != nil {
			return nil, err
		}
		rs.rows = append(rs.rows, row)
	}
	for _, tup := range rows.tuples {
		rs.rows = append(rs.rows, directTupleRow(tup))
	}
	return rs, nil
}

// directRow is one row of a direct access: a record, or an index entry.
type directRow interface {
	Attribute(oneBasedIndex int) (any, error)
}

// directTupleRow is an index entry's row, its key then its value, read
// positionally (FDBTuple over ImmutableKeyValue). A UUID reads as a record's
// UUID column does, as its string.
type directTupleRow tuple.Tuple

func (r directTupleRow) Attribute(oneBasedIndex int) (any, error) {
	if oneBasedIndex < 1 || oneBasedIndex > len(r) {
		return nil, api.NewErrorf(api.ErrCodeInvalidColumnReference, "column index %d out of range", oneBasedIndex)
	}
	switch v := r[oneBasedIndex-1].(type) {
	case tuple.UUID:
		return uuid.UUID(v).String(), nil
	case int:
		return int64(v), nil
	default:
		return v, nil
	}
}

func (r *directResultSet) Next() bool {
	if r.closed || r.pos >= len(r.rows) {
		return false
	}
	r.pos++
	return true
}

func (r *directResultSet) Err() error { return nil }

func (r *directResultSet) Close() error {
	r.closed = true
	return nil
}

func (r *directResultSet) MetaData() api.ResultSetMetaData { return r.md }

func (r *directResultSet) cell(columnIndex int) (any, error) {
	if r.pos < 1 || r.pos > len(r.rows) {
		return nil, api.NewError(api.ErrCodeInvalidCursorState, "result set is not positioned on a row")
	}
	v, err := r.rows[r.pos-1].Attribute(columnIndex)
	if err != nil {
		return nil, err
	}
	r.wasNull = v == nil
	return v, nil
}

func (r *directResultSet) cellByName(name string) (any, error) {
	for i := 1; i <= r.md.ColumnCount(); i++ {
		if n, _ := r.md.ColumnName(i); n == name {
			return r.cell(i)
		}
	}
	return nil, api.NewErrorf(api.ErrCodeInvalidColumnReference, "no column %q", name)
}

func directTyped[T any](v any, err error, typeName string) (T, error) {
	var zero T
	if err != nil || v == nil {
		return zero, err
	}
	t, ok := v.(T)
	if !ok {
		return zero, api.NewErrorf(api.ErrCodeCannotConvertType, "column value %T is not %s", v, typeName)
	}
	return t, nil
}

func (r *directResultSet) Long(i int) (int64, error) {
	v, err := r.cell(i)
	if n, ok := v.(int32); ok {
		return int64(n), nil
	}
	return directTyped[int64](v, err, "BIGINT")
}

func (r *directResultSet) Float(i int) (float32, error) {
	v, err := r.cell(i)
	if d, ok := v.(float64); ok {
		return float32(d), nil
	}
	return directTyped[float32](v, err, "FLOAT")
}

func (r *directResultSet) Double(i int) (float64, error) {
	v, err := r.cell(i)
	if f, ok := v.(float32); ok {
		return float64(f), nil
	}
	return directTyped[float64](v, err, "DOUBLE")
}

func (r *directResultSet) String(i int) (string, error) {
	v, err := r.cell(i)
	return directTyped[string](v, err, "STRING")
}

func (r *directResultSet) Bytes(i int) ([]byte, error) {
	v, err := r.cell(i)
	return directTyped[[]byte](v, err, "BYTES")
}

func (r *directResultSet) Boolean(i int) (bool, error) {
	v, err := r.cell(i)
	return directTyped[bool](v, err, "BOOLEAN")
}

func (r *directResultSet) Object(i int) (any, error) { return r.cell(i) }

func (r *directResultSet) WasNull() bool { return r.wasNull }

// Continuation is the continuation past the rows, given only once they are
// consumed (RecordLayerResultSet.getContinuation, IteratorResultSet's).
func (r *directResultSet) Continuation() (api.Continuation, error) {
	if !r.closed && r.pos < len(r.rows) {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"Continuation can only be returned once the result set has been exhausted")
	}
	return r.after, nil
}

func (r *directResultSet) LongByName(name string) (int64, error) {
	v, err := r.cellByName(name)
	if n, ok := v.(int32); ok {
		return int64(n), nil
	}
	return directTyped[int64](v, err, "BIGINT")
}

func (r *directResultSet) StringByName(name string) (string, error) {
	v, err := r.cellByName(name)
	return directTyped[string](v, err, "STRING")
}

func (r *directResultSet) BytesByName(name string) ([]byte, error) {
	v, err := r.cellByName(name)
	return directTyped[[]byte](v, err, "BYTES")
}

func (r *directResultSet) BooleanByName(name string) (bool, error) {
	v, err := r.cellByName(name)
	return directTyped[bool](v, err, "BOOLEAN")
}

func (r *directResultSet) ObjectByName(name string) (any, error) { return r.cellByName(name) }

// directContinuation is a direct access's continuation: Java's ContinuationImpl
// over the cursor's bytes, with no binding hash. A nil state is the beginning,
// an empty one the end.
type directContinuation struct {
	state  []byte
	reason api.ContinuationReason
}

func directBeginContinuation() *directContinuation {
	return &directContinuation{reason: api.ContinuationCursorAfterLast}
}

func directEndContinuation() *directContinuation {
	return &directContinuation{state: []byte{}, reason: api.ContinuationCursorAfterLast}
}

// Serialize is the ContinuationProto ContinuationImpl serializes: version 1
// and, unless at the beginning, the execution state (continuation.proto).
func (c *directContinuation) Serialize() []byte {
	b := protowire.AppendTag(nil, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, 1)
	if c.state != nil {
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendBytes(b, c.state)
	}
	return b
}

func (c *directContinuation) ExecutionState() []byte         { return c.state }
func (c *directContinuation) Reason() api.ContinuationReason { return c.reason }

// directResultSetMetaData describes a direct access's rows: the table's
// columns in declaration order.
type directResultSetMetaData struct{ st *api.StructType }

func (m *directResultSetMetaData) ColumnCount() int { return m.st.NumFields() }

func (m *directResultSetMetaData) field(i int) (api.StructField, error) {
	if i < 1 || i > m.st.NumFields() {
		return api.StructField{}, api.NewErrorf(api.ErrCodeInvalidColumnReference, "column index %d out of range", i)
	}
	return m.st.Field(i - 1), nil
}

func (m *directResultSetMetaData) ColumnName(i int) (string, error) {
	f, err := m.field(i)
	if err != nil {
		return "", err
	}
	return f.Name(), nil
}

func (m *directResultSetMetaData) ColumnLabel(i int) (string, error) { return m.ColumnName(i) }

func (m *directResultSetMetaData) ColumnType(i int) (int, error) {
	f, err := m.field(i)
	if err != nil {
		return 0, err
	}
	return api.JDBCType(f.Type().Code()), nil
}

func (m *directResultSetMetaData) ColumnTypeName(i int) (string, error) {
	f, err := m.field(i)
	if err != nil {
		return "", err
	}
	return f.Type().Code().String(), nil
}

func (m *directResultSetMetaData) ColumnNullable(i int) (int, error) {
	f, err := m.field(i)
	if err != nil {
		return 0, err
	}
	if f.Type().IsNullable() {
		return api.ColumnNullable, nil
	}
	return api.ColumnNoNulls, nil
}

func (m *directResultSetMetaData) ColumnDataType(i int) (api.DataType, error) {
	f, err := m.field(i)
	if err != nil {
		return nil, err
	}
	return f.Type(), nil
}

var (
	_ api.DirectAccessStatement = (*directAccessStatement)(nil)
	_ api.ResultSet             = (*directResultSet)(nil)
)
