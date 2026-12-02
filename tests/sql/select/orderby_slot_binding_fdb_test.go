package sqltest

// An ORDER BY key that spells a select item, a group key or an alias binds to that
// output slot; any other key is resolved against the input. A key that binds to the
// wrong slot sorts by the wrong column and nothing else shows it: the plan is valid
// and the rows come back in an order. The rows are therefore read in order, over
// plain, grouped, joined, UNION, derived and CTE blocks, with the key written
// respelled (case, whitespace, a qualifier present or absent), as an alias, as a
// position, as a column of the name an alias also has, and with parameters.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_OrderBySlotBinding(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_ob_slot_binding")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_ob_slot_binding")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA TEMPLATE ob_slot_binding "+
		"CREATE TABLE t (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id)) "+
		"CREATE TABLE u (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_ob_slot_binding/s WITH TEMPLATE ob_slot_binding")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_OB_SLOT_BINDING?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// By f the ids run 2, 3, 1, 5, 4; by g 1, 3, 2, 4, 5; by u.g 5, 4, 3, 2, 1; no two
	// rows of a column are equal, so a key bound to another column changes the order.
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t VALUES (1, 3, 10, 'b'), (2, 1, 30, 'a'), (3, 2, 20, 'c'), (4, 5, 40, 'b'), (5, 4, 50, 'a')")
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO u VALUES (1, 10, 500), (2, 20, 400), (3, 30, 300), (4, 40, 200), (5, 50, 100)")

	run := func(q string, args ...any) string {
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return errorCode(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return errorCode(err)
		}
		var out []string
		for rows.Next() {
			cells := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cells {
				ptrs[i] = &cells[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return errorCode(err)
			}
			parts := make([]string, len(cells))
			for i, c := range cells {
				parts[i] = fmt.Sprintf("%v", c)
			}
			out = append(out, "["+strings.Join(parts, " ")+"]")
		}
		if err := rows.Err(); err != nil {
			return errorCode(err)
		}
		return strings.Join(out, " ")
	}

	const (
		byF    = "[2 30] [3 20] [4 10] [5 50] [6 40]"
		byFRev = "[6 40] [5 50] [4 10] [3 20] [2 30]"
		byG    = "[4 10] [3 20] [2 30] [6 40] [5 50]"
	)
	for _, tc := range []struct {
		name string
		q    string
		args []any
		want string // rows in order, or "ERR <sqlstate>"
	}{
		// plain: the key spells the computed item
		{"plain item, same spelling", "SELECT f + 1, g FROM t ORDER BY f + 1", nil, byF},
		{"plain item, upper case", "SELECT f + 1, g FROM t ORDER BY F+1", nil, byF},
		{"plain item, spaces", "SELECT f + 1, g FROM t ORDER BY f  +  1", nil, byF},
		{"plain item, qualified", "SELECT f + 1, g FROM t ORDER BY t.f + 1", nil, byF},
		{"plain item, qualified in the list", "SELECT t.f + 1, g FROM t ORDER BY f + 1", nil, byF},
		{"plain item, descending", "SELECT f + 1, g FROM t ORDER BY f + 1 DESC", nil, byFRev},
		{"plain item, another column", "SELECT f + 1, g FROM t ORDER BY g", nil, byG},
		{"plain item, position", "SELECT f + 1, g FROM t ORDER BY 1", nil, byF},
		{"plain item, position 2 descending", "SELECT f + 1, g FROM t ORDER BY 2 DESC", nil, "[5 50] [6 40] [2 30] [3 20] [4 10]"},
		{"plain item, another expression", "SELECT f + 1, g FROM t ORDER BY g + 1 DESC", nil, "[5 50] [6 40] [2 30] [3 20] [4 10]"},
		{"plain item, the column of the item", "SELECT f + 1, g FROM t ORDER BY f", nil, byF},
		{"plain item, limit", "SELECT f + 1, g FROM t ORDER BY F+1 DESC LIMIT 2", nil, "[6 40] [5 50]"},
		{"plain item, two keys", "SELECT f + 1, g FROM t ORDER BY g DESC, F+1", nil, "[5 50] [6 40] [2 30] [3 20] [4 10]"},
		// plain: an alias, and an alias that is the name of another column
		{"alias, by the alias", "SELECT f + 1 AS x, g AS y FROM t ORDER BY x", nil, byF},
		{"alias, upper case", "SELECT f + 1 AS x, g AS y FROM t ORDER BY X DESC", nil, byFRev},
		{"alias, by the expression", "SELECT f + 1 AS x, g AS y FROM t ORDER BY f + 1", nil, byF},
		{"alias, by the second alias", "SELECT f + 1 AS x, g AS y FROM t ORDER BY y", nil, byG},
		{"alias, by the column of the second", "SELECT f + 1 AS x, g AS y FROM t ORDER BY g", nil, byG},
		{"alias named like another column, by the alias", "SELECT g AS f, f AS g FROM t ORDER BY f", nil, "[10 3] [20 2] [30 1] [40 5] [50 4]"},
		{"alias named like another column, by the qualified column", "SELECT g AS f, f AS g FROM t ORDER BY t.f", nil, "[30 1] [20 2] [10 3] [50 4] [40 5]"},
		{"alias named like another column, by the other alias", "SELECT g AS f, f AS g FROM t ORDER BY g", nil, "[30 1] [20 2] [10 3] [50 4] [40 5]"},
		{"alias named like another column, by the other qualified column", "SELECT g AS f, f AS g FROM t ORDER BY t.g", nil, "[10 3] [20 2] [30 1] [40 5] [50 4]"},
		{"alias named like another column, by a position", "SELECT g AS f, f AS g FROM t ORDER BY 2", nil, "[30 1] [20 2] [10 3] [50 4] [40 5]"},
		{"computed alias named like a column, by the alias", "SELECT f + 1 AS g, g AS f FROM t ORDER BY g", nil, byF},
		{"computed alias named like a column, by the qualified column", "SELECT f + 1 AS g, g AS f FROM t ORDER BY t.g", nil, byG},
		{"computed alias named like a column, by the other alias", "SELECT f + 1 AS g, g AS f FROM t ORDER BY f", nil, byG},
		// plain: parameters
		{"? item, the same marker", "SELECT f * ?, g FROM t ORDER BY f * ?", []any{-1, -1}, "[-5 40] [-4 50] [-3 10] [-2 20] [-1 30]"},
		{"named parameter, the same name", "SELECT f * ?p, g FROM t ORDER BY f * ?p", []any{sql.Named("p", -1)}, "[-5 40] [-4 50] [-3 10] [-2 20] [-1 30]"},
		{"named parameter, upper case name", "SELECT f * ?p, g FROM t ORDER BY f * ?P", []any{sql.Named("p", -1)}, "[-5 40] [-4 50] [-3 10] [-2 20] [-1 30]"},
		{"named parameter, another name, the same value", "SELECT f * ?p, g FROM t ORDER BY f * ?q", []any{sql.Named("p", -1), sql.Named("q", -1)}, "[-5 40] [-4 50] [-3 10] [-2 20] [-1 30]"},
		{"named parameter, another name, another value", "SELECT f * ?p, g FROM t ORDER BY f * ?q", []any{sql.Named("p", -1), sql.Named("q", 1)}, "[-1 30] [-2 20] [-3 10] [-4 50] [-5 40]"},
		// grouped
		{"grouped, the key", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY s DESC", nil, "[c 20 1] [b 50 2] [a 80 2]"},
		{"grouped, the key, upper case", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY S DESC", nil, "[c 20 1] [b 50 2] [a 80 2]"},
		{"grouped, the key, qualified", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY t.s DESC", nil, "[c 20 1] [b 50 2] [a 80 2]"},
		{"grouped, the aggregate", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY SUM(g) DESC", nil, "[a 80 2] [b 50 2] [c 20 1]"},
		{"grouped, the aggregate respelled", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY sum( G )", nil, "[c 20 1] [b 50 2] [a 80 2]"},
		{"grouped, the alias of the aggregate", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY tot", nil, "[c 20 1] [b 50 2] [a 80 2]"},
		{"grouped, the count respelled, then the key", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY count( * ) DESC, S DESC", nil, "[b 50 2] [a 80 2] [c 20 1]"},
		{"grouped, a position", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY 2 DESC", nil, "[a 80 2] [b 50 2] [c 20 1]"},
		{"grouped, an aggregate that is not selected", "SELECT s, SUM(g) AS tot, COUNT(*) FROM t GROUP BY s ORDER BY MAX(f)", nil, "[c 20 1] [a 80 2] [b 50 2]"},
		{"grouped, two aggregates that are not selected", "SELECT s FROM t GROUP BY s ORDER BY MIN(f) + 0, MAX(f) + 0", nil, "[a] [c] [b]"},
		{"grouped, an aggregate that is not selected, descending", "SELECT s FROM t GROUP BY s ORDER BY max( f ) DESC", nil, "[b] [a] [c]"},
		{"grouped, a limit", "SELECT s, COUNT(*) FROM t GROUP BY s ORDER BY COUNT(*) DESC, s LIMIT 1", nil, "[a 2]"},
		{"grouped key expression", "SELECT f + 1 AS k, COUNT(*) AS c FROM t GROUP BY f + 1 ORDER BY F+1 DESC", nil, "[6 1] [5 1] [4 1] [3 1] [2 1]"},
		{"grouped key expression, the alias", "SELECT f + 1 AS k, COUNT(*) AS c FROM t GROUP BY f + 1 ORDER BY k DESC", nil, "[6 1] [5 1] [4 1] [3 1] [2 1]"},
		{"grouped key expression, qualified", "SELECT f + 1 AS k, COUNT(*) AS c FROM t GROUP BY f + 1 ORDER BY t.f + 1", nil, "[2 1] [3 1] [4 1] [5 1] [6 1]"},
		{"grouped key not selected", "SELECT COUNT(*) FROM t GROUP BY f + 1 ORDER BY f + 1 DESC", nil, "[1] [1] [1] [1] [1]"},
		{"grouped key expression, a comparison", "SELECT f > 2, COUNT(*) FROM t GROUP BY f > 2 ORDER BY F  >  2 DESC", nil, "[true 3] [false 2]"},
		{"grouped, GROUP BY alias", "SELECT f AS z, COUNT(*) FROM t GROUP BY f AS z ORDER BY z DESC", nil, "[5 1] [4 1] [3 1] [2 1] [1 1]"},
		{"grouped, GROUP BY alias, the column", "SELECT f AS z, COUNT(*) FROM t GROUP BY f AS z ORDER BY t.f", nil, "[1 1] [2 1] [3 1] [4 1] [5 1]"},
		{"grouped named parameter key", "SELECT f > ?p, COUNT(*) FROM t GROUP BY f > ?p ORDER BY f > ?P DESC", []any{sql.Named("p", 2)}, "[true 3] [false 2]"},
		// joined
		{"joined, the computed item", "SELECT t.f + 1 AS a, u.g AS b FROM t JOIN u ON t.id = u.id ORDER BY T.F+1", nil, "[2 400] [3 300] [4 500] [5 100] [6 200]"},
		{"joined, the alias", "SELECT t.f + 1 AS a, u.g AS b FROM t JOIN u ON t.id = u.id ORDER BY b", nil, "[5 100] [6 200] [3 300] [2 400] [4 500]"},
		{"joined, the other table's column", "SELECT t.g, u.g FROM t JOIN u ON t.id = u.id ORDER BY u.g", nil, "[50 100] [40 200] [20 300] [30 400] [10 500]"},
		{"joined, the first table's column", "SELECT t.g, u.g FROM t JOIN u ON t.id = u.id ORDER BY t.g", nil, "[10 500] [20 300] [30 400] [40 200] [50 100]"},
		{"joined, the shared name", "SELECT t.g, u.g FROM t JOIN u ON t.id = u.id ORDER BY g", nil, "ERR 42702"},
		{"joined, a position", "SELECT t.g, u.g FROM t JOIN u ON t.id = u.id ORDER BY 2", nil, "[50 100] [40 200] [20 300] [30 400] [10 500]"},
		{"joined, grouped aggregate", "SELECT t.s, SUM(u.g) AS tot FROM t JOIN u ON t.id = u.id GROUP BY t.s ORDER BY SUM(u.g) DESC", nil, "[b 700] [a 500] [c 300]"},
		{"joined, grouped key", "SELECT t.s, SUM(u.g) AS tot FROM t JOIN u ON t.id = u.id GROUP BY t.s ORDER BY T.S DESC", nil, "[c 300] [b 700] [a 500]"},
		// UNION
		{"union, the column", "SELECT f FROM t UNION ALL SELECT f FROM u ORDER BY f DESC LIMIT 3", nil, "[50] [40] [30]"},
		{"union, the position", "SELECT f FROM t UNION ALL SELECT f FROM u ORDER BY 1 LIMIT 3", nil, "[1] [2] [3]"},
		{"union, the other column's position", "SELECT f, g FROM t UNION ALL SELECT f, g FROM u ORDER BY 2 DESC LIMIT 2", nil, "[10 500] [20 400]"},
		// derived
		{"derived, the alias", "SELECT d.k, d.g FROM (SELECT f + 1 AS k, g FROM t) d ORDER BY d.k DESC", nil, "[6 40] [5 50] [4 10] [3 20] [2 30]"},
		{"derived, the bare alias", "SELECT d.k, d.g FROM (SELECT f + 1 AS k, g FROM t) d ORDER BY K", nil, byF},
		{"derived, the other column", "SELECT d.k, d.g FROM (SELECT f + 1 AS k, g FROM t) d ORDER BY d.g", nil, byG},
		{"derived, a star", "SELECT * FROM (SELECT f + 1 AS k, g FROM t) d ORDER BY g DESC", nil, "[5 50] [6 40] [2 30] [3 20] [4 10]"},
		{"derived, an inner sort", "SELECT * FROM (SELECT f, g FROM t ORDER BY f DESC) d ORDER BY g", nil, "[3 10] [2 20] [1 30] [5 40] [4 50]"},
		{"derived grouped, by the aggregate's alias", "SELECT * FROM (SELECT s, COUNT(*) AS n, SUM(g) AS tot FROM t GROUP BY s) d ORDER BY tot DESC", nil, "[a 2 80] [b 2 50] [c 1 20]"},
		{"derived grouped, by two columns", "SELECT * FROM (SELECT s, COUNT(*) AS n, SUM(g) AS tot FROM t GROUP BY s) d ORDER BY n DESC, S DESC", nil, "[b 2 50] [a 2 80] [c 1 20]"},
		{"derived grouped, the key", "SELECT d.s, d.n FROM (SELECT s, COUNT(*) AS n FROM t GROUP BY s) d ORDER BY d.s DESC", nil, "[c 1] [b 2] [a 2]"},
		// CTE
		{"CTE, the alias", "WITH c AS (SELECT f + 1 AS k, g FROM t) SELECT k, g FROM c ORDER BY K", nil, byF},
		{"CTE, the other column", "WITH c AS (SELECT f + 1 AS k, g FROM t) SELECT * FROM c ORDER BY c.g DESC", nil, "[5 50] [6 40] [2 30] [3 20] [4 10]"},
		{"CTE grouped", "WITH c AS (SELECT s, COUNT(*) AS n, SUM(g) AS tot FROM t GROUP BY s) SELECT s, tot FROM c ORDER BY n DESC, s DESC", nil, "[b 50] [a 80] [c 20]"},
		{"CTE, grouped outside", "WITH c AS (SELECT s, g FROM t) SELECT s, SUM(g) FROM c GROUP BY s ORDER BY SUM(g) DESC", nil, "[a 80] [b 50] [c 20]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.q, tc.args...); got != tc.want {
				t.Errorf("%s\n  got:  %s\n  want: %s", tc.q, got, tc.want)
			}
		})
	}
}

// Two unnamed ? markers spell one expression whatever is bound to them, so a key
// `f * ?` over a list item `f * ?` binds to that item although its value differs.
// This is the current behavior, kept until an ORDER BY key is compared by its
// resolved value (TODO.md: two unnamed ? are one identity): the rows below are
// sorted by f * 1 where the key says f * -1.
func TestFDB_OrderByTwoUnnamedParametersAreOneIdentity(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_ob_unnamed_param")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_ob_unnamed_param")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA TEMPLATE ob_unnamed_param "+
		"CREATE TABLE t (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_ob_unnamed_param/s WITH TEMPLATE ob_unnamed_param")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_OB_UNNAMED_PARAM?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t VALUES (1, 3, 10), (2, 1, 30), (3, 2, 20), (4, 5, 40), (5, 4, 50)")
	rows, err := db.QueryContext(ctx, "SELECT f * ?, g FROM t ORDER BY f * ?", 1, -1)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("[%d %d]", a, b))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := "[1 30] [2 20] [3 10] [4 50] [5 40]"; strings.Join(got, " ") != want {
		t.Errorf("got %s, want %s", strings.Join(got, " "), want)
	}
}

func errorCode(err error) string {
	var ae *api.Error
	if errors.As(err, &ae) {
		return "ERR " + string(ae.Code)
	}
	return "ERR " + err.Error()
}
