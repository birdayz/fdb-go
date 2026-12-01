package sqltest

// An aggregate function in a per-row clause (WHERE, ON, the QUALIFY of a block
// with no aggregate) is invalid SQL: the clause runs before any grouping.
//
// Go planned it as an ordinary predicate. Over a source with rows the first
// evaluation failed with a grouping error, so the failure depended on the data:
// over an empty source (an empty table, the right side of a LEFT JOIN, the body
// of an EXISTS) the statement was accepted and answered no rows, or, for a LEFT
// JOIN, every row of the left side. EXPLAIN planned it, and so did a DML
// statement over an empty table.
//
// Java's live answer is measured by conformance/aggregate_in_where_java_probe_test.go:
// XXXXX "unable to eval an aggregation function with eval()", raised after every
// plan-time diagnostic, in every position probed. Go now answers it at plan time,
// after the planner's own diagnostics, whatever the data. DIVERGENCES.md records
// the one difference: Java raises it on the first row it evaluates, so over an
// empty source it answers an empty result.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

const aggInRowClauseMessage = "unable to eval an aggregation function with eval()"

func TestFDB_AggregateInRowClause(t *testing.T) {
	t.Parallel()
	db := testkit.SetupPlanShapeDB(t, "aggrow", `CREATE TABLE t (id BIGINT, a BIGINT, g BIGINT, PRIMARY KEY (id))
		CREATE TABLE e (id BIGINT, a BIGINT, g BIGINT, PRIMARY KEY (id))
		CREATE TABLE t2 (id BIGINT, a BIGINT, PRIMARY KEY (id))`)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1, 1, 1), (2, NULL, 1), (3, 5, 2), (4, NULL, 2), (5, 7, 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t2 VALUES (1, 1), (2, 5)`); err != nil {
		t.Fatal(err)
	}

	// Every statement here names an aggregate in a per-row clause, over a source
	// with rows (t) and over one with none (e).
	rejected := []string{
		// WHERE, each aggregate, over rows and over an empty table.
		`SELECT id FROM t WHERE COUNT(*) > 1`,
		`SELECT id FROM e WHERE COUNT(*) > 1`,
		`SELECT id FROM t WHERE COUNT(a) > 1`,
		`SELECT id FROM t WHERE SUM(a) > 1`,
		`SELECT id FROM e WHERE MIN(a) > 1`,
		`SELECT id FROM t WHERE MAX(a) > 1`,
		`SELECT id FROM e WHERE AVG(a) > 1`,
		`SELECT id FROM e WHERE ARRAY_AGG(a) IS NOT NULL`,
		// Inside a larger predicate.
		`SELECT id FROM e WHERE a > 1 AND COUNT(*) > 1`,
		`SELECT id FROM e WHERE a > 1 OR COUNT(*) > 1`,
		`SELECT id FROM e WHERE NOT (COUNT(*) > 1)`,
		`SELECT id FROM e WHERE COUNT(*) + a > 1`,
		`SELECT id FROM e WHERE a BETWEEN 1 AND COUNT(*)`,
		`SELECT id FROM e WHERE a IN (COUNT(*), 5)`,
		`SELECT id FROM e WHERE COUNT(*) IS NOT NULL`,
		`SELECT id FROM e WHERE CASE WHEN COUNT(*) > 1 THEN true ELSE false END`,
		`SELECT id FROM t WHERE COUNT(*) > 1 LIMIT 0`,
		`SELECT DISTINCT g FROM e WHERE COUNT(*) > 1`,
		`SELECT id FROM e WHERE COUNT(*) > 1 ORDER BY id`,
		// Beside GROUP BY and in a select list that holds an aggregate.
		`SELECT g, COUNT(*) FROM t WHERE COUNT(*) > 1 GROUP BY g`,
		`SELECT g FROM e WHERE SUM(a) > 1 GROUP BY g`,
		`SELECT g, SUM(a) FROM e WHERE MIN(a) > 0 GROUP BY g`,
		`SELECT g FROM e WHERE SUM(a) > 1 GROUP BY g HAVING COUNT(*) > 1`,
		`SELECT COUNT(*) FROM e WHERE COUNT(*) > 100`,
		// ON, inner and outer, over rows and over an empty right side.
		`SELECT t.id FROM t JOIN e ON COUNT(*) > 1`,
		`SELECT t.id FROM t JOIN t2 ON t.id = t2.id AND SUM(t.a) > 1`,
		`SELECT t.id FROM t LEFT JOIN e ON COUNT(*) > 1`,
		`SELECT t.id FROM t LEFT JOIN t2 ON t.id = t2.id AND COUNT(*) > 1`,
		// Another block: a derived table, a CTE, a UNION leg, a subquery.
		`SELECT * FROM (SELECT id FROM e WHERE COUNT(*) > 1) q`,
		`SELECT q.g FROM (SELECT g FROM e WHERE SUM(a) > 1 GROUP BY g) q`,
		`SELECT q.id FROM (SELECT id FROM e) q WHERE COUNT(*) > 1`,
		`WITH c AS (SELECT id FROM e WHERE COUNT(*) > 1) SELECT id FROM c`,
		`SELECT id FROM t UNION ALL SELECT id FROM e WHERE COUNT(*) > 1`,
		`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM e WHERE COUNT(*) > 1)`,
		`SELECT id FROM e WHERE EXISTS (SELECT 1 FROM t WHERE COUNT(*) > 1)`,
		`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.a = COUNT(t.a))`,
		`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM t2 WHERE t2.a > SUM(t.a))`,
		`SELECT t.id FROM t JOIN t2 ON t.id = t2.id AND EXISTS (SELECT 1 FROM e WHERE COUNT(*) > 1)`,
		// QUALIFY of a block with no aggregate is a per-row filter.
		`SELECT id FROM t QUALIFY COUNT(*) > 1`,
		`SELECT id FROM e QUALIFY SUM(a) > 1`,
		`SELECT id FROM t WHERE a > 0 QUALIFY COUNT(*) > 1`,
		// EXPLAIN plans the statement it describes.
		`EXPLAIN SELECT id FROM e WHERE COUNT(*) > 1`,
		`EXPLAIN SELECT t.id FROM t JOIN e ON COUNT(*) > 1`,
	}
	for _, q := range rejected {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			rows, err := testkit.QueryRowStrings(t, ctx, db, q)
			wantAggInRowClause(t, err, rows)
		})
	}

	// DML: the WHERE of DELETE and UPDATE, and the body of an INSERT.
	for _, q := range []string{
		`DELETE FROM e WHERE COUNT(*) > 1`,
		`DELETE FROM t WHERE SUM(a) > 100`,
		`UPDATE e SET a = 1 WHERE COUNT(*) > 1`,
		`UPDATE t SET a = 1 WHERE MIN(a) > 100`,
		`INSERT INTO e SELECT id + 10, a, g FROM e WHERE COUNT(*) > 1`,
		`INSERT INTO e SELECT id + 10, a, g FROM t WHERE COUNT(*) > 1`,
	} {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			_, err := db.ExecContext(ctx, q)
			wantAggInRowClause(t, err, nil)
		})
	}

	// The diagnostics the planner raises first keep their place: Java's failure is
	// an evaluation error, so every plan-time diagnostic precedes it.
	for _, c := range []struct {
		sql  string
		code api.ErrorCode
	}{
		{`SELECT nope FROM e WHERE COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT id FROM e WHERE COUNT(*) > 1 AND nope = 1`, api.ErrCodeUndefinedColumn},
		{`SELECT id FROM e WHERE nope = 1 AND COUNT(*) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT id FROM e WHERE COUNT(nope) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT id FROM e WHERE COUNT(*) > 1 ORDER BY nope`, api.ErrCodeUndefinedColumn},
		{`SELECT g FROM e WHERE COUNT(*) > 1 GROUP BY g HAVING SUM(nope) > 1`, api.ErrCodeUndefinedColumn},
		{`SELECT g, a FROM e WHERE COUNT(*) > 1 GROUP BY g`, api.ErrCodeGroupingError},
		{`SELECT id FROM e WHERE COUNT(*)`, api.ErrCodeDatatypeMismatch},
		{`SELECT id FROM e WHERE COUNT(*) > 1 AND a = 'x'`, api.ErrCodeDatatypeMismatch},
		{`SELECT id FROM e WHERE COUNT(*) > 1 AND nofn(a) = 1`, api.ErrCodeUnsupportedQuery},
		{`SELECT id FROM zz WHERE COUNT(*) > 1`, api.ErrCodeUndefinedTable},
		{`SELECT t.id FROM t JOIN e ON COUNT(*) > 1 AND t.nope = 1`, api.ErrCodeUndefinedColumn},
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

	// An aggregate of a subquery's own select list or HAVING, a HAVING, and the
	// QUALIFY of an aggregated block are legal, and answer as before.
	for _, c := range []struct {
		sql  string
		want []string
	}{
		{`SELECT id FROM t WHERE EXISTS (SELECT COUNT(*) FROM e)`, []string{"1", "2", "3", "4", "5"}},
		{`SELECT id FROM t WHERE EXISTS (SELECT t2.id FROM t2 WHERE t2.id = t.id GROUP BY t2.id HAVING COUNT(*) > 0)`, []string{"1", "2"}},
		{`SELECT id FROM t WHERE a > (SELECT MIN(a) FROM t2)`, []string{"3", "5"}},
		{`SELECT g FROM t GROUP BY g HAVING COUNT(*) > 2`, []string{"2"}},
		{`SELECT g, COUNT(*) FROM t GROUP BY g QUALIFY COUNT(*) > 2`, []string{"2|3"}},
		{`SELECT COUNT(*) FROM t QUALIFY COUNT(*) > 1`, []string{"5"}},
		{`SELECT q.n FROM (SELECT COUNT(*) AS n FROM t) q WHERE q.n > 1`, []string{"5"}},
		{`SELECT t.id FROM t JOIN t2 ON t.id = t2.id AND t.a > 0`, []string{"1"}},
		{`SELECT t.id FROM t LEFT JOIN e ON t.id = e.id`, []string{"1", "2", "3", "4", "5"}},
	} {
		t.Run("legal: "+c.sql, func(t *testing.T) {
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
}

// wantAggInRowClause fails the test unless err is the plan-time refusal of an
// aggregate in a per-row clause, XXXXX with Java's message; rows is what the
// statement answered, shown when it was accepted.
func wantAggInRowClause(t *testing.T, err error, rows []string) {
	t.Helper()
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("accepted, answering rows %q (err %v); want XXXXX %q", rows, err, aggInRowClauseMessage)
	}
	if apiErr.Code != api.ErrCodeUnknown || !strings.Contains(apiErr.Message, aggInRowClauseMessage) {
		t.Fatalf("err = %s %q, want XXXXX %q", apiErr.Code, apiErr.Message, aggInRowClauseMessage)
	}
}
