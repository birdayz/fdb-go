package query

import (
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// TestUnsafeFunctionPredicateArms drives every arm of the shared unsafe-function
// walk through both of its consumers: the bool gate in the filter translation
// and the name lookup behind FindUnsupportedFunction.
func TestUnsafeFunctionPredicateArms(t *testing.T) {
	t.Parallel()
	col := exactTestNamedField(t, "T", "a", values.NotNullLong)
	sin := values.NewScalarFunctionValue("SIN", values.NotNullLong, col)
	coalesce := values.NewScalarFunctionValue("COALESCE", values.NotNullLong, col)
	unnamed := &values.ScalarFunctionValue{FuncName: "", Typ: values.NotNullLong}
	eq := func(operand, comparand values.Value) predicates.QueryPredicate {
		return predicates.NewComparisonPredicate(operand, predicates.Comparison{Type: predicates.ComparisonEquals, Operand: comparand})
	}
	cases := []struct {
		name     string
		pred     predicates.QueryPredicate
		wantUnsf bool
		wantName string
	}{
		{"nil predicate", nil, false, ""},
		{"safe comparison", eq(coalesce, coalesce), false, ""},
		{"unsafe left operand", eq(sin, col), true, "SIN"},
		{"unsafe comparand", eq(col, sin), true, "SIN"},
		{"nil comparand", predicates.NewComparisonPredicate(col, predicates.Comparison{Type: predicates.ComparisonIsNull}), false, ""},
		{"unsafe value predicate", predicates.NewValuePredicate(sin), true, "SIN"},
		{"safe value predicate", predicates.NewValuePredicate(coalesce), false, ""},
		{"unsafe below AND", predicates.NewAnd(eq(col, col), eq(sin, col)), true, "SIN"},
		{"unsafe below nested value", eq(values.NewScalarFunctionValue("COALESCE", values.NotNullLong, sin), col), true, "SIN"},
		{"unnamed unsafe function", predicates.NewValuePredicate(unnamed), true, ""},
		{"unnamed then named unsafe", predicates.NewAnd(predicates.NewValuePredicate(unnamed), predicates.NewValuePredicate(sin)), true, "SIN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := predicateContainsUnsafeFunction(tc.pred); got != tc.wantUnsf {
				t.Fatalf("predicateContainsUnsafeFunction = %v, want %v", got, tc.wantUnsf)
			}
			if got := findUnsafeFuncInPredicate(tc.pred); got != tc.wantName {
				t.Fatalf("findUnsafeFuncInPredicate = %q, want %q", got, tc.wantName)
			}
		})
	}
}
