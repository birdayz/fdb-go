//go:build bazelrunfiles

package conformance_test

// An ARRAY of one-field records, `[(c)]`, in every operand position.
//
// `( expr )` parses as a one-field RECORD, and every function argument is
// flattened back to its single element (SqlFunctionCatalog.
// flattenRecordWithOneField). That flatten recurses THROUGH an array
// constructor: it collapses the record element to its scalar and then asks the
// array to rebuild around it, and the array's element type is still the record,
// so the rebuild has to promote a scalar to a record. Java's
// LightArrayConstructorValue.withChildren does that through
// PromoteValue.inject, which rejects it. Go's equivalent rebuild used to return
// nil, and the nil reached the predicate lift as a nil-pointer panic. This
// probe pins what each engine ANSWERS at every position the flatten reaches, so
// the Go error can be held to Java's SQLSTATE and message.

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

var _ = Describe("ArrayOneFieldRecordJavaProbe", func() {
	It("holds Go to Java's outcome for an array of a one-field record in every operand position", func() {
		ctx := context.Background()
		tenantName := fmt.Sprintf("arrrec_%s", uuid.New().String())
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

		const schema = "CREATE TABLE t (id BIGINT, a BIGINT, b BIGINT, PRIMARY KEY (id)) " +
			"CREATE TABLE u (id BIGINT, c BIGINT, PRIMARY KEY (id))"
		setup := []string{
			"INSERT INTO t (id,a,b) VALUES (1,1,10),(2,2,20),(3,1,30)",
			"INSERT INTO u (id,c) VALUES (1,5),(2,6)",
		}

		render := func(r plandiff.RunResult) string {
			if r.Err != nil {
				var je *plandiff.JavaError
				if errors.As(r.Err, &je) {
					return fmt.Sprintf("ERROR sqlstate=%q msg=%q", je.SQLState, je.Message)
				}
				var ge *api.Error
				if errors.As(r.Err, &ge) {
					return fmt.Sprintf("ERROR sqlstate=%q msg=%q", string(ge.Code), ge.Message)
				}
				return "ERROR " + r.Err.Error()
			}
			return fmt.Sprint("OK rows=", r.Rows.Rows)
		}

		cases := []struct{ name, sql string }{
			// Controls: the array of a SCALAR, and an array of a two-field record
			// that no flatten touches, must agree in both engines.
			{"control_scalar_array_eq", "SELECT id FROM t WHERE [id] = [id] ORDER BY id"},
			{"control_pair_array_eq", "SELECT id FROM t WHERE [(id, a)] = [(id, a)] ORDER BY id"},
			{"control_projection", "SELECT [(id)] FROM t WHERE id = 1"},

			// The array is the whole predicate.
			{"where_bare", "SELECT id FROM t WHERE [(id)]"},
			{"where_not", "SELECT id FROM t WHERE NOT [(id)]"},
			{"where_and_bare_left", "SELECT id FROM t WHERE [(id)] AND id = 1"},
			{"where_or_bare_right", "SELECT id FROM t WHERE id = 1 OR [(id)]"},
			{"where_is_null", "SELECT id FROM t WHERE [(id)] IS NULL"},
			// Operand of a comparison.
			{"where_eq", "SELECT id FROM t WHERE [(id)] = [(id)]"},
			{"where_eq_literal", "SELECT id FROM t WHERE [(id)] = [(1)]"},
			{"where_eq_scalar_array", "SELECT id FROM t WHERE [(id)] = [id]"},
			{"where_lt", "SELECT id FROM t WHERE [(id)] < [(id)]"},
			{"where_subscript", "SELECT id FROM t WHERE [(id)][1] = 1"},
			{"where_subscript_paren", "SELECT id FROM t WHERE ([(id)])[1] = 1"},
			{"where_and", "SELECT id FROM t WHERE id = 1 AND [(id)] = [(id)]"},
			{"where_or", "SELECT id FROM t WHERE id = 1 OR [(id)] = [(id)]"},
			{"where_in", "SELECT id FROM t WHERE [(id)] IN ([(id)])"},
			{"where_between", "SELECT id FROM t WHERE [(id)] BETWEEN [(id)] AND [(id)]"},
			{"where_distinct", "SELECT id FROM t WHERE [(id)] IS NOT DISTINCT FROM [(id)]"},
			// Operand of arithmetic, a function argument and a CASE arm.
			{"where_arith", "SELECT id FROM t WHERE [(id)] + 1 = 2"},
			{"where_func_arg", "SELECT id FROM t WHERE ABS([(id)]) = 1"},
			{"where_coalesce", "SELECT id FROM t WHERE COALESCE([(id)], [(id)]) = [(id)]"},
			{"proj_eq", "SELECT [(id)] = [(id)] FROM t WHERE id = 1"},
			{"proj_arith", "SELECT [(id)] + 1 FROM t WHERE id = 1"},
			{"proj_func_arg", "SELECT ABS([(id)]) FROM t WHERE id = 1"},
			{"proj_subscript", "SELECT [(id)][1] FROM t WHERE id = 1"},
			{"proj_case_arm", "SELECT CASE WHEN a = 1 THEN [(id)] ELSE [(id)] END FROM t WHERE id = 1"},
			{"where_in_list_items", "SELECT id FROM t WHERE [(id)] IN ([(id)], [(id)])"},

			// A PromoteValue rebuild is refused the same way: [(1), (2.5)] promotes
			// its first record to the second's element type.
			{"where_promotion_eq", "SELECT id FROM t WHERE [(1), (2.5)] = [(1), (2.5)]"},
			{"where_promotion_not", "SELECT id FROM t WHERE NOT [(1), (2.5)]"},
			{"where_promotion_bare", "SELECT id FROM t WHERE [(1), (2.5)]"},
			{"proj_promotion_arg", "SELECT ABS([(1), (2.5)]) FROM t WHERE id = 1"},
			// The whole row of a single-column source is a one-field record, which a
			// bare condition does not flatten: not a boolean in either engine.
			{"where_whole_row_single_column", "SELECT 1 FROM (SELECT a = 1 AS flag FROM t) d WHERE d"},
			// A CASE condition is no operand of NOT, AND or OR, and no function
			// argument.
			{"case_when_bare", "SELECT CASE WHEN [(id)] THEN 1 ELSE 2 END FROM t WHERE id = 1"},
			{"case_when_eq", "SELECT CASE WHEN [(id)] = [(id)] THEN 1 ELSE 2 END FROM t WHERE id = 1"},
			{"case_when_not", "SELECT CASE WHEN NOT [(id)] THEN 1 ELSE 2 END FROM t WHERE id = 1"},

			// Where the engines differ on purpose or by order (DIVERGENCES.md); see
			// diverges below.
			{"where_paren", "SELECT id FROM t WHERE ([(id)])"},
			{"where_paren_paren", "SELECT id FROM t WHERE (([(id)]))"},
			{"where_paren_promotion", "SELECT id FROM t WHERE ([(1), (2.5)])"},
			{"where_flatten_before_resolve", "SELECT id FROM t WHERE [(id)] = nosuch"},
			{"having_bare", "SELECT a FROM t GROUP BY a HAVING [(a)]"},

			// JOIN ... ON and HAVING reach the same predicate walk.
			{"on_eq", "SELECT t.id FROM t JOIN u ON [(t.id)] = [(u.id)]"},
			{"on_bare", "SELECT t.id FROM t JOIN u ON [(t.id)]"},
			{"on_scalar_array_eq", "SELECT t.id FROM t JOIN u ON [t.id] = [u.id] ORDER BY t.id"},
			{"having_eq", "SELECT a FROM t GROUP BY a HAVING [(a)] = [(a)]"},
			{"having_agg", "SELECT a FROM t GROUP BY a HAVING [(MAX(b))] = [(MAX(b))]"},
		}

		// A bare array is not a boolean. Java words it with its own rendering of the
		// type ("ARRAY(LONG AS ID)"), which Go does not reproduce for any type, so
		// these two compare the SQLSTATE and the message's leading sentence.
		bareNotBoolean := map[string]bool{"where_bare": true, "on_bare": true, "where_promotion_bare": true, "where_whole_row_single_column": true}
		// Java's CASE condition says "argument of case when must be of boolean type";
		// Go says what a WHERE does. The SQLSTATE is the same.
		sqlstateOnly := map[string]bool{"case_when_bare": true}

		// A divergence is pinned on both sides, so a change in either engine fails
		// the probe. Java's bare HAVING 42803 quotes its generated alias in the
		// message, so only the SQLSTATEs are held.
		diverges := map[string][2]string{
			"where_paren":                  {"42804", "22000"},
			"where_paren_paren":            {"42804", "22000"},
			"where_paren_promotion":        {"42804", "22000"},
			"where_flatten_before_resolve": {"42703", "22000"},
			"having_bare":                  {"42803", "42804"},
		}

		var disagreements []string
		for _, c := range cases {
			jr := javaRunner.RunWithSetup(ctx, schema, setup, c.sql)
			gr := goRunner.RunWithSetup(ctx, schema, setup, c.sql)
			javaOut, goOut := render(jr), render(gr)
			fmt.Fprintf(GinkgoWriter, "PROBE %-24s\n  sql : %s\n  java: %s\n  go  : %s\n", c.name, c.sql, javaOut, goOut)
			if pin, ok := diverges[c.name]; ok {
				var je *plandiff.JavaError
				var ge *api.Error
				if jr.Err == nil || gr.Err == nil || !errors.As(jr.Err, &je) || !errors.As(gr.Err, &ge) ||
					je.SQLState != pin[0] || string(ge.Code) != pin[1] {
					disagreements = append(disagreements, fmt.Sprintf("%s: expected the pinned divergence java=%s go=%s\n    sql : %s\n    java: %s\n    go  : %s",
						c.name, pin[0], pin[1], c.sql, javaOut, goOut))
				}
				continue
			}
			agree := false
			switch {
			case jr.Err == nil && gr.Err == nil:
				agree = fmt.Sprint(jr.Rows.Rows) == fmt.Sprint(gr.Rows.Rows)
			case jr.Err != nil && gr.Err != nil:
				var je *plandiff.JavaError
				var ge *api.Error
				agree = errors.As(jr.Err, &je) && errors.As(gr.Err, &ge) && je.SQLState == string(ge.Code)
				switch {
				case sqlstateOnly[c.name]:
				case bareNotBoolean[c.name]:
					agree = agree && strings.HasPrefix(ge.Message, "expected boolean expression") &&
						strings.HasPrefix(je.Message, "expected boolean expression")
				default:
					agree = agree && ge.Message == je.Message
				}
			}
			if !agree {
				disagreements = append(disagreements, fmt.Sprintf("%s\n    sql : %s\n    java: %s\n    go  : %s", c.name, c.sql, javaOut, goOut))
			}
		}
		Expect(disagreements).To(BeEmpty(), "Go and Java disagree on an array of a one-field record:\n%v", disagreements)
	})
})
