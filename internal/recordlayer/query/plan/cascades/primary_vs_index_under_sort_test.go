package cascades

import "testing"

// TestPrimaryVsIndex_AlternativesUnderTheSameSortFollowThePreference pins that
// criterion #7 is sort-transparent: two data accesses beneath the same
// in-memory sort are ranked by the configured IndexScanPreference by that rung
// itself, not left to the plan-hash tie-break; and that the sort-count rung,
// which precedes it, still decides first when only one plan carries a sort.
func TestPrimaryVsIndex_AlternativesUnderTheSameSortFollowThePreference(t *testing.T) {
	t.Parallel()

	sortedPrimary := rungSort(rungScan("T"))
	sortedIndex := rungSort(rungIndex("idx_under_sort", nil))
	opsPrimary := findExpressionsByType(sortedPrimary, nil, nil)
	opsIndex := findExpressionsByType(sortedIndex, nil, nil)
	if opsPrimary.inMemorySortCount != 1 || opsIndex.inMemorySortCount != 1 {
		t.Fatalf("sort-count precondition = (%d, %d), want (1, 1)",
			opsPrimary.inMemorySortCount, opsIndex.inMemorySortCount)
	}

	for _, tc := range []struct {
		pref      IndexScanPreference
		wantIndex bool
	}{
		{PreferIndex, true},
		{PreferPrimaryKeyIndex, true},
		{PreferScan, false},
	} {
		ctx := &prefTestCtx{pref: tc.pref}
		winner, loser := sortedPrimary, sortedIndex
		if tc.wantIndex {
			winner, loser = sortedIndex, sortedPrimary
		}
		opsWinner := findExpressionsByType(winner, nil, ctx)
		opsLoser := findExpressionsByType(loser, nil, ctx)
		// The rung itself decides; a tie would fall through to the hash.
		if cmp := comparePrimaryScanVsIndexScan(winner, loser, opsWinner, opsLoser, tc.pref); cmp >= 0 {
			t.Errorf("pref=%v: criterion #7 = %d, want the %s under the sort to win by this rung",
				tc.pref, cmp, map[bool]string{true: "index scan", false: "primary scan"}[tc.wantIndex])
		}
		if cmp := planningCostModelCompareWith(winner, loser, nil, ctx); cmp >= 0 {
			t.Errorf("pref=%v: full comparator = %d, want the preferred shape to win", tc.pref, cmp)
		}
		if cmp := planningCostModelCompareWith(loser, winner, nil, ctx); cmp <= 0 {
			t.Errorf("pref=%v: reversed comparator = %d, want > 0", tc.pref, cmp)
		}
	}

	// One plan has no sort: the sort-count rung decides first, so the sort-free
	// primary scan beats the sorted index scan even under PREFER_INDEX, where
	// criterion #7 alone would prefer the index.
	primary := rungScan("T")
	opsFree := findExpressionsByType(primary, nil, nil)
	for _, pref := range []IndexScanPreference{PreferIndex, PreferScan} {
		ctx := &prefTestCtx{pref: pref}
		if pref == PreferIndex {
			if cmp := comparePrimaryScanVsIndexScan(primary, sortedIndex, opsFree, opsIndex, pref); cmp <= 0 {
				t.Fatalf("precondition: criterion #7 alone must prefer the sorted index, got %d", cmp)
			}
		}
		if cmp := planningCostModelCompareWith(primary, sortedIndex, nil, ctx); cmp >= 0 {
			t.Errorf("pref=%v: sort-free primary vs sorted index = %d, want the sort-count rung to pick the primary",
				pref, cmp)
		}
	}
}
