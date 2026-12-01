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
		{"quoted identifier reads the same bare", "\"a b\"", "\"A B\"", false},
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
