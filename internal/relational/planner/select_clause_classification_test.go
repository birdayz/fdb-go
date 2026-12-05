package planner

import "testing"

// The clauses after a SELECT list are classified into the planner's group keys, aggregate
// columns, sort keys and HAVING: a GROUP BY by name, by position (over a star, past the end,
// repeated), by a SELECT alias or a GROUP BY alias, by an expression and by a respelled one,
// beside ROLLUP-like forms; the aggregates HAVING, QUALIFY and ORDER BY harvest (repeated,
// DISTINCT, nested, wrapped in an expression, with parameters); an ORDER BY by name, by
// position, by alias and by expression; a struct path, a quoted name with a dot, the version
// pseudo-column and a reference to the enclosing block; each in a plain, an aliased, a
// derived, a CTE, a UNION, an EXISTS, an IN, a scalar subquery, a joined and an INSERT ...
// SELECT block. The classification decides the diagnostics of the clauses (a position out of
// range, a repeated alias, an ungrouped column, a nested aggregate) and the shape of the
// plan, so each statement's SQLSTATE, message, explain and literal-pooled explain are pinned.
func TestSelectClauseClassification(t *testing.T) {
	t.Parallel()
	if len(selectClauseCases) < 3000 {
		t.Fatalf("the corpus holds %d statements, want at least 3000", len(selectClauseCases))
	}
	for _, tc := range selectClauseCases {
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
