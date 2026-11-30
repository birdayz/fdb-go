// Portions derived from FoundationDB Record Layer (KeyBuilder.java,
// RecordTypeTable.java, RelationalDirectAccessStatement.java,
// EmbeddedRelationalStatement.java, and others),
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// directSourceIndex is getSourceScannable (:299-316): with no INDEX_HINT the
// table is the source; otherwise the hint names one of the table's own
// indexes (RecordTypeTable.getAvailableIndexes: the record type's
// single-type indexes), and a name that is none of them is UNDEFINED_INDEX.
func directSourceIndex(t directTable, o *api.Options) (*recordlayer.Index, error) {
	hint, ok := o.Get(api.OptIndexHint).(string)
	if !ok {
		return nil, nil
	}
	for _, index := range t.rt.GetIndexes() {
		if index.Name == hint {
			return index, nil
		}
	}
	return nil, api.NewErrorf(api.ErrCodeUndefinedIndex, "Unknown index: <%s> on type <%s>", hint, t.name)
}

// directIndexKeyName is the index's name in KeyBuilder's messages
// (RecordStoreIndex.getKeyBuilder).
func directIndexKeyName(index *recordlayer.Index) string {
	return "index: <" + index.Name + ">"
}

// getDirectFromIndex is RecordStoreIndex.get over
// BackingRecordStore.getFromIndex (:107-131): the complete index key, the
// first entry under it, and that entry's record, an orphan entry an error
// (IndexOrphanBehavior.ERROR). The row is the table's.
func getDirectFromIndex(ctx context.Context, t directTable, index *recordlayer.Index, columns map[string]any) (directRows, error) {
	key, err := buildDirectKey(t.rt, index.RootExpression, directIndexKeyName(index), columns, true)
	if err != nil {
		return directRows{}, err
	}
	props := recordlayer.NewScanProperties(recordlayer.DefaultExecuteProperties().WithReturnedRowLimit(1))
	cursor := t.store.ScanIndexRecords(index.Name, recordlayer.TupleRangeAllOf(key), nil, props)
	defer cursor.Close()
	res, err := cursor.OnNext(ctx)
	if err != nil {
		return directRows{}, err
	}
	if !res.HasNext() || res.GetValue().Record == nil {
		return directRows{desc: t.rt.Descriptor, after: directBeginContinuation()}, nil
	}
	return directRows{
		desc: t.rt.Descriptor, records: []proto.Message{res.GetValue().Record.Record},
		after: directEndContinuation(),
	}, nil
}

// scanDirectIndexPage is RecordStoreIndex.openScan over
// BackingRecordStore.scanIndex (:203-213): one BY_VALUE page of the index
// entries whose key begins with the prefix, resumed from cont and limited to
// limit entries. Each row is the entry's key then its value
// (ImmutableKeyValue), described by the index's fields
// (RecordStoreIndex.getMetaData).
func scanDirectIndexPage(ctx context.Context, t directTable, index *recordlayer.Index, columns map[string]any, cont api.Continuation, limit int) (directRows, error) {
	prefix, err := buildDirectKey(t.rt, index.RootExpression, directIndexKeyName(index), columns, false)
	if err != nil {
		return directRows{}, err
	}
	st, err := directIndexStructType(t, index)
	if err != nil {
		return directRows{}, err
	}
	rows := directRows{st: st}
	var state []byte
	if cont != nil {
		state = cont.ExecutionState()
		if state != nil && len(state) == 0 {
			rows.after = directEndContinuation()
			return rows, nil
		}
	}
	var whole tuple.Tuple
	if len(prefix) > 0 {
		whole = prefix
	}
	props := recordlayer.NewScanProperties(recordlayer.DefaultExecuteProperties().WithReturnedRowLimit(limit))
	cursor := t.store.ScanIndex(index, recordlayer.TupleRangeAllOf(whole), state, props)
	defer cursor.Close()
	for {
		res, err := cursor.OnNext(ctx)
		if err != nil {
			return directRows{}, err
		}
		if !res.HasNext() {
			rows.after, err = directContinuationAfter(res.GetNoNextReason(), res.GetContinuation())
			return rows, err
		}
		entry := res.GetValue()
		row := make(tuple.Tuple, 0, len(entry.Key)+len(entry.Value))
		row = append(append(row, entry.Key...), entry.Value...)
		rows.tuples = append(rows.tuples, row)
	}
}

// directIndexStructType is RecordStoreIndex.getMetaData: the fields the
// index's root expression reads from the record, in order, as a struct
// (KeyExpression.validate, ProtobufDdlUtil.recordFromFieldDescriptors).
func directIndexStructType(t directTable, index *recordlayer.Index) (*api.StructType, error) {
	record, err := metadata.StructTypeFromDescriptor(t.rt.Descriptor, false)
	if err != nil {
		return nil, err
	}
	names, err := directIndexFieldNames(index.RootExpression)
	if err != nil {
		return nil, err
	}
	fields := make([]api.StructField, 0, len(names))
	for _, name := range names {
		fd := t.rt.Descriptor.Fields().ByName(protoreflect.Name(name))
		if fd == nil {
			return nil, api.NewErrorf(api.ErrCodeInternalError, "index <%s> reads no field %s of <%s>", index.Name, name, t.name)
		}
		f := record.Field(fd.Index())
		fields = append(fields, api.NewStructField(f.Name(), f.Type(), len(fields)))
	}
	return api.NewStructType(index.Name, fields, false), nil
}

// directIndexFieldNames are the top-level fields an index's root expression
// reads, in order: KeyExpression.validate's descriptors for the field,
// concatenation, key-with-value and grouping expressions a direct access
// keys by; the record-type key reads none.
func directIndexFieldNames(key recordlayer.KeyExpression) ([]string, error) {
	switch k := key.(type) {
	case *recordlayer.RecordTypeKeyExpression:
		return nil, nil
	case *recordlayer.FieldKeyExpression:
		return []string{k.FieldName()}, nil
	case *recordlayer.CompositeKeyExpression:
		var out []string
		for _, child := range k.SubKeyExpressions() {
			sub, err := directIndexFieldNames(child)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		return out, nil
	case *recordlayer.KeyWithValueExpression:
		return directIndexFieldNames(k.InnerKey())
	case *recordlayer.GroupingKeyExpression:
		var out []string
		for _, child := range recordlayer.NormalizeKeyForPositions(k) {
			sub, err := directIndexFieldNames(child)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		}
		return out, nil
	}
	return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation, "direct access over key %T", key)
}

func keySetMap(k *api.KeySet) map[string]any {
	if k == nil {
		return map[string]any{}
	}
	return k.ToMap()
}

// scanDirectRecords reads the records of t whose primary key begins with
// prefix, in key order.
func scanDirectRecords(ctx context.Context, t directTable, prefix tuple.Tuple) ([]proto.Message, error) {
	var whole tuple.Tuple
	if len(prefix) > 0 {
		whole = prefix
	}
	r := recordlayer.TupleRangeAllOf(whole)
	cursor := t.store.ScanRecordsInRange(r.Low, r.High, r.LowEndpoint, r.HighEndpoint, nil, recordlayer.ForwardScan())
	defer cursor.Close()
	var out []proto.Message
	for {
		res, err := cursor.OnNext(ctx)
		if err != nil {
			return nil, err
		}
		if !res.HasNext() {
			return out, nil
		}
		rec := res.GetValue()
		if rec.RecordType != nil && rec.RecordType.Name == t.rt.Name {
			out = append(out, rec.Record)
		}
	}
}

// scanDirectPage reads one page of the records of t whose primary key begins
// with prefix: RecordTypeTable.openScan over BackingRecordStore.scanType
// (BackingRecordStore.java:192-200), resumed from cont and limited to limit
// returned rows, the type filter applied after the limit as Java's is. The
// continuation is RecordLayerIterator's after the page: the end when the
// source is exhausted, otherwise the cursor's continuation where it stopped.
func scanDirectPage(ctx context.Context, t directTable, prefix tuple.Tuple, cont api.Continuation, limit int) ([]proto.Message, *directContinuation, error) {
	var state []byte
	if cont != nil {
		state = cont.ExecutionState()
		if state != nil && len(state) == 0 {
			// Resuming from the end reads nothing.
			return nil, directEndContinuation(), nil
		}
	}
	var whole tuple.Tuple
	if len(prefix) > 0 {
		whole = prefix
	}
	r := recordlayer.TupleRangeAllOf(whole)
	props := recordlayer.NewScanProperties(recordlayer.DefaultExecuteProperties().WithReturnedRowLimit(limit))
	// The cursor resumes after the continuation's key, within the range.
	cursor := t.store.ScanRecordsInRange(r.Low, r.High, r.LowEndpoint, r.HighEndpoint, state, props)
	defer cursor.Close()
	var out []proto.Message
	for {
		res, err := cursor.OnNext(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !res.HasNext() {
			after, err := directContinuationAfter(res.GetNoNextReason(), res.GetContinuation())
			return out, after, err
		}
		rec := res.GetValue()
		if rec.RecordType != nil && rec.RecordType.Name == t.rt.Name {
			out = append(out, rec.Record)
		}
	}
}

// directContinuationAfter is RecordLayerIterator.fetchNextResult's
// continuation for a cursor that stopped for reason with cont, and
// RecordLayerResultSet.continuationReason's reason for it.
func directContinuationAfter(reason recordlayer.NoNextReason, cont recordlayer.RecordCursorContinuation) (*directContinuation, error) {
	if reason == recordlayer.SourceExhausted || cont == nil || cont.IsEnd() {
		return directEndContinuation(), nil
	}
	b, err := cont.ToBytes()
	if err != nil {
		return nil, err
	}
	why := api.ContinuationTransactionLimitReached
	if reason == recordlayer.ReturnLimitReached {
		why = api.ContinuationQueryExecutionLimitReached
	}
	return &directContinuation{state: b, reason: why}, nil
}

// directRecordKey is a record's primary key (KeyBuilder.buildKey(Row)).
func directRecordKey(t directTable, msg proto.Message) (tuple.Tuple, error) {
	stored := &recordlayer.FDBStoredRecord[proto.Message]{RecordType: t.rt, Record: msg}
	keys, err := t.rt.PrimaryKey.Evaluate(stored, msg)
	if err != nil {
		return nil, err
	}
	if len(keys) != 1 {
		return nil, api.NewErrorf(api.ErrCodeInternalError, "primary key of <%s> evaluates to %d keys", t.name, len(keys))
	}
	pk := make(tuple.Tuple, len(keys[0]))
	for i, e := range keys[0] {
		pk[i] = e
	}
	return pk, nil
}
