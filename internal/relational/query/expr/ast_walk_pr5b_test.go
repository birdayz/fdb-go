package expr_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// macroCatalog is a catalog that knows schema macro functions, as the planner's
// catalog does.
type macroCatalog struct {
	semantic.Catalog
	macros map[string]*values.MacroFunction
	broken map[string]bool
}

func (c *macroCatalog) LookupMacro(name string) (*values.MacroFunction, error) {
	if c.broken[name] {
		return nil, errors.New("the macro catalog failed")
	}
	return c.macros[name], nil
}

// buildMacroScope is buildFunctionScope over a catalog with macros: ADD2(x, y
// DEFAULT 10), a macro of unnamed parameters, a macro of a lower-case name that
// only a quoted call reaches, one that shares CARDINALITY's name, and one whose
// lookup fails.
func buildMacroScope(t *testing.T) (*semantic.Analyzer, *semantic.Scope) {
	t.Helper()
	a, s := buildFunctionScope(t)
	r := expr.New(a, semantic.NewScope(nil))
	param := func(name string, i int, typ values.Type) values.QuantifiedObjectValue {
		q, err := values.NewQuantifiedObjectValue(values.NamedCorrelationIdentifier(fmt.Sprintf("c_%s_%d", name, i)), typ)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	add := func(name string, names []string) *values.MacroFunction {
		x, y := param(name, 0, values.NullableInt), param(name, 1, values.NullableInt)
		body, err := r.ResolveArithmetic(values.OpAdd, x, y)
		if err != nil {
			t.Fatal(err)
		}
		return &values.MacroFunction{
			Name: name, Params: []values.QuantifiedObjectValue{x, y}, ParamTypes: []values.Type{values.NullableInt, values.NullableInt},
			ParamNames: names, Defaults: []values.Value{nil, &values.ConstantValue{Value: int64(10), Typ: values.NullableInt}}, Body: body,
		}
	}
	arr := values.NewArrayType(true, values.NotNullInt)
	identity := func(name string) *values.MacroFunction {
		x := param(name, 0, arr)
		return &values.MacroFunction{
			Name: name, Params: []values.QuantifiedObjectValue{x}, ParamTypes: []values.Type{arr},
			ParamNames: []string{"X"}, Defaults: []values.Value{nil}, Body: x,
		}
	}
	cat := &macroCatalog{
		Catalog: a.Catalog(),
		macros: map[string]*values.MacroFunction{
			"ADD2": add("ADD2", []string{"X", "Y"}), "NOPARAM": add("NOPARAM", []string{"", ""}), "lower_m": add("lower_m", []string{"X", "Y"}),
			"cardinality": identity("cardinality"), "ID1": identity("ID1"),
		},
		broken: map[string]bool{"BROKEN": true},
	}
	return semantic.NewAnalyzer(cat, false), s
}

// selectBoth walks the first select item of a statement with each entry kind,
// as whereBothIn walks a WHERE clause: an expression whose parent is no WHERE.
func selectBoth(t *testing.T, item string, build func(*testing.T) (*semantic.Analyzer, *semantic.Scope)) (notPorted []*expr.NotPortedError) {
	t.Helper()
	sql := "SELECT " + item + " FROM users u"
	for _, kind := range walkKinds {
		a, s := build(t)
		r, rAST := expr.New(a, s), expr.New(a, s)
		ctx := parseFirstSelectExpr(t, sql)
		e, outcome := exprshadow.Pair(ctx)
		if outcome != exprshadow.Paired {
			t.Fatalf("%s: the call does not pair: %v", sql, outcome)
		}
		rAST.SetTokens(mustTokens(t, sql))
		_, np := walkBoth(t, kind, ctx, e, r, rAST)
		notPorted = append(notPorted, np)
	}
	return notPorted
}

type snippetGroup struct {
	build func(*testing.T) (*semantic.Analyzer, *semantic.Scope)
	where []string
}

// The families of PR5b walk to the same result as the ANTLR walker's, in every
// position: user-defined calls, with named and default arguments, schema
// macros, the SQL function argument, CARDINALITY and the text search
// functions; the vector distance functions; and ROW_NUMBER over a window, with
// their errors, their evaluation order and the quirks of the ANTLR walker.
func TestASTWalkerMatchesTheANTLRWalkerOnUserFunctionsWindowsAndDistances(t *testing.T) {
	t.Parallel()
	groups := map[string]snippetGroup{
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
		"window": {buildFunctionScope, windowSnippets()},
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
	var mu sync.Mutex
	outcomes := map[string][2]int{}
	t.Run("snippets", func(t *testing.T) {
		for name, g := range groups {
			for _, where := range g.where {
				t.Run(name+"/"+where, func(t *testing.T) {
					t.Parallel()
					for i, np := range whereBothIn(t, where, g.build, nil) {
						if np != nil {
							t.Errorf("%q (%s): the AST walker stopped at an unported %s (%s)", where, walkKinds[i], np.Family, np.Node)
						}
					}
					a, s := g.build(t)
					legacy := walkLegacy(expr.New(a, s), expr.WalkKindProjection, parseFirstWhereExpr(t, "SELECT * FROM users u WHERE "+where))
					mu.Lock()
					defer mu.Unlock()
					c := outcomes[name]
					if legacy.err == nil {
						c[0]++
					} else {
						c[1]++
					}
					outcomes[name] = c
				})
			}
		}
	})
	// The comparison is vacuous over snippets that fail alike on both sides for
	// an unrelated reason: every group must walk and fail in the ANTLR walker. A
	// call of a function that does not exist never walks, so that group only fails.
	for name, g := range groups {
		c := outcomes[name]
		t.Logf("%s: %d snippets walk, %d fail", name, c[0], c[1])
		if c[0]+c[1] != len(g.where) || (c[0] < len(g.where)/5 && name != "user-function") || c[1] < 3 {
			t.Errorf("%s: %d of %d snippets walk and %d fail; want at least a fifth walking and 3 failing", name, c[0], len(g.where), c[1])
		}
	}
}

func windowSnippets() []string {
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

// A windowed value is refused in a WHERE clause, as the ANTLR walker refuses it
// from the parent of its context, and nowhere else: the same expression as a
// select item, which is no WHERE clause's, is accepted by both walkers.
func TestASTWalkerRefusesAWindowedValueInWhereOnly(t *testing.T) {
	t.Parallel()
	const dist = "euclidean_distance(v, v)"
	items := []string{
		"row_number() OVER (ORDER BY " + dist + ") <= 1",
		"row_number() OVER (PARTITION BY id ORDER BY " + dist + ") <= 1 AND id = 1",
		"id = 1 AND row_number() OVER (ORDER BY " + dist + ") <= 1",
		"NOT (row_number() OVER () = 1)", "(row_number() OVER ()) = 1", "row_number() OVER () IN (1, 2)", "row_number() OVER () BETWEEN 1 AND 2",
		"row_number() OVER () IS NULL", "[row_number() OVER ()] = xs", "abs(row_number() OVER ()) = 1", "id = 1 OR active",
		"row_number() OVER (ORDER BY id DESC) <= 1", "row_number() OVER (ORDER BY nosuch) <= 1", "id = 1 AND nosuch = 1 AND row_number() OVER () = 1",
	}
	var mu sync.Mutex
	var refused, accepted int
	t.Run("items", func(t *testing.T) {
		for _, item := range items {
			t.Run(item, func(t *testing.T) {
				t.Parallel()
				if np := whereBothIn(t, item, buildFunctionScope, nil); np[0] != nil {
					t.Errorf("WHERE %s: stopped at %s", item, np[0].Family)
				}
				if np := selectBoth(t, item, buildFunctionScope); np[0] != nil {
					t.Errorf("SELECT %s: stopped at %s", item, np[0].Family)
				}
				a, s := buildFunctionScope(t)
				whereSQL := "SELECT * FROM users u WHERE " + item
				wctx := parseFirstWhereExpr(t, whereSQL)
				we, outcome := exprshadow.Pair(wctx)
				if outcome != exprshadow.Paired {
					t.Fatalf("%s: %v", whereSQL, outcome)
				}
				legacyWhere := walkLegacy(expr.New(a, s), expr.WalkKindPredicate, wctx)
				// The AST entry that is not told it is a WHERE clause does not refuse.
				rAST := expr.New(a, s)
				rAST.SetTokens(mustTokens(t, whereSQL))
				plain := walkAST(rAST, expr.WalkKindPredicate, we, false)
				var e *api.Error
				if errors.As(plain.err, &e) && e.Code == api.ErrCodeWindowingError {
					t.Errorf("%s: WalkPredicateAST refused a windowed value: %v", whereSQL, plain.err)
				}
				selectSQL := "SELECT " + item + " FROM users u"
				selected := walkLegacy(expr.New(a, s), expr.WalkKindPredicate, parseFirstSelectExpr(t, selectSQL))
				mu.Lock()
				defer mu.Unlock()
				if errors.As(legacyWhere.err, &e) && e.Code == api.ErrCodeWindowingError {
					refused++
				}
				if selected.err == nil {
					accepted++
				}
				if errors.As(selected.err, &e) && e.Code == api.ErrCodeWindowingError {
					t.Errorf("%s: the ANTLR walker refused a windowed value outside WHERE: %v", selectSQL, selected.err)
				}
			})
		}
	})
	// Neither side of the comparison is vacuous.
	if refused < 9 || accepted < 9 {
		t.Errorf("%d WHERE walks were refused and %d select walks accepted, of %d expressions", refused, accepted, len(items))
	}
}

// The text search functions decide from their distance and tokenizer constants,
// and the AST walk pins the same statement-pool constants as the ANTLR walk.
func TestASTWalkerPinsTheTextSearchConstantsItDecidesFrom(t *testing.T) {
	t.Parallel()
	tbl := &semantic.StaticTable{
		TableName:    semantic.ParseQualifiedName("DOCS", false),
		TableColumns: []semantic.Column{{Id: semantic.NewUnquoted("body"), Type: "STRING", Nullable: true}},
	}
	a := semantic.NewAnalyzer(semantic.NewInMemoryCatalog(tbl), false)
	newScope := func() *semantic.Scope {
		s := semantic.NewScope(nil)
		if err := s.AddSource(semantic.ScopeSource{Table: tbl, Alias: semantic.NewUnquoted("d")}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	type site struct {
		typ values.Type
		lit any
	}
	str := func(s string) site { return site{values.NullableString, s} }
	num := func(n int64) site { return site{values.NullableLong, n} }
	for _, c := range []struct {
		name, where string
		sites       []site
		wantPinned  []int
	}{
		{"words only", "text_contains_all(body, 'a b')", []site{str("a b")}, nil},
		{"distance and tokenizer", "text_contains_all_within(body, 'a b', 2, 'default')", []site{str("a b"), num(2), str("default")}, []int{1, 2}},
		{"distance only", "text_contains_all_within(body, 'a b', 2)", []site{str("a b"), num(2)}, []int{1}},
		{"tokenizer only", "text_contains_any(body, 'a', 'default')", []site{str("a"), str("default")}, []int{1}},
		{"bad distance still pins", "text_contains_all_within(body, 'a', 0)", []site{str("a"), num(0)}, []int{1}},
		{"distance of another type", "text_contains_all_within(body, 'a', 'x')", []site{str("a"), str("x")}, []int{1}},
		{"tokenizer of another type", "text_contains_all(body, 'a', 5)", []site{str("a"), num(5)}, []int{1}},
		{"unknown tokenizer", "text_contains_all(body, 'a', 'nosuch')", []site{str("a"), str("nosuch")}, []int{1}},
		{"arity error pins nothing", "text_contains_all_within(body, 'a')", []site{str("a")}, nil},
		{"two calls", "text_contains_all_within(body, 'a', 2) AND text_contains_any(body, 'b', 'default')", []site{str("a"), num(2), str("b"), str("default")}, []int{1, 3}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sql := "SELECT * FROM docs d WHERE " + c.where
			ctx := parseFirstWhereExpr(t, sql)
			var root antlr.Tree = ctx
			for root.GetParent() != nil {
				root = root.GetParent()
			}
			e, _ := exprshadow.Pair(ctx)
			stream := ctx.GetStart().GetInputStream()
			conv := expr.NewTokenOffsets(stream)
			legacyTable := expr.NewBindings(stream, nil, nil)
			toks := siteTokens(ctx)
			if len(toks) != len(c.sites) {
				t.Fatalf("%d constants in %q, the case has %d", len(toks), c.where, len(c.sites))
			}
			var refs []*values.ConstantObjectValue
			for i, tok := range toks {
				lit := values.Value(&values.ConstantValue{Value: c.sites[i].lit, Typ: c.sites[i].typ})
				ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), fmt.Sprint(i), lit.Type())
				legacyTable.Bind(expr.Binding{Offset: conv.TokenOffset(tok), Value: ref, Literal: lit, Position: i})
				expr.BindSpecializableParameter(tok, ref, lit, func() { legacyTable.Pin(i) })
				refs = append(refs, ref)
			}
			expr.ObserveBound(legacyTable, root)
			defer func() {
				expr.ObserveReleased(legacyTable, root)
				for _, tok := range toks {
					expr.UnbindParameter(tok)
				}
				for _, ref := range refs {
					expr.ForgetSpecializable(ref)
				}
			}()
			legacy := walkLegacy(expr.New(a, newScope()), expr.WalkKindPredicate, ctx)
			fork := legacyTable.Fork(nil)
			rAST := expr.New(a, newScope())
			rAST.SetBindings(fork)
			got := walkAST(rAST, expr.WalkKindPredicate, e, true)
			if err := exprshadow.CompareErrors(sql, "predicate", legacy.err, got.err); err != nil {
				t.Fatal(err)
			}
			if legacy.err == nil {
				if err := exprshadow.ComparePredicates(sql, "predicate", legacy.p, got.p); err != nil {
					t.Fatal(err)
				}
			}
			if want := legacyTable.Pinned(); fmt.Sprint(fork.Pinned()) != fmt.Sprint(want) || fmt.Sprint(want) != fmt.Sprint(append([]int{}, c.wantPinned...)) {
				t.Errorf("pinned: AST %v, ANTLR %v, want %v", fork.Pinned(), want, c.wantPinned)
			}
		})
	}
}

// The families of PR5b are walked, and only the node kinds a later PR ports
// (CASE, EXISTS and subqueries) stop the AST walker under a family of their own.
func TestASTWalkerPR5bFamiliesAreWalkedAndTheRestAreTalliedApart(t *testing.T) {
	t.Parallel()
	ported := map[string]bool{}
	for _, f := range expr.PortedFamilies() {
		ported[f] = true
	}
	for _, f := range []string{"user-function", "window", "vector-distance"} {
		if !ported[f] {
			t.Errorf("family %q is not ported", f)
		}
	}
	for _, f := range []string{"case", "exists-subquery", "keyword"} {
		if ported[f] {
			t.Errorf("family %q is reported ported", f)
		}
	}
	for _, c := range []struct{ where, family string }{
		{"add2(id, CASE WHEN active THEN 1 END) = 1", "case"},
		{"\"$SQL_FUNCTION_ARGUMENT\"(CASE WHEN active THEN 1 END, CAST(NULL AS INTEGER)) = 1", "case"},
		{"cardinality([CASE WHEN active THEN 1 END]) = 1", "case"},
		{"euclidean_distance(v, CASE WHEN active THEN v END) = 1", "case"},
		{"row_number() OVER (ORDER BY CASE WHEN active THEN 1 END) <= 1", "case"},
		{"text_contains_all(name, CASE WHEN active THEN 'a' END)", "case"},
		{"add2(id, EXISTS (SELECT 1 FROM users)) = 1", "exists-subquery"},
		{"row_number() OVER (ORDER BY EXISTS (SELECT 1 FROM users)) <= 1", "exists-subquery"},
		{"add2(id, (SELECT 1)) = 1", "exists-subquery"},
	} {
		t.Run(c.where, func(t *testing.T) {
			t.Parallel()
			stopped := 0
			for i, np := range whereBothIn(t, c.where, buildMacroScope, nil) {
				if np == nil {
					continue
				}
				stopped++
				if np.Family != c.family {
					t.Errorf("%s walk of %q stopped at family %q (%s), want %q", walkKinds[i], c.where, np.Family, np.Node, c.family)
				}
			}
			if stopped == 0 {
				t.Errorf("no walk of %q stopped at an unported node", c.where)
			}
		})
	}
}
