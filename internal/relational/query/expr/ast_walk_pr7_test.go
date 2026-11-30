package expr_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
)

// macroBodyParams are the parameters the macro bodies below are walked over: a
// macro body resolves its names against them and against no table.
func macroBodyParams(t *testing.T) ([]semantic.Identifier, []values.Value) {
	t.Helper()
	var names []semantic.Identifier
	var vals []values.Value
	for i, p := range []struct {
		name string
		typ  values.Type
	}{
		{"a", values.NullableLong},
		{"b", values.NullableLong},
		{"c", values.NullableInt},
		{"s", values.NullableString},
		{"p", values.NullableBoolean},
		{"q", values.NullableBoolean},
		{"xs", values.NewArrayType(true, values.NotNullLong)},
	} {
		q, err := values.NewQuantifiedObjectValue(values.NamedCorrelationIdentifier(fmt.Sprintf("c_%s_%d", p.name, i)), p.typ)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, semantic.NewUnquoted(p.name))
		vals = append(vals, q)
	}
	return names, vals
}

// macroBoth walks body as a macro body with both walkers, on resolvers of the
// same parameters and no table, through walkBoth, and returns the ANTLR walk's
// outcome.
func macroBoth(t *testing.T, body string) walkOutcome {
	t.Helper()
	sql := "SELECT " + body + " FROM users"
	a, _ := buildFunctionScope(t)
	names, vals := macroBodyParams(t)
	r, rAST := expr.New(a, semantic.NewScope(nil)), expr.New(a, semantic.NewScope(nil))
	for _, x := range []*expr.Resolver{r, rAST} {
		x.SetMacroParameters(names, vals)
	}
	ctx := parseFirstSelectExpr(t, sql)
	e, outcome := exprshadow.Pair(ctx)
	if outcome != exprshadow.Paired {
		t.Fatalf("%s: the call does not pair: %v", sql, outcome)
	}
	rAST.SetTokens(mustTokens(t, sql))
	return walkBoth(t, expr.WalkKindMacroBody, ctx, e, r, rAST)
}

// Every macro body shape the legacy walker builds, and every error it raises,
// walks the same in the AST walker.
func TestASTMacroBodyMatchesTheANTLRWalker(t *testing.T) {
	t.Parallel()
	groups := map[string][]string{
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
	var mu sync.Mutex
	outcomes := map[string]int{}
	// Bodies whose ANTLR walk fails with a message that names the shape reached.
	wantErr := map[string]string{
		"p XOR q": "XOR cannot be persisted", "EXISTS (SELECT 1)": "EXISTS cannot be persisted", "a IN ?": "IN over a parameter",
		"a IN (SELECT 1)": "does not support nested SELECT", "a IN (NULL)": "NULL", "a IN b": "must be of array type", "CASE WHEN a THEN 1 END": "must be of boolean type",
		"a = s": "not compatible", "(a, b) = (a, b)": "complex type", "s LIKE 'a' ESCAPE 'ab'": "",
	}
	for group, bodies := range groups {
		for _, body := range bodies {
			t.Run(group+"/"+body, func(t *testing.T) {
				t.Parallel()
				out := macroBoth(t, body)
				mu.Lock()
				defer mu.Unlock()
				if out.err == nil {
					outcomes["walks"]++
					return
				}
				outcomes["fails"]++
				if want, ok := wantErr[body]; ok && !strings.Contains(out.err.Error(), want) {
					t.Errorf("%q: the walk failed with %q, want %q", body, out.err, want)
				}
			})
		}
	}
	t.Cleanup(func() {
		// The comparison is vacuous if the bodies all failed, or all walked.
		t.Logf("legacy macro body outcomes: %v", outcomes)
		if outcomes["walks"] < 100 || outcomes["fails"] < 60 {
			t.Errorf("outcomes %v: want at least 100 walking and 60 failing bodies", outcomes)
		}
	})
}
