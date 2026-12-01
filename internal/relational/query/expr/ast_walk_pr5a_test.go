package expr_test

import (
	"regexp"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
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

// The statement guards over an AST: the checks that run before the arguments
// resolve, the one that runs after the logical build, and the windowed
// aggregate in any clause, in a subquery included. Each statement answers with
// the error whose message contains want, "" for none, and the first error
// stands.
func TestASTStatementGuards(t *testing.T) {
	t.Parallel()
	const (
		windowed = "windowed aggregate"
		distinct = "aggregator DISTINCT is not supported"
		over     = "an OVER clause is not supported for ARRAY_AGG()"
		limit    = "the LIMIT of an aggregate must be a non-negative integer"
		orderBy  = "an ORDER BY clause is not supported for ARRAY_AGG()"
	)
	for _, c := range []struct{ sql, windowed, orderBy string }{
		{"SELECT SUM(id) OVER (PARTITION BY name) FROM users", windowed, ""},
		{"SELECT COUNT(*) OVER () FROM users", windowed, ""},
		{"SELECT * FROM users WHERE SUM(id) OVER () > 1", windowed, ""},
		{"SELECT * FROM users WHERE id IN (SELECT SUM(id) OVER () FROM users)", windowed, ""},
		{"SELECT * FROM users WHERE EXISTS (SELECT 1 FROM users WHERE MAX(id) OVER () = 1)", windowed, ""},
		{"SELECT * FROM users HAVING COUNT(*) OVER () > 1", windowed, ""},
		{"SELECT id FROM users ORDER BY SUM(id) OVER ()", windowed, ""},
		{"SELECT SUM(id) FROM users", "", ""},
		{"SELECT COUNT(*) FROM users WHERE COUNT(*) = 1", "", ""},
		{"SELECT ROW_NUMBER() OVER (PARTITION BY id ORDER BY id) FROM users", "", ""},
		{"SELECT ARRAY_AGG(id) FROM users", "", ""},
		{"SELECT ARRAY_AGG(ALL id) FROM users", "", ""},
		{"SELECT ARRAY_AGG(id LIMIT 2147483647) FROM users", "", ""},
		{"SELECT ARRAY_AGG(id LIMIT 0) FROM users", "", ""},
		{"SELECT ARRAY_AGG(DISTINCT id) FROM users", distinct, ""},
		{"SELECT ARRAY_AGG(id) OVER () FROM users", over, ""},
		{"SELECT ARRAY_AGG(id) OVER (PARTITION BY name) FROM users", over, ""},
		{"SELECT ARRAY_AGG(id LIMIT 2147483648) FROM users", limit, ""},
		{"SELECT ARRAY_AGG(id LIMIT 99999999999999999999) FROM users", limit, ""},
		{"SELECT ARRAY_AGG(id LIMIT 1.5) FROM users", limit, ""},
		{"SELECT ARRAY_AGG(id ORDER BY id) FROM users", "", orderBy},
		{"SELECT ARRAY_AGG(id ORDER BY id DESC, name LIMIT 3) FROM users", "", orderBy},
		{"SELECT ARRAY_AGG(id) FROM users WHERE id IN (SELECT ARRAY_AGG(id ORDER BY id) FROM users)", "", orderBy},
		{"SELECT * FROM users WHERE id IN (SELECT ARRAY_AGG(DISTINCT id) FROM users)", distinct, ""},
		// The first error stands, in source order.
		{"SELECT ARRAY_AGG(id ORDER BY id), ARRAY_AGG(DISTINCT id) FROM users", distinct, orderBy},
		{"SELECT SUM(id) OVER (), ARRAY_AGG(DISTINCT id) FROM users", distinct, ""},
		{"SELECT ARRAY_AGG(DISTINCT id), SUM(id) OVER () FROM users", distinct, ""},
		{"SELECT ARRAY_AGG(id LIMIT 2147483648), ARRAY_AGG(DISTINCT id) FROM users", limit, ""},
		{"SELECT ARRAY_AGG(id) OVER (), ARRAY_AGG(DISTINCT id) FROM users", over, ""},
		{"SELECT ARRAY_AGG(DISTINCT id) = ARRAY_AGG(id) FROM users", distinct, ""},
		{"SELECT [ARRAY_AGG(DISTINCT id), ARRAY_AGG(id)] FROM users", distinct, ""},
		{"SELECT 1", "", ""},
		{"SELECT * FROM users", "", ""},
	} {
		stmt, err := parse.ParseSQL(c.sql)
		if err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		check := func(guard string, got error, want string) {
			t.Helper()
			switch {
			case want == "" && got != nil:
				t.Errorf("%s of %q: %v, want none", guard, c.sql, got)
			case want != "" && (got == nil || !strings.Contains(got.Error(), want)):
				t.Errorf("%s of %q: %v, want an error with %q", guard, c.sql, got, want)
			}
		}
		check("RejectWindowedAggregateAST", expr.RejectWindowedAggregateAST(stmt), c.windowed)
		check("RejectArrayAggOrderByAST", expr.RejectArrayAggOrderByAST(stmt), c.orderBy)
	}
}

// A resolver walks aggregates with the catalog it was given: a catalog without
// COUNT, or whose COUNT takes no star, refuses what the defaults accept.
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
	defaults := semantic.NewFunctionCatalog()
	defaults.RegisterDefaults()
	for _, c := range []struct {
		name, where string
		cat         *semantic.FunctionCatalog
		refused     bool
	}{
		{"defaults, count star", "count(*) = 1", defaults, false},
		{"empty, count star", "count(*) = 1", custom(), true},
		{"empty, sum", "sum(id) = 1", custom(), true},
		{"sum only, sum", "sum(id) = 1", custom(semantic.FunctionSpec{Name: "SUM", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}), false},
		{"sum only, count", "count(id) = 1", custom(semantic.FunctionSpec{Name: "SUM", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}), true},
		{"count without star, count star", "count(*) = 1", custom(semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}), true},
		{"count without star, count column", "count(id) = 1", custom(semantic.FunctionSpec{Name: "COUNT", Kind: semantic.FunctionAggregate, MinArgs: 1, MaxArgs: 1}), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// A comparison folds to a value only in the predicate and projection positions.
			for _, kind := range []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindProjection} {
				a, s := buildFunctionScope(t)
				ctx := parseFirstWhereExpr(t, "SELECT * FROM users u WHERE "+c.where)
				e, outcome := exprshadow.Pair(ctx)
				if outcome != exprshadow.Paired {
					t.Fatalf("%s: %v", c.where, outcome)
				}
				got := walkOne(t, kind, ctx, e, expr.NewWithFunctionCatalog(a, s, c.cat))
				if (got.err != nil) != c.refused {
					t.Errorf("%s (%s): error %v, want refused=%v", c.where, kind, got.err, c.refused)
				}
			}
		})
	}
}

// ARRAY_AGG's options: the null treatment, the LIMIT in [0, Integer.MAX_VALUE]
// and the error for any other.
func TestASTArrayAggOptions(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		call   string
		ignore bool
		limit  int
		err    bool
	}{
		{"ARRAY_AGG(id)", false, values.ArrayAggNoLimit, false},
		{"ARRAY_AGG(id IGNORE NULLS)", true, values.ArrayAggNoLimit, false},
		{"ARRAY_AGG(id RESPECT NULLS)", false, values.ArrayAggNoLimit, false},
		{"ARRAY_AGG(id LIMIT 0)", false, 0, false},
		{"ARRAY_AGG(id LIMIT 7)", false, 7, false},
		{"ARRAY_AGG(id IGNORE NULLS LIMIT 2147483647)", true, 2147483647, false},
		{"ARRAY_AGG(id ORDER BY id LIMIT 3)", false, 3, false},
		{"ARRAY_AGG(DISTINCT id LIMIT 3)", false, 3, false},
		{"ARRAY_AGG(id LIMIT 2147483648)", false, 0, true},
		{"ARRAY_AGG(id LIMIT 99999999999999999999)", false, 0, true},
		{"ARRAY_AGG(id LIMIT 1.5)", false, 0, true},
		{"ARRAY_AGG(id LIMIT 1e2)", false, 0, true},
	} {
		e, err := parse.ParseExpression(c.call)
		if err != nil {
			t.Fatalf("%s: %v", c.call, err)
		}
		f, ok := e.(*ast.FuncCallExpr)
		if !ok {
			t.Fatalf("%s: no call (%T)", c.call, e)
		}
		ignore, limit, err := expr.ArrayAggOptionsAST(f)
		if (err != nil) != c.err {
			t.Errorf("%s: error %v, want error=%v", c.call, err, c.err)
			continue
		}
		if err == nil && (ignore != c.ignore || limit != c.limit) {
			t.Errorf("%s: (%v, %d), want (%v, %d)", c.call, ignore, limit, c.ignore, c.limit)
		}
	}
}
