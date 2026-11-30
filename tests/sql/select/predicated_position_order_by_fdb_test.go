package sqltest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/sqltest/testkit"
)

// Only a bare integer literal is a position in Go's positional ORDER BY and
// GROUP BY extension (Java has none). `1 IS NULL` and `2 IN (1)` are
// expressions over a constant: a sort key that orders nothing, a group key that
// groups everything together. They were read as positions 1 and 2.
func TestFDB_PredicatedIntegerIsNotAPosition(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "predpos", `CREATE TABLE t (id BIGINT, a BIGINT, b BIGINT, g BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1, 1, 10, 1), (2, NULL, 20, 1), (3, 5, 30, 2), (4, NULL, 40, 2), (5, 7, 50, 2)`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sql     string
		want    []string
		wantErr string
	}{
		// The positional controls: ORDER BY 1 sorts by a (NULLs first), 2 by b.
		{sql: `SELECT a, b FROM t ORDER BY 1, b`, want: []string{"NULL|20", "NULL|40", "1|10", "5|30", "7|50"}},
		{sql: `SELECT a, b FROM t ORDER BY 2 DESC`, want: []string{"7|50", "NULL|40", "5|30", "NULL|20", "1|10"}},
		// A constant key then b: the order is b's.
		{sql: `SELECT a, b FROM t ORDER BY 1 IS NULL, b`, want: []string{"1|10", "NULL|20", "5|30", "NULL|40", "7|50"}},
		{sql: `SELECT a, b FROM t ORDER BY 1 IS NULL, b DESC`, want: []string{"7|50", "NULL|40", "5|30", "NULL|20", "1|10"}},
		{sql: `SELECT a, b FROM t ORDER BY 2 IN (1), b DESC`, want: []string{"7|50", "NULL|40", "5|30", "NULL|20", "1|10"}},
		// Position 2 does not exist here, which a predicated 2 does not care about.
		{sql: `SELECT a FROM t ORDER BY 2 IN (1)`, want: []string{"1", "NULL", "5", "NULL", "7"}},
		{sql: `SELECT a FROM t ORDER BY 2`, wantErr: "position 2 is out of range"},
		// The same through an aggregate query's ORDER BY.
		{sql: `SELECT g, COUNT(*) FROM t GROUP BY g ORDER BY 1 IS NULL, 2 DESC`, want: []string{"2|3", "1|2"}},
		// GROUP BY: a constant key puts every row in one group, so a bare g is not grouped.
		{sql: `SELECT COUNT(*) FROM t GROUP BY 1 IS NULL`, want: []string{"5"}},
		{sql: `SELECT g, COUNT(*) FROM t GROUP BY 1 IS NULL`, wantErr: "must appear in the GROUP BY clause"},
		{sql: `SELECT g, COUNT(*) FROM t GROUP BY 1`, want: []string{"1|2", "2|3"}},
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
			if !slices.Equal(got, c.want) {
				t.Errorf("rows %q, want %q", got, c.want)
			}
		})
	}
}

// The plan cache keys a positional integer by its value and a predicated one
// as a bound constant, so the two kinds of ORDER BY never share a plan.
func TestFDB_PredicatedPositionDoesNotShareAPlanWithAPosition(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "predposc", `CREATE TABLE t (id BIGINT, a BIGINT, b BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1, 3, 30), (2, 1, 20), (3, 2, 10)`); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		for _, c := range []struct {
			sql  string
			want []string
		}{
			{`SELECT a, b FROM t ORDER BY 1`, []string{"1|20", "2|10", "3|30"}},
			{`SELECT a, b FROM t ORDER BY 1 IS NULL, b`, []string{"2|10", "1|20", "3|30"}},
			{`SELECT a, b FROM t ORDER BY 2`, []string{"2|10", "1|20", "3|30"}},
			{`SELECT a, b FROM t ORDER BY 2 IS NULL, a`, []string{"1|20", "2|10", "3|30"}},
			{`SELECT a, b FROM t ORDER BY 1`, []string{"1|20", "2|10", "3|30"}},
		} {
			got, err := testkit.QueryRowStrings(t, ctx, db, c.sql)
			if err != nil {
				t.Fatalf("round %d %s: %v", round, c.sql, err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("round %d %s: rows %q, want %q", round, c.sql, got, c.want)
			}
		}
	}
}
