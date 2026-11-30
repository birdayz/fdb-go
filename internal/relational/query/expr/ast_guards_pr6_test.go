package expr_test

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The EXISTS guards over an AST answer what the ones over the parse tree do, on
// every expression of every statement and on the statements, including the
// quirks: an IN is a boundary in every form, and the WHERE clauses of a derived
// table, a CTE and an EXISTS are the statement's.
func TestASTExistsGuardsMatchTheParseTreeGuards(t *testing.T) {
	t.Parallel()
	var tally exprshadow.GuardTally
	for _, sql := range exprshadow.GuardStatements {
		for _, d := range exprshadow.CompareExistsGuards(sql, &tally) {
			t.Error(d)
		}
	}
	t.Logf("%+v", tally)
	// Every arm of every guard answered both ways: the guards would pass vacuously
	// over statements that every one of them rejects, or accepts.
	if tally.Unpaired != 0 || tally.ExistsTrue < 150 || tally.ExistsFalse < 150 || tally.SubqueryTrue < 100 || tally.SubqueryFalse < 150 ||
		tally.ScalarPositionTrue < 100 || tally.ScalarPositionFalse < 150 || tally.AnyWhereTrue < 30 || tally.AnyWhereFalse < 30 {
		t.Errorf("the statements reach the guards too rarely: %+v", tally)
	}
}
