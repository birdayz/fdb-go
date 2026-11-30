package cascades

import (
	"math"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// A query node that cannot be rebuilt around a child's expanded variant
// (WithChildren fails closed with nil) records no result for that variant: the
// variant matches nothing, and the unchanged one is still matched. The array
// keeps its declared element type, which the record the QOV expands to cannot
// be promoted to.
func TestRecurseChildrenMatches_UnrebuildableVariantIsSkipped(t *testing.T) {
	t.Parallel()

	rowType := values.NewRecordType("R", false, []values.Field{{Name: "f", FieldType: values.NullableLong, Ordinal: 0}})
	elementType := values.NewRecordType("S", false, []values.Field{{Name: "f", FieldType: values.NullableString, Ordinal: 0}})
	qov := maxMatchTestQOV(t, values.NamedCorrelationIdentifier("max_match_skip"), rowType)
	arr := values.NewArrayConstructorValue(elementType, []values.Value{qov})

	expanded := expandValueForMatching(qov)
	if len(expanded) != 1 {
		t.Fatalf("the record QOV must expand to one variant, got %d", len(expanded))
	}
	if rebuilt := values.WithChildren(arr, []values.Value{expanded[0]}); rebuilt != nil {
		t.Fatalf("precondition: the array must refuse the expanded record, rebuilt %v", rebuilt)
	}

	acc := &matchAccumulator{bestMaxDepth: -1}
	recurseChildrenMatches(arr, arr.Children(), arr, nil,
		[]*incrementalValueMatcher{initialMatcher(arr, arr)}, math.MaxInt32,
		map[values.Value]matchResults{}, map[values.Value]struct{}{}, acc, nil, nil)

	results := acc.results(arr)
	if len(results) == 0 {
		t.Fatal("the unchanged variant must still be recorded")
	}
	for _, entry := range results {
		if entry.value == nil {
			t.Fatal("a nil rebuilt value was recorded")
		}
		if entry.value != values.Value(arr) {
			t.Fatalf("only the unchanged array may be recorded, got %s", values.ExplainValue(entry.value))
		}
	}
}
