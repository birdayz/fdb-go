package planner

import "testing"

func TestSameExprText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", "CASE WHEN s = 'pq' THEN 1 END", "CASE WHEN s = 'pq' THEN 1 END", true},
		{"keyword and identifier case", "CASE WHEN s = 'pq' THEN 1 END", "case when S = 'pq' then 1 end", true},
		{"whitespace", "a+b", "a  +\tb", true},
		{"literal case differs", "s = 'pq'", "s = 'PQ'", false},
		{"literal case differs, other side", "'pq' = s", "'PQ' = S", false},
		{"literal content differs", "s = 'pq'", "s = 'pr'", false},
		{"quoted identifier is its own name", "\"Mixed\"", "\"MIXED\"", false},
		{"quoted identifier that needs its quotes keeps its case", "\"a b\"", "\"A B\"", false},
		{"a quoted identifier that reads the same bare is the unquoted one", "\"A\"", "a", true},
		{"named parameter name case", "s = ?p", "s = ?P", true},
		{"named parameter differs", "s = ?p", "s = ?q", false},
		{"exponent case", "a > 1e1", "a > 1E1", true},
		{"type suffix case", "a > 1l", "a > 1L", true},
		{"hexadecimal case", "b = X'0a'", "b = x'0A'", true},
		{"national prefix case keeps the contents", "s = N'ab'", "s = n'ab'", true},
		{"national contents are data", "s = N'ab'", "s = N'AB'", false},
		{"base64 prefix case keeps the contents", "b = B64'YQ=='", "b = b64'YQ=='", true},
		{"base64 contents are data", "b = B64'YQ=='", "b = B64'yq=='", false},
		{"bit string prefix case", "b = B'01'", "b = b'01'", true},
		{"comments", "a /* c */ + b", "a+b", true},
		{"adjacent strings are not a doubled quote", "'a' 'b'", "'a''b'", false},
		{"unnamed parameters are one identity whatever is bound", "s = ?", "s = ?", true},
		{"decimal spellings differ", "a > 1.0", "a > 1.00", false},
		{"a function name is a keyword-like fold", "sum(a)", "SUM(A)", true},
		{"unlexable text folds whole", "'unterminated", "'UNTERMINATED", true},
		{"empty", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sameExprText(tc.a, tc.b); got != tc.want {
				t.Errorf("sameExprText(%q, %q) = %v, want %v (identity texts %q, %q)",
					tc.a, tc.b, got, tc.want, exprIdentityText(tc.a), exprIdentityText(tc.b))
			}
		})
	}
}
