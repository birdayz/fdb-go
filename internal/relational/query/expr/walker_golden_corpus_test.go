package expr_test

// The corpus of the walker's golden files. These are the snippets the AST walker
// was proven equal to the ANTLR walker on, restored as data: walker_golden_test.go
// renders what the AST walker answers for each, and testdata/walker_snippets.golden
// holds the answers the ANTLR walker gave, byte for byte, when both walkers existed.

import (
	"errors"
	"slices"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
)

type goldenScope func(*testing.T) (*semantic.Analyzer, *semantic.Scope)

// goldenMode says what a snippet is: a WHERE clause, the first select item, or a
// macro body.
type goldenMode string

const (
	goldenWhere goldenMode = "where"
	goldenItem  goldenMode = "item"
	goldenMacro goldenMode = "macro"
)

type goldenGroup struct {
	build goldenScope
	where []string
}

// goldenSet is a list of snippets walked the same way.
type goldenSet struct {
	name     string
	scope    string // goldenScopes key
	mode     goldenMode
	temporal bool   // spell dt and ts as casts of name
	planner  bool   // the walk has a subquery planner
	catalog  string // goldenCatalogs key, or none
	noTokens bool   // the walk has no token table
	snippets []string
	// fail is, per snippet, the planner calls that fail (the set's snippets then
	// each have an entry, in order).
	fail []map[int]error
}

var (
	errGoldenFirst  = errors.New("first planner failure")
	errGoldenSecond = errors.New("second planner failure")
)

// goldenScopes name the scope builders the snippets walk over.
var goldenScopes = map[string]goldenScope{
	"base": buildScope, "array": buildArrayScope, "function": buildFunctionScope, "macro": buildMacroScope,
	"pins": goldenPinsScope, "docs": goldenDocsScope,
}

// goldenCatalogs are the function catalogs a snippet may be walked with: a
// catalog without COUNT, or whose COUNT takes no star, and so on.
var goldenCatalogs = map[string]func(*testing.T) *semantic.FunctionCatalog{
	"empty": func(t *testing.T) *semantic.FunctionCatalog { return goldenCatalog(t) },
	"sum only": func(t *testing.T) *semantic.FunctionCatalog {
		return goldenCatalog(t, semantic.FunctionSpec{Name: "SUM", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1})
	},
	"count no star": func(t *testing.T) *semantic.FunctionCatalog {
		return goldenCatalog(t, semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1})
	},
	"count two": func(t *testing.T) *semantic.FunctionCatalog {
		return goldenCatalog(t, semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 2, MaxArgs: 2, AllowsStar: true})
	},
	"count scalar": func(t *testing.T) *semantic.FunctionCatalog {
		return goldenCatalog(t, semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionScalar, MinArgs: 1, MaxArgs: 1, AllowsStar: true})
	},
}

func goldenCatalog(t *testing.T, spec ...semantic.FunctionSpec) *semantic.FunctionCatalog {
	t.Helper()
	c := semantic.NewFunctionCatalog()
	for _, s := range spec {
		if err := c.Register(s); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// goldenPinsScope is table T(i INT, d DOUBLE) as t: a literal compared with d is
// of another numeric type than the column, which pins a pooled constant.
func goldenPinsScope(t *testing.T) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	return goldenSingleTable(t, &semantic.StaticTable{
		TableName: semantic.ParseQualifiedName("T", false),
		TableColumns: []semantic.Column{
			{Id: semantic.NewUnquoted("i"), Type: "INT"},
			{Id: semantic.NewUnquoted("d"), Type: "DOUBLE"},
		},
	}, "t")
}

// goldenDocsScope is table DOCS(body STRING) as d, for the text search functions.
func goldenDocsScope(t *testing.T) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	return goldenSingleTable(t, &semantic.StaticTable{
		TableName:    semantic.ParseQualifiedName("DOCS", false),
		TableColumns: []semantic.Column{{Id: semantic.NewUnquoted("body"), Type: "STRING", Nullable: true}},
	}, "d")
}

func goldenSingleTable(t *testing.T, tbl *semantic.StaticTable, alias string) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	s := semantic.NewScope(nil)
	if err := s.AddSource(semantic.ScopeSource{Table: tbl, Alias: semantic.NewUnquoted(alias)}); err != nil {
		t.Fatal(err)
	}
	return semantic.NewAnalyzer(semantic.NewInMemoryCatalog(tbl), false), s
}

// goldenPR3 are the snippets of the first families (literals, parameters,
// columns, parentheses, logic and comparison), over the base scope.
var goldenPR3 = []string{
	// literals
	"1", "-5", "1.5", "-1.5", "2L", "3000000000", "1e3", "'a'", "'it''s'", "'a' 'b'", "NULL", "TRUE", "false",
	"x'CAFE'", "X'cafe'", "b64'yv4='", "x'CAF'", "X'CAF'", "b64'a'", "B64'a=='",
	"N'abc'", "_utf8'abc'", "'abc' COLLATE utf8_bin", "B'101'",
	// parameters, in source order
	"?", "?foo", "$bar", "? = ?", "id = ? AND name = ?foo AND ? = id", "(?) = (?)", "((?))",
	// column references
	"id", "u.id", "U.NAME", "\"name\"", "\"NAME\"", "u.\"name\"", "nosuch", "u.nosuch", "x.id", "users", "u", "a.b.c", "active", "u.active",
	// parentheses, which keep a one-field record that an operand flattens
	"(id)", "((id))", "(name) = 'x'", "(id = 1)", "(1)", "((id = 1) AND (name = 'x'))", "(nosuch)", "(id = nosuch)", "(id AND active)", "(? AND id)", "(id AND ?)", "(? AND active)",
	"(active)", "(NOT active)", "((active))", "NOT (active)", "NOT ((active OR admin))", "(id) = (1)", "(id) + 1 = 2",
	// logic
	"active AND admin", "active OR admin", "active XOR admin", "NOT active", "!active", "NOT NOT active", "NOT (NOT active)",
	"active AND NOT admin OR active", "active AND admin AND active", "active OR admin OR active", "active && admin", "active || admin",
	"id AND active", "NOT id", "NOT name", "NOT 1", "NOT NULL", "NOT TRUE", "NOT ?", "NOT ? AND ?", "active AND nosuch", "nosuch AND active",
	"(active XOR admin) XOR active", "NOT (id = 1)", "NOT (id = 1 AND name = 'x')", "NOT id = 1",
	// comparisons
	"id = 1", "1 = id", "id <> 1", "id != 1", "id < 1", "id <= 1", "id > 1", "id >= 1", "name = 'x'", "name <> 'x'",
	"id IS DISTINCT FROM 1", "id IS NOT DISTINCT FROM ?", "name = ?foo", "id = nosuch", "nosuch = ?", "? = nosuch",
	"id = name", "name = 1", "id >= 1.5", "id = 5000000000", "(id = 1) = (name = 'x')", "(id = 1) = TRUE", "id = NULL", "NULL = NULL",
	"active = TRUE", "TRUE = TRUE", "1 = 1", "'a' = 'a'", "id = id", "u = u", "users = users", "(id, name) = (id, name)",
	"id = 1 AND name = 'x' OR active", "id = 1 = TRUE",
}

// goldenPR4 are the IS, IN, BETWEEN, LIKE, arithmetic, array, subscript and
// record snippets, over the array scope.
var goldenPR4 = map[string][]string{
	"is": {
		"name IS NULL", "name IS NOT NULL", "active IS TRUE", "active IS NOT TRUE", "active IS FALSE", "active IS NOT FALSE",
		"id IS NULL", "nosuch IS NULL", "? IS NULL", "(id) IS NULL", "(id = 1) IS NULL", "id < 2 IS NULL", "id = 1 IS NOT NULL",
		"NULL IS NULL", "1 IS TRUE", "name IS TRUE", "(? AND ?) IS NULL", "NOT name IS NULL", "name IS NULL AND ? = id",
		"id + 1 IS NULL", "(id, name) IS NULL", "[1] IS NULL", "xs IS NULL", "(NOT active) IS TRUE", "? IS NOT FALSE AND ? IS TRUE",
		"(id = 1) IS TRUE", "rec IS NULL", "rec.a IS NULL",
	},
	"in": {
		"id IN (1, 2)", "id NOT IN (1, 2)", "id IN (1)", "id IN ((1), 2)", "id IN (1, NULL)", "id IN (NULL)", "id IN ((NULL))",
		"id NOT IN (NULL, 1)", "id IN (1, (NULL))", "id IN (1, 'a')", "name IN ('a', 'b')", "name IN ('a', 1)", "id IN (id, 2)",
		"id IN (3 < 4)", "id IN (?, ?)", "id IN (?, 1) AND name = ?", "nosuch IN (1)", "id IN (nosuch)", "id IN (1, nosuch)",
		"id IN (1 + 1, 2)", "id IN (-1, 2)", "id IN (1.5, 2)", "id IN (2147483648, 1)", "id IN (1, 2.5, 3)", "id IN (1, (2.5))", "id IN (1, 1 + 0.5)", "id IN ((1), 2.5)", "id IN (1, 'a' || 'b')", "(id) IN (1)",
		"(id) IN ((1))", "(id = 1) IN (TRUE)", "id IN ?", "id IN ?foo", "id IN $bar", "id NOT IN ?", "id IN name", "id IN xs",
		"id NOT IN xs", "name IN xs", "name IN ss", "id IN ss", "nosuch IN xs", "id IN nosuch", "id IN u", "id IN rec", "id IN id",
		"id IN (SELECT id FROM users)", "id NOT IN (SELECT 1)", "nosuch IN (SELECT 1)", "(id, name) IN ((1, 'a'), (2, 'b'))",
		"id IN (1, 2) AND name IN ('a')", "id IN (x'CAFE')", "name IN (x'CAF')", "id IN (TRUE)", "active IN (TRUE, FALSE)",
		"id IN ((id))", "id IN ([1])", "xs IN ([1], [2])", "id IN (xs[0])",
		"? IN (1, 2)", "? IN (?, ?)", "id IN (NOT active)", "id IN (1, NULL, nosuch)", "id IN (nosuch, NULL)",
	},
	"between": {
		"id BETWEEN 1 AND 2", "id NOT BETWEEN 1 AND 2", "id BETWEEN ? AND ?", "id BETWEEN 1 AND 'a'", "nosuch BETWEEN 1 AND 2",
		"id BETWEEN nosuch AND 2", "id BETWEEN 1 AND nosuch", "(id) BETWEEN (1) AND (2)", "name BETWEEN 'a' AND 'z'",
		"id BETWEEN id AND id", "id BETWEEN -1 AND 1.5", "id BETWEEN 1 + 1 AND 3 * 4", "(id = 1) BETWEEN TRUE AND FALSE",
		"? BETWEEN ? AND ?", "? BETWEEN nosuch AND ?", "id BETWEEN NULL AND NULL", "id BETWEEN x'CAF' AND 1", "id BETWEEN 1 AND 2 AND ? = id",
		"id BETWEEN 2147483648 AND 5000000000", "(id, name) BETWEEN (1, 'a') AND (2, 'b')", "xs BETWEEN xs AND xs",
	},
	"like": {
		"name LIKE 'a%'", "name NOT LIKE 'a%'", "name LIKE 'a!%' ESCAPE '!'", "name LIKE 'a''b%' ESCAPE ''''", "id LIKE 'a'",
		"name LIKE ''", "nosuch LIKE 'a'", "(name) LIKE 'a'", "(name = 'x') LIKE 'a'", "name LIKE 'a' 'b'", "name LIKE N'a'",
		"name LIKE _utf8'a'", "name LIKE x'CAF'", "name LIKE 'a' ESCAPE 'ab'", "name LIKE NULL", "name LIKE 1", "name LIKE TRUE",
		"? LIKE 'a'", "(id AND ?) LIKE 'a'", "name LIKE 'a' ESCAPE '%'", "name LIKE 'a' ESCAPE ''", "name LIKE b64'YQ=='",
		"name LIKE 'a' AND name NOT LIKE 'b' ESCAPE '!'", "NULL LIKE 'a'", "xs LIKE 'a'", "1 + 1 LIKE 'a'",
	},
	"arithmetic": {
		"id + 1 = 2", "id - 1 = 0", "id * 2 = 4", "id / 2 = 1", "id % 2 = 0", "id MOD 2 = 0", "id DIV 2 = 1", "-1 + 2 = 1",
		"1 - -1 = 2", "1 -1 = 0", "id - 1 - 1 = 0", "id + 2 * 3 = 7", "(id + 2) * 3 = 9", "id + ? = ? + 1", "id + name = 1",
		"name + 1 = 1", "id + 1.5 = 2", "id / 0 = 1", "id + nosuch = 1", "nosuch + id = 1", "(id > 1) + 1 = 2", "active + 1 = 2",
		"id & 1 = 1", "id | 1 = 1", "id ^ 1 = 1", "id << 1 = 2", "id >> 1 = 0", "id << 1 << 2 = 0", "id & 1 | 2 = 3",
		"1 + 2 * 3 << 1 = 14", "name & 1 = 1", "id << name = 1", "id + 1", "NOT id + 1", "id + 1 AND active", "id + 1 > 2 AND id * 2 < 10",
		"2147483647 + 1 = 0", "5000000000 * 5000000000 = 1", "id + NULL = 1", "NULL + NULL = 1", "(id) + (1) = 2", "((id)) * ((2)) = 4",
		"? + ? = ? * ?", "id + 1 - ? = 0", "id + x'CAF' = 1", "id % 0 = 1", "1.5 / 0 = 1", "7 MOD 3 = 1 AND 7 DIV 2 = 3",
		"id + (1, 2) = 1", "id + [1] = 1", "id + xs = 1", "xs + 1 = 1", "id & 1.5 = 1", "id << 70 = 1", "id | id | id | id = 1",
		"(id = 1) & 1 = 1", "(id = 1) << 1 = 1", "id + 1 BETWEEN 1 AND 2", "id + 1 IN (1, 2)", "name LIKE 'a' AND id << 1 = 2",
		"id + 1 = id * 2 - 3 / 4 % 5", "TRUE + 1 = 1", "'a' + 'b' = 'ab'", "id + 1 IS NOT NULL",
	},
	"array": {
		"[1, 2] = [1, 2]", "[1, 2] <> [1, 3]", "[] = []", "[1, 'a'] = [1, 'a']", "[1, 2.5] = [1.0, 2.5]", "[1, NULL] = [1, NULL]",
		"[NULL] = [NULL]", "[1, NULL] <> [1, NULL]", "[1, NULL] IS DISTINCT FROM [1, NULL]", "[1, NULL] IS NOT DISTINCT FROM [NULL, 1]",
		"[1, NULL] = [1, id]", "[1, NULL] < [1, NULL]", "([1, NULL]) = ([1, NULL])", "[1, NULL] = [1, NULL] AND TRUE",
		"[1, NULL] = [?, 1]", "[1, NULL] = [1, -2]", "[1, NULL] = [1, 'a']", "[NULL] = [1, 2]", "[id, 1] = [1, 1]",
		"[[1, 2], [3]] = [[1, 2], [3]]", "[[1, NULL]] = [[1, NULL]]", "[1, nosuch] = [1, 2]", "[1, 2] = xs", "[?, ?] = [?, ?]",
		"[NULL]", "[1, NULL]", "[TRUE, FALSE]", "[id = 1, active]", "[x'CAFE', b64'yv4=']", "[1, NULL] = [1, NULL] AND [NULL] = [NULL]",
		"[1, 2, 3] IS NULL", "[NULL] IS NULL", "[1, NULL] = []", "[] = [NULL]", "[1] = [NULL, NULL]", "[NULL, NULL] = [NULL, NULL]",
		"[1, NULL] = [1, NULL, 3]", "[1, NULL] = [1.5, NULL]", "[1, 2, 3, 4, 5] = [1, 2, 3, 4, 5]", "[1, 2L] = [1, 2]", "[1, 3000000000] = xs",
		"[NOT NULL, 1] = [1, 1]", "[1, 1 + 1] = [1, 2]", "[1, NULL] = [NULL, 1 + 1]", "[(NULL)] = [(NULL)]", "[1, NULL] = [(1), NULL]",
		"[NULL] = [NULL] OR [1, NULL] = [NULL, 1]", "[[1], [NULL]] = [[1], [NULL]]", "[1, id = 1] = [1, 2]", "[NULL, 'a'] = ['b', NULL]",
		"[ 'a', NULL ] <> [ NULL, 'b' ]", "[1, NULL] = ?", "? = [1, NULL]", "[1, NULL] = [?, NULL]", "[NULL, NULL] IS NOT DISTINCT FROM [NULL]",
		"[1,2] = [3]", "[TRUE, NULL] = [NULL, FALSE]", "[x'CA', NULL] = [NULL, x'CA']", "[1, NULL] >= [1, NULL]", "[1, NULL] != [1, NULL]",
		"[1, 2][0] = 1", "[id] = xs", "[1, NULL][0] = 1",
	},
	"subscript": {
		"xs[0] = 1", "xs[1 + 1] = 2", "xs[?] = 1", "xs['a'] = 1", "xs[id] = 1", "name[0] = 'a'", "id[nosuch] = 1", "xs[nosuch] = 1",
		"nosuch[0] = 1", "nosuch[nosuch2] = 1", "xs[1.5] = 1", "xs[NULL] = 1", "xs[xs[0]] = 1", "[1, 2, 3][1] = 2", "(xs)[0] = 1",
		"xs[0] IS NULL", "ss[0] LIKE 'a'", "xs[0] + 1 = 2", "?[?] = 1", "?[nosuch] = 1", "nosuch[?] = 1", "xs[?][?] = 1", "xs[xs[?]] = ?",
		"ss[0] = 'a' AND xs[0] = 1", "xs[-1] = 1", "xs[3000000000] = 1", "xs[2L] = 1", "xs[(id)] = 1", "xs[id = 1] = 1", "xs[id + 1] BETWEEN 1 AND 2",
		"xs[0] IN (1, 2)", "ns[0] = 1", "ns[0] IS NULL", "xs[x'CA'] = 1", "xs[TRUE] = 1", "ss[ss[0]] = 'a'", "rec[0] = 1", "rec.a[0] = 1",
		"xs[0][0] = 1", "[[1], [2]][0][0] = 1", "[1][?] = ?", "xs[0]", "NOT xs[0]", "xs[0] AND active", "[active][0]", "ns[?] = ? AND xs[?] = ?",
		"xs[nosuch][nosuch2] = 1", "[1, 2][0 + 1] = 2", "xs[0] << 1 = 2", "ss[0 + 0] = ?", "xs [ 0 ] = 1",
	},
	"record": {
		"(id, name) = (1, 'x')", "(id, name) = (id, name)", "(id AS a, name) = (1, 'x')", "(id AS a, name AS a) = (1, 'x')",
		"(id, id) = (1, 2)", "STRUCT foo (id, name) = (1, 'x')", "STRUCT \"foo\" (id, name) = (1, 'x')", "STRUCT foo (id AS a) = (1)", "(*) = (1)",
		"(u.*) = (1, 'x', TRUE, FALSE)", "(nosuch.*) = (1)", "(rec.*) = (1, 'x')", "(id AS a) = (1)", "(id, ?) = (?, name)",
		"(id, nosuch) = (1, 2)", "(1, 2) IS NULL", "(id = 1, name) = (TRUE, 'x')", "((id, name)) = ((1, 'x'))", "(id, (name)) = (1, 'x')",
		"(id, name) IS NULL", "(1, 2) = (1, 2) AND active", "(id, name, active) = (1, 'a', TRUE)", "(id AS \"a b\", name AS A) = (1, 'x')",
		"(u.id, u.name) = (1, 'x')", "(u.id, id) = (1, 2)", "(id, name) = (1, 2)", "(id, name) = (1, 'x', 3)", "(1, NULL) = (1, NULL)",
		"(xs, id) = ([1], 2)", "(xs[0], id) = (1, 2)", "([1, NULL], 1) = ([1, NULL], 1)", "(id + 1, id * 2) = (2, 2)", "(id, name) < (1, 'x')",
		"(id, name) IN ((1, 'a'))", "(id IN (1), name LIKE 'a') = (TRUE, TRUE)", "(id BETWEEN 1 AND 2, active IS NULL) = (TRUE, TRUE)",
		"(id AS a, name AS b, rec AS c) = (1, 'x', rec)", "(id, 1 + 1, ?) = (?, 2, 3)", "(?, ?) = (?, ?)", "(nosuch, ?) = (?, ?)", "(?, nosuch) = (?, ?)",
		"(active AND admin, NOT active) = (TRUE, FALSE)", "(id = 1 AND active) = TRUE", "(STRUCT foo (id)) = (1)", "(x'CAF', 1) = (1, 1)",
		"(id AS a, id AS A) = (1, 2)", "(id AS \"a\", id AS \"A\") = (1, 2)", "(id AS a)", "(id, name)", "(*)", "(id.*) = (1)",
	},
}

// goldenPR5a are the function, specific-function, cast, aggregate and ARRAY_AGG
// snippets, over the function scope.
var goldenPR5a = map[string][]string{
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

// goldenPR5b are the user-function, window, vector-distance and macro snippets.
var goldenPR5b = map[string]goldenGroup{
	"user-function": {buildFunctionScope, []string{
		"foo(id) = 1", "foo() = 1", "FOO(id, name) = 1", "nosuch(id) = 1", "iif(active, 1, 2) = 1", "upper(name) = 'A' AND nosuch(name) = 'A'",
		"nosuch(id) = 1 AND upper(nosuch) = 'A'", "foo(nosuch) = 1", "foo(id = 1) = 1", "foo(?) = ?", "foo(?, ?) = ?",
		"\"upper\"(name) = 'A'", "\"UPPER\"(name) = 'A'", "\"foo\"(id) = 1", "\"Foo Bar\"(id) = 1", "foo(a => id) = 1", "foo(a => id, b => name) = 1",
		"foo(A => id, a => name) = 1", "foo(a => id, b => 1, a => 2, b => 3) = 1", "foo(x1 => 1, x1 => 2, y2 => 3, y2 => 4, zz => 5, zz => 6) = 1",
		"foo(\"a\" => id, \"A\" => id) = 1", "foo(\"a\" => id, a => id) = 1", "foo(a => nosuch) = 1", "foo(a => nosuch, a => id) = 1",
		"foo(a => id = 1) = 1", "foo(a => ?, b => ?, a => ?) = 1", "foo((id)) = 1", "foo(NULL) = 1", "foo(rec) = 1", "foo(xs) = 1",
		"abs(foo(id)) = 1", "foo(id) + 1 = 2", "foo(id) IS NULL", "foo(id) IN (1, 2)", "foo(id) BETWEEN 1 AND 2", "[foo(id)] = xs", "xs[foo(id)] = 1",
		"(foo(id), 1) = (1, 1)", "count(foo(id)) = 1", "cast(foo(id) AS STRING) = '1'", "array_agg(foo(id)) = xs", "coalesce(id, foo(id)) = 1",
		"if(foo(id), 1, 2) = 1", "foo(id)", "NOT foo(id)", "(foo(id))", "foo(id) AND active", "foo(id) = foo(id)",
		"\"$sql_function_argument\"(id, id) = 1", "\"cardinality\"(xs) = 1", "\"CARDINALITY\"(xs) = 1",
	}},
	"cardinality": {buildFunctionScope, []string{
		"cardinality(xs) = 1", "CARDINALITY(xs) = 1", "Cardinality(xs) = 1", "cardinality(ss) = 1", "cardinality(id) = 1", "cardinality(1) = 1", "cardinality() = 1",
		"cardinality(xs, xs) = 1", "cardinality(nosuch) = 1", "cardinality(?) = 1", "cardinality(NULL) = 1", "cardinality(rec) = 1", "cardinality((xs)) = 1",
		"cardinality(((xs))) = 1", "cardinality([1, 2]) = 2", "cardinality([]) = 0", "cardinality(array_agg(id)) = 1", "cardinality(cast(xs AS BIGINT ARRAY)) = 1",
		"cardinality(a => xs) = 1", "cardinality(a => xs, b => xs) = 1", "cardinality(a => xs, A => xs) = 1", "cardinality(a => id) = 1", "cardinality(a => nosuch) = 1",
		"cardinality(xs) = ?", "? = cardinality(xs)", "cardinality(xs) > cardinality(ss)", "id + cardinality(xs) = 2", "id IN (1, cardinality(xs))",
		"cardinality(xs) BETWEEN 1 AND 2", "cardinality(xs) IS NULL", "cardinality(xs) IS NOT NULL", "id = [cardinality(xs)]", "[1][cardinality(xs)] = 1",
		"(id, cardinality(xs)) = (1, 2)", "count(cardinality(xs)) = 1", "cast(cardinality(xs) AS STRING) = '1'", "abs(cardinality(xs)) = 1", "cardinality(xs)",
		"NOT cardinality(xs)", "cardinality(xs) AND active", "(cardinality(xs))", "cardinality(xs) = 1 OR cardinality(ss) = 2", "xs[cardinality(xs)] = 1",
		"cardinality(cardinality(xs)) = 1",
	}},
	"sql-function-argument": {buildFunctionScope, []string{
		"\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS BIGINT)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS DOUBLE)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(f, CAST(NULL AS DOUBLE)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(big, CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(name, CAST(NULL AS INTEGER)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS STRING)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(id) = 1", "\"$SQL_FUNCTION_ARGUMENT\"() = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(id, id, id) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(id, id) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(nosuch, CAST(NULL AS INTEGER)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(id, nosuch) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(?, CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(?, ?) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(NULL, CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(xs, CAST(NULL AS INTEGER ARRAY)) = xs",
		"\"$SQL_FUNCTION_ARGUMENT\"(xs, CAST(NULL AS BIGINT ARRAY)) = xs", "\"$SQL_FUNCTION_ARGUMENT\"(1.5, CAST(NULL AS INTEGER)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"((id), CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(id, (CAST(NULL AS INTEGER))) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(a => id, b => CAST(NULL AS INTEGER)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(a => id, a => CAST(NULL AS INTEGER)) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(id = 1, CAST(NULL AS BOOLEAN))", "\"$SQL_FUNCTION_ARGUMENT\"(active, CAST(NULL AS BOOLEAN))",
		"abs(\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS BIGINT))) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS BIGINT)) + 1 = 2",
		"\"$SQL_FUNCTION_ARGUMENT\"(rec, CAST(NULL AS STRING)) = 1", "\"$SQL_FUNCTION_ARGUMENT\"(u, CAST(NULL AS UUID)) = u",
		"\"$SQL_FUNCTION_ARGUMENT\"(v, CAST(NULL AS VECTOR(3, FLOAT))) = v", "\"$SQL_FUNCTION_ARGUMENT\"(v, CAST(NULL AS VECTOR(3, DOUBLE))) = v",
	}},
	"text-search": {buildFunctionScope, []string{
		"text_contains_all(name, 'a b')", "TEXT_CONTAINS_ALL(name, 'a b')", "Text_Contains_Any(name, 'a')", "text_contains_phrase(name, 'a b')",
		"text_contains_prefix(name, 'a')", "text_contains_all_prefixes(name, 'a b')", "text_contains_any_prefix(name, 'a')",
		"text_contains_all_within(name, 'a b', 2)", "text_contains_all_within(name, 'a b', 2, 'default')", "text_contains_all(name, 'a', 'default')",
		"text_contains_all(name, 'a', '')", "text_contains_all(name, 'a', 'nosuch')", "text_contains_all(name, 'a', name)", "text_contains_all(name, 'a', 1)",
		"text_contains_all(name, 'a', ?)", "text_contains_all(name, 'a', NULL)", "text_contains_all(name, 'a', 'default', 'x')", "text_contains_all(name)",
		"text_contains_all()", "text_contains_all_within(name, 'a')", "text_contains_all_within(name, 'a', 2, 'default', 'x')",
		"text_contains_all_within(name, 'a', 0)", "text_contains_all_within(name, 'a', -1)", "text_contains_all_within(name, 'a', 2147483648)",
		"text_contains_all_within(name, 'a', 1.5)", "text_contains_all_within(name, 'a', 'x')", "text_contains_all_within(name, 'a', id)",
		"text_contains_all_within(name, 'a', ?)", "text_contains_all_within(name, 'a', 2L)", "text_contains_all_within(name, 'a', NULL)",
		"text_contains_all_within(name, 'a', 2, name)", "text_contains_all_within(name, 'a', 3000000000)", "text_contains_all_within(name, 'a', 9223372036854775807)",
		"text_contains_all(id, 'a')", "text_contains_all(name, id)", "text_contains_all(name, 1)", "text_contains_all(NULL, NULL)", "text_contains_all(nosuch, 'a')",
		"text_contains_all(name, nosuch)", "text_contains_all(xs, 'a')", "text_contains_all(rec, 'a')", "text_contains_all(?, ?)", "text_contains_all(name, ?)",
		"text_contains_all((name), 'a')", "text_contains_all(name, ('a'))", "text_contains_all(a => name, b => 'a')", "text_contains_all(a => name, a => 'a')",
		"text_contains_all(a => name, b => 'a', c => 'default')", "text_contains_all_within(a => name, b => 'a', c => 2)", "text_nosuch(name, 'a')",
		"text_contains_all(name, 'a') AND id = 1", "id = 1 AND text_contains_all(name, 'a')", "NOT text_contains_all(name, 'a')",
		"text_contains_all(name, 'a') OR text_contains_any(name, 'b')", "text_contains_all(name, 'a') = TRUE", "(text_contains_all(name, 'a'))",
		"text_contains_all(upper(name), 'a')", "text_contains_all(name, upper('a'))", "text_contains_all(name, 'a') IS NULL", "text_contains_all(name, 'a') IN (TRUE)",
		"abs(text_contains_all(name, 'a'))", "text_contains_all(name, 'a') + 1 = 2", "text_contains_all(text_contains_all(name, 'a'), 'b')",
		"coalesce(text_contains_all(name, 'a'), TRUE)", "text_contains_all(name, 'a')  AND nosuch = 1", "text_contains_all(name, 'a', 'default') AND text_contains_all_within(name, 'b', 3, '')",
	}},
	"vector-distance": {buildFunctionScope, []string{
		"euclidean_distance(v, v) = 1", "EUCLIDEAN_DISTANCE(v, v) = 1", "euclidean_square_distance(v, v) = 1", "cosine_distance(v, v) = 1", "dot_product_distance(v, v) = 1",
		"euclidean_distance(v, v) < 1", "euclidean_distance(v, v) < euclidean_distance(v, v)", "euclidean_distance(v) = 1", "euclidean_distance() = 1",
		"euclidean_distance(v, v, v) = 1", "euclidean_distance(id, id) = 1", "euclidean_distance(name, v) = 1", "euclidean_distance(v, name) = 1",
		"euclidean_distance(xs, xs) = 1", "euclidean_distance(rec, rec) = 1", "euclidean_distance(nosuch, v) = 1", "euclidean_distance(v, nosuch) = 1",
		"euclidean_distance(nosuch, nosuch2) = 1", "euclidean_distance(?, ?) = 1", "euclidean_distance(v, ?) = ?", "euclidean_distance(NULL, NULL) = 1",
		"euclidean_distance(v, NULL) = 1", "euclidean_distance(v, [1.0, 2.0, 3.0]) = 1", "euclidean_distance([1.0, 2.0], [3.0, 4.0]) = 1",
		"euclidean_distance(v, cast([1.0, 2.0, 3.0] AS VECTOR(3, FLOAT))) = 1", "euclidean_distance(v, cast(NULL AS VECTOR(2, HALF))) = 1",
		"cosine_distance(v, v) = d", "dot_product_distance(v, v) IS NULL", "dot_product_distance(v, v) IN (1.0, 2.0)", "cosine_distance(v, v) BETWEEN 0 AND 1",
		"abs(euclidean_distance(v, v)) = 1", "euclidean_distance(v, v) + 1 = 2", "cast(euclidean_distance(v, v) AS STRING) = '1'", "coalesce(euclidean_distance(v, v), 1) = 1",
		"[euclidean_distance(v, v)] = xs", "(euclidean_distance(v, v), 1) = (1, 1)", "euclidean_distance(v, v)", "NOT euclidean_distance(v, v)",
		"euclidean_distance((v), (v)) = 1", "euclidean_distance(v, v = v) = 1", "euclidean_distance(v, v) = 1 AND cosine_distance(v, v) = 2",
		"euclidean_distance(v, v) = ? AND euclidean_distance(?, ?) = ?",
	}},
	"window": {buildFunctionScope, goldenWindowSnippets()},
	"macro": {buildMacroScope, []string{
		"add2(1, 2) = 3", "ADD2(id, 2) = 3", "Add2(id, id) = 3", "add2(id) = 11", "add2(x => id) = 1", "add2(X => id, y => 1) = 1", "add2(y => 1, x => id) = 1",
		"add2(y => 1) = 1", "add2(x => 1, x => 2) = 1", "add2(x => 1, X => 2, y => 3, Y => 4) = 1", "add2(z => 1) = 1", "add2(x => 1, z => 2) = 1",
		"add2() = 1", "add2(1, 2, 3) = 1", "add2('a', 1) = 1", "add2(name, 1) = 1", "add2(1, name) = 1", "add2(nosuch, 1) = 1", "add2(1, nosuch) = 1",
		"add2((id), 1) = 1", "add2(((id)), (1)) = 1", "add2(id, ?) = ?", "add2(?, ?) = ?", "add2(1.5, 2) = 1", "add2(big, id) = 1", "add2(NULL, 1) = 1",
		"add2(rec, 1) = 1", "add2(xs, 1) = 1", "add2(id = 1, 2) = 1", "add2(add2(1, 2), 3) = 6", "add2(1, 2) = add2(3, 4)", "add2(1, 2)", "NOT add2(1, 2)",
		"add2(1, 2) IS NULL", "add2(1, 2) IN (3, 4)", "abs(add2(1, 2)) = 3", "add2(id, 1) + 1 = 2", "[add2(1, 2)] = xs", "add2(a => 1)",
		"\"lower_m\"(1, 2) = 3", "\"lower_m\"(x => 1, y => 2) = 3", "lower_m(1, 2) = 3", "\"LOWER_M\"(1, 2) = 3", "noparam(1, 2) = 3", "noparam(1) = 3",
		"noparam(x => 1, y => 2) = 3", "noparam(1, 2, 3) = 3", "broken(1) = 1", "\"BROKEN\"(1) = 1", "BROKEN(nosuch) = 1",
		"cardinality(xs) = 1", "\"cardinality\"(xs) = 1", "\"cardinality\"(xs, xs) = 1", "\"cardinality\"() = 1", "\"cardinality\"(ss) = 1", "\"cardinality\"(a => xs) = 1",
		"\"cardinality\"(X => xs) = 1", "cardinality((xs)) = 1", "id1(xs) = xs", "id1(x => xs) = xs", "id1(ss) = xs", "id1(xs) = ss", "id1([1, 2]) = xs", "id1([]) = xs",
		"id1(NULL) = xs", "id1(cast(xs AS BIGINT ARRAY)) = xs", "text_contains_all(name, 'a')", "foo(id) = 1", "\"foo\"(id) = 1", "\"upper\"(name) = 'A'",
		"\"$SQL_FUNCTION_ARGUMENT\"(id, CAST(NULL AS BIGINT)) = 1", "add2(1, 2) = 3 AND add2(nosuch, 1) = 1", "add2(?, 1) = ? AND add2(?, ?) = ?",
	}},
	"nesting": {buildFunctionScope, []string{
		"cardinality(array_agg(id)) = count(*)", "euclidean_distance(v, v) < cardinality(xs)", "text_contains_all(name, 'a') AND euclidean_distance(v, v) < 1",
		"row_number() OVER (ORDER BY euclidean_distance(v, v)) <= cardinality(xs)", "foo(cardinality(xs)) = 1", "foo(euclidean_distance(v, v)) = 1",
		"cardinality([euclidean_distance(v, v)]) = 1", "foo(row_number() OVER ()) = 1", "(cardinality(xs), euclidean_distance(v, v)) = (1, 1.5)",
		"abs(cardinality(xs)) + abs(id) = 2 OR foo(name) = 1", "foo(?) = ? AND cardinality(?) = ? AND euclidean_distance(?, ?) = ?",
	}},
}

// goldenPR7 are the macro bodies, walked over parameters and no table.
var goldenPR7 = map[string][]string{
	"plain": {
		"a + 1", "a", "(a)", "((a))", "s", "CAST(a AS STRING)", "abs(a)", "[a, b]", "(a, b)", "CASE a WHEN 1 THEN 2 END", "?", "?x", "nosuch", "a + nosuch",
		"a + s", "1", "NULL", "'x'", "a * 2 + b", "xs", "xs[0]", "(SELECT 1)", "a || b", "coalesce(a, b)", "CASE WHEN p THEN a END IS NULL",
	},
	"comparison": {
		"a > 5", "5 < a", "a = b", "a <> b", "a != b", "a <= b", "a >= b", "a < b", "a IS DISTINCT FROM b", "a IS NOT DISTINCT FROM b", "a = s", "a = 'x'",
		"(a) = b", "(a) = (b)", "a = NULL", "NULL = a", "(a = b) = p", "(a, b) = (a, b)", "a = nosuch", "nosuch = a", "a = 1.5", "a > 2.5", "c > a", "a = ?",
		"? = a", "(a = b) = (b = a)", "p = TRUE", "p = (q)", "a + 1 > b * 2", "s = s", "xs = xs", "a = (b = a)", "a = 1 = p", "(a = 1) = (b = 2) AND p",
	},
	"logical": {
		"p AND q", "p OR q", "p && q", "p || q", "p XOR q", "a = 1 AND b = 2 AND c = 3", "a = 1 OR b = 2 OR c = 3", "p AND a", "a AND p", "a OR b", "NOT p", "!p",
		"NOT (a < 3)", "NOT NOT p", "p OR NOT q", "(p AND q)", "((p))", "(p) AND (q)", "(p AND q) OR p", "nosuch XOR p", "p XOR nosuch", "a XOR b", "NOT a",
		"NOT nosuch", "nosuch AND p", "p AND nosuch", "NOT (p)", "NOT (a)", "p AND (a)", "(p) AND (b)", "NOT ?", "? AND p", "p AND ?", "NOT (a, b)",
		"p AND q XOR p", "p XOR q AND p", "a = 1 AND p IS NULL", "NOT p IS NULL", "NOT a IS NULL", "NOT (a IS NULL)", "NOT a = 1", "NOT s LIKE 'a'",
		"NOT a IN (1, 2)", "NOT a BETWEEN 1 AND 2", "NOT CASE WHEN p THEN q END", "NOT EXISTS (SELECT 1)",
	},
	"exists": {
		"EXISTS (SELECT 1)", "NOT EXISTS (SELECT 1)", "(EXISTS (SELECT 1))", "p AND EXISTS (SELECT 1)", "EXISTS (SELECT 1) AND p", "EXISTS (SELECT 1) OR nosuch",
		"nosuch OR EXISTS (SELECT 1)", "EXISTS (SELECT 1) XOR p", "CASE WHEN EXISTS (SELECT 1) THEN 1 END", "a IN (EXISTS (SELECT 1))", "(EXISTS (SELECT 1)) IS NULL",
	},
	"is": {
		"a IS NULL", "a IS NOT NULL", "a IS TRUE", "p IS TRUE", "p IS NOT TRUE", "p IS FALSE", "p IS NOT FALSE", "(a) IS NULL", "(a, b) IS NULL", "nosuch IS NULL",
		"(a = b) IS NULL", "(p AND q) IS NULL", "a + 1 IS NULL", "a IS NOT FALSE", "s IS NOT NULL", "xs IS NULL", "? IS NULL", "(p) IS TRUE", "((p)) IS NOT FALSE",
		"(p XOR q) IS NULL", "(a = 1) IS TRUE", "NOT p IS TRUE", "a = 1 IS NULL", "(CASE WHEN p THEN q END) IS NULL", "(a IN (1)) IS NULL", "nosuch IS TRUE",
	},
	"in": {
		"a IN (1, 2)", "a NOT IN (b, 2)", "a IN (1)", "a IN ((1))", "a IN (NULL)", "a IN (1, NULL)", "a IN (NULL, nosuch)", "a IN (nosuch)", "a IN (1, 'x')",
		"s IN ('a', 'b')", "a IN xs", "a NOT IN xs", "a IN b", "a IN nosuch", "a IN (SELECT 1)", "a IN ?", "a IN (?, ?)", "a IN (a = 1)", "a IN (p AND q)",
		"a IN (CASE WHEN p THEN 1 END)", "(a) IN (1)", "nosuch IN (1)", "a IN (1.5, 2)", "a IN ((1, 2))", "a IN (a, b, c)", "a IN (b + 1, 2)", "a IN ((b))",
		"a IN (nosuch, NULL)", "s IN xs", "(a, b) IN (1)", "a IN (1, 2) AND p", "a IN (1, (NULL))", "a IN (CAST(NULL AS BIGINT))", "a IN (a IN (1))",
		"p IN (TRUE, FALSE)", "p IN (a = 1)", "a IN (-1, -2)", "a NOT IN (SELECT 1)", "a IN (b = 1, c)",
	},
	"like": {
		"s LIKE 'a%'", "s NOT LIKE 'a%'", "s LIKE 'a!%' ESCAPE '!'", "s LIKE 'a' ESCAPE 'ab'", "s LIKE 'a' ESCAPE ''", "a LIKE 'x'", "s LIKE 5", "s LIKE NULL",
		"nosuch LIKE 'a'", "(s) LIKE 'a'", "s LIKE 'it''s'", "s LIKE 'a' 'b'", "s NOT LIKE 'a' ESCAPE '!'", "(s, s) LIKE 'a'", "s LIKE 'a' ESCAPE '\\'",
		"s LIKE 'a_' ESCAPE '_'", "xs LIKE 'a'", "(s) NOT LIKE 'a%' ESCAPE '#'", "p LIKE 'a'", "? LIKE 'a'", "s LIKE x'AB'", "s LIKE N'abc'",
	},
	"between": {
		"a BETWEEN 1 AND 5", "a NOT BETWEEN 1 AND 5", "a BETWEEN b AND 5", "a BETWEEN 1 AND nosuch", "a BETWEEN 'x' AND 'y'", "s BETWEEN 1 AND 2", "(a) BETWEEN (1) AND (2)",
		"a BETWEEN a + 1 AND b * 2", "a BETWEEN (a = 1) AND 2", "nosuch BETWEEN 1 AND 2", "a BETWEEN 1.5 AND 2.5", "a NOT BETWEEN b AND c", "c BETWEEN a AND b",
		"a BETWEEN ? AND ?", "a BETWEEN 1 AND 2 AND p", "(a, b) BETWEEN 1 AND 2", "a BETWEEN (b) AND ((c))", "a BETWEEN (1, 2) AND 3", "a BETWEEN nosuch AND 1",
		"a BETWEEN 1 AND (b = 1)", "a BETWEEN NULL AND 1", "p BETWEEN TRUE AND FALSE", "a NOT BETWEEN (SELECT 1) AND 2",
	},
	"case": {
		"CASE WHEN a > 1 THEN 'x' ELSE 'y' END", "CASE WHEN p THEN a END", "CASE WHEN p THEN a WHEN q THEN b ELSE 5 END", "CASE WHEN a THEN 1 END", "CASE WHEN nosuch THEN 1 END",
		"CASE WHEN p THEN 1 ELSE 'x' END", "CASE WHEN p THEN (a) END", "CASE WHEN (p) THEN 1 END", "CASE WHEN p THEN nosuch END", "CASE WHEN p THEN 1 ELSE nosuch END",
		"CASE WHEN p AND q THEN a = 1 END", "CASE WHEN p THEN NULL END", "CASE WHEN p THEN 1 WHEN q THEN 2.5 END", "CASE WHEN a = 1 THEN s ELSE 'z' END", "CASE WHEN ? THEN 1 END",
		"CASE WHEN p THEN ? ELSE ? END", "CASE WHEN a IS NULL THEN 1 ELSE 2 END", "CASE WHEN a IN (1, 2) THEN 1 END", "CASE WHEN p THEN (a, b) END",
		"CASE WHEN p THEN 1 ELSE NULL END", "CASE WHEN (a, b) THEN 1 END", "CASE WHEN NOT p THEN 1 END", "CASE WHEN p THEN p END", "CASE WHEN p THEN a = 1 ELSE b = 2 END",
		"CASE WHEN p THEN CASE WHEN q THEN 1 END END", "CASE WHEN CASE WHEN p THEN q END THEN 1 END", "CASE WHEN p THEN 1 END = 1", "CASE WHEN p THEN 1 END IS NULL",
		"CASE WHEN s LIKE 'a' THEN 1 END", "CASE WHEN a BETWEEN 1 AND 2 THEN 1 ELSE 0 END", "CASE WHEN nosuch THEN nosuch2 ELSE nosuch3 END",
	},
	"paren": {
		"(a > 1)", "((a > 1))", "(a > 1) AND (b < 2)", "(a IS NULL)", "(CASE WHEN p THEN 1 END)", "(a + 1) > 2", "(a) > 2", "((a > 1) AND p)", "(a BETWEEN 1 AND 2)",
		"(s LIKE 'a')", "(a IN (1))", "(NOT p)", "((NOT p) OR q)", "(a > 1) = (b > 2)", "((a))  > 1", "(nosuch > 1)", "(a > nosuch)", "(a > 1, b)",
		"(a > 1) IS NULL", "((p)) AND q", "(a, (b > 1))", "NOT ((a > 1))", "((CASE WHEN p THEN q END))", "(((EXISTS (SELECT 1))))", "(p XOR q)", "(a IN xs)",
	},
}

// goldenGuardSQL are statements for the statement guards.
var goldenGuardSQL = []string{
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

func goldenWindowSnippets() []string {
	const dist = "euclidean_distance(v, v)"
	over := func(spec string) string { return "row_number() OVER (" + spec + ") <= 1" }
	out := []string{
		over(""), over("ORDER BY " + dist), over("PARTITION BY id ORDER BY " + dist), over("PARTITION BY id, name ORDER BY " + dist),
		over("PARTITION BY u.id ORDER BY " + dist), over("PARTITION BY nosuch ORDER BY " + dist), over("PARTITION BY rec.a ORDER BY " + dist),
		over("PARTITION BY \"id\" ORDER BY " + dist), over("PARTITION BY \"ID\""), over("PARTITION BY a.b.c"), over("PARTITION BY id, nosuch, nosuch2"),
		over("PARTITION BY id"), over("ORDER BY id"), over("ORDER BY id ASC"), over("ORDER BY id DESC"), over("ORDER BY id NULLS LAST"), over("ORDER BY id NULLS FIRST"),
		over("ORDER BY id ASC NULLS FIRST"), over("ORDER BY id ASC NULLS LAST"), over("ORDER BY id DESC NULLS FIRST"), over("ORDER BY id DESC NULLS LAST"),
		over("ORDER BY id, name"), over("ORDER BY id DESC, name"), over("ORDER BY id, name DESC"), over("ORDER BY id DESC, nosuch"), over("ORDER BY nosuch DESC"),
		over("ORDER BY nosuch"), over("ORDER BY id = 1"), over("ORDER BY (id)"), over("ORDER BY ?"), over("ORDER BY ?, ?"), over("PARTITION BY nosuch ORDER BY ?"),
		over("PARTITION BY id ORDER BY ?, " + dist), over("ORDER BY " + dist + " OPTIONS ef_search = 50"), over("ORDER BY " + dist + " ASC OPTIONS ef_search = 50"),
		over("PARTITION BY id ORDER BY " + dist + " OPTIONS ef_search = 50"), over("OPTIONS ef_search = 50"), over("OPTIONS ef_search = 50, ef_search = 60"),
		over("OPTIONS ef_search = 3000000000"), over("OPTIONS ef_search = 2147483648"),
		over("OPTIONS ef_search = 0"), over("OPTIONS ef_search = 99999999999999999999"), over("OPTIONS ef_search = 5L"),
		over("ORDER BY id DESC OPTIONS ef_search = 99999999999999999999"),
		over("ORDER BY id DESC OPTIONS ef_search = 1, ef_search = 2"), over("ORDER BY id NULLS LAST OPTIONS ef_search = 1, ef_search = 2"),
		over("ORDER BY nosuch OPTIONS ef_search = 99999999999999999999"), over("PARTITION BY nosuch OPTIONS ef_search = 99999999999999999999"),
		over("ORDER BY " + dist + " OPTIONS ef_search = 1, ef_search = 99999999999999999999"),
		over("w"), over("w PARTITION BY id"), over("w ORDER BY id"), over("w PARTITION BY nosuch"), over("w ORDER BY id DESC"), over("w OPTIONS ef_search = 5"),
		"row_number() OVER w <= 1", "row_number() OVER w = 1 AND nosuch = 1", "row_number() OVER \"w\" <= 1",
		"rank() OVER (ORDER BY id) = 1", "lag(id) OVER (ORDER BY id) = 1", "lag(id, 1) OVER (ORDER BY id) = 1", "lag(id, 1, 2) OVER ()", "lead(nosuch) OVER ()",
		"first_value(id) OVER (ORDER BY id) = 1", "last_value(id) OVER (ORDER BY id) = 1", "nth_value(id, 2) OVER () = 1", "ntile(2) OVER () = 1",
		"cume_dist() OVER () = 1", "dense_rank() OVER () = 1", "percent_rank() OVER () = 1", "rank() OVER w = 1", "lag(nosuch) OVER (ORDER BY nosuch)",
		"RANK() OVER (ORDER BY id) = 1", "Row_Number() OVER (ORDER BY " + dist + ") <= 1", "ROW_NUMBER() OVER (ORDER BY " + dist + ") <= 1",
		"row_number() OVER (ORDER BY " + dist + ") = row_number() OVER (ORDER BY id)", "id = row_number() OVER ()", "row_number() OVER () + 1 = 2",
		"abs(row_number() OVER ()) = 1", "coalesce(row_number() OVER (), 1) = 1", "cast(row_number() OVER () AS STRING) = '1'", "(row_number() OVER ()) = 1",
		"[row_number() OVER ()] = xs", "row_number() OVER () IN (1, 2)", "row_number() OVER () BETWEEN 1 AND 2", "row_number() OVER () IS NULL",
		"row_number() OVER () IS NOT NULL", "NOT (row_number() OVER () = 1)", "row_number() OVER () = 1 AND id = 1", "id = 1 OR row_number() OVER () = 1",
		"row_number() OVER () = 1 AND nosuch = 1", "nosuch = 1 AND row_number() OVER () = 1", "row_number() OVER ()", "NOT row_number() OVER ()",
		"(row_number() OVER ())", "row_number() OVER () AND active", "row_number() OVER () = ?", "? = row_number() OVER ()", "row_number() OVER (ORDER BY ?) = ?",
		"row_number() OVER (ORDER BY row_number() OVER ()) = 1", "row_number() OVER (PARTITION BY id ORDER BY " + dist + ") <= 1 AND row_number() OVER () > 0",
		"row_number() OVER (ORDER BY " + dist + ") <= 1 OR row_number() OVER (ORDER BY id DESC) = 1",
		"row_number() OVER (ORDER BY euclidean_distance(v, [1.0, 2.0, 3.0])) <= 1", "row_number() OVER (ORDER BY cosine_distance(v, ?)) <= ?",
		"row_number() OVER (ORDER BY euclidean_distance(nosuch, v)) <= 1", "row_number() OVER (ORDER BY euclidean_distance(id, id)) <= 1",
		"count(*) OVER () = 1", "sum(id) OVER (PARTITION BY name) = 1", "row_number() OVER () = count(*)",
		"foo(row_number() OVER ()) = 1", "row_number() OVER (ORDER BY id) = cardinality(xs)",
	}
	return out
}

// goldenSub is an EXISTS subquery of the function scope.
const goldenSub = "EXISTS (SELECT 1 FROM users u2 WHERE u2.id = u.id)"

// goldenCases are the CASE snippets, over the function scope.
func goldenCases() []string {
	return []string{
		// searched: shapes
		"CASE WHEN active THEN 1 ELSE 2 END = 1", "CASE WHEN active THEN 1 END = 1", "CASE WHEN id = 1 THEN 'a' WHEN id = 2 THEN 'b' ELSE 'c' END = name",
		"CASE WHEN id = 1 AND active THEN 1 ELSE 0 END = 1", "CASE WHEN id = 1 OR NOT active THEN 1 ELSE 0 END = 1", "CASE WHEN active XOR (id = 2) THEN 1 END = 1",
		// a parenthesised compound condition is a grouping, not a record
		"CASE WHEN (id = 1 AND active) THEN 1 ELSE 0 END = 1", "CASE WHEN (id = 1) THEN 1 END = 1", "CASE WHEN (active) THEN 1 END = 1", "CASE WHEN ((active)) THEN 1 END = 1",
		"CASE WHEN (NOT active) THEN 1 END = 1", "CASE WHEN NOT (active) THEN 1 END = 1",
		// a comparison is a legal consequent
		"CASE WHEN active THEN id > 3 ELSE FALSE END", "CASE WHEN active THEN id > 3 ELSE id < 1 END = TRUE", "CASE WHEN active THEN (id > 3) END",
		// a one-field record flattens in an arm, a longer one does not
		"CASE WHEN active THEN (5) ELSE 6 END = 5", "CASE WHEN active THEN (5) ELSE (6) END = 5", "CASE WHEN active THEN 5 ELSE (6) END = 5",
		"CASE WHEN active THEN (5, 6) ELSE (7, 8) END = (5, 6)", "CASE WHEN active THEN (id) END = 1", "CASE WHEN active THEN ((id)) ELSE ((1)) END = 1",
		"CASE WHEN active THEN [(id)] END = [(id)]",
		// the condition must be a boolean: an answer, not a decline
		"CASE WHEN 1 THEN 'p' ELSE 'q' END = 'p'", "CASE WHEN id THEN 1 END = 1", "CASE WHEN name THEN 1 END = 1", "CASE WHEN 'x' THEN 1 END = 1",
		"CASE WHEN id + 1 THEN 1 END = 1", "CASE WHEN 1.5 THEN 1 END = 1", "CASE WHEN NULL THEN 1 ELSE 2 END = 2", "CASE WHEN TRUE THEN 1 END = 1",
		"CASE WHEN active THEN 1 WHEN 2 THEN 2 END = 1", "CASE WHEN CAST(NULL AS BOOLEAN) THEN 1 ELSE 2 END = 2", "CASE WHEN CAST(id AS STRING) THEN 1 END = 1",
		// errors, and which comes first
		"CASE WHEN nosuch THEN 1 END = 1", "CASE WHEN active THEN nosuch END = 1", "CASE WHEN active THEN 1 ELSE nosuch END = 1", "CASE WHEN nosuch THEN nosuch2 ELSE nosuch3 END = 1",
		"CASE WHEN active THEN nosuch WHEN nosuch2 THEN 1 END = 1", "CASE WHEN id = nosuch THEN 1 END = 1", "CASE WHEN nosuch = 1 AND active THEN 1 END = 1",
		"CASE WHEN active THEN 1 END = nosuch",
		// parameters, in source order, and walked twice when the condition falls back
		"CASE WHEN ? THEN ? ELSE ? END = ?", "CASE WHEN id = ? THEN ? WHEN id = ? THEN ? ELSE ? END = ?", "CASE WHEN ? AND nosuch THEN ? END = ?",
		"CASE WHEN (? = id) AND (? = id) THEN ? END = ?", "CASE WHEN active THEN ?foo ELSE ?bar END = ?foo", "CASE WHEN ? THEN 1 END = ?",
		// mixed types
		"CASE WHEN active THEN 1 ELSE 'a' END = 1", "CASE WHEN active THEN 1 WHEN (id = 2) THEN 2.5 ELSE 3 END = 1", "CASE WHEN active THEN 1 WHEN (id = 2) THEN 2L ELSE 3 END = 1",
		"CASE WHEN active THEN NULL ELSE 1 END IS NULL", "CASE WHEN active THEN NULL END IS NULL", "CASE WHEN active THEN TRUE ELSE 1 END", "CASE WHEN active THEN [1] ELSE [2, 3] END = [1]",
		"CASE WHEN active THEN id ELSE name END = 1", "CASE WHEN active THEN 1.5 ELSE 1 END = 1", "CASE WHEN active THEN f ELSE big END = 1", "CASE WHEN active THEN 'a' ELSE NULL END = 'a'",
		"CASE WHEN active THEN NULL ELSE NULL END IS NULL", "CASE WHEN active THEN [1] ELSE [1.5] END = [1]", "CASE WHEN active THEN (1, 2) ELSE (1, 'a') END = (1, 2)",
		"CASE WHEN active THEN dt ELSE ts END = ts", "CASE WHEN active THEN ts ELSE dt END = ts", "CASE WHEN active THEN dt ELSE dt END = dt", "CASE WHEN active THEN dt ELSE 'x' END = dt",
		"CASE WHEN active THEN dt WHEN (id = 2) THEN ts ELSE dt END = ts",
		// nesting
		"CASE WHEN CASE WHEN active THEN TRUE ELSE FALSE END THEN 1 ELSE 2 END = 1", "CASE WHEN active THEN CASE WHEN (id = 2) THEN 1 ELSE 2 END ELSE 3 END = 1",
		"CASE WHEN active THEN 1 END = CASE WHEN (id = 2) THEN 1 END", "CASE WHEN CASE id WHEN 1 THEN TRUE END THEN 1 END = 1", "CASE id WHEN CASE WHEN active THEN 1 END THEN 1 END = 1",
		// as a predicate, and in each operand position
		"CASE WHEN active THEN TRUE ELSE FALSE END", "NOT CASE WHEN active THEN TRUE END", "CASE WHEN active THEN TRUE END AND (id = 2)", "(CASE WHEN active THEN TRUE END)",
		"(id = 2) OR CASE WHEN active THEN TRUE END", "CASE WHEN active THEN 1 END", "NOT CASE WHEN active THEN 1 END", "(CASE WHEN active THEN 1 END)", "[CASE WHEN active THEN TRUE END]",
		"id IN (CASE WHEN active THEN 1 END, 2)", "CASE WHEN active THEN 1 END IN (1, 2)", "CASE WHEN active THEN 1 END BETWEEN 0 AND 2", "id BETWEEN CASE WHEN active THEN 1 END AND 2",
		"CASE WHEN active THEN 1 END IS NULL", "CASE WHEN active THEN TRUE END IS TRUE", "CASE WHEN active THEN 1 END + 1 = 2", "CASE WHEN active THEN name END LIKE 'a'",
		"[CASE WHEN active THEN 1 END] = [1]", "[1, 2][CASE WHEN active THEN 1 END] = 1", "abs(CASE WHEN active THEN 1 END) = 1", "coalesce(CASE WHEN active THEN 1 END, 2) = 1",
		"CAST(CASE WHEN active THEN 1 END AS STRING) = '1'", "(CASE WHEN active THEN 1 END, 2) = (1, 2)", "id = 1 AND CASE WHEN active THEN TRUE END",
		// simple form
		"CASE id WHEN 1 THEN 'a' WHEN 2 THEN 'b' ELSE 'c' END = name", "CASE id WHEN 1 THEN 'a' END = name", "CASE (id) WHEN (1) THEN (5) ELSE (6) END = 5",
		"CASE id WHEN 'x' THEN 1 END = 1", "CASE nosuch WHEN 1 THEN 1 END = 1", "CASE id WHEN nosuch THEN 1 END = 1", "CASE id WHEN 1 THEN nosuch END = 1",
		"CASE id WHEN 1 THEN 2 ELSE nosuch END = 1", "CASE id WHEN 1 THEN id > 3 ELSE FALSE END", "CASE ? WHEN ? THEN ? ELSE ? END = ?", "CASE id WHEN ? THEN ? WHEN ? THEN ? END = ?",
		"CASE active WHEN TRUE THEN 1 ELSE 2 END = 1", "CASE id WHEN id > 1 THEN 1 END = 1", "CASE id > 1 WHEN TRUE THEN 1 END = 1", "CASE NULL WHEN NULL THEN 1 ELSE 2 END = 2",
		"CASE id WHEN 1 THEN (5, 6) ELSE (7, 8) END = (5, 6)", "CASE id WHEN 1 THEN 1 ELSE 'a' END = 1", "CASE id WHEN 1 THEN (id) ELSE 2 END = 1", "CASE (id, 1) WHEN (1, 1) THEN 1 END = 1",
		"CASE id WHEN 1 THEN dt ELSE ts END = ts", "CASE dt WHEN ts THEN 1 END = 1", "CASE name WHEN 'a' THEN 1 WHEN 2 THEN 2 END = 1", "CASE [id] WHEN [1] THEN 1 END = 1",
		"CASE id WHEN 1 THEN 1 END", "CASE id WHEN 1 THEN TRUE END", "NOT CASE id WHEN 1 THEN TRUE END", "CASE active WHEN TRUE THEN TRUE END AND (id = 2)",
	}
}

// goldenSubqueryWhere are the WHERE snippets with subqueries.
func goldenSubqueryWhere() []string {
	const sub = goldenSub
	return []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "NOT NOT " + sub, "((" + sub + "))", "NOT ((" + sub + "))", "NOT NOT NOT " + sub,
		"active AND " + sub, sub + " OR active", sub + " AND " + sub, "NOT " + sub + " AND NOT " + sub, sub + " XOR active", "(active AND " + sub + ") OR (id = 2)",
		"nosuch AND " + sub, sub + " AND nosuch", "id = ? AND " + sub + " AND id = ?",
		// buried in a scalar position
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1", "(" + sub + ") = TRUE", "(" + sub + ") IS NULL", "(" + sub + ") IS NOT TRUE", "NOT (" + sub + ") IS NULL",
		"CASE " + sub + " WHEN TRUE THEN 1 END = 1", "CASE WHEN active THEN " + sub + " END", "[" + sub + "]", "(" + sub + ", 1) = (TRUE, 1)", "coalesce(" + sub + ", TRUE)",
		"id IN (1, " + sub + ")", "(" + sub + ") IN (TRUE)", "(" + sub + ") BETWEEN FALSE AND TRUE", "abs(" + sub + ")",
		// scalar subqueries
		"id = (SELECT 1)", "(SELECT 1) = id", "(SELECT MAX(id) FROM users) > 5", "(SELECT 1) + 1 = 2", "abs((SELECT 1)) = 1", "(SELECT 1)", "((SELECT 1))",
		"NOT (SELECT 1)", "(SELECT 1) AND active", "id = (SELECT 1) AND id = (SELECT 2)", "id = (SELECT 1) OR " + sub, "id IN (1, (SELECT 1))", "(SELECT 1) IN (1, 2)",
		"[(SELECT 1)] = [1]", "(SELECT 1, 2) = (1, 2)", "coalesce((SELECT 1), 2) = 1", "CASE WHEN (SELECT 1) THEN 1 END = 1", "CASE WHEN id = (SELECT 1) THEN 1 END = 1",
		"CASE WHEN id = 1 THEN (SELECT 1) ELSE (SELECT 2) END = 1", "(SELECT 1) IS NULL", "(SELECT 1) BETWEEN 0 AND 2", "(SELECT (SELECT 1)) = 1", "(SELECT 1 FROM users u3 WHERE " + sub + ") = 1",
		"id = (SELECT 1 FROM users u3 WHERE u3.id IN (SELECT 1)) AND " + sub, "nosuch = (SELECT 1)", "(SELECT 1) = nosuch", "id = ? AND id = (SELECT ?)",
		// IN over a subquery is not walked here: the planner handles it, as the ANTLR walker declines it
		"id IN (SELECT id FROM users)", "id NOT IN (SELECT 1)", "nosuch IN (SELECT 1)", "id IN (SELECT 1) AND " + sub, sub + " AND id IN (SELECT 1)",
		"(id, name) IN (SELECT id, name FROM users)",
		// the condition of a CASE is walked twice when the predicate walk declines
		"CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", "CASE WHEN nosuch AND " + sub + " THEN 1 END = 1", "CASE WHEN (SELECT 1) = id AND nosuch THEN 1 END = 1",
		"CASE WHEN ? AND " + sub + " AND nosuch THEN 1 END = ?", "CASE WHEN " + sub + " THEN " + sub + " ELSE " + sub + " END", "CASE WHEN " + sub + " THEN (SELECT 1) END = 1",
		"CASE WHEN id = (SELECT 1) AND " + sub + " THEN 1 END = 1", "CASE WHEN 1 AND " + sub + " THEN 1 END = 1",
	}
}

// goldenSubqueryItems are the select-item snippets with subqueries.
func goldenSubqueryItems() []string {
	const sub = goldenSub
	return []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "((" + sub + "))", "NOT ((" + sub + "))", "(((" + sub + ")))",
		"NOT NOT " + sub, "active AND " + sub, sub + " AND active", "CASE WHEN " + sub + " THEN 1 ELSE 0 END", "(" + sub + ") = TRUE", "(" + sub + ") IS NULL",
		"coalesce(" + sub + ", TRUE)", "[" + sub + "]", "(" + sub + ", 1)", "CASE WHEN active THEN " + sub + " END", "nosuch AND " + sub, "(" + sub + " AND active)",
		"id IN (1, " + sub + ")", "(" + sub + ") IN (TRUE)", "id IN (SELECT id FROM users)", "(SELECT 1)", "(SELECT 1) + 1", "id = (SELECT 1)",
		"(SELECT MAX(id) FROM users) > 5", "CASE WHEN id = (SELECT 1) THEN 1 END", "(SELECT 1) IN (1, 2)", "((SELECT 1))", "(SELECT (SELECT 1))",
		"id = (SELECT 1) AND " + sub, "(SELECT 1 FROM users u3 WHERE " + sub + ")", "(SELECT 1 FROM users u3 WHERE " + sub + ") = 1", "(SELECT 1 FROM users u3 WHERE u3.id IN (SELECT 1)) = 1",
		"ABS((SELECT 1))", "CASE (SELECT 1) WHEN 1 THEN 2 END", "CASE WHEN active THEN (SELECT 1) ELSE 2 END",
	}
}

// goldenNestedExists are the select items whose nested EXISTS a projection
// rejects, and those it does not.
func goldenNestedExists() []string {
	const sub = goldenSub
	var out []string
	for _, c := range []struct {
		item   string
		nested bool
	}{
		{sub, false},
		{"NOT " + sub, false},
		{"(" + sub + ")", false},
		{"NOT (" + sub + ")", false},
		{"((" + sub + "))", false},
		{"NOT ((" + sub + "))", false},
		{"NOT NOT " + sub, true},
		{sub + " AND active", true},
		{"active AND " + sub, true},
		{"CASE WHEN " + sub + " THEN 1 ELSE 0 END", true},
		{"(" + sub + ") = TRUE", true},
		{"(" + sub + ") IS NULL", true},
		{"coalesce(" + sub + ", TRUE)", true},
		{"nosuch AND " + sub, true},
		{sub + " AND nosuch", true},
		{"nosuch = 1 AND " + sub, true},
		{"CASE WHEN nosuch THEN " + sub + " END", true},
		// below a scalar subquery or an IN the EXISTS is another query's, and the IN list is no query level at all
		{"(SELECT 1 FROM users u3 WHERE " + sub + ") = 1", false},
		{"id IN (1, " + sub + ")", false},
		{"id IN (SELECT 1 FROM users u3 WHERE " + sub + ")", false},
	} {
		out = append(out, c.item)
	}
	return out
}

// goldenWindowedItems are the windowed expressions walked as a WHERE clause and
// as a select item.
func goldenWindowedItems() []string {
	const dist = "euclidean_distance(v, v)"
	return []string{
		"row_number() OVER (ORDER BY " + dist + ") <= 1",
		"row_number() OVER (PARTITION BY id ORDER BY " + dist + ") <= 1 AND id = 1",
		"id = 1 AND row_number() OVER (ORDER BY " + dist + ") <= 1",
		"NOT (row_number() OVER () = 1)", "(row_number() OVER ()) = 1", "row_number() OVER () IN (1, 2)", "row_number() OVER () BETWEEN 1 AND 2",
		"row_number() OVER () IS NULL", "[row_number() OVER ()] = xs", "abs(row_number() OVER ()) = 1", "id = 1 OR active",
		"row_number() OVER (ORDER BY id DESC) <= 1", "row_number() OVER (ORDER BY nosuch) <= 1", "id = 1 AND nosuch = 1 AND row_number() OVER () = 1",
	}
}

// goldenGuardStatements are statements for the EXISTS guards: each shape of the
// boundary, the position and the statement walks, and the quirks of the guards.
func goldenGuardStatements() []string {
	const sub = "EXISTS (SELECT 1 FROM t2 WHERE t2.fk = t1.id)"
	where := []string{
		sub, "NOT " + sub, "(" + sub + ")", "NOT (" + sub + ")", "((" + sub + "))", "NOT ((" + sub + "))", "NOT NOT " + sub, sub + " AND id > 1", "id > 1 AND NOT " + sub,
		sub + " OR id > 1", sub + " XOR id > 1", "id > 1", "id > 1 AND col1 < 5", "CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1", "(" + sub + ") = true",
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END + 1 > 1", "id > 0 AND (CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1)", sub + " IS NULL", "(" + sub + ") IS NOT NULL",
		"(" + sub + ", 1) = (true, 1)", "[" + sub + "]", "abs(" + sub + ")", "coalesce(" + sub + ", true)", sub + " BETWEEN false AND true", "id BETWEEN 1 AND CASE WHEN " + sub + " THEN 2 END",
		// the nested scopes
		"(SELECT MAX(id) FROM t2 WHERE " + sub + ") > 5", "(SELECT MAX(id) FROM t2 WHERE CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1) > 5", "id IN (SELECT id FROM t2 WHERE " + sub + ")",
		"CASE WHEN " + sub + " THEN 1 ELSE 0 END = 1 AND (SELECT MAX(id) FROM t2 WHERE " + sub + ") > 5", "(" + sub + ") AND (SELECT 1) > 0",
		// an IN is a boundary in every form: the list is not part of the query level
		"id IN (1, " + sub + ")", "id IN (1, 2)", "id NOT IN (CASE WHEN " + sub + " THEN 1 END, 2)", sub + " IN (true)", "(" + sub + ") IN (true, false)",
		"id IN (SELECT 1) AND " + sub, "id IN ?", "id IN xs", "id IN (?, ?)", "(" + sub + " AND id > 1) IN (true)", "id IN ((SELECT 1), 2)",
		"id IN (1, 2) AND (SELECT 1) > 0", "(SELECT id FROM t2 WHERE id IN (1, " + sub + ")) = 1", "id IN ((" + sub + "))",
		"id IN (SELECT id FROM t2) AND id IN (1, " + sub + ")", "CASE WHEN id IN (1, " + sub + ") THEN 1 END = 1",
		// scalar subqueries
		"id = (SELECT 1)", "(SELECT 1) = id", "(SELECT " + sub + ")", "(SELECT 1) AND " + sub, "((SELECT 1))", "NOT (SELECT 1)", "(SELECT 1) + 1 > 0", "abs((SELECT 1)) > 0",
		"CASE WHEN id > 1 THEN (SELECT 1) END = 1", "[(SELECT 1)] = [1]",
		// the subquery of an EXISTS is its own, and contains more
		"EXISTS (SELECT 1 FROM t2 WHERE id IN (SELECT 1))", "EXISTS (SELECT 1 FROM t2 WHERE (SELECT 1) > 0)", "EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN " + sub + " THEN 1 END = 1)",
		"NOT EXISTS (SELECT 1 FROM t2 WHERE id IN (1, 2))", "EXISTS (SELECT 1 FROM (SELECT 1) x)", "EXISTS (SELECT 1 FROM t2 WHERE " + sub + ")",
	}
	var out []string
	for _, w := range where {
		out = append(out, "SELECT id FROM t1 WHERE "+w)
		out = append(out, "SELECT "+w+" FROM t1")
		out = append(out, "SELECT id FROM t1 GROUP BY "+w)
		out = append(out, "SELECT id FROM t1 JOIN t2 ON "+w)
		out = append(out, "SELECT id FROM t1 HAVING "+w)
		out = append(out, "SELECT id FROM t1 ORDER BY "+w)
		out = append(out, "DELETE FROM t1 WHERE "+w)
		out = append(out, "UPDATE t1 SET id = 1 WHERE "+w)
		out = append(out, "INSERT INTO t1 SELECT * FROM t2 WHERE "+w)
	}
	return append(out,
		"INSERT INTO t1 SELECT * FROM t2", "INSERT INTO t1 VALUES (1, 2)", "SELECT * FROM t1 UNION ALL SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1",
		"WITH c AS (SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) SELECT * FROM c", "WITH c AS (SELECT * FROM t2 WHERE "+sub+") SELECT * FROM c",
		"SELECT * FROM (SELECT * FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) x", "SELECT * FROM t1 WHERE id IN (SELECT id FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"SELECT * FROM t1 WHERE (SELECT id FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) = 1", "SELECT * FROM t1 WHERE EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"SELECT * FROM t1 WHERE NOT EXISTS (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1) AND id > 1",
		"INSERT INTO t1 SELECT * FROM t2 WHERE id IN (SELECT id FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"INSERT INTO t1 SELECT * FROM t2 WHERE EXISTS (SELECT 1 FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1)",
		"INSERT INTO t1 SELECT * FROM t2 WHERE id IN (1, (SELECT 1 FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1))",
		"INSERT INTO t1 SELECT * FROM (SELECT * FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1) x",
		"INSERT INTO t1 SELECT * FROM t2 UNION ALL SELECT * FROM t3 WHERE CASE WHEN "+sub+" THEN 1 END = 1",
		"UPDATE t1 SET id = (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1)", "DELETE FROM t1 WHERE id IN (1, (SELECT 1 FROM t2 WHERE CASE WHEN "+sub+" THEN 1 END = 1))",
	)
}

// goldenSets composes the lists above into the sets the golden file walks.
func goldenSets() []goldenSet {
	var sets []goldenSet
	add := func(s goldenSet) { sets = append(sets, s) }
	add(goldenSet{name: "pr3/families", scope: "base", mode: goldenWhere, snippets: goldenPR3})
	for _, g := range sortedKeys(goldenPR4) {
		add(goldenSet{name: "pr4/" + g, scope: "array", mode: goldenWhere, snippets: goldenPR4[g]})
	}
	for _, g := range sortedKeys(goldenPR5a) {
		add(goldenSet{name: "pr5a/" + g, scope: "function", mode: goldenWhere, temporal: true, snippets: goldenPR5a[g]})
	}
	add(goldenSet{name: "pr5a/nested-in-calls", scope: "function", mode: goldenWhere, temporal: true, snippets: []string{
		"cast(CASE WHEN active THEN 1 END AS STRING) = '1'", "abs(CASE WHEN active THEN 1 END) = 1",
		"count(EXISTS (SELECT 1 FROM users)) = 1",
	}})
	for _, g := range sortedKeys(goldenPR5b) {
		scope := "function"
		if g == "macro" {
			scope = "macro"
		}
		add(goldenSet{name: "pr5b/" + g, scope: scope, mode: goldenWhere, snippets: goldenPR5b[g].where})
	}
	add(goldenSet{name: "pr5b/nested-in-calls", scope: "macro", mode: goldenWhere, snippets: []string{
		"add2(id, CASE WHEN active THEN 1 END) = 1",
		"\"$SQL_FUNCTION_ARGUMENT\"(CASE WHEN active THEN 1 END, CAST(NULL AS INTEGER)) = 1",
		"cardinality([CASE WHEN active THEN 1 END]) = 1",
		"euclidean_distance(v, CASE WHEN active THEN v END) = 1",
		"row_number() OVER (ORDER BY CASE WHEN active THEN 1 END) <= 1",
		"text_contains_all(name, CASE WHEN active THEN 'a' END)",
		"add2(id, EXISTS (SELECT 1 FROM users)) = 1",
		"row_number() OVER (ORDER BY EXISTS (SELECT 1 FROM users)) <= 1",
		"add2(id, (SELECT 1)) = 1",
	}})
	add(goldenSet{name: "pr5b/windowed-in-where", scope: "function", mode: goldenWhere, snippets: goldenWindowedItems()})
	add(goldenSet{name: "pr5b/windowed-in-item", scope: "function", mode: goldenItem, snippets: goldenWindowedItems()})
	add(goldenSet{name: "pr6/case-where", scope: "function", mode: goldenWhere, temporal: true, snippets: goldenCases()})
	add(goldenSet{name: "pr6/case-item", scope: "function", mode: goldenItem, temporal: true, snippets: goldenCases()})
	add(goldenSet{name: "pr6/case-types", scope: "function", mode: goldenItem, snippets: []string{
		"CASE WHEN active THEN 1 ELSE 2 END", "CASE WHEN active THEN id WHEN id = 2 THEN f ELSE 3 END",
		"CASE WHEN active THEN 1 ELSE 'a' END", "CASE WHEN active THEN NULL END", "CASE id WHEN 1 THEN 'a' ELSE 'b' END",
	}})
	add(goldenSet{name: "pr6/subquery-where", scope: "function", mode: goldenWhere, planner: true, snippets: goldenSubqueryWhere()})
	add(goldenSet{name: "pr6/subquery-where-no-planner", scope: "function", mode: goldenWhere, snippets: goldenSubqueryWhere()})
	add(goldenSet{name: "pr6/subquery-item", scope: "function", mode: goldenItem, planner: true, snippets: goldenSubqueryItems()})
	add(goldenSet{name: "pr6/subquery-item-no-planner", scope: "function", mode: goldenItem, snippets: goldenSubqueryItems()})
	add(goldenSet{name: "pr6/nested-exists", scope: "function", mode: goldenItem, planner: true, snippets: goldenNestedExists()})
	add(goldenSet{name: "pr6/no-planner-declines", scope: "function", mode: goldenWhere, snippets: []string{
		goldenSub, "id = (SELECT 1)", "NOT " + goldenSub,
	}})
	add(goldenReplays())
	for _, g := range sortedKeys(goldenPR7) {
		add(goldenSet{name: "pr7/" + g, scope: "none", mode: goldenMacro, snippets: goldenPR7[g]})
	}
	for _, name := range []string{"empty", "sum only", "count no star", "count two", "count scalar"} {
		add(goldenSet{name: "pr5a/function-catalog/" + name, scope: "function", mode: goldenWhere, catalog: name, snippets: []string{
			"count(*) = 1", "count(id) = 1", "count(distinct id) = 1", "sum(id) = 1", "max(id) = 1", "upper(name) = 'A'",
		}})
	}
	bytesLiterals := []string{"x'CAF'", "X'CAF'", "b64'a'", "B64'a=='"}
	add(goldenSet{name: "bytes-literal/with-tokens", scope: "base", mode: goldenWhere, snippets: bytesLiterals})
	add(goldenSet{name: "bytes-literal/no-tokens", scope: "base", mode: goldenWhere, noTokens: true, snippets: bytesLiterals})
	return sets
}

// goldenReplays are the WHERE snippets whose planner fails some of its calls: the
// first of two stops the walk, a CASE condition that falls back calls the planner
// again, and a failure the predicate walk declines is dropped.
func goldenReplays() goldenSet {
	const sub = goldenSub
	set := goldenSet{name: "pr6/planner-failures", scope: "function", mode: goldenWhere, planner: true}
	for _, c := range []struct {
		where string
		fail  map[int]error
	}{
		{sub, map[int]error{1: errGoldenFirst}},
		{"id = (SELECT 1)", map[int]error{1: errGoldenFirst}},
		{"id = (SELECT 1) AND " + sub, map[int]error{2: errGoldenSecond}},
		{"id = (SELECT 1) AND " + sub, map[int]error{1: errGoldenFirst, 2: errGoldenSecond}},
		{"id = (SELECT 1) AND nosuch AND " + sub, map[int]error{1: errGoldenFirst}},
		{"CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", nil},
		{"CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", map[int]error{1: errGoldenFirst}},
		{"CASE WHEN " + sub + " AND nosuch THEN 1 END = 1", map[int]error{2: errGoldenSecond}},
		{"CASE WHEN (SELECT 1) THEN 1 END = 1", map[int]error{1: errGoldenFirst}},
		{"CASE WHEN active THEN (SELECT 1) END = 1", map[int]error{1: errGoldenFirst}},
		{sub + " AND id = (SELECT 1)", nil},
	} {
		set.snippets = append(set.snippets, c.where)
		set.fail = append(set.fail, c.fail)
	}
	return set
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// goldenSite is what one literal or parameter of a statement is bound to.
type goldenSite struct {
	value values.Value
	// pooled makes the binding a statement-pool reference for value, which a
	// decision made from its value pins.
	pooled bool
}

// goldenBinding is a WHERE clause walked with its literals and parameters bound.
type goldenBinding struct {
	name, scope, from, where string
	// kinds are the entry kinds walked, all three when nil.
	kinds []expr.WalkKind
	// sites are the bindings of the sites of the clause, in source order.
	sites func(n int) []goldenSite
}

func goldenInts(vs ...any) values.Value {
	return &values.ConstantValue{Value: vs, Typ: values.NewArrayType(false, values.NotNullInt)}
}

func goldenLong(n int64) values.Value {
	return &values.ConstantValue{Value: n, Typ: values.NullableLong}
}

func goldenBindings() []goldenBinding {
	var out []goldenBinding
	// IN over a bound ARRAY parameter: the elements become the list, a NULL
	// element and a bound value that is no array are refused, and the probe is
	// walked after the binding is checked. Only the last parameter is the array.
	for _, c := range []struct {
		name, where string
		bound       values.Value
	}{
		{"ints", "id IN ?", goldenInts(int64(1), int64(2))},
		{"negated", "id NOT IN ?", goldenInts(int64(1), int64(2))},
		{"empty", "id IN ?", goldenInts()},
		{"NULL element", "id IN ?", goldenInts(int64(1), nil)},
		{"not an array", "id IN ?", goldenLong(5)},
		{"not an array, missing probe", "nosuch IN ?", goldenLong(5)},
		{"missing probe", "nosuch IN ?", goldenInts(int64(1))},
		{"probe of another type", "name IN ?", goldenInts(int64(1))},
		{"after another parameter", "id = ? AND id IN ?", goldenInts(int64(1))},
		{"strings", "name IN ?", &values.ConstantValue{Value: []any{"a", "b"}, Typ: values.NewArrayType(false, values.NotNullString)}},
	} {
		out = append(out, goldenBinding{
			name: "bound-array/" + c.name, scope: "array", from: "users u", where: c.where,
			sites: func(n int) []goldenSite {
				sites := make([]goldenSite, n)
				for i := range sites {
					sites[i] = goldenSite{value: goldenLong(7)}
				}
				if n > 0 {
					sites[n-1] = goldenSite{value: c.bound}
				}
				return sites
			},
		})
	}
	// A bound literal reads its binding by offset, and a decision from a pooled
	// constant's value pins it.
	for _, c := range []struct {
		name, where string
		pooled      bool
	}{
		{"literal bound to a pool reference of another numeric type pins", "d = 5", true},
		{"same type does not pin", "i = 5", true},
		{"parameter bound to a plain value", "i = ?", false},
		{"two sites, the second pinned", "i = 1 AND d = 2", true},
	} {
		out = append(out, goldenBinding{
			name: "pins/" + c.name, scope: "pins", from: "t", where: c.where, kinds: []expr.WalkKind{expr.WalkKindPredicate},
			sites: func(n int) []goldenSite {
				sites := make([]goldenSite, n)
				for i := range sites {
					sites[i] = goldenSite{value: goldenLong(5), pooled: c.pooled}
				}
				return sites
			},
		})
	}
	// The text search functions decide from their distance and tokenizer
	// constants, which the walk pins.
	str := func(s string) values.Value { return &values.ConstantValue{Value: s, Typ: values.NullableString} }
	for _, c := range []struct {
		name, where string
		sites       []values.Value
	}{
		{"words only", "text_contains_all(body, 'a b')", []values.Value{str("a b")}},
		{"distance and tokenizer", "text_contains_all_within(body, 'a b', 2, 'default')", []values.Value{str("a b"), goldenLong(2), str("default")}},
		{"distance only", "text_contains_all_within(body, 'a b', 2)", []values.Value{str("a b"), goldenLong(2)}},
		{"tokenizer only", "text_contains_any(body, 'a', 'default')", []values.Value{str("a"), str("default")}},
		{"bad distance still pins", "text_contains_all_within(body, 'a', 0)", []values.Value{str("a"), goldenLong(0)}},
		{"distance of another type", "text_contains_all_within(body, 'a', 'x')", []values.Value{str("a"), str("x")}},
		{"tokenizer of another type", "text_contains_all(body, 'a', 5)", []values.Value{str("a"), goldenLong(5)}},
		{"unknown tokenizer", "text_contains_all(body, 'a', 'nosuch')", []values.Value{str("a"), str("nosuch")}},
		{"arity error pins nothing", "text_contains_all_within(body, 'a')", []values.Value{str("a")}},
		{"two calls", "text_contains_all_within(body, 'a', 2) AND text_contains_any(body, 'b', 'default')", []values.Value{str("a"), goldenLong(2), str("b"), str("default")}},
	} {
		out = append(out, goldenBinding{
			name: "text-search-pins/" + c.name, scope: "docs", from: "docs d", where: c.where, kinds: []expr.WalkKind{expr.WalkKindPredicate},
			sites: func(n int) []goldenSite {
				sites := make([]goldenSite, len(c.sites))
				for i, v := range c.sites {
					sites[i] = goldenSite{value: v, pooled: true}
				}
				return sites
			},
		})
	}
	return out
}
