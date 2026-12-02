package sqltest

// A WHERE the planner cannot resolve (an unknown function; an IN subquery beside a
// QUALIFY) is a text-only filter that no plan can run: the statement fails closed.
// The SELECT of an INSERT and the right leg of an unparenthesized UNION ALL built
// such a WHERE together with a QUALIFY beside it and dropped the WHERE, so
// INSERT INTO o SELECT id, f, g FROM w WHERE nofn(f) > 1 QUALIFY f > 0 wrote every
// row of w. Each of them now ends as the top-level SELECT of the same text does.

import (
	"context"
	"errors"
	"slices"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_UnwalkableWhereBesideQualifyFailsClosed(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "unwq", `CREATE TABLE w (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))
		CREATE TABLE o (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO w VALUES (1, 1, 10), (2, 2, 20), (3, 3, 30)`); err != nil {
		t.Fatal(err)
	}
	rowsOf := func(q string) []string {
		t.Helper()
		rows, err := testkit.QueryRowStrings(t, ctx, db, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return rows
	}

	// Controls: a WHERE the planner resolves, beside a QUALIFY, plans and runs as a
	// SELECT, as the right leg of a UNION ALL, as the body of an INSERT, and in a
	// scalar subquery.
	if got := rowsOf(`SELECT f FROM w WHERE f > 1 QUALIFY f > 2`); !slices.Equal(got, []string{"3"}) {
		t.Fatalf("SELECT control = %q", got)
	}
	if got := rowsOf(`SELECT f FROM w WHERE f > 0 UNION ALL SELECT f FROM w WHERE f > 1 QUALIFY f > 2`); len(got) != 4 {
		t.Fatalf("UNION ALL control = %q, want four rows", got)
	}
	if got := rowsOf(`SELECT id, (SELECT x.f FROM w AS x WHERE x.id = 1 QUALIFY x.f > 100) FROM w WHERE id = 1`); !slices.Equal(got, []string{"1|NULL"}) {
		t.Fatalf("scalar subquery with a QUALIFY = %q, want the QUALIFY to filter the row away", got)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO o SELECT id, f, g FROM w WHERE f > 1 QUALIFY f > 2`); err != nil {
		t.Fatalf("INSERT control: %v", err)
	}
	if got := rowsOf(`SELECT id FROM o`); !slices.Equal(got, []string{"3"}) {
		t.Fatalf("INSERT control wrote %q, want the one row", got)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM o`); err != nil {
		t.Fatal(err)
	}

	wheres := []string{
		`nofn(f) > 1`,
		`nofn(f) > 1 AND EXISTS (SELECT 1 FROM w AS x WHERE x.id = w.id)`,
		`f IN (SELECT id FROM w AS x)`,
	}
	qualifies := []string{`f > 0`, `f > 100`}
	t.Run("statements", func(t *testing.T) {
		for _, where := range wheres {
			for _, qualify := range qualifies {
				body := `SELECT id, f, g FROM w WHERE ` + where + ` QUALIFY ` + qualify
				t.Run(where+" | "+qualify, func(t *testing.T) {
					t.Parallel()
					// The top-level SELECT of the text fails closed; the INSERT and the
					// UNION ALL end in the same SQLSTATE.
					_, selectErr := testkit.QueryRowStrings(t, ctx, db, body)
					var want *api.Error
					if !errors.As(selectErr, &want) {
						t.Fatalf("SELECT %q: err = %v, want a SQL error", body, selectErr)
					}
					_, insertErr := db.ExecContext(ctx, `INSERT INTO o `+body)
					_, unionErr := testkit.QueryRowStrings(t, ctx, db, `SELECT id, f, g FROM w UNION ALL `+body)
					for name, err := range map[string]error{"INSERT": insertErr, "UNION ALL": unionErr} {
						var got *api.Error
						if !errors.As(err, &got) {
							t.Fatalf("%s accepted %q (err %v); the SELECT fails with %s %q", name, body, err, want.Code, want.Message)
						}
						if got.Code != want.Code {
							t.Errorf("%s of %q ends in %s %q, want %s as the SELECT does", name, body, got.Code, got.Message, want.Code)
						}
					}
				})
			}
		}
	})
	if got := rowsOf(`SELECT id FROM o`); len(got) != 0 {
		t.Fatalf("the INSERTs wrote %q, want no row", got)
	}
}
