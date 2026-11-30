// Portions derived from FoundationDB Record Layer (KeyBuilder.java,
// RecordTypeTable.java, RelationalDirectAccessStatement.java,
// EmbeddedRelationalStatement.java, and others),
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// DirectAccess returns the connection's primary-key-direct access to its
// schema's tables, bypassing the SQL compiler: Java's
// RelationalDirectAccessStatement as EmbeddedRelationalStatement implements it
// (EmbeddedRelationalStatement.java:107-348). Each call runs in the open
// explicit transaction, or in its own transaction committed when it succeeds
// and rolled back when it fails (ensureTransaction, :315-345).
//
// A table is named bare, in the connection's schema, or as schema.table. Only
// the connection's own schema is served: the metadata and store this
// connection holds are its schema's, and another schema's table is refused
// rather than read through them.
func (c *EmbeddedConnection) DirectAccess() api.DirectAccessStatement {
	return &directAccessStatement{c: c}
}

type directAccessStatement struct{ c *EmbeddedConnection }

// directTable is one direct-access call's resolved table and open store.
type directTable struct {
	name  string
	rt    *recordlayer.RecordType
	store *recordlayer.FDBRecordStore
}

// run resolves tableName and runs fn over its store, in the open explicit
// transaction or in one of its own.
func (s *directAccessStatement) run(ctx context.Context, tableName string, opts *api.Options, fn func(directTable, *api.Options) (any, error)) (_ any, err error) {
	c := s.c
	defer func() { c.endTxOnEndedContext(ctx, err) }()
	if c.closed.Load() {
		return nil, api.NewError(api.ErrCodeStatementClosed, "statement is closed")
	}
	merged := c.Options()
	if opts != nil {
		if merged, err = merged.WithChild(opts); err != nil {
			return nil, err
		}
	}
	// A continuation that carries a query's binding hash is not one a direct
	// access minted (validateBindingHash, :258-262). Go's query continuations
	// carry no hash, so the test is by kind: a direct-access continuation, or
	// one at the beginning or the end, is accepted; any other is a query's.
	if cont, ok := merged.Get(api.OptContinuation).(api.Continuation); ok && cont != nil && len(cont.ExecutionState()) > 0 {
		if _, direct := cont.(*directContinuation); !direct {
			return nil, api.NewError(api.ErrCodeInvalidContinuation, "Continuation doesn't match direct access APIs.")
		}
	}
	schemaName, table, err := s.schemaAndTable(tableName)
	if err != nil {
		return nil, err
	}
	if schemaName != c.sess.Schema {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"direct access to table %q of schema %q from a connection to schema %q", table, schemaName, c.sess.Schema)
	}
	ss, err := c.sessionSchemaSubspace(ctx)
	if err != nil {
		return nil, err
	}

	tx, own := c.activeTx, false
	if tx == nil {
		if tx, err = c.beginTransaction(ctx); err != nil {
			return nil, relexec.TranslateFDBError(err)
		}
		own = true
	}
	result, err := c.runInCapturedTx(ctx, tx, c.Options(), func(rctx *recordlayer.FDBRecordContext) (any, error) {
		// Inside the transaction, so the metadata is the transaction's.
		if err := c.ensureMetaData(ctx); err != nil {
			return nil, err
		}
		store, err := c.storeIn(rctx, tx, ss)
		if err != nil {
			return nil, err
		}
		// RecordTypeTable.loadRecordType: the store's own meta-data (its records must
		// carry its descriptors), refusing an unknown type as UNDEFINED_SCHEMA.
		rt := store.GetRecordMetaData().GetRecordType(table)
		if rt == nil {
			return nil, api.NewErrorf(api.ErrCodeUndefinedSchema, "Unknown record type %s", table)
		}
		return fn(directTable{name: table, rt: rt, store: store}, merged)
	})
	if own {
		if err != nil {
			_ = tx.Rollback()
		} else if err = tx.Commit(); err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, relexec.TranslateFDBError(err)
	}
	return result, nil
}

// schemaAndTable splits a schema.table name, as getSchemaAndTable does
// (:265-282): a bare name is in the connection's schema.
func (s *directAccessStatement) schemaAndTable(tableName string) (string, string, error) {
	schemaName, table := s.c.sess.Schema, tableName
	if i := strings.IndexByte(tableName, '.'); i >= 0 {
		schemaName, table = tableName[:i], tableName[i+1:]
	}
	if schemaName == "" {
		return "", "", api.NewError(api.ErrCodeInvalidParameter, "Invalid table format")
	}
	return schemaName, table, nil
}

// ExecuteInsert inserts each struct as a record of tableName and returns how
// many it wrote (executeInsert, :160-187). A struct whose primary key exists
// is refused unless REPLACE_ON_DUPLICATE_PK is set, in which case it replaces
// the record (BackingRecordStore.insert, :170-189).
func (s *directAccessStatement) ExecuteInsert(ctx context.Context, tableName string, data []api.Struct, opts *api.Options) (_ int64, err error) {
	defer s.c.recoverInto(&err)
	if s.c.readOnly {
		return 0, errReadOnlyOperation("a direct-access insert")
	}
	if len(data) == 0 {
		return 0, nil
	}
	n, err := s.run(ctx, tableName, opts, func(t directTable, o *api.Options) (any, error) {
		replace, _ := o.Get(api.OptReplaceOnDuplicatePK).(bool)
		var count int64
		for _, st := range data {
			msg, err := structToRecord(st, t.rt.Descriptor)
			if err != nil {
				return nil, err
			}
			if replace {
				_, err = t.store.SaveRecord(msg)
			} else {
				_, err = t.store.InsertRecord(msg)
			}
			var exists *recordlayer.RecordAlreadyExistsError
			if errors.As(err, &exists) {
				return nil, api.WrapErrorf(err, api.ErrCodeUniqueConstraintViolation,
					"Duplicate primary key for message (%v) on table <%s>", msg, t.name)
			}
			if err != nil {
				return nil, err
			}
			count++
		}
		return count, nil
	})
	if err != nil {
		return 0, err
	}
	return n.(int64), nil
}

// ExecuteGet returns the record whose complete primary key is key, or no row
// (executeGet, :135-157). With INDEX_HINT, key is the named index's complete
// key and the row is the record of its first entry
// (BackingRecordStore.getFromIndex, :107-131).
func (s *directAccessStatement) ExecuteGet(ctx context.Context, tableName string, key *api.KeySet, opts *api.Options) (_ api.ResultSet, err error) {
	defer s.c.recoverInto(&err)
	rows, err := s.run(ctx, tableName, opts, func(t directTable, o *api.Options) (any, error) {
		index, err := directSourceIndex(t, o)
		if err != nil {
			return nil, err
		}
		if index != nil {
			return getDirectFromIndex(ctx, t, index, keySetMap(key))
		}
		pk, err := buildDirectKey(t.rt, t.rt.PrimaryKey, "primary key of <"+t.name+">", keySetMap(key), true)
		if err != nil {
			return nil, err
		}
		rec, err := t.store.LoadRecord(pk)
		if err != nil || rec == nil {
			return directRows{desc: t.rt.Descriptor, after: directBeginContinuation()}, err
		}
		return directRows{desc: t.rt.Descriptor, records: []proto.Message{rec.Record}, after: directEndContinuation()}, nil
	})
	if err != nil {
		return nil, err
	}
	return newDirectResultSet(rows.(directRows))
}

// directRows is a read's records, the descriptor they are read with, and the
// continuation past the last of them; or, for an index scan, its entries as
// tuples described by st.
type directRows struct {
	desc    protoreflect.MessageDescriptor
	records []proto.Message
	st      *api.StructType
	tuples  []tuple.Tuple
	after   *directContinuation
}

// ExecuteScan returns the records of tableName whose primary key begins with
// keyPrefix, in primary-key order (executeScan, :108-132), resuming from the
// CONTINUATION option and stopping after MAX_ROWS records
// (QueryPropertiesUtils.getScanProperties: the returned-row limit). The page
// is read in this call's transaction and materialized; its continuation, once
// the rows are consumed, resumes the scan where the page stopped, or is the
// end when the scan is exhausted. Java streams the page out of an open
// transaction instead; the rows and continuations are the same.
func (s *directAccessStatement) ExecuteScan(ctx context.Context, tableName string, keyPrefix *api.KeySet, opts *api.Options) (_ api.ResultSet, err error) {
	defer s.c.recoverInto(&err)
	rows, err := s.run(ctx, tableName, opts, func(t directTable, o *api.Options) (any, error) {
		index, err := directSourceIndex(t, o)
		if err != nil {
			return nil, err
		}
		cont, _ := o.Get(api.OptContinuation).(api.Continuation)
		if index != nil {
			return scanDirectIndexPage(ctx, t, index, keySetMap(keyPrefix), cont, directRowLimit(o))
		}
		prefix, err := buildDirectKey(t.rt, t.rt.PrimaryKey, "primary key of <"+t.name+">", keySetMap(keyPrefix), false)
		if err != nil {
			return nil, err
		}
		records, after, err := scanDirectPage(ctx, t, prefix, cont, directRowLimit(o))
		return directRows{desc: t.rt.Descriptor, records: records, after: after}, err
	})
	if err != nil {
		return nil, err
	}
	return newDirectResultSet(rows.(directRows))
}

// directRowLimit is MAX_ROWS as a returned-row limit, zero for none
// (QueryPropertiesUtils.getExecuteProperties).
func directRowLimit(o *api.Options) int {
	switch n := o.Get(api.OptMaxRows).(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	}
	return 0
}

// ExecuteDelete deletes the record whose complete primary key is key and
// returns how many it deleted (executeDelete, :189-217).
func (s *directAccessStatement) ExecuteDelete(ctx context.Context, tableName string, key *api.KeySet, opts *api.Options) (_ int64, err error) {
	defer s.c.recoverInto(&err)
	if s.c.readOnly {
		return 0, errReadOnlyOperation("a direct-access delete")
	}
	n, err := s.run(ctx, tableName, opts, func(t directTable, _ *api.Options) (any, error) {
		pk, err := buildDirectKey(t.rt, t.rt.PrimaryKey, "primary key of <"+t.name+">", keySetMap(key), true)
		if err != nil {
			return nil, err
		}
		deleted, err := t.store.DeleteRecord(pk)
		if err != nil || !deleted {
			return int64(0), err
		}
		return int64(1), nil
	})
	if err != nil {
		return 0, err
	}
	return n.(int64), nil
}

// ExecuteDeleteRange deletes every record of tableName whose primary key
// begins with keyPrefix (executeDeleteRange, :219-255): a complete key deletes
// the one record; a prefix is a delete-where over it, and where an index
// cannot be cleared by that prefix the records are scanned and deleted one by
// one, as the target falls back.
func (s *directAccessStatement) ExecuteDeleteRange(ctx context.Context, tableName string, keyPrefix *api.KeySet, opts *api.Options) (_ int64, err error) {
	defer s.c.recoverInto(&err)
	if s.c.readOnly {
		return 0, errReadOnlyOperation("a direct-access delete")
	}
	n, err := s.run(ctx, tableName, opts, func(t directTable, _ *api.Options) (any, error) {
		columns := keySetMap(keyPrefix)
		prefix, err := buildDirectKey(t.rt, t.rt.PrimaryKey, "primary key of <"+t.name+">", columns, false)
		if err != nil {
			return nil, err
		}
		if len(prefix) == t.rt.PrimaryKey.ColumnSize() {
			deleted, err := t.store.DeleteRecord(prefix)
			if err != nil || !deleted {
				return int64(0), err
			}
			return int64(1), nil
		}
		if len(prefix) == 0 {
			// BackingRecordStore.deleteRange: an empty prefix over a key without
			// a record-type prefix names no range.
			return nil, api.NewError(api.ErrCodeInvalidParameter,
				"Delete range with empty key range is only supported on tables with RecordTypeKeys")
		}
		records, err := scanDirectRecords(ctx, t, prefix)
		if err != nil {
			return nil, err
		}
		err = t.store.DeleteRecordsWhere(prefix)
		var invalid *recordlayer.QueryInvalidExpressionError
		if errors.As(err, &invalid) {
			for _, rec := range records {
				pk, keyErr := directRecordKey(t, rec)
				if keyErr != nil {
					return nil, keyErr
				}
				if deleted, delErr := t.store.DeleteRecord(pk); delErr != nil {
					return nil, delErr
				} else if !deleted {
					return nil, api.NewError(api.ErrCodeInternalError, "Cannot delete record during fallback deleteRange")
				}
			}
			err = nil
		}
		if err != nil {
			return nil, err
		}
		return int64(len(records)), nil
	})
	if err != nil {
		return 0, err
	}
	return n.(int64), nil
}
