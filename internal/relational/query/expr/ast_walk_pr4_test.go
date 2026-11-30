package expr_test

import (
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
)

// buildArrayScope is buildScope with ARRAY columns and a struct column.
func buildArrayScope(t *testing.T) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	users := &semantic.StaticTable{
		TableName: semantic.ParseQualifiedName("USERS", false),
		TableColumns: []semantic.Column{
			{Id: semantic.NewUnquoted("id"), Type: "INT"},
			{Id: semantic.NewUnquoted("name"), Type: "STRING", Nullable: true},
			{Id: semantic.NewUnquoted("active"), Type: "BOOL", Nullable: true},
			{Id: semantic.NewUnquoted("admin"), Type: "BOOL", Nullable: true},
			{Id: semantic.NewUnquoted("xs"), Type: "INT", IsArray: true},
			{Id: semantic.NewUnquoted("ss"), Type: "STRING", IsArray: true},
			{Id: semantic.NewUnquoted("ns"), Type: "BIGINT", IsArray: true, ElementNullable: true},
			{Id: semantic.NewUnquoted("rec"), Type: "RECORD", Nullable: true, StructFields: []semantic.Column{
				{Id: semantic.NewUnquoted("a"), Type: "INT"},
				{Id: semantic.NewUnquoted("b"), Type: "STRING", Nullable: true},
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

// The families of PR4 walk to the same result as the ANTLR walker's, in every
// position: IS, IN (all list forms), BETWEEN and LIKE, arithmetic and bitwise
// operators, ARRAY constructors, subscripts and record constructors, with the
// errors, the evaluation order and the quirks of the ANTLR walker.
func TestASTWalkerMatchesTheANTLRWalkerOnTheGrammarPredicatesAndConstructors(t *testing.T) {
	t.Parallel()
	groups := map[string][]string{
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
	for group, wheres := range groups {
		for _, where := range wheres {
			t.Run(group+"/"+where, func(t *testing.T) {
				t.Parallel()
				for i, np := range whereBothIn(t, where, buildArrayScope, nil) {
					if np != nil {
						t.Errorf("%q (%s): the AST walker stopped at an unported %s (%s)", where, walkKinds[i], np.Family, np.Node)
					}
				}
			})
		}
	}
}

// Every family of PR4 is walked, and only the node kinds a later PR ports
// (function, CASE, EXISTS, subquery) stop the AST walker.
func TestASTWalkerPR4FamiliesAreAllPorted(t *testing.T) {
	t.Parallel()
	ported := map[string]bool{}
	for _, f := range expr.PortedFamilies() {
		ported[f] = true
	}
	for _, f := range []string{"is-in-between-like", "arithmetic-bitwise", "array", "subscript", "record"} {
		if !ported[f] {
			t.Errorf("family %q is not ported", f)
		}
	}
	for _, f := range []string{"user-function", "window", "vector-distance", "case", "exists-subquery", "keyword"} {
		if ported[f] {
			t.Errorf("family %q is reported ported", f)
		}
	}
}

// IN over a bound ARRAY parameter reads the binding by offset, as the ANTLR
// walker reads it by token: the elements become the list, a NULL element and
// a bound value that is no array are refused, and the probe is walked after
// the binding is checked.
func TestASTWalkerInOverABoundArrayParameter(t *testing.T) {
	t.Parallel()
	ints := func(vs ...any) values.Value {
		return &values.ConstantValue{Value: vs, Typ: values.NewArrayType(false, values.NotNullInt)}
	}
	cases := []struct {
		name, where string
		bound       values.Value
	}{
		{"ints", "id IN ?", ints(int64(1), int64(2))},
		{"negated", "id NOT IN ?", ints(int64(1), int64(2))},
		{"empty", "id IN ?", ints()},
		{"NULL element", "id IN ?", ints(int64(1), nil)},
		{"not an array", "id IN ?", &values.ConstantValue{Value: int64(5), Typ: values.NullableLong}},
		{"not an array, missing probe", "nosuch IN ?", &values.ConstantValue{Value: int64(5), Typ: values.NullableLong}},
		{"missing probe", "nosuch IN ?", ints(int64(1))},
		{"probe of another type", "name IN ?", ints(int64(1))},
		{"after another parameter", "id = ? AND id IN ?", ints(int64(1))},
		{"strings", "name IN ?", &values.ConstantValue{Value: []any{"a", "b"}, Typ: values.NewArrayType(false, values.NotNullString)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sql := "SELECT * FROM users u WHERE " + c.where
			for _, kind := range walkKinds {
				ctx := parseFirstWhereExpr(t, sql)
				e, outcome := exprshadow.Pair(ctx)
				if outcome != exprshadow.Paired {
					t.Fatalf("%s: does not pair: %v", sql, outcome)
				}
				var root antlr.Tree = ctx
				for root.GetParent() != nil {
					root = root.GetParent()
				}
				stream := ctx.GetStart().GetInputStream()
				conv := expr.NewTokenOffsets(stream)
				table := expr.NewBindings(stream, nil, nil)
				var toks []antlr.Token
				for i, tok := range siteTokens(ctx) {
					// Only the last parameter is the array; an earlier one is a plain value.
					v := values.Value(&values.ConstantValue{Value: int64(7), Typ: values.NullableLong})
					if i == len(siteTokens(ctx))-1 {
						v = c.bound
					}
					table.Bind(expr.Binding{Offset: conv.TokenOffset(tok), Value: v})
					expr.BindParameter(tok, v)
					toks = append(toks, tok)
				}
				expr.ObserveBound(table, root)
				a, s := buildArrayScope(t)
				r, rAST := expr.New(a, s), expr.New(a, s)
				rAST.SetBindings(table.Fork(nil))
				rAST.SetTokens(mustTokens(t, sql))
				if _, np := walkBoth(t, kind, ctx, e, r, rAST); np != nil {
					t.Errorf("%s (%s): stopped at an unported %s", sql, kind, np.Family)
				}
				expr.ObserveReleased(table, root)
				for _, tok := range toks {
					expr.UnbindParameter(tok)
				}
			}
		})
	}
}
