package planner

import (
	"fmt"
	"strings"
	"testing"

	api "fdb.dev/internal/relational/relapi"
)

// groupingOracleStatements are statements the planner's own corpus does not hold,
// made from the shapes the grouping check tells apart: each key against each column
// reference, in each clause that a column may be named in.
func groupingOracleStatements() (rewrite, structs []string) {
	keys := []string{"f", "w.f", "f, g", "f + g", "1", "f AS a", "\"F\"", "id, f"}
	refs := []string{"f", "g", "w.f", "w.g", "s", "S.w.g", "\"G\"", "\"g\"", "id", "nope", "w.nope", "zz.f"}
	for _, k := range keys {
		for _, r := range refs {
			rewrite = append(rewrite, clauseStatements("w", k, r)...)
		}
	}
	for _, k := range keys[:4] {
		for _, r := range []string{"f", "g", "h.f", "h.g", "w.g", "h.nope", "id"} {
			for _, s := range clauseStatements("w", k, r)[:4] {
				rewrite = append(rewrite, "SELECT id FROM h WHERE EXISTS ("+s+")")
			}
		}
	}
	skeys := []string{"n.sk", "sk", "n", "n.dp.sk", "\"a.b\"", "nt.\"a.b\"", "a.n.sk"}
	srefs := []string{"n.sk", "sk", "n", "n.co", "n.dp.sk", "n.dp.co", "\"a.b\"", "\"x.y\"", "nt.\"a.b\"", "nt.n.sk", "a.n.sk", "n.nope"}
	for _, from := range []string{"nt", "nt a"} {
		for _, k := range skeys {
			for _, r := range srefs {
				structs = append(structs, clauseStatements(from, k, r)...)
			}
		}
	}
	return rewrite, structs
}

// clauseStatements names ref in each clause of a block over from, grouped by key.
func clauseStatements(from, key, ref string) []string {
	base := fmt.Sprintf("FROM %s GROUP BY %s", from, key)
	out := []string{
		fmt.Sprintf("SELECT %s %s", ref, base),
		fmt.Sprintf("SELECT 1 %s HAVING %s > 1", base, ref),
		fmt.Sprintf("SELECT 1 %s ORDER BY %s", base, ref),
		fmt.Sprintf("SELECT 1 %s QUALIFY %s > 1", base, ref),
		fmt.Sprintf("SELECT %s + 1 %s", ref, base),
		fmt.Sprintf("SELECT 1 %s HAVING SUM(%s) > 1", base, ref),
		fmt.Sprintf("SELECT 1 %s ORDER BY SUM(%s)", base, ref),
		fmt.Sprintf("SELECT 1 %s ORDER BY %s + 1", base, ref),
		fmt.Sprintf("SELECT 1 %s HAVING %s > 1 ORDER BY %s QUALIFY %s > 1", base, ref, ref, ref),
	}
	if !strings.ContainsAny(ref, ".\"") {
		out = append(out, fmt.Sprintf("SELECT 1 AS %s %s ORDER BY %s", ref, base, ref))
	}
	return out
}

// TestGroupingOracle plans the planner's diagnostic corpora and the statements of
// groupingOracleStatements one after the other, with the oracle on, and requires
// that it judged them and found no difference. It is not parallel, so no other
// test's checks are among the ones it counts.
func TestGroupingOracle(t *testing.T) {
	oracle.mu.Lock()
	calls0, mismatches0 := oracle.calls, len(oracle.mismatches)
	oracle.mu.Unlock()

	planned := 0
	for _, corpus := range [][]diagnosticOrderCase{
		groupingCheckDiagnosticOrder, havingDiagnosticOrder, groupByDiagnosticOrder, aggregateOperandDiagnosticOrder, joinOnDiagnosticOrder,
	} {
		for _, tc := range corpus {
			sql, args := splitStatementArgs(tc.sql)
			planOutcomeWithArgs(sql, args)
			planned++
		}
	}
	for _, tc := range groupingCheckStructDiagnosticOrder {
		sql, args := splitStatementArgs(tc.sql)
		_, _ = PlanPhysicalForTestWithArgs(sql, groupingStructDDL, args, nil, nil, nil)
		planned++
	}
	rewrite, structs := groupingOracleStatements()
	for _, sql := range rewrite {
		planOutcome(sql)
		planned++
	}
	for _, sql := range structs {
		_, _ = PlanPhysicalForTestWithArgs(sql, groupingStructDDL, nil, nil, nil, nil)
		planned++
	}

	oracle.mu.Lock()
	calls, mismatches := oracle.calls-calls0, oracle.mismatches[mismatches0:]
	oracle.mu.Unlock()
	t.Logf("%d statements planned, %d grouping checks judged by the oracle", planned, calls)
	if calls < planned/3 {
		t.Errorf("the oracle judged %d checks of %d statements: the statements no longer reach the check", calls, planned)
	}
	for _, m := range mismatches[:min(len(mismatches), 10)] {
		t.Errorf("the oracle and the check part: %s", m)
	}
}

// TestGroupingOracleSeesADisagreement shows that the oracle is no vacuous
// comparison: a check that ends otherwise than the legacy one is reported.
func TestGroupingOracleSeesADisagreement(t *testing.T) {
	_, err := PlanPhysicalForTest("SELECT f FROM w GROUP BY f HAVING g > 1", rewriteDDL, nil)
	if code, _ := outcomeOf(err); code != "42803" {
		t.Fatalf("the statement ended in %q, want 42803", code)
	}
	oracle.mu.Lock()
	s, ok := oracle.samples["42803"]
	oracle.mu.Unlock()
	if !ok {
		t.Fatal("the oracle kept no check that ended in 42803")
	}
	legacy := legacyJudgeGrouping(s.sq, s.md, s.resolver)
	if legacy == nil {
		t.Fatal("the legacy check accepts a block the check refused")
	}
	if diff := oracle.check(s, legacy); diff != "" {
		t.Errorf("the legacy verdict was reported as a disagreement: %s", diff)
	}
	for name, wrong := range map[string]error{
		"no error":      nil,
		"another error": api.NewError(api.ErrCodeUndefinedColumn, "Attempting to query non existing column G"),
	} {
		if oracle.check(s, wrong) == "" {
			t.Errorf("a check that ended in %s was not reported", name)
		}
	}
}
