package sqltest

// An ORDER BY key holding a scalar subquery is rejected with 0AF01 wherever the
// subquery sits in the key: inside an IN list, a BETWEEN bound, a CASE, a CAST,
// a subscript or any function. The sort-key resolver carries no subquery
// planner. The scalar subquery atom is a Go extension (Java's expressionAtom
// has none, so Java answers 42601), and the rejection is its typed boundary.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	api "fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_OrderByNestedScalarSubqueryRejected(t *testing.T) {
	t.Parallel()
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_obnss")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_obnss")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA TEMPLATE obnss "+
		"CREATE TABLE t (id BIGINT, a BIGINT, PRIMARY KEY (id)) "+
		"CREATE TABLE u (id BIGINT, b BIGINT, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_obnss/s WITH TEMPLATE obnss")
	dsn := fmt.Sprintf("fdbsql:///FRL/TESTDB_OBNSS?cluster_file=%s&schema=S", testkit.ClusterFile())
	db, err := sql.Open("fdbsql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t (id, a) VALUES (1,30),(2,10),(3,20)")
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO u (id, b) VALUES (1,1)")

	// Each key holds a scalar subquery. Every one is rejected with 0AF01, none
	// is left for the sort-key stage to decline with its generic 0AF00.
	keys := []string{
		"(SELECT MAX(b) FROM u)",
		"a + (SELECT MAX(b) FROM u)",
		"(SELECT MAX(b) FROM u) IS NULL",
		"(SELECT MAX(b) FROM u) IN (1, 2)",
		"a IN (1, (SELECT MAX(b) FROM u))",
		"a NOT IN (1, (SELECT MAX(b) FROM u))",
		"NOT a IN (1, (SELECT MAX(b) FROM u))",
		"a BETWEEN (SELECT MIN(b) FROM u) AND 25",
		"a BETWEEN 5 AND (SELECT MAX(b) FROM u)",
		"CASE WHEN (SELECT MAX(b) FROM u) = 1 THEN a END",
		"CASE a WHEN (SELECT MAX(b) FROM u) THEN 1 ELSE 2 END",
		"CASE WHEN a > 15 THEN 1 ELSE (SELECT MAX(b) FROM u) END",
		"CAST((SELECT MAX(b) FROM u) AS BIGINT)",
		"[10, 20, 30][(SELECT MAX(b) FROM u)]",
		"(SELECT MAX(b) FROM u) = 1 AND a > 0",
		"COALESCE(NULL, (SELECT MAX(b) FROM u))",
	}
	for _, key := range keys {
		for _, query := range []string{
			"SELECT id FROM t ORDER BY " + key,
			"SELECT id, a FROM t ORDER BY " + key + " DESC, id",
			"SELECT a FROM t GROUP BY a ORDER BY " + key,
		} {
			t.Run(strings.ReplaceAll(query, " ", "_"), func(t *testing.T) {
				testkit.RequireSQLSTATE(t, testkit.ExpectError(t, db, query), api.ErrCodeUnsupportedSort)
			})
		}
	}

	// An aggregate over a subquery is a nested aggregate, which the aggregate
	// check rejects before the key is looked at for subqueries.
	t.Run("aggregate_over_subquery", func(t *testing.T) {
		err := testkit.ExpectError(t, db, "SELECT id FROM t ORDER BY SUM((SELECT MAX(b) FROM u))")
		testkit.RequireSQLSTATE(t, err, api.ErrCodeUnsupportedOperation)
	})

	// Other walk failures of a key keep their SQLSTATE, with and without GROUP
	// BY: the validation walk maps them as the sort-key stage does, and never
	// returns a raw error.
	for _, c := range []struct {
		key  string
		code api.ErrorCode
	}{
		{"a IN (1, NULL)", api.ErrCodeWrongObjectType},
		{"q.a", api.ErrCodeUndefinedColumn},
	} {
		for _, query := range []string{
			"SELECT a FROM t ORDER BY " + c.key,
			"SELECT a FROM t GROUP BY a ORDER BY " + c.key,
		} {
			t.Run(strings.ReplaceAll(query, " ", "_"), func(t *testing.T) {
				testkit.RequireSQLSTATE(t, testkit.ExpectError(t, db, query), c.code)
			})
		}
	}

	// A key with no subquery still sorts: false (a = 10) before true.
	t.Run("key_without_subquery_sorts", func(t *testing.T) {
		rows, err := db.QueryContext(ctx, "SELECT id FROM t ORDER BY a IN (1, 20, 30), id")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var got []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan: %v", err)
			}
			got = append(got, id)
		}
		if want := []int64{2, 1, 3}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("rows = %v, want %v", got, want)
		}
	})
}
