package parse_test

import (
	"slices"
	"strings"
	"testing"
)

// TestTokenNormalizerFoldsOnlyDocumentedVariants proves the fidelity check is
// not vacuous: the documented spelling variants compare equal, while a dropped
// or altered clause, identifier or literal does not.
func TestTokenNormalizerFoldsOnlyDocumentedVariants(t *testing.T) {
	t.Parallel()

	same := [][2]string{
		{"select a from t -- trailing\n", "SELECT a FROM t"},
		{"SELECT /* x /* nested */ y */ a FROM t", "SELECT a FROM t"},
		{"SELECT a AS b FROM t INNER JOIN u ON a = b", "SELECT a b FROM t JOIN u ON a = b"},
		{"INSERT INTO t VALUE (1)", "INSERT t VALUES (1)"},
		{"SELECT 'a' 'b'", "SELECT 'ab'"},
		{"SELECT a FROM t WHERE x != 1 && y || !z", "SELECT a FROM t WHERE x <> 1 AND y OR NOT z"},
		{"SELECT CURRENT_DATE()", "SELECT CURRENT_DATE"},
	}
	for _, c := range same {
		if a, b := normTokens(c[0]), normTokens(c[1]); !slices.Equal(a, b) {
			t.Errorf("%q and %q should normalize equal:\n  %s\n  %s", c[0], c[1], strings.Join(a, " "), strings.Join(b, " "))
		}
	}
	differ := [][2]string{
		{"SELECT a FROM t WHERE x = 1", "SELECT a FROM t"},
		{"SELECT a FROM t", "SELECT b FROM t"},
		{"SELECT a FROM t LIMIT 1", "SELECT a FROM t LIMIT 2"},
		{"SELECT 'a' FROM t", "SELECT 'A' FROM t"},
		{"SELECT \"A\" FROM t", "SELECT A FROM t"},
		{"SELECT a FROM t ORDER BY a", "SELECT a FROM t ORDER BY a DESC"},
		{"SELECT a FROM t LEFT JOIN u ON 1 = 1", "SELECT a FROM t JOIN u ON 1 = 1"},
	}
	for _, c := range differ {
		if a, b := normTokens(c[0]), normTokens(c[1]); slices.Equal(a, b) {
			t.Errorf("%q and %q must not normalize equal (%s)", c[0], c[1], strings.Join(a, " "))
		}
	}
}
