// Portions derived from FoundationDB Record Layer (
// TimeWindowLeaderboardIndexMaintainer.java, FDBStoredRecord.java,
// TimeWindowRecordFunction.java, TimeWindowLeaderboardWindowUpdate.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"encoding/binary"
	"fmt"
	"math"

	"fdb.dev/internal/recordlayer/rlcollections"
	"fdb.dev/internal/recordlayer/tuplefast"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// PerformWindowUpdate executes a window update operation on the leaderboard directory.
// store is required for RebuildIndex when rebuild is triggered.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.performOperation(WindowUpdate).
func (m *timeWindowLeaderboardIndexMaintainer) PerformWindowUpdate(update *TimeWindowLeaderboardWindowUpdate, store *FDBRecordStore) error {
	rebuild := update.Rebuild == TimeWindowRebuildAlways
	changed := false

	isRebuildConditional := func() bool {
		return !rebuild && update.Rebuild == TimeWindowRebuildIfOverlappingChanged
	}

	// Java's loadDirectory() returns null when rebuild==ALWAYS, skipping the FDB read.
	// This ensures ALWAYS rebuild starts with a fresh directory (NextKey=0, no old windows).
	var dir *leaderboardDirectory
	if !rebuild {
		var err error
		dir, err = loadLeaderboardDirectory(m.tx, m.secondarySubspace)
		if err != nil {
			return err
		}
	}

	// Initialize or validate directory. Matches Java's UpdateState.setDirectory().
	if dir != nil && dir.HighScoreFirst != update.HighScoreFirst {
		if update.Rebuild == TimeWindowRebuildNever {
			return fmt.Errorf("cannot change highScoreFirst without a rebuild")
		}
		dir = nil // Force new directory + rebuild.
	}
	if dir == nil {
		dir = &leaderboardDirectory{
			HighScoreFirst: update.HighScoreFirst,
			leaderboards:   make(map[int][]*leaderboard),
			subdirectories: make(map[string]*leaderboardSubDirectory),
		}
		if isRebuildConditional() {
			rebuild = true
		}
		changed = true
	}

	dir.UpdateTimestamp = update.UpdateTimestamp

	if m.deleteExpiredLeaderboards(dir, update.DeleteBefore) {
		changed = true
	}

	earliestAddedStart, addedChanged, addedAllTime := populateLeaderboardWindows(dir, update)
	if addedChanged {
		changed = true
	}
	if addedAllTime && isRebuildConditional() {
		rebuild = true
	}

	// Check overlapping records for conditional rebuild.
	if isRebuildConditional() && earliestAddedStart != nil {
		overlapRebuild, err := m.hasOverlappingTimestamp(*earliestAddedStart)
		if err != nil {
			return err
		}
		if overlapRebuild {
			rebuild = true
		}
	}

	// Execute rebuild: delete all data, save directory, then rebuild index.
	// Matches Java's UpdateState.save(): deleteWhere → saveDirectory → store.rebuildIndex.
	if rebuild {
		if store == nil {
			return fmt.Errorf("leaderboard: rebuild requires non-nil store")
		}
		if err := m.DeleteWhere(nil); err != nil {
			return err
		}
	}
	if changed || rebuild {
		if err := saveLeaderboardDirectory(m.tx, m.secondarySubspace, dir); err != nil {
			return err
		}
	}
	if rebuild {
		if err := store.RebuildIndex(m.index); err != nil {
			return err
		}
	}

	return nil
}

func (m *timeWindowLeaderboardIndexMaintainer) deleteExpiredLeaderboards(dir *leaderboardDirectory, deleteBefore int64) bool {
	changed := false
	for _, lb := range dir.allLeaderboards() {
		if lb.Type != AllTimeLeaderboardType && deleteBefore >= lb.EndTimestamp {
			indexKey := m.indexSubspace.Pack(lb.SubspaceKey)
			if inc, err := fdb.Strinc(indexKey); err == nil {
				m.tx.ClearRange(fdb.KeyRange{Begin: fdb.Key(indexKey), End: fdb.Key(inc)})
			}
			rankKey := m.secondarySubspace.Pack(lb.SubspaceKey)
			if inc, err := fdb.Strinc(rankKey); err == nil {
				m.tx.ClearRange(fdb.KeyRange{Begin: fdb.Key(rankKey), End: fdb.Key(inc)})
			}
			dir.removeLeaderboard(lb)
			changed = true
		}
	}
	return changed
}

func populateLeaderboardWindows(dir *leaderboardDirectory, update *TimeWindowLeaderboardWindowUpdate) (*int64, bool, bool) {
	changed := false
	addedAllTime := false
	nlevels := update.NLevels
	if nlevels <= 0 {
		nlevels = rlcollections.DefaultRankedSetConfig.NLevels
	}

	// Create all-time leaderboard if requested.
	// Java also triggers conditional rebuild when adding all-time.
	if update.AllTime {
		if dir.findLeaderboard(AllTimeLeaderboardType, math.MinInt64, math.MaxInt64) == nil {
			dir.addLeaderboard(AllTimeLeaderboardType, math.MinInt64, math.MaxInt64, nlevels)
			addedAllTime = true
			changed = true
		}
	}

	// Create time windows from specs.
	var earliestAddedStart *int64
	for _, spec := range update.Specs {
		for i := 0; i < spec.Count; i++ {
			start := spec.BaseTimestamp + spec.StartIncrement*int64(i)
			end := start + spec.Duration
			if dir.findLeaderboard(spec.Type, start, end) == nil {
				dir.addLeaderboard(spec.Type, start, end, nlevels)
				changed = true
				if earliestAddedStart == nil || start < *earliestAddedStart {
					earliestAddedStart = &start
				}
			}
		}
	}
	return earliestAddedStart, changed, addedAllTime
}

func (m *timeWindowLeaderboardIndexMaintainer) hasOverlappingTimestamp(earliestAddedStart int64) (bool, error) {
	latestBytes, err := m.tx.Get(m.indexSubspace.FDBKey()).Get()
	if err != nil {
		return false, err
	}
	if latestBytes == nil {
		return false, nil
	}
	if len(latestBytes) != 8 {
		return false, fmt.Errorf("leaderboard: unexpected latestTimestamp length %d (expected 8)", len(latestBytes))
	}
	unsigned := binary.LittleEndian.Uint64(latestBytes)
	latestTimestamp := int64(unsigned) + math.MinInt64
	return latestTimestamp >= earliestAddedStart, nil
}

// LoadDirectory loads the leaderboard directory for inspection.
func (m *timeWindowLeaderboardIndexMaintainer) LoadDirectory() (*leaderboardDirectory, error) {
	return loadLeaderboardDirectory(m.tx, m.secondarySubspace)
}

// SaveSubDirectory persists a per-group highScoreFirst override.
// Matches Java's performOperation(SaveSubDirectory).
func (m *timeWindowLeaderboardIndexMaintainer) SaveSubDirectory(group tuple.Tuple, highScoreFirst bool) error {
	sub := &leaderboardSubDirectory{
		Group:          group,
		HighScoreFirst: highScoreFirst,
	}
	return saveLeaderboardSubDirectory(m.tx, m.secondarySubspace, sub)
}

// EvaluateRecordFunction evaluates a record function (rank, time_window_rank, etc.)
// for a specific record within the leaderboard.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.evaluateRecordFunction().
func (m *timeWindowLeaderboardIndexMaintainer) EvaluateRecordFunction(
	fn *IndexRecordFunction,
	record *FDBStoredRecord[proto.Message],
) (*int64, error) {
	switch fn.Name {
	case FunctionNameRank:
		// All-time leaderboard. Matches Java's dispatch for FunctionNames.RANK.
		rank, _, err := m.timeWindowRankAndEntry(record, AllTimeLeaderboardType, 0)
		return rank, err
	case FunctionNameTimeWindowRank:
		// Per-window rank. Matches Java's cast to TimeWindowRecordFunction<Long>.
		if fn.TimeWindow == nil {
			return nil, fmt.Errorf("leaderboard index %q: %q requires TimeWindow", m.index.Name, fn.Name)
		}
		rank, _, err := m.timeWindowRankAndEntry(record, fn.TimeWindow.LeaderboardType, fn.TimeWindow.LeaderboardTimestamp)
		return rank, err
	case FunctionNameTimeWindowRankAndEntry:
		// Per-window rank + entry. Matches Java's cast to TimeWindowRecordFunction<Tuple>.
		if fn.TimeWindow == nil {
			return nil, fmt.Errorf("leaderboard index %q: %q requires TimeWindow", m.index.Name, fn.Name)
		}
		_, _, err := m.timeWindowRankAndEntry(record, fn.TimeWindow.LeaderboardType, fn.TimeWindow.LeaderboardTimestamp)
		// Note: the Tuple return (rank + entry) requires a different return type.
		// The store-level API returns *int64. For TIME_WINDOW_RANK_AND_ENTRY,
		// callers should use EvaluateTimeWindowRankAndEntry directly.
		return nil, err
	default:
		return nil, fmt.Errorf("leaderboard index %q: unsupported record function %q", m.index.Name, fn.Name)
	}
}

// EvaluateTimeWindowRankAndEntry returns both rank and entry tuple for a record.
// Returns Tuple{rank, entryElement0, entryElement1, ...} matching Java's
// Tuple.from(rank).addAll(entry).
// Matches Java's evaluateRecordFunction for TIME_WINDOW_RANK_AND_ENTRY.
func (m *timeWindowLeaderboardIndexMaintainer) EvaluateTimeWindowRankAndEntry(
	record *FDBStoredRecord[proto.Message],
	leaderboardType int,
	leaderboardTimestamp int64,
) (tuple.Tuple, error) {
	rank, entry, err := m.timeWindowRankAndEntry(record, leaderboardType, leaderboardTimestamp)
	if err != nil {
		return nil, err
	}
	if rank == nil {
		return nil, nil
	}
	result := make(tuple.Tuple, 0, 1+len(entry))
	result = append(result, *rank)
	result = append(result, entry...)
	return result, nil
}

// timeWindowRankAndEntry computes the rank and entry of a record's score within a
// specific time window. Returns (rank, entry, err) where entry is the un-negated
// score key (for highScoreFirst, the original non-negated score).
// Matches Java's TimeWindowLeaderboardIndexMaintainer.timeWindowRankAndEntry().
func (m *timeWindowLeaderboardIndexMaintainer) timeWindowRankAndEntry(
	record *FDBStoredRecord[proto.Message],
	leaderboardType int,
	leaderboardTimestamp int64,
) (*int64, tuple.Tuple, error) {
	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return nil, nil, err
	}
	if dir == nil {
		return nil, nil, nil
	}

	lb := dir.oldestLeaderboardMatching(leaderboardType, leaderboardTimestamp)
	if lb == nil {
		return nil, nil, nil
	}

	entries, err := m.evaluateIndex(record)
	if err != nil {
		return nil, nil, err
	}
	if len(entries) == 0 {
		return nil, nil, nil
	}

	groupPrefixSize := m.getGroupingCount()

	grouped, _, err := m.groupOrderedScoreIndexKeys(dir, entries, groupPrefixSize)
	if err != nil {
		return nil, nil, err
	}
	if len(grouped) == 0 {
		return nil, nil, nil
	}
	if len(grouped) > 1 {
		return nil, nil, fmt.Errorf("record has more than one group of scores")
	}

	gs := grouped[0]
	bestScore := m.bestContainedScore(lb, gs.scores)
	if bestScore == nil {
		return nil, nil, nil
	}

	leaderboardGroupKey := make(tuple.Tuple, 0, len(lb.SubspaceKey)+len(gs.groupKey))
	leaderboardGroupKey = append(leaderboardGroupKey, lb.SubspaceKey...)
	leaderboardGroupKey = append(leaderboardGroupKey, gs.groupKey...)

	config := m.rankedSetConfig
	if lb.NLevels > 0 {
		config.NLevels = lb.NLevels
	}
	rankSubspace := m.secondarySubspace.Sub(leaderboardGroupKey...)
	rankedSet := rlcollections.NewRankedSet(rankSubspace, config)
	rankedSet.PreloadForLookup(m.tx.Snapshot())

	// Rank lookup uses the negated scoreKey (as stored in the ranked set).
	scoreBytes := bestScore.scoreKey.Pack()
	rank, err := rankedSet.Rank(m.tx, scoreBytes, true)
	if err != nil {
		return nil, nil, err
	}

	// Entry returned to caller is UN-negated. Matches Java's:
	//   entry = highScoreFirst ? negateScoreForHighScoreFirst(indexKey.scoreKey, 0) : indexKey.scoreKey
	highScoreFirst, err := m.isHighScoreFirst(dir, gs.groupKey)
	if err != nil {
		return nil, nil, err
	}
	entry := bestScore.scoreKey
	if highScoreFirst {
		entry, err = negateScore(bestScore.scoreKey, 0)
		if err != nil {
			return nil, nil, err
		}
	}

	return rank, entry, nil
}

// TrimScores returns the subset of scores that would be indexed by any active
// leaderboard window. Scores that are never the "best" for any window are dropped.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.trimScores().
func (m *timeWindowLeaderboardIndexMaintainer) TrimScores(scores []tuple.Tuple, includesGroup bool) ([]tuple.Tuple, error) {
	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return nil, err
	}
	if dir == nil {
		return scores, nil // No directory = nothing to trim against.
	}

	// Convert score tuples to indexEntry format.
	entries := make([]EvaluatedIndexEntry, len(scores))
	for i, s := range scores {
		entries[i] = EvaluatedIndexEntry{key: s}
	}

	groupPrefixSize := 0
	if includesGroup {
		groupPrefixSize = m.getGroupingCount()
	}

	grouped, _, err := m.groupOrderedScoreIndexKeys(dir, entries, groupPrefixSize)
	if err != nil {
		return nil, err
	}

	// For each leaderboard x group, find the best contained score.
	// Use a set (map) to deduplicate.
	trimmedSet := make(map[string]tuple.Tuple)
	for _, lb := range dir.allLeaderboards() {
		for _, gs := range grouped {
			best := m.bestContainedScore(lb, gs.scores)
			if best != nil {
				key := string(best.entry.key.Pack())
				trimmedSet[key] = best.entry.key
			}
		}
	}

	result := make([]tuple.Tuple, 0, len(trimmedSet))
	for _, t := range trimmedSet {
		result = append(result, t)
	}
	return result, nil
}

// Aggregate function name constants for TIME_WINDOW_LEADERBOARD.
const (
	FunctionNameTimeWindowCount                = "time_window_count"
	FunctionNameScoreForTimeWindowRank         = "score_for_time_window_rank"
	FunctionNameScoreForTimeWindowRankElseSkip = "score_for_time_window_rank_else_skip"
	FunctionNameTimeWindowRankForScore         = "time_window_rank_for_score"
)

// CanEvaluateTimeWindowAggregate checks if this maintainer supports a given aggregate function.
func (m *timeWindowLeaderboardIndexMaintainer) CanEvaluateTimeWindowAggregate(fn *IndexAggregateFunction) bool {
	switch fn.Name {
	case FunctionNameTimeWindowCount,
		FunctionNameScoreForTimeWindowRank,
		FunctionNameScoreForTimeWindowRankElseSkip,
		FunctionNameTimeWindowRankForScore:
		return keyExpressionEquals(m.index.RootExpression, fn.Operand)
	default:
		return false
	}
}

// EvaluateTimeWindowAggregate evaluates an aggregate function within a time window.
// The range tuple format is: (type, timestamp, groupKey..., values...).
// Matches Java's TimeWindowLeaderboardIndexMaintainer.evaluateAggregateFunction().
func (m *timeWindowLeaderboardIndexMaintainer) EvaluateTimeWindowAggregate(
	fn *IndexAggregateFunction,
	rangeTuple tuple.Tuple,
) (tuple.Tuple, error) {
	if len(rangeTuple) < 2 {
		return nil, fmt.Errorf("time window aggregate range must have at least (type, timestamp)")
	}

	leaderboardType, ok := asInt64(rangeTuple[0])
	if !ok {
		return nil, fmt.Errorf("time window aggregate: type must be int64, got %T", rangeTuple[0])
	}
	leaderboardTimestamp, ok := asInt64(rangeTuple[1])
	if !ok {
		return nil, fmt.Errorf("time window aggregate: timestamp must be int64, got %T", rangeTuple[1])
	}
	groupingCount := m.getGroupingCount()
	var groupKey tuple.Tuple
	var values tuple.Tuple
	if groupingCount > 0 && len(rangeTuple) > 2+groupingCount {
		groupKey = tuple.Tuple(rangeTuple[2 : 2+groupingCount])
		values = tuple.Tuple(rangeTuple[2+groupingCount:])
	} else if len(rangeTuple) > 2 {
		values = tuple.Tuple(rangeTuple[2:])
	}

	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return nil, err
	}
	if dir == nil {
		return nil, fmt.Errorf("no leaderboard directory")
	}

	lb := dir.oldestLeaderboardMatching(int(leaderboardType), leaderboardTimestamp)
	if lb == nil {
		return nil, fmt.Errorf("no leaderboard matching type=%d timestamp=%d", leaderboardType, leaderboardTimestamp)
	}

	rankedSet := m.openAggregateRankedSet(lb, groupKey)

	switch fn.Name {
	case FunctionNameTimeWindowCount:
		size, err := rankedSet.Size(m.tx)
		if err != nil {
			return nil, err
		}
		return tuple.Tuple{size}, nil

	case FunctionNameScoreForTimeWindowRank, FunctionNameScoreForTimeWindowRankElseSkip:
		return m.evalScoreForTimeWindowRank(dir, groupKey, rankedSet, values, fn.Name == FunctionNameScoreForTimeWindowRankElseSkip)

	case FunctionNameTimeWindowRankForScore:
		return m.evalTimeWindowRankForScore(dir, groupKey, rankedSet, values)

	default:
		return nil, fmt.Errorf("unsupported aggregate function %q", fn.Name)
	}
}

func (m *timeWindowLeaderboardIndexMaintainer) openAggregateRankedSet(lb *leaderboard, groupKey tuple.Tuple) *rlcollections.RankedSet {
	leaderboardGroupKey := make(tuple.Tuple, 0, len(lb.SubspaceKey)+len(groupKey))
	leaderboardGroupKey = append(leaderboardGroupKey, lb.SubspaceKey...)
	leaderboardGroupKey = append(leaderboardGroupKey, groupKey...)

	config := m.rankedSetConfig
	if lb.NLevels > 0 {
		config.NLevels = lb.NLevels
	}
	rankSubspace := m.secondarySubspace.Sub(leaderboardGroupKey...)
	rs := rlcollections.NewRankedSet(rankSubspace, config)
	rs.PreloadForLookup(m.tx.Snapshot())
	return rs
}

func (m *timeWindowLeaderboardIndexMaintainer) evalScoreForTimeWindowRank(
	dir *leaderboardDirectory,
	groupKey tuple.Tuple,
	rankedSet *rlcollections.RankedSet,
	values tuple.Tuple,
	skipOutOfRange bool,
) (tuple.Tuple, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("score_for_time_window_rank requires rank value")
	}
	// Java's (Number) cast and scoreForRank, as for SCORE_FOR_RANK: a null rank answers null.
	rank, err := javaRank(values[0])
	if err != nil || rank == nil {
		return nil, err
	}
	rankVal := *rank
	scoreBytes, err := rankedSet.GetNth(m.tx, rankVal)
	if err != nil {
		return nil, err
	}
	if scoreBytes == nil {
		if skipOutOfRange {
			return nil, nil // Skip sentinel
		}
		return nil, fmt.Errorf("rank %d out of range", rankVal)
	}
	score, err := tuplefast.Unpack(scoreBytes)
	if err != nil {
		return nil, err
	}
	// Un-negate if highScoreFirst.
	highScoreFirst, err := m.isHighScoreFirst(dir, groupKey)
	if err != nil {
		return nil, err
	}
	if highScoreFirst {
		score, err = negateScore(score, 0)
		if err != nil {
			return nil, err
		}
	}
	return score, nil
}

func (m *timeWindowLeaderboardIndexMaintainer) evalTimeWindowRankForScore(
	dir *leaderboardDirectory,
	groupKey tuple.Tuple,
	rankedSet *rlcollections.RankedSet,
	values tuple.Tuple,
) (tuple.Tuple, error) {
	// If highScoreFirst, negate the score values before ranking.
	highScoreFirst, err := m.isHighScoreFirst(dir, groupKey)
	if err != nil {
		return nil, err
	}
	scoreValues := values
	if highScoreFirst {
		scoreValues, err = negateScore(values, 0)
		if err != nil {
			return nil, err
		}
	}
	scoreBytes := scoreValues.Pack()
	rank, err := rankedSet.Rank(m.tx, scoreBytes, false)
	if err != nil {
		return nil, err
	}
	if rank == nil {
		return nil, nil
	}
	return tuple.Tuple{*rank}, nil
}
