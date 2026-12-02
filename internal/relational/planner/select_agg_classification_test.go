package planner

import (
	"strings"
	"testing"
)

// An aggregate call is extracted into the planner's aggregate columns: its function, its
// argument (a bare column, a qualified or struct path, a quoted name with a dot, an expression
// with literals and parameters), its DISTINCT flag and output name, ARRAY_AGG's null treatment,
// LIMIT and in-call ORDER BY, the shapes the planner refuses (windowed, nested, BIT_AND,
// GROUP_CONCAT, MAX_EVER), and the same call repeated in the list, HAVING and ORDER BY under a
// different spelling; a LIMIT and an OFFSET of a block, as a literal, a parameter or a fault;
// and the grouped aggregates an aggregate index serves. Each statement is planned as the list of
// a plain, a derived, a CTE, a UNION, an EXISTS, an IN, a scalar subquery, a joined and an
// INSERT ... SELECT block. The extraction decides the diagnostics of the aggregate and the name
// the plan gives it, so each statement's SQLSTATE, message, explain and literal-pooled explain
// are pinned.
func TestSelectAggregateClassification(t *testing.T) {
	t.Parallel()
	if len(selectAggCases) < 4000 {
		t.Fatalf("the corpus holds %d statements, want at least 4000", len(selectAggCases))
	}
	indexed := 0
	for _, tc := range selectAggCases {
		if tc.ddl == "a" && containsAggregateIndex(tc.shape) {
			indexed++
		}
	}
	// A corpus whose index schema serves nothing pins no aggregate-index plan.
	if indexed < 400 {
		t.Fatalf("%d statements are served by an aggregate index, want at least 400", indexed)
	}
	for _, tc := range selectAggCases {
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

func containsAggregateIndex(shape string) bool { return strings.Contains(shape, "AggregateIndex") }
