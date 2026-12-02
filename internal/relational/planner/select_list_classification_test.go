package planner

import "testing"

// A SELECT list is classified into the planner's items, aggregate columns and slots: an
// alias, a struct path, a quoted name with a dot, a record constructor of a star, a
// wrapped aggregate, a mixed list of aggregates and columns, a nested or a DISTINCT
// aggregate, a window function, a subquery, a parameter, a macro function, the version
// pseudo-column, each of them as the list of a plain, a grouped (by name and by
// position), an ordered, a joined, an aliased, a derived, a CTE, a UNION, an EXISTS,
// an IN, a scalar subquery and an INSERT ... SELECT block, and of a block whose list
// reads the enclosing block's source. The classification decides the diagnostics of the
// list (nested aggregates, a position out of range, a repeated alias, a column that is not
// grouped) and the shape of the plan, so each statement's SQLSTATE, message, explain and
// literal-pooled explain are pinned.
func TestSelectListClassification(t *testing.T) {
	t.Parallel()
	if len(selectListCases) < 2000 {
		t.Fatalf("the corpus holds %d statements, want at least 2000", len(selectListCases))
	}
	for _, tc := range selectListCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, message, shape, pooled := projectionOutcome(tc.sql, tc.ddl)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			if shape != tc.shape {
				t.Errorf("%s\n shape %q\n want  %q", tc.sql, shape, tc.shape)
			}
			if pooled != tc.pooled {
				t.Errorf("%s\n pooled %q\n want   %q", tc.sql, pooled, tc.pooled)
			}
		})
	}
}
