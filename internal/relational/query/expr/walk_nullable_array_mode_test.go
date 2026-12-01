package expr_test

import (
	"errors"
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// TestWalk_NullableArrayAdmissionIsScopedToTheComparison pins that the
// nullable-array read extension reaches only the operands of a comparison
// between literal arrays: the same Resolver refuses a NULL array element
// everywhere else, before and after such a comparison.
func TestWalk_NullableArrayAdmissionIsScopedToTheComparison(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)

	refused := func(t *testing.T, err error) {
		t.Helper()
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeUnsupportedOperation ||
			!strings.Contains(apiErr.Message, "An ARRAY value cannot have NULL elements") {
			t.Fatalf("got %v, want the NULL array element refusal", err)
		}
	}

	if _, err := walkPredicateCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE [1, NULL] = [1, NULL]")); err != nil {
		t.Fatalf("literal-array comparison with NULL: %v", err)
	}
	// A column element is not a literal: the extension does not apply.
	_, err := walkPredicateCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE [1, NULL] = [1, id]"))
	refused(t, err)
	// A non-comparison position never admits it.
	_, err = walkExpressionCtx(r, parseFirstSelectExpr(t, "SELECT [1, NULL] FROM users"))
	refused(t, err)
}
