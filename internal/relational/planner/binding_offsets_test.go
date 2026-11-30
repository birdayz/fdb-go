package planner

// The offset-keyed binding table (expr.Bindings) a statement's binding walk
// emits next to its token-keyed bindings: keyed by byte offset, so text before
// a site in more than one byte per code point must not move it.

import (
	"database/sql/driver"
	"slices"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/pkg/recordlayer"
)

type siteState string

const (
	sitePooled siteState = "pooled" // a statement-pool reference
	sitePlain  siteState = "plain"  // the parameter's own constant
	siteNone   siteState = "none"   // not bound
)

type siteWant struct {
	prefix string // the source text the site starts with
	state  siteState
}

// astSitesByOffset lists the AST's literals and parameters in source order.
func astSitesByOffset(t *testing.T, sql string) []int {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("%s: ParseSQL: %v", sql, err)
	}
	var offs []int
	ast.Inspect(stmt, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.LiteralExpr, *ast.ParamExpr:
			offs = append(offs, n.Pos().Start.Offset)
		}
		return true
	})
	slices.Sort(offs)
	return offs
}

// tokensByOffset maps each token of tree to its byte offset.
func tokensByOffset(tree antlr.Tree, conv *expr.TokenOffsets) map[int]antlr.Token {
	out := map[int]antlr.Token{}
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if term, ok := n.(antlr.TerminalNode); ok {
			if tok := term.GetSymbol(); tok != nil && tok.GetTokenType() != antlr.TokenEOF {
				out[conv.TokenOffset(tok)] = tok
			}
			return
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(tree)
	return out
}

func stateOf(v values.Value, ok bool) siteState {
	switch {
	case !ok:
		return siteNone
	case isPoolRef(v):
		return sitePooled
	}
	return sitePlain
}

func isPoolRef(v values.Value) bool {
	_, ok := v.(*values.ConstantObjectValue)
	return ok
}

// A statement's table holds each bound site at the byte offset the AST's span
// starts at, however many bytes the text before it takes per code point, and
// agrees with the token-keyed binding on every site.
func TestBindingTableKeysSitesByByteOffset(t *testing.T) {
	t.Parallel()
	exactMD := literalProofMetaData(t)
	ints := func(n ...int64) []driver.NamedValue {
		var out []driver.NamedValue
		for i, v := range n {
			out = append(out, driver.NamedValue{Ordinal: i + 1, Value: v})
		}
		return out
	}
	for _, tc := range []struct {
		name string
		sql  string
		args []driver.NamedValue
		md   *recordlayer.RecordMetaData // nil binds literals and parameters as runtime constants
		want []siteWant
	}{
		{
			"ascii", "SELECT a FROM t WHERE a = 1 AND b = ?", ints(2), nil,
			[]siteWant{{"1", sitePooled}, {"?", sitePooled}},
		},
		{
			"two-byte and three-byte text before literals and parameters",
			"SELECT 'é', \"日本語\" FROM t -- é日本\nWHERE c = 'ñü' AND d = 7 AND e = ?", ints(3), nil,
			[]siteWant{{"'é'", sitePooled}, {"'ñü'", sitePooled}, {"7", sitePooled}, {"?", sitePooled}},
		},
		{
			"four-byte text before literals and parameters",
			"SELECT '😀😀' FROM \"t😀\" WHERE a = 5 AND b = ? AND c = '😀' AND d = ?", ints(1, 2), nil,
			[]siteWant{{"'😀😀'", sitePooled}, {"5", sitePooled}, {"?", sitePooled}, {"'😀'", sitePooled}, {"?", sitePooled}},
		},
		{
			"negative literals start at the minus",
			"SELECT '日' FROM t WHERE a = -5 AND b > -1.5 AND c = -7 AND d = ?", ints(1), nil,
			[]siteWant{{"'日'", sitePooled}, {"-5", sitePooled}, {"-1.5", siteNone}, {"-7", sitePooled}, {"?", sitePooled}},
		},
		{
			"adjacent strings, hex and a spaced minus are one site",
			"SELECT 'é' 'ü' FROM t WHERE a = '日本' 'x' 'y' AND e = X'AB' AND g = -  6 AND f = ?", ints(4), nil,
			[]siteWant{{"'é' 'ü'", sitePooled}, {"'日本' 'x' 'y'", sitePooled}, {"X'AB'", sitePooled}, {"-  6", sitePooled}, {"?", sitePooled}},
		},
		{
			"booleans and floats stay literal",
			"SELECT 'é' FROM t WHERE a = TRUE AND b IS NULL AND c = 2.5e0 AND d = 1 AND e = ?", ints(9), nil,
			[]siteWant{{"'é'", sitePooled}, {"TRUE", siteNone}, {"2.5e0", siteNone}, {"1", sitePooled}, {"?", sitePooled}},
		},
		{
			"IN lists, COALESCE, LIMIT and OFFSET are not runtime",
			"SELECT COALESCE(a, 'é', ?) FROM t WHERE b IN (1, '日', ?) AND c = 3 ORDER BY 1 LIMIT ? OFFSET 2", ints(1, 2, 3), nil,
			[]siteWant{{"'é'", siteNone}, {"?", sitePlain}, {"1", siteNone}, {"'日'", siteNone}, {"?", sitePlain}, {"3", sitePooled}, {"1", siteNone}, {"?", sitePlain}, {"2", siteNone}},
		},
		{
			"positional ORDER BY and GROUP BY are not runtime",
			"SELECT a, b FROM t WHERE c = '😀' GROUP BY 1, a ORDER BY 2, b",
			nil, nil,
			[]siteWant{{"'😀'", sitePooled}, {"1", siteNone}, {"2", siteNone}},
		},
		{
			"meta-data needing literal proofs keeps parameters plain",
			"SELECT 'é' FROM t WHERE a = 1 AND b = ?", ints(2), exactMD,
			[]siteWant{{"'é'", siteNone}, {"1", siteNone}, {"?", sitePlain}},
		},
		{
			"named parameters",
			"SELECT '😀' FROM t WHERE a = ?x AND b = $y AND c = ?x AND d = ?",
			[]driver.NamedValue{{Name: "x", Value: int64(1)}, {Name: "y", Value: "日本"}, {Ordinal: 1, Value: int64(4)}},
			nil,
			[]siteWant{{"'😀'", sitePooled}, {"?x", sitePooled}, {"$y", sitePooled}, {"?x", sitePooled}, {"?", sitePooled}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			offs := astSitesByOffset(t, tc.sql)
			if len(offs) != len(tc.want) {
				t.Fatalf("AST has %d sites at %v, test wants %d", len(offs), offs, len(tc.want))
			}
			// With and without the parameter table under the statement's.
			for _, withParams := range []bool{true, false} {
				root, err := parser.Parse(tc.sql)
				if err != nil {
					t.Fatal(err)
				}
				release, params, err := bindStatementTable(root, tc.args)
				if err != nil {
					t.Fatal(err)
				}
				if !withParams {
					params = nil
				}
				bindings, releaseBindings, err := normalizeQueryBindingsWith(root, tc.md, nil, params)
				if err != nil {
					t.Fatal(err)
				}
				toks := tokensByOffset(root, expr.NewTokenOffsets(root.GetStart().GetInputStream()))
				for i, off := range offs {
					w := tc.want[i]
					if !strings.HasPrefix(tc.sql[off:], w.prefix) {
						t.Errorf("site %d at byte %d is %q, want it to start with %q", i, off, tc.sql[off:], w.prefix)
						continue
					}
					tok, ok := toks[off]
					if !ok {
						t.Errorf("site %d (%s): no token at byte %d", i, w.prefix, off)
						continue
					}
					tv, tBound := expr.BoundParameter(tok)
					ev, eBound := bindings.table.BoundValue(off)
					if bindings.table == nil {
						eBound = false
					}
					if got := stateOf(tv, tBound); got != w.state {
						t.Errorf("withParams=%t site %d (%s): token binding is %s, want %s", withParams, i, w.prefix, got, w.state)
					}
					if got := stateOf(ev, eBound); got != w.state {
						t.Errorf("withParams=%t site %d (%s): offset entry is %s, want %s", withParams, i, w.prefix, got, w.state)
					}
					if tBound && eBound && !values.ValuesStructurallyEqual(tv, ev) {
						t.Errorf("site %d (%s): token binding %v, offset entry %v", i, w.prefix, tv, ev)
					}
				}
				releaseBindings()
				release()
			}
		})
	}
}

// The parser refuses invalid UTF-8, so the lexer's stream, where each invalid
// byte would be a three-byte U+FFFD, is always the source: byte offsets into
// the statement text are byte offsets into the text the AST parses.
func TestBindingTableTextIsTheSource(t *testing.T) {
	t.Parallel()
	if _, err := parser.Parse("SELECT a FROM t WHERE s = '\xff' AND b = ?"); err == nil {
		t.Fatal("the parser accepted invalid UTF-8: offsets into the stream text are no longer offsets into the source")
	}
	for _, sql := range []string{"SELECT 'é日本😀' FROM t WHERE b = ?", "SELECT 1"} {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		if got := expr.NewTokenOffsets(root.GetStart().GetInputStream()).Text(); got != sql {
			t.Errorf("stream text %q, source %q", got, sql)
		}
	}
}

// The pins of a walk through the offset-keyed table equal the pins the
// token-keyed specialize records: the same positions, the same constants. Both
// sets reach the statement's constraint through the table's pin callback.
func TestBindingTablePinsEqualTokenPins(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a FROM t WHERE a = 'é' AND b = 2 AND c = ? AND d = '日本' AND e = 5"
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(8)}}
	// run plans sql's bindings and returns its pool references in position order.
	run := func(t *testing.T) (queryBindings, []*values.ConstantObjectValue) {
		t.Helper()
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		release, params, err := bindStatementTable(root, args)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		bindings, releaseBindings, err := normalizeQueryBindingsWith(root, nil, nil, params)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(releaseBindings)
		toks := tokensByOffset(root, expr.NewTokenOffsets(root.GetStart().GetInputStream()))
		var refs []*values.ConstantObjectValue
		bindings.table.Each(func(b expr.Binding) {
			if !b.Pooled() {
				return
			}
			if tv, _ := expr.BoundParameter(toks[b.Offset]); tv != b.Value {
				t.Fatalf("offset %d: token binding %v, entry %v", b.Offset, tv, b.Value)
			}
			if b.Position != len(refs) {
				t.Fatalf("offset %d: position %d, want %d", b.Offset, b.Position, len(refs))
			}
			refs = append(refs, b.Value.(*values.ConstantObjectValue))
		})
		return bindings, refs
	}
	positions := func(b queryBindings) []int {
		out := []int{}
		for p := range b.pins {
			out = append(out, p)
		}
		slices.Sort(out)
		return out
	}
	for _, pick := range [][]int{{}, {0}, {1, 3}, {2, 4}, {0, 1, 2, 3, 4}} {
		token, tokenRefs := run(t)
		offset, offsetRefs := run(t)
		if len(tokenRefs) != 5 || len(offsetRefs) != 5 {
			t.Fatalf("%d and %d pooled sites, want 5", len(tokenRefs), len(offsetRefs))
		}
		for _, i := range pick {
			expr.PinConstants(tokenRefs[i])
			want, ok := expr.SpecializableLiteral(tokenRefs[i])
			got, gotOK := offset.table.Specialize(offsetRefs[i])
			if !ok || !gotOK || !values.ValuesStructurallyEqual(want, got) || want.Type().String() != got.Type().String() {
				t.Fatalf("pick %v site %d: token literal %v (%t), offset literal %v (%t)", pick, i, want, ok, got, gotOK)
			}
		}
		// A reference of another statement, and a value that is none, pin nothing.
		if v, ok := offset.table.Specialize(tokenRefs[0]); ok || v != values.Value(tokenRefs[0]) {
			t.Fatalf("a reference of another statement specialized to %v", v)
		}
		if v, ok := offset.table.Specialize(values.NewNullValue(values.NullType)); ok {
			t.Fatalf("a constant specialized to %v", v)
		}
		if a, b := positions(token), positions(offset); !slices.Equal(a, b) || !slices.Equal(a, append([]int{}, pick...)) {
			t.Fatalf("pick %v: token pins %v, offset pins %v", pick, a, b)
		}
		if a, b := token.table.Pinned(), offset.table.Pinned(); !slices.Equal(a, b) || !slices.Equal(a, append([]int{}, pick...)) {
			t.Fatalf("pick %v: token table pinned %v, offset table pinned %v", pick, a, b)
		}
	}
}
