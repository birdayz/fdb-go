package cascades

import (
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// TestStablePlanNodeHash_SortKeyDisplayIsNotIdentity pins that the final
// tie-break hashes an in-memory sort key by its Value, not by its display
// text. The display names correlations minted by a process-global counter, so
// two plannings of one statement render the same key as q$2.F#1 and q$3.F#1;
// hashing that text made the winner between equal-cost alternatives below the
// sort depend on what the process had planned before.
func TestStablePlanNodeHash_SortKeyDisplayIsNotIdentity(t *testing.T) {
	t.Parallel()
	sortOn := func(field string, ordinal int) *plans.RecordQueryInMemorySortPlan {
		inner := hashScan("PA")
		q := expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier("sort_alias"), expressions.InitialOf(inner))
		sorted, err := plans.NewRecordQueryInMemorySortPlanFromQuantifier(q,
			[]plans.SortKey{{Field: field, ValueExpr: hashField(q, ordinal), NullsFirst: true}})
		if err != nil {
			t.Fatalf("construct sort: %v", err)
		}
		return sorted
	}
	if a, b := stablePlanNodeHash(sortOn("q$2.ID#0", 0)), stablePlanNodeHash(sortOn("q$3.ID#0", 0)); a != b {
		t.Fatalf("one sort key under two generated aliases hashed apart (%x != %x): the tie-break reads the display text", a, b)
	}
	if a, b := stablePlanNodeHash(sortOn("q$2.ID#0", 0)), stablePlanNodeHash(sortOn("q$2.ID#0", 1)); a == b {
		t.Fatal("sorts on two different key Values hashed alike: the key Value is not part of the hash")
	}
}
