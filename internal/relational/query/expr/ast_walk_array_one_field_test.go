package expr_test

import (
	"errors"
	"sync"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// An array of a one-field record, `[(c)]`, in every position the flatten reaches:
// both walkers must give the same answer for it. A bare atom as the whole
// condition is nobody's function argument and does not flatten (42804); the
// operand of NOT, AND, OR and XOR, a parenthesised atom and every operand of a
// comparison, arithmetic, IS, IN, BETWEEN, LIKE, subscript or function call do
// (22000). A select item is walked like a HAVING condition, not like a WHERE
// condition.
func TestASTWalkerMatchesTheANTLRWalkerOnAnArrayOfAOneFieldRecord(t *testing.T) {
	t.Parallel()
	snippets := []string{
		// The whole condition, bare and parenthesised.
		"[(id)]", "([(id)])", "(([(id)]))", "[((id))]", "[(1), (2.5)]", "([(1), (2.5)])", "[(id), (id)]", "[(1)]", "[(id)][1]", "([(id)])[1] = 1",
		// Operands of a comparison.
		"[(id)] = [(id)]", "[(id)] = [(1)]", "[(id)] = [id]", "[id] = [(id)]", "[(id)] < [(id)]", "[(id)] <> [(id)]", "[(id)] = nosuch", "nosuch = [(id)]",
		"[(id)] IS NOT DISTINCT FROM [(id)]", "([(id)]) = ([(id)])", "[(1), (2.5)] = [(1), (2.5)]", "[(1), (2.5)] = [1, 2.5]", "[1, 2.5] = [(1), (2.5)]",
		"[(id)] = ?", "? = [(id)]", "[(id), (id)] = [(id), (id)]",
		// IS, IN, BETWEEN, LIKE.
		"[(id)] IS NULL", "[(id)] IS NOT NULL", "[(id)] IS TRUE", "[(id)] IN ([(id)])", "id IN ([(id)], [(id)])", "id IN ([(id)])", "[(id)] BETWEEN [(id)] AND [(id)]",
		"id BETWEEN [(id)] AND 1", "[(id)] LIKE 'a'", "[(1), (2.5)] IN ([(1), (2.5)])", "[(1), (2.5)] IS NULL",
		// Arithmetic, subscript, calls.
		"[(id)] + 1 = 2", "1 + [(id)] = 2", "[(id)][1] = 1", "id = [(id)][1]", "ABS([(id)]) = 1", "COALESCE([(id)], [(id)]) = [(id)]", "COALESCE(id, [(id)]) = 1",
		"CAST([(id)] AS STRING) = 'a'", "ABS(([(id)])) = 1", "ABS([(1), (2.5)]) = 1", "[[(id)]] = [[(id)]]",
		// Operands of NOT, AND, OR and XOR.
		"NOT [(id)]", "NOT NOT [(id)]", "NOT ([(id)])", "(NOT [(id)])", "NOT (NOT [(id)])", "[(id)] AND id = 1", "id = 1 AND [(id)]", "id = 1 OR [(id)]",
		"[(id)] OR id = 1", "[(id)] AND [(id)]", "[(id)] OR [(id)]", "[(id)] XOR active", "active XOR [(id)]", "NOT ([(id)] AND active)", "([(id)] AND active)",
		"([(id)]) AND active", "active AND ([(id)])", "([(id)]) OR ([(id)])", "(active AND [(id)]) OR active", "active AND NOT [(id)]", "active AND active AND [(id)]",
		"NOT [(1), (2.5)]", "[(1), (2.5)] AND active", "active OR [(1), (2.5)]", "[(id)] AND nosuch", "nosuch AND [(id)]", "[(id)] AND [(1), (2.5)]",
		"id = 1 AND [(id)] = [(id)]", "id = 1 OR [(id)] = [(id)]", "NOT ([(id)] = [(id)])",
		// A one-field record that is no array element, and the arrays no flatten touches.
		"(id)", "[id] = [id]", "[(id, id)] = [(id, id)]", "[(id, id)]", "[id]", "[id][1] = 1", "NOT [id]", "[id] AND active", "active AND [(id, id)]", "([id])",
		"active", "NOT active", "(id) = 1", "id = 1 AND active", "[id] IN ([id])", "active OR (id) = 1",
		// A CASE condition and arm, which the AST walker does not port yet.
		"CASE WHEN [(id)] THEN 1 END = 1", "CASE WHEN [(id)] = [(id)] THEN 1 END = 1", "CASE WHEN active THEN [(id)] END = [(id)]",
		"CASE WHEN ([(id)]) THEN 1 END = 1", "CASE WHEN NOT [(id)] THEN 1 END = 1",
	}
	var mu sync.Mutex
	tally := map[string]int{}
	for _, sn := range snippets {
		t.Run(sn, func(t *testing.T) {
			t.Parallel()
			check := func(where string, np []*expr.NotPortedError) {
				for i, p := range np {
					// Only a CASE is not ported, and only the walks that reach it stop there.
					if p != nil && p.Family != "case" {
						t.Errorf("%s %q (%s): the AST walker stopped at an unported %s (%s)", where, sn, walkKinds[i], p.Family, p.Node)
					}
				}
			}
			check("WHERE", whereBoth(t, sn, nil))
			check("SELECT", selectBoth(t, sn, buildScope))

			a, s := buildScope(t)
			o := walkLegacy(expr.New(a, s), expr.WalkKindPredicate, parseFirstWhereExpr(t, "SELECT * FROM users u WHERE "+sn))
			var e *api.Error
			mu.Lock()
			defer mu.Unlock()
			switch {
			case o.err == nil:
				tally["walks"]++
			case errors.As(o.err, &e):
				tally[string(e.Code)]++
			default:
				tally["other"]++
				t.Logf("%q: %v", sn, o.err)
			}
		})
	}
	t.Cleanup(func() {
		// The comparison is vacuous if every snippet failed alike for one reason.
		t.Logf("legacy WHERE outcomes over %d snippets: %v", len(snippets), tally)
		if tally[string(api.ErrCodeCannotConvertType)] < 20 || tally[string(api.ErrCodeDatatypeMismatch)] < 5 || tally["walks"] < 5 {
			t.Errorf("outcomes %v: want at least 20 incompatible-type (22000), 5 not-boolean (42804) and 5 walking snippets", tally)
		}
	})
}
