package exprshadow

import (
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// exprContexts returns every expression context under n, parents first.
func exprContexts(n antlr.Tree) []antlrgen.IExpressionContext {
	var out []antlrgen.IExpressionContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if ec, ok := n.(antlrgen.IExpressionContext); ok {
			out = append(out, ec)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(n)
	return out
}

func parseRoot(t *testing.T, sql string) antlrgen.IRootContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parser.Parse(%q): %v", sql, err)
	}
	return root
}

// ANTLR counts code points, the AST bytes: every paired expression's byte span
// must carry exactly the text its context's code point range covers.
func TestBridgeSpansAreBytesNotCodePoints(t *testing.T) {
	t.Parallel()
	const sql = "SELECT 'héllo😀', \"é\" + 1 FROM \"tä\" WHERE \"tä\".n = '日本語' AND \"tä\".m = '😀😀'"
	runes := []rune(sql)
	if len(runes) == len(sql) {
		t.Fatal("test text is pure ASCII")
	}
	root := parseRoot(t, sql)
	b := BridgeFor(sql)
	if b.Stmt == nil {
		t.Fatalf("no AST: %v", b.Err)
	}
	nonASCII, n := 0, 0
	for _, ctx := range exprContexts(root) {
		e, ok := b.Expr(ctx)
		if !ok {
			t.Errorf("context %q does not pair", ctx.GetText())
			continue
		}
		n++
		want := string(runes[ctx.GetStart().GetStart() : ctx.GetStop().GetStop()+1])
		sp := e.Pos()
		if got := sql[sp.Start.Offset:sp.End.Offset]; got != want {
			t.Errorf("AST span holds %q, the context covers %q", got, want)
		}
		if len(want) != len([]rune(want)) {
			nonASCII++
		}
	}
	if n < 5 || nonASCII < 3 {
		t.Errorf("only %d contexts paired, %d with non-ASCII text", n, nonASCII)
	}
}

// The bridge is keyed by text: a context of any parse of the text pairs, and
// to the same AST node.
func TestBridgeIsKeyedByTextNotByParse(t *testing.T) {
	t.Parallel()
	const sql = "SELECT a FROM t JOIN u ON t.id = u.id"
	c1, c2 := exprContexts(parseRoot(t, sql)), exprContexts(parseRoot(t, sql))
	if len(c1) == 0 || len(c1) != len(c2) {
		t.Fatalf("contexts: %d vs %d", len(c1), len(c2))
	}
	for i := range c1 {
		if c1[i] == c2[i] {
			t.Fatal("two parses share a context")
		}
		e1, o1 := Pair(c1[i])
		e2, o2 := Pair(c2[i])
		if o1 != Paired || o2 != Paired || e1 != e2 {
			t.Errorf("context %q: %v %v, pairs %p vs %p", c1[i].GetText(), o1, o2, e1, e2)
		}
	}
}

// Of several expression contexts with one span the AST keeps the outermost, as
// the legacy walkers are handed the outermost context of a clause.
func TestBridgePairsOutermostExpression(t *testing.T) {
	t.Parallel()
	const sql = "SELECT ((a + 1)) FROM t"
	b := BridgeFor(sql)
	if b.Stmt == nil {
		t.Fatal(b.Err)
	}
	var paren *ast.ParenExpr
	ast.Inspect(b.Stmt, func(n ast.Node) bool {
		if p, ok := n.(*ast.ParenExpr); ok && paren == nil {
			paren = p
		}
		return true
	})
	if paren == nil {
		t.Fatal("no ParenExpr")
	}
	for _, ctx := range exprContexts(parseRoot(t, sql)) {
		if ctx.GetText() == "((a+1))" {
			if e, _ := Pair(ctx); e != ast.Expr(paren) {
				t.Errorf("outer parens paired with %T, want the outermost ParenExpr", e)
			}
			return
		}
	}
	t.Fatal("no context for the outer parentheses")
}

func TestBridgeSelectQueryByBlockSpan(t *testing.T) {
	t.Parallel()
	const sql = "SELECT x FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.k = t.k)"
	b := BridgeFor(sql)
	var blocks []*antlrgen.SimpleTableContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		if st, ok := n.(*antlrgen.SimpleTableContext); ok {
			blocks = append(blocks, st)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(parseRoot(t, sql))
	if len(blocks) != 2 {
		t.Fatalf("%d SELECT blocks, want 2", len(blocks))
	}
	for _, blk := range blocks {
		q, ok := b.SelectQuery(blk)
		if !ok {
			t.Fatalf("no SelectQuery for %q", blk.GetText())
		}
		if sp := q.Pos(); !strings.HasPrefix(sql[sp.Start.Offset:], "SELECT") {
			t.Errorf("block spans %q", sql[sp.Start.Offset:sp.End.Offset])
		}
	}
}

func TestBridgeOutcomesWithoutAST(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sql  string
		want Outcome
	}{
		{"a + 1", Fragment},
		{"id = 1 AND active", Fragment},
		{"SELECT WEIGHT_STRING('a') FROM t", NoAST},
		{"SELECT a FROM t", Paired},
	} {
		b := BridgeFor(tc.sql)
		if b.Outcome != tc.want || (b.Stmt == nil) == (tc.want == Paired) {
			t.Errorf("%q: outcome %v (stmt %v), want %v", tc.sql, b.Outcome, b.Stmt != nil, tc.want)
		}
		if BridgeFor(tc.sql) != b {
			t.Errorf("%q: not cached by text", tc.sql)
		}
	}
}

// The parser rejects text that is not valid UTF-8, so no walker context is
// ever parsed from a stream that holds more than one code point per rune and
// the bridge needs no U+FFFD handling.
func TestBridgeNeverSeesInvalidUTF8(t *testing.T) {
	t.Parallel()
	if _, err := parser.Parse("SELECT '\xff\xfe', a + 1 FROM t"); err == nil {
		t.Fatal("parser.Parse accepted invalid UTF-8; the bridge must then map U+FFFD streams")
	}
}
