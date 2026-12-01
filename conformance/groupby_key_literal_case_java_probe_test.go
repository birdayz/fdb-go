//go:build bazelrunfiles

package conformance_test

// Two GROUP BY keys that differ only in the case of a string literal are two
// keys, and each select item reads the key it spells. Go bound a select item to
// a key, and counted a duplicate key, by case-folded source text, so the
// `s = 'PQ'` item read the `s = 'pq'` key's slot.
//
// Java pulls each select item up over the GROUP BY result by structural value
// equality (QueryVisitor.java:311, Expression.pullUp), and rejects two grouping
// values that answer to one expression with 42702 (LogicalOperator.java:455,
// Expressions.pullUp). Constants compare by value, so 'pq' and 'PQ' are two keys,
// not duplicates. Java cannot PLAN a computed group key with the schemas
// available here (no index can order by a CASE expression), so every live Java
// answer below that plans such a key is 0AF00. The errors raised before
// planning (a duplicate key 42702, an item outside the grouping 42803, an
// unknown column 42703) are what tell a literal-case pair from a true duplicate.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"fdb.dev/internal/relational/conformance/plandiff"
	"fdb.dev/internal/relational/relapi"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("GroupByKeyLiteralCaseJavaProbe", func() {
	It("binds select items to group keys and counts duplicates exactly where literal case matters", func() {
		ctx := context.Background()
		env, err := SetupTenantEnvironment(ctx, sharedContainer, "gbklc_"+uuid.NewString())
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
			sort.Strings(rows)
			return strings.Join(rows, " ")
		}
		const lower = "CASE WHEN S = 'pq' THEN 1 ELSE 0 END"
		const upper = "CASE WHEN S = 'PQ' THEN 1 ELSE 0 END"
		const unplannable = "ERR 0AF00"
		var mismatches []string
		for _, c := range []struct{ name, sql, java, goWant string }{
			{
				"both_keys_selected",
				"SELECT " + lower + ", " + upper + ", COUNT(*) FROM T GROUP BY " + lower + ", " + upper,
				unplannable, "[0 0 1] [0 1 1] [1 0 2]",
			},
			{
				"both_keys_selected_reversed",
				"SELECT " + upper + ", " + lower + ", COUNT(*) FROM T GROUP BY " + lower + ", " + upper,
				unplannable, "[0 0 1] [0 1 2] [1 0 1]",
			},
			{
				"having_on_upper_key",
				"SELECT " + lower + ", " + upper + ", COUNT(*) FROM T GROUP BY " + lower + ", " + upper +
					" HAVING " + upper + " = 1",
				unplannable, "[0 1 1]",
			},
			{
				"literal_case_pair_is_not_a_duplicate",
				"SELECT COUNT(*) FROM T GROUP BY " + lower + ", " + upper,
				unplannable, "[1] [1] [2]",
			},
			{
				"identical_pair_is_a_duplicate",
				"SELECT COUNT(*) FROM T GROUP BY " + lower + ", " + lower,
				"ERR 42702", "ERR 42702",
			},
			{
				"respelled_pair_is_a_duplicate",
				"SELECT COUNT(*) FROM T GROUP BY " + lower + ", case when s='pq' then 1 else 0 end",
				"ERR 42702", "ERR 42702",
			},
			{
				"item_of_the_other_key",
				"SELECT " + upper + ", COUNT(*) FROM T GROUP BY " + lower,
				"ERR 42803", "ERR 42803",
			},
			{
				"unresolvable_pair_fails_on_its_column",
				"SELECT COUNT(*) FROM T GROUP BY X.NOPE = 'pq', X.NOPE = 'PQ'",
				"ERR 42703", "ERR 42703",
			},
			{
				"plain_column_keys",
				"SELECT S, S, COUNT(*) FROM T GROUP BY S",
				"[PQ PQ 1] [pq pq 2] [xx xx 1]", "[PQ PQ 1] [pq pq 2] [xx xx 1]",
			},
		} {
			j := render(javaRunner.RunWithSetup(ctx, schema, setup, c.sql))
			g := render(goRunner.RunWithSetup(ctx, schema, setup, c.sql))
			GinkgoWriter.Printf("GBKLC %s\n  java %s\n  go   %s\n", c.name, j, g)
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
