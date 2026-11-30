package expr_test

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
)

// buildFunctionScope is buildArrayScope with the column types the functions
// take: numbers of every width, bytes, UUID and a vector. The catalog has no
// temporal column type; a snippet writes dt and ts, which the test spells as a
// cast of name.
func buildFunctionScope(t *testing.T) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	users := &semantic.StaticTable{
		TableName: semantic.ParseQualifiedName("USERS", false),
		TableColumns: []semantic.Column{
			{Id: semantic.NewUnquoted("id"), Type: "INT"},
			{Id: semantic.NewUnquoted("name"), Type: "STRING", Nullable: true},
			{Id: semantic.NewUnquoted("active"), Type: "BOOL", Nullable: true},
			{Id: semantic.NewUnquoted("big"), Type: "BIGINT", Nullable: true},
			{Id: semantic.NewUnquoted("f"), Type: "FLOAT", Nullable: true},
			{Id: semantic.NewUnquoted("d"), Type: "DOUBLE", Nullable: true},
			{Id: semantic.NewUnquoted("b"), Type: "BYTES", Nullable: true},
			{Id: semantic.NewUnquoted("u"), Type: "UUID", Nullable: true},
			{Id: semantic.NewUnquoted("v"), Type: "VECTOR", Nullable: true, VectorPrecision: 32, VectorDimensions: 3},
			{Id: semantic.NewUnquoted("xs"), Type: "INT", IsArray: true},
			{Id: semantic.NewUnquoted("ss"), Type: "STRING", IsArray: true},
			{Id: semantic.NewUnquoted("rec"), Type: "RECORD", Nullable: true, StructFields: []semantic.Column{
				{Id: semantic.NewUnquoted("a"), Type: "INT"},
			}},
		},
	}
	a := semantic.NewAnalyzer(semantic.NewInMemoryCatalog(users), false)
	s := semantic.NewScope(nil)
	if err := s.AddSource(semantic.ScopeSource{Table: users, Alias: semantic.NewUnquoted("u")}); err != nil {
		t.Fatal(err)
	}
	return a, s
}

var temporalColumns = regexp.MustCompile(`\b(dt|ts)\b`)

// temporal spells the snippet's date and timestamp columns as casts.
func temporal(where string) string {
	return temporalColumns.ReplaceAllStringFunc(where, func(c string) string {
		if c == "dt" {
			return "cast(name AS DATE)"
		}
		return "cast(name AS TIMESTAMP)"
	})
}

// The families of PR5a walk to the same result as the ANTLR walker's, in every
// position: the built-in scalar functions, CURRENT_* and the other specific
// functions, CAST and CONVERT, and the aggregates, with their errors, their
// evaluation order and the quirks of the ANTLR walker.
func TestASTWalkerMatchesTheANTLRWalkerOnFunctionsCastsAndAggregates(t *testing.T) {
	t.Parallel()
	groups := map[string][]string{
		"scalar": {
			"upper(name) = 'A'", "UPPER(name) = 'A'", "lower(name) = 'a'", "length(name) = 1", "len(name) = 1", "char_length(name) = 1",
			"character_length(name) = 1", "octet_length(name) = 1", "concat(name, 'a') = 'a'", "concat_ws(',', name, 'a') = 'a'",
			"replace(name, 'a', 'b') = 'b'", "left(name, 1) = 'a'", "right(name, 1) = 'a'", "reverse(name) = 'a'", "ltrim(name) = 'a'",
			"rtrim(name) = 'a'", "abs(id) = 1", "abs(-1) = 1", "mod(id, 2) = 0", "floor(d) = 1", "ceil(d) = 1", "ceiling(d) = 1", "round(d) = 1",
			"sqrt(d) = 1", "power(d, 2) = 1", "pow(id, 2) = 1", "sign(id) = 1", "pi() > 3", "exp(d) = 1", "ln(d) = 1", "log(d) = 1",
			"year(dt) = 2000", "month(ts) = 1", "day(ts) = 1", "dayofmonth(dt) = 1", "hour(ts) = 1", "minute(ts) = 1", "second(ts) = 1",
			"dayofweek(dt) = 1", "dayofyear(dt) = 1", "year(name) = 1",
			"coalesce(name, 'x') = 'x'", "coalesce(id, big) = 1", "coalesce(id, 1.5) = 1", "coalesce(id, d, f) = 1", "coalesce(name, id) = 1",
			"coalesce(id) = 1", "coalesce() = 1", "greatest(id, 1) = 1", "least(id, big) = 1", "least(id) = 1", "greatest(rec, rec) = rec",
			"least(xs, xs) = xs", "greatest(name, 'a', 'b') = 'a'", "least(dt, ts) = ts", "coalesce(ts, dt) = dt", "ifnull(name, 'a') = 'a'",
			"ifnull(id, 1.5) = 1", "ifnull(id) = 1", "nullif(id, 1) = 1", "nullif(name, 1) = 1", "if(id > 1, 1, 2) = 1", "if(nosuch, 1, 2) = 1", "if(id, 1) = 1", "upper() = 'A'", "upper(name, name) = 'A'", "upper(id) = 'A'", "upper(nosuch) = 'A'",
			"upper((name)) = 'A'", "upper(((name))) = 'A'", "upper(id = 1) = 'A'", "upper(?) = 'A'", "upper(?) = ?", "abs(?) = ?",
			"coalesce(?, ?) = 1", "coalesce(NULL, NULL) = 1", "coalesce(NULL, id) = 1", "abs(NULL) = 1", "upper(NULL) = 'A'", "upper(x'CAF') = 'A'",
			"upper(name) = lower(name)", "upper(lower(name)) = 'A'", "abs(abs(abs(id))) = 1", "abs(id + 1) = 1", "abs(id) + abs(id) = 1",
			"abs(id) IS NULL", "abs(id) IS NOT NULL", "abs(id) IN (1, 2)", "abs(id) BETWEEN 1 AND 2", "upper(name) LIKE 'A%'",
			"id = abs(id)", "id IN (abs(id), 1)", "id IN (1, upper(name))", "[abs(id)] = xs", "xs[abs(id)] = 1",
			"(id, upper(name)) = (1, 'a')", "(abs(id)) = 1", "abs(id)", "NOT abs(id)", "abs(id) AND active", "active AND abs(id)", "upper(name)",
			"NOT upper(name)", "NOT (active)", "coalesce(active, TRUE)", "NOT coalesce(active, TRUE)", "coalesce(active, TRUE) AND active",
			"(coalesce(active, TRUE))", "abs((id, 1)) = 1", "abs(rec) = 1", "abs(xs) = 1", "coalesce(xs, xs) = xs", "abs(id, 1) = 1",
			"substring(name, 1) = 'a'", "substr(name, 1, 2) = 'a'", "trim(name) = 'a'", "position(name) = 1", "mid(name, 1, 2) = 'a'",
			"insert(name, 1, 1, 'a') = 'a'", "ascii(name) = 1", "date_add(dt, 1) = dt", "now() = ts", "curdate() = dt", "sysdate() = ts",
			"utc_date() = dt", "localtimestamp() = ts", "java_call(name) = 1",
			"bitmap_bucket_offset(id) = 1", "bitmap_bit_position(id) = 1", "bitmap_bucket_offset(big) = 1", "bitmap_bucket_offset() = 1",
			"bitmap_bit_position(id, 1) = 1", "bitmap_bucket_offset(name) = 1", "bitmap_bucket_offset(nosuch) = 1", "bitmap_bucket_offset(?) = 1",
			"id << abs(id) = 1", "abs(id) << 1 = 1",
			// A bare call is not flattened itself: only its arguments are.
			"upper((name))", "abs((id))", "abs(((id)))", "coalesce((name), 'x')", "greatest((id), (big))", "bitmap_bucket_offset((id))",
			"abs((id)) + 1", "(abs((id)))", "[abs((id))]", "if((id) > 1, (1), (2))",
		},
		"specific": {
			"current_date = dt", "current_date() = dt", "CURRENT_DATE = dt", "current_time = ts", "current_time() = ts", "current_timestamp = ts",
			"current_timestamp() = ts", "localtime = ts", "localtime() = ts", "current_user = name", "current_user() = name", "current_user",
			"current_date(1) = dt", "current_timestamp(id) = ts", "current_date", "NOT current_date", "current_timestamp > ts AND current_date < dt",
			"current_date IS NULL", "current_user IN ('a', 'b')", "current_date = current_date", "dt = current_date AND id = 1",
			"year(current_date) = 2000", "[current_date] = [dt]", "(current_date, id) = (dt, 1)", "current_date + 1 = dt", "ts - current_timestamp = 1",
			"position('a' IN name) = 1", "position(name IN name) = 1", "position(nosuch IN name) = 1", "substr(name FROM 1) = 'a'",
			"substring(name FROM 1 FOR 2) = 'a'", "substring('abc' FROM id) = 'a'", "substr(nosuch FROM 1) = 'a'", "trim(name) = 'a'",
			"trim(BOTH 'a' FROM name) = 'a'", "trim(LEADING FROM name) = 'a'", "trim(TRAILING 'a' FROM name) = 'a'", "trim('a' FROM nosuch) = 'a'",
			"extract(year FROM dt) = 2000", "extract(year FROM nosuch) = 2000", "extract(MONTH FROM ts) = 1", "values(id) = 1", "values(u.id) = 1",
			"char(65, 66) = 'AB'", "char(65 USING utf8) = 'A'", "char(nosuch) = 'A'", "abs(position('a' IN name)) = 1", "upper(substr(name FROM 1)) = 'A'",
		},
		"cast": {
			"cast(id AS STRING) = '1'", "CAST(id AS string) = '1'", "cast(name AS INTEGER) = 1", "cast(id AS BIGINT) = 1", "cast(id AS INTEGER) = 1",
			"cast(id AS BOOLEAN) = TRUE", "cast(id AS FLOAT) = 1", "cast(id AS DOUBLE) = 1", "cast(d AS FLOAT) = f", "cast(f AS DOUBLE) = d",
			"cast(name AS DATE) = dt", "cast(name AS TIMESTAMP) = ts", "cast(dt AS TIMESTAMP) = ts", "cast(ts AS DATE) = dt", "cast(name AS UUID) = u",
			"cast('00000000-0000-0000-0000-000000000000' AS UUID) = u", "cast(u AS STRING) = 'a'", "cast(name AS BYTES) = b", "cast(b AS BYTES) = b",
			"cast(b AS STRING) = 'a'", "cast(active AS INTEGER) = 1", "cast(rec AS STRING) = 'a'", "cast(xs AS STRING) = 'a'",
			"cast(xs AS INTEGER ARRAY) = xs", "cast(xs AS BIGINT ARRAY) = xs", "cast(xs AS STRING ARRAY) = ss", "cast([] AS INTEGER ARRAY) = xs",
			"cast([1, 2] AS BIGINT ARRAY) = xs", "cast(ss AS INTEGER ARRAY) = xs", "cast(id AS INTEGER ARRAY) = xs", "cast([NULL] AS STRING ARRAY) = ss",
			"cast(v AS VECTOR(3, FLOAT)) = v", "cast(v AS VECTOR(3, HALF)) = v", "cast(v AS VECTOR(3, DOUBLE)) = v", "cast(v AS VECTOR(4, FLOAT)) = v",
			"cast(v AS VECTOR(0, FLOAT)) = v", "cast(xs AS VECTOR(3, FLOAT)) = v", "cast([1.0, 2.0, 3.0] AS VECTOR(3, FLOAT)) = v",
			"cast(id AS VECTOR(3, FLOAT)) = v", "cast(v AS VECTOR(3, FLOAT) ARRAY) = xs", "cast(name AS VECTOR(3, DOUBLE)) = v",
			"cast(NULL AS STRING) = name", "cast(NULL AS INTEGER ARRAY) = xs", "cast(NULL AS VECTOR(3, HALF)) = v", "cast(nosuch AS STRING) = 'a'",
			"cast(? AS STRING) = 'a'", "cast(? AS INTEGER) = ?", "cast(? AS INTEGER ARRAY) = xs", "cast((id) AS STRING) = '1'", "cast(id = 1 AS STRING) = '1'",
			"cast(id > 1 AND active AS STRING) = '1'", "cast(cast(id AS STRING) AS INTEGER) = 1", "cast(id AS STRING) = cast(id AS STRING)",
			"cast(id + 1 AS BIGINT) = 1", "cast(id AS BIGINT) + 1 = 2", "cast(1 AS FLOAT) = cast(1 AS DOUBLE)", "cast(1.5 AS INTEGER) = 1",
			"cast(3000000000 AS INTEGER) = 1", "cast('1' AS INTEGER) = 1", "cast('x' AS INTEGER) = 1", "cast('x' AS BOOLEAN) = TRUE",
			"cast(x'CAFE' AS STRING) = 'a'", "cast(x'CAF' AS BYTES) = b", "cast(abs(id) AS STRING) = '1'", "abs(cast(name AS INTEGER)) = 1",
			"upper(cast(id AS STRING)) = '1'", "cast(upper(name) AS STRING) = 'A'", "coalesce(cast(id AS BIGINT), big) = 1",
			"cast(id AS STRING) IS NULL", "cast(id AS STRING) IN ('1', '2')", "cast(id AS BIGINT) BETWEEN 1 AND 2", "cast(name AS STRING) LIKE 'a%'",
			"[cast(id AS BIGINT)] = xs", "xs[cast(id AS INTEGER)] = 1", "(cast(id AS BIGINT), 1) = (1, 1)", "cast(id AS BOOLEAN)", "NOT cast(id AS BOOLEAN)",
			"cast(active AS BOOLEAN) AND active", "cast(NULL AS BOOLEAN)", "NOT cast(NULL AS BOOLEAN)", "cast(NULL AS BOOLEAN) IS NULL",
			"coalesce(cast(NULL AS BOOLEAN), active)", "cast(rec AS INTEGER) = 1", "cast((id, name) AS STRING) = 'a'", "cast(id AS UUID) = u",
			"convert(id, STRING) = '1'", "convert(name, INTEGER ARRAY) = xs", "convert(id, VECTOR(3, FLOAT)) = v", "convert(name USING utf8) = 'a'",
			"convert(nosuch USING utf8) = 'a'", "convert(nosuch, STRING) = 'a'", "convert(? USING utf8) = 'a'", "convert(? USING utf8) = ?",
			"convert(id, STRING) = convert(id USING utf8)", "convert(NULL USING utf8) = 'a'",
			"cast((id) AS STRING)", "cast(((id)) AS BIGINT)", "cast((id, name) AS STRING)", "(cast((id) AS STRING))",
			"cast(id AS STRING) = ? AND cast(? AS INTEGER) = id",
			"cast(upper(?) AS STRING) = ?", "cast((? = ?) AS STRING) = ?", "cast(NOT ? AS STRING) = ?",
		},
		"aggregate": {
			"count(*) = 1", "COUNT(*) = 1", "count(id) = 1", "count(all id) = 1", "count(distinct id) = 1", "count(distinct id, name) = 1",
			"count(distinct (id)) = 1", "count(distinct nosuch) = 1", "count(distinct ?) = 1", "count(nosuch) = 1", "count(ALL nosuch) = 1",
			"count(1) = 1", "count(NULL) = 1", "count((id)) = 1", "count(?) = ?", "count(id = 1) = 1", "count(id > 1 AND active) = 1", "count(rec) = 1",
			"count(xs) = 1", "count(abs(id)) = 1", "count(upper(name)) = 1", "count(cast(id AS STRING)) = 1", "count(count(id)) = 1", "count(sum(id)) = 1",
			"count(id) OVER () = 1", "count(*) OVER () = 1", "count(distinct id) OVER () = 1",
			"sum(id) = 1", "sum(all id) = 1", "sum(distinct id) = 1", "sum(distinct nosuch) = 1", "sum(name) = 1", "sum(d) = 1", "sum(f) = 1",
			"sum(big) = 1", "sum(id + 1) = 1", "sum(id) OVER (PARTITION BY name) = 1", "sum(id) OVER (PARTITION BY name ORDER BY id) = 1",
			"min(id) = 1", "min(name) = 'a'", "min(distinct id) = 1", "max(id) = 1", "max(all name) = 'a'", "max(dt) = dt", "avg(id) = 1", "avg(d) = 1",
			"avg(distinct d) = 1", "avg(name) = 1", "avg(nosuch) = 1", "avg(?) = 1", "max(?) = ?", "sum(1.5) = 1", "sum(NULL) = 1",
			"max_ever(id) = 1", "min_ever(id) = 1", "bit_and(id) = 1", "bit_or(all id) = 1", "bit_xor(id) = 1", "stddev(id) = 1", "stddev_pop(id) = 1",
			"stddev_samp(id) = 1", "var_pop(id) = 1", "var_samp(id) = 1", "variance(id) = 1", "std(id) = 1", "bitmap_construct_agg(id) = 1",
			"group_concat(name) = 'a'", "group_concat(distinct name) = 'a'", "group_concat(name, id) = 'a'",
			"group_concat(name ORDER BY name SEPARATOR ',') = 'a'", "group_concat(nosuch) = 'a'",
			"count((id))", "sum((id))", "max(((id)))", "count(distinct (id))", "(count((id)))",
			"count(*) > 1 AND active", "count(*) + 1 = 2", "count(*) = count(id)", "NOT count(*)", "count(*)", "sum(id) IS NULL", "sum(id) IN (1, 2)",
			"sum(id) BETWEEN 1 AND 2", "[count(*)] = xs", "xs[count(*)] = 1", "(count(*), sum(id)) = (1, 1)", "abs(sum(id)) = 1", "coalesce(sum(id), 0) = 1",
			"sum(id) / count(*) = 1", "? = count(*)", "count(*) = ? AND sum(?) = ?", "count(id) = ? AND count(distinct ?) = ?", "count(?) = count(?)",
		},
		"array_agg": {
			"array_agg(id) = xs", "ARRAY_AGG(id) = xs", "array_agg(name) = ss", "array_agg(all id) = xs", "array_agg(distinct id) = xs",
			"array_agg(id IGNORE NULLS) = xs", "array_agg(id RESPECT NULLS) = xs", "array_agg(id) OVER () = xs", "array_agg(id) OVER (PARTITION BY name) = xs",
			"array_agg(id ORDER BY id) = xs", "array_agg(id ORDER BY id DESC NULLS LAST, name) = xs", "array_agg(id LIMIT 3) = xs",
			"array_agg(id LIMIT 0) = xs", "array_agg(id LIMIT 2147483647) = xs", "array_agg(id LIMIT 2147483648) = xs",
			"array_agg(id LIMIT 99999999999999999999) = xs", "array_agg(id LIMIT 1.5) = xs", "array_agg(id LIMIT 1e3) = xs",
			"array_agg(id IGNORE NULLS ORDER BY id LIMIT 3) = xs", "array_agg(distinct id IGNORE NULLS LIMIT 2) = xs", "array_agg(id RESPECT NULLS LIMIT 2) = xs",
			"array_agg(NULL) = xs", "array_agg(?) = xs", "array_agg(? + 1) = xs", "array_agg(nosuch) = xs", "array_agg(nosuch LIMIT 99999999999999999999) = xs",
			"array_agg(id LIMIT 99999999999999999999) = nosuch", "array_agg(xs) = xs", "array_agg(rec) = xs", "array_agg(id + 1) = xs", "array_agg(abs(id)) = xs",
			"array_agg(cast(id AS BIGINT)) = xs", "array_agg((id)) = xs", "array_agg(id = 1) = xs", "array_agg(1) = xs", "array_agg(1.5) = xs",
			"array_agg('a') = ss", "array_agg(x'CAFE') = xs", "array_agg(d) = xs", "array_agg(u.name) = ss", "array_agg(id) = array_agg(id)",
			"array_agg(id)", "NOT array_agg(id)", "array_agg(id) IS NULL", "array_agg(id) IN (xs)", "xs = array_agg(id LIMIT 2)", "array_agg(array_agg(id)) = xs", "array_agg((id))", "array_agg(((id)) LIMIT 2)", "array_agg(id) = ? AND array_agg(?) = xs",
		},
		"nesting": {
			"abs(cast(id AS BIGINT)) + count(*) = 1", "cast(count(*) AS STRING) = '1'", "cast(sum(id) AS STRING) = upper(name)",
			"coalesce(max(name), upper(name)) = 'a'", "upper(cast(coalesce(name, 'a') AS STRING)) = 'A'", "array_agg(cast(abs(id) AS BIGINT)) = xs",
			"(abs(id), cast(id AS STRING), count(*)) = (1, '1', 1)", "id IN (abs(id), cast(id AS BIGINT), count(*))", "abs(id) BETWEEN cast(id AS INTEGER) AND count(*)",
			"abs(id) + ? = ? + cast(? AS INTEGER)", "upper(?) = ? AND cast(? AS STRING) = ? AND count(?) = ?", "abs(id) = 1 OR upper(nosuch) = 'A' OR count(*) = 1",
			"count(*) = 1 AND (abs(id) = 1)", "(abs(nosuch)) = 1", "(abs(id) = 1)", "(upper(name))", "(count(*))",
			"((abs(id)))", "NOT (abs(id) = 1)", "(NOT abs(id))", "(cast(active AS BOOLEAN))", "(coalesce(active, TRUE) AND active)",
		},
	}
	// The comparison is vacuous over snippets that fail alike on both sides for
	// an unrelated reason (a scope without the column): count how many walk and
	// how many fail in the ANTLR walker.
	var mu sync.Mutex
	outcomes := map[string][2]int{}
	t.Run("snippets", func(t *testing.T) {
		for group, wheres := range groups {
			for _, where := range wheres {
				t.Run(group+"/"+where, func(t *testing.T) {
					t.Parallel()
					sql := temporal(where)
					for i, np := range whereBothIn(t, sql, buildFunctionScope, nil) {
						if np != nil {
							t.Errorf("%q (%s): the AST walker stopped at an unported %s (%s)", where, walkKinds[i], np.Family, np.Node)
						}
					}
					a, s := buildFunctionScope(t)
					legacy := walkLegacy(expr.New(a, s), expr.WalkKindPredicate, parseFirstWhereExpr(t, "SELECT * FROM users u WHERE "+sql))
					mu.Lock()
					defer mu.Unlock()
					c := outcomes[group]
					if legacy.err == nil {
						c[0]++
					} else {
						c[1]++
					}
					outcomes[group] = c
				})
			}
		}
	})
	for group, wheres := range groups {
		c := outcomes[group]
		t.Logf("%s: %d snippets walk, %d fail", group, c[0], c[1])
		if c[0]+c[1] != len(wheres) || c[0] < len(wheres)/3 || c[1] < 3 {
			t.Errorf("%s: %d of %d snippets walk and %d fail; want a mix of at least a third each way", group, c[0], len(wheres), c[1])
		}
	}
}

// The calls of a later PR stop the AST walker under a family of their own, and
// the families of this PR are walked.
func TestASTWalkerPR5aFamiliesAreWalkedAndTheRestAreTalliedApart(t *testing.T) {
	t.Parallel()
	ported := map[string]bool{}
	for _, f := range expr.PortedFamilies() {
		ported[f] = true
	}
	for _, f := range []string{"function", "cast", "aggregate"} {
		if !ported[f] {
			t.Errorf("family %q is not ported", f)
		}
	}
	for _, f := range []string{"user-function", "window", "vector-distance", "case", "exists-subquery", "keyword"} {
		if ported[f] {
			t.Errorf("family %q is reported ported", f)
		}
	}
	cases := []struct{ where, family string }{
		{"foo(id) = 1", "user-function"},
		{"nosuch(id) = 1", "user-function"},
		{"iif(active, 1, 2) = 1", "user-function"},
		{"upper(name) = 'A' AND nosuch(name) = 'A'", "user-function"},
		{"cardinality(array_agg(id)) = 1", "user-function"},
		{"\"upper\"(name) = 'A'", "user-function"},
		{"foo(a => id) = 1", "user-function"},
		{"cardinality(xs) = 1", "user-function"},
		{"\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS INTEGER)) = 1", "user-function"},
		{"text_contains_any(name, 'a')", "user-function"},
		{"row_number() OVER (PARTITION BY id ORDER BY id) = 1", "window"},
		{"lag(id, 1) OVER (ORDER BY id) = 1", "window"},
		{"euclidean_distance(v, v) = 1", "vector-distance"},
		{"cosine_distance(v, v) = 1", "vector-distance"},
		{"dot_product_distance(v, v) = 1", "vector-distance"},
		{"euclidean_square_distance(v, v) = 1", "vector-distance"},
		{"abs(cardinality(xs)) = 1", "user-function"},
		{"count(foo(id)) = 1", "user-function"},
		{"cast(foo(id) AS STRING) = '1'", "user-function"},
		{"array_agg(foo(id)) = xs", "user-function"},
		{"coalesce(id, foo(id)) = 1", "user-function"},
		{"if(foo(id), 1, 2) = 1", "user-function"},
		{"cast(CASE WHEN active THEN 1 END AS STRING) = '1'", "case"},
		{"abs(CASE WHEN active THEN 1 END) = 1", "case"},
		{"count(EXISTS (SELECT 1 FROM users)) = 1", "exists-subquery"},
	}
	for _, c := range cases {
		t.Run(c.where, func(t *testing.T) {
			t.Parallel()
			for i, np := range whereBothIn(t, temporal(c.where), buildFunctionScope, nil) {
				if np == nil {
					// Only a walk that fails before the node is reached may not.
					continue
				}
				if np.Family != c.family {
					t.Errorf("%s walk of %q stopped at family %q (%s), want %q", walkKinds[i], c.where, np.Family, np.Node, c.family)
				}
			}
		})
	}
}

// guardSQL are statements for the statement guards.
var guardSQL = []string{
	"SELECT SUM(id) OVER (PARTITION BY name) FROM users",
	"SELECT SUM(id) OVER () FROM users",
	"SELECT COUNT(*) OVER () FROM users",
	"SELECT * FROM users WHERE SUM(id) OVER () > 1",
	"SELECT * FROM users WHERE COUNT(*) OVER (PARTITION BY id) > 1",
	"SELECT * FROM users WHERE id IN (SELECT SUM(id) OVER () FROM users)",
	"SELECT * FROM users WHERE EXISTS (SELECT 1 FROM users WHERE MAX(id) OVER () = 1)",
	"SELECT * FROM users HAVING COUNT(*) OVER () > 1",
	"SELECT id FROM users ORDER BY SUM(id) OVER ()",
	"SELECT SUM(id) FROM users",
	"SELECT COUNT(*) FROM users WHERE COUNT(*) = 1",
	"SELECT ROW_NUMBER() OVER (PARTITION BY id ORDER BY id) FROM users",
	"SELECT LAG(id) OVER (ORDER BY id) FROM users",
	"SELECT ARRAY_AGG(id) FROM users",
	"SELECT ARRAY_AGG(DISTINCT id) FROM users",
	"SELECT ARRAY_AGG(ALL id) FROM users",
	"SELECT ARRAY_AGG(id) OVER () FROM users",
	"SELECT ARRAY_AGG(id) OVER (PARTITION BY name) FROM users",
	"SELECT ARRAY_AGG(id LIMIT 2147483648) FROM users",
	"SELECT ARRAY_AGG(id LIMIT 2147483647) FROM users",
	"SELECT ARRAY_AGG(id LIMIT 99999999999999999999) FROM users",
	"SELECT ARRAY_AGG(id LIMIT 1.5) FROM users",
	"SELECT ARRAY_AGG(id LIMIT 0) FROM users",
	"SELECT ARRAY_AGG(id ORDER BY id) FROM users",
	"SELECT ARRAY_AGG(id ORDER BY id DESC, name LIMIT 3) FROM users",
	"SELECT ARRAY_AGG(id IGNORE NULLS ORDER BY id) FROM users",
	"SELECT ARRAY_AGG(id) FROM users WHERE id IN (SELECT ARRAY_AGG(id ORDER BY id) FROM users)",
	"SELECT * FROM users WHERE id IN (SELECT ARRAY_AGG(DISTINCT id) FROM users)",
	"SELECT ARRAY_AGG(ARRAY_AGG(id ORDER BY id)) FROM users",
	"SELECT ARRAY_AGG(id ORDER BY id), ARRAY_AGG(DISTINCT id) FROM users",
	"SELECT ARRAY_AGG(DISTINCT id), ARRAY_AGG(id ORDER BY id) FROM users",
	"SELECT SUM(id) OVER (), ARRAY_AGG(DISTINCT id) FROM users",
	"SELECT ARRAY_AGG(DISTINCT id), SUM(id) OVER () FROM users",
	"SELECT SUM(id) OVER (), ARRAY_AGG(id ORDER BY id) FROM users",
	"SELECT ARRAY_AGG(id ORDER BY id), SUM(id) OVER () FROM users",
	"SELECT ARRAY_AGG(id LIMIT 2147483648), ARRAY_AGG(DISTINCT id) FROM users",
	"SELECT ARRAY_AGG(DISTINCT id LIMIT 2147483648), ARRAY_AGG(id) OVER () FROM users",
	"SELECT ARRAY_AGG(id) OVER (), ARRAY_AGG(DISTINCT id) FROM users",
	// Calls that are direct siblings inside one expression: the first error
	// must stand, as in the recursive parse-tree guard.
	"SELECT ARRAY_AGG(DISTINCT id) = ARRAY_AGG(id) FROM users",
	"SELECT [ARRAY_AGG(DISTINCT id), ARRAY_AGG(id)] FROM users",
	"SELECT * FROM users WHERE id IN (ARRAY_AGG(DISTINCT id), ARRAY_AGG(id))",
	"SELECT ARRAY_AGG(id LIMIT 2147483648) = ARRAY_AGG(DISTINCT id) FROM users",
	"SELECT ARRAY_AGG(id ORDER BY id) = ARRAY_AGG(id) FROM users",
	"SELECT SUM(id) OVER () = SUM(id) FROM users",
	"SELECT GROUP_CONCAT(name ORDER BY name SEPARATOR ',') FROM users",
	"SELECT MAX_EVER(id) FROM users",
	"SELECT 1",
	"SELECT * FROM users",
}

// The statement guards over an AST report what the ones over the parse tree do,
// the same error for the same statement: the checks that run before the
// arguments resolve, the one that runs after the logical build, and the
// windowed aggregate in any clause, in a subquery included.
func TestASTGuardsMatchTheParseTreeGuards(t *testing.T) {
	t.Parallel()
	var failing, orderBy, windowed int
	for _, sql := range guardSQL {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		stmt, err := parse.ParseSQL(sql)
		if err != nil {
			t.Fatalf("lower %q: %v", sql, err)
		}
		legacy, got := expr.RejectWindowedAggregate(root), expr.RejectWindowedAggregateAST(stmt)
		if err := exprshadow.CompareErrors(sql, "RejectWindowedAggregate", legacy, got); err != nil {
			t.Errorf("%v", err)
		}
		if legacy != nil {
			failing++
			if got == nil || got.Error() != legacy.Error() {
				t.Errorf("%q: AST guard %v, parse tree guard %v", sql, got, legacy)
			}
		}
		legacyOrder, gotOrder := expr.RejectArrayAggOrderBy(root), expr.RejectArrayAggOrderByAST(stmt)
		if err := exprshadow.CompareErrors(sql, "RejectArrayAggOrderBy", legacyOrder, gotOrder); err != nil {
			t.Errorf("%v", err)
		}
		if legacyOrder != nil {
			orderBy++
		}
		if legacy != nil && strings.Contains(legacy.Error(), "windowed aggregate (aggregate function with an OVER clause)") {
			windowed++
		}
	}
	// Every guard arm was exercised: the guards would pass vacuously over
	// statements that none of them rejects.
	if failing < 12 || orderBy < 8 || windowed < 6 {
		t.Errorf("the corpus reaches the guards too rarely: %d windowed-guard errors (%d windowed), %d ORDER BY errors", failing, windowed, orderBy)
	}
}

// A Resolver built with a function catalog resolves the aggregates through it
// in the AST walk too: a catalog without COUNT, or whose COUNT takes no star,
// gives the same errors on both sides.
func TestASTWalkerUsesTheSuppliedFunctionCatalog(t *testing.T) {
	t.Parallel()
	custom := func(spec ...semantic.FunctionSpec) *semantic.FunctionCatalog {
		c := semantic.NewFunctionCatalog()
		for _, s := range spec {
			if err := c.Register(s); err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	catalogs := map[string]*semantic.FunctionCatalog{
		"empty":         custom(),
		"sum only":      custom(semantic.FunctionSpec{Name: "SUM", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}),
		"count no star": custom(semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}),
		"count two":     custom(semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 2, MaxArgs: 2, AllowsStar: true}),
		"count scalar":  custom(semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionScalar, MinArgs: 1, MaxArgs: 1, AllowsStar: true}),
	}
	for name, cat := range catalogs {
		for _, where := range []string{"count(*) = 1", "count(id) = 1", "count(distinct id) = 1", "sum(id) = 1", "max(id) = 1", "upper(name) = 'A'"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				t.Parallel()
				for _, kind := range walkKinds {
					a, s := buildFunctionScope(t)
					ctx := parseFirstWhereExpr(t, "SELECT * FROM users u WHERE "+where)
					e, outcome := exprshadow.Pair(ctx)
					if outcome != exprshadow.Paired {
						t.Fatalf("%s: %v", where, outcome)
					}
					r, rAST := expr.NewWithFunctionCatalog(a, s, cat), expr.NewWithFunctionCatalog(a, s, cat)
					rAST.SetTokens(mustTokens(t, "SELECT * FROM users u WHERE "+where))
					if _, np := walkBoth(t, kind, ctx, e, r, rAST); np != nil {
						t.Errorf("%s: stopped at %s", where, np.Family)
					}
				}
			})
		}
	}
}

// ARRAY_AGG's options read the same from the AST: the null treatment, the LIMIT
// in [0, Integer.MAX_VALUE] and the error for any other.
func TestASTArrayAggOptionsMatchTheParseTree(t *testing.T) {
	t.Parallel()
	errs, limits := 0, 0
	for _, call := range []string{
		"ARRAY_AGG(id)", "ARRAY_AGG(id IGNORE NULLS)", "ARRAY_AGG(id RESPECT NULLS)", "ARRAY_AGG(id LIMIT 0)", "ARRAY_AGG(id LIMIT 7)",
		"ARRAY_AGG(id IGNORE NULLS LIMIT 2147483647)", "ARRAY_AGG(id LIMIT 2147483648)", "ARRAY_AGG(id LIMIT 99999999999999999999)",
		"ARRAY_AGG(id LIMIT 1.5)", "ARRAY_AGG(id LIMIT 1e2)", "ARRAY_AGG(id ORDER BY id LIMIT 3)", "ARRAY_AGG(DISTINCT id LIMIT 3)",
	} {
		sql := "SELECT " + call + " FROM users"
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		awf := findArrayAgg(root)
		e, err := parse.ParseExpression(call)
		if err != nil {
			t.Fatalf("%s: %v", call, err)
		}
		f, ok := e.(*ast.FuncCallExpr)
		if awf == nil || !ok {
			t.Fatalf("%s: no ARRAY_AGG call (%v, %T)", call, awf, e)
		}
		wantIgnore, wantLimit, wantErr := expr.ArrayAggOptions(awf)
		gotIgnore, gotLimit, gotErr := expr.ArrayAggOptionsAST(f)
		if err := exprshadow.CompareErrors(sql, "ArrayAggOptions", wantErr, gotErr); err != nil {
			t.Errorf("%v", err)
		}
		if wantIgnore != gotIgnore || wantLimit != gotLimit {
			t.Errorf("%s: AST (%v, %d), parse tree (%v, %d)", call, gotIgnore, gotLimit, wantIgnore, wantLimit)
		}
		if wantErr != nil {
			errs++
		}
		if wantErr == nil && wantLimit != values.ArrayAggNoLimit {
			limits++
		}
	}
	if errs != 4 || limits != 5 {
		t.Errorf("the corpus reaches %d option errors and %d limits, want 4 and 5", errs, limits)
	}
}

func findArrayAgg(n antlr.Tree) *antlrgen.AggregateWindowedFunctionContext {
	if awf, ok := n.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil {
		return awf
	}
	for i := range n.GetChildCount() {
		if awf := findArrayAgg(n.GetChild(i)); awf != nil {
			return awf
		}
	}
	return nil
}

// The harness replays on the catalog the Resolver was constructed with and
// never reads the lazily built one: many goroutines walking aggregates through
// one shared Resolver (as parallel subtests do) race with the lazy build
// otherwise. Run under the race detector.
func TestHarnessReplayDoesNotRaceWithTheLazyFunctionCatalog(t *testing.T) {
	t.Parallel()
	a, s := buildFunctionScope(t)
	defaults := expr.New(a, s)
	cat := semantic.NewFunctionCatalog()
	cat.RegisterDefaults()
	supplied := expr.NewWithFunctionCatalog(a, s, cat)
	const walks = 16
	ctxs := make([]antlrgen.IExpressionContext, walks)
	for i := range ctxs {
		ctxs[i] = parseFirstWhereExpr(t, fmt.Sprintf("SELECT * FROM users u WHERE count(*) = %d AND sum(id) = 1 AND max(id) = 1", i))
	}
	var wg sync.WaitGroup
	for i, ctx := range ctxs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := defaults
			if i%2 == 1 {
				r = supplied
			}
			if _, err := r.WalkExpression(ctx); err != nil {
				t.Errorf("walk: %v", err)
			}
		}()
	}
	wg.Wait()
}
