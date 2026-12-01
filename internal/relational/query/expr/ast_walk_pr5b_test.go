package expr_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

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

// selectWalk walks the first select item of a statement with each entry kind:
// an expression whose parent is no WHERE.
func selectWalk(t *testing.T, item string, build func(*testing.T) (*semantic.Analyzer, *semantic.Scope)) []walkOutcome {
	t.Helper()
	sql := "SELECT " + item + " FROM users u"
	var outs []walkOutcome
	for _, kind := range walkKinds {
		a, s := build(t)
		r := expr.New(a, s)
		ctx := parseFirstSelectExpr(t, sql)
		e, outcome := exprshadow.Pair(ctx)
		if outcome != exprshadow.Paired {
			t.Fatalf("%s: the call does not pair: %v", sql, outcome)
		}
		outs = append(outs, walkOne(t, kind, ctx, e, r))
	}
	return outs
}

// A windowed value is refused in a WHERE clause, as the walker is told by the
// entry point, and nowhere else: the same expression as a select item, which is
// no WHERE clause's, is accepted.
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
				a, s := buildFunctionScope(t)
				whereSQL := "SELECT * FROM users u WHERE " + item
				wctx := parseFirstWhereExpr(t, whereSQL)
				we, outcome := exprshadow.Pair(wctx)
				if outcome != exprshadow.Paired {
					t.Fatalf("%s: %v", whereSQL, outcome)
				}
				var e *api.Error
				inWhere := walkOne(t, expr.WalkKindPredicate, wctx, we, expr.New(a, s))
				// The AST entry that is not told it is a WHERE clause does not refuse.
				plain := walkAST(expr.New(a, s), expr.WalkKindPredicate, we, false)
				if errors.As(plain.err, &e) && e.Code == api.ErrCodeWindowingError {
					t.Errorf("%s: WalkPredicateAST refused a windowed value: %v", whereSQL, plain.err)
				}
				selected := selectWalk(t, item, buildFunctionScope)[0]
				mu.Lock()
				defer mu.Unlock()
				if errors.As(inWhere.err, &e) && e.Code == api.ErrCodeWindowingError {
					refused++
				}
				if selected.err == nil {
					accepted++
				}
				if errors.As(selected.err, &e) && e.Code == api.ErrCodeWindowingError {
					t.Errorf("select %s: refused a windowed value outside WHERE: %v", item, selected.err)
				}
			})
		}
	})
	// Neither side of the check is vacuous.
	if refused < 9 || accepted < 9 {
		t.Errorf("%d WHERE walks were refused and %d select walks accepted, of %d expressions", refused, accepted, len(items))
	}
}

// The text search functions decide from their distance and tokenizer constants,
// so the walk pins the statement-pool constants it decides from.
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
			e, _ := exprshadow.Pair(ctx)
			offsets := siteOffsets(e)
			if len(offsets) != len(c.sites) {
				t.Fatalf("%d constants in %q, the case has %d", len(offsets), c.where, len(c.sites))
			}
			table := expr.NewBindings(nil, nil, nil)
			for i, off := range offsets {
				lit := values.Value(&values.ConstantValue{Value: c.sites[i].lit, Typ: c.sites[i].typ})
				ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), fmt.Sprint(i), lit.Type())
				table.Bind(expr.Binding{Offset: off, Value: ref, Literal: lit, Position: i})
			}
			r := expr.New(a, newScope())
			r.SetBindings(table)
			_ = walkOne(t, expr.WalkKindPredicate, ctx, e, r)
			if fmt.Sprint(table.Pinned()) != fmt.Sprint(append([]int{}, c.wantPinned...)) {
				t.Errorf("pinned %v, want %v", table.Pinned(), c.wantPinned)
			}
		})
	}
}

// Snippets of the families the other tests reach rarely, walked in every entry
// kind, in a WHERE clause and as a select item, so that a lane's family floor
// of this package's tests stands on walks that mean something: most of them
// walk, and the others are refused at the family's own node.
func TestASTWalkerReachesTheRarerFamiliesInEveryPosition(t *testing.T) {
	t.Parallel()
	snippets := map[string][]string{
		"subscript":       {"xs[1]", "ss[1]", "[1, 2][1]"},
		"record":          {"(id, name)", "(id, 1)", "(name, id, 2)"},
		"user-function":   {"add2(1, 2)", "add2(id, 1)", "cardinality(xs)", "id1(xs)"},
		"vector-distance": {"euclidean_distance(v, v)", "euclidean_distance(v, v) + 1", "abs(euclidean_distance(v, v))"},
	}
	var mu sync.Mutex
	walked := 0
	for family, items := range snippets {
		for _, item := range items {
			t.Run(family+"/"+item, func(t *testing.T) {
				t.Parallel()
				for _, outs := range [][]walkOutcome{whereWalkIn(t, item, buildMacroScope, nil), selectWalk(t, item, buildMacroScope)} {
					for _, o := range outs {
						if o.err == nil {
							mu.Lock()
							walked++
							mu.Unlock()
						}
					}
				}
			})
		}
	}
	t.Cleanup(func() {
		if walked < 10 {
			t.Errorf("%d walks succeeded, want at least 10", walked)
		}
	})
}
