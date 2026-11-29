// Portions derived from FoundationDB Record Layer (TextScan.java,
// RecordQueryTextIndexPlan.java, RecordQueryPlanWithIndex.java,
// TextScanPlanner.java, RecordQueryPlanner.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"container/heap"
	"fmt"
	"math"

	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// TextScan combines TEXT token scans for a comparison, matching Java TextScan.
// GroupingKey is an equality prefix; Suffix bounds columns after the text field (nil means absent).
type TextScan struct {
	Index       *Index
	GroupingKey tuple.Tuple
	Comparison  *TextComparison
	Suffix      *TupleRange
}

// NewTextScan is TextScan(index, groupingComparisons, textComparison,
// suffixComparisons) (TextScan.java:99-107) over evaluated comparisons.
func NewTextScan(index *Index, groupingKey tuple.Tuple, comparison *TextComparison, suffix *TupleRange) *TextScan {
	return &TextScan{Index: index, GroupingKey: groupingKey, Comparison: comparison, Suffix: suffix}
}

// String is TextScan.toString (TextScan.java:525-527).
func (s *TextScan) String() string {
	suffix := "null"
	if s.Suffix != nil {
		suffix = fmt.Sprint(*s.Suffix)
	}
	grouping := "null"
	if s.GroupingKey != nil {
		grouping = fmt.Sprint(s.GroupingKey)
	}
	return fmt.Sprintf("TextScan(%s %s, %s, %s)", s.Index.Name, grouping, s.Comparison, suffix)
}

// CreatesDuplicates detects repeated records from matching prefix tokens
// or fanned-out values (TextScan.java:467-472).
func (s *TextScan) CreatesDuplicates() bool {
	return !s.Comparison.Type().IsEquality() || createsDuplicatesRec(s.Index.RootExpression, true)
}

// tokenList uses supplied tokens or QUERY-mode tokenization at the index’s tokenizer version
// (TextScan.java:111-128).
func (s *TextScan) tokenList(removeStopWords bool) ([]string, error) {
	var tokens []string
	switch comparand := s.Comparison.Comparand().(type) {
	case []string:
		tokens = comparand
	case string:
		tokenizer, err := getTextTokenizer(s.Index)
		if err != nil {
			return nil, err
		}
		version, err := getTextTokenizerVersion(s.Index)
		if err != nil {
			return nil, err
		}
		if tokens, err = tokenizer.TokenizeToList(comparand, version, TokenizerModeQuery); err != nil {
			return nil, TranslateTextCmpError(err)
		}
	default:
		return nil, &RecordCoreError{Message: fmt.Sprintf("Comparand for text query of incompatible type: %T", comparand), IndexName: s.Index.Name}
	}
	if removeStopWords {
		kept := tokens[:0:0]
		for _, t := range tokens {
			if t != "" {
				kept = append(kept, t)
			}
		}
		tokens = kept
	}
	return tokens, nil
}

// suffixComparisonKey identifies a record by all columns after the group and token
// (TextScan.java:142-148).
func suffixComparisonKey(firstEntries int) ComparisonKeyFunc[*IndexEntry] {
	return func(e *IndexEntry) (tuple.Tuple, error) {
		if firstEntries > len(e.Key) {
			return nil, &RecordCoreError{Message: fmt.Sprintf("text index entry key %v is shorter than its %d prefix columns", e.Key, firstEntries)}
		}
		return e.Key[firstEntries:], nil
	}
}

// Scan returns matching index entries; multi-token scans resume from the combining
// merge cursor’s Java-compatible continuation (TextScan.java:160-169).
//
// ALL, PHRASE and ALL_WITHIN intersections seek within loaded bunches or reopen only when needed.
// See DIVERGENCES.md, "TEXT intersections seek"; scan limiters and timers report read costs.
func (s *TextScan) Scan(store *FDBRecordStore, continuation []byte, props ScanProperties) (RecordCursor[*IndexEntry], error) {
	if props.ExecuteProperties.ScanState == nil {
		// Every token scan charges one budget, as Java's children share ExecuteState.
		props.ExecuteProperties.ScanState = NewScanLimiterState()
	}
	tokens, err := s.tokenList(true)
	if err != nil {
		return nil, err
	}
	return s.scan(store, s.GroupingKey, s.Suffix, tokens, continuation, props)
}

// scan is TextScan.scan(store, context, prefix, suffix, index, tokenList,
// continuation, scanProperties) (TextScan.java:173-262).
func (s *TextScan) scan(store *FDBRecordStore, prefix tuple.Tuple, suffix *TupleRange, tokens []string, continuation []byte, props ScanProperties) (RecordCursor[*IndexEntry], error) {
	if len(tokens) == 0 {
		return Empty[*IndexEntry](), nil
	}
	prefixEntries := 1 + len(prefix)
	keyFunc := suffixComparisonKey(prefixEntries)
	exec := props.ExecuteProperties
	skipLimit := func(c RecordCursor[*IndexEntry]) RecordCursor[*IndexEntry] {
		return LimitRowsCursor(SkipCursor(c, exec.Skip), exec.ReturnedRowLimit)
	}
	typ := s.Comparison.Type()

	switch {
	case typ == TextContainsPrefix || (len(tokens) == 1 && (typ == TextContainsAllPrefixes || typ == TextContainsAnyPrefix)):
		if len(tokens) != 1 {
			return nil, &RecordCoreError{Message: fmt.Sprintf("text prefix comparison included %d comparands instead of one", len(tokens)), IndexName: s.Index.Name}
		}
		fn, err := s.scanTokenPrefix(store, tokens[0], prefix, suffix, props)
		if err != nil {
			return nil, err
		}
		return fn(continuation), nil
	case len(tokens) == 1:
		// Intersection and union need two children, so every other single-token
		// comparison is this one range scan.
		return s.scanToken(store, tokens[0], prefix, suffix, props).cursor(continuation), nil
	case typ == TextContainsAll:
		child := props.WithExecuteProperties(exec.ClearSkipAndLimit())
		children, err := s.intersectionChildren(store, tokens, prefix, suffix, child, prefixEntries, continuation)
		if err != nil {
			return nil, err
		}
		return skipLimit(intersectionSeeking(children.cursors, children.seekers, keyFunc, props.IsReverse(), children.resume)), nil
	case typ == TextContainsAllPrefixes:
		child := props.WithExecuteProperties(exec.ClearSkipAndLimit())
		fns := make([]CursorFunction[*IndexEntry], len(tokens))
		for i, token := range tokens {
			fn, err := s.scanTokenPrefix(store, token, prefix, suffix, child)
			if err != nil {
				return nil, err
			}
			fns[i] = fn
		}
		cursor, err := ProbableIntersection(keyFunc, fns, s.Comparison.ExpectedRecords(), s.Comparison.FalsePositivePercentage(), continuation)
		if err != nil {
			return nil, err
		}
		return skipLimit(cursor), nil
	case typ == TextContainsAny:
		// The children keep a row limit raised by the skip, which the union
		// applies again (TextScan.java:220-229).
		child := props.WithExecuteProperties(exec.ClearSkipAndAdjustLimit())
		fns := make([]CursorFunction[*IndexEntry], len(tokens))
		for i, token := range tokens {
			fns[i] = s.scanToken(store, token, prefix, suffix, child).cursor
		}
		cursor, err := Union(keyFunc, props.IsReverse(), fns, continuation)
		if err != nil {
			return nil, err
		}
		return skipLimit(cursor), nil
	case typ == TextContainsAnyPrefix:
		child := props.WithExecuteProperties(exec.ClearSkipAndAdjustLimit())
		fns := make([]CursorFunction[*IndexEntry], len(tokens))
		for i, token := range tokens {
			fn, err := s.scanTokenPrefix(store, token, prefix, suffix, child)
			if err != nil {
				return nil, err
			}
			fns[i] = fn
		}
		cursor, err := UnorderedUnion(fns, continuation)
		if err != nil {
			return nil, err
		}
		return skipLimit(cursor), nil
	}

	// TEXT_CONTAINS_ALL_WITHIN and TEXT_CONTAINS_PHRASE intersect every token
	// scan and filter the matches on their position lists.
	var predicate func([]*IndexEntry) (bool, error)
	switch typ {
	case TextContainsAllWithin:
		maxDistance := s.Comparison.MaxDistance()
		predicate = func(entries []*IndexEntry) (bool, error) { return entriesContainAllWithin(entries, maxDistance) }
	case TextContainsPhrase:
		withStopWords, err := s.tokenList(false)
		if err != nil {
			return nil, err
		}
		predicate = func(entries []*IndexEntry) (bool, error) { return entriesContainPhrase(entries, withStopWords) }
	default:
		return nil, &RecordCoreError{Message: fmt.Sprintf("unsupported comparison type for text query: %s", typ), IndexName: s.Index.Name}
	}
	child := props.WithExecuteProperties(exec.ClearSkipAndLimit())
	children, err := s.intersectionChildren(store, tokens, prefix, suffix, child, prefixEntries, continuation)
	if err != nil {
		return nil, err
	}
	multi := intersectionMultiSeeking(children.cursors, children.seekers, keyFunc, props.IsReverse(), children.resume)
	return skipLimit(firstOfMatches(filterErrCursor(multi, predicate))), nil
}

// firstOfMatches is the .map(indexEntries -> indexEntries.get(0)) of
// TextScan.java:258.
func firstOfMatches(c RecordCursor[[]*IndexEntry]) RecordCursor[*IndexEntry] {
	return MapCursor(c, func(entries []*IndexEntry) *IndexEntry { return entries[0] })
}

// textIntersectionChildren are the token scans of an intersection.
type textIntersectionChildren struct {
	cursors []RecordCursor[*IndexEntry]
	seekers []childSeeker
	resume  []IntersectionChildResume
}

// intersectionChildren restores one token scan per Java intersection child continuation (END is empty).
// A child can seek when its comparison key is its entire key within the token map.
func (s *TextScan) intersectionChildren(store *FDBRecordStore, tokens []string, prefix tuple.Tuple, suffix *TupleRange, props ScanProperties, prefixEntries int, continuation []byte) (*textIntersectionChildren, error) {
	if len(tokens) < 2 {
		return nil, &RecordCoreArgumentError{Message: fmt.Sprintf("not enough child cursors provided to IntersectionCursor: %d", len(tokens))}
	}
	resume, err := DecodeIntersectionContinuation(continuation, len(tokens))
	if err != nil {
		return nil, &RecordCoreError{Message: "invalid continuation", Cause: err}
	}
	canSeek := prefixEntries == textFieldPosition(s.Index.RootExpression)+1
	cursors := make([]RecordCursor[*IndexEntry], len(tokens))
	seekers := make([]childSeeker, len(tokens))
	for i, token := range tokens {
		r := resume[i]
		if r.Started && len(r.Continuation) == 0 {
			cursors[i] = Empty[*IndexEntry]()
			continue
		}
		var childCont []byte
		if r.Started {
			childCont = r.Continuation
		}
		scan := s.scanToken(store, token, prefix, suffix, props)
		cursor, text := scan.open(childCont)
		cursors[i] = cursor
		if canSeek && text != nil {
			seekers[i] = text.seekTo
		}
	}
	return &textIntersectionChildren{cursors: cursors, seekers: seekers, resume: resume}, nil
}

// tokenScan reads one token under the grouping prefix and optional suffix bounds
// (TextScan.java:442-457).
type tokenScan struct {
	store     *FDBRecordStore
	index     *Index
	scanRange TupleRange
	props     ScanProperties
}

func (s *TextScan) scanToken(store *FDBRecordStore, token string, prefix tuple.Tuple, suffix *TupleRange, props ScanProperties) tokenScan {
	var scanRange TupleRange
	if suffix != nil {
		scanRange = suffix.Prepend(tuple.Tuple{token})
	} else {
		scanRange = TupleRangeAllOf(tuple.Tuple{token})
	}
	if prefix != nil {
		scanRange = scanRange.Prepend(prefix)
	}
	return tokenScan{store: store, index: s.Index, scanRange: scanRange, props: props}
}

func (t tokenScan) cursor(continuation []byte) RecordCursor[*IndexEntry] {
	c, _ := t.open(continuation)
	return c
}

func (t tokenScan) open(continuation []byte) (RecordCursor[*IndexEntry], *textCursor) {
	return t.store.scanTextIndex(t.index, t.scanRange, continuation, t.props)
}

// scanTokenPrefix scans matching tokens; suffix bounds are refused as a second inequality
// (TextScan.java:426-440).
func (s *TextScan) scanTokenPrefix(store *FDBRecordStore, token string, prefix tuple.Tuple, suffix *TupleRange, props ScanProperties) (CursorFunction[*IndexEntry], error) {
	if suffix != nil {
		return nil, &RecordCoreError{Message: "text prefix comparison included inequality scan comparison", IndexName: s.Index.Name}
	}
	scanRange := TupleRangePrefixString(token)
	if prefix != nil {
		scanRange = scanRange.Prepend(prefix)
	}
	t := tokenScan{store: store, index: s.Index, scanRange: scanRange, props: props}
	return t.cursor, nil
}

// positionList is one entry of TextScan.getPositionsLists (TextScan.java:
// 264-272): the entry value's first element.
func positionList(e *IndexEntry) ([]int64, error) {
	if len(e.Value) == 0 {
		return nil, &RecordCoreError{Message: fmt.Sprintf("text index entry %v has no position list", e.Key)}
	}
	list, ok := e.Value[0].(tuple.Tuple)
	if !ok {
		return nil, &ClassCastError{Message: fmt.Sprintf("text index entry position list is %T, not a list", e.Value[0])}
	}
	out := make([]int64, len(list))
	for i, v := range list {
		n, ok := v.(int64)
		if !ok {
			return nil, &ClassCastError{Message: fmt.Sprintf("text index entry position is %T, not an integer", v)}
		}
		out[i] = n
	}
	return out, nil
}

func positionLists(entries []*IndexEntry) ([][]int64, error) {
	lists := make([][]int64, len(entries))
	for i, e := range entries {
		l, err := positionList(e)
		if err != nil {
			return nil, err
		}
		lists[i] = l
	}
	return lists, nil
}

// positionHeap is the min-queue of TextScan.entriesContainAllWithin.
type positionHead struct {
	value int64
	rest  []int64
}
type positionHeap []positionHead

func (h positionHeap) Len() int           { return len(h) }
func (h positionHeap) Less(i, j int) bool { return h[i].value < h[j].value }
func (h positionHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *positionHeap) Push(x any)        { *h = append(*h, x.(positionHead)) }
func (h *positionHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// entriesContainAllWithin requires every token in one maxDistance window;
// tokens without position lists count as close (TextScan.java:274-322).
func entriesContainAllWithin(entries []*IndexEntry, maxDistance int) (bool, error) {
	if len(entries) == 0 {
		return false, nil
	}
	lists, err := positionLists(entries)
	if err != nil {
		return false, err
	}
	nonEmpty := lists[:0:0]
	for _, l := range lists {
		if len(l) > 0 {
			nonEmpty = append(nonEmpty, l)
		}
	}
	if len(nonEmpty) == 0 {
		return true, nil
	}
	h := make(positionHeap, 0, len(nonEmpty))
	max := int64(math.MinInt32)
	for _, l := range nonEmpty {
		if l[0] > max {
			max = l[0]
		}
		h = append(h, positionHead{value: l[0], rest: l[1:]})
	}
	heap.Init(&h)
	for {
		minElem := heap.Pop(&h).(positionHead)
		if max-minElem.value <= int64(maxDistance) {
			return true, nil
		}
		if len(minElem.rest) == 0 {
			return false, nil
		}
		next := minElem.rest[0]
		if next > max {
			max = next
		}
		heap.Push(&h, positionHead{value: next, rest: minElem.rest[1:]})
	}
}

// positionListsAndDeltas widens expected token gaps for stop words and missing positions
// (TextScan.java:324-359).
func positionListsAndDeltas(entries []*IndexEntry, tokensWithStopWords []string) ([][]int64, []int64, error) {
	lists, err := positionLists(entries)
	if err != nil {
		return nil, nil, err
	}
	hasStopOrEmpty := false
	for _, t := range tokensWithStopWords {
		if t == "" {
			hasStopOrEmpty = true
		}
	}
	for _, l := range lists {
		if len(l) == 0 {
			hasStopOrEmpty = true
		}
	}
	var deltas []int64
	if !hasStopOrEmpty {
		for range lists {
			deltas = append(deltas, 1)
		}
		return lists, deltas, nil
	}
	var kept [][]int64
	next := 0
	current := int64(1)
	for _, t := range tokensWithStopWords {
		if t == "" {
			current++
			continue
		}
		if next >= len(lists) {
			return nil, nil, &RecordCoreError{Message: "phrase has more tokens than intersected entries"}
		}
		l := lists[next]
		next++
		if len(l) == 0 {
			current++
		} else {
			kept = append(kept, l)
			deltas = append(deltas, current)
			current = 1
		}
	}
	return kept, deltas, nil
}

// entriesContainPhrase is TextScan.entriesContainPhrase (TextScan.java:
// 361-424): one position per token at the expected offsets.
func entriesContainPhrase(entries []*IndexEntry, tokensWithStopWords []string) (bool, error) {
	if len(entries) == 0 {
		return false, nil
	}
	lists, deltas, err := positionListsAndDeltas(entries, tokensWithStopWords)
	if err != nil {
		return false, err
	}
	if len(lists) == 0 {
		return true, nil
	}
	current := make([]int64, len(lists))
	next := make([]int, len(lists)) // index of the next unread position
	for i, l := range lists {
		current[i] = l[0]
		next[i] = 1
	}
	for {
		expected := current[0]
		allMatched := true
		for i := 1; i < len(current); i++ {
			expected += deltas[i]
			value := current[i]
			for value < expected && next[i] < len(lists[i]) {
				value = lists[i][next[i]]
				next[i]++
			}
			if value < expected {
				return false, nil
			}
			current[i] = value
			if value > expected {
				allMatched = false
				break
			}
		}
		if allMatched {
			return true, nil
		}
		if next[0] >= len(lists[0]) {
			return false, nil
		}
		current[0] = lists[0][next[0]]
		next[0]++
	}
}
