package exprshadow

import (
	"slices"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// These tests share the process-wide tallies and observer, so none is parallel.

func constInt(n int64) values.Value { return &values.ConstantValue{Value: n, Typ: values.NotNullInt} }

func constLong(n int64) values.Value { return &values.ConstantValue{Value: n, Typ: values.NotNullLong} }

// bindFixture is a statement whose two sites are bound by hand.
type bindFixture struct {
	t     *testing.T
	sql   string
	root  antlrgen.IRootContext
	conv  *expr.TokenOffsets
	sites []antlr.Token // '1' then '?'
	table *expr.Bindings
}

const bindSQL = "SELECT 'é😀' FROM users WHERE id = 1 AND id = ?"

func newBindFixture(t *testing.T) *bindFixture {
	t.Helper()
	withHarness(t)
	root := parseRoot(t, bindSQL)
	_, sites := siteTokens(root)
	if len(sites) != 3 { // 'é😀', 1, ?
		t.Fatalf("%d site tokens, want 3", len(sites))
	}
	stream := root.GetStart().GetInputStream()
	f := &bindFixture{t: t, sql: bindSQL, root: root, conv: expr.NewTokenOffsets(stream), sites: sites[1:], table: expr.NewBindings(stream, nil, nil)}
	if f.offset(0) == f.sites[0].GetStart() {
		t.Fatal("test text is pure ASCII: code points and bytes agree")
	}
	return f
}

func (f *bindFixture) offset(i int) int { return f.conv.TokenOffset(f.sites[i]) }

// token binds site i the token-keyed way; the binding ends with the test.
func (f *bindFixture) token(i int, v values.Value) {
	expr.BindParameter(f.sites[i], v)
	f.t.Cleanup(func() { expr.UnbindParameter(f.sites[i]) })
}

// pooled binds site i to a pool reference of literal lit the token-keyed way
// and returns it.
func (f *bindFixture) pooled(i int, lit values.Value) *values.ConstantObjectValue {
	ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), "0", lit.Type())
	expr.BindSpecializableParameter(f.sites[i], ref, lit, func() {})
	f.t.Cleanup(func() {
		expr.ForgetSpecializable(ref)
		expr.UnbindParameter(f.sites[i])
	})
	return ref
}

func (f *bindFixture) entry(i int, b expr.Binding) {
	b.Offset = f.offset(i)
	f.table.Bind(b)
}

func (f *bindFixture) activate() {
	bindingBound(f.table, f.root)
	f.t.Cleanup(func() {
		bindMu.Lock()
		defer bindMu.Unlock()
		delete(active, f.table.Stream())
	})
}

func (f *bindFixture) ctxByText(text string) antlrgen.IExpressionContext {
	for _, c := range exprContexts(f.root) {
		if c.GetText() == text {
			return c
		}
	}
	f.t.Fatalf("no expression %q in %q", text, f.sql)
	return nil
}

func (f *bindFixture) checkCall(ctxText, astText string) {
	f.t.Helper()
	e, outcome := Pair(f.ctxByText(astText))
	if outcome != Paired {
		f.t.Fatalf("%q: %s", astText, outcome)
	}
	checkCall(f.ctxByText(ctxText), e, f.sql)
}

// A walked statement with a pool reference and a plain parameter agrees on
// both sides: the walker's observed call and the statement's release both count it.
func TestBindingReplayAgreesOnABoundStatement(t *testing.T) {
	f := newBindFixture(t)
	ref := f.pooled(0, constInt(1))
	f.entry(0, expr.Binding{Value: ref, Literal: constInt(1), Position: 0})
	f.token(1, constInt(2))
	f.entry(1, expr.Binding{Value: constInt(2)})
	f.activate()
	if _, err := newResolver(t).WalkPredicate(whereExpr(t, "SELECT id FROM users WHERE id = 1 AND id = ?")); err != nil {
		// A different parse of other text: nothing bound, so this walk is no evidence.
		t.Fatal(err)
	}
	// The same text and stream: the walker call and the release replay.
	r := newResolver(t)
	var where antlrgen.IExpressionContext
	for _, c := range exprContexts(f.root) {
		if c.GetText() == "id=1ANDid=?" {
			where = c
		}
	}
	if _, err := r.WalkPredicate(where); err != nil {
		t.Fatal(err)
	}
	bindingReleased(f.table, f.root)
	rep := Snapshot().Bindings
	if rep.Total() != 0 {
		t.Fatalf("mismatches:\n%s", rep)
	}
	if rep.Calls != 2 || rep.Sites != 4 || rep.Bound != 2 || rep.Pooled != 1 || rep.Unbound != 2 {
		t.Errorf("per call: %d calls, %d sites, %d bound, %d pooled, %d unbound; want 2, 4, 2, 1, 2 (the first walk is of other text: both sites unbound)", rep.Calls, rep.Sites, rep.Bound, rep.Pooled, rep.Unbound)
	}
	if rep.Statements != 1 || rep.Tokens != 3 || rep.Entries != 2 {
		t.Errorf("per statement: %d statements, %d site tokens, %d entries; want 1, 3, 2", rep.Statements, rep.Tokens, rep.Entries)
	}
	if got := bindingSnapshot(); got.floorFailure() != "" {
		t.Errorf("floor: %s", got.floorFailure())
	}
	if len(active) != 0 {
		t.Errorf("the released table is still active")
	}
}

// Every disagreement the replay knows is reported once, by its kind.
func TestBindingReplayReportsEachMismatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		run  func(f *bindFixture)
	}{
		{"token without entry", mismatchNoEntry, func(f *bindFixture) {
			f.token(1, constInt(2))
			checkStatement(f.table, f.root)
		}},
		{"token with no table at all", mismatchUnmanaged, func(f *bindFixture) {
			f.token(1, constInt(2))
			f.checkCall("id=?", "id=?")
		}},
		{"entry without token", mismatchNoToken, func(f *bindFixture) {
			f.entry(1, expr.Binding{Value: constInt(2)})
			checkStatement(f.table, f.root)
		}},
		{"different values", mismatchValue, func(f *bindFixture) {
			f.token(1, constInt(2))
			f.entry(1, expr.Binding{Value: constInt(3)})
			checkStatement(f.table, f.root)
		}},
		{"different types", mismatchType, func(f *bindFixture) {
			f.token(1, constInt(2))
			f.entry(1, expr.Binding{Value: constLong(2)})
			checkStatement(f.table, f.root)
		}},
		{"reference against a plain entry", mismatchPooled, func(f *bindFixture) {
			ref := f.pooled(1, constInt(2))
			f.entry(1, expr.Binding{Value: ref})
			checkStatement(f.table, f.root)
		}},
		{"reference with another literal", mismatchLiteral, func(f *bindFixture) {
			ref := f.pooled(1, constInt(2))
			f.entry(1, expr.Binding{Value: ref, Literal: constInt(3), Position: 0})
			checkStatement(f.table, f.root)
		}},
		{"reference that is another's", mismatchLiteral, func(f *bindFixture) {
			ref := f.pooled(1, constInt(2))
			other := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), "0", ref.Type())
			f.entry(1, expr.Binding{Value: other, Literal: constInt(2), Position: 0})
			checkStatement(f.table, f.root)
		}},
		{"entry at no site", mismatchEntryOrphn, func(f *bindFixture) {
			f.table.Bind(expr.Binding{Offset: 4, Value: constInt(2)})
			checkStatement(f.table, f.root)
		}},
		{"AST site the context has no token for", mismatchSiteToken, func(f *bindFixture) {
			f.activate()
			f.checkCall("id=1", "id=1ANDid=?") // the AST of the whole, the tokens of the first conjunct
		}},
		{"bound token the AST has no site for", mismatchTokenSite, func(f *bindFixture) {
			f.token(1, constInt(2))
			f.entry(1, expr.Binding{Value: constInt(2)})
			f.activate()
			f.checkCall("id=1ANDid=?", "id=1") // the tokens of the whole, the AST of the first conjunct
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBindFixture(t)
			tc.run(f)
			rep := Snapshot().Bindings
			if rep.Total() != 1 || rep.Mismatches[tc.kind] != 1 {
				t.Fatalf("want exactly one %q, got:\n%s", tc.kind, rep)
			}
			if rep.floorFailure() == "" {
				t.Error("a mismatch passes the floor")
			}
			if msg := Snapshot().FloorFailures(); msg == "" {
				t.Error("a mismatch passes the report floor")
			}
		})
	}
}

// A statement with neither a bound site nor an AST site is not a call to count,
// and a table of another statement's stream is not consulted.
func TestBindingReplaySkipsStatementsWithoutSites(t *testing.T) {
	withHarness(t)
	root := parseRoot(t, "SELECT id FROM users WHERE active")
	ctxs := exprContexts(root)
	e, outcome := Pair(ctxs[0])
	if outcome != Paired {
		t.Fatal(outcome)
	}
	checkCall(ctxs[0], e, "SELECT id FROM users WHERE active")
	if rep := Snapshot().Bindings; rep.Calls != 0 || rep.Total() != 0 {
		t.Errorf("a call without sites was counted: %s", rep)
	}
	other := parseRoot(t, "SELECT 1 FROM users WHERE id = ?")
	bindingBound(expr.NewBindings(other.GetStart().GetInputStream(), nil, nil), other)
	t.Cleanup(func() {
		bindMu.Lock()
		defer bindMu.Unlock()
		clear(active)
	})
	checkCall(ctxs[0], e, "SELECT id FROM users WHERE active")
	if rep := Snapshot().Bindings; rep.Total() != 0 {
		t.Errorf("%s", rep)
	}
	if got := activeTable(root.GetStart().GetInputStream()); got != nil {
		t.Errorf("a table of another stream is active for this one: %v", got)
	}
}

func TestBindingStackReleasesTheInnermostFirst(t *testing.T) {
	withHarness(t)
	root := parseRoot(t, "SELECT 1")
	stream := root.GetStart().GetInputStream()
	outer := expr.NewBindings(stream, nil, nil)
	inner := expr.NewBindings(stream, outer, nil)
	bindingBound(outer, root)
	bindingBound(inner, root)
	if activeTable(stream) != inner {
		t.Fatal("the inner table is not the active one")
	}
	bindingReleased(inner, root)
	if activeTable(stream) != outer {
		t.Fatal("the outer table is not active after the inner is released")
	}
	bindingReleased(outer, root)
	if activeTable(stream) != nil || len(active) != 0 {
		t.Fatal("a table is still active")
	}
	if got := slices.Sorted(func(yield func(string) bool) {
		for k := range Snapshot().Bindings.Mismatches {
			if !yield(k) {
				return
			}
		}
	}); len(got) != 0 {
		t.Errorf("mismatches %v", got)
	}
}
