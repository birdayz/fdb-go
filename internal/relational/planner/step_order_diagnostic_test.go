package planner

import (
	_ "embed"
	"encoding/json"
	"strings"
	"testing"
)

// A block's references are validated and bound by one list of steps after it is
// built: the unknown-function check, the stars, the projection's columns, the
// ORDER BY, GROUP BY, aggregate and grouping validations, the ON clauses, the
// aggregate, the projection, HAVING, the sort and the WHERE. The visitor runs the
// list for the top-level block, a derived table, a CTE, an EXISTS and a scalar
// subquery, and a parenthesized UNION branch; the builder runs it for the
// unparenthesized right branch of a UNION ALL and for the SELECT of an INSERT.
// The outcome of statements is pinned here for each of those contexts: the
// SQLSTATE and message each ends in and, for one that plans, its explain (and the
// literal-pooled plan where that differs). A statement is a block holding one
// fault, or two faults of different clauses, wrapped in the context, or a block
// holding one fault inside a context whose enclosing block holds another. The
// "quirk" statements are the ones that tell the two builders' steps apart, each in
// the contexts of both: a CAST with no cast defined, an EXISTS nested in a select
// item, a WHERE that cannot be walked beside a QUALIFY, and an ON-clause EXISTS
// over a CTE. They end alike in every context, but for ten INSERT rows whose WHERE
// is left a text-only filter (the INSERT is built, and the translation that
// declines the filter is not run here; qualify_where_pins.jsonl pins it through
// the body) and two unparenthesized UNION ALL rows whose ORDER BY or GROUP BY the
// union reads differently. Each line of testdata/step_order.jsonl is [name, sql,
// code, message, shape, pooled].
//
//go:embed testdata/step_order.jsonl
var stepOrderData string

func TestPostBuildStepOrder(t *testing.T) {
	t.Parallel()
	var cases []projectionCase
	for _, line := range strings.Split(strings.TrimSpace(stepOrderData), "\n") {
		var f [6]string
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("corpus line %q: %v", line, err)
		}
		cases = append(cases, projectionCase{name: f[0], sql: f[1], ddl: "p", code: f[2], message: f[3], shape: f[4], pooled: f[5]})
	}
	if len(cases) < 4400 {
		t.Fatalf("the corpus holds %d statements, want at least 4400", len(cases))
	}
	runStarCases(t, cases)
}
