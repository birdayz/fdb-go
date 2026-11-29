// Portions derived from FoundationDB Record Layer (IndexTypes.java,
// KeyExpression.java, Index.java, IndexOptions.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"
	"strconv"

	"fdb.dev/pkg/recordlayer/metadatapb"
	"google.golang.org/protobuf/proto"
)

// Index type constants matching Java's IndexTypes.
const (
	IndexTypeValue                 = "value"
	IndexTypeCount                 = "count"
	IndexTypeCountNotNull          = "count_not_null"
	IndexTypeCountUpdates          = "count_updates"
	IndexTypeSum                   = "sum"
	IndexTypeMaxEverLong           = "max_ever_long"
	IndexTypeMinEverLong           = "min_ever_long"
	IndexTypeMaxEverTuple          = "max_ever_tuple"
	IndexTypeMinEverTuple          = "min_ever_tuple"
	IndexTypeRank                  = "rank"
	IndexTypeVersion               = "version"
	IndexTypeMaxEverVersion        = "max_ever_version"
	IndexTypePermutedMin           = "permuted_min"
	IndexTypePermutedMax           = "permuted_max"
	IndexTypeBitmapValue           = "bitmap_value"
	IndexTypeText                  = "text"
	IndexTypeTimeWindowLeaderboard = "time_window_leaderboard"
	IndexTypeMultidimensional      = "multidimensional"
	IndexTypeVector                = "vector"
	// IndexTypeVectorSPFresh is the Go-only FDB-native vector index (RFC-094):
	// SPANN centroid + posting-list layout with two-level routing and SPFresh
	// incremental rebalancing. Java has no counterpart; deployments sharing
	// metadata with Java apps must keep this index out of shared metadata (a
	// Java app fails maintainer lookup for the unknown type). Records remain
	// fully Java-readable — the index writes only under its own subspace.
	IndexTypeVectorSPFresh = "vector_spfresh"

	// IndexTypeMinEver and IndexTypeMaxEver are the DEPRECATED bare spellings
	// that predate the _long/_tuple split. Java still accepts them and says
	// exactly why it cannot stop: "Deprecated for new usage, but this can't
	// really be removed because old meta-data might include it"
	// (IndexTypes.java:67-81). They are declared here for the same reason —
	// Java-authored metadata on a shared cluster may carry them, and this port
	// has to READ that metadata correctly.
	//
	// Java resolves each to its _LONG behaviour UNCONDITIONALLY:
	// getAtomicMutation returns MIN_EVER_LONG for `MIN_EVER_LONG || MIN_EVER` and
	// MAX_EVER_LONG for `MAX_EVER_LONG || MAX_EVER`
	// (AtomicMutationIndexMaintainer.java:100-106). There is no dependence on the
	// key type, and the doc comment on IndexTypes.MIN_EVER says the same thing
	// declaratively — "Compatible name for MIN_EVER_LONG".
	//
	// Never WRITE these. New metadata uses the _long or _tuple spelling; these
	// exist so old and Java-authored metadata resolves to the right maintainer
	// instead of falling off the end of a switch.
	IndexTypeMinEver = "min_ever"
	IndexTypeMaxEver = "max_ever"
)

// CanonicalType is canonicalIndexType for callers outside this package — the
// chaos model and its verifier, which re-derive an index's behaviour from its
// type exactly as the five in-package switches do.
//
// They are the same hazard with a worse failure mode. A model that does not
// resolve the alias simply DROPS the index: it tracks no min/max for it, the
// verifier's own switch skips it too, and the pair agrees perfectly about an
// index neither one looked at. That is a safety net reporting green on the
// thing it was not checking, which is worse than a wrong answer.
func (idx *Index) CanonicalType() string {
	return canonicalIndexType(idx.Type)
}

// canonicalIndexType resolves a deprecated index-type alias to the type whose
// behaviour it names, and returns every other type unchanged.
//
// One function rather than two more `case` labels on each switch, because Java
// only ever answers this question ONCE. There, the type string picks a maintainer
// out of the factory registry and every later question — is it idempotent, does
// it validate grouping, can it serve this aggregate — is a method call on the
// maintainer that was already chosen. Go flattened that into several independent
// switches over `idx.Type`, so an alias handled at the dispatch and nowhere else
// would produce an index that builds with the right maintainer and is then
// mis-judged by the idempotency check, the grouping validator and the aggregate
// matcher. Routing every one of those switches through here keeps the alias in a
// single place, which is the property Java gets for free from its registry.
func canonicalIndexType(indexType string) string {
	switch indexType {
	case IndexTypeMinEver:
		return IndexTypeMinEverLong
	case IndexTypeMaxEver:
		return IndexTypeMaxEverLong
	default:
		return indexType
	}
}

// Index option keys matching Java's IndexOptions.
const (
	IndexOptionUnique               = "unique"
	IndexOptionClearWhenZero        = "clearWhenZero"
	IndexOptionReplacedByPrefix     = "replacedBy"
	IndexOptionBitmapValueEntrySize = "bitmapValueEntrySize"

	// TEXT index options matching Java's IndexOptions.
	IndexOptionTextTokenizerName               = "textTokenizerName"
	IndexOptionTextTokenizerVersion            = "textTokenizerVersion"
	IndexOptionTextAddAggressiveConflictRanges = "textAddAggressiveConflictRanges"
	IndexOptionTextOmitPositions               = "textOmitPositions"

	// Runtime-only index option, always safe to change.
	// Matches Java's IndexOptions.ALLOWED_FOR_QUERY_OPTION.
	IndexOptionAllowedForQuery = "allowedForQuery"
)

// IndexPredicate is a function that determines whether a record should be indexed.
// Return true to include the record in the index, false to skip it.
// Matches Java's Index predicate concept for sparse/filtered indexes.
type IndexPredicate func(msg proto.Message) bool

// CreatesDuplicates reports whether the index's root key expression fans out —
// a single record can produce multiple index entries (e.g. an index over a
// repeated/collection field). Ports Java's
// index.getRootExpression().createsDuplicates(); such an index does NOT produce
// distinct records (DistinctRecordsProperty). Returns false when the root
// expression is unset. FAILS CLOSED (conservatively duplicating) for an
// UNRECOGNIZED root type so the M4 DistinctRecords signal never mis-reports an
// unknown-fan-out index as distinct (which would elide a required DISTINCT).
func (i *Index) CreatesDuplicates() bool {
	if i.RootExpression == nil {
		return false
	}
	// Java builds a ValueIndexScanMatchCandidate for VALUE and VERSION indexes
	// and governs their scan-time distinctness by the root key expression's
	// fan-out (index.getRootExpression().createsDuplicates()). A VERSION index is
	// one entry per record (VersionKeyExpression.createsDuplicates()==false), so
	// it produces DISTINCT records — the earlier blanket non-VALUE fail-closed
	// over-reported it as duplicate-producing and lost a DISTINCT elision.
	// createsDuplicatesRec self-protects: an UNRECOGNIZED root returns the
	// `unrecognized=true` fail-closed default, so this can report distinct ONLY
	// when the root is provably non-fan-out.
	//
	// Every OTHER index type that can reach a value-scan candidate may emit
	// multiple entries per record — TEXT tokenizes to one entry per token;
	// multidimensional / time-window-leaderboard have their own scan shapes; a
	// RANK value-scan's distinctness is unverified — so FAIL CLOSED to
	// duplicate-producing for them (the safe direction: identical rows,
	// at most a redundant DISTINCT, never a dropped dedup). aggregate / vector /
	// atomic-mutation indexes are already excluded upstream from value candidates
	// (RANK/PERMUTED-min/max reach the aggregate candidate, not this path).
	switch i.Type {
	case IndexTypeValue, IndexTypeVersion:
		return createsDuplicatesRec(i.RootExpression, true)
	default:
		return true
	}
}

// RootExpressionCreatesDuplicates reports fan-out independently of the index's scan type.
func (i *Index) RootExpressionCreatesDuplicates() bool {
	return i.RootExpression != nil && createsDuplicatesRec(i.RootExpression, true)
}

// Index represents a secondary index definition.
// Matches Java's com.apple.foundationdb.record.metadata.Index.
type Index struct {
	Name           string
	Type           string
	RootExpression KeyExpression
	subspaceKey    any
	// useExplicitSubspaceKey records that subspaceKey was CHOSEN rather than
	// defaulted from the name. Java carries the same bit
	// (Index.useExplicitSubspaceKey) and it is not bookkeeping: the builder's
	// counter-based assignment consults it to decide whether it may overwrite
	// the key, and a subspace key is the on-disk prefix of every entry the
	// index owns. Overwriting a chosen one orphans that data.
	//
	// Go could not previously express the distinction, because every
	// constructor seeds subspaceKey with the index name — so "unset" and
	// "deliberately set to the name" are the same value and only a separate
	// bit tells them apart.
	useExplicitSubspaceKey bool
	// subspaceKeyErr is SetSubspaceKey's refusal of a nil key, which Java
	// throws from the setter; every RecordMetaDataBuilder.Build the index was
	// handed to returns it unless a fault recorded earlier in program order
	// (subspaceKeyErrSeq) comes first.
	subspaceKeyErr    error
	subspaceKeyErrSeq uint64
	Options           map[string]string
	// optionOrder is the order keys were first set through SetOption. Java
	// holds an index's options in an ImmutableMap, whose iteration order is
	// insertion order, and Index.toProto writes them in that order
	// (Index.java:131, 661-663), so the stored option list is a function of
	// the call order. OptionKeys emits this order, then any key written into
	// Options directly, sorted, so the stored bytes never depend on Go's map
	// iteration.
	optionOrder         []string
	AddedVersion        int
	LastModifiedVersion int

	// Predicate filters which records are included in this index.
	// If nil, all records are indexed. If set, only records where
	// Predicate returns true are indexed (sparse/filtered index).
	Predicate IndexPredicate

	// predicateProto stores the proto representation of the predicate
	// for round-tripping. Set when loading from proto (Java-defined predicates)
	// or when using SetPredicateProto(). Nil for programmatic Go predicates
	// set via SetPredicate().
	predicateProto *metadatapb.Predicate

	// primaryKeyComponentPositions tracks overlap between index key and primary key.
	// Each element corresponds to a primary key component:
	//   >= 0: the component already appears at that position in the index key (deduplicated)
	//   < 0:  the component is NOT in the index key (appended to the entry)
	// nil means no overlap (all PK components are appended as-is).
	// Matches Java's Index.primaryKeyComponentPositions.
	primaryKeyComponentPositions []int
}

// NewIndex creates a VALUE index with the given name and root key expression.
// Matches Java's new Index(name, rootExpression) which defaults to IndexTypes.VALUE.
func NewIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeValue,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewCountIndex creates a COUNT index with the given name and root key expression.
// COUNT indexes use FDB atomic ADD to maintain counts per grouping key.
// Matches Java's new Index(name, rootExpression, IndexTypes.COUNT).
func NewCountIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeCount,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewSumIndex creates a SUM index with the given name and root key expression.
// SUM indexes use FDB atomic ADD to maintain running sums per grouping key.
// The expression must include at least one grouped (aggregated) column.
// Matches Java's new Index(name, rootExpression, IndexTypes.SUM).
func NewSumIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeSum,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewMaxEverLongIndex creates a MAX_EVER_LONG index with the given name and root key expression.
// MAX_EVER_LONG indexes use FDB atomic MAX to track the maximum value seen per grouping key.
// Values must be non-negative (unsigned comparison). Deletes are no-ops (_EVER = irreversible).
// Matches Java's new Index(name, rootExpression, IndexTypes.MAX_EVER_LONG).
func NewMaxEverLongIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMaxEverLong,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewMinEverLongIndex creates a MIN_EVER_LONG index with the given name and root key expression.
// MIN_EVER_LONG indexes use FDB atomic MIN to track the minimum value seen per grouping key.
// Values must be non-negative (unsigned comparison). Deletes are no-ops (_EVER = irreversible).
// Matches Java's new Index(name, rootExpression, IndexTypes.MIN_EVER_LONG).
func NewMinEverLongIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMinEverLong,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewMaxEverTupleIndex creates a MAX_EVER_TUPLE index with the given name and root key expression.
// MAX_EVER_TUPLE indexes use FDB atomic BYTE_MAX to track the maximum tuple-packed value per grouping key.
// Unlike MAX_EVER_LONG, accepts any tuple-encodable type and compares via byte ordering.
// Deletes are no-ops (_EVER = irreversible). Idempotent.
// Matches Java's new Index(name, rootExpression, IndexTypes.MAX_EVER_TUPLE).
func NewMaxEverTupleIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMaxEverTuple,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewMinEverTupleIndex creates a MIN_EVER_TUPLE index with the given name and root key expression.
// MIN_EVER_TUPLE indexes use FDB atomic BYTE_MIN to track the minimum tuple-packed value per grouping key.
// Unlike MIN_EVER_LONG, accepts any tuple-encodable type and compares via byte ordering.
// Deletes are no-ops (_EVER = irreversible). Idempotent.
// Matches Java's new Index(name, rootExpression, IndexTypes.MIN_EVER_TUPLE).
func NewMinEverTupleIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMinEverTuple,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewCountNotNullIndex creates a COUNT_NOT_NULL index with the given name and root key expression.
// Like COUNT, but skips entries where the key contains a null value (nil element).
// Matches Java's new Index(name, rootExpression, IndexTypes.COUNT_NOT_NULL).
func NewCountNotNullIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeCountNotNull,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewCountUpdatesIndex creates a COUNT_UPDATES index with the given name and root key expression.
// Like COUNT, but deletes are no-ops (count never decrements) and updates always re-count
// (skipUpdateForUnchangedKeys = false). Tracks total insert+update events.
// Matches Java's new Index(name, rootExpression, IndexTypes.COUNT_UPDATES).
func NewCountUpdatesIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeCountUpdates,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewRankIndex creates a RANK index with the given name and root key expression.
// RANK indexes maintain a B-tree (like VALUE) plus a skip-list ranked set per group
// for O(log n) rank/select queries.
// Matches Java's new Index(name, rootExpression, IndexTypes.RANK).
func NewRankIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeRank,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewVersionIndex creates a VERSION index with the given name and root key expression.
// VERSION indexes store the record's commit version in the index key for version-ordered queries.
// The root expression should include a VersionKeyExpression (typically via Concat with other fields).
// Matches Java's new Index(name, rootExpression, IndexTypes.VERSION).
func NewVersionIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeVersion,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewMaxEverVersionIndex creates a MAX_EVER_VERSION index that tracks the maximum
// version ever written per grouping key. The root expression must be a GroupingKeyExpression
// with exactly 1 VersionKeyExpression in the grouped (aggregated) portion.
// Matches Java's new Index(name, rootExpression, IndexTypes.MAX_EVER_VERSION).
func NewMaxEverVersionIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMaxEverVersion,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewPermutedMaxIndex creates a PERMUTED_MAX index with the given name, root key expression,
// and permuted size. The permuted size specifies how many trailing grouping columns are
// permuted to after the value in the secondary subspace, enabling value-ordered scans.
// Matches Java's new Index(name, rootExpression, IndexTypes.PERMUTED_MAX) with PERMUTED_SIZE_OPTION.
func NewPermutedMaxIndex(name string, rootExpression KeyExpression, permutedSize int) *Index {
	idx := &Index{
		Name:           name,
		Type:           IndexTypePermutedMax,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
	return idx.SetOption(IndexOptionPermutedSize, strconv.Itoa(permutedSize))
}

// NewPermutedMinIndex creates a PERMUTED_MIN index with the given name, root key expression,
// and permuted size. The permuted size specifies how many trailing grouping columns are
// permuted to after the value in the secondary subspace, enabling value-ordered scans.
// Matches Java's new Index(name, rootExpression, IndexTypes.PERMUTED_MIN) with PERMUTED_SIZE_OPTION.
func NewPermutedMinIndex(name string, rootExpression KeyExpression, permutedSize int) *Index {
	idx := &Index{
		Name:           name,
		Type:           IndexTypePermutedMin,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
	return idx.SetOption(IndexOptionPermutedSize, strconv.Itoa(permutedSize))
}

// NewBitmapValueIndex creates a BITMAP_VALUE index with the given name and root key expression.
// BITMAP_VALUE indexes store one bit per record in fixed-size bitmaps, using atomic
// BIT_OR/BIT_AND operations for set/clear. The position field is the last grouped column.
// Matches Java's new Index(name, rootExpression, IndexTypes.BITMAP_VALUE).
func NewBitmapValueIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeBitmapValue,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewTextIndex creates a TEXT index with the given name and root key expression.
// TEXT indexes tokenize string fields and store per-token position lists in a BunchedMap.
// Matches Java's new Index(name, rootExpression, IndexTypes.TEXT).
func NewTextIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeText,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewTimeWindowLeaderboardIndex creates a TIME_WINDOW_LEADERBOARD index.
// TIME_WINDOW_LEADERBOARD indexes maintain multiple ranked sets, one per time window,
// enabling time-windowed leaderboard queries.
// Matches Java's new Index(name, rootExpression, IndexTypes.TIME_WINDOW_LEADERBOARD).
func NewTimeWindowLeaderboardIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeTimeWindowLeaderboard,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}

// NewVectorIndex creates a VECTOR index backed by an HNSW graph. The root must
// be a KeyWithValue: key columns partition the index, and the first value
// column is the vector. numDimensions is the mandatory hnswNumDimensions; the
// metric (hnswMetric) is one of Java's four Metric constant names. Matches
// Java's new Index(name, rootExpression, IndexTypes.VECTOR).
func NewVectorIndex(name string, rootExpression KeyExpression, numDimensions int) *Index {
	idx := &Index{
		Name:           name,
		Type:           IndexTypeVector,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
	return idx.SetOption(IndexOptionVectorNumDimensions, fmt.Sprintf("%d", numDimensions))
}

// NewMultidimensionalIndex creates a MULTIDIMENSIONAL index backed by a Hilbert R-tree.
// The root expression must be a DimensionsKeyExpression that specifies prefix, dimensions, and suffix.
// Matches Java's new Index(name, rootExpression, IndexTypes.MULTIDIMENSIONAL).
func NewMultidimensionalIndex(name string, rootExpression KeyExpression) *Index {
	return &Index{
		Name:           name,
		Type:           IndexTypeMultidimensional,
		RootExpression: rootExpression,
		subspaceKey:    name,
		Options:        make(map[string]string),
	}
}
