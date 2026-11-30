package exprshadow

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
)

func lit(v int64) values.Value { return &values.ConstantValue{Value: v, Typ: values.NotNullLong} }

func eq(operand values.Value, rhs int64) predicates.QueryPredicate {
	return predicates.NewComparisonPredicate(operand, predicates.NewLiteralComparison(predicates.ComparisonEquals, rhs))
}

func wantMismatch(t *testing.T, err error, sql, clause string) *ShadowMismatchError {
	t.Helper()
	var m *ShadowMismatchError
	if !errors.As(err, &m) {
		t.Fatalf("err = %v, want *ShadowMismatchError", err)
	}
	if m.SQL != sql || m.Clause != clause {
		t.Errorf("mismatch for %q/%q, want %q/%q", m.SQL, m.Clause, sql, clause)
	}
	msg := m.Error()
	for _, part := range []string{sql, clause, "legacy: " + m.Legacy, "ast:    " + m.AST} {
		if !strings.Contains(msg, part) {
			t.Errorf("message %q lacks %q", msg, part)
		}
	}
	return m
}

func TestComparePredicates(t *testing.T) {
	t.Parallel()
	a, b := eq(lit(1), 1), eq(lit(2), 1)
	cases := []struct {
		name          string
		legacy, other predicates.QueryPredicate
		equal         bool
	}{
		{"both nil", nil, nil, true},
		{"same shape", predicates.NewAnd(a, b), predicates.NewAnd(eq(lit(1), 1), eq(lit(2), 1)), true},
		{"nil vs predicate", nil, a, false},
		{"operand differs", a, b, false},
		{"comparison literal differs", eq(lit(1), 1), eq(lit(1), 2), false},
		{"type differs", predicates.NewAnd(a, b), predicates.NewOr(a, b), false},
		// predicates.PredicateEquals treats conjuncts as a set; the shadow
		// comparison is exact and must see the reorder.
		{"conjunct order differs", predicates.NewAnd(a, b), predicates.NewAnd(b, a), false},
		{"constant differs", predicates.NewConstantPredicate(predicates.TriTrue), predicates.NewConstantPredicate(predicates.TriFalse), false},
	}
	for _, tc := range cases {
		err := ComparePredicates("SELECT 1", "ON", tc.legacy, tc.other)
		if tc.equal {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		m := wantMismatch(t, err, "SELECT 1", "ON")
		if tc.legacy == nil && m.Legacy != "<nil>" {
			t.Errorf("%s: legacy rendering %q", tc.name, m.Legacy)
		}
	}
	if !predicates.PredicateEquals(predicates.NewAnd(a, b), predicates.NewAnd(b, a)) {
		t.Fatal("control: PredicateEquals no longer ignores conjunct order; revisit ComparePredicates' choice")
	}
}

func TestCompareValues(t *testing.T) {
	t.Parallel()
	if err := CompareValues("q", "GROUP BY", []values.Value{lit(1), nil}, []values.Value{lit(1), nil}); err != nil {
		t.Errorf("equal lists: %v", err)
	}
	if err := CompareValues("q", "GROUP BY", nil, []values.Value{}); err != nil {
		t.Errorf("nil vs empty: %v", err)
	}
	for name, other := range map[string][]values.Value{
		"element differs": {lit(1), lit(3)},
		"length differs":  {lit(1)},
		"nil vs value":    {lit(1), lit(2)},
	} {
		legacy := []values.Value{lit(1), lit(2)}
		if name == "nil vs value" {
			legacy = []values.Value{lit(1), nil}
		}
		m := wantMismatch(t, CompareValues("q", "GROUP BY", legacy, other), "q", "GROUP BY")
		if m.Legacy == m.AST {
			t.Errorf("%s: identical renderings %q", name, m.Legacy)
		}
	}
}

func TestCompareErrors(t *testing.T) {
	t.Parallel()
	col := api.NewError(api.ErrCodeUndefinedColumn, "no column X")
	if err := CompareErrors("q", "ON", nil, nil); err != nil {
		t.Errorf("nil/nil: %v", err)
	}
	if err := CompareErrors("q", "ON", col, fmt.Errorf("wrapped: %w", api.NewError(api.ErrCodeUndefinedColumn, "no column X"))); err != nil {
		t.Errorf("same code+message through a wrapper: %v", err)
	}
	if err := CompareErrors("q", "ON", errors.New("boom"), errors.New("boom")); err != nil {
		t.Errorf("same plain error: %v", err)
	}
	for name, pair := range map[string][2]error{
		"nil vs error":        {nil, col},
		"error vs nil":        {col, nil},
		"code differs":        {col, api.NewError(api.ErrCodeAmbiguousColumn, "no column X")},
		"message differs":     {col, api.NewError(api.ErrCodeUndefinedColumn, "no column Y")},
		"plain vs relational": {errors.New("no column X"), col},
		"plain text differs":  {errors.New("boom"), errors.New("bang")},
		"chain differs":       {errors.New("boom"), fmt.Errorf("%w", errors.New("boom"))},
	} {
		m := wantMismatch(t, CompareErrors("q", "ON", pair[0], pair[1]), "q", "ON")
		if m.Legacy == m.AST {
			t.Errorf("%s: identical renderings %q", name, m.Legacy)
		}
	}
}

// A typed nil held by an interface is not nil to ==, and rendering or comparing
// it would dereference nil: it must compare as the nil it stands for.
func TestCompareTreatsTypedNilAsNil(t *testing.T) {
	t.Parallel()
	var nilPred *predicates.ComparisonPredicate
	var nilValue *values.ConstantValue
	var nilErr *api.Error
	a := eq(lit(1), 1)

	if err := ComparePredicates("q", "ON", nilPred, nil); err != nil {
		t.Errorf("typed-nil predicate vs nil: %v", err)
	}
	if err := ComparePredicates("q", "ON", nil, nilPred); err != nil {
		t.Errorf("nil vs typed-nil predicate: %v", err)
	}
	if m := wantMismatch(t, ComparePredicates("q", "ON", nilPred, a), "q", "ON"); m.Legacy != "<nil>" {
		t.Errorf("typed-nil predicate rendered %q", m.Legacy)
	}
	if err := CompareValues("q", "GROUP BY", []values.Value{nilValue, lit(1)}, []values.Value{nil, lit(1)}); err != nil {
		t.Errorf("typed-nil value vs nil: %v", err)
	}
	legacy := []values.Value{nilValue}
	if m := wantMismatch(t, CompareValues("q", "GROUP BY", legacy, []values.Value{lit(1)}), "q", "GROUP BY"); m.Legacy != "[<nil>]" {
		t.Errorf("typed-nil value rendered %q", m.Legacy)
	}
	if legacy[0] == nil {
		t.Error("CompareValues rewrote the caller's slice")
	}
	if err := CompareErrors("q", "ON", nilErr, nil); err != nil {
		t.Errorf("typed-nil error vs nil: %v", err)
	}
	if m := wantMismatch(t, CompareErrors("q", "ON", nilErr, errors.New("boom")), "q", "ON"); m.Legacy != "<no error>" {
		t.Errorf("typed-nil error rendered %q", m.Legacy)
	}
}

// UnsupportedExpressionShapeError.Shape names the ANTLR context type, so it
// is not part of what the AST walker must reproduce: the chain of error types
// decides.
func TestCompareErrorsIgnoresShapeText(t *testing.T) {
	t.Parallel()
	a := &expr.UnsupportedExpressionShapeError{Shape: "*antlrgen.FooContext"}
	b := &expr.UnsupportedExpressionShapeError{Shape: "ast.FooExpr"}
	if a.Error() == b.Error() {
		t.Fatal("control: the two shapes render the same text")
	}
	if err := CompareErrors("q", "WHERE", a, b); err != nil {
		t.Errorf("shape text compared: %v", err)
	}
	if err := CompareErrors("q", "WHERE", fmt.Errorf("walk: %w", a), fmt.Errorf("walk: %w", b)); err != nil {
		t.Errorf("shape text compared through a wrapper: %v", err)
	}
	wantMismatch(t, CompareErrors("q", "WHERE", a, errors.New(b.Error())), "q", "WHERE")
	wantMismatch(t, CompareErrors("q", "WHERE", a, fmt.Errorf("walk: %w", b)), "q", "WHERE")
}
