package exprshadow

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"fdb.dev/internal/relational/query/expr"
)

// TestFuzzWalksTheYamsqlCorpus runs the fuzz's checker over the whole yamsql
// corpus, each statement as it is and with token mutations, so the fast lane
// walks every family the corpus reaches without a fuzzing engine. It is not
// parallel: the harness's observer and tallies are process-wide.
func TestFuzzWalksTheYamsqlCorpus(t *testing.T) {
	cases, schemas := loadFuzzCorpus(t)
	t.Cleanup(func() {
		Uninstall()
		Reset()
	})
	tally := newFuzzTally()
	start := time.Now()
	// EXPR_FUZZ_MUTANTS widens the mutation campaign of a local run.
	mutants := 2
	if v, err := strconv.Atoi(os.Getenv("EXPR_FUZZ_MUTANTS")); err == nil && v > mutants {
		mutants = v
	}
	for i, c := range cases {
		for k := range mutants + 1 {
			mut := uint32(0)
			if k > 0 {
				mut = uint32(i)*2654435761 + uint32(k)*40503
			}
			t.Run(fmt.Sprintf("%d/%d", i, mut), func(t *testing.T) {
				checkFuzzInput(t, schemas[c.schema], mutateStatement(c.sql, mut), tally)
			})
		}
	}
	t.Logf("%s%d statements in %v", tally, len(cases), time.Since(start))
	if t.Failed() {
		return
	}
	// The population is not vacuous: most statements parse, the mutants too, the
	// planner's locator and the bridge agree on a great many expression contexts of
	// every kind of statement the corpus carries, and the AST walker made a great
	// many walks. Every context pairs: the unpaired ones the check excuses are only
	// the never planned kinds', and there are none.
	if tally.inputs < (mutants+1)*len(cases) || tally.parsed < len(cases) || tally.lowered < tally.parsed*9/10 ||
		tally.walks < 50000 {
		t.Errorf("the corpus run is too small to mean anything:\n%s", tally)
	}
	if want := tally.contexts - tally.outcomeCount(Paired); want != 0 && len(neverPlanned) == 0 {
		t.Errorf("%d expression contexts are unpaired, and no statement kind is never planned:\n%s", want, tally)
	}
	for stmt, floor := range map[string]int{
		"SelectStatement":                            20000,
		"DmlStatement/InsertStatement":               10000,
		"DmlStatement/UpdateStatement":               400,
		"DmlStatement/DeleteStatement":               150,
		"DdlStatement/CreateSchemaTemplateStatement": 1000,
	} {
		if n := tally.outcomes[outcomeKey{Paired, stmt}]; n < floor {
			t.Errorf("only %d paired contexts of %s, want at least %d:\n%s", n, stmt, floor, tally)
		}
	}
	for _, fam := range expr.PortedFamilies() {
		if n := tally.hitsOf(fam); n < 20 {
			t.Errorf("family %q reached %d times over the corpus, want at least 20:\n%s", fam, n, tally)
		}
	}
}
