package exprshadow

import (
	"fmt"
	"runtime"
	"testing"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
)

// fatalRecorder is a testing.TB that records a Fatalf instead of failing.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (f *fatalRecorder) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// fatalOf runs fn on its own goroutine, so that a Fatalf ends only it, and
// returns what it recorded.
func fatalOf(t *testing.T, fn func(tb testing.TB)) string {
	t.Helper()
	rec := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(rec)
	}()
	<-done
	return rec.msg
}

// Each way a walk can diverge fails the input, and only those do: a walk the
// ANTLR walker refused may have no AST expression.
func TestFuzzRecordFailsOnEveryDivergence(t *testing.T) {
	t.Parallel()
	root, err := parser.Parse("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	ctx := exprContexts(root)[0]
	refused := fmt.Errorf("refused")
	for _, tc := range []struct {
		name string
		err  error
		d    counters
		fail bool
	}{
		{"agreed", nil, counters{}, false},
		{"mismatch", nil, counters{mismatches: 1}, true},
		{"paired but not compared", nil, counters{skipped: 1}, true},
		{"accepted without an AST expression", nil, counters{unpaired: map[Outcome]int{NoSpanMatch: 1}}, true},
		{"accepted on text the AST rejects", nil, counters{unpaired: map[Outcome]int{NoAST: 1}}, true},
		{"refused without an AST expression", refused, counters{unpaired: map[Outcome]int{NoAST: 1}}, false},
		{"refused and mismatched", refused, counters{mismatches: 1}, true},
	} {
		ft := newFuzzTally()
		msg := fatalOf(t, func(tb testing.TB) { ft.record(tb, "SELECT 1", ctx, expr.WalkKindPredicate, tc.err, tc.d) })
		if (msg != "") != tc.fail {
			t.Errorf("%s: failure %q, want failure %v", tc.name, msg, tc.fail)
		}
		if ft.walks != 1 {
			t.Errorf("%s: %d walks tallied, want 1", tc.name, ft.walks)
		}
	}
}

// The checker compares real walks (it reaches the families of the statement),
// and a panic of the AST walk is not swallowed.
func TestFuzzCheckerComparesAndDoesNotSwallowPanics(t *testing.T) {
	withHarness(t)
	const sql = "SELECT id FROM users WHERE id = 1"
	sc := newFuzzSchema("create table users(id integer, active boolean, primary key(id))")
	if len(sc.tables) != 1 {
		t.Fatalf("schema has %d tables", len(sc.tables))
	}
	ft := newFuzzTally()
	if msg := fatalOf(t, func(tb testing.TB) { checkFuzzInput(tb, sc, sql, ft) }); msg != "" {
		t.Fatalf("a statement the walkers agree on failed: %s", msg)
	}
	if ft.compared == 0 || ft.walks == 0 {
		t.Errorf("the check compared nothing:\n%s", ft)
	}
	if ft.hitsOf("column") == 0 || ft.hitsOf("comparison") == 0 {
		t.Errorf("the walk reached no column or comparison:\n%s", ft)
	}
	// A hook that makes the AST walk panic is not swallowed.
	replayHookForTest = func() { panic("injected") }
	t.Cleanup(func() { replayHookForTest = nil })
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		checkFuzzInput(t, sc, sql, newFuzzTally())
	}()
	if !panicked {
		t.Error("a panicking AST walk did not reach the fuzz target")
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
