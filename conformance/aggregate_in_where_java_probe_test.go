//go:build bazelrunfiles

package conformance_test

// Measures Java's live behaviour (4.14.2.0 conformance server) for an aggregate
// function in a per-row clause (WHERE, ON, the QUALIFY of a block with no
// aggregate, DML's WHERE), and asserts Go answers the same error.
//
// Java does not refuse such a statement at plan time. It plans it and fails
// evaluating the aggregate on the first row, XXXXX "unable to eval an
// aggregation function with eval()", so every plan-time diagnostic of the
// statement (an unknown column, a type mismatch, an ungrouped column, an
// unsupported operator, a plan decline) comes first, and a source with no rows
// answers an empty result. Go once planned it as a per-row predicate too, and
// failed with a grouping error, 42803, when a row was evaluated.
//
// Go now refuses it after planning, whatever the data. The rows below that Java
// answers where Go refuses are the divergence (DIVERGENCES.md): an empty source,
// and a GROUP BY that an aggregate index serves, where Java answers the index.

import (
	"context"
	"fmt"
	"os"
	"strings"

	"fdb.dev/internal/relational/conformance/plandiff"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("AggregateInWhereJavaProbe", func() {
	It("Go matches Java for an aggregate in WHERE, ON and the other per-row clauses", func() {
		ctx := context.Background()
		tenantName := fmt.Sprintf("aggwhere_%s", uuid.New().String())
		env, err := SetupTenantEnvironment(ctx, sharedContainer, tenantName)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = env.Cleanup(ctx) }()
		srv, err := NewIsolatedJavaInvoker()
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = srv.Close() }()
		javaRunner := plandiff.NewJavaRunnerHTTP(javaBaseURL(srv), env.ClusterFile).(plandiff.SetupRunner)
		clusterFilePath := writeClusterFileToTemp(env.ClusterFile)
		defer os.Remove(clusterFilePath)
		goRunner := plandiff.NewGoSQLSetupRunner(clusterFilePath)

		const tables = "CREATE TABLE T (id BIGINT, a BIGINT, b BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) " +
			"CREATE TABLE E (id BIGINT, a BIGINT, PRIMARY KEY (id)) CREATE TABLE E2 (id BIGINT, a BIGINT, PRIMARY KEY (id)) "
		schemas := []string{
			// 0: an ordered index on g, so Java plans a GROUP BY g.
			tables + "CREATE INDEX t_g AS SELECT g, a FROM T ORDER BY g, a",
			// 1: aggregate indexes, which Java answers a GROUP BY from.
			tables + "CREATE INDEX t_sum AS SELECT g, SUM(a) FROM T GROUP BY g CREATE INDEX t_cnt AS SELECT g, COUNT(*) FROM T GROUP BY g",
		}
		setup := []string{
			"INSERT INTO T VALUES (1, 1, 10, 1, 'x'), (2, NULL, 20, 1, 'y'), (3, 5, 30, 2, NULL), (4, NULL, 40, 2, 'z'), (5, 7, 50, 2, 'w')",
			"INSERT INTO E VALUES (1, 1), (2, 5), (3, 9)",
		}

		const (
			evalErr = "ERR XXXXX: unable to eval an aggregation function with eval()"
			// goWant and javaWant are the leading text of each engine's answer. javaWant
			// is empty when Java must answer what Go does.
			javaPlanDecline = "ERR 0AF00: Cascades planner could not plan query"
		)
		type probe struct {
			name     string
			schema   int
			sql      string
			goWant   string
			javaWant string
		}
		probes := []probe{
			{"control_where", 0, "SELECT id FROM T WHERE a > 1", "[3 5]", ""},
			// WHERE, each aggregate.
			{"where_count_star", 0, "SELECT id FROM T WHERE COUNT(*) > 1", evalErr, ""},
			{"where_count_col", 0, "SELECT id FROM T WHERE COUNT(a) > 1", evalErr, ""},
			{"where_sum", 0, "SELECT id FROM T WHERE SUM(a) > 1", evalErr, ""},
			{"where_min", 0, "SELECT id FROM T WHERE MIN(a) > 1", evalErr, ""},
			{"where_max", 0, "SELECT id FROM T WHERE MAX(a) > 1", evalErr, ""},
			{"where_avg", 0, "SELECT id FROM T WHERE AVG(a) > 1", evalErr, ""},
			{"where_array_agg", 0, "SELECT id FROM T WHERE ARRAY_AGG(a) IS NOT NULL", evalErr, ""},
			// Inside a larger predicate.
			{"where_and", 0, "SELECT id FROM T WHERE a > 1 AND COUNT(*) > 1", evalErr, ""},
			{"where_or", 0, "SELECT id FROM T WHERE a > 1 OR COUNT(*) > 1", evalErr, ""},
			{"where_not", 0, "SELECT id FROM T WHERE NOT (COUNT(*) > 1)", evalErr, ""},
			{"where_arith", 0, "SELECT id FROM T WHERE COUNT(*) + a > 1", evalErr, ""},
			{"where_case", 0, "SELECT id FROM T WHERE CASE WHEN COUNT(*) > 1 THEN true ELSE false END", evalErr, ""},
			{"where_in_list", 0, "SELECT id FROM T WHERE a IN (COUNT(*), 5)", evalErr, ""},
			{"where_between", 0, "SELECT id FROM T WHERE a BETWEEN 1 AND COUNT(*)", evalErr, ""},
			{"where_is_not_null", 0, "SELECT id FROM T WHERE COUNT(*) IS NOT NULL", evalErr, ""},
			{"where_with_select_aggregate", 0, "SELECT COUNT(*) FROM T WHERE COUNT(*) > 1", evalErr, ""},
			{"where_with_select_aggregate_none", 0, "SELECT COUNT(*) FROM T WHERE COUNT(*) > 100", evalErr, ""},
			{"where_distinct", 0, "SELECT DISTINCT g FROM T WHERE COUNT(*) > 1", evalErr, ""},
			{"where_order_by", 0, "SELECT id FROM T WHERE COUNT(*) > 1 ORDER BY id", evalErr, ""},
			// GROUP BY: with an ordered index Java plans it and fails the same way.
			{"where_groupby_sum", 0, "SELECT g FROM T WHERE SUM(a) > 1 GROUP BY g", evalErr, ""},
			{"where_groupby_count", 0, "SELECT g, COUNT(*) FROM T WHERE COUNT(*) > 1 GROUP BY g", evalErr, ""},
			{"where_groupby_sum_beside_sum", 0, "SELECT g, SUM(a) FROM T WHERE SUM(a) > 1 GROUP BY g", evalErr, ""},
			// With an aggregate index Java answers the GROUP BY from the index, so the
			// per-row clause is never evaluated (or it plans no GROUP BY at all).
			{"agg_index_groupby_count", 1, "SELECT g, COUNT(*) FROM T WHERE COUNT(*) > 1 GROUP BY g", evalErr, "[1,2 2,3]"},
			{"agg_index_groupby_sum", 1, "SELECT g, SUM(a) FROM T WHERE SUM(a) > 1 GROUP BY g", evalErr, "[2,12]"},
			{"agg_index_groupby_sum_alone", 1, "SELECT g FROM T WHERE SUM(a) > 1 GROUP BY g", evalErr, javaPlanDecline},
			// A source with no rows: Java never evaluates the aggregate.
			{"empty_table", 0, "SELECT id FROM E2 WHERE COUNT(*) > 1", evalErr, "[]"},
			// The Java runner runs a DML statement as a query, which an empty DELETE answers
			// with 02F01 before evaluating anything; the row-bearing DML below shows the failure.
			{"empty_table_dml_delete", 0, "DELETE FROM E2 WHERE COUNT(*) > 1", evalErr, "ERR 02F01"},
			// ON.
			{"on_count_star", 0, "SELECT T.id FROM T JOIN E ON COUNT(*) > 1", evalErr, ""},
			{"on_sum_with_key", 0, "SELECT T.id FROM T JOIN E ON T.id = E.id AND SUM(T.a) > 1", evalErr, ""},
			{"on_left_join", 0, "SELECT T.id FROM T LEFT JOIN E ON T.id = E.id AND COUNT(*) > 1", evalErr, ""},
			{"on_control", 0, "SELECT T.id FROM T JOIN E ON T.id = E.id AND T.a > 1", "[3]", ""},
			// Another block: a derived table, a CTE, a UNION leg.
			{"derived_where", 0, "SELECT * FROM (SELECT id FROM T WHERE COUNT(*) > 1) q", evalErr, ""},
			{"derived_groupby", 0, "SELECT q.g FROM (SELECT g FROM T WHERE SUM(a) > 1 GROUP BY g) q", evalErr, ""},
			{"derived_outer_where", 0, "SELECT q.id FROM (SELECT id FROM T) q WHERE COUNT(*) > 1", evalErr, ""},
			{"cte_where", 0, "WITH c AS (SELECT id FROM T WHERE COUNT(*) > 1) SELECT id FROM c", evalErr, ""},
			{"union_leg", 0, "SELECT id FROM T WHERE COUNT(*) > 1 UNION ALL SELECT id FROM E", evalErr, ""},
			// A subquery's own WHERE, and the outer query's aggregate inside it.
			{"subquery_where", 0, "SELECT id FROM T WHERE EXISTS (SELECT 1 FROM E WHERE COUNT(*) > 1)", evalErr, ""},
			{"subquery_where_inner_column", 0, "SELECT id FROM T WHERE EXISTS (SELECT 1 FROM E WHERE COUNT(E.a) > 1)", evalErr, ""},
			{"subquery_where_outer_count", 0, "SELECT id FROM T WHERE EXISTS (SELECT 1 FROM E WHERE E.a = COUNT(T.a))", evalErr, ""},
			{"subquery_where_outer_sum", 0, "SELECT id FROM T WHERE EXISTS (SELECT 1 FROM E WHERE E.a > SUM(T.a))", evalErr, ""},
			{"on_with_subquery_where", 0, "SELECT T.id FROM T JOIN E ON T.id = E.id AND EXISTS (SELECT 1 FROM E E2 WHERE COUNT(*) > 1)", evalErr, ""},
			// QUALIFY of a block with no aggregate.
			{"qualify_no_aggregate", 0, "SELECT id FROM T QUALIFY COUNT(*) > 1", evalErr, ""},
			{"qualify_after_where", 0, "SELECT id FROM T WHERE a > 0 QUALIFY COUNT(*) > 1", evalErr, ""},
			// QUALIFY of an aggregated block: Java still fails, Go answers (it is the
			// block's HAVING; DIVERGENCES.md, "QUALIFY after GROUP BY").
			{"qualify_aggregated_select", 0, "SELECT COUNT(*) FROM T QUALIFY COUNT(*) > 1", "[5]", evalErr},
			// DML.
			{"delete_where", 0, "DELETE FROM T WHERE COUNT(*) > 1", evalErr, ""},
			{"update_where", 0, "UPDATE T SET a = 1 WHERE COUNT(*) > 1", evalErr, ""},
			{"insert_select_where", 0, "INSERT INTO E SELECT id + 10, a FROM T WHERE COUNT(*) > 1", evalErr, ""},
			// A plan-time diagnostic comes first. The messages of a few differ by wording
			// (not by this change), so they are compared by SQLSTATE.
			{"first_unknown_column_in_aggregate", 0, "SELECT id FROM T WHERE COUNT(nope) > 1", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_unknown_select_column", 0, "SELECT nope FROM T WHERE COUNT(*) > 1", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_unknown_where_column_after", 0, "SELECT id FROM T WHERE COUNT(*) > 1 AND nope = 1", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_unknown_where_column_before", 0, "SELECT id FROM T WHERE nope = 1 AND COUNT(*) > 1", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_unknown_order_by_column", 0, "SELECT id FROM T WHERE COUNT(*) > 1 ORDER BY nope", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_unknown_having_column", 0, "SELECT g FROM T WHERE COUNT(*) > 1 GROUP BY g HAVING SUM(nope) > 1", "ERR 42703: Attempting to query non existing column NOPE", ""},
			{"first_type_mismatch_after", 0, "SELECT id FROM T WHERE COUNT(*) > 1 AND s = 1", "ERR 42804: The operands of a comparison operator are not compatible.", ""},
			{"first_type_mismatch_before", 0, "SELECT id FROM T WHERE s = 1 AND COUNT(*) > 1", "ERR 42804: The operands of a comparison operator are not compatible.", ""},
			{"first_non_boolean", 0, "SELECT id FROM T WHERE COUNT(*)", "ERR 42804", "ERR 42804"},
			{"first_ungrouped_column", 0, "SELECT g, a FROM T WHERE COUNT(*) > 1 GROUP BY g", "ERR 42803", "ERR 42803"},
			{"first_unknown_table", 0, "SELECT id FROM zz WHERE COUNT(*) > 1", "ERR 42F01", "ERR 42F01"},
			{"first_unknown_function", 0, "SELECT id FROM T WHERE COUNT(*) > 1 AND nofn(a) = 1", "ERR 0AF00", "ERR 0AF00"},
			{"first_distinct_aggregate", 0, "SELECT id FROM T WHERE COUNT(DISTINCT a) > 1", "ERR 0AF00", "ERR 0AF00"},
			{"first_windowed_aggregate", 0, "SELECT id FROM T WHERE COUNT(*) OVER () > 1", "ERR 0AF00", "ERR 0AF00"},
			// SUM over a STRING: Java refuses the aggregate itself (XX000) before the
			// comparison; Go answers the comparison's 42804 first.
			{"first_aggregate_type_error", 0, "SELECT id FROM T WHERE SUM(s) > 1", "ERR 42804", "ERR XX000: unable to encapsulate aggregate operation due to type mismatch(es)"},
			// Legal: an aggregate of a subquery's own select list or HAVING, a HAVING.
			{"legal_subquery_select_aggregate", 0, "SELECT id FROM T WHERE EXISTS (SELECT COUNT(*) FROM E)", "[1 2 3 4 5]", ""},
			{"legal_subquery_select_aggregate_correlated", 0, "SELECT id FROM T WHERE EXISTS (SELECT COUNT(*) FROM E WHERE E.id = T.id)", "[1 2 3 4 5]", ""},
			{"legal_subquery_having", 0, "SELECT id FROM T WHERE EXISTS (SELECT E.id FROM E WHERE E.id = T.id GROUP BY E.id HAVING COUNT(*) > 0)", "[1 2 3]", ""},
			{"legal_correlated_plain", 0, "SELECT id FROM T WHERE EXISTS (SELECT 1 FROM E WHERE E.a > T.a)", "[1 3 5]", ""},
			{"legal_derived_aggregate_output", 0, "SELECT q.n FROM (SELECT COUNT(*) AS n FROM T) q WHERE q.n > 1", "[5]", ""},
			// Java has no scalar subquery; Go does, and an aggregate in its select list is legal.
			{"legal_scalar_subquery_aggregate", 0, "SELECT id FROM T WHERE a > (SELECT MIN(a) FROM E)", "[3 5]", "ERR 42601"},
			{"legal_having", 0, "SELECT g FROM T GROUP BY g HAVING COUNT(*) > 1", "[1 2]", ""},
			{"legal_having_indexed", 1, "SELECT g, COUNT(*) FROM T GROUP BY g HAVING COUNT(*) > 2", "[2,3]", ""},
		}

		var mismatches []string
		for _, p := range probes {
			java := predAggAnswer(javaRunner.RunWithSetup(ctx, schemas[p.schema], setup, p.sql), false)
			goSide := predAggAnswer(goRunner.RunWithSetup(ctx, schemas[p.schema], setup, p.sql), false)
			fmt.Fprintf(GinkgoWriter, "%-42s %s\n      java: %s\n      go:   %s\n", p.name, p.sql, java, goSide)
			if !strings.HasPrefix(goSide, p.goWant) {
				mismatches = append(mismatches, fmt.Sprintf("%s: go answered %s, want %s\n    %s", p.name, goSide, p.goWant, p.sql))
			}
			javaWant := p.javaWant
			if javaWant == "" {
				javaWant = p.goWant
			}
			if !strings.HasPrefix(java, javaWant) {
				mismatches = append(mismatches, fmt.Sprintf("%s: java answered %s, want %s\n    %s", p.name, java, javaWant, p.sql))
			}
		}
		Expect(mismatches).To(BeEmpty(), "the answers moved:\n"+strings.Join(mismatches, "\n"))
	})
})
