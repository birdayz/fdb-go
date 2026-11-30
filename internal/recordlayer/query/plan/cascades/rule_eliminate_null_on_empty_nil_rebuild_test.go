package cascades

import (
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// A Value that cannot be rebuilt around the substituted children (WithChildren
// fails closed with nil) is kept as it was: its alias reference stays, the fold
// stays non-constant, and the null-on-empty flag is not eliminated.
func TestSubstituteAndCollapse_UnrebuildableValueIsKept(t *testing.T) {
	t.Parallel()

	alias := values.NamedCorrelationIdentifier("null_on_empty_keep")
	qov := maxMatchTestQOV(t, alias, values.NotNullLong)
	// The substituted child is a typed NULL of the QOV's type, which an array of
	// another element type refuses to promote.
	arr := values.NewArrayConstructorValue(values.NullableString, []values.Value{qov})
	if rebuilt := values.WithChildren(arr, []values.Value{values.NewNullValue(values.NotNullLong)}); rebuilt != nil {
		t.Fatalf("precondition: the array must refuse the NULL child, rebuilt %v", rebuilt)
	}

	if got := substituteAndCollapse(arr, alias); got != values.Value(arr) {
		t.Fatalf("an unrebuildable value must be kept, got %v", got)
	}

	// Controls: a QOV of another alias is untouched and one of the alias is replaced.
	other := maxMatchTestQOV(t, values.NamedCorrelationIdentifier("null_on_empty_other"), values.NotNullLong)
	if got := substituteAndCollapse(other, alias); got != values.Value(other) {
		t.Fatalf("a QOV of another alias is untouched, got %v", got)
	}
	if got := substituteAndCollapse(qov, alias); got == nil || got == values.Value(qov) {
		t.Fatalf("a QOV of the alias becomes a typed NULL, got %v", got)
	}
}
