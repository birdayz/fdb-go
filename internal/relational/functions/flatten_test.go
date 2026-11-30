package functions

import (
	"errors"
	"fmt"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

func oneFieldRecord(v values.Value) *values.RecordConstructorValue {
	return values.NewRecordConstructorValue(values.RecordConstructorField{Name: "ID", Value: v})
}

func longConstant(n int64) values.Value {
	return &values.ConstantValue{Value: n, Typ: values.NotNullLong}
}

// An array whose element is a one-field record cannot be flattened: the array
// keeps its record element type, and the collapsed scalar is not promotable to
// it. Java's PromoteValue.inject refuses with INCOMPATIBLE_TYPE (22000); the
// flatten must say so rather than return a nil Value.
func TestFlattenRecordWithOneField_ArrayOfOneFieldRecord_IsIncompatibleType(t *testing.T) {
	t.Parallel()
	arr, err := values.NewLightArrayConstructorValue([]values.Value{oneFieldRecord(longConstant(1))})
	if err != nil {
		t.Fatalf("array: %v", err)
	}

	got, err := FlattenRecordWithOneField(arr)
	if got != nil {
		t.Fatalf("a failed flatten must not return a Value, got %v", got)
	}
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *api.Error, got %T %v", err, err)
	}
	if apiErr.Code != api.ErrCodeCannotConvertType {
		t.Fatalf("code = %s, want %s (%v)", apiErr.Code, api.ErrCodeCannotConvertType, err)
	}
	if apiErr.Message != incompatibleTypeMessage {
		t.Fatalf("message = %q, want Java's %q", apiErr.Message, incompatibleTypeMessage)
	}
}

func TestFlattenRecordWithOneField_ArrayElementsOfSeveralRecords_IsIncompatibleType(t *testing.T) {
	t.Parallel()
	arr, err := values.NewLightArrayConstructorValue([]values.Value{
		oneFieldRecord(longConstant(1)), oneFieldRecord(longConstant(2)),
	})
	if err != nil {
		t.Fatalf("array: %v", err)
	}
	got, err := FlattenRecordWithOneField(arr)
	if got != nil || api.ErrorCodeOf(err) != api.ErrCodeCannotConvertType {
		t.Fatalf("got (%v, %v), want (nil, 22000)", got, err)
	}
}

// A PromoteValue whose new child cannot be promoted to its target is the same
// INCOMPATIBLE_TYPE: `[(1), (2.5)]` promotes the first record to the second's
// element type, and the collapsed scalar is no record to promote.
func TestFlattenRecordWithOneField_PromoteValueRebuild_IsIncompatibleType(t *testing.T) {
	t.Parallel()
	target := oneFieldRecord(&values.ConstantValue{Value: 2.5, Typ: values.NotNullDouble}).Type()
	promoted, err := values.NewPromoteValueChecked(oneFieldRecord(longConstant(1)), target)
	if err != nil {
		t.Fatalf("the record promotes to the record of a double: %v", err)
	}
	got, err := FlattenRecordWithOneField(promoted)
	if got != nil || api.ErrorCodeOf(err) != api.ErrCodeCannotConvertType {
		t.Fatalf("got (%v, %v), want (nil, 22000)", got, err)
	}
	var promotion *values.PromotionError
	if !errors.As(err, &promotion) {
		t.Fatalf("the verdict must keep its cause, got %v", err)
	}
}

// flattenRebuildError maps the two refusals a user can cause to 22000 and
// anything else to XX000.
func TestFlattenRebuildError_Codes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want api.ErrorCode
	}{
		{"promotion", &values.PromotionError{Reason: "incompatible types LONG -> RECORD"}, api.ErrCodeCannotConvertType},
		{"wrapped promotion", fmt.Errorf("rebuild: %w", &values.PromotionError{Reason: "x"}), api.ErrCodeCannotConvertType},
		{"other", errors.New("boom"), api.ErrCodeInternalError},
	} {
		if got := api.ErrorCodeOf(flattenRebuildError(tc.err)); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The arms the failure must not disturb: a one-field record collapses (nested
// ones completely), an array of scalars and a multi-field record are untouched,
// and nil is nil without an error.
func TestFlattenRecordWithOneField_ControlsStillFlatten(t *testing.T) {
	t.Parallel()
	one := longConstant(7)

	got, err := FlattenRecordWithOneField(oneFieldRecord(oneFieldRecord(one)))
	if err != nil || got != one {
		t.Fatalf("nested one-field records must peel to the scalar: got (%v, %v)", got, err)
	}

	scalars, err := values.NewLightArrayConstructorValue([]values.Value{one, longConstant(8)})
	if err != nil {
		t.Fatalf("array: %v", err)
	}
	got, err = FlattenRecordWithOneField(scalars)
	if err != nil || got != scalars {
		t.Fatalf("an array of scalars must be returned as is: got (%v, %v)", got, err)
	}

	pair := values.NewRecordConstructorValue(
		values.RecordConstructorField{Name: "A", Value: one},
		values.RecordConstructorField{Name: "B", Value: one})
	got, err = FlattenRecordWithOneField(pair)
	if err != nil || got != pair {
		t.Fatalf("a two-field record must be returned as is: got (%v, %v)", got, err)
	}

	got, err = FlattenRecordWithOneField(nil)
	if err != nil || got != nil {
		t.Fatalf("nil in, nil out: got (%v, %v)", got, err)
	}
}
