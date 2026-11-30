package parse_test

import (
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The structural EXISTS guards over an AST answer what the ones over the parse
// tree do, on every expression of every statement of the corpora and on the
// statements themselves: the targeted shapes, the vendored yamsql corpus and the
// committed repository sample.
func TestExistsGuardsOverAnASTMatchTheParseTreeGuardsOverTheCorpora(t *testing.T) {
	t.Parallel()
	sqls := slices.Clone(targetedSQL)
	sqls = append(sqls, exprshadow.GuardStatements...)
	for _, s := range loadCorpus(t) {
		sqls = append(sqls, s.sql)
	}
	for _, chunk := range strings.Split(readRepoCorpus(t), "\n----8<----\n") {
		if chunk = strings.TrimSpace(chunk); chunk != "" {
			sqls = append(sqls, chunk)
		}
	}
	var tally exprshadow.GuardTally
	var diffs []string
	for _, sql := range sqls {
		diffs = append(diffs, exprshadow.CompareExistsGuards(sql, &tally)...)
	}
	t.Logf("%d statements, %+v", len(sqls), tally)
	if n := len(diffs); n > 0 {
		t.Fatalf("%d disagreements (first %d):\n%s", n, min(n, 10), strings.Join(diffs[:min(n, 10)], "\n"))
	}
	// The corpora reach each guard with both answers, on a population that is not
	// small, so that agreement is not the agreement of a constant.
	if tally.Statements < 3400 || tally.Exprs < 17000 || tally.Unpaired != 0 {
		t.Errorf("population: %+v", tally)
	}
	if tally.ExistsTrue < 500 || tally.SubqueryTrue < 200 || tally.ScalarPositionTrue < 100 || tally.AnyWhereTrue < 50 ||
		tally.ExistsFalse < 10000 || tally.SubqueryFalse < 10000 || tally.ScalarPositionFalse < 10000 || tally.AnyWhereFalse < 2500 {
		t.Errorf("answers: %+v", tally)
	}
}
