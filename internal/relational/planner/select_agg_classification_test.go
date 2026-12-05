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
		if strings.HasPrefix(tc.sql, "INSERT ") {
			name = "historical_unbound_logical/" + name
			if _, args := splitStatementArgs(tc.sql); len(args) != 0 || tc.shape != "" || tc.pooled != "" {
				t.Fatalf("historical logical INSERT must not claim arguments or a physical plan: %s", tc.sql)
			}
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
