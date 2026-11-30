package exprshadow

import (
	"errors"
	"testing"

	"fdb.dev/internal/relational/relapi"
)

// Found by FuzzExprWalkers: a context that is the operand of OR is walked as an
// argument, so a bare table alias over a one-field table is flattened to its
// column (42804 names the column's type) by the ANTLR walker. The AST walker had
// no way to be told the position and named the record type.
func TestFuzzFoundOperandPredicateOfAOneFieldTable(t *testing.T) {
	withHarness(t)
	sc := newFuzzSchema("create table A(a1 string, primary key(a1))")
	ft := newFuzzTally()
	for _, sql := range []string{
		"SELECT 00 FROM A WHERE 00 LIKE '000' OR A",
		"SELECT 1 FROM A WHERE NOT A",
		"SELECT 1 FROM A WHERE A AND A",
		"SELECT 1 FROM A WHERE A",
	} {
		if msg := fatalOf(t, func(tb testing.TB) { checkFuzzInput(tb, sc, sql, ft) }); msg != "" {
			t.Errorf("%s: %s", sql, msg)
		}
	}
	if ft.compared == 0 {
		t.Fatal("nothing was compared")
	}
}

// Found by FuzzExprWalkers: an array literal with an untyped empty array as an
// element panicked in the promotion of its elements (NONE has no nullable
// form), in both walkers, alone or next to typed elements. It is Java's
// INTERNAL_ERROR (XX000) now, the same from each.
func TestFuzzFoundArrayOfUntypedEmptyArrays(t *testing.T) {
	withHarness(t)
	shapes := []string{
		"SELECT [[]] FROM users", "SELECT [[], []] FROM users", "SELECT [[], [1]] FROM users", "SELECT [[1], []] FROM users",
		"SELECT [[], 1] FROM users", "SELECT [1, []] FROM users", "SELECT [[], 'a'] FROM users",
	}
	for _, sql := range shapes {
		r := newResolver(t)
		_, err := r.WalkExpression(firstExpr(t, sql))
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
			t.Errorf("%s: %v, want the internal error (XX000) Java raises", sql, err)
		}
	}
	rep := Snapshot()
	if rep.Shadow.TotalMismatches() != 0 || rep.Skipped() != 0 || rep.Count(Paired) != len(shapes) {
		t.Errorf("paired %d, mismatches %d, skipped %d:\n%s", rep.Count(Paired), rep.Shadow.TotalMismatches(), rep.Skipped(), rep)
	}
}
