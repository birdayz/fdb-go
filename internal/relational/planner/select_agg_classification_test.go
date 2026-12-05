package planner

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/parser"
)

// Historical INSERTs use the unbound logical builder to isolate source diagnostics.
// Their explicit target column lists are not supported by physical INSERT … SELECT.
func TestSelectAggregateClassification(t *testing.T) {
	t.Parallel()
	if err := checkSelectAggregateCoverage(selectAggCases, pagedAggregateCases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range selectAggCases {
		name := tc.name
		text, args := splitStatementArgs(tc.sql)
		historicalInsert, err := checkHistoricalAggregateInsert(tc, text, len(args) != 0)
		if err != nil {
			t.Fatal(err)
		}
		if historicalInsert {
			name = "historical_unbound_logical/" + name
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			code, message, shape, pooled := projectionOutcomeForStatement(text, tc.ddl, args, historicalInsert)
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

// Require parser.Lex to accept the fixture before deciding which path it pins.
func checkHistoricalAggregateInsert(tc projectionCase, text string, hasArgs bool) (bool, error) {
	insert, err := projectionIsInsert(text)
	if err != nil {
		return false, fmt.Errorf("cannot classify aggregate fixture %q: %w", tc.sql, err)
	}
	if !insert {
		return false, nil
	}
	if hasArgs || tc.shape != "" || tc.pooled != "" {
		return true, fmt.Errorf("historical logical INSERT must not claim arguments or a physical plan: %s", tc.sql)
	}
	return true, nil
}

func TestHistoricalAggregateInsertDetection(t *testing.T) {
	t.Parallel()
	const body = " INTO h(id) SELECT COUNT(*) FROM w"
	check := func(tc projectionCase) (bool, error) {
		text, args := splitStatementArgs(tc.sql)
		return checkHistoricalAggregateInsert(tc, text, len(args) != 0)
	}
	for _, prefix := range []string{"INSERT", "insert", " \n\tInSeRt", "-- SELECT\n/* outer /* nested */ */ insert"} {
		tc := projectionCase{sql: prefix + body, ddl: "a"}
		if historical, err := check(tc); !historical || err != nil {
			t.Fatalf("%q not admitted as a historical logical INSERT: %v", tc.sql, err)
		}
		if code, message, shape, pooled := projectionOutcome(tc.sql, tc.ddl); code != "" || message != "" || shape != "" || pooled != "" {
			t.Fatalf("%q did not take the successful logical-only path: %q, %q, %q, %q", tc.sql, code, message, shape, pooled)
		}
		for _, bad := range []projectionCase{
			{sql: prefix + " INTO h(id) SELECT COUNT(*) FROM w LIMIT ?|3"},
			{sql: tc.sql, shape: "Insert(H, …)"},
			{sql: tc.sql, pooled: "Insert(H, …)"},
		} {
			if historical, err := check(bad); !historical || err == nil {
				t.Errorf("guard accepted a bound or physical claim: %+v", bad)
			}
		}
	}
	explain := "/* INSERT */ EXPLAIN INSERT" + body
	if historical, err := check(projectionCase{sql: explain}); historical || err != nil {
		t.Fatalf("%q should stay on the physical path: %v", explain, err)
	}
	if code, _, shape, pooled := projectionOutcome(explain, "p"); code == "" || shape != "" || pooled != "" {
		t.Fatalf("%q produced an unsupported plan claim: %q, %q, %q", explain, code, shape, pooled)
	}

	for _, tc := range []struct {
		sql        string
		lexerFault bool
	}{
		{"INSERT" + body + " WHERE (", false},
		{"INSERT" + body + " /*", true},
	} {
		if historical, err := check(projectionCase{sql: tc.sql}); historical != !tc.lexerFault || (err != nil) != tc.lexerFault {
			t.Errorf("%q: historical=%t, guard error=%v, lexer fault=%t", tc.sql, historical, err, tc.lexerFault)
		}
		_, err := parser.Parse(tc.sql)
		wantCode, wantMessage := outcomeOf(err)
		if wantCode != "42601" || wantMessage == "" {
			t.Fatalf("%q is not a syntax failure: %v", tc.sql, err)
		}
		if code, message, shape, pooled := projectionOutcome(tc.sql, "p"); code != wantCode || message != wantMessage || shape != "" || pooled != "" {
			t.Errorf("%q: want parser diagnostic without a plan, got %q, %q, %q, %q", tc.sql, code, message, shape, pooled)
		}
	}
}

func checkSelectAggregateCoverage(corpus []projectionCase, paged []pagedAggregateCase) error {
	if len(corpus) < 4000 {
		return fmt.Errorf("the corpus holds %d statements, want at least 4000", len(corpus))
	}
	indexed := 0
	for _, tc := range corpus {
		if tc.ddl == "a" && containsAggregateIndex(tc.shape) {
			indexed++
		}
	}
	if indexed < 400 {
		return fmt.Errorf("%d statements are served by an aggregate index, want at least 400", indexed)
	}
	// Count whole statements, not inner parses or a SCALAR_SUBQUERY handle
	// with no physical inner plan. The case tests verify these expected pins.
	refusedIn, physicalScalar := 0, 0
	for _, tc := range paged {
		switch tc.context {
		case aggRefusedIn:
			if tc.code == "0AF00" && tc.message != "" {
				refusedIn++
			}
		case aggScalar:
			if tc.code == "" && tc.message == "" && tc.shape != "" && tc.inner != "" {
				physicalScalar++
			}
		}
	}
	if refusedIn < 2 {
		return fmt.Errorf("%d bound IN-subquery rejections, want at least 2", refusedIn)
	}
	if physicalScalar < 2 {
		return fmt.Errorf("%d successful scalar statements with physical subplans, want at least 2", physicalScalar)
	}
	return nil
}

func containsAggregateIndex(shape string) bool { return strings.Contains(shape, "AggregateIndex") }

func TestSelectAggregateCoverage(t *testing.T) {
	t.Parallel()
	unindexed := slices.Clone(selectAggCases)
	for i := range unindexed {
		unindexed[i].shape = ""
	}
	noIn := slices.DeleteFunc(slices.Clone(pagedAggregateCases), func(tc pagedAggregateCase) bool {
		return tc.context == aggRefusedIn
	})
	noScalarSubplans := slices.Clone(pagedAggregateCases)
	for i := range noScalarSubplans {
		noScalarSubplans[i].inner = ""
	}
	for _, tc := range []struct {
		name   string
		corpus []projectionCase
		paged  []pagedAggregateCase
		want   string
	}{
		{"complete", selectAggCases, pagedAggregateCases, ""},
		{"empty", nil, nil, "the corpus holds 0 statements, want at least 4000"},
		{"too_small", make([]projectionCase, 3999), pagedAggregateCases, "the corpus holds 3999 statements, want at least 4000"},
		{"no_aggregate_index", unindexed, pagedAggregateCases, "0 statements are served by an aggregate index, want at least 400"},
		{"no_in_rejections", selectAggCases, noIn, "0 bound IN-subquery rejections, want at least 2"},
		{"scalar_handles_only", selectAggCases, noScalarSubplans, "0 successful scalar statements with physical subplans, want at least 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			if err := checkSelectAggregateCoverage(tc.corpus, tc.paged); err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("coverage verdict = %q, want %q", got, tc.want)
			}
		})
	}
}
