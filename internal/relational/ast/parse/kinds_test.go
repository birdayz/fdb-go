package parse_test

import (
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// allNodeKinds lists every AST node type. TestEveryNodeKindIsProduced fails if
// the targeted SQL below and both corpora together never produce one of them,
// so a node type cannot exist without a lowering that builds it.
var allNodeKinds = []string{
	"ArrayConstructorExpr", "Assignment", "BatchStmt", "BetweenExpr", "BinaryExpr", "CTE", "CaseExpr",
	"CaseWhen", "CastExpr", "ColumnDef", "ColumnNestedName", "ColumnRefExpr", "ColumnType", "CommitStmt",
	"CopyStmt", "CreateDatabaseStmt", "CreateSchemaStmt", "CreateSchemaTemplateStmt",
	"CreateTempFunctionStmt", "DeclaredFunctionDef", "DeleteStmt", "DescribeSchemaStmt",
	"DropDatabaseStmt", "DropSchemaStmt", "DropSchemaTemplateStmt", "DropTempFunctionStmt", "EnumDef",
	"ExecuteContinuationStmt", "ExistsExpr", "ExplainStmt", "ExtractExpr", "FuncArg", "FuncCallExpr",
	"FuncParamDef", "FuncReturnType", "FunctionDef", "GroupByItem", "InExpr", "IndexColumnSpec", "IndexDef",
	"IndexHint", "IndexOption", "InlineValuesTable", "InsertStmt", "IsExpr", "JoinExpr", "KeywordExpr", "LikeExpr",
	"LimitClause", "LiteralExpr", "NamedExpr", "OrderByItem", "ParamExpr", "ParenExpr", "ParenQuery",
	"PositionExpr", "QualifiedName", "RecordConstructorExpr", "ResetQueryCacheStmt", "RollbackStmt",
	"SelectExpr", "SelectQuery", "SelectStar", "SelectStmt", "SetQuery", "ShowDatabasesStmt",
	"ShowSchemaTemplatesStmt", "StartTransactionStmt", "StoredQueryDef", "StructDef", "SubqueryExpr",
	"SubqueryTable", "SubscriptExpr", "SubstrExpr", "TableDef", "TableFuncColumn", "TableFuncExpr",
	"TableRef", "TemplateOption", "TrimExpr", "UnaryExpr", "UpdateStmt", "ValuesFuncExpr", "ViewDef",
	"WindowSpec", "WithQuery",
}

// targetedSQL exercises each statement and expression kind and the less common
// spellings (optional keywords, alternative operators, rare clauses).
var targetedSQL = []string{
	// literals and parameters
	"SELECT 1, 2.5, 1.5e3, 'str', N'nat', _utf8 'cs', 'a' COLLATE utf8_bin, TRUE, FALSE, NULL, X'0A', B64'AQI=', B'0101', -7, -1.5",
	"SELECT ?, ?named, $named FROM t WHERE a = ? AND b = ?p",
	"SELECT NOT NULL",
	// operators
	"SELECT a + b, a - b, a * b, a / b, a % b, a DIV b, a MOD b FROM t",
	"SELECT a = b, a <> b, a != b, a < b, a <= b, a > b, a >= b, a IS DISTINCT FROM b, a IS NOT DISTINCT FROM b FROM t",
	"SELECT a & b, a | b, a ^ b, a << 1, a >> 1 FROM t WHERE a AND b OR c XOR d",
	"SELECT a FROM t WHERE a && b || c AND NOT d AND !e",
	"SELECT (a + b) * c, ((a)) FROM t",
	// predicates
	"SELECT a FROM t WHERE a BETWEEN 1 AND 2 AND b NOT BETWEEN 3 AND 4",
	"SELECT a FROM t WHERE a IN (1, 2) AND b NOT IN (SELECT x FROM u) AND c IN ? AND d IN col",
	"SELECT a FROM t WHERE a LIKE 'x%' AND b NOT LIKE 'y' ESCAPE '!'",
	"SELECT a FROM t WHERE a IS NULL AND b IS NOT NULL AND c IS TRUE AND d IS NOT FALSE",
	"SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.a = t.a)",
	"SELECT (SELECT MAX(x) FROM u) FROM t",
	// functions
	"SELECT CASE WHEN a = 1 THEN 'one' ELSE 'other' END, CASE a WHEN 1 THEN 'one' END FROM t",
	"SELECT CAST(a AS STRING), CAST(a AS BIGINT ARRAY), CONVERT(a, DOUBLE), CONVERT(a USING utf8) FROM t",
	"SELECT CHAR(65, 66), CHAR(65 USING utf8), VALUES(a) FROM t",
	"SELECT POSITION('a' IN s), POSITION(x IN s), SUBSTR(s FROM 1), SUBSTRING(s FROM 2 FOR 3), SUBSTRING(s FROM a FOR b) FROM t",
	"SELECT TRIM(BOTH ' ' FROM s), TRIM(LEADING 'x' FROM s), TRIM(TRAILING FROM s), TRIM(' ' FROM s), TRIM(c FROM s) FROM t",
	"SELECT EXTRACT(YEAR FROM d), EXTRACT(DAY_HOUR FROM d) FROM t",
	"SELECT CURRENT_DATE, CURRENT_TIME, CURRENT_TIMESTAMP, CURRENT_USER, LOCALTIME, CURRENT_DATE() FROM t",
	"SELECT UPPER(a), my_udf(a => 1, b => 'two'), my_udf() FROM t",
	"SELECT COUNT(*), COUNT(a), COUNT(ALL a), COUNT(DISTINCT a, b), SUM(DISTINCT a), AVG(a), MIN(a), MAX(a), MAX_EVER(a), MIN_EVER(a) FROM t",
	"SELECT BIT_AND(a), BIT_OR(a), BIT_XOR(a), STDDEV(a), VARIANCE(a), BITMAP_CONSTRUCT_AGG(a) FROM t",
	"SELECT ARRAY_AGG(a), ARRAY_AGG(DISTINCT a IGNORE NULLS ORDER BY a DESC LIMIT 3), ARRAY_AGG(a RESPECT NULLS) FROM t GROUP BY b",
	"SELECT GROUP_CONCAT(a), GROUP_CONCAT(DISTINCT a, b ORDER BY a SEPARATOR ',') FROM t",
	"SELECT ROW_NUMBER() OVER (PARTITION BY a, b.c ORDER BY d DESC NULLS LAST), RANK() OVER (), SUM(a) OVER w, SUM(a) OVER (w ORDER BY a) FROM t",
	"SELECT LAG(a) OVER (ORDER BY b), LAG(a, 1, 2) OVER (ORDER BY b), FIRST_VALUE(a) OVER (ORDER BY b), NTH_VALUE(a, 2) OVER (ORDER BY b), NTILE(4) OVER (ORDER BY b) FROM t",
	"SELECT ROW_NUMBER() OVER (PARTITION BY a ORDER BY b OPTIONS EF_SEARCH = 5, EF_SEARCH = 6) FROM t",
	// constructors
	"SELECT [1, 2], [], a[0], a[1][2], (1, 'x' AS y), STRUCT s (1 AS a), (t.*), (*) FROM t",
	// queries
	"SELECT DISTINCT a AS x, b y, t.*, * FROM t",
	"SELECT a FROM t1 JOIN t2 ON t1.a = t2.a INNER JOIN t3 USING (a) CROSS JOIN t4 LEFT JOIN t5 ON x = y RIGHT OUTER JOIN t6 ON x = y FULL JOIN t7 ON x = y",
	"SELECT a FROM t1 NATURAL JOIN t2 NATURAL LEFT JOIN t3 NATURAL RIGHT OUTER JOIN t4 STRAIGHT_JOIN t5 ON x = y STRAIGHT_JOIN t6",
	"SELECT a FROM t1 USE INDEX (i1, i2), t2 IGNORE KEY FOR JOIN (i3), t3 FORCE INDEX FOR ORDER BY (i4), t4 USE INDEX FOR GROUP BY (i5)",
	"SELECT a FROM t AS x, t y AT z, u.arr AS e AT i",
	"SELECT a FROM (SELECT 1 AS a) AS s, (SELECT 2 AS b) q",
	"SELECT a FROM VALUES (1, 2), (3, 4) AS v(a, b)",
	"SELECT * FROM range(1, 10) AS r, f(x => 1)",
	"SELECT a FROM t WHERE a > 0 GROUP BY a, b AS c DESC HAVING COUNT(*) > 1 QUALIFY ROW_NUMBER() OVER (ORDER BY a) = 1 ORDER BY a ASC, b DESC NULLS FIRST, c NULLS LAST LIMIT 10 OFFSET 5",
	"SELECT a FROM t LIMIT ? OFFSET ?",
	"SELECT a FROM t1 UNION SELECT a FROM t2 UNION ALL SELECT a FROM t3 UNION DISTINCT SELECT a FROM t4",
	"(SELECT a FROM t1) UNION (SELECT a FROM t2 ORDER BY a LIMIT 1)",
	"WITH c AS (SELECT 1 AS a), d (x, y) AS (SELECT 1, 2) SELECT * FROM c, d",
	"WITH RECURSIVE r (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) TRAVERSAL ORDER PRE_ORDER SELECT n FROM r",
	"WITH RECURSIVE r (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) TRAVERSAL ORDER POST_ORDER SELECT n FROM r",
	"SELECT a FROM t OPTIONS (NOCACHE, LOG QUERY, DRY RUN, PLAN RIGHT DEEP, ISOLATION LEVEL SNAPSHOT)",
	// DML
	"INSERT INTO t VALUES (1, 'a'), (2, 'b' AS c)",
	"INSERT t (a, b(c, d)) VALUE (1, (2, 3))",
	"INSERT INTO t (a) SELECT a FROM u OPTIONS (NOCACHE)",
	"UPDATE t SET a = 1, b = DEFAULT WHERE c = 2 RETURNING a, t.* OPTIONS (DRY RUN)",
	"UPDATE t x SET a = a + 1",
	"DELETE FROM t",
	"DELETE FROM t WHERE a = 1 ORDER BY a DESC LIMIT 2 RETURNING a OPTIONS (NOCACHE)",
	// transactions and utility
	"START TRANSACTION", "COMMIT", "ROLLBACK", "RESET QUERY CACHE",
	"SHOW DATABASES", "SHOW DATABASES WITH PREFIX /a/b", "SHOW SCHEMA TEMPLATES",
	"DESCRIBE SCHEMA s", "DESC SCHEMA TEMPLATE t", "EXPLAIN SCHEMA s",
	"EXPLAIN SELECT 1", "DESCRIBE FORMAT = JSON SELECT 1", "DESC EXTENDED = TRADITIONAL DELETE FROM t",
	"EXPLAIN INSERT INTO t VALUES (1)", "EXPLAIN UPDATE t SET a = 1", "EXPLAIN FOR CONNECTION c",
	"EXPLAIN EXECUTE CONTINUATION B64'AQI='",
	"EXECUTE CONTINUATION B64'AQI='", "EXECUTE CONTINUATION ? OPTIONS (NOCACHE)",
	"COPY /a/b", "COPY /a/b FROM ?",
	"SELECT 1; SELECT 2;", "START TRANSACTION; COMMIT",
	// DDL
	"CREATE DATABASE /a/b", "DROP DATABASE /a/b", "DROP DATABASE IF EXISTS /a/b",
	"CREATE SCHEMA /a/b/s WITH TEMPLATE t", "DROP SCHEMA s", "DROP SCHEMA IF EXISTS s",
	"DROP SCHEMA TEMPLATE t", "DROP SCHEMA TEMPLATE IF EXISTS t",
	"CREATE TEMPORARY FUNCTION f(IN a BIGINT, OUT b BIGINT, INOUT c STRING, d DOUBLE, e TYPE s ARRAY, g BIGINT DEFAULT 1) RETURNS BIGINT ARRAY LANGUAGE SQL PARAMETER STYLE SQL NOT DETERMINISTIC RETURNS NULL ON NULL INPUT STATIC DISPATCH ON COMMIT DROP FUNCTION AS SELECT 1",
	"CREATE TEMPORARY FUNCTION f() RETURNS TABLE (a BIGINT b STRING) PARAMETER STYLE GENERAL DETERMINISTIC CALLED ON NULL INPUT ON COMMIT DROP FUNCTION AS SELECT 1 AS a, 'x' AS b",
	"CREATE OR REPLACE TEMPORARY FUNCTION f(x BIGINT) ON COMMIT DROP FUNCTION RETURN x + 1",
	"DROP TEMPORARY FUNCTION f", "DROP TEMPORARY FUNCTION IF EXISTS a.f",
	"CREATE SCHEMA TEMPLATE t " +
		"CREATE TYPE AS STRUCT s (a BIGINT NOT NULL, b STRING NULL, c s2 ARRAY, d BOOLEAN, e INTEGER, f FLOAT, g DOUBLE, h BYTES, i UUID, j DATE, k TIMESTAMP, l VECTOR(3, HALF), m VECTOR(2, DOUBLE)) " +
		"CREATE TYPE AS ENUM e ('A', 'B') " +
		"CREATE TABLE t1 (a BIGINT, b s, PRIMARY KEY (a, b.c)) " +
		"CREATE TABLE t2 (a BIGINT, SINGLE ROW ONLY) " +
		"CREATE INDEX i1 ON t1 (a DESC NULLS LAST, b) INCLUDE (c) OPTIONS (LEGACY_EXTREMUM_EVER) " +
		"CREATE UNIQUE INDEX i2 AS SELECT a FROM t1 ORDER BY a WITH ATTRIBUTES LEGACY_EXTREMUM_EVER " +
		"CREATE VECTOR INDEX i3 USING GUARDIANN ON t1 (v) PARTITION BY (a DESC) OPTIONS (metric = COSINE_METRIC, m = 4, r = 1.5, flag = TRUE) " +
		"CREATE VECTOR INDEX i4 USING SPFRESH ON t1 (v) OPTIONS (metric = DOT_PRODUCT_METRIC) " +
		"CREATE FULLTEXT INDEX i5 ON t1 (b) PARTITION BY (a) OPTIONS (tokenizer = 'x', tokenizer_version = 2) " +
		"CREATE VIEW v1 AS SELECT a FROM t1 " +
		"CREATE FUNCTION f1(a BIGINT) RETURNS BIGINT LANGUAGE SQL AS SELECT a " +
		"CREATE FUNCTION f2(a BIGINT) AS a + 1 " +
		"CREATE STORED QUERY q1 AS SELECT 1 " +
		"CREATE STORED QUERY q2 DECLARE FUNCTION h(x BIGINT) AS (SELECT x); FUNCTION h2() AS (SELECT 1) AS SELECT * FROM h(1) " +
		"WITH OPTIONS (ENABLE_LONG_ROWS = TRUE, INTERMINGLE_TABLES = FALSE, STORE_ROW_VERSIONS = TRUE)",
}

// unsupportedSQL is accepted by the ANTLR parser but deliberately not modelled
// by the AST; each must fail with *parse.UnsupportedSyntaxError naming the rule.
var unsupportedSQL = []struct{ sql, rule string }{
	{"SET autocommit = ON", "administrationStatement"},
	{"SET @x = 1", "administrationStatement"},
	{"SET TRANSACTION ISOLATION LEVEL SERIALIZABLE", "administrationStatement"},
	{"KILL 1", "administrationStatement"},
	{"PREPARE p FROM 'SELECT 1'", "preparedStatement"},
	{"EXECUTE p", "preparedStatement"},
	{"HELP 'x'", "utilityStatement"},
	{"SELECT WEIGHT_STRING('a')", "specificFunction"},
	{"SELECT GET_FORMAT(DATE, 'ISO')", "specificFunction"},
	{"SELECT 1; SET autocommit = OFF", "administrationStatement"},
}

func TestTargetedSQLRoundTrips(t *testing.T) {
	t.Parallel()
	for _, sql := range targetedSQL {
		assertRoundTrip(t, sql)
		checkFidelity(t, sql)
	}
}

func checkFidelity(t *testing.T, sql string) {
	t.Helper()
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL(%q): %v", sql, err)
	}
	want, got := strings.Join(normTokens(sql), " "), strings.Join(normTokens(ast.Format(st)), " ")
	if want != got {
		t.Errorf("token fidelity for %q\n  want: %s\n  got:  %s", sql, want, got)
	}
}

func TestUnsupportedSyntaxFailsClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range unsupportedSQL {
		stmt, err := parse.ParseSQL(tc.sql)
		if err == nil {
			t.Errorf("%q lowered to %T, want an unsupported-syntax error", tc.sql, stmt)
			continue
		}
		// A typed-nil interface would compare non-nil here.
		if stmt != nil {
			t.Errorf("%q returned a non-nil statement (%T) with error %v", tc.sql, stmt, err)
		}
		var uErr *parse.UnsupportedSyntaxError
		if !errors.As(err, &uErr) {
			t.Errorf("%q: error is %T (%v), want *parse.UnsupportedSyntaxError", tc.sql, err, err)
			continue
		}
		if uErr.Rule != tc.rule {
			t.Errorf("%q: rule = %q, want %q", tc.sql, uErr.Rule, tc.rule)
		}
		if !strings.Contains(err.Error(), "unsupported SQL syntax") || !strings.Contains(err.Error(), tc.rule) {
			t.Errorf("%q: error text %q does not name the construct", tc.sql, err)
		}
	}
}

func TestSyntaxErrorsPassThroughWithoutStatement(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{"", "   ", "SELECT", "SELECT FROM", "CREATE", "SELECT 1 +", "'unterminated"} {
		stmt, err := parse.ParseSQL(sql)
		if err == nil {
			t.Errorf("%q parsed to %T, want an error", sql, stmt)
		}
		if stmt != nil {
			t.Errorf("%q: non-nil statement %T alongside error %v", sql, stmt, err)
		}
	}
}

func TestEntryPointsReturnNilInterfacesOnError(t *testing.T) {
	t.Parallel()
	if q, err := parse.ParseView("SELECT FROM"); err == nil || q != nil {
		t.Errorf("ParseView error path: %v, %v", q, err)
	}
	if e, err := parse.ParseExpression("1 +"); err == nil || e != nil {
		t.Errorf("ParseExpression error path: %v, %v", e, err)
	}
	if f, err := parse.ParseFunction("CREATE FUNCTION"); err == nil || f != nil {
		t.Errorf("ParseFunction error path: %v, %v", f, err)
	}
}

func TestStandaloneEntryPoints(t *testing.T) {
	t.Parallel()

	q, err := parse.ParseView("SELECT a, b FROM t WHERE a > 1")
	if err != nil {
		t.Fatalf("ParseView: %v", err)
	}
	if _, ok := q.(*ast.SelectQuery); !ok || ast.Format(q) != "SELECT a, b FROM t WHERE a > 1" {
		t.Errorf("ParseView = %T %q", q, ast.Format(q))
	}

	e, err := parse.ParseExpression("a + 1 > b AND c IN (1, 2)")
	if err != nil {
		t.Fatalf("ParseExpression: %v", err)
	}
	if _, ok := e.(*ast.BinaryExpr); !ok || ast.Format(e) != "a + 1 > b AND c IN (1, 2)" {
		t.Errorf("ParseExpression = %T %q", e, ast.Format(e))
	}

	fn, err := parse.ParseFunction("CREATE FUNCTION f(a BIGINT) RETURNS BIGINT AS a + 1")
	if err != nil {
		t.Fatalf("ParseFunction: %v", err)
	}
	if fn.Name().String() != "f" || len(fn.Params()) != 1 {
		t.Errorf("ParseFunction = %q params=%d", fn.Name(), len(fn.Params()))
	}
}

func TestEveryNodeKindIsProduced(t *testing.T) {
	t.Parallel()

	seen := map[string]bool{}
	record := func(sql string) {
		st, err := parse.ParseSQL(sql)
		if err != nil {
			return
		}
		walk(st, func(_, n positioned) { seen[kindName(n)] = true })
	}
	for _, sql := range targetedSQL {
		record(sql)
	}
	for _, s := range loadCorpus(t) {
		record(s.sql)
	}
	var missing []string
	for _, k := range allNodeKinds {
		if !seen[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		t.Errorf("node kinds never produced: %v", missing)
	}
	var unknown []string
	for k := range seen {
		if !slices.Contains(allNodeKinds, k) {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Errorf("walker saw kinds missing from allNodeKinds: %v", unknown)
	}
}

// TestAccessorsAreImmutable calls every slice-returning accessor on every node
// of every targeted statement, scribbles over the returned slice, and checks
// that neither a second call nor the formatted tree changed.
func TestAccessorsAreImmutable(t *testing.T) {
	t.Parallel()

	checked := 0
	for _, sql := range targetedSQL {
		st, err := parse.ParseSQL(sql)
		if err != nil {
			t.Fatalf("ParseSQL(%q): %v", sql, err)
		}
		before := ast.Format(st)
		walk(st, func(_, n positioned) {
			v := reflect.ValueOf(n)
			for i := 0; i < v.NumMethod(); i++ {
				if v.Type().Method(i).Type.NumIn() != 1 {
					continue
				}
				for ri, res := range v.Method(i).Call(nil) {
					if res.Kind() != reflect.Slice || res.Len() == 0 {
						continue
					}
					snapshot := reflect.MakeSlice(res.Type(), res.Len(), res.Len())
					reflect.Copy(snapshot, res)
					for j := 0; j < res.Len(); j++ {
						res.Index(j).Set(reflect.Zero(res.Type().Elem()))
					}
					again := v.Method(i).Call(nil)[ri]
					if !reflect.DeepEqual(again.Interface(), snapshot.Interface()) {
						t.Errorf("%s.%s returned aliased storage for %q", kindName(n), v.Type().Method(i).Name, sql)
					}
					checked++
				}
			}
		})
		if after := ast.Format(st); after != before {
			t.Errorf("tree changed after accessor mutation for %q:\n before %s\n after  %s", sql, before, after)
		}
	}
	if checked < 200 {
		t.Fatalf("only %d slice accessors exercised; the walk is not reaching the tree", checked)
	}
}
