package sqltest

// An array literal with the untyped empty array [] as an element is Java's
// INTERNAL_ERROR (XX000): ArrayFn's injectPromotions asks the NONE element type
// for its nullable form, whose Verify fails (Java 4.14.2.0). Go answers the same
// code as a typed error, and the connection stays usable.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"fdb.dev/internal/relational/sqltest/testkit"

	"fdb.dev/internal/relational/relapi"
)

func TestFDB_ArrayUntypedEmptyElement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_arr_untyped")
	testkit.MustExec(t, setup, ctx, "CREATE DATABASE /FRL/testdb_arr_untyped")
	testkit.MustExec(t, setup, ctx, "CREATE SCHEMA TEMPLATE arr_untyped_tmpl "+
		"CREATE TABLE T (id BIGINT, PRIMARY KEY (id))")
	testkit.MustExec(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_arr_untyped/s WITH TEMPLATE arr_untyped_tmpl")
	db, err := sql.Open("fdbsql", fmt.Sprintf("fdbsql:///FRL/TESTDB_ARR_UNTYPED?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	testkit.MustExec(t, db, ctx, "INSERT INTO T VALUES (1)")

	for _, q := range []string{
		"SELECT [[]] FROM T",
		"SELECT [[], []] FROM T",
		"SELECT [[], [1]] FROM T",
		"SELECT [[1], []] FROM T",
		"SELECT [[], 1] FROM T",
		"SELECT [1, []] FROM T",
		"SELECT [(1, []), (1, 2)] FROM T",
		"SELECT [(1, 2), (1, [])] FROM T",
		"SELECT [[(1, [])], [(1, 2)]] FROM T",
		"SELECT [(1, []), (1, [])] FROM T",
		"SELECT [[(1, [])], [(1, [])]] FROM T",
	} {
		rows, err := db.QueryContext(ctx, q)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
			t.Errorf("%s: want XX000, got %v", q, err)
		}
		// The connection is not poisoned: the next statement on it answers.
		var id int64
		if err := db.QueryRowContext(ctx, "SELECT id FROM T").Scan(&id); err != nil || id != 1 {
			t.Fatalf("after %s: SELECT id = %d, %v", q, id, err)
		}
	}
}
