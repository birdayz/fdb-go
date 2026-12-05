package planner

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The SELECT pins record SQLSTATE and message or ordinary and pooled physical
// explain. The historical INSERTs use the unbound logical builder to isolate
// source-block diagnostics; their explicit target column lists are not
// supported by physical INSERT … SELECT. TestSelectAggregatePagedContexts
// separately pins bound physical INSERT, scalar subplans, and IN rejection.
func TestSelectAggregateClassification(t *testing.T) {
	t.Parallel()
	if err := checkSelectAggregateCoverage(selectAggCases, pagedAggregateCases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range selectAggCases {
		name := tc.name
		historicalInsert, err := checkHistoricalAggregateInsert(tc)
		if err != nil {
			t.Fatal(err)
		}
		if historicalInsert {
			name = "historical_unbound_logical/" + name
		}
		t.Run(name, func(t *testing.T) {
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

func checkHistoricalAggregateInsert(tc projectionCase) (bool, error) {
	text, args := splitStatementArgs(tc.sql)
	if !projectionIsInsert(text) {
		return false, nil
	}
	if len(args) != 0 || tc.shape != "" || tc.pooled != "" {
		return true, fmt.Errorf("historical logical INSERT must not claim arguments or a physical plan: %s", tc.sql)
	}
	return true, nil
}

func TestHistoricalAggregateInsertDetection(t *testing.T) {
	t.Parallel()
	const body = " INTO h(id) SELECT COUNT(*) FROM w"
	for _, prefix := range []string{"INSERT", "insert", " \n\tInSeRt"} {
		tc := projectionCase{sql: prefix + body, ddl: "a"}
		if historical, err := checkHistoricalAggregateInsert(tc); !historical || err != nil {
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
			if historical, err := checkHistoricalAggregateInsert(bad); !historical || err == nil {
				t.Errorf("guard accepted a bound or physical claim: %+v", bad)
			}
		}
	}
	// Never mistake EXPLAIN INSERT for an admitted logical-only fixture.
	explain := "EXPLAIN INSERT" + body
	if projectionIsInsert(explain) {
		t.Fatalf("%q took the historical INSERT path", explain)
	}
	if code, _, shape, pooled := projectionOutcome(explain, "p"); code == "" || shape != "" || pooled != "" {
		t.Fatalf("%q produced an unsupported plan claim: %q, %q, %q", explain, code, shape, pooled)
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
