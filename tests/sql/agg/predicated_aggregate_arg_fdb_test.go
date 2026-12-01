package sqltest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/sqltest/testkit"
)

// A predicate (IS, IN, BETWEEN) around an aggregate's argument is part of the
// argument, and one around a whole aggregate is applied to the aggregate's
// value. Both were once reduced to the atom they test: COUNT(a IS NULL) counted
// the non-null a, SUM(a) IS NULL answered SUM(a). Java's answers are measured by
// conformance/predicated_aggregate_arg_java_probe_test.go; this pins Go's.
func TestFDB_PredicatedAggregateArgument(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "predagg", `CREATE TABLE t (id BIGINT, a BIGINT, g BIGINT, PRIMARY KEY (id)) CREATE TABLE e (id BIGINT, a BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1, 1, 1), (2, NULL, 1), (3, 5, 2), (4, NULL, 2), (5, 7, 2)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sql     string
		want    []string // sorted unless ordered
		ordered bool
		wantErr string
	}{
		// IS [NOT] NULL is never NULL, so COUNT counts every row; the bare column counts 3.
		{sql: `SELECT COUNT(a) FROM t`, want: []string{"3"}},
		{sql: `SELECT COUNT(a IS NULL) FROM t`, want: []string{"5"}},
		{sql: `SELECT COUNT(a IS NOT NULL) FROM t`, want: []string{"5"}},
		{sql: `SELECT COUNT(a IS NULL) FROM e`, want: []string{"0"}},
		// The argument is part of the aggregate's identity, in the SELECT list and beside it.
		{sql: `SELECT COUNT(a), COUNT(a IS NULL) FROM t`, want: []string{"3|5"}},
		{sql: `SELECT COUNT(a IS NULL), COUNT(a), COUNT(a IS NULL) FROM t`, want: []string{"5|3|5"}},
		{sql: `SELECT g, COUNT(a), COUNT(a IS NULL) FROM t GROUP BY g`, want: []string{"1|1|2", "2|2|3"}},
		{sql: `SELECT g, COUNT(a) FROM t GROUP BY g HAVING COUNT(a IS NULL) > 2`, want: []string{"2|2"}},
		{sql: `SELECT g FROM t GROUP BY g HAVING COUNT(a IS NULL) > 2`, want: []string{"2"}},
		{sql: `SELECT g, COUNT(a) FROM t GROUP BY g ORDER BY COUNT(a IS NULL) DESC, g`, want: []string{"2|2", "1|1"}, ordered: true},
		// A boolean has no numeric aggregate (Java: the same message at plan time).
		{sql: `SELECT SUM(a IS NULL) FROM t`, wantErr: "unable to encapsulate aggregate operation due to type mismatch"},
		{sql: `SELECT SUM(a), SUM(a IS NULL) FROM t`, wantErr: "unable to encapsulate aggregate operation due to type mismatch"},
		{sql: `SELECT MAX(a IN (1, 5)) FROM t`, wantErr: "unable to encapsulate aggregate operation due to type mismatch"},
		// The predicate around a whole aggregate stays.
		{sql: `SELECT SUM(a) IS NULL FROM t`, want: []string{"false"}},
		{sql: `SELECT SUM(a) IS NOT NULL FROM t`, want: []string{"true"}},
		{sql: `SELECT SUM(a) IS NULL FROM e`, want: []string{"true"}},
		{sql: `SELECT SUM(a) IS NULL AS n FROM t`, want: []string{"false"}},
		{sql: `SELECT COUNT(*) IN (5) FROM t`, want: []string{"true"}},
		{sql: `SELECT COUNT(*) IN (0) FROM t`, want: []string{"false"}},
		{sql: `SELECT COUNT(*) IN (0) FROM e`, want: []string{"true"}},
		{sql: `SELECT COUNT(*) BETWEEN 1 AND 3 FROM t`, want: []string{"false"}},
		{sql: `SELECT SUM(a), COUNT(*) IN (5) FROM t`, want: []string{"13|true"}},
		{sql: `SELECT g, COUNT(*) IN (2) FROM t GROUP BY g`, want: []string{"1|true", "2|false"}},
	} {
		t.Run(c.sql, func(t *testing.T) {
			got, err := testkit.QueryRowStrings(t, ctx, db, c.sql)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !c.ordered {
				slices.Sort(got)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("rows %q, want %q", got, c.want)
			}
		})
	}
}
