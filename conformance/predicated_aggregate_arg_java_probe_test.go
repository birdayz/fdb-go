//go:build bazelrunfiles

package conformance_test

// Measures Java's live behaviour (4.14.2.0 conformance server) for an aggregate
// whose argument carries a predicate, and for a SELECT element that wraps an
// aggregate in one, and asserts Go answers the same rows or the same error.
//
// Go once reduced a predicated argument to its bare atom: COUNT(a IS NULL)
// counted the non-null values of a, SUM(a IS NULL) summed a, and
// "SUM(a), SUM(a IS NULL)" named both columns SUM(A), so the second folded into
// the first. A predicate around a whole aggregate ("SUM(a) IS NULL",
// "COUNT(*) IN (0)") was dropped the same way. Java visits the whole argument
// as an expression (ExpressionVisitor.visitAggregateFunctionCall) and the
// element as a whole expression, so each of these shapes means what it says.
//
// The positional ORDER BY probes record the Go extension's boundary: Java has
// no positional ORDER BY, so a bare integer is a constant key, and a predicated
// integer ("1 IS NULL") is a constant boolean expression in both engines.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"fdb.dev/internal/relational/conformance/plandiff"
	"fdb.dev/internal/relational/relapi"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// predAggAnswer renders one engine's answer: the rows (sorted unless the query
// orders them) or the error as SQLSTATE and message.
func predAggAnswer(r plandiff.RunResult, ordered bool) string {
	if r.Err != nil {
		var je *plandiff.JavaError
		if errors.As(r.Err, &je) {
			return "ERR " + je.SQLState + ": " + je.Message
		}
		var ge *api.Error
		if errors.As(r.Err, &ge) {
			return "ERR " + string(ge.Code) + ": " + ge.Message
		}
		return "ERR ?: " + r.Err.Error()
	}
	rows := make([]string, 0, len(r.Rows.Rows))
	for _, row := range r.Rows.Rows {
		cells := make([]string, len(row))
		for i, c := range row {
			switch v := c.(type) {
			case nil:
				cells[i] = "NULL"
			case float64:
				cells[i] = strconv.FormatFloat(v, 'g', -1, 64)
			case int64:
				cells[i] = strconv.FormatInt(v, 10)
			case int:
				cells[i] = strconv.Itoa(v)
			default:
				cells[i] = fmt.Sprintf("%v", v)
			}
		}
		rows = append(rows, strings.Join(cells, ","))
	}
	if !ordered {
		sort.Strings(rows)
	}
	return "[" + strings.Join(rows, " ") + "]"
}

var _ = Describe("PredicatedAggregateArgJavaProbe", func() {
	It("Go matches Java for predicated aggregate arguments and predicated aggregate elements", func() {
		ctx := context.Background()
		tenantName := fmt.Sprintf("predagg_%s", uuid.New().String())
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

		schema := "CREATE TABLE T (id BIGINT, a BIGINT, b BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) " +
			"CREATE TABLE E (id BIGINT, a BIGINT, PRIMARY KEY (id))"
		setup := []string{
			"INSERT INTO T VALUES (1, 1, 10, 1, 'x'), (2, NULL, 20, 1, 'y'), (3, 5, 30, 2, NULL), (4, NULL, 40, 2, 'z'), (5, 7, 50, 2, 'w')",
		}

		// goWant is Go's answer, pinned absolutely (rows, or the leading
		// "ERR <SQLSTATE>: <message>"). javaWant is empty when Java must answer the
		// same; otherwise it is the leading text of Java's different answer, so a
		// move on either side shows.
		type probe struct {
			name, sql string
			ordered   bool
			goWant    string
			javaWant  string
		}
		const (
			javaPlanDecline = "ERR 0AF00: Cascades planner could not plan query"
			javaEvalBug     = "ERR XXXXX: unable to eval an aggregation function with eval()"
			javaTypeError   = "ERR XX000: unable to encapsulate aggregate operation due to type mismatch(es)"
			goTypeError     = "ERR 0A000: unable to encapsulate aggregate operation due to type mismatch(es)"
		)
		probes := []probe{
			// The controls: the aggregates over the bare column.
			{"count_a", "SELECT COUNT(a) FROM T", false, "[3]", ""},
			{"sum_a", "SELECT SUM(a) FROM T", false, "[13]", ""},
			// A predicated ARGUMENT. IS [NOT] NULL is never NULL, so COUNT counts every row.
			{"count_a_is_null", "SELECT COUNT(a IS NULL) FROM T", false, "[5]", ""},
			{"count_a_is_not_null", "SELECT COUNT(a IS NOT NULL) FROM T", false, "[5]", ""},
			{"count_a_between", "SELECT COUNT(a BETWEEN 1 AND 5) FROM T", false, "[3]", ""},
			{"count_case_is_null", "SELECT COUNT(CASE WHEN a IS NULL THEN 1 END) FROM T", false, "[2]", ""},
			{"sum_case_is_null", "SELECT SUM(CASE WHEN a IS NULL THEN 1 ELSE 0 END) FROM T", false, "[2]", ""},
			// A boolean has no numeric aggregate: both engines refuse at plan time with
			// the same message. The SQLSTATE differs (Java XX000, Go 0A000) exactly as it
			// does for SUM over a STRING (sum_string_control; corpus_rfc082_divergences.go).
			{"sum_a_is_null", "SELECT SUM(a IS NULL) FROM T", false, goTypeError, javaTypeError},
			{"max_a_is_null", "SELECT MAX(a IS NULL) FROM T", false, goTypeError, javaTypeError},
			{"min_a_is_null", "SELECT MIN(a IS NULL) FROM T", false, goTypeError, javaTypeError},
			{"sum_string_control", "SELECT SUM(s) FROM T", false, goTypeError, javaTypeError},
			// The same expression beside the bare column: two different aggregates.
			{"sum_a_beside_sum_a_is_null", "SELECT SUM(a), SUM(a IS NULL) FROM T", false, goTypeError, javaTypeError},
			{"count_a_beside_count_a_is_null", "SELECT COUNT(a), COUNT(a IS NULL) FROM T", false, "[3,5]", ""},
			{"count_a_is_null_beside_count_a", "SELECT COUNT(a IS NULL), COUNT(a) FROM T", false, "[5,3]", ""},
			{"sum_a_beside_sum_case", "SELECT SUM(a), SUM(CASE WHEN a IS NULL THEN 1 ELSE 0 END) FROM T", false, "[13,2]", ""},
			{"count_a_is_null_empty", "SELECT COUNT(a IS NULL) FROM E", false, "[0]", ""},
			// IN over a NULL operand: Java answers false, Go the SQL-standard NULL (a
			// separate divergence, which COUNT(a IN (...)) exposes).
			{"proj_a_in", "SELECT a IN (1, 5) FROM T", false, "[NULL NULL false true true]", "[false false false true true]"},
			{"proj_a_not_in", "SELECT a NOT IN (1, 5) FROM T", false, "[NULL NULL false false true]", "[false false true true true]"},
			{"proj_a_in_is_null", "SELECT (a IN (1, 5)) IS NULL FROM T", false, "[false false false true true]", "[false false false false false]"},
			{"count_a_in", "SELECT COUNT(a IN (1, 5)) FROM T", false, "[3]", "[5]"},
			{"proj_a_between", "SELECT a BETWEEN 1 AND 5 FROM T", false, "[NULL NULL false true true]", ""},
			// Java plans an aggregate over an unordered input only through an aggregate
			// index (DIVERGENCES.md "GROUP BY over unordered input"), so these grouped
			// shapes are Go's read-side extension; the rows are Go's alone.
			{"grouped_count_a_is_null", "SELECT g, COUNT(a IS NULL) FROM T GROUP BY g", false, "[1,2 2,3]", javaPlanDecline},
			{"grouped_both", "SELECT g, COUNT(a), COUNT(a IS NULL) FROM T GROUP BY g", false, "[1,1,2 2,2,3]", javaPlanDecline},
			{"having_count_a_is_null", "SELECT g FROM T GROUP BY g HAVING COUNT(a IS NULL) > 2", false, "[2]", javaPlanDecline},
			{"having_beside_select", "SELECT g, COUNT(a) FROM T GROUP BY g HAVING COUNT(a IS NULL) > 2", false, "[2,2]", javaPlanDecline},
			{"order_by_count_a_is_null", "SELECT g, COUNT(a) FROM T GROUP BY g ORDER BY COUNT(a IS NULL) DESC, g", true, "[2,2 1,1]", javaPlanDecline},
			// A predicate around a whole aggregate keeps the predicate.
			{"sum_a_is_null_wrapped", "SELECT SUM(a) IS NULL FROM T", false, "[false]", ""},
			{"sum_a_is_not_null_wrapped", "SELECT SUM(a) IS NOT NULL FROM T", false, "[true]", ""},
			{"aliased_wrapped", "SELECT SUM(a) IS NULL AS n FROM T", false, "[false]", ""},
			{"count_star_between", "SELECT COUNT(*) BETWEEN 1 AND 3 FROM T", false, "[false]", ""},
			{"count_star_is_null", "SELECT COUNT(*) IS NULL FROM T", false, "[false]", ""},
			{"count_star_is_null_empty", "SELECT COUNT(*) IS NULL FROM E", false, "[false]", ""},
			{"count_star_plus_one", "SELECT COUNT(*) + 1 FROM T", false, "[6]", ""},
			{"count_star_plus_one_empty", "SELECT COUNT(*) + 1 FROM E", false, "[1]", ""},
			{"sum_a_is_null_empty", "SELECT SUM(a) IS NULL FROM E", false, "[true]", ""},
			// COUNT(*) IN (...) is a Java defect: it fails evaluating the aggregate at
			// plan time, and over an empty table answers no row at all. Go answers.
			{"count_star_in_zero", "SELECT COUNT(*) IN (0) FROM T", false, "[false]", javaEvalBug},
			{"count_star_in_five", "SELECT COUNT(*) IN (5) FROM T", false, "[true]", javaEvalBug},
			{"count_star_in_beside_sum", "SELECT SUM(a), COUNT(*) IN (5) FROM T", false, "[13,true]", javaEvalBug},
			{"count_star_in_zero_empty", "SELECT COUNT(*) IN (0) FROM E", false, "[true]", "[]"},
			{"grouped_count_star_in", "SELECT g, COUNT(*) IN (2) FROM T GROUP BY g", false, "[1,true 2,false]", javaPlanDecline},
			// Positional ORDER BY / GROUP BY. Java has no positions and cannot plan an
			// ORDER BY over an unindexed column at all, so the position control and the
			// predicated integers all answer 0AF00 there: Go's rows are pinned. A
			// predicated integer ("1 IS NULL") is a constant boolean key, not a position.
			{"order_by_position_control", "SELECT a, b FROM T ORDER BY 1, b", true, "[NULL,20 NULL,40 1,10 5,30 7,50]", javaPlanDecline},
			{"order_by_one_is_null", "SELECT a, b FROM T ORDER BY 1 IS NULL, b", true, "[1,10 NULL,20 5,30 NULL,40 7,50]", javaPlanDecline},
			{"order_by_two_in", "SELECT a FROM T ORDER BY 2 IN (1)", true, "[1 NULL 5 NULL 7]", javaPlanDecline},
			{"order_by_two_in_wide", "SELECT a, b FROM T ORDER BY 2 IN (1), b DESC", true, "[7,50 NULL,40 5,30 NULL,20 1,10]", javaPlanDecline},
			// GROUP BY 1 IS NULL groups by a constant, so the bare G is ungrouped in both.
			{"group_by_one_is_null", "SELECT g, COUNT(*) FROM T GROUP BY 1 IS NULL", false, "ERR 42803", "ERR 42803"},
		}

		var mismatches []string
		for _, p := range probes {
			java := predAggAnswer(javaRunner.RunWithSetup(ctx, schema, setup, p.sql), p.ordered)
			goSide := predAggAnswer(goRunner.RunWithSetup(ctx, schema, setup, p.sql), p.ordered)
			fmt.Fprintf(GinkgoWriter, "%-34s %s\n      java: %s\n      go:   %s\n", p.name, p.sql, java, goSide)
			if !strings.HasPrefix(goSide, p.goWant) {
				mismatches = append(mismatches, fmt.Sprintf("%s: go answered %s, want %s\n    %s", p.name, goSide, p.goWant, p.sql))
			}
			switch {
			case p.javaWant == "" && java != goSide:
				mismatches = append(mismatches, fmt.Sprintf("%s: go and java answer differently\n    %s\n    java: %s\n    go:   %s", p.name, p.sql, java, goSide))
			case p.javaWant != "" && !strings.HasPrefix(java, p.javaWant):
				mismatches = append(mismatches, fmt.Sprintf("%s: java answered %s, want %s\n    %s", p.name, java, p.javaWant, p.sql))
			}
		}
		Expect(mismatches).To(BeEmpty(), "the answers moved:\n"+strings.Join(mismatches, "\n"))
	})
})
