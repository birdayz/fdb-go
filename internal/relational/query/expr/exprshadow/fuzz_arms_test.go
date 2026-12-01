package exprshadow

import (
	"testing"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
)

// The checker walks real expressions: it reaches the families of the statement.
func TestFuzzCheckerWalksTheStatement(t *testing.T) {
	withHarness(t)
	const sql = "SELECT id FROM users WHERE id = 1"
	sc := newFuzzSchema("create table users(id integer, active boolean, primary key(id))")
	if len(sc.tables) != 1 {
		t.Fatalf("schema has %d tables", len(sc.tables))
	}
	ft := newFuzzTally()
	checkFuzzInput(t, sc, sql, ft)
	if ft.walks == 0 || ft.paired == 0 {
		t.Errorf("the check walked nothing:\n%s", ft)
	}
	if ft.hitsOf("column") == 0 || ft.hitsOf("comparison") == 0 {
		t.Errorf("the walk reached no column or comparison:\n%s", ft)
	}
}

// A statement the AST rejects as unsupported syntax is not walked, and one the
// ANTLR parser rejects is not either.
func TestFuzzCheckerSkipsWhatDoesNotLower(t *testing.T) {
	withHarness(t)
	sc := newFuzzSchema("create table users(id integer, primary key(id))")
	ft := newFuzzTally()
	checkFuzzInput(t, sc, "SELECT FROM WHERE", ft)
	if ft.inputs != 1 || ft.parsed != 0 || ft.walks != 0 {
		t.Errorf("a statement ANTLR rejects was walked:\n%s", ft)
	}
}

func TestFuzzMutationIsDeterministicAndSometimesParses(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a, b + 1 FROM t WHERE a = 1 AND b IN (1, 2) OR NOT c"
	if mutateStatement(sql, 0) != sql {
		t.Error("mutation seed 0 is not the identity")
	}
	changed, parsed := 0, 0
	for seed := uint32(1); seed <= 200; seed++ {
		got := mutateStatement(sql, seed)
		if again := mutateStatement(sql, seed); again != got {
			t.Fatalf("seed %d: %q then %q", seed, got, again)
		}
		if got != sql {
			changed++
		}
		if _, err := parser.Parse(got); err == nil {
			parsed++
		}
	}
	if changed < 150 || parsed < 10 {
		t.Errorf("of 200 seeds %d changed the statement and %d still parse: the mutator is vacuous or only breaks it", changed, parsed)
	}
}

// A column of an enclosing SELECT block resolves in a subquery, a table the
// schema does not declare adds no source, and a struct column keeps its fields.
func TestFuzzScopeNestsBlocksAndSchemaKeepsStructs(t *testing.T) {
	t.Parallel()
	sc := newFuzzSchema("create type as struct s(x bigint, y string) create table t(id bigint, c s, primary key(id)) create table u(k bigint, primary key(k))")
	if len(sc.tables) != 2 {
		t.Fatalf("%d tables, want 2", len(sc.tables))
	}
	cols := sc.tables[0].Columns()
	if len(cols) != 2 || cols[1].Type != "RECORD" || len(cols[1].StructFields) != 2 {
		t.Fatalf("columns %+v", cols)
	}
	const sql = "SELECT 1 FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.k = t.id AND nope.z = 1)"
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parse.ParseSQL(sql); err != nil {
		t.Fatal(err)
	}
	var inner *semantic.Scope
	for _, ctx := range exprContexts(root) {
		if ctx.GetText() == "u.k=t.idANDnope.z=1" {
			inner = sc.scopeOf(ctx)
		}
	}
	if inner == nil {
		t.Fatal("inner WHERE not found")
	}
	r := expr.New(sc.analyzer, inner)
	for path, want := range map[string]bool{"u.k": true, "t.id": true, "t.c": true, "nope.z": false} {
		var ids []semantic.Identifier
		for _, p := range splitDots(path) {
			ids = append(ids, semantic.NewUnquoted(p))
		}
		_, err := r.ResolveIdentifierPath(ids)
		if (err == nil) != want {
			t.Errorf("%s: resolved %v, want %v (%v)", path, err == nil, want, err)
		}
	}
}

func splitDots(s string) []string {
	var out []string
	start := 0
	for i := range s {
		if s[i] == '.' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
