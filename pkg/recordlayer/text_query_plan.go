// Portions derived from FoundationDB Record Layer (TextScan.java,
// RecordQueryTextIndexPlan.java, RecordQueryPlanWithIndex.java,
// TextScanPlanner.java, RecordQueryPlanner.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"context"
	"fmt"
	"slices"

	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// TextIndexPlan is Java's RecordQueryTextIndexPlan: a text scan of one index,
// whose records are fetched by primary key.
type TextIndexPlan struct {
	IndexName string
	TextScan  *TextScan
	Reverse   bool
}

// NewTextIndexPlan is RecordQueryTextIndexPlan(indexName, textScan, reverse)
// (RecordQueryTextIndexPlan.java:81-86).
func NewTextIndexPlan(indexName string, textScan *TextScan, reverse bool) *TextIndexPlan {
	return &TextIndexPlan{IndexName: indexName, TextScan: textScan, Reverse: reverse}
}

// ExecuteEntries applies plan direction and execute properties to the text scan
// (RecordQueryTextIndexPlan.java:90-94).
func (p *TextIndexPlan) ExecuteEntries(store *FDBRecordStore, continuation []byte, props ExecuteProperties) (RecordCursor[*IndexEntry], error) {
	return p.TextScan.Scan(store, continuation, NewScanProperties(props).WithReverse(p.Reverse))
}

// Execute fetches entries by primary key and rejects orphans, matching Java’s
// RecordQueryPlanWithIndex.executePlan with FetchIndexRecords.PRIMARY_KEY.
func (p *TextIndexPlan) Execute(store *FDBRecordStore, continuation []byte, props ExecuteProperties) (RecordCursor[*FDBIndexedRecord], error) {
	if props.ScanState == nil {
		props.ScanState = NewScanLimiterState()
	}
	entries, err := p.ExecuteEntries(store, continuation, props)
	if err != nil {
		return nil, err
	}
	return store.FetchIndexRecords(entries, IndexOrphanError, props.ScanState), nil
}

// String is the plan's explain form.
func (p *TextIndexPlan) String() string {
	dir := ""
	if p.Reverse {
		dir = " REVERSE"
	}
	return fmt.Sprintf("TextIndexScan(%s, %s%s)", p.IndexName, p.TextScan.Comparison, dir)
}

// FetchIndexRecords loads each entry’s record by primary key and charges scanState.
func (store *FDBRecordStore) FetchIndexRecords(entries RecordCursor[*IndexEntry], orphan IndexOrphanBehavior, scanState *ScanLimiterState) RecordCursor[*FDBIndexedRecord] {
	if scanState == nil {
		scanState = NewScanLimiterState()
	}
	loader := &indexRecordLoader{store: store, scanState: scanState, orphan: orphan}
	cursor := MapPipelined(entries, loader.load, store.GetPipelineSize(PipelineOperationIndexToRecord))
	if orphan == IndexOrphanSkip {
		cursor = FilterCursor(cursor, func(record *FDBIndexedRecord) bool { return record != nil })
	}
	return cursor
}

// scanTextIndex also returns the TEXT cursor for leapfrog seeks; it is nil
// when the scan cannot start and the returned cursor will fail.
func (store *FDBRecordStore) scanTextIndex(index *Index, scanRange TupleRange, continuation []byte, props ScanProperties) (RecordCursor[*IndexEntry], *textCursor) {
	tm, err := store.textIndexMaintainer(index)
	if err != nil {
		return &errorCursor[*IndexEntry]{err: err}, nil
	}
	cursor, text := tm.scanText(scanRange, continuation, props)
	if props.ExecuteProperties.Skip > 0 {
		text = nil // the skip cursor holds entries the text cursor has passed
	}
	return instrumentCursor(store.context.Timer(), EventScanIndex, cursor), text
}

// textIndexMaintainer is the readable-index check and maintainer lookup of
// FDBRecordStore.scanIndex for a BY_TEXT_TOKEN scan.
func (store *FDBRecordStore) textIndexMaintainer(index *Index) (*textIndexMaintainer, error) {
	state, err := store.readIndexState(index.Name)
	if err != nil {
		return nil, err
	}
	if !state.IsScannable() {
		return nil, &IndexNotReadableError{IndexName: index.Name, CurrentState: state}
	}
	maintainer, err := store.getIndexMaintainer(index)
	if err != nil {
		return nil, err
	}
	tm, ok := maintainer.(*textIndexMaintainer)
	if !ok {
		return nil, &RecordCoreError{Message: fmt.Sprintf("index %q (type %s) does not support BY_TEXT_TOKEN scan", index.Name, index.Type), IndexName: index.Name}
	}
	return tm, nil
}

// TextQuery supplies record types, equality values for grouping columns and a text comparison
// to the old planner’s text-index path (RecordQueryPlanner.java:1702-1734).
type TextQuery struct {
	RecordTypes []string
	GroupingKey tuple.Tuple
	Comparison  *TextComparison
	// Reverse is the query's sort direction (no sort is allowed).
	Reverse bool
	// KeepDuplicates is RecordQuery.setRemoveDuplicates(false).
	KeepDuplicates bool
}

// TextQueryPlan wraps a text scan with type filtering, strict ALL_PREFIXES rechecks
// and primary-key deduplication where required.
type TextQueryPlan struct {
	TextPlan *TextIndexPlan
	// TypeFilter, when non-empty, is RecordQueryTypeFilterPlan's record types.
	TypeFilter []string
	// StrictFilter is the RecordQueryFilterPlan of a strict all-prefixes query.
	StrictFilter bool
	// RemovesDuplicates is RecordQueryUnorderedPrimaryKeyDistinctPlan.
	RemovesDuplicates bool
}

// PlanTextQuery matches Java planText: grouping equalities AND the text comparison,
// wrapped with duplicate removal when needed (RecordQueryPlanner.java:1702-1734, 1106-1117).
func PlanTextQuery(md *RecordMetaData, index *Index, q TextQuery) (*TextQueryPlan, error) {
	if md == nil || index == nil {
		return nil, &TextQueryPlanError{Reason: "metadata and index are required"}
	}
	if canonicalIndexType(index.Type) != IndexTypeText {
		return nil, &TextQueryPlanError{IndexName: index.Name, Reason: fmt.Sprintf("index type %s is not a text index", index.Type)}
	}
	if q.Comparison == nil {
		return nil, &TextQueryPlanError{IndexName: index.Name, Reason: "no text comparison"}
	}
	// TextScanPlanner.getScanForQuery (TextScanPlanner.java:214-243): every
	// grouping column must be matched by an equality.
	var grouping tuple.Tuple
	if g, ok := index.RootExpression.(*GroupingKeyExpression); ok {
		if len(q.GroupingKey) != g.GetGroupingCount() {
			return nil, &TextQueryPlanError{IndexName: index.Name, Reason: fmt.Sprintf("%d grouping values for %d grouping columns", len(q.GroupingKey), g.GetGroupingCount())}
		}
		grouping = q.GroupingKey
	} else if len(q.GroupingKey) > 0 {
		return nil, &TextQueryPlanError{IndexName: index.Name, Reason: "index has no grouping columns"}
	}
	if !textMatchesTokenizer(q.Comparison, index) {
		return nil, &TextQueryPlanError{IndexName: index.Name, Reason: fmt.Sprintf("comparison requires tokenizer %q", q.Comparison.TokenizerName())}
	}
	if !textContainsPositionsIfNecessary(q.Comparison, index) {
		return nil, &TextQueryPlanError{IndexName: index.Name, Reason: fmt.Sprintf("%s needs position lists the index omits", q.Comparison.Type())}
	}
	scan := NewTextScan(index, grouping, q.Comparison, nil)
	plan := &TextQueryPlan{TextPlan: NewTextIndexPlan(index.Name, scan, q.Reverse)}

	// addTypeFilterIfNeeded: the index's types the query does not ask for. A
	// query without record types asks for all of them.
	queried := map[string]bool{}
	for _, name := range q.RecordTypes {
		queried[name] = true
	}
	covered := map[string]bool{}
	for _, rt := range md.RecordTypesForIndex(index) {
		covered[rt.Name] = true
	}
	requested := append([]string(nil), q.RecordTypes...)
	if len(requested) == 0 {
		for name := range md.RecordTypes() {
			requested = append(requested, name)
		}
	}
	for _, name := range requested {
		if !covered[name] {
			return nil, &TextQueryPlanError{IndexName: index.Name, Reason: fmt.Sprintf("index does not cover requested record type %q", name)}
		}
	}
	for _, rt := range md.RecordTypesForIndex(index) {
		if len(q.RecordTypes) > 0 && !queried[rt.Name] {
			plan.TypeFilter = append([]string{}, q.RecordTypes...)
			break
		}
	}
	if q.Comparison.Type() == TextContainsAllPrefixes && q.Comparison.IsStrict() {
		plan.StrictFilter = true
	}
	if scan.CreatesDuplicates() && !q.KeepDuplicates {
		common, err := textQueryCommonPrimaryKey(md, q.RecordTypes)
		if err != nil {
			return nil, err
		}
		if common == nil {
			return nil, &RecordCoreError{Message: "A common primary key is required to remove duplicates", IndexName: index.Name}
		}
		plan.RemovesDuplicates = true
	}
	return plan, nil
}

// textQueryCommonPrimaryKey returns the shared primary key of queried types (all types if unnamed),
// or nil (RecordQueryPlanner.java:1064-1092).
func textQueryCommonPrimaryKey(md *RecordMetaData, recordTypes []string) (KeyExpression, error) {
	if len(recordTypes) == 0 {
		return md.CommonPrimaryKey(), nil
	}
	var common KeyExpression
	for i, name := range recordTypes {
		rt := md.GetRecordType(name)
		if rt == nil {
			return nil, &MetaDataError{Message: fmt.Sprintf("Unknown record type %s", name)}
		}
		if i == 0 {
			common = rt.PrimaryKey
		} else if !keyExpressionEquals(common, rt.PrimaryKey) {
			return nil, nil
		}
	}
	return common, nil
}

// TextIndexLayout is what a query planner needs to know about a TEXT index.
type TextIndexLayout struct {
	// Current maintenance options; older postings can retain earlier versions.
	Tokenizer        TextTokenizer
	TokenizerVersion int
	// TextPosition is the text column's position: the grouping column count.
	TextPosition int
	// TokenizedPrimaryKey: a primary-key component is trimmed into the text
	// column, so an entry's token cannot fetch its record.
	TokenizedPrimaryKey bool
}

// DescribeTextIndex reads a TEXT index's layout from its options and key.
func DescribeTextIndex(index *Index) (TextIndexLayout, error) {
	tokenizer, err := getTextTokenizer(index)
	if err != nil {
		return TextIndexLayout{}, err
	}
	version, err := getTextTokenizerVersion(index)
	if err != nil {
		return TextIndexLayout{}, err
	}
	layout := TextIndexLayout{Tokenizer: tokenizer, TokenizerVersion: version, TextPosition: textFieldPosition(index.RootExpression)}
	layout.TokenizedPrimaryKey = slices.Contains(index.PrimaryKeyComponentPositions(), layout.TextPosition)
	return layout, nil
}

// textMatchesTokenizer is TextScanPlanner.matchesTokenizer
// (TextScanPlanner.java:73-83).
func textMatchesTokenizer(c *TextComparison, index *Index) bool {
	if c.TokenizerName() == "" {
		return true
	}
	name := index.Options[IndexOptionTextTokenizerName]
	if name == "" {
		name = DefaultTextTokenizerName
	}
	return c.TokenizerName() == name
}

// textContainsPositionsIfNecessary is
// TextScanPlanner.containsPositionsIfNecessary (TextScanPlanner.java:98-100).
func textContainsPositionsIfNecessary(c *TextComparison, index *Index) bool {
	switch c.Type() {
	case TextContainsAll, TextContainsAny, TextContainsPrefix:
		return true
	}
	return !getTextOmitPositions(index)
}

// Execute applies distinct/filter/type-filter wrappers without child skip/limit,
// then applies skip/limit to their output, as Java’s corresponding plans do.
func (p *TextQueryPlan) Execute(store *FDBRecordStore, continuation []byte, props ExecuteProperties) (RecordCursor[*FDBIndexedRecord], error) {
	wrapped := len(p.TypeFilter) > 0 || p.StrictFilter || p.RemovesDuplicates
	inner := props
	if wrapped {
		inner = props.ClearSkipAndLimit()
	}
	cursor, err := p.TextPlan.Execute(store, continuation, inner)
	if err != nil {
		return nil, err
	}
	if len(p.TypeFilter) > 0 {
		types := map[string]bool{}
		for _, name := range p.TypeFilter {
			types[name] = true
		}
		cursor = FilterCursor(cursor, func(r *FDBIndexedRecord) bool {
			return r.Record.RecordType != nil && types[r.Record.RecordType.Name]
		})
	}
	if p.StrictFilter {
		comparison := p.TextPlan.TextScan.Comparison
		index := p.TextPlan.TextScan.Index
		cursor = filterErrCursor(cursor, func(r *FDBIndexedRecord) (bool, error) {
			return recordSatisfiesText(index, comparison, r)
		})
	}
	if p.RemovesDuplicates {
		seen := map[string]bool{}
		cursor = FilterCursor(cursor, func(r *FDBIndexedRecord) bool {
			key := string(r.Record.PrimaryKey.Pack())
			if seen[key] {
				return false
			}
			seen[key] = true
			return true
		})
	}
	if wrapped {
		cursor = SkipThenLimit(cursor, props.Skip, props.ReturnedRowLimit)
	}
	return cursor, nil
}

// recordSatisfiesText rechecks the indexed field; for a fanned-out field,
// any value satisfying the comparison is enough.
func recordSatisfiesText(index *Index, c *TextComparison, r *FDBIndexedRecord) (bool, error) {
	values, err := index.RootExpression.Evaluate(r.Record, r.Record.Record)
	if err != nil {
		return false, err
	}
	pos := textFieldPosition(index.RootExpression)
	for _, v := range values {
		if pos >= len(v) {
			continue
		}
		ok, err := c.Eval(v[pos])
		if err != nil {
			return false, err
		}
		if ok != nil && *ok {
			return true, nil
		}
	}
	return false, nil
}

// errFilterCursor is FilterCursor with a predicate that can fail.
type errFilterCursor[T any] struct {
	inner      RecordCursor[T]
	predicate  func(T) (bool, error)
	lastNoNext *RecordCursorResult[T]
}

// filterErrCursor is Java's RecordCursor.filter with a predicate whose
// failure ends the cursor with that error.
func filterErrCursor[T any](inner RecordCursor[T], predicate func(T) (bool, error)) RecordCursor[T] {
	return &errFilterCursor[T]{inner: inner, predicate: predicate}
}

func (c *errFilterCursor[T]) OnNext(ctx context.Context) (RecordCursorResult[T], error) {
	if c.lastNoNext != nil {
		return *c.lastNoNext, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return RecordCursorResult[T]{}, err
		}
		result, err := c.inner.OnNext(ctx)
		if err != nil {
			return result, err
		}
		if !result.HasNext() {
			c.lastNoNext = &result
			return result, nil
		}
		ok, err := c.predicate(result.GetValue())
		if err != nil {
			return RecordCursorResult[T]{}, err
		}
		if ok {
			return result, nil
		}
	}
}

func (c *errFilterCursor[T]) Close() error   { return c.inner.Close() }
func (c *errFilterCursor[T]) IsClosed() bool { return c.inner.IsClosed() }
