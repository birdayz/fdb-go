// Portions derived from FoundationDB Record Layer (
// TimeWindowLeaderboardIndexMaintainer.java, FDBStoredRecord.java,
// TimeWindowRecordFunction.java, TimeWindowLeaderboardWindowUpdate.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"bytes"
	"fmt"
	"sort"

	"fdb.dev/internal/recordlayer/rlcollections"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// timeWindowLeaderboardIndexMaintainer maintains a TIME_WINDOW_LEADERBOARD index.
// Like RANK, it has two subspaces:
//   - Primary (B-tree): standard VALUE index with leaderboard subspace key prepended
//   - Secondary: directory proto at root, sub-directory protos per group, ranked sets per (leaderboard, group)
//
// Matches Java's TimeWindowLeaderboardIndexMaintainer.
type timeWindowLeaderboardIndexMaintainer struct {
	StandardIndexMaintainer
	secondarySubspace subspace.Subspace
	rankedSetConfig   rlcollections.RankedSetConfig
}

func newTimeWindowLeaderboardIndexMaintainer(
	index *Index,
	indexSubspace, secondarySubspace subspace.Subspace,
	tx fdb.WritableTransaction,
	store IndexStoreContext,
) (*timeWindowLeaderboardIndexMaintainer, error) {
	// Java's maintainer constructor reads the config the same way
	// (TimeWindowLeaderboardIndexMaintainer.java:100).
	config, err := parseRankedSetConfig(index)
	if err != nil {
		return nil, err
	}
	return &timeWindowLeaderboardIndexMaintainer{
		StandardIndexMaintainer: *newStandardIndexMaintainer(index, indexSubspace, tx, store),
		secondarySubspace:       secondarySubspace,
		rankedSetConfig:         rankedSetWithEnv(config, store.Env()),
	}, nil
}

// Update handles insert/delete/update for the TIME_WINDOW_LEADERBOARD index.
// For each record, finds the best score per leaderboard and updates B-tree + RankedSet.
// Acquires write lock because the ranked set does read-modify-write on the
// skip list structure — concurrent updates cause lost updates.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.updateIndexKeys().
func (m *timeWindowLeaderboardIndexMaintainer) Update(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	lockKey := string(m.secondarySubspace.Bytes())
	m.store.AcquireWriteLock(lockKey)
	defer m.store.ReleaseWriteLock(lockKey)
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

	// commonKeys override: all or nothing.
	if oldEntries != nil && newEntries != nil {
		if indexEntriesEqual(oldEntries, newEntries) {
			return nil // completely unchanged
		}
		// ANY change → redo everything (don't remove common entries).
	}

	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return err
	}
	if dir == nil {
		return nil // no leaderboards configured
	}

	// Process old entries (remove).
	if err := m.updateLeaderboardEntries(dir, oldEntries, true); err != nil {
		return err
	}

	// Process new entries (insert).
	if err := m.updateLeaderboardEntries(dir, newEntries, false); err != nil {
		return err
	}

	return nil
}

// updateLeaderboardEntries processes insert or remove for a set of index entries
// across all leaderboards.
func (m *timeWindowLeaderboardIndexMaintainer) updateLeaderboardEntries(
	dir *leaderboardDirectory,
	entries []EvaluatedIndexEntry,
	remove bool,
) error {
	if len(entries) == 0 {
		return nil
	}

	groupPrefixSize := m.getGroupingCount()

	// Group and order scores.
	groupedScores, latestTimestamp, err := m.groupOrderedScoreIndexKeys(dir, entries, groupPrefixSize)
	if err != nil {
		return err
	}

	allLeaderboards := dir.allLeaderboards()

	// Entry value matches Java's indexEntries.get(0).getValue().
	var entryValue []byte
	if len(entries) > 0 && entries[0].value != nil {
		entryValue = entries[0].value.Pack()
	} else {
		entryValue = tuple.Tuple{}.Pack()
	}

	for _, lb := range allLeaderboards {
		for _, gs := range groupedScores {
			// Find best contained score for this leaderboard.
			bestScore := m.bestContainedScore(lb, gs.scores)
			if bestScore == nil {
				continue
			}

			leaderboardGroupKey := make(tuple.Tuple, 0, len(lb.SubspaceKey)+len(gs.groupKey))
			leaderboardGroupKey = append(leaderboardGroupKey, lb.SubspaceKey...)
			leaderboardGroupKey = append(leaderboardGroupKey, gs.groupKey...)

			// Build entry key: [leaderboardSubspaceKey, group..., score..., trimmedPK...]
			entryKey, err := indexEntryKey(m.index, tupleConcat(leaderboardGroupKey, bestScore.scoreKey), bestScore.entry.primaryKey)
			if err != nil {
				return err
			}

			// Update B-tree.
			keyBytes := m.indexSubspace.Pack(entryKey)
			if remove {
				m.tx.ClearBytes(keyBytes)
			} else {
				if err := checkKeyValueSizes(m.index, bestScore.entry.primaryKey, keyBytes, entryValue); err != nil {
					return err
				}
				m.tx.SetBytes(keyBytes, entryValue)
			}

			// Update RankedSet.
			config := m.rankedSetConfig
			if lb.NLevels > 0 {
				config.NLevels = lb.NLevels
			}
			if err := m.updateRankedSet(leaderboardGroupKey, bestScore.entry, bestScore.scoreKey, remove, config); err != nil {
				return err
			}
		}
	}

	// Track latest timestamp via atomic MAX (both insert and remove, matching Java).
	if latestTimestamp != nil {
		m.tx.Max(m.indexSubspace.FDBKey(), encodeSignedLong(*latestTimestamp))
	}

	return nil
}

// updateRankedSet adds or removes a score from the ranked set for the given leaderboard+group.
func (m *timeWindowLeaderboardIndexMaintainer) updateRankedSet(
	leaderboardGroupKey tuple.Tuple,
	entry EvaluatedIndexEntry,
	scoreKey tuple.Tuple,
	remove bool,
	config rlcollections.RankedSetConfig,
) error {
	rankSubspace := m.secondarySubspace.Sub(leaderboardGroupKey...)
	rankedSet := rlcollections.NewRankedSet(rankSubspace, config)
	score := scoreKey.Pack()

	needed, err := rankedSet.InitNeeded(m.tx.Snapshot())
	if err != nil {
		return err
	}
	if needed {
		if err := rankedSet.Init(m.tx); err != nil {
			return err
		}
	}

	if remove {
		if m.rankedSetConfig.CountDuplicates {
			if _, err := rankedSet.Remove(m.tx, score); err != nil {
				return err
			}
		} else {
			// Only remove from ranked set if no other record has this score.
			fullKey, err := indexEntryKey(m.index, tupleConcat(leaderboardGroupKey, scoreKey), nil)
			if err != nil {
				// Fall back: just remove.
				if _, err := rankedSet.Remove(m.tx, score); err != nil {
					return err
				}
				return nil
			}
			// Java's indexSubspace.range(valueKey) (RankedSetIndexHelper.updateRankedSet).
			kvs, err := m.tx.GetRange(m.indexSubspace.Sub(fullKey...), fdb.RangeOptions{Limit: 1}).GetSliceWithError()
			if err != nil {
				return err
			}
			if len(kvs) == 0 {
				if _, err := rankedSet.Remove(m.tx, score); err != nil {
					return err
				}
			}
		}
	} else {
		if _, err := rankedSet.Add(m.tx, score); err != nil {
			return err
		}
	}
	return nil
}

// groupedScores holds a group key and its ordered score entries.
type groupedScores struct {
	groupKey tuple.Tuple
	scores   []orderedScoreIndexKey
}

// groupOrderedScoreIndexKeys groups entries by their group key and orders scores.
// Returns grouped scores and the latest timestamp seen.
// Matches Java's groupOrderedScoreIndexKeys().
func (m *timeWindowLeaderboardIndexMaintainer) groupOrderedScoreIndexKeys(
	dir *leaderboardDirectory,
	entries []EvaluatedIndexEntry,
	groupPrefixSize int,
) ([]groupedScores, *int64, error) {
	grouped := make(map[string]*groupedScores)
	var latestTimestamp *int64

	for i := range entries {
		entry := entries[i]
		scoreKey := entry.key
		var groupKey tuple.Tuple

		if groupPrefixSize > 0 && groupPrefixSize <= len(scoreKey) {
			groupKey = tuple.Tuple(scoreKey[:groupPrefixSize])
			scoreKey = tuple.Tuple(scoreKey[groupPrefixSize:])
		}

		// Resolve per-group highScoreFirst.
		highScoreFirst, err := m.isHighScoreFirst(dir, groupKey)
		if err != nil {
			return nil, nil, err
		}

		if highScoreFirst {
			var err error
			scoreKey, err = negateScore(scoreKey, 0)
			if err != nil {
				return nil, nil, err
			}
		}

		// Extract timestamp (position 1 in score key).
		if len(scoreKey) > 1 {
			if ts, ok := asInt64(scoreKey[1]); ok {
				if latestTimestamp == nil || ts > *latestTimestamp {
					latestTimestamp = &ts
				}
			}
		}

		gk := string(groupKey.Pack())
		if _, exists := grouped[gk]; !exists {
			grouped[gk] = &groupedScores{groupKey: groupKey}
		}
		grouped[gk].scores = append(grouped[gk].scores, orderedScoreIndexKey{
			entry:    entry,
			scoreKey: scoreKey,
		})
	}

	// Sort each group's scores ascending.
	var result []groupedScores
	for _, gs := range grouped {
		sort.Slice(gs.scores, func(i, j int) bool {
			return tupleCompare(gs.scores[i].scoreKey, gs.scores[j].scoreKey) < 0
		})
		result = append(result, *gs)
	}
	return result, latestTimestamp, nil
}

// bestContainedScore finds the first (best) score whose timestamp falls within
// the leaderboard's time window.
func (m *timeWindowLeaderboardIndexMaintainer) bestContainedScore(
	lb *leaderboard,
	scores []orderedScoreIndexKey,
) *orderedScoreIndexKey {
	for i := range scores {
		if len(scores[i].scoreKey) > 1 {
			if ts, ok := asInt64(scores[i].scoreKey[1]); ok {
				if lb.containsTimestamp(ts) {
					return &scores[i]
				}
			}
		}
	}
	return nil
}

// UpdateWhileWriteOnly handles updates during WRITE_ONLY state.
// Matches Java's TIME_WINDOW_LEADERBOARD idempotency: !CountDuplicates → idempotent.
func (m *timeWindowLeaderboardIndexMaintainer) UpdateWhileWriteOnly(oldRecord, newRecord *FDBStoredRecord[proto.Message]) error {
	if !m.rankedSetConfig.CountDuplicates {
		return m.Update(oldRecord, newRecord)
	}
	return updateWhileWriteOnlyNonIdempotent(oldRecord, newRecord, m.index, m.store, m.index.Type, m.Update)
}

// DeleteWhere clears both B-tree and RankedSet entries for all leaderboards
// matching the given prefix.
// Matches Java's TimeWindowLeaderboardIndexMaintainer.deleteWhere().
func (m *timeWindowLeaderboardIndexMaintainer) DeleteWhere(prefix tuple.Tuple) error {
	dir, err := loadLeaderboardDirectory(m.tx, m.secondarySubspace)
	if err != nil {
		return err
	}
	if dir == nil {
		return nil
	}

	for _, lb := range dir.allLeaderboards() {
		leaderboardGroupKey := make(tuple.Tuple, 0, len(lb.SubspaceKey)+len(prefix))
		leaderboardGroupKey = append(leaderboardGroupKey, lb.SubspaceKey...)
		leaderboardGroupKey = append(leaderboardGroupKey, prefix...)

		// Clear B-tree entries using strinc (not Subspace.range()).
		indexKey := m.indexSubspace.Pack(leaderboardGroupKey)
		inc, err := fdb.Strinc(indexKey)
		if err != nil {
			return fmt.Errorf("leaderboard DeleteWhere: strinc index key: %w", err)
		}
		m.tx.ClearRange(fdb.KeyRange{Begin: fdb.Key(indexKey), End: fdb.Key(inc)})

		// Clear ranked set entries.
		ranksetKey := m.secondarySubspace.Pack(leaderboardGroupKey)
		rinc, err := fdb.Strinc(ranksetKey)
		if err != nil {
			return fmt.Errorf("leaderboard DeleteWhere: strinc rankset key: %w", err)
		}
		m.tx.ClearRange(fdb.KeyRange{Begin: fdb.Key(ranksetKey), End: fdb.Key(rinc)})
	}
	return nil
}

// Scan dispatches to the appropriate scan based on the scan type embedded in the range.
// For standard scans (called via ScanIndex), scans the all-time leaderboard.
// For typed scans (called via ScanIndexByType), handles BY_TIME_WINDOW, BY_RANK, BY_VALUE.
func (m *timeWindowLeaderboardIndexMaintainer) Scan(
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	// Standard scan → all-time leaderboard BY_VALUE.
	return m.scanWithTimeWindow(AllTimeLeaderboardType, 0, scanRange, false, continuation, scanProperties)
}

// ScanByTimeWindow scans a specific time window.
// The scanRange contains the score range, leaderboard type and timestamp are provided separately.
// Matches Java's scan(BY_TIME_WINDOW, ...).
func (m *timeWindowLeaderboardIndexMaintainer) ScanByTimeWindow(
	leaderboardType int,
	leaderboardTimestamp int64,
	scanRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	return m.scanWithTimeWindow(leaderboardType, leaderboardTimestamp, scanRange, false, continuation, scanProperties)
}

// ScanByRankInTimeWindow converts a rank range to a score range and scans.
// Matches Java's scan(BY_RANK, ...) for TIME_WINDOW_LEADERBOARD.
func (m *timeWindowLeaderboardIndexMaintainer) ScanByRankInTimeWindow(
	leaderboardType int,
	leaderboardTimestamp int64,
	rankRange TupleRange,
	continuation []byte,
	scanProperties ScanProperties,
) RecordCursor[*IndexEntry] {
	return m.scanWithTimeWindow(leaderboardType, leaderboardTimestamp, rankRange, true, continuation, scanProperties)
}

// indexEntriesEqual checks if two index entry slices are identical.
func indexEntriesEqual(a, b []EvaluatedIndexEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !tuplesEqual(a[i].key, b[i].key) || !tuplesEqual(a[i].primaryKey, b[i].primaryKey) {
			return false
		}
	}
	return true
}

// tupleCompare compares two tuples lexicographically by their packed FDB byte representation.
func tupleCompare(a, b tuple.Tuple) int {
	return bytes.Compare(a.Pack(), b.Pack())
}

// asInt64 extracts an int64 from a tuple element.
func asInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int64:
		return val, true
	case int:
		return int64(val), true
	case int32:
		return int64(val), true
	default:
		return 0, false
	}
}

// tupleConcat appends two tuples into a new tuple.
func tupleConcat(a, b tuple.Tuple) tuple.Tuple {
	result := make(tuple.Tuple, 0, len(a)+len(b))
	result = append(result, a...)
	result = append(result, b...)
	return result
}
