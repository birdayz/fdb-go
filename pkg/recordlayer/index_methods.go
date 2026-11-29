// Portions derived from FoundationDB Record Layer (Index.java,
// IndexOptions.java, IndexPredicate.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
)

// SubspaceTupleKey returns the key used to identify this index's subspace within
// the IndexKey (2) subspace. Defaults to the index name.
// Matches Java's Index.getSubspaceTupleKey().
func (idx *Index) SubspaceTupleKey() any {
	return idx.subspaceKey
}

// SetSubspaceKey overrides the default subspace key (index name).
// Matches Java's Index.setSubspaceKey() (Index.java:413-416), including its
// side effect of MARKING the key explicit — see useExplicitSubspaceKey — and
// its normalization of the key (tupleEquivalentValue), so an int32 key is
// stored, and packed, as an int64. Java refuses a nil key with
// RecordCoreArgumentException "Index subspace key cannot be null" and keeps
// the key it had; a typed nil (a nil *big.Int or *FDBRecordVersion) is that
// null too. A Go setter returns the Index for chaining, so the refusal is kept
// on the Index and returned by every RecordMetaDataBuilder.Build that includes
// the index, whether the set came before or after AddIndex. It is STICKY: Java
// throws at the refused call, so no later call of that program runs, and a
// later valid set here does not clear it, and a refused set leaves the index
// as it was (Java normalizes before it assigns or marks anything,
// Index.java:413-416), explicit mark included. Build returns the refusal in
// program order among the builder's own faults, also for an index removed or
// refused as a duplicate after the set.
//
// Divergence, Go-only: an index already inside a built RecordMetaData has no
// Build left to return the refusal. There the refused set records the error
// (SubspaceKeyError reports it) and changes nothing, where Java throws.
func (idx *Index) SetSubspaceKey(key any) *Index {
	normalized := tupleEquivalentValue(key)
	if normalized == nil {
		if idx.subspaceKeyErr == nil {
			idx.subspaceKeyErr = &RecordCoreArgumentError{Message: "Index subspace key cannot be null", IndexName: idx.Name, SubspaceKey: key, HasSubspaceKey: true}
			idx.subspaceKeyErrSeq = nextBuildFaultSeq()
		}
		return idx
	}
	if idx.subspaceKeyErr != nil {
		return idx
	}
	idx.subspaceKey = normalized
	idx.useExplicitSubspaceKey = true
	return idx
}

// SubspaceKeyError returns the refusal a SetSubspaceKey of a nil key recorded
// on this index, or nil. Build returns it for an index it builds; this is
// where the refusal of a set on an index of a built RecordMetaData is read.
func (idx *Index) SubspaceKeyError() error {
	return idx.subspaceKeyErr
}

// HasExplicitSubspaceKey reports whether the subspace key was chosen rather
// than defaulted from the index name.
// Matches Java's Index.hasExplicitSubspaceKey().
func (idx *Index) HasExplicitSubspaceKey() bool {
	return idx.useExplicitSubspaceKey
}

// IsUnique returns whether this index enforces a uniqueness constraint.
// Matches Java's Index.isUnique() which checks IndexOptions.UNIQUE_OPTION.
func (idx *Index) IsUnique() bool {
	return idx.GetBooleanOption(IndexOptionUnique, false)
}

// IsClearWhenZero returns whether this index should clear entries when values reach zero.
// When true, atomic ADD mutations are followed by CompareAndClear(zero) to remove
// stale zero-value entries. Applies to COUNT, COUNT_NOT_NULL, and SUM indexes.
// Matches Java's IndexOptions.CLEAR_WHEN_ZERO.
func (idx *Index) IsClearWhenZero() bool {
	return idx.GetBooleanOption(IndexOptionClearWhenZero, false)
}

// IsAtomicMutationIndex reports whether this index is maintained via FDB atomic
// mutations that store aggregated or running-extremum entries rather than
// per-record values. Such indexes (COUNT/SUM totals, MAX_EVER/MIN_EVER running
// extrema, BITMAP_VALUE bitsets) must never be offered as an ordinary VALUE-index
// scan source: their entries are not the underlying record values, so an ordered
// per-record scan (e.g. a StreamingAgg over the index) reads stale/mislaid data.
//
// Mirrors Java, where AtomicMutationIndexMaintainerFactory (count, count_not_null,
// count_updates, sum, max_ever_*, min_ever_*, max_ever_version) and
// BitmapValueIndexMaintainerFactory never call expandValueIndexMatchCandidate —
// these types only ever reach the aggregate expansion path (or none), and their
// maintainers reject a BY_VALUE scan at runtime. VALUE, VERSION, RANK, and the
// PERMUTED_MIN/MAX types are deliberately excluded here: they are genuinely
// value-scannable (their Java maintainers support BY_VALUE).
func (idx *Index) IsAtomicMutationIndex() bool {
	switch canonicalIndexType(idx.Type) {
	case IndexTypeCount, IndexTypeCountNotNull, IndexTypeCountUpdates,
		IndexTypeSum,
		IndexTypeMaxEverLong, IndexTypeMinEverLong,
		IndexTypeMaxEverTuple, IndexTypeMinEverTuple,
		IndexTypeMaxEverVersion,
		IndexTypeBitmapValue:
		return true
	default:
		return false
	}
}

// SetClearWhenZero enables or disables the clear-when-zero behavior.
// Matches Java's IndexOptions.CLEAR_WHEN_ZERO.
func (idx *Index) SetClearWhenZero(clear bool) *Index {
	if clear {
		idx.SetOption(IndexOptionClearWhenZero, "true")
	} else {
		delete(idx.Options, IndexOptionClearWhenZero)
	}
	return idx
}

// GetBooleanOption returns the boolean value of an index option.
// Returns the default value if the option is not set, and otherwise
// Boolean.valueOf's reading: "true" in any case is true, anything else false.
// Matches Java's Index.getBooleanOption(String, boolean).
func (idx *Index) GetBooleanOption(key string, defaultVal bool) bool {
	v, ok := idx.Options[key]
	if !ok {
		return defaultVal
	}
	return javaParseBoolean(v)
}

// SetPredicate sets a filter predicate for sparse/filtered indexes.
// Only records where the predicate returns true will have index entries.
// Note: programmatic Go predicates cannot be serialized to proto. Use
// SetPredicateProto for predicates that must survive metadata round-tripping.
func (idx *Index) SetPredicate(p IndexPredicate) *Index {
	idx.Predicate = p
	// A programmatic predicate has no serializable representation. Clear any
	// previously installed proto so replacing (or clearing) a deserialized
	// predicate cannot retain stale serialized semantics on the next metadata
	// round trip.
	idx.predicateProto = nil
	return idx
}

// SetPredicateProto sets a predicate from a proto message. This both stores
// the proto for round-tripping and builds an evaluator function.
func (idx *Index) SetPredicateProto(p *metadatapb.Predicate) error {
	if p == nil {
		idx.predicateProto = nil
		idx.Predicate = nil
		return nil
	}
	// Take ownership before compiling. predicateFromProto may build closures
	// from the message, so retaining caller-owned mutable protobuf storage would
	// let a post-Set mutation desynchronize serialized semantics from the
	// already-published evaluator.
	owned := proto.Clone(p).(*metadatapb.Predicate)
	fn, err := predicateFromProto(owned)
	if err != nil {
		// Compile before publishing either representation. A rejected proto must
		// leave the previously valid predicate intact, not create a half-updated
		// sparse index whose evaluator and serialization disagree.
		return fmt.Errorf("index %s: predicate: %w", idx.Name, err)
	}
	idx.predicateProto = owned
	idx.Predicate = fn
	return nil
}

// GetPredicateProto returns the proto representation of the predicate, if any.
// Returns nil for programmatic Go predicates set via SetPredicate(). The
// returned message is a defensive clone: callers cannot mutate the evaluator's
// serialized authority through this accessor.
func (idx *Index) GetPredicateProto() *metadatapb.Predicate {
	if idx == nil || idx.predicateProto == nil {
		return nil
	}
	return proto.Clone(idx.predicateProto).(*metadatapb.Predicate)
}

// HasPredicate reports whether this is a sparse/filtered index. Check both
// representations: programmatic Go predicates have only Predicate, while
// serialized metadata carries predicateProto (and normally its compiled
// evaluator too). Keeping one authority prevents planner adapters from
// accidentally admitting one representation but not the other.
func (idx *Index) HasPredicate() bool {
	return idx != nil && (idx.Predicate != nil || idx.predicateProto != nil)
}

// HasFilteringPredicate reports whether this index's predicate can actually
// reject a record — the question anything reasoning about index COMPLETENESS
// has to ask, as opposed to HasPredicate's question of whether a predicate is
// declared at all. A predicate that is a proved tautology rejects nothing, so
// the index holds an entry for every record and a scan over it is not lossy;
// Java draws the same line at ValueIndexExpansionVisitor.java:141, where a
// tautological index predicate is simply not attached to the match candidate
// and the index stays a full value index.
//
// Only the serialized representation can be reasoned about. A programmatic Go
// predicate is an opaque closure — `func(proto.Message) bool { return true }`
// is a tautology no one can prove — so it counts as filtering and fails closed.
func (idx *Index) HasFilteringPredicate() bool {
	return idx.HasPredicate() && !predicateProtoIsTautology(idx.predicateProto)
}

// equalsJava is Java's Index.equals (Index.java:695-711): name, type, root
// expression, subspace key, added and last-modified versions, primary-key
// component positions, options and predicate. OnlineIndexer's builder removes
// duplicate targets with it (a HashSet, OnlineIndexer.java:871-874), so two
// objects that differ in any of these are both kept, and the one that is not
// the metadata's own is then refused.
//
// The type is compared as spelled, as Java's type.equals does: the deprecated
// min_ever is not min_ever_long here, although both maintain the same index.
// Java compares subspace keys after normalizing them on assignment, so an
// Integer key equals a Long one and a byte[] key equals another with the same
// content; subspaceKeysEqual is that comparison. The root expressions are
// compared with keyExpressionEquals, Java's KeyExpression.equals.
//
// Java compares predicates with Objects.equals, and of the IndexPredicate
// classes only RowNumberWindowPredicate overrides equals
// (IndexPredicate.java:790-801); And, Or, Not, Constant and Value predicates
// are equal only to themselves. Index's copy constructor shares the predicate
// object, and Index(proto) builds a new one (Index.java:238). Go keeps the
// stored proto per Index and a shallow copy shares it, so a predicate is equal
// when both Indexes hold the same proto, or when both are row-number windows
// with the same ordering field, size, direction and partition fields. A Go
// predicate set with SetPredicate is a closure with no stored proto; Go cannot
// compare closures, not even for identity, so an Index carrying one equals
// only itself.
func (idx *Index) equalsJava(o *Index) bool {
	if idx == o {
		return true
	}
	if idx == nil || o == nil {
		return false
	}
	if idx.Name != o.Name || idx.Type != o.Type ||
		!keyExpressionsEqualNilSafe(idx.RootExpression, o.RootExpression) ||
		!subspaceKeysEqual(idx.subspaceKey, o.subspaceKey) ||
		idx.AddedVersion != o.AddedVersion || idx.LastModifiedVersion != o.LastModifiedVersion {
		return false
	}
	if (idx.primaryKeyComponentPositions == nil) != (o.primaryKeyComponentPositions == nil) ||
		!slices.Equal(idx.primaryKeyComponentPositions, o.primaryKeyComponentPositions) {
		return false
	}
	if len(idx.Options) != len(o.Options) {
		return false
	}
	for k, v := range idx.Options {
		if w, ok := o.Options[k]; !ok || w != v {
			return false
		}
	}
	switch {
	case idx.predicateProto != nil || o.predicateProto != nil:
		if idx.predicateProto == o.predicateProto {
			return true
		}
		return rowNumberWindowPredicatesEqual(rowNumberWindowOf(idx.predicateProto), rowNumberWindowOf(o.predicateProto))
	default:
		return idx.Predicate == nil && o.Predicate == nil
	}
}

// rowNumberWindowOf returns p's row-number window when Java's
// IndexPredicate.fromProto would build a RowNumberWindowPredicate from p: it
// takes the first of the and, or, constant, not, value and row-number fields
// that is set (IndexPredicate.java:105-121).
func rowNumberWindowOf(p *metadatapb.Predicate) *metadatapb.RowNumberWindowPredicate {
	if p == nil || p.AndPredicate != nil || p.OrPredicate != nil || p.ConstantPredicate != nil ||
		p.NotPredicate != nil || p.ValuePredicate != nil {
		return nil
	}
	return p.RowNumberWindowPredicate
}

// rowNumberWindowPredicatesEqual is RowNumberWindowPredicate.equals over the
// fields Java builds from the proto (IndexPredicate.java:657-673, :790-801).
// Either being nil means that side is not a row-number window.
func rowNumberWindowPredicatesEqual(a, b *metadatapb.RowNumberWindowPredicate) bool {
	if a == nil || b == nil {
		return false
	}
	if !slices.Equal(a.GetOrderingField(), b.GetOrderingField()) || a.GetSize() != b.GetSize() ||
		a.GetDirection() != b.GetDirection() || len(a.GetPartitionFields()) != len(b.GetPartitionFields()) {
		return false
	}
	for i, path := range a.GetPartitionFields() {
		if !slices.Equal(path.GetField(), b.GetPartitionFields()[i].GetField()) {
			return false
		}
	}
	return true
}

// javaObjectsEqual is Objects.equals over two Go values that stand for Java
// objects: nil equals only nil, and otherwise the values must have the same
// dynamic type, a comparable one, and be ==.
func javaObjectsEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	// Value.Comparable checks the dynamic contents too (a comparable struct type
	// holding an interface field that holds a slice is not), so the == below
	// cannot panic.
	va := reflect.ValueOf(a)
	if va.Type() != reflect.TypeOf(b) || !va.Comparable() || !reflect.ValueOf(b).Comparable() {
		return false
	}
	return a == b
}

// PrimaryKeyComponentPositions returns the overlap mapping between index key and primary key.
// nil means no overlap was computed. Matches Java's Index.getPrimaryKeyComponentPositions().
func (idx *Index) PrimaryKeyComponentPositions() []int {
	return idx.primaryKeyComponentPositions
}

// EntryPrimaryKeyPositions returns the position of each primary-key component
// in an entry's key. Matches Java's Index.getEntryPrimaryKeyPositions: with an
// overlap mapping, its length wins over primaryKeyLength.
func (idx *Index) EntryPrimaryKeyPositions(primaryKeyLength int) []int {
	after := idx.RootExpression.ColumnSize()
	if idx.primaryKeyComponentPositions == nil {
		positions := make([]int, primaryKeyLength)
		for i := range positions {
			positions[i] = after + i
		}
		return positions
	}
	positions := make([]int, len(idx.primaryKeyComponentPositions))
	for i, position := range idx.primaryKeyComponentPositions {
		if position < 0 {
			position = after
			after++
		}
		positions[i] = position
	}
	return positions
}

// HasPrimaryKeyComponentPositions returns true if the index has computed PK component positions.
//
// NOT SEMANTICALLY IDENTICAL to Java's Index.hasPrimaryKeyComponentPositions(),
// which is `!= null && IntStream.of(...).anyMatch(i -> i >= 0)` -- this drops
// the second conjunct, so the two disagree for a non-nil ALL-NEGATIVE array.
// They agree on everything Build produces, because buildPrimaryKeyComponentPositions
// returns nil rather than an all-negative array (in both engines), so the
// divergent state is unreachable from the builder in production. It IS
// constructible by hand, and metadata_evolution_validator_test.go does exactly
// that -- so "matches Java" is true of the reachable states and false of the
// predicate, which is why this says which.
func (idx *Index) HasPrimaryKeyComponentPositions() bool {
	return idx.primaryKeyComponentPositions != nil
}

// SetOption sets an index option. A key set for the first time takes the next
// position in the stored option order, as Java's RecordLayerIndex.Builder.setOption
// and Index's ImmutableMap do; setting it again changes only its value.
func (idx *Index) SetOption(key, value string) *Index {
	if idx.Options == nil {
		idx.Options = make(map[string]string)
	}
	if !slices.Contains(idx.optionOrder, key) {
		idx.optionOrder = append(idx.optionOrder, key)
	}
	idx.Options[key] = value
	return idx
}

// OptionKeys returns the option keys in stored order: the keys set through
// SetOption in the order they were first set (skipping any since deleted), then
// any key written into Options directly, sorted.
func (idx *Index) OptionKeys() []string {
	keys := make([]string, 0, len(idx.Options))
	for _, k := range idx.optionOrder {
		if _, ok := idx.Options[k]; ok {
			keys = append(keys, k)
		}
	}
	var rest []string
	for k := range idx.Options {
		if !slices.Contains(keys, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// GetReplacedByIndexNames returns the names of indexes that replace this one.
// Options with keys starting with "replacedBy" (e.g. "replacedBy", "replacedBy_0")
// have their values as replacement index names, in option order.
// Matches Java's Index.getReplacedByIndexNames().
func (idx *Index) GetReplacedByIndexNames() []string {
	var names []string
	for _, k := range idx.OptionKeys() {
		if strings.HasPrefix(k, IndexOptionReplacedByPrefix) {
			names = append(names, idx.Options[k])
		}
	}
	return names
}

// SetUnique marks this index as enforcing uniqueness.
func (idx *Index) SetUnique() *Index {
	return idx.SetOption(IndexOptionUnique, "true")
}

// indexEntryKey builds the FDB tuple for an index entry.
// Format: (indexedValues..., trimmedPrimaryKeyValues...).
// When the index has primaryKeyComponentPositions, PK components that already
// appear in the index key are omitted (deduplicated). This matches Java's
// FDBRecordStoreBase.indexEntryKey() which calls Index.TrimPrimaryKey().
func indexEntryKey(idx *Index, indexValues tuple.Tuple, primaryKey tuple.Tuple) (tuple.Tuple, error) {
	trimmed, err := idx.TrimPrimaryKey(primaryKey)
	if err != nil {
		return nil, err
	}
	// Fast path: no PK to append (fully deduplicated or empty PK)
	if len(trimmed) == 0 {
		return indexValues, nil
	}
	// Fast path: no index values (PK-only index)
	if len(indexValues) == 0 {
		return trimmed, nil
	}
	entry := make(tuple.Tuple, 0, len(indexValues)+len(trimmed))
	entry = append(entry, indexValues...)
	entry = append(entry, trimmed...)
	return entry, nil
}

// TrimPrimaryKey removes PK components that already appear in the index key.
// Returns the remaining PK components that need to be appended to the index entry.
// Returns an error if primaryKeyComponentPositions references an index beyond the
// primary key length.
// Matches Java's Index.trimPrimaryKey().
func (idx *Index) TrimPrimaryKey(primaryKey tuple.Tuple) (tuple.Tuple, error) {
	if idx.primaryKeyComponentPositions == nil {
		return primaryKey, nil
	}
	trimmed := make(tuple.Tuple, 0, len(primaryKey))
	for i, pos := range idx.primaryKeyComponentPositions {
		if i >= len(primaryKey) {
			return nil, fmt.Errorf("trimPrimaryKey: primaryKeyComponentPositions[%d] out of bounds for primary key of length %d (index %q)", i, len(primaryKey), idx.Name)
		}
		if pos < 0 {
			trimmed = append(trimmed, primaryKey[i])
		}
	}
	return trimmed, nil
}

// EntryPrimaryKey reconstructs the full primary key from an index entry key.
// When primaryKeyComponentPositions is set, some PK components come from the
// index key portion and some from the appended portion.
// Returns an empty tuple if the entry key is truncated (fewer elements than expected).
// Matches Java's Index.getEntryPrimaryKey().
func (idx *Index) EntryPrimaryKey(entryKey tuple.Tuple) tuple.Tuple {
	colSize := idx.RootExpression.ColumnSize()
	if idx.primaryKeyComponentPositions == nil {
		if colSize < len(entryKey) {
			return entryKey[colSize:]
		}
		return tuple.Tuple{}
	}

	// Validate minimum expected length: at least colSize elements for index values,
	// plus enough trailing elements for PK components not in the index key.
	expectedTrailing := 0
	for _, pos := range idx.primaryKeyComponentPositions {
		if pos < 0 {
			expectedTrailing++
		}
	}
	minLen := colSize + expectedTrailing
	if len(entryKey) < minLen {
		return tuple.Tuple{} // truncated entry: return empty PK rather than nil-filled garbage
	}

	pk := make(tuple.Tuple, len(idx.primaryKeyComponentPositions))
	after := colSize
	for i, pos := range idx.primaryKeyComponentPositions {
		if pos >= 0 && pos < len(entryKey) {
			pk[i] = entryKey[pos]
		} else if after < len(entryKey) {
			pk[i] = entryKey[after]
			after++
		}
	}
	return pk
}
