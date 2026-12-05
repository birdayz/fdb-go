package planner

import (
	"flag"
	"fmt"
	"io"
	"os"
	"testing"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/testinstruments/querycensus"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// TestMain runs this package's corpus under the qualifier recovery census — the
// THIRD harness for it, and the one whose absence was a measured hole rather
// than an oversight.
//
// WHY THIS PACKAGE NEEDS ITS OWN, established by probe and not by argument. The
// census shipped with two harnesses, the real-FDB SQL suite and the translator
// corpus, and both reported the same reassuring shape at three sites: the split
// arms are reached, and they never manufacture anything. A PANIC wired into
// those arms and run at this package's reach refuted two of those readings
// immediately:
//
//   - the derived-unnest source split's DOTTED arm, reported bare 13 / dotted 0
//     over the SQL corpus, is driven here by TestDerivedUnnest_QualifiedPassthrough
//     with the source `TD.ARR`.
//   - the display-label PARENTHESIS HEURISTIC, reported 0 over 750 SQL-corpus
//     calls — the reading that would have made it deletable — fires here on the
//     aggregate label `MAX(E.SALARY)`. Without the guard that label's display
//     name is stripped to `SALARY)`.
//
// Neither is exotic. Both are ordinary SQL that this package plans directly
// through the generator without going near the driver, and the lesson is the
// one the census header already states about its own zeros: a zero is a fact
// about the CORPUS until some corpus that could contradict it has run. Two
// corpora agreeing is not two pieces of evidence when both are blind in the same
// direction.
//
// The census counters are package-scoped in values and Go orders no tests, so
// the assertion belongs after m.Run() and nowhere else.
func TestMain(m *testing.M) {
	querycensus.ResetQualifierRecoveryCensus()
	querycensus.SetLegIdentityCensusEnabled(true)
	exprshadow.Install()
	installGroupingOracle()
	installStarOracle()
	installSortOracle()
	installListOracle()
	installAggOracle()
	code := m.Run()
	querycensus.SetLegIdentityCensusEnabled(false)

	if failed := assertPlannerQualifierRecoveryCensus(os.Stderr); failed && code == 0 {
		code = 1
	}
	if assertGroupingOracle(os.Stderr) && code == 0 {
		code = 1
	}
	if assertStarOracle(os.Stderr) && code == 0 {
		code = 1
	}
	if assertSortOracle(os.Stderr) && code == 0 {
		code = 1
	}
	if assertListOracle(os.Stderr) && code == 0 {
		code = 1
	}
	if assertAggOracle(os.Stderr) && code == 0 {
		code = 1
	}
	code = plannerShadowLane.Finish(code)
	os.Exit(code)
}

// plannerShadowLane is what this package's tests must reach in the expr walker
// harness: every walk is of the AST expression the harness's own pairing finds,
// and no context lacks one (the floors hold over any -test.run population), the
// walker is reached, and the package's tests define and call macros, so macro
// body walks are reached, in the shapes below. The others (XOR, and IN over a
// column, a parameter or a subquery) are not written by any test here, and the
// expr package's tests walk them.
var plannerShadowLane = exprshadow.Lane{
	Name: "exprshadow_planner", MinCalls: 3500, MinBlocks: 1400, FamilyHits: 1,
	// The cells this package's corpus does not reach.
	Exempt: []exprshadow.FloorExemption{
		{Kind: expr.WalkKindPredicate, Family: "subscript"},
		{Kind: expr.WalkKindExpression, Family: "subscript"},
		{Kind: expr.WalkKindProjection, Family: "subscript"},
	},
	Macros: exprshadow.MacroFloor{
		MinCalls: 200,
		Shapes: []string{
			expr.MacroShapePlain, expr.MacroShapeAnd, expr.MacroShapeOr, expr.MacroShapeNot, expr.MacroShapeExists, expr.MacroShapeCompare,
			expr.MacroShapeIsNull, expr.MacroShapeIsBool, expr.MacroShapeInList, expr.MacroShapeLike, expr.MacroShapeBetween, expr.MacroShapeCase,
			expr.MacroShapeParen,
		},
	},
}

// plannerQualifierRecoveryFloors watches collapse at the live sites reached by
// this corpus. Derived UNNEST, projection-scope classification and the
// display-label strip are fully retired and forbid all calls independently of
// these floors.
var plannerQualifierRecoveryFloors = querycensus.QualifierRecoveryFloors{
	Calls: [6]int{
		values.QualRecSiteExistsSortSplit: 3,
		values.QualRecSiteProjQualVsScan:  2,
	},
	Split: [6]int{
		values.QualRecSiteExistsSortSplit: 3,
		values.QualRecSiteProjQualVsScan:  2,
	},
}

// plannerQualifierRecoveryRetiredSplit names the sites whose splitting arm is
// gone from the tree rather than merely unreached here. Their alarm is inverted:
// any split is the arm coming back.
//
//   - recursiveRemap: querycensus.RecordQualifierRecovery is not called with this site
//     anywhere in non-test sources.
var plannerQualifierRecoveryRetiredSplit = func() (r [6]bool) {
	r[values.QualRecSiteRecursiveRemap] = true
	return r
}()

// qualifierRecoveryNegativeControls is every DIVERGED witness this package's
// test FIXTURES deliberately drive.
//
// They exist because the census asserts DIVERGED at ZERO, and a zero nothing has
// shown could be non-zero is not a measurement. Each is an asserted reach of the
// bucket in qualifier_recovery_wiring_test.go — the pin for the planner site
// whose dotted classes no corpus populates.
//
// The residual is stated rather than smoothed: a REAL divergence spelled exactly
// like one of these is absorbed, because witnesses dedup by spelling. That is
// why each is listed with the fixture that drives it — a new anomaly at a new
// spelling, which is what a producer change looks like, cannot hide.
var qualifierRecoveryNegativeControls = map[values.QualifierRecoverySite]map[string]struct{}{
	values.QualRecSiteProjQualVsScan: {
		`"T.COL" vs identity "<unqualified>"`: {},
	},
}

// assertPlannerQualifierRecoveryCensus checks this corpus's dark-splitter
// census, dropping the population floors when -test.run narrows the corpus. The
// DIVERGED walk and the saturation guards still run — they are defects over any
// population — while the floors describe the unfiltered suite.
func assertPlannerQualifierRecoveryCensus(w io.Writer) bool {
	floors := &plannerQualifierRecoveryFloors
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "qualifier recovery census: population floors NOT checked "+
			"(-test.run=%q narrowed the corpus). The DIVERGED walk and the witness "+
			"saturation guards still run, over whatever population this filter reached.\n",
			f.Value.String())
		floors = nil
	}
	return querycensus.AssertQualifierRecoveryCensus(w, &querycensus.QualifierRecoveryExpectations{
		Floors:          floors,
		AllowedDiverged: qualifierRecoveryNegativeControls,
		RetiredSplit:    plannerQualifierRecoveryRetiredSplit,
		RetiredCalls: [6]bool{
			values.QualRecSiteDerivedUnnestSource: true,
			values.QualRecSiteProjScopeClassify:   true,
			values.QualRecSiteDisplayLabelStrip:   true,
		},
	}, "planner corpus")
}
