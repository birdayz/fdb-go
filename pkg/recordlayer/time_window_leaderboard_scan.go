// Portions derived from FoundationDB Record Layer (
// TimeWindowLeaderboardIndexMaintainer.java, FDBStoredRecord.java,
// TimeWindowRecordFunction.java, TimeWindowLeaderboardWindowUpdate.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"fmt"

	"fdb.dev/internal/recordlayer/rlcollections"
	"fdb.dev/internal/recordlayer/tuplefast"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

// scanWithTimeWindow is the core scan implementation.
func (m *timeWindowLeaderboardIndexMaintainer) scanWithTimeWindow(
	leaderboardType int,
	leaderboardTimestamp int64,
	scanRange TupleRange,
	isRankScan bool,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return &errorCursor[*IndexEntry]{err: err}
	}
	if dir == nil {
		return Empty[*IndexEntry]()
	}

	lb := dir.oldestLeaderboardMatching(leaderboardType, leaderboardTimestamp)
	if lb == nil {
		return Empty[*IndexEntry]()
	}

	scoreRange := scanRange
	if isRankScan {
		// Convert rank range to score range.
		converted, err := m.rankRangeToScoreRange(lb, scanRange)
		if err != nil {
			return &errorCursor[*IndexEntry]{err: err}
		}
		if converted == nil {
			return Empty[*IndexEntry]()
		}
		scoreRange = *converted
	}

	// Determine highScoreFirst.
	// Java checks both low and high group tuples and only resolves per-group
	// highScoreFirst when both are non-nil and equal. Otherwise falls back to
	// directory default. For BY_RANK scans, highScoreFirst is always false.
	highScoreFirst := false
	groupPrefixSize := m.getGroupingCount()
	if !isRankScan {
		highScoreFirst = dir.HighScoreFirst
		var lowGroup, highGroup tuple.Tuple
		if scoreRange.Low != nil && len(scoreRange.Low) > groupPrefixSize {
			lowGroup = tuple.Tuple(scoreRange.Low[:groupPrefixSize])
		}
		if scoreRange.High != nil && len(scoreRange.High) > groupPrefixSize {
			highGroup = tuple.Tuple(scoreRange.High[:groupPrefixSize])
		}
		if lowGroup != nil && highGroup != nil && tuplesEqual(lowGroup, highGroup) {
			hsf, err := m.isHighScoreFirst(dir, lowGroup)
			if err != nil {
				return &errorCursor[*IndexEntry]{err: err}
			}
			highScoreFirst = hsf
		}
	}

	// Apply score negation and reverse for highScoreFirst.
	actualRange := scoreRange
	actualProps := scanProperties
	if highScoreFirst && !isRankScan {
		var err error
		actualRange, err = negateScoreRange(scoreRange, groupPrefixSize)
		if err != nil {
			return &errorCursor[*IndexEntry]{err: err}
		}
		actualProps.Reverse = !actualProps.Reverse
	}

	// Prepend leaderboard subspace key.
	leaderboardRange := prependLeaderboardKey(actualRange, lb.SubspaceKey)

	// Scan B-tree.
	rawCursor := m.StandardIndexMaintainer.Scan(leaderboardRange, continuation, actualProps)

	// Post-process: remove leaderboard key prefix and un-negate if needed.
	return MapErrCursor(rawCursor, func(entry *IndexEntry) (*IndexEntry, error) {
		return m.getIndexEntry(entry, dir, groupPrefixSize)
	})
}

// getIndexEntry post-processes a raw scan result by removing the leaderboard subspace key
// prefix and un-negating scores if highScoreFirst.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.getIndexEntry().
func (m *timeWindowLeaderboardIndexMaintainer) getIndexEntry(
	rawEntry *IndexEntry,
	dir *leaderboardDirectory,
	groupPrefixSize int,
) (*IndexEntry, error) {
	if len(rawEntry.Key) < 1 {
		return nil, fmt.Errorf("leaderboard getIndexEntry: empty key in scan result")
	}

	// Remove leaderboard subspace key (first element).
	rawKey := rawEntry.Key[1:]

	// Determine per-group highScoreFirst.
	var highScoreFirst bool
	if groupPrefixSize > 0 && len(rawKey) > groupPrefixSize {
		group := tuple.Tuple(rawKey[:groupPrefixSize])
		hsf, err := m.isHighScoreFirst(dir, group)
		if err != nil {
			return nil, err
		}
		highScoreFirst = hsf
	} else {
		highScoreFirst = dir.HighScoreFirst
	}

	key := rawKey
	if highScoreFirst {
		var err error
		key, err = negateScore(rawKey, groupPrefixSize)
		if err != nil {
			return nil, err
		}
	}

	return &IndexEntry{
		Index: rawEntry.Index,
		Key:   key,
		Value: rawEntry.Value,
	}, nil
}

// rankRangeToScoreRange converts rank endpoints to score endpoints within a specific leaderboard.
func (m *timeWindowLeaderboardIndexMaintainer) rankRangeToScoreRange(
	lb *leaderboard,
	rankRange TupleRange,
) (*TupleRange, error) {
	groupPrefixSize := m.getGroupingCount()
	prefix, leaderboardGroupKey, err := leaderboardGroupKeyForRange(lb, groupPrefixSize, rankRange)
	if err != nil {
		return nil, err
	}

	lowRank, err := extractRankValue(groupPrefixSize, rankRange.Low)
	if err != nil {
		return nil, err
	}
	highRank, err := extractRankValue(groupPrefixSize, rankRange.High)
	if err != nil {
		return nil, err
	}

	startFromBeginning := lowRank == nil || *lowRank < 0
	lowEndpoint := rankRange.LowEndpoint
	if startFromBeginning {
		lowEndpoint = EndpointTypeRangeInclusive
	}

	highEndpoint := rankRange.HighEndpoint
	if highRank != nil {
		if *highRank < 0 || (highEndpoint == EndpointTypeRangeExclusive && *highRank == 0) {
			return nil, nil
		}
	}

	if startFromBeginning && highRank == nil {
		result := TupleRangeAllOf(prefix)
		return &result, nil
	}

	rankedSet, err := m.openLeaderboardRankedSet(lb, leaderboardGroupKey)
	if err != nil {
		return nil, err
	}

	lowRankVal := int64(0)
	if !startFromBeginning {
		lowRankVal = *lowRank
	}
	lowScore, err := unpackLeaderboardRankScore(m.tx, rankedSet, lowRankVal, "unpack low score")
	if err != nil {
		return nil, err
	}
	if lowScore == nil {
		return nil, nil
	}

	var highScore tuple.Tuple
	if highRank != nil {
		highScore, err = unpackLeaderboardRankScore(m.tx, rankedSet, *highRank, "unpack high score")
		if err != nil {
			return nil, err
		}
	}

	adjustedHighEndpoint := highEndpoint
	if highScore == nil {
		if prefix != nil {
			adjustedHighEndpoint = EndpointTypeRangeInclusive
		} else {
			adjustedHighEndpoint = EndpointTypeTreeEnd
		}
	}

	scoreRange := TupleRange{
		Low:          lowScore,
		High:         highScore,
		LowEndpoint:  lowEndpoint,
		HighEndpoint: adjustedHighEndpoint,
	}
	if prefix != nil {
		scoreRange = scoreRange.Prepend(prefix)
	}
	return &scoreRange, nil
}

func leaderboardGroupKeyForRange(lb *leaderboard, groupPrefixSize int, rankRange TupleRange) (tuple.Tuple, tuple.Tuple, error) {
	if groupPrefixSize <= 0 {
		return nil, lb.SubspaceKey, nil
	}
	if rankRange.Low == nil || len(rankRange.Low) < groupPrefixSize ||
		rankRange.High == nil || len(rankRange.High) < groupPrefixSize {
		return nil, nil, fmt.Errorf("rank scan range must include group (size %d)", groupPrefixSize)
	}
	prefix := tuple.Tuple(rankRange.Low[:groupPrefixSize])
	leaderboardGroupKey := make(tuple.Tuple, 0, len(lb.SubspaceKey)+len(prefix))
	leaderboardGroupKey = append(leaderboardGroupKey, lb.SubspaceKey...)
	leaderboardGroupKey = append(leaderboardGroupKey, prefix...)
	return prefix, leaderboardGroupKey, nil
}

func (m *timeWindowLeaderboardIndexMaintainer) openLeaderboardRankedSet(lb *leaderboard, leaderboardGroupKey tuple.Tuple) (*rlcollections.RankedSet, error) {
	rankSubspace := m.secondarySubspace.Sub(leaderboardGroupKey...)
	config := m.rankedSetConfig
	if lb.NLevels > 0 {
		config.NLevels = lb.NLevels
	}
	rs := rlcollections.NewRankedSet(rankSubspace, config)
	needed, err := rs.InitNeeded(m.tx.Snapshot())
	if err != nil {
		return nil, err
	}
	if needed {
		if err := rs.Init(m.tx); err != nil {
			return nil, err
		}
	}
	rs.PreloadForLookup(m.tx.Snapshot())
	return rs, nil
}

func unpackLeaderboardRankScore(tx fdb.WritableTransaction, rs *rlcollections.RankedSet, rank int64, errPrefix string) (tuple.Tuple, error) {
	scoreBytes, err := rs.GetNth(tx, rank)
	if err != nil {
		return nil, err
	}
	if scoreBytes == nil {
		return nil, nil
	}
	score, err := tuplefast.Unpack(scoreBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", errPrefix, err)
	}
	return score, nil
}

// getGroupingCount returns the number of grouping columns in the index expression.
func (m *timeWindowLeaderboardIndexMaintainer) getGroupingCount() int {
	if g, ok := m.index.RootExpression.(*GroupingKeyExpression); ok {
		return g.GetGroupingCount()
	}
	return 0
}
