//go:build bazelrunfiles

package conformance_test

// Measures Java's live behaviour (4.14.2.0 conformance server) for a star, a written-out
// column list or a literal beside an aggregate of HAVING or ORDER BY in a block with no
// GROUP BY, and pins both engines' answers.
//
// Java does not refuse these at plan time. A block whose select list holds no aggregate
// and which has no GROUP BY is not planned as an aggregation at all: Java drops the
// HAVING, whatever it says (COUNT(*) > 100, SUM(a) > 1, 1 = 0, a > 5), and answers the
// block's rows unfiltered, one per input row, with the star's or the columns' values; a
// source with no rows answers nothing. An INSERT ... SELECT of such a block writes every
// source row (insert_effect_*). An aggregate of the ORDER BY of such a block is the one
// part Java refuses, 0AF00 "Cascades planner could not plan query" (a DML source: 0A000
// "order by is not supported in subquery"). An aggregate beside the star in the select
// list is 42803 in both engines, so is a column beside a select-list aggregate, and a
// star over a GROUP BY. The same holds in a derived table, a CTE, EXISTS, a UNION leg,
// a join leg (each qualifier) and a bare, qualified or aliased star.
//
// Go refuses every such block, 42803 "column ... must appear in the GROUP BY clause or be
// used in an aggregate function" (the message it gives `SELECT a, COUNT(*) FROM T`), for the
// first column the select list names outside an aggregate or the star expands to, whatever the
// source holds (an empty one too), and an INSERT ... SELECT writes nothing. A block that is
// already refused (an aggregate in the list), an expression of no column, a literal, a HAVING
// with no aggregate and an ORDER BY aggregate beside no column answer as before. Where Java
// answers the rows and Go refuses is the divergence (DIVERGENCES.md, "HAVING without GROUP BY
// over a select list without an aggregate"). Before the refusal Go answered neither: a bare star
// planned the bare aggregate and answered its row ([5] for COUNT(*)), a qualified star failed
// XX000 "projection name provenance", written-out columns 0AF00 "invalid native output
// ordinal". LIMIT is refused by Java in every form (0AF00 "LIMIT clause is not supported") and
// answered by Go. The ORDER BY aggregate of such a block is 0AF00 in Java; Go says 42803.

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

var _ = Describe("StarBesideAggregateJavaProbe", func() {
	It("pins both engines' answers for a star beside an aggregate in a block with no GROUP BY", func() {
		ctx := context.Background()
		tenantName := fmt.Sprintf("starbeside_%s", uuid.New().String())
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

		// T has five rows, Z the same columns and none; T2 is the target of the INSERTs.
		const schema = "CREATE TABLE T (id BIGINT, a BIGINT, b BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) " +
			"CREATE TABLE Z (id BIGINT, a BIGINT, b BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) " +
			"CREATE TABLE T2 (id BIGINT, a BIGINT, b BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) " +
			"CREATE TABLE E (id BIGINT, a BIGINT, PRIMARY KEY (id)) "
		setup := []string{
			"INSERT INTO T VALUES (1, 1, 10, 1, 'x'), (2, NULL, 20, 1, 'y'), (3, 5, 30, 2, NULL), (4, NULL, 40, 2, 'z'), (5, 7, 50, 2, 'w')",
			"INSERT INTO E VALUES (1, 1), (2, 5), (3, 9)",
		}

		// extra is a statement run after the setup (an INSERT, whose effect sql reads);
		// javaWant is empty when Java answers what Go does. Both are the leading text.
		type probe struct{ name, sql, extra, goWant, javaWant string }
		probes := []probe{
			{"control_agg_only_t", "SELECT COUNT(*) FROM T HAVING COUNT(*) > 1", "", "[5]", ""},
			{"control_agg_only_z", "SELECT COUNT(*) FROM Z HAVING COUNT(*) > 1", "", "[]", ""},
			{"bare_having_count_t", "SELECT * FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_count_z", "SELECT * FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_having_count_false_t", "SELECT * FROM T HAVING COUNT(*) > 100", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_count_false_z", "SELECT * FROM Z HAVING COUNT(*) > 100", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_having_sum_t", "SELECT * FROM T HAVING SUM(a) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_sum_z", "SELECT * FROM Z HAVING SUM(a) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_having_max_t", "SELECT * FROM T HAVING MAX(a) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_max_z", "SELECT * FROM Z HAVING MAX(a) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_orderby_count_t", "SELECT * FROM T ORDER BY COUNT(*)", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"bare_orderby_count_z", "SELECT * FROM Z ORDER BY COUNT(*)", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"bare_select_count_t", "SELECT *, COUNT(*) FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"bare_select_count_z", "SELECT *, COUNT(*) FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"bare_select_count_first_t", "SELECT COUNT(*), * FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"bare_select_count_first_z", "SELECT COUNT(*), * FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"bare_select_sum_t", "SELECT *, SUM(a) FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"bare_select_sum_z", "SELECT *, SUM(a) FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"bare_having_limit_t", "SELECT * FROM T HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"bare_having_limit_z", "SELECT * FROM Z HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"bare_select_count_limit_t", "SELECT *, COUNT(*) FROM T LIMIT 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"bare_select_count_limit_z", "SELECT *, COUNT(*) FROM Z LIMIT 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"qual_having_count_t", "SELECT T.* FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"qual_having_count_z", "SELECT Z.* FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"qual_having_sum_t", "SELECT T.* FROM T HAVING SUM(a) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"qual_having_sum_z", "SELECT Z.* FROM Z HAVING SUM(a) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"qual_having_max_t", "SELECT T.* FROM T HAVING MAX(a) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"qual_having_max_z", "SELECT Z.* FROM Z HAVING MAX(a) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"qual_orderby_count_t", "SELECT T.* FROM T ORDER BY COUNT(*)", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"qual_orderby_count_z", "SELECT Z.* FROM Z ORDER BY COUNT(*)", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"qual_select_count_t", "SELECT T.*, COUNT(*) FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"qual_select_count_z", "SELECT Z.*, COUNT(*) FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"qual_select_sum_t", "SELECT T.*, SUM(a) FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"qual_select_sum_z", "SELECT Z.*, SUM(a) FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"qual_having_limit_t", "SELECT T.* FROM T HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"qual_having_limit_z", "SELECT Z.* FROM Z HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"alias_having_count_t", "SELECT x.* FROM T x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"alias_having_count_z", "SELECT x.* FROM Z x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"alias_orderby_count_t", "SELECT x.* FROM T x ORDER BY COUNT(*)", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"alias_orderby_count_z", "SELECT x.* FROM Z x ORDER BY COUNT(*)", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"alias_select_count_t", "SELECT x.*, COUNT(*) FROM T x", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression X.ID"},
			{"alias_select_count_z", "SELECT x.*, COUNT(*) FROM Z x", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression X.ID"},
			{"alias_bare_having_t", "SELECT * FROM T x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"alias_bare_having_z", "SELECT * FROM Z x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"join_bare_having_t", "SELECT * FROM T JOIN E ON T.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x,1,1 2,NULL,20,1,y,2,5 3,5,30,2,NULL,3,9]"},
			{"join_bare_having_z", "SELECT * FROM Z JOIN E ON Z.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"join_left_qual_having_t", "SELECT T.* FROM T JOIN E ON T.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL]"},
			{"join_left_qual_having_z", "SELECT Z.* FROM Z JOIN E ON Z.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"join_right_qual_having_t", "SELECT E.* FROM T JOIN E ON T.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,5 3,9]"},
			{"join_right_qual_having_z", "SELECT E.* FROM Z JOIN E ON Z.id = E.id HAVING COUNT(*) > 1", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"join_bare_select_count_t", "SELECT *, COUNT(*) FROM T JOIN E ON T.id = E.id", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"join_bare_select_count_z", "SELECT *, COUNT(*) FROM Z JOIN E ON Z.id = E.id", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"join_qual_select_count_t", "SELECT E.*, COUNT(*) FROM T JOIN E ON T.id = E.id", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression E.ID"},
			{"join_qual_select_count_z", "SELECT E.*, COUNT(*) FROM Z JOIN E ON Z.id = E.id", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression E.ID"},
			{"join_qual_orderby_count_t", "SELECT E.* FROM T JOIN E ON T.id = E.id ORDER BY COUNT(*)", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"join_qual_orderby_count_z", "SELECT E.* FROM Z JOIN E ON Z.id = E.id ORDER BY COUNT(*)", "", "ERR 42803: column \"E.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"derived_bare_having_t", "SELECT * FROM (SELECT id, a FROM T) d HAVING COUNT(*) > 1", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,NULL 3,5 4,NULL 5,7]"},
			{"derived_bare_having_z", "SELECT * FROM (SELECT id, a FROM Z) d HAVING COUNT(*) > 1", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"derived_qual_having_t", "SELECT d.* FROM (SELECT id, a FROM T) d HAVING COUNT(*) > 1", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,NULL 3,5 4,NULL 5,7]"},
			{"derived_qual_having_z", "SELECT d.* FROM (SELECT id, a FROM Z) d HAVING COUNT(*) > 1", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"derived_qual_select_count_t", "SELECT d.*, COUNT(*) FROM (SELECT id, a FROM T) d", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression D.ID"},
			{"derived_qual_select_count_z", "SELECT d.*, COUNT(*) FROM (SELECT id, a FROM Z) d", "", "ERR 42803: column \"D.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression D.ID"},
			{"derived_inner_bare_having_t", "SELECT * FROM (SELECT * FROM T HAVING COUNT(*) > 1) d", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"derived_inner_bare_having_z", "SELECT * FROM (SELECT * FROM Z HAVING COUNT(*) > 1) d", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"derived_inner_qual_having_t", "SELECT d.id FROM (SELECT T.* FROM T HAVING COUNT(*) > 1) d", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3 4 5]"},
			{"derived_inner_qual_having_z", "SELECT d.id FROM (SELECT Z.* FROM Z HAVING COUNT(*) > 1) d", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"cte_bare_having_t", "WITH c AS (SELECT id, a FROM T) SELECT * FROM c HAVING COUNT(*) > 1", "", "ERR 42803: column \"C.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,NULL 3,5 4,NULL 5,7]"},
			{"cte_bare_having_z", "WITH c AS (SELECT id, a FROM Z) SELECT * FROM c HAVING COUNT(*) > 1", "", "ERR 42803: column \"C.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"cte_qual_having_t", "WITH c AS (SELECT id, a FROM T) SELECT c.* FROM c HAVING COUNT(*) > 1", "", "ERR 42803: column \"C.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,NULL 3,5 4,NULL 5,7]"},
			{"cte_qual_having_z", "WITH c AS (SELECT id, a FROM Z) SELECT c.* FROM c HAVING COUNT(*) > 1", "", "ERR 42803: column \"C.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"cte_inner_bare_having_t", "WITH c AS (SELECT * FROM T HAVING COUNT(*) > 1) SELECT id FROM c", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3 4 5]"},
			{"cte_inner_bare_having_z", "WITH c AS (SELECT * FROM Z HAVING COUNT(*) > 1) SELECT id FROM c", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"exists_bare_having_t", "SELECT id FROM E WHERE EXISTS (SELECT * FROM T HAVING COUNT(*) > 1)", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3]"},
			{"exists_bare_having_z", "SELECT id FROM E WHERE EXISTS (SELECT * FROM Z HAVING COUNT(*) > 1)", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"exists_qual_having_t", "SELECT id FROM E WHERE EXISTS (SELECT T.* FROM T HAVING COUNT(*) > 1)", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3]"},
			{"exists_qual_having_z", "SELECT id FROM E WHERE EXISTS (SELECT Z.* FROM Z HAVING COUNT(*) > 1)", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"union_bare_having_t", "SELECT * FROM T HAVING COUNT(*) > 1 UNION ALL SELECT * FROM T2", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"union_bare_having_z", "SELECT * FROM Z HAVING COUNT(*) > 1 UNION ALL SELECT * FROM T2", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"union_qual_having_t", "SELECT T.* FROM T HAVING COUNT(*) > 1 UNION ALL SELECT * FROM T2", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"union_qual_having_z", "SELECT Z.* FROM Z HAVING COUNT(*) > 1 UNION ALL SELECT * FROM T2", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"insert_bare_having_t", "INSERT INTO T2 SELECT * FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT * FROM T HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_bare_having_z", "INSERT INTO T2 SELECT * FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT * FROM Z HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_qual_having_t", "INSERT INTO T2 SELECT T.* FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT T.* FROM T HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_qual_having_z", "INSERT INTO T2 SELECT Z.* FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT Z.* FROM Z HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_bare_mismatch_t", "INSERT INTO E SELECT * FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 22000: A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable."},
			{"insert_bare_mismatch_z", "INSERT INTO E SELECT * FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 22000: A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable."},
			{"insert_written_having_t", "INSERT INTO T2 SELECT id, a, b, g, s FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT id, a, b, g, s FROM T HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_written_having_z", "INSERT INTO T2 SELECT id, a, b, g, s FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 02F01: query 'INSERT INTO T2 SELECT id, a, b, g, s FROM Z HAVING COUNT(*) > 1' does not return result set, use JDBC executeUpdate method instead"},
			{"insert_qual_orderby_t", "INSERT INTO T2 SELECT T.* FROM T ORDER BY COUNT(*)", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0A000: order by is not supported in subquery"},
			{"insert_qual_orderby_z", "INSERT INTO T2 SELECT Z.* FROM Z ORDER BY COUNT(*)", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0A000: order by is not supported in subquery"},
			{"insert_bare_select_count_t", "INSERT INTO T2 SELECT *, COUNT(*) FROM T", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"insert_bare_select_count_z", "INSERT INTO T2 SELECT *, COUNT(*) FROM Z", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"written_having_count_t", "SELECT id, a, b, g, s FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"written_having_count_z", "SELECT id, a, b, g, s FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"written_having_count_false_t", "SELECT id, a, b, g, s FROM T HAVING COUNT(*) > 100", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"written_having_count_false_z", "SELECT id, a, b, g, s FROM Z HAVING COUNT(*) > 100", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"written_orderby_count_t", "SELECT id, a, b, g, s FROM T ORDER BY COUNT(*)", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"written_orderby_count_z", "SELECT id, a, b, g, s FROM Z ORDER BY COUNT(*)", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"written_select_count_t", "SELECT id, COUNT(*) FROM T", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"written_select_count_z", "SELECT id, COUNT(*) FROM Z", "", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"written_alias_having_t", "SELECT x.id, x.a FROM T x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1 2,NULL 3,5 4,NULL 5,7]"},
			{"written_alias_having_z", "SELECT x.id, x.a FROM Z x HAVING COUNT(*) > 1", "", "ERR 42803: column \"X.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"single_having_count_t", "SELECT a FROM T HAVING COUNT(*) > 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 5 7 NULL NULL]"},
			{"single_having_count_z", "SELECT a FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"single_having_sum_t", "SELECT a FROM T HAVING SUM(a) > 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 5 7 NULL NULL]"},
			{"single_having_sum_z", "SELECT a FROM Z HAVING SUM(a) > 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"single_having_count_false_t", "SELECT a FROM T HAVING COUNT(*) > 100", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 5 7 NULL NULL]"},
			{"single_having_count_false_z", "SELECT a FROM Z HAVING COUNT(*) > 100", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"single_orderby_count_t", "SELECT a FROM T ORDER BY COUNT(*)", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"single_orderby_count_z", "SELECT a FROM Z ORDER BY COUNT(*)", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: Cascades planner could not plan query"},
			{"single_select_count_t", "SELECT a, COUNT(*) FROM T", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.A"},
			{"single_select_count_z", "SELECT a, COUNT(*) FROM Z", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.A"},
			{"single_having_limit_t", "SELECT a FROM T HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"single_having_limit_z", "SELECT a FROM Z HAVING COUNT(*) > 1 LIMIT 1", "", "ERR 42803: column \"A\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 0AF00: LIMIT clause is not supported."},
			{"expr_having_count_t", "SELECT a + 1 FROM T HAVING COUNT(*) > 1", "", "ERR 42803: Invalid reference to non-grouping expression T.A#1", "[2 6 8 NULL NULL]"},
			{"expr_having_count_z", "SELECT a + 1 FROM Z HAVING COUNT(*) > 1", "", "ERR 42803: Invalid reference to non-grouping expression Z.A#1", "[]"},
			{"literal_having_count_t", "SELECT 1 FROM T HAVING COUNT(*) > 1", "", "[1]", "[1 1 1 1 1]"},
			{"literal_having_count_z", "SELECT 1 FROM Z HAVING COUNT(*) > 1", "", "[]", ""},
			{"bare_groupby_control_t", "SELECT * FROM T GROUP BY g", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"bare_groupby_control_z", "SELECT * FROM Z GROUP BY g", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"bare_groupby_having_t", "SELECT * FROM T GROUP BY g HAVING COUNT(*) > 1", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression T.ID"},
			{"bare_groupby_having_z", "SELECT * FROM Z GROUP BY g HAVING COUNT(*) > 1", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "ERR 42803: Invalid reference to non-grouping expression Z.ID"},
			{"bare_having_count_lt_t", "SELECT * FROM T HAVING COUNT(*) < 100", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_count_lt_z", "SELECT * FROM Z HAVING COUNT(*) < 100", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_having_nonagg_t", "SELECT * FROM T HAVING a > 5", "", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]", ""},
			{"bare_having_nonagg_z", "SELECT * FROM Z HAVING a > 5", "", "[]", ""},
			{"bare_having_false_literal_t", "SELECT * FROM T HAVING 1 = 0", "", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]", ""},
			{"bare_having_false_literal_z", "SELECT * FROM Z HAVING 1 = 0", "", "[]", ""},
			{"single_having_nonagg_t", "SELECT a FROM T HAVING a > 5", "", "[1 5 7 NULL NULL]", ""},
			{"single_having_nonagg_z", "SELECT a FROM Z HAVING a > 5", "", "[]", ""},
			{"bare_having_count_orderby_id_t", "SELECT * FROM T HAVING COUNT(*) > 100 ORDER BY id", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_having_count_orderby_id_z", "SELECT * FROM Z HAVING COUNT(*) > 100 ORDER BY id", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"bare_distinct_having_t", "SELECT DISTINCT * FROM T HAVING COUNT(*) > 100", "", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1,1,10,1,x 2,NULL,20,1,y 3,5,30,2,NULL 4,NULL,40,2,z 5,7,50,2,w]"},
			{"bare_distinct_having_z", "SELECT DISTINCT * FROM Z HAVING COUNT(*) > 100", "", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"control_agg_having_false_t", "SELECT COUNT(*) FROM T HAVING COUNT(*) > 100", "", "[]", ""},
			{"control_agg_having_false_z", "SELECT COUNT(*) FROM Z HAVING COUNT(*) > 100", "", "[]", ""},
			{"control_agg_having_lt_t", "SELECT COUNT(*) FROM T HAVING COUNT(*) < 100", "", "[5]", ""},
			{"control_agg_having_lt_z", "SELECT COUNT(*) FROM Z HAVING COUNT(*) < 100", "", "[0]", ""},
			{"insert_effect_bare_t", "SELECT id FROM T2", "INSERT INTO T2 SELECT * FROM T HAVING COUNT(*) > 100", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3 4 5]"},
			{"insert_effect_bare_z", "SELECT id FROM T2", "INSERT INTO T2 SELECT * FROM Z HAVING COUNT(*) > 100", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"insert_effect_qual_t", "SELECT id FROM T2", "INSERT INTO T2 SELECT T.* FROM T HAVING COUNT(*) > 100", "ERR 42803: column \"T.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3 4 5]"},
			{"insert_effect_qual_z", "SELECT id FROM T2", "INSERT INTO T2 SELECT Z.* FROM Z HAVING COUNT(*) > 100", "ERR 42803: column \"Z.ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
			{"insert_effect_written_t", "SELECT id FROM T2", "INSERT INTO T2 SELECT id, a, b, g, s FROM T HAVING COUNT(*) > 100", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[1 2 3 4 5]"},
			{"insert_effect_written_z", "SELECT id FROM T2", "INSERT INTO T2 SELECT id, a, b, g, s FROM Z HAVING COUNT(*) > 100", "ERR 42803: column \"ID\" must appear in the GROUP BY clause or be used in an aggregate function", "[]"},
		}

		var mismatches []string
		for _, p := range probes {
			ps := setup
			if p.extra != "" {
				ps = append(append([]string{}, setup...), p.extra)
			}
			java := predAggAnswer(javaRunner.RunWithSetup(ctx, schema, ps, p.sql), false)
			goSide := predAggAnswer(goRunner.RunWithSetup(ctx, schema, ps, p.sql), false)
			fmt.Fprintf(GinkgoWriter, "%-40s %s\n      java: %s\n      go:   %s\n", p.name, p.sql, java, goSide)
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
