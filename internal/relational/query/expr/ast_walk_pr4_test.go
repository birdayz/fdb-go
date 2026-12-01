package expr_test

import (
	"testing"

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

// IN over a bound ARRAY parameter reads the binding by offset: the elements
// become the list, a NULL element and a bound value that is no array are
// refused, and the probe is walked after the binding is checked.
func TestASTWalkerInOverABoundArrayParameter(t *testing.T) {
	t.Parallel()
	ints := func(vs ...any) values.Value {
		return &values.ConstantValue{Value: vs, Typ: values.NewArrayType(false, values.NotNullInt)}
	}
	const (
		ok     = 0
		refuse = 1
	)
	cases := []struct {
		name, where string
		bound       values.Value
		want        int
	}{
		{"ints", "id IN ?", ints(int64(1), int64(2)), ok},
		{"negated", "id NOT IN ?", ints(int64(1), int64(2)), ok},
		{"NULL element", "id IN ?", ints(int64(1), nil), refuse},
		{"not an array", "id IN ?", &values.ConstantValue{Value: int64(5), Typ: values.NullableLong}, refuse},
		{"not an array, missing probe", "nosuch IN ?", &values.ConstantValue{Value: int64(5), Typ: values.NullableLong}, refuse},
		{"missing probe", "nosuch IN ?", ints(int64(1)), refuse},
		{"after another parameter", "id = ? AND id IN ?", ints(int64(1)), ok},
		{"strings", "name IN ?", &values.ConstantValue{Value: []any{"a", "b"}, Typ: values.NewArrayType(false, values.NotNullString)}, ok},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sql := "SELECT * FROM users u WHERE " + c.where
			ctx := parseFirstWhereExpr(t, sql)
			e, outcome := exprshadow.Pair(ctx)
			if outcome != exprshadow.Paired {
				t.Fatalf("%s: does not pair: %v", sql, outcome)
			}
			table := expr.NewBindings(nil, nil, nil)
			offsets := siteOffsets(e)
			for i, off := range offsets {
				// Only the last parameter is the array; an earlier one is a plain value.
				v := values.Value(&values.ConstantValue{Value: int64(7), Typ: values.NullableLong})
				if i == len(offsets)-1 {
					v = c.bound
				}
				table.Bind(expr.Binding{Offset: off, Value: v})
			}
			a, s := buildArrayScope(t)
			r := expr.New(a, s)
			r.SetBindings(table)
			got := walkOne(t, expr.WalkKindPredicate, ctx, e, r)
			if (got.err != nil) != (c.want == refuse) {
				t.Errorf("%s: error %v, want refused=%v", sql, got.err, c.want == refuse)
			}
		})
	}
}
