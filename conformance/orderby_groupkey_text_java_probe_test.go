//go:build bazelrunfiles

package conformance_test

// An ORDER BY expression over a GROUP BY is matched to a group key by what it
// computes, and a string literal is data: CASE WHEN S = 'PQ' is not the key
// CASE WHEN S = 'pq'. Go matched them by case-folded text.
//
// Java (QueryVisitor.visitSimpleTable → OrderByExpression.pullUp) rewrites each
// sub-value of the ORDER BY expression through the GROUP BY result value by
// structural value equality, where two literals are equal only when their
// values are. It raises no grouping error for a value that does not match: the
// value stays correlated to the pre-grouping quantifier and the planner cannot
// plan it (0AF00 UnableToPlanException). Java also cannot plan ANY computed group key
// with the schemas available here: an index cannot be defined on a CASE
// expression ("cannot map pick(…) to a key expression"), and GROUP BY needs an
// ordered scan. So the live Java column below is 0AF00 for every computed key,
// the identical expression included, and matches only on plain columns.
//
// The Go column is the pinned contract: the identical expression (any keyword,
// unquoted-identifier and whitespace spelling) is the key; a literal that
// differs in case is not, and is the 42803 Go already raises for any ORDER BY
// expression outside the GROUP BY (Java: 0AF00, the same unresolved reference).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"fdb.dev/internal/relational/conformance/plandiff"
	"fdb.dev/internal/relational/relapi"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OrderByGroupKeyTextJavaProbe", func() {
	It("matches an ORDER BY expression to a group key exactly where literal case matters", func() {
		ctx := context.Background()
		env, err := SetupTenantEnvironment(ctx, sharedContainer, "obgk_"+uuid.NewString())
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = env.Cleanup(ctx) }()
		srv, err := NewIsolatedJavaInvoker()
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = srv.Close() }()
		javaRunner := plandiff.NewJavaRunnerHTTP(javaBaseURL(srv), env.ClusterFile).(plandiff.SetupRunner)
		clusterFile := writeClusterFileToTemp(env.ClusterFile)
		defer os.Remove(clusterFile)
		goRunner := plandiff.NewGoSQLSetupRunner(clusterFile)

		const schema = "CREATE TABLE T (ID BIGINT, S STRING, PRIMARY KEY (ID)) " +
			"CREATE INDEX T_S AS SELECT S FROM T ORDER BY S"
		setup := []string{"INSERT INTO T VALUES (1, 'pq'), (2, 'pq'), (3, 'PQ'), (4, 'xx')"}
		render := func(r plandiff.RunResult) string {
			if r.Err != nil {
				var je *plandiff.JavaError
				var ge *api.Error
				if errors.As(r.Err, &je) {
					return "ERR " + je.SQLState
				}
				if errors.As(r.Err, &ge) {
					return "ERR " + string(ge.Code)
				}
				return "ERR " + r.Err.Error()
			}
			rows := make([]string, 0, len(r.Rows.Rows))
			for _, row := range r.Rows.Rows {
				rows = append(rows, fmt.Sprint(row))
			}
			return strings.Join(rows, " ")
		}
		const key = "CASE WHEN S = 'pq' THEN 1 ELSE 0 END"
		const unplannable = "ERR 0AF00"
		var mismatches []string
		for _, c := range []struct{ name, sql, java, goWant string }{
			{
				"plain_group_only", "SELECT S, COUNT(*) FROM T GROUP BY S",
				"[PQ 1] [pq 2] [xx 1]", "[PQ 1] [pq 2] [xx 1]",
			},
			{
				"plain_column_identifier_case", "SELECT S, COUNT(*) FROM T GROUP BY S ORDER BY s DESC",
				"[xx 1] [pq 2] [PQ 1]", "[xx 1] [pq 2] [PQ 1]",
			},
			{
				"order_by_non_group_column", "SELECT S, COUNT(*) FROM T GROUP BY S ORDER BY ID",
				unplannable, "ERR 42803",
			},
			{
				"computed_group_key_only", "SELECT " + key + ", COUNT(*) FROM T GROUP BY " + key,
				unplannable, "[0 2] [1 2]",
			},
			{
				"same_expression", "SELECT " + key + ", COUNT(*) FROM T GROUP BY " + key + " ORDER BY " + key + " DESC",
				unplannable, "[1 2] [0 2]",
			},
			{
				"same_expression_other_spelling", "SELECT " + key + ", COUNT(*) FROM T GROUP BY " + key +
					" ORDER BY case when s='pq' then 1 else 0 end DESC",
				unplannable, "[1 2] [0 2]",
			},
			{
				"literal_case_differs", "SELECT " + key + ", COUNT(*) FROM T GROUP BY " + key +
					" ORDER BY CASE WHEN S = 'PQ' THEN 1 ELSE 0 END",
				unplannable, "ERR 42803",
			},
			{
				"literal_case_differs_key_not_selected", "SELECT COUNT(*) FROM T GROUP BY " + key +
					" ORDER BY CASE WHEN S = 'PQ' THEN 1 ELSE 0 END",
				unplannable, "ERR 42803",
			},
			{
				"expression_of_group_column", "SELECT S, COUNT(*) FROM T GROUP BY S ORDER BY CASE WHEN S = 'pq' THEN 1 ELSE 0 END",
				unplannable, "[PQ 1] [xx 1] [pq 2]",
			},
			{
				"two_order_keys_differing_in_literal_case", "SELECT ID FROM T ORDER BY " + key +
					", CASE WHEN S = 'PQ' THEN 1 ELSE 0 END",
				unplannable, "[4] [3] [1] [2]",
			},
		} {
			j := render(javaRunner.RunWithSetup(ctx, schema, setup, c.sql))
			g := render(goRunner.RunWithSetup(ctx, schema, setup, c.sql))
			GinkgoWriter.Printf("OBGK %s\n  java %s\n  go   %s\n", c.name, j, g)
			if j != c.java {
				mismatches = append(mismatches, fmt.Sprintf("%s: java %s, want %s", c.name, j, c.java))
			}
			if g != c.goWant {
				mismatches = append(mismatches, fmt.Sprintf("%s: go %s, want %s", c.name, g, c.goWant))
			}
		}
		Expect(mismatches).To(BeEmpty(), strings.Join(mismatches, "\n"))
	})
})
