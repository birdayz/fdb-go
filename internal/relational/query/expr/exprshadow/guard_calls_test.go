package exprshadow

import (
	"errors"
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr"
)

// The guard tally compares the planner's AST answer with the ANTLR guard's, and
// a call with no AST node or with differing answers fails the floors.
func TestGuardCallsAreComparedAndFloored(t *testing.T) {
	withHarness(t)
	tree := parseRoot(t, "SELECT 1")
	expr.ObserveGuard("ContainsExistsAtom", tree, true, false, func() any { return false })
	expr.ObserveGuard("ContainsExistsAtom", tree, true, true, func() any { return true })
	expr.ObserveGuard("RejectArrayAggOrderBy", tree, true, errors.New("e"), func() any { return errors.New("e") })
	expr.ObserveGuard("ArrayAggOptions", tree, true, []any{false, -1, error(nil)}, func() any { return []any{false, -1, error(nil)} })
	expr.ObserveGuard("ArrayAggOptions", tree, true, []any{true, -1, error(nil)}, func() any { return []any{true, -1, error(nil)} })
	g := Snapshot().Guards.Guards
	if c := g["ContainsExistsAtom"]; c.Paired != 2 || c.Positive != 1 || c.Unpaired != 0 || c.Mismatched != 0 {
		t.Errorf("ContainsExistsAtom: %+v", c)
	}
	if c := g["RejectArrayAggOrderBy"]; c.Paired != 1 || c.Positive != 1 {
		t.Errorf("RejectArrayAggOrderBy: %+v", c)
	}
	if c := g["ArrayAggOptions"]; c.Paired != 2 || c.Positive != 1 {
		t.Errorf("ArrayAggOptions: %+v", c)
	}
	if msg := Snapshot().FloorFailures(); msg != "" {
		t.Fatalf("agreeing guards failed the floors: %s", msg)
	}

	expr.ObserveGuard("ContainsExistsAtom", tree, true, true, func() any { return false })
	expr.ObserveGuard("RejectWindowedAggregate", tree, true, errors.New("a"), func() any { return errors.New("b") })
	expr.ObserveGuard("RejectWindowedAggregate", tree, true, error(nil), func() any { return errors.New("b") })
	msg := Snapshot().FloorFailures()
	for _, want := range []string{"1 ContainsExistsAtom calls differ", "2 RejectWindowedAggregate calls differ"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the floors do not say %q: %s", want, msg)
		}
	}

	Reset()
	expr.ObserveGuard("WhereExistsInScalarPosition", tree, false, true, func() any { return true })
	if msg := Snapshot().FloorFailures(); !strings.Contains(msg, "1 WhereExistsInScalarPosition calls have no AST node") {
		t.Errorf("an unpaired guard call passed the floors: %q", msg)
	}
}

// The answers of every guard are keyed so that a nil and a typed-nil error are
// the same answer and an error is keyed by what it says.
func TestGuardKey(t *testing.T) {
	t.Parallel()
	var typedNil *expr.UnsupportedExpressionShapeError
	for _, c := range []struct {
		v    any
		want string
	}{
		{nil, "<no error>"},
		{true, "true"},
		{false, "false"},
		{[]any{true, 3, error(nil)}, "[true 3 <no error>]"},
		{error(typedNil), "<no error>"},
	} {
		if got := guardKey(c.v); got != c.want {
			t.Errorf("guardKey(%#v) = %q, want %q", c.v, got, c.want)
		}
	}
	if guardKey(errors.New("a")) == guardKey(errors.New("b")) {
		t.Error("two errors with different text have the same key")
	}
}
