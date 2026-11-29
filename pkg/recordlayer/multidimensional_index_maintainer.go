// Portions derived from FoundationDB Record Layer (
// MultidimensionalIndexMaintainer.java, CursorLimitManager.java,
// IndexOptions.java, KeyValueCursorBase.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2023 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"
	"math"
	"math/big"

	"fdb.dev/internal/recordlayer/tuplefast"

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/rtree"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// multidimensionalIndexMaintainer maintains a MULTIDIMENSIONAL index using a Hilbert R-tree.
// Each unique prefix gets its own R-tree. Items are stored with dimensional coordinates
// as the Point and remaining key components as the key suffix.
// Matches Java's MultidimensionalIndexMaintainer.
type multidimensionalIndexMaintainer struct {
	StandardIndexMaintainer
	rTreeConfig rtree.RTreeConfig
	// nodeSlotIndexSubspace is where the R-trees' node slot indexes live:
	// the index's secondary subspace, then the indicator 0
	// (MultidimensionalIndexMaintainer.getNodeSlotIndexSubspace), then an
	// R-tree's prefix.
	nodeSlotIndexSubspace subspace.Subspace
}

func newMultidimensionalIndexMaintainer(
	index *Index,
	indexSubspace, secondarySubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	store IndexStoreContext,
	numDimensions int,
) (*multidimensionalIndexMaintainer, error) {
	// Java's maintainer constructor reads the config the same way
	// (MultidimensionalIndexMaintainer's MultiDimensionalIndexHelper.getConfig).
	config, err := parseRTreeConfig(index, numDimensions)
	if err != nil {
		return nil, err
	}
	return &multidimensionalIndexMaintainer{
		StandardIndexMaintainer: *newStandardIndexMaintainer(index, indexSubspace, tx, store),
		rTreeConfig:             config,
		nodeSlotIndexSubspace:   secondarySubspace.Sub(int64(0)),
	}, nil
}

// R-tree index option keys for configuring the Hilbert R-tree.
const (
	IndexOptionRTreeMaxM   = "rtreeMaximumM"
	IndexOptionRTreeMinM   = "rtreeMinimumM"
	IndexOptionRTreeSplitS = "rtreeSplitS"

	// IndexOptionRTreeStorage controls the node storage strategy.
	// Matches Java's IndexOptions.RTREE_STORAGE.
	IndexOptionRTreeStorage = "rtreeStorage"

	// IndexOptionRTreeStoreHilbertValues controls whether Hilbert values are stored.
	// Matches Java's IndexOptions.RTREE_STORE_HILBERT_VALUES.
	IndexOptionRTreeStoreHilbertValues = "rtreeStoreHilbertValues"

	// IndexOptionRTreeUseNodeSlotIndex controls whether a node slot index is maintained.
	// Matches Java's IndexOptions.RTREE_USE_NODE_SLOT_INDEX.
	IndexOptionRTreeUseNodeSlotIndex = "rtreeUseNodeSlotIndex"
)

// parseRTreeConfig reads R-tree configuration from index options, as Java's
// MultiDimensionalIndexHelper.getConfig does and in its order: minM, maxM and
// splitS by Integer.parseInt (no range check; Java's builder takes any int),
// the storage by RTree.Storage.valueOf, then the Hilbert-values flag, then the
// node slot index flag, both by Boolean.parseBoolean.
//
// The Hilbert-values flag is read only when the storage option is set, and
// then an absent flag parses as false (MultiDimensionalIndexHelper.java:62-65
// tests rtreeStorage, not the flag). So {storage} stores no Hilbert values,
// and {rtreeStoreHilbertValues: false} alone keeps the default, true. Go reads
// it the same way because it decides the bytes of every leaf slot.
func parseRTreeConfig(index *Index, numDimensions int) (rtree.RTreeConfig, error) {
	config := rtree.DefaultRTreeConfig(numDimensions)
	for _, o := range []struct {
		key    string
		target *int
	}{
		{IndexOptionRTreeMinM, &config.MinM},
		{IndexOptionRTreeMaxM, &config.MaxM},
		{IndexOptionRTreeSplitS, &config.SplitS},
	} {
		if v, ok := index.Options[o.key]; ok {
			n, err := JavaParseInt(v)
			if err != nil {
				return rtree.RTreeConfig{}, err
			}
			*o.target = int(n)
		}
	}
	storage, hasStorage := index.Options[IndexOptionRTreeStorage]
	if hasStorage {
		switch rtree.RTreeStorage(storage) {
		case rtree.RTreeStorageBySlot, rtree.RTreeStorageByNode:
			config.Storage = rtree.RTreeStorage(storage)
		default:
			return rtree.RTreeConfig{}, &IllegalArgumentError{Message: "No enum constant com.apple.foundationdb.async.rtree.RTree.Storage." + storage}
		}
		config.StoreHilbertValues = javaParseBoolean(index.Options[IndexOptionRTreeStoreHilbertValues])
	}
	if v, ok := index.Options[IndexOptionRTreeUseNodeSlotIndex]; ok {
		config.UseNodeSlotIndex = javaParseBoolean(v)
	}
	return config, nil
}

// getDimensionsExpression extracts the DimensionsKeyExpression from the index.
func (m *multidimensionalIndexMaintainer) getDimensionsExpression() *DimensionsKeyExpression {
	return extractDimensionsExpression(m.index.RootExpression)
}

// extractDimensionsExpression finds the DimensionsKeyExpression in an expression tree.
// Handles KeyWithValueExpression wrapping and CompositeKeyExpression (ThenKeyExpression) chains.
func extractDimensionsExpression(expr KeyExpression) *DimensionsKeyExpression {
	switch e := expr.(type) {
	case *DimensionsKeyExpression:
		return e
	case *KeyWithValueExpression:
		return extractDimensionsExpression(e.innerKey)
	case *CompositeKeyExpression:
		if len(e.expressions) > 0 {
			return extractDimensionsExpression(e.expressions[0])
		}
	}
	return nil
}

// Update handles insert/delete/update for the MULTIDIMENSIONAL index.
// Acquires write lock to serialize R-tree mutations.
// Matches Java's MultidimensionalIndexMaintainer.updateIndex() which acquires
// a write lock via context.doWithWriteLock(LockIdentifier).
func (m *multidimensionalIndexMaintainer) Update(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	lockKey := string(m.indexSubspace.Bytes())
	m.store.AcquireWriteLock(lockKey)
	defer m.store.ReleaseWriteLock(lockKey)
	dimExpr := m.getDimensionsExpression()
	if dimExpr == nil {
		return fmt.Errorf("MULTIDIMENSIONAL index %q: root expression must be DimensionsKeyExpression", m.index.Name)
	}

	var oldEntries, newEntries []EvaluatedIndexEntry

	if oldRecord != nil {
		entries, err := m.FilteredIndexEntries(oldRecord)
		if err != nil {
			return fmt.Errorf("evaluate index %q for old record: %w", m.index.Name, err)
		}
		oldEntries = entries
	}
	if newRecord != nil {
		entries, err := m.FilteredIndexEntries(newRecord)
		if err != nil {
			return fmt.Errorf("evaluate index %q for new record: %w", m.index.Name, err)
		}
		newEntries = entries
	}

	// Skip entries that are identical between old and new — avoids unnecessary
	// R-tree delete+insert when coordinates/value haven't changed.
	if len(oldEntries) > 0 && len(newEntries) > 0 {
		var err error
		oldEntries, newEntries, err = RemoveCommonEntries(m.index, oldEntries, newEntries)
		if err != nil {
			return err
		}
	}

	// Process deletes.
	for _, entry := range oldEntries {
		if err := m.deleteEntry(dimExpr, entry); err != nil {
			return err
		}
	}

	// Process inserts.
	for _, entry := range newEntries {
		if err := m.insertEntry(dimExpr, entry); err != nil {
			return err
		}
	}

	return nil
}

// insertEntry inserts a single index entry into the appropriate R-tree.
func (m *multidimensionalIndexMaintainer) insertEntry(dimExpr *DimensionsKeyExpression, entry EvaluatedIndexEntry) error {
	prefix, dims, suffix := dimExpr.SplitIndexEntry(entry.key)

	// Validate dimensional coordinates are int64.
	for i, d := range dims {
		if _, ok := asInt64(d); !ok {
			return fmt.Errorf("MULTIDIMENSIONAL index %q: dimension %d must be int64, got %T", m.index.Name, i, d)
		}
	}
	point := rtree.Point{Coordinates: dims}

	// Build key suffix: remaining index columns + trimmed PK.
	trimmedPK, err := m.index.TrimPrimaryKey(entry.primaryKey)
	if err != nil {
		return err
	}
	keySuffix := make(tuple.Tuple, 0, len(suffix)+len(trimmedPK))
	keySuffix = append(keySuffix, suffix...)
	keySuffix = append(keySuffix, trimmedPK...)

	// Value from the index entry.
	value := entry.value
	if value == nil {
		value = tuple.Tuple{}
	}

	rt, err := m.rtreeFor(prefix)
	if err != nil {
		return fmt.Errorf("MULTIDIMENSIONAL index %q: %w", m.index.Name, err)
	}
	return convertJavaNumError(rt.InsertOrUpdate(m.tx, point, keySuffix, value))
}

// deleteEntry removes a single index entry from the appropriate R-tree.
func (m *multidimensionalIndexMaintainer) deleteEntry(dimExpr *DimensionsKeyExpression, entry EvaluatedIndexEntry) error {
	prefix, dims, suffix := dimExpr.SplitIndexEntry(entry.key)

	point := rtree.Point{Coordinates: dims}

	trimmedPK, err := m.index.TrimPrimaryKey(entry.primaryKey)
	if err != nil {
		return err
	}
	keySuffix := make(tuple.Tuple, 0, len(suffix)+len(trimmedPK))
	keySuffix = append(keySuffix, suffix...)
	keySuffix = append(keySuffix, trimmedPK...)

	rt, err := m.rtreeFor(prefix)
	if err != nil {
		return fmt.Errorf("MULTIDIMENSIONAL index %q: %w", m.index.Name, err)
	}
	return convertJavaNumError(rt.Delete(m.tx, point, keySuffix))
}

// UpdateWhileWriteOnly handles updates during WRITE_ONLY state.
// MULTIDIMENSIONAL is idempotent (insertOrUpdate is upsert-safe).
func (m *multidimensionalIndexMaintainer) UpdateWhileWriteOnly(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	return m.Update(oldRecord, newRecord)
}

// Scan scans the R-tree for items matching an MBR predicate.
// The scanRange is used for prefix filtering (first PrefixSize elements scope the R-tree subspace)
// and for extracting spatial bounds for MBR-based subtree pruning.
// When PrefixSize > 0 but no specific prefix is provided in scanRange, enumerates all
// distinct prefixes (prefix skip-scan).
// Supports proto-wrapped continuation tokens (MultidimensionalIndexScanContinuation) and row limits.
// For basic scans without spatial predicates, returns all items in Hilbert order.
func (m *multidimensionalIndexMaintainer) Scan(
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	dimExpr := m.getDimensionsExpression()
	if dimExpr == nil {
		return &errorCursor[*IndexEntry]{
			err: fmt.Errorf("MULTIDIMENSIONAL index %q: root expression must be DimensionsKeyExpression", m.index.Name),
		}
	}

	// 1. Check if prefix skip-scan is needed: PrefixSize > 0 but no prefix provided in scanRange.
	if dimExpr.PrefixSize > 0 && (scanRange.Low == nil || len(scanRange.Low) < dimExpr.PrefixSize) {
		// The skip-scan's own continuation is a FlatMapContinuation pairing the
		// prefix position (outer) with the per-prefix R-tree position (inner) —
		// see prefixSkipScanCursor's doc comment. Parse it once, up front.
		var resumePrefixBytes, resumeInnerBytes []byte
		if len(continuation) > 0 {
			var flatMapCont cursorpb.FlatMapContinuation
			if err := UnmarshalVTAsJava(&flatMapCont, continuation); err != nil {
				return &errorCursor[*IndexEntry]{
					err: fmt.Errorf("MULTIDIMENSIONAL index %q: invalid prefix skip-scan continuation: %w", m.index.Name, err),
				}
			}
			resumePrefixBytes = flatMapCont.OuterContinuation
			resumeInnerBytes = flatMapCont.InnerContinuation
		}
		cursor := &prefixSkipScanCursor{
			m:                 m,
			dimExpr:           dimExpr,
			scanRange:         scanRange,
			scanProperties:    scanProperties,
			resumePrefixBytes: resumePrefixBytes,
			resumeInnerBytes:  resumeInnerBytes,
			// Resolved ONCE for the whole leg and shared (by pointer) with every
			// per-prefix rtreeScanCursor this leg opens — see the struct doc
			// comment and scanBoundPrefix's freePassUsed parameter.
			scanState: resolveScanLimiterState(scanProperties.ExecuteProperties),
		}
		// Row limiting happens exactly once, OUTSIDE the cross-prefix cursor —
		// matching Java's innerScanProperties = scanProperties.with(clearSkipAndLimit)
		// (:124) plus the .skipThenLimit() applied to the whole flattened result
		// (:179). LimitRowsCursor stops pulling once N rows are delivered and
		// reuses THIS cursor's own (already prefix-aware) continuation for the
		// Nth row as the ReturnLimitReached continuation — the row-limit
		// boundary needs no encoding of its own, so it can never regress to an
		// unresumable placeholder.
		return LimitRowsCursor[*IndexEntry](cursor, scanProperties.ExecuteProperties.ReturnedRowLimit)
	}

	return m.scanBoundPrefix(dimExpr, scanRange, continuation, scanProperties, nil)
}

// scanBoundPrefix builds the R-tree scan cursor for a single, fully-bound
// prefix (case 2 of Scan(): the scanRange's Low tuple covers the whole
// PrefixSize, so there is exactly one R-tree to search). It is also the
// per-prefix inner cursor prefixSkipScanCursor.OnNext opens for each distinct
// prefix its skip-scan discovers, mirroring how
// MultidimensionalIndexMaintainer.scan()'s flatMapPipelined inner factory
// (MultidimensionalIndexMaintainer.java:139-165) builds one RTree scan per
// prefix from the SAME closed-over dimensionsKeyExpression (:119-120).
//
// freePassUsed threads the record-scan free-initial-pass gate shared across
// every prefix within one leg — nil for a standalone (non-skip-scan) scan,
// which owns its own free pass exactly as before; non-nil when called from
// prefixSkipScanCursor, which passes the SAME *bool to every prefix in the
// leg. See rtreeScanCursor.hadFreePass and prefixSkipScanCursor's doc comment
// for why: Java shares ONE CursorLimitManager (MultidimensionalIndexMaintainer.java:125)
// across every R-tree scan the flatMapPipelined loop opens for one top-level
// scan() call (:155,162), so usedInitialPass is granted once per LEG, not once
// per prefix.
func (m *multidimensionalIndexMaintainer) scanBoundPrefix(
	dimExpr *DimensionsKeyExpression,
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
	freePassUsed *bool,
) RecordCursor[*IndexEntry] {
	// 2. Extract prefix from scanRange to scope the R-tree subspace.
	var prefix tuple.Tuple
	if dimExpr.PrefixSize > 0 && scanRange.Low != nil && len(scanRange.Low) >= dimExpr.PrefixSize {
		prefix = scanRange.Low[:dimExpr.PrefixSize]
	}

	// 3. Extract spatial bounds from scanRange for MBR-based subtree pruning.
	mbrPredicate := m.buildMBRPredicate(dimExpr, scanRange)

	// 4. Parse continuation token.
	// Java wraps all MULTIDIMENSIONAL continuations in FlatMapContinuation (from flatMapPipelined).
	// Try FlatMapContinuation first; fall back to raw MultidimensionalIndexScanContinuation
	// for backward compatibility with old Go-produced tokens.
	var lastHV *big.Int
	var lastKey tuple.Tuple
	var outerContinuation []byte
	if len(continuation) > 0 {
		var parsed bool
		var flatMapCont cursorpb.FlatMapContinuation
		if err := UnmarshalVTAsJava(&flatMapCont, continuation); err == nil && flatMapCont.InnerContinuation != nil {
			// Java-compatible FlatMapContinuation wrapper.
			var cont cursorpb.MultidimensionalIndexScanContinuation
			if err := UnmarshalVTAsJava(&cont, flatMapCont.InnerContinuation); err == nil {
				if cont.LastHilbertValue != nil {
					lastHV = new(big.Int).SetBytes(cont.LastHilbertValue)
				}
				if cont.LastKey != nil {
					var tupErr error
					lastKey, tupErr = tuplefast.Unpack(cont.LastKey)
					if tupErr != nil {
						return &errorCursor[*IndexEntry]{
							err: fmt.Errorf("MULTIDIMENSIONAL index %q: invalid continuation lastKey: %w", m.index.Name, tupErr),
						}
					}
				}
				outerContinuation = flatMapCont.OuterContinuation
				parsed = true
			}
		}
		if !parsed {
			// Fallback: try raw MultidimensionalIndexScanContinuation (old Go format).
			var cont cursorpb.MultidimensionalIndexScanContinuation
			if err := UnmarshalVTAsJava(&cont, continuation); err != nil {
				return &errorCursor[*IndexEntry]{
					err: fmt.Errorf("MULTIDIMENSIONAL index %q: invalid continuation: %w", m.index.Name, err),
				}
			}
			if cont.LastHilbertValue != nil {
				lastHV = new(big.Int).SetBytes(cont.LastHilbertValue)
			}
			if cont.LastKey != nil {
				var err error
				lastKey, err = tuplefast.Unpack(cont.LastKey)
				if err != nil {
					return &errorCursor[*IndexEntry]{
						err: fmt.Errorf("MULTIDIMENSIONAL index %q: invalid continuation lastKey: %w", m.index.Name, err),
					}
				}
			}
		}
	}

	// 5. Create R-tree iterator (lazy — fetches leaf nodes on demand).
	rt, err := m.rtreeFor(prefix)
	if err != nil {
		return &errorCursor[*IndexEntry]{err: fmt.Errorf("MULTIDIMENSIONAL index %q: %w", m.index.Name, err)}
	}
	iter := rt.ScanIterator(m.tx, lastHV, lastKey, mbrPredicate)

	// 6. Build exact point filter from dimensional bounds (matches Java's containsPosition).
	pointFilter := m.buildPointFilter(dimExpr, scanRange)

	// 7. Apply row limit.
	limit := 0
	if scanProperties.ExecuteProperties.ReturnedRowLimit > 0 {
		limit = scanProperties.ExecuteProperties.ReturnedRowLimit
	}

	return &rtreeScanCursor{
		iter:              iter,
		index:             m.index,
		prefix:            prefix,
		limit:             limit,
		pointFilter:       pointFilter,
		outerContinuation: outerContinuation,
		props:             scanProperties.ExecuteProperties,
		scanState:         resolveScanLimiterState(scanProperties.ExecuteProperties),
		freePassUsed:      freePassUsed,
	}
}

// buildMBRPredicate extracts dimensional bounds from scanRange and creates an
// MBR overlap predicate for R-tree subtree pruning. Returns nil if scanRange
// does not contain dimensional bounds.
func (m *multidimensionalIndexMaintainer) buildMBRPredicate(dimExpr *DimensionsKeyExpression, scanRange TupleRange) func(rtree.MBR) bool {
	if dimExpr.DimensionsSize <= 0 {
		return nil
	}

	dimStart := dimExpr.PrefixSize
	dimEnd := dimStart + dimExpr.DimensionsSize

	hasLow := scanRange.Low != nil && len(scanRange.Low) >= dimEnd
	hasHigh := scanRange.High != nil && len(scanRange.High) >= dimEnd

	if !hasLow && !hasHigh {
		return nil
	}

	queryMBR := rtree.MBR{
		Low:  make([]int64, dimExpr.DimensionsSize),
		High: make([]int64, dimExpr.DimensionsSize),
	}
	for d := 0; d < dimExpr.DimensionsSize; d++ {
		queryMBR.Low[d] = math.MinInt64
		queryMBR.High[d] = math.MaxInt64
		if hasLow {
			if v, ok := asInt64(scanRange.Low[dimStart+d]); ok {
				queryMBR.Low[d] = v
			}
		}
		if hasHigh {
			if v, ok := asInt64(scanRange.High[dimStart+d]); ok {
				queryMBR.High[d] = v
			}
		}
	}

	return func(nodeMBR rtree.MBR) bool {
		return nodeMBR.Overlaps(queryMBR)
	}
}

// buildPointFilter creates an exact point-in-range filter from the scanRange
// dimensional bounds. This is applied per-item after MBR subtree pruning,
// matching Java's SpatialPredicate.containsPosition() post-filter.
// Returns nil if scanRange doesn't specify dimensional bounds.
func (m *multidimensionalIndexMaintainer) buildPointFilter(dimExpr *DimensionsKeyExpression, scanRange TupleRange) func(rtree.Point) bool {
	if dimExpr.DimensionsSize <= 0 {
		return nil
	}

	dimStart := dimExpr.PrefixSize
	dimEnd := dimStart + dimExpr.DimensionsSize

	hasLow := scanRange.Low != nil && len(scanRange.Low) >= dimEnd
	hasHigh := scanRange.High != nil && len(scanRange.High) >= dimEnd

	if !hasLow && !hasHigh {
		return nil
	}

	type bound struct {
		low, high       int64
		hasLow, hasHigh bool
	}
	bounds := make([]bound, dimExpr.DimensionsSize)
	for d := 0; d < dimExpr.DimensionsSize; d++ {
		bounds[d].low = math.MinInt64
		bounds[d].high = math.MaxInt64
		if hasLow {
			if v, ok := asInt64(scanRange.Low[dimStart+d]); ok {
				bounds[d].low = v
				bounds[d].hasLow = true
			}
		}
		if hasHigh {
			if v, ok := asInt64(scanRange.High[dimStart+d]); ok {
				bounds[d].high = v
				bounds[d].hasHigh = true
			}
		}
	}

	return func(p rtree.Point) bool {
		for d := 0; d < len(bounds) && d < p.NumDimensions(); d++ {
			c := p.Coordinate(d)
			if bounds[d].hasLow && c < bounds[d].low {
				return false
			}
			if bounds[d].hasHigh && c > bounds[d].high {
				return false
			}
		}
		return true
	}
}

// CanDeleteWhere bounds the prefix at the DIMENSIONS PREFIX — the columns the
// R-trees are actually rooted under (insertEntry splits the entry at
// PrefixSize and keys the tree by exactly that much).
//
// The inherited bound is not enough, and Java has this same override for the
// same reason (MultidimensionalIndexMaintainer.canDeleteWhere:298-303, whose
// second line is `evaluated.size() <= getDimensionsKeyExpression(root)
// .getPrefixSize()`). The root may WRAP the dimensions expression —
// `KeyWithValue(Concat(Dimensions(...), value), split)` is a supported shape,
// unwrapped by extractDimensionsExpression here and by
// getDimensionsKeyExpression in Java — and the generic bound then sees only
// the KeyWithValue and answers with its SPLIT POINT. A prefix between the
// dimensions prefix and the split point would pass, name a subspace no R-tree
// is rooted at, clear nothing, and leave the deleted records' entries
// queryable.
func (m *multidimensionalIndexMaintainer) CanDeleteWhere(prefix tuple.Tuple) error {
	if err := m.StandardIndexMaintainer.CanDeleteWhere(prefix); err != nil {
		return err
	}
	dimExpr := m.getDimensionsExpression()
	if dimExpr == nil {
		// No dimensions expression means no R-tree can be located at all, so
		// there is no prefix under which its data can be found. Update refuses
		// this root shape too; refusing here keeps the delete from reporting
		// success against a structure it never addressed.
		return fmt.Errorf(
			"MULTIDIMENSIONAL index %q: root expression contains no DimensionsKeyExpression, "+
				"so the columns its R-trees are rooted under are unknown", m.index.Name)
	}
	if len(prefix) > dimExpr.PrefixSize {
		return deleteWhereBoundError(m.index, prefix, dimExpr.PrefixSize)
	}
	return nil
}

// DeleteWhere clears all R-tree data for the given prefix.
func (m *multidimensionalIndexMaintainer) DeleteWhere(prefix tuple.Tuple) error {
	// Backstop for direct callers — Java's Verify.verify inside deleteWhere
	// (:308). DeleteRecordsWhere asks CanDeleteWhere before it clears.
	if err := m.CanDeleteWhere(prefix); err != nil {
		return err
	}
	rt, err := m.rtreeFor(prefix)
	if err != nil {
		return fmt.Errorf("MULTIDIMENSIONAL index %q: %w", m.index.Name, err)
	}
	return convertJavaNumError(rt.Clear(m.tx))
}

// rtreeFor is the R-tree of one prefix: under the index subspace and, for its
// node slot index, under the node slot index subspace, both extended by the
// prefix (MultidimensionalIndexMaintainer.java:137-146, :261-269).
func (m *multidimensionalIndexMaintainer) rtreeFor(prefix tuple.Tuple) (*rtree.RTree, error) {
	rtSubspace, nsiSubspace := m.indexSubspace, m.nodeSlotIndexSubspace
	if len(prefix) > 0 {
		rtSubspace, nsiSubspace = m.indexSubspace.Sub(prefix...), m.nodeSlotIndexSubspace.Sub(prefix...)
	}
	storage := rtree.NewStorageAdapter(rtSubspace, m.rTreeConfig).WithNodeSlotIndex(nsiSubspace)
	if env := m.store.Env(); env != nil {
		storage = storage.WithRandom(env)
	}
	rt, err := rtree.NewRTree(storage, m.rTreeConfig)
	return rt, convertJavaNumError(err)
}
