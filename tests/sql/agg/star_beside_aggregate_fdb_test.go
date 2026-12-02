package sqltest

// A star, a written-out column or a column beside an aggregate of the HAVING or the
// ORDER BY of a block with no GROUP BY is a column of one group that is no value of the
// group: 42803, as it is beside an aggregate of the select list. SELECT * FROM w HAVING
// COUNT(*) > 1 planned the bare aggregate and answered its row (5), a qualified star
// ended XX000, the written-out columns 0AF00, and an INSERT ... SELECT of any of them
// failed after planning with a type mismatch or an internal error. Java drops the
// HAVING and answers (and inserts) every row (conformance/star_beside_aggregate_java_probe_test.go,
// DIVERGENCES.md); Go refuses, over rows and over none, in every context a block is
// built in, and the INSERT writes nothing.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_StarBesideAggregateWithoutGroupBy(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "staragg", `CREATE TABLE w (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id))
		CREATE TABLE z (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id))
		CREATE TABLE h (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))
		CREATE TABLE w2 (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id))
		CREATE TABLE h2 (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO w VALUES (1, 1, 1, 'x'), (2, NULL, 1, 'y'), (3, 5, 2, NULL), (4, NULL, 2, 'z'), (5, 7, 2, 'w')`,
		`INSERT INTO h VALUES (1, 1, 1), (2, 5, 2), (3, 9, 2)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	// Each statement is refused 42803 over w (five rows) and over z (none): the
	// {T} is the table.
	refused := []string{
		`SELECT * FROM {T} HAVING COUNT(*) > 1`,
		`SELECT * FROM {T} HAVING COUNT(*) > 100`,
		`SELECT * FROM {T} HAVING SUM(f) > 1`,
		`SELECT * FROM {T} HAVING MAX(f) > 1`,
		`SELECT * FROM {T} ORDER BY COUNT(*)`,
		`SELECT * FROM {T} HAVING COUNT(*) > 100 ORDER BY id`,
		`SELECT * FROM {T} x HAVING COUNT(*) > 1`,
		`SELECT {T}.* FROM {T} HAVING COUNT(*) > 1`,
		`SELECT x.* FROM {T} x HAVING COUNT(*) > 1`,
		`SELECT x.* FROM {T} x ORDER BY COUNT(*)`,
		`SELECT DISTINCT * FROM {T} HAVING COUNT(*) > 1`,
		`SELECT * FROM {T} HAVING COUNT(*) > 1 LIMIT 1`,
		`SELECT id, f, g, s FROM {T} HAVING COUNT(*) > 1`,
		`SELECT f FROM {T} HAVING COUNT(*) > 1`,
		`SELECT x.id, x.f FROM {T} x HAVING COUNT(*) > 1`,
		`SELECT f FROM {T} ORDER BY COUNT(*)`,
		// A join, each leg's qualifier.
		`SELECT * FROM {T} JOIN h ON {T}.id = h.id HAVING COUNT(*) > 1`,
		`SELECT {T}.* FROM {T} JOIN h ON {T}.id = h.id HAVING COUNT(*) > 1`,
		`SELECT h.* FROM {T} JOIN h ON {T}.id = h.id HAVING COUNT(*) > 1`,
		`SELECT h.* FROM {T} JOIN h ON {T}.id = h.id ORDER BY COUNT(*)`,
		// A derived table and a CTE as the source.
		`SELECT * FROM (SELECT id, f FROM {T}) d HAVING COUNT(*) > 1`,
		`SELECT d.* FROM (SELECT id, f FROM {T}) d HAVING COUNT(*) > 1`,
		`WITH c AS (SELECT id, f FROM {T}) SELECT * FROM c HAVING COUNT(*) > 1`,
		`WITH c AS (SELECT id, f FROM {T}) SELECT c.* FROM c HAVING COUNT(*) > 1`,
		// The block as a derived table, a CTE, EXISTS, IN, a scalar subquery and a UNION leg.
		`SELECT * FROM (SELECT * FROM {T} HAVING COUNT(*) > 1) q`,
		`SELECT id FROM (SELECT {T}.* FROM {T} HAVING COUNT(*) > 1) q`,
		`WITH c AS (SELECT * FROM {T} HAVING COUNT(*) > 1) SELECT id FROM c`,
		`SELECT id FROM h WHERE EXISTS (SELECT * FROM {T} HAVING COUNT(*) > 1)`,
		`SELECT id FROM h WHERE EXISTS (SELECT {T}.* FROM {T} HAVING COUNT(*) > 1)`,
		`SELECT id FROM h WHERE EXISTS (SELECT f FROM {T} HAVING COUNT(*) > 1)`,
		`SELECT (SELECT f FROM {T} HAVING COUNT(*) > 1) FROM h`,
		`SELECT * FROM {T} HAVING COUNT(*) > 1 UNION ALL SELECT * FROM w2`,
		`SELECT * FROM w2 UNION ALL SELECT * FROM {T} HAVING COUNT(*) > 1`,
		`SELECT * FROM w2 UNION ALL SELECT {T}.* FROM {T} HAVING COUNT(*) > 1`,
		`(SELECT * FROM w2) UNION ALL (SELECT id, f, g, s FROM {T} ORDER BY COUNT(*))`,
	}
	for _, tbl := range []string{"w", "z"} {
		for _, q := range refused {
			q := strings.ReplaceAll(q, "{T}", tbl)
			t.Run(q, func(t *testing.T) {
				t.Parallel()
				rows, err := testkit.QueryRowStrings(t, ctx, db, q)
				wantUngrouped(t, err, rows)
			})
		}
	}

	// The planner declines an IN subquery before it builds the block, so it never
	// answers either.
	for _, tbl := range []string{"w", "z"} {
		q := "SELECT id FROM h WHERE id IN (SELECT id FROM " + tbl + " HAVING COUNT(*) > 1)"
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			if rows, err := testkit.QueryRowStrings(t, ctx, db, q); err == nil {
				t.Fatalf("accepted, answering rows %q", rows)
			}
		})
	}

	// INSERT ... SELECT of the same blocks writes nothing: each is refused, and the
	// target is still empty.
	for _, q := range []string{
		`INSERT INTO w2 SELECT * FROM w HAVING COUNT(*) > 1`,
		`INSERT INTO w2 SELECT * FROM w HAVING COUNT(*) > 100`,
		`INSERT INTO w2 SELECT w.* FROM w HAVING COUNT(*) > 1`,
		`INSERT INTO w2 SELECT x.* FROM w x HAVING COUNT(*) > 1`,
		`INSERT INTO w2 SELECT id, f, g, s FROM w HAVING COUNT(*) > 1`,
		`INSERT INTO w2 SELECT w.* FROM w ORDER BY COUNT(*)`,
		`INSERT INTO w2 SELECT * FROM z HAVING COUNT(*) > 1`,
		`INSERT INTO h2 SELECT h.* FROM w JOIN h ON w.id = h.id HAVING COUNT(*) > 1`,
		`INSERT INTO h2 SELECT * FROM h HAVING COUNT(*) > 1`,
		`INSERT INTO h2 SELECT id, f, g FROM h HAVING COUNT(*) > 1`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			_, err := db.ExecContext(ctx, q)
			wantUngrouped(t, err, nil)
		})
	}
	t.Run("the inserts wrote nothing", func(t *testing.T) {
		// Subtests above run in parallel and finish before this one runs.
		for _, tbl := range []string{"w2", "h2"} {
			rows, err := testkit.QueryRowStrings(t, ctx, db, "SELECT COUNT(*) FROM "+tbl)
			if err != nil || !slices.Equal(rows, []string{"0"}) {
				t.Errorf("SELECT COUNT(*) FROM %s = %q, %v; want 0 rows written", tbl, rows, err)
			}
		}
	})

	// What the refusal does not touch answers as before.
	for _, c := range []struct {
		sql  string
		want []string
	}{
		{`SELECT COUNT(*) FROM w HAVING COUNT(*) > 1`, []string{"5"}},
		{`SELECT COUNT(*) FROM w HAVING COUNT(*) > 100`, nil},
		{`SELECT COUNT(*) FROM z HAVING COUNT(*) < 100`, []string{"0"}},
		{`SELECT SUM(f) FROM w HAVING COUNT(*) > 1`, []string{"13"}},
		{`SELECT 1 FROM w HAVING COUNT(*) > 1`, []string{"1"}},
		{`SELECT 1 FROM w HAVING COUNT(*) > 100`, nil},
		{`SELECT 1 FROM w ORDER BY COUNT(*)`, []string{"1"}},
		{`SELECT g, COUNT(*) FROM w GROUP BY g HAVING COUNT(*) > 2`, []string{"2|3"}},
		{`SELECT g FROM w GROUP BY g HAVING COUNT(*) > 1`, []string{"1", "2"}},
		{`SELECT id FROM h WHERE EXISTS (SELECT 1 FROM w HAVING COUNT(*) > 1)`, []string{"1", "2", "3"}},
		{`SELECT id FROM h WHERE EXISTS (SELECT 1 FROM w HAVING COUNT(*) > 100)`, nil},
		// An enclosing block's star is a constant of the subquery's one group.
		{`SELECT id FROM h WHERE EXISTS (SELECT h.* FROM w HAVING COUNT(*) > 1)`, []string{"1", "2", "3"}},
		{`SELECT id FROM h WHERE EXISTS (SELECT h.* FROM w HAVING COUNT(*) > 100)`, nil},
	} {
		t.Run("answers: "+c.sql, func(t *testing.T) {
			t.Parallel()
			got, err := testkit.QueryRowStrings(t, ctx, db, c.sql)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("rows %q, want %q", got, c.want)
			}
		})
	}
	// A HAVING with no aggregate is dropped, as in Java, and a star over it is not refused.
	t.Run("answers: a star with a HAVING that holds no aggregate", func(t *testing.T) {
		t.Parallel()
		got, err := testkit.QueryRowStrings(t, ctx, db, `SELECT * FROM w HAVING f > 5`)
		if err != nil || len(got) != 5 {
			t.Errorf("rows %q, err %v; want the five rows", got, err)
		}
	})

	// The faults the block holds earlier keep their place.
	for _, c := range []struct {
		sql  string
		code api.ErrorCode
	}{
		{`SELECT * FROM zz HAVING COUNT(*) > 1`, api.ErrCodeUndefinedTable},
		{`SELECT f FROM zz HAVING COUNT(*) > 1`, api.ErrCodeUndefinedTable},
		{`SELECT * FROM w WHERE nope > 1 HAVING COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT nope FROM w HAVING COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT * FROM w HAVING COUNT(nope) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT * FROM w HAVING COUNT(*) > 1 ORDER BY nope`, api.ErrCodeUndefinedColumn},
		{`SELECT * FROM w JOIN h ON w.nope = h.id HAVING COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT zz.* FROM w HAVING COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT id FROM w JOIN h ON w.id = h.id HAVING COUNT(*) > 1`, api.ErrCodeAmbiguousColumn},
		{`SELECT nofn(f) FROM w HAVING COUNT(*) > 1`, api.ErrCodeUnsupportedQuery},
	} {
		t.Run("first: "+c.sql, func(t *testing.T) {
			t.Parallel()
			_, err := testkit.QueryRowStrings(t, ctx, db, c.sql)
			var apiErr *api.Error
			if !errors.As(err, &apiErr) || apiErr.Code != c.code {
				t.Fatalf("err = %v, want code %s", err, c.code)
			}
		})
	}
}

// wantUngrouped fails the test unless err is the 42803 of a column outside an
// aggregate in a block that is one group; rows is what the statement answered, shown
// when it was accepted.
func wantUngrouped(t *testing.T, err error, rows []string) {
	t.Helper()
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("accepted, answering rows %q (err %v); want 42803", rows, err)
	}
	if apiErr.Code != api.ErrCodeGroupingError || !strings.Contains(apiErr.Message, "must appear in the GROUP BY clause or be used in an aggregate function") {
		t.Fatalf("err = %s %q, want 42803 \"column ... must appear in the GROUP BY clause\"", apiErr.Code, apiErr.Message)
	}
}
