// Portions derived from FoundationDB Record Layer (
// StandardIndexMaintainer.java, IndexEntry.java, FDBStoredRecord.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"

	"fdb.dev/internal/recordlayer/tuplefast"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// EvaluatedIndexEntry represents a single index entry (indexed values + record primary key).
type EvaluatedIndexEntry struct {
	key        tuple.Tuple
	primaryKey tuple.Tuple
	value      tuple.Tuple // Non-nil for KeyWithValueExpression covering indexes
}

// FilteredIndexEntries is Java's StandardIndexMaintainer.filteredIndexEntries
// (:348-384): nil for a nil record or one the index does not maintain
// (indexValuesFor), otherwise its evaluated entries, only those the store's
// filter admits under IndexValuesSome. Every maintainer's update path reads a
// record's entries through it, as Java's StandardIndexMaintainer.update does.
func (m *StandardIndexMaintainer) FilteredIndexEntries(record *FDBStoredRecord[proto.Message]) ([]EvaluatedIndexEntry, error) {
	if record == nil {
		return nil, nil
	}
	values := indexValuesFor(m.store, m.index, record)
	if values == IndexValuesNone {
		return nil, nil
	}
	entries, err := m.evaluateIndex(record)
	if err != nil {
		return nil, err
	}
	return keepMaintainedEntries(m.store, m.index, record, values, entries), nil
}

// evaluateIndex evaluates the index expression against a record to produce index entries.
// Fans out when the expression returns multiple key tuples (e.g. repeated fields).
// If the index has a predicate and the record doesn't match, returns nil (no entries).
// Matches Java's standardIndexMaintainer.evaluateIndex().
func (m *StandardIndexMaintainer) evaluateIndex(record *FDBStoredRecord[proto.Message]) ([]EvaluatedIndexEntry, error) {
	// Check predicate for sparse/filtered indexes
	if m.index.Predicate != nil && !m.index.Predicate(record.Record) {
		return nil, nil
	}

	kwv, isKeyWithValue := m.index.RootExpression.(*KeyWithValueExpression)

	// Fast path: EvaluateFlat for simple non-KeyWithValue, non-fan-out indexes.
	// Avoids the [][]any allocation from Evaluate. A root that can fan out
	// skips it: its flat evaluation would fail only after evaluating the
	// fan-out, which Evaluate then repeats.
	if !isKeyWithValue && !createsDuplicatesRec(m.index.RootExpression, true) {
		if fe, ok := m.index.RootExpression.(flatEvaluator); ok {
			values, err := fe.EvaluateFlat(record, record.Record)
			if err == nil {
				key := make(tuple.Tuple, len(values))
				for j, v := range values {
					key[j] = v
				}
				return []EvaluatedIndexEntry{{key: key, primaryKey: record.PrimaryKey, value: tuple.Tuple{}}}, nil
			}
			// Fall through on error (e.g. fan-out)
		}
	}

	tuples, err := m.index.RootExpression.Evaluate(record, record.Record)
	if err != nil {
		return nil, err
	}

	entries := make([]EvaluatedIndexEntry, len(tuples))
	for i, values := range tuples {
		if isKeyWithValue {
			// Split at splitPoint: key columns go in FDB key, value columns in FDB value.
			// Matches Java's standardIndexMaintainer.evaluateIndex() KeyWithValueExpression path.
			keyPart, valuePart := kwv.SplitEvaluatedKey(values)
			key := make(tuple.Tuple, len(keyPart))
			for j, v := range keyPart {
				key[j] = v
			}
			val := make(tuple.Tuple, len(valuePart))
			for j, v := range valuePart {
				val[j] = v
			}
			entries[i] = EvaluatedIndexEntry{key: key, primaryKey: record.PrimaryKey, value: val}
		} else {
			key := make(tuple.Tuple, len(values))
			for j, v := range values {
				key[j] = v
			}
			entries[i] = EvaluatedIndexEntry{key: key, primaryKey: record.PrimaryKey}
		}
	}

	return entries, nil
}

// checkUniqueness verifies no other record has the same index value.
// Scans the value's whole tuple range (no limit) so FDB's read-conflict
// tracking covers it, preventing concurrent inserts of conflicting entries.
// Java reads the full range too (no limit) and registers the scan as a
// commit check via addIndexUniquenessCommitCheck().
// Matches Java's standardIndexMaintainer.checkUniqueness().
func (m *StandardIndexMaintainer) checkUniqueness(entry EvaluatedIndexEntry) error {
	// Java's indexSubspace.range(valueKey), [pack+00, pack+ff): a byte prefix
	// range would also cover values whose packing extends this one ("a" and "a\x00b").
	r := m.indexSubspace.Sub(entry.key...)

	// No Limit — read the full range so FDB records a read conflict on the
	// whole range r. With Limit:1, FDB only tracks conflict up to the first
	// key found, allowing concurrent inserts at higher keys to go undetected.
	kvs, err := m.tx.GetRange(r, fdb.RangeOptions{}).GetSliceWithError()
	if err != nil {
		return fmt.Errorf("uniqueness scan for index %q: %w", m.index.Name, err)
	}

	for _, kv := range kvs {
		existingTuple, err := tuplefast.SubspaceUnpack(kv.Key, len(m.indexSubspace.Bytes()))
		if err != nil {
			return fmt.Errorf("unpack existing index entry: %w", err)
		}

		// Reconstruct full PK from the FDB entry key using getEntryPrimaryKey.
		// The raw suffix after the value columns is the TRIMMED PK (deduped
		// components removed). Must use getEntryPrimaryKey to get full PK
		// for correct comparison and violation entries.
		// Matches Java's Index.getEntryPrimaryKey(indexEntry).
		existingPK := m.index.EntryPrimaryKey(existingTuple)
		if tuplesEqual(existingPK, entry.primaryKey) {
			continue // Our own record — not a violation
		}

		// WRITE_ONLY indexes: write violation entries instead of throwing.
		// Matches Java's standardIndexMaintainer.checkUniqueness() which
		// calls addUniquenessViolation() for both conflicting PKs.
		state, err := m.currentIndexState()
		if err != nil {
			return err
		}
		if m.store != nil && state.IsWriteOnly() {
			if err := m.store.addUniquenessViolation(m.index, entry.key, entry.primaryKey, existingPK); err != nil {
				return err
			}
			if err := m.store.addUniquenessViolation(m.index, entry.key, existingPK, entry.primaryKey); err != nil {
				return err
			}
			return nil
		}
		return &RecordIndexUniquenessViolationError{
			IndexName:   m.index.Name,
			IndexKey:    entry.key,
			PrimaryKey:  entry.primaryKey,
			ExistingKey: existingPK,
		}
	}

	return nil
}

// currentIndexState uses the context's shared state view, not a store object's
// open-time snapshot. Explicit state-key conflicts cover negative decisions too,
// without issuing a point read for each maintained record.
func (m *StandardIndexMaintainer) currentIndexState() (IndexState, error) {
	if m.store == nil {
		return IndexStateReadable, nil
	}
	return m.store.readIndexState(m.index.Name)
}

// checkKeyValueSizes validates that an index entry's key and value don't exceed
// FDB limits. Called on insert only (not delete).
// Matches Java's standardIndexMaintainer.checkKeyValueSizes().
func checkKeyValueSizes(index *Index, primaryKey tuple.Tuple, keyBytes, valueBytes []byte) error {
	if len(keyBytes) > keySizeLimit {
		return &IndexKeySizeError{
			IndexName:  index.Name,
			PrimaryKey: primaryKey,
			KeySize:    len(keyBytes),
			Limit:      keySizeLimit,
		}
	}
	if len(valueBytes) > valueSizeLimit {
		return &IndexValueSizeError{
			IndexName:  index.Name,
			PrimaryKey: primaryKey,
			ValueSize:  len(valueBytes),
			Limit:      valueSizeLimit,
		}
	}
	return nil
}

// keyContainsNonUniqueNull is Java's IndexEntry.keyContainsNonUniqueNull
// (IndexEntry.java:183-191): whether a column of key holds NullStandin.NULL,
// the null a unique index ignores. Key is the leading columns of expr's
// evaluation, as an IndexEntry's key is. A null that is not NullStandin.NULL
// (a NULL_UNIQUE or NOT_NULL field, a function's plain null) does not count:
// two records whose keys hold it collide under a unique index.
func keyContainsNonUniqueNull(expr KeyExpression, key tuple.Tuple) bool {
	var standins []bool
	for i, v := range key {
		if v != nil {
			continue
		}
		if standins == nil {
			standins = nonUniqueNullColumns(expr)
		}
		if i < len(standins) && standins[i] {
			return true
		}
	}
	return false
}

// nonUniqueNullColumns reports, per column of expr's evaluation, whether a
// null there is NullStandin.NULL. Go evaluates every standin to a plain nil,
// so where Java reads the standin off the evaluated value
// (IndexEntry.java:64-79) Go reads it off the leaf that produced the column:
// each leaf's nulls are all of one kind.
//   - A field's null is only ever its getNullResult, so it is the field's
//     standin: a nullable-tuple-field message converts to a primitive, never
//     to null (TupleFieldsHelper.java:110-160). A nesting's null is its child's
//     (an absent parent evaluates the child over a null message).
//   - Literal(null), a record without a version and a null record are
//     Key.Evaluated.NULL (LiteralKeyExpression.java:68,
//     VersionKeyExpression.java:66, RecordTypeKeyExpression.java:74).
//   - A function's null is NULL only for the functions that return
//     Key.Evaluated.NULL (functionNullIsNonUnique).
//   - A list column holds a nested list and a split column holds repeated
//     values, never a standin (ListKeyExpression.java:113 converts each child
//     to its tuple-appropriate list).
func nonUniqueNullColumns(expr KeyExpression) []bool {
	cols := make([]bool, 0, expr.ColumnSize())
	return appendNonUniqueNullColumns(cols, expr)
}

func appendNonUniqueNullColumns(cols []bool, expr KeyExpression) []bool {
	switch e := expr.(type) {
	case *FieldKeyExpression:
		return append(cols, e.nullStandin == NullStandinNull)
	case *NestingKeyExpression:
		return appendNonUniqueNullColumns(cols, e.child)
	case *CompositeKeyExpression:
		for _, child := range e.expressions {
			cols = appendNonUniqueNullColumns(cols, child)
		}
		return cols
	case *GroupingKeyExpression:
		return appendNonUniqueNullColumns(cols, e.wholeKey)
	case *KeyWithValueExpression:
		return appendNonUniqueNullColumns(cols, e.innerKey)
	case *DimensionsKeyExpression:
		return appendNonUniqueNullColumns(cols, e.WholeKey)
	case *LiteralKeyExpression, *VersionKeyExpression, *RecordTypeKeyExpression:
		return append(cols, true)
	case *CardinalityFunctionKeyExpression:
		return appendRepeated(cols, e.ColumnSize(), functionNullIsNonUnique(e.name))
	case *FunctionKeyExpression:
		return appendRepeated(cols, e.ColumnSize(), functionNullIsNonUnique(e.name))
	default:
		return appendRepeated(cols, expr.ColumnSize(), false)
	}
}

func appendRepeated(cols []bool, n int, v bool) []bool {
	for range n {
		cols = append(cols, v)
	}
	return cols
}

// tuplesEqual compares two tuples by their packed byte representation.
func tuplesEqual(a, b tuple.Tuple) bool {
	return string(a.Pack()) == string(b.Pack())
}

// RemoveCommonEntries filters out entries that are identical in both old and new.
// This avoids unnecessary FDB mutations when a record update doesn't change
// the indexed value. Matches Java's standardIndexMaintainer.commonKeys optimization.
func RemoveCommonEntries(idx *Index, old, new []EvaluatedIndexEntry) ([]EvaluatedIndexEntry, []EvaluatedIndexEntry, error) {
	packEntry := func(e EvaluatedIndexEntry) (string, error) {
		// Include value in the comparison key for KeyWithValueExpression indexes.
		// Matches Java's IndexEntry.equals() which compares both key and value.
		ek, err := indexEntryKey(idx, e.key, e.primaryKey)
		if err != nil {
			return "", err
		}
		s := string(ek.Pack())
		if e.value != nil {
			s += "|" + string(e.value.Pack())
		}
		return s, nil
	}

	newSet := make(map[string]struct{}, len(new))
	for _, e := range new {
		p, err := packEntry(e)
		if err != nil {
			return nil, nil, err
		}
		newSet[p] = struct{}{}
	}

	common := make(map[string]struct{})
	var filteredOld []EvaluatedIndexEntry
	for _, e := range old {
		p, err := packEntry(e)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := newSet[p]; ok {
			common[p] = struct{}{}
		} else {
			filteredOld = append(filteredOld, e)
		}
	}

	var filteredNew []EvaluatedIndexEntry
	for _, e := range new {
		p, err := packEntry(e)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := common[p]; !ok {
			filteredNew = append(filteredNew, e)
		}
	}

	return filteredOld, filteredNew, nil
}
