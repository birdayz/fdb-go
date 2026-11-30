package parse_test

import (
	"errors"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	api "fdb.dev/internal/relational/relapi"
)

func assertRoundTrip(t *testing.T, sql string) ast.Statement {
	t.Helper()
	s1, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL(%q) failed: %v", sql, err)
	}
	if s1 == nil {
		t.Fatalf("ParseSQL(%q) returned nil statement", sql)
	}
	formatted := ast.Format(s1)
	s2, err := parse.ParseSQL(formatted)
	if err != nil {
		t.Fatalf("re-parse Format(%q) -> %q failed: %v", sql, formatted, err)
	}
	if !ast.Equal(s1, s2) {
		t.Fatalf("round-trip AST mismatch for %q\nformatted: %s", sql, formatted)
	}
	return s1
}

func TestParseRoundTrip_Queries(t *testing.T) {
	t.Parallel()

	queries := []string{
		"SELECT 1 + 2 * 3, -42, -3.14, 'it''s ok', TRUE, FALSE, NULL",
		"SELECT X'0A0B', B64'AQI='",
		"SELECT id, name FROM orders WHERE id = 42",
		"SELECT DISTINCT t.*, a AS col_a, b col_b FROM my_table AS t",
		`SELECT "MixedCase", "a.b", plain FROM "MyTable" AS "t"`,
		"SELECT o.id, i.sku FROM orders AS o INNER JOIN items AS i ON i.order_id = o.id",
		"SELECT o.id FROM orders AS o LEFT OUTER JOIN items AS i ON i.order_id = o.id",
		"SELECT o.id FROM orders AS o RIGHT JOIN items AS i USING (order_id)",
		"SELECT o.id FROM orders AS o FULL OUTER JOIN items AS i ON i.id = o.id",
		"SELECT a.id FROM a NATURAL JOIN b",
		"SELECT a.id FROM a CROSS JOIN b NATURAL LEFT JOIN c",
		"SELECT a.id FROM a STRAIGHT_JOIN b ON a.id = b.id",
		"SELECT t.id, elem, ord FROM my_table AS t, t.tags AS elem AT ord",
		"SELECT s.id FROM (SELECT id FROM t WHERE x > 0) AS s",
		"SELECT v.a, v.b FROM VALUES (1, 'x'), (2, 'y') AS v(a, b)",
		"SELECT r FROM range(1, 10) AS r",
		"WITH recent AS (SELECT id, total FROM orders WHERE total > 10) SELECT id FROM recent",
		"WITH cte (a, b) AS (SELECT x, y FROM t) SELECT a, b FROM cte",
		"WITH RECURSIVE tree(n) AS (SELECT 1 FROM dual UNION ALL SELECT n + 1 FROM tree WHERE n < 10) TRAVERSAL ORDER LEVEL_ORDER SELECT n FROM tree",
		"SELECT dept, COUNT(*), COUNT(DISTINCT user_id), SUM(amount), ARRAY_AGG(tag IGNORE NULLS ORDER BY tag DESC LIMIT 5) FROM events GROUP BY dept HAVING COUNT(*) > 1 ORDER BY dept ASC NULLS LAST LIMIT 10 OFFSET 20",
		"SELECT id, ROW_NUMBER() OVER (PARTITION BY dept ORDER BY score DESC) AS rn FROM scores QUALIFY rn <= 3",
		"SELECT id, GROUP_CONCAT(DISTINCT tag ORDER BY tag SEPARATOR ';') FROM items GROUP BY id",
		"SELECT id FROM a UNION ALL SELECT id FROM b",
		"SELECT id FROM a UNION DISTINCT SELECT id FROM b",
		"(SELECT id FROM a) UNION ALL (SELECT id FROM b ORDER BY id LIMIT 5)",
		"SELECT id FROM orders WHERE status IN ('open', 'pending') AND total BETWEEN 10 AND 100",
		`SELECT id FROM orders WHERE id NOT IN (SELECT order_id FROM cancelled) AND note LIKE '%foo%' ESCAPE '\'`,
		"SELECT id FROM orders WHERE deleted_at IS NULL AND active IS NOT FALSE AND a IS DISTINCT FROM b AND c IS NOT DISTINCT FROM d",
		"SELECT CASE WHEN a = 1 THEN 'one' WHEN a = 2 THEN 'two' ELSE 'other' END FROM t",
		"SELECT CASE status WHEN 1 THEN 'open' ELSE 'closed' END FROM t",
		"SELECT CAST(id AS STRING), CAST(arr AS INTEGER ARRAY), CONVERT(x, DOUBLE) FROM t",
		"SELECT POSITION('a' IN s), SUBSTRING(s FROM 2 FOR 3), TRIM(BOTH ' ' FROM s), EXTRACT(YEAR FROM created_at) FROM t",
		"SELECT EXISTS (SELECT 1 FROM items WHERE items.order_id = orders.id), (SELECT MAX(x) FROM items) FROM orders",
		"SELECT [1, 2, 3], arr[0], (1, 'a' AS label), STRUCT my_type (1 AS id, 'x' AS name) FROM t",
		"SELECT ?, ?name, $other, NOT (a = 1 OR b = 2), (a & 3) << 1 FROM t WHERE id IN ? OPTIONS (NOCACHE, LOG QUERY)",
		"SELECT CURRENT_TIMESTAMP, CURRENT_DATE, UPPER(name), my_udf(a => 1, b => 'two') FROM t",
	}

	for _, sql := range queries {
		assertRoundTrip(t, sql)
	}
}

func TestParseRoundTrip_DMLAndAdmin(t *testing.T) {
	t.Parallel()

	stmts := []string{
		"INSERT INTO orders (id, status, total) VALUES (1, 'open', 42), (2, 'closed', 99)",
		"INSERT INTO archive_orders SELECT id, total FROM orders WHERE status = 'closed'",
		"UPDATE orders AS o SET status = 'shipped', total = total + 10 WHERE id = 1 RETURNING id, status OPTIONS (DRY RUN)",
		"DELETE FROM orders WHERE id = 1 ORDER BY id LIMIT 5 RETURNING id",
		"SHOW DATABASES WITH PREFIX /test",
		"SHOW SCHEMA TEMPLATES",
		"DESCRIBE SCHEMA /test/db1/app",
		"EXPLAIN SCHEMA TEMPLATE app_tmpl",
		"EXPLAIN FORMAT = JSON SELECT id FROM orders",
		"START TRANSACTION",
		"COMMIT",
		"ROLLBACK",
		"RESET QUERY CACHE",
		"START TRANSACTION; DELETE FROM orders WHERE id = 1; COMMIT",
	}

	for _, sql := range stmts {
		assertRoundTrip(t, sql)
	}
}

func TestParseRoundTrip_DDL(t *testing.T) {
	t.Parallel()

	ddls := []string{
		"CREATE DATABASE /test/db1",
		"DROP DATABASE IF EXISTS /test/db1",
		"CREATE SCHEMA /test/db1/app WITH TEMPLATE app_tmpl",
		"DROP SCHEMA IF EXISTS /test/db1/app",
		"DROP SCHEMA TEMPLATE IF EXISTS app_tmpl",
		"CREATE OR REPLACE TEMPORARY FUNCTION tf(IN x BIGINT) RETURNS BIGINT ON COMMIT DROP FUNCTION RETURN x + 1",
		"DROP TEMPORARY FUNCTION IF EXISTS tf",
		"CREATE SCHEMA TEMPLATE app_tmpl " +
			"CREATE TYPE AS ENUM status_enum ('OPEN', 'CLOSED') " +
			"CREATE TYPE AS STRUCT addr (street STRING, zip INTEGER) " +
			"CREATE TABLE orders (id BIGINT, addr addr, tags STRING ARRAY NOT NULL, vec VECTOR(4, FLOAT), PRIMARY KEY (id)) " +
			"CREATE UNIQUE INDEX idx_orders_id ON orders (id ASC NULLS FIRST) INCLUDE (tags) " +
			"CREATE INDEX idx_agg AS SELECT id, COUNT(*) FROM orders GROUP BY id " +
			"CREATE VECTOR INDEX idx_vec USING HNSW ON orders (vec) PARTITION BY (id) OPTIONS (metric = EUCLIDEAN_METRIC, ef_construction = 100) " +
			"CREATE FULLTEXT INDEX idx_ft ON orders (tags) OPTIONS (tokenizer = 'english', tokenizer_version = 1) " +
			"CREATE VIEW open_orders AS SELECT id FROM orders " +
			"CREATE FUNCTION f_add(IN a BIGINT, IN b BIGINT DEFAULT 1) RETURNS BIGINT LANGUAGE SQL DETERMINISTIC CALLED ON NULL INPUT RETURN a + b " +
			"CREATE STORED QUERY sq_orders DECLARE FUNCTION helper(x BIGINT) AS (SELECT id FROM orders WHERE id = x) AS SELECT id FROM helper(1) " +
			"WITH OPTIONS (ENABLE_LONG_ROWS = TRUE, STORE_ROW_VERSIONS = FALSE)",
	}

	for _, sql := range ddls {
		assertRoundTrip(t, sql)
	}
}

func TestParseASTInspectionAndSpans(t *testing.T) {
	t.Parallel()

	sql := `SELECT "Mixed", plain` + "\n" + `FROM "tbl" AS t, t.arr AS x AT ord`
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL: %v", err)
	}
	sel, ok := stmt.(*ast.SelectStmt)
	if !ok {
		t.Fatalf("got %T, want *ast.SelectStmt", stmt)
	}
	q, ok := sel.Query().(*ast.SelectQuery)
	if !ok {
		t.Fatalf("got %T, want *ast.SelectQuery", sel.Query())
	}
	if len(q.Items()) != 2 {
		t.Fatalf("items len = %d, want 2", len(q.Items()))
	}
	firstCol := q.Items()[0].(*ast.SelectExpr).Expr().(*ast.ColumnRefExpr)
	if first := firstCol.Name().Part(0); !first.Quoted || first.Name != "Mixed" {
		t.Fatalf("firstCol = %+v", first)
	}
	if firstCol.Pos().Start.Offset != 7 || firstCol.Pos().Start.Line != 1 || firstCol.Pos().Start.Column != 7 {
		t.Fatalf("unexpected span: %+v", firstCol.Pos())
	}

	secondCol := q.Items()[1].(*ast.SelectExpr).Expr().(*ast.ColumnRefExpr)
	if second := secondCol.Name().Part(0); second.Quoted || second.Normalized() != "PLAIN" {
		t.Fatalf("secondCol = %+v", second)
	}

	if len(q.From()) != 2 {
		t.Fatalf("from len = %d, want 2", len(q.From()))
	}
	unnest := q.From()[1].(*ast.TableRef)
	if unnest.Name().Len() != 2 || !unnest.HasAtAlias() || unnest.AtAlias().Normalized() != "ORD" {
		t.Fatalf("unnest = %+v", unnest)
	}
	if unnest.Pos().Start.Line != 2 {
		t.Fatalf("unnest line = %d, want 2", unnest.Pos().Start.Line)
	}
}

func TestParseErrorsAndFailClosed(t *testing.T) {
	t.Parallel()

	_, synErr := parse.ParseSQL("SELECT FROM WHERE")
	if synErr == nil {
		t.Fatal("expected syntax error")
	}
	var apiErr *api.Error
	if !errors.As(synErr, &apiErr) || apiErr.Code != api.ErrCodeSyntaxError {
		t.Fatalf("got %v, want ErrCodeSyntaxError", synErr)
	}

	for _, unsupportedSQL := range []string{
		"SET @x = 1",
		"PREPARE p FROM 'SELECT 1'",
		"HELP 'SELECT'",
	} {
		_, err := parse.ParseSQL(unsupportedSQL)
		if err == nil {
			t.Fatalf("expected error for %q", unsupportedSQL)
		}
		var uErr *parse.UnsupportedSyntaxError
		if !errors.As(err, &uErr) {
			t.Fatalf("%q returned %T (%v), want *parse.UnsupportedSyntaxError", unsupportedSQL, err, err)
		}
	}
}

func TestParseSQLReturnsNilStatementOnError(t *testing.T) {
	t.Parallel()
	stmt, err := parse.ParseSQL("SELECT WEIGHT_STRING('a')")
	if err == nil {
		t.Fatal("expected unsupported syntax error for WEIGHT_STRING")
	}
	if stmt != nil {
		t.Fatalf("ParseSQL returned non-nil statement (%T) alongside error %v", stmt, err)
	}
}
