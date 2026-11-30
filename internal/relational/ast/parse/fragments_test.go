package parse_test

import (
	"errors"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	api "fdb.dev/internal/relational/relapi"
)

// The fragment entry points lower the text the planner synthesizes and
// re-parses (JOIN ... USING predicates, correlated star columns, rewritten
// SELECTs): they must round-trip, and their spans are byte offsets into the
// fragment itself.
func TestParseExpressionRoundTripAndSpans(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"a",
		"a + 1 > b AND c IN (1, 2)",
		"\"A\".id = \"B\".id AND \"A\".k = \"B\".k",
		"\"X\".\"Y\"",
		"COUNT(DISTINCT a) > 1",
		"  x -- trailing comment\n  = 1  ",
		"CASE WHEN a THEN 'é' ELSE '日本語' END = 'x😀'",
		"\"é\".\"ü\" = 'héllo' || 'wörld'",
	} {
		e, err := parse.ParseExpression(sql)
		if err != nil {
			t.Errorf("ParseExpression(%q): %v", sql, err)
			continue
		}
		again, err := parse.ParseExpression(ast.Format(e))
		if err != nil || !ast.Equal(e, again) {
			t.Errorf("ParseExpression(%q) does not round-trip through %q: %v", sql, ast.Format(e), err)
		}
		checkFragmentSpans(t, sql, e)
	}
}

func TestParseQueryRoundTripAndSpans(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT a, b FROM t WHERE a > 1",
		"SELECT 1 FROM \"dml_returning\"",
		"SELECT x FROM t UNION ALL SELECT y FROM u ORDER BY 1",
		"WITH c AS (SELECT a FROM t) SELECT a FROM c",
		"\n\tSELECT \"é\" FROM \"tä\" WHERE n = '日本語😀'  ",
	} {
		q, err := parse.ParseQuery(sql)
		if err != nil {
			t.Errorf("ParseQuery(%q): %v", sql, err)
			continue
		}
		again, err := parse.ParseQuery(ast.Format(q))
		if err != nil || !ast.Equal(q, again) {
			t.Errorf("ParseQuery(%q) does not round-trip through %q: %v", sql, ast.Format(q), err)
		}
		checkFragmentSpans(t, sql, q)
		if v, err := parse.ParseView(sql); err != nil || !ast.Equal(q, v) {
			t.Errorf("ParseView(%q) differs from ParseQuery: %v", sql, err)
		}
	}
}

// checkFragmentSpans requires every located node to lie inside sql on rune
// boundaries with a line and column that agree with its offset, and the root
// to start at the first and end at the last token of the fragment.
func checkFragmentSpans(t *testing.T, sql string, root ast.Node) {
	t.Helper()
	toks, err := parse.Tokenize(sql)
	if err != nil {
		t.Fatalf("Tokenize(%q): %v", sql, err)
	}
	if got, want := root.Pos().Start.Offset, toks.At(0).Span.Start.Offset; got != want {
		t.Errorf("%q: root starts at byte %d, first token at %d", sql, got, want)
	}
	if got, want := root.Pos().End.Offset, toks.At(toks.Len()-1).Span.End.Offset; got != want {
		t.Errorf("%q: root ends at byte %d, last token at %d", sql, got, want)
	}
	n := 0
	ast.Inspect(root, func(node ast.Node) bool {
		sp := node.Pos()
		if sp.IsZero() {
			return true
		}
		n++
		s, e := sp.Start.Offset, sp.End.Offset
		if s < 0 || s > e || e > len(sql) {
			t.Errorf("%T span [%d,%d) outside %q", node, s, e, sql)
			return true
		}
		if got, want := sp.Start, wantPosition(sql, s); got != want {
			t.Errorf("%T start %+v, want %+v in %q", node, got, want, sql)
		}
		if got, want := sp.End, wantPosition(sql, e); got != want {
			t.Errorf("%T end %+v, want %+v in %q", node, got, want, sql)
		}
		return true
	})
	if n == 0 {
		t.Errorf("%q: no located node", sql)
	}
}

// A bare column's span is exactly its text, in bytes, after multi-byte text.
func TestParseExpressionSpansAreBytes(t *testing.T) {
	t.Parallel()
	const sql = "'héllo😀' = \"é\""
	e, err := parse.ParseExpression(sql)
	if err != nil {
		t.Fatal(err)
	}
	b, ok := e.(*ast.BinaryExpr)
	if !ok {
		t.Fatalf("got %T", e)
	}
	for _, c := range []struct {
		n    ast.Node
		want string
	}{{b, sql}, {b.Left(), "'héllo😀'"}, {b.Right(), "\"é\""}} {
		sp := c.n.Pos()
		if got := sql[sp.Start.Offset:sp.End.Offset]; got != c.want {
			t.Errorf("span holds %q, want %q", got, c.want)
		}
	}
}

// The legacy fragment parser ignores input after the fragment; the AST entry
// points must not drop it.
func TestFragmentsRejectTrailingInput(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{"1 2", "a + 1 )", "a, b", "a = 1 -- c\n b"} {
		if e, err := parse.ParseExpression(sql); err == nil || e != nil {
			t.Errorf("ParseExpression(%q) = %v, %v; want a syntax error", sql, e, err)
		} else if ae := (*api.Error)(nil); !errors.As(err, &ae) || ae.Code != api.ErrCodeSyntaxError {
			t.Errorf("ParseExpression(%q): %v is not a syntax error", sql, err)
		}
	}
	for _, sql := range []string{"SELECT 1 FROM t garbage garbage", "SELECT 1 FROM t )", "SELECT a FROM t; SELECT b FROM t"} {
		if q, err := parse.ParseQuery(sql); err == nil || q != nil {
			t.Errorf("ParseQuery(%q) = %v, %v; want a syntax error", sql, q, err)
		}
	}
	// Comments after the fragment are not tokens.
	if _, err := parse.ParseExpression("a + 1 -- done\n/* x */"); err != nil {
		t.Errorf("trailing comments rejected: %v", err)
	}
}

func TestFragmentsRejectWhatTheirRuleRejects(t *testing.T) {
	t.Parallel()
	if _, err := parse.ParseExpression("SELECT 1"); err == nil {
		t.Error("ParseExpression accepted a statement")
	}
	if _, err := parse.ParseExpression("a +"); err == nil {
		t.Error("ParseExpression accepted a truncated expression")
	}
	if _, err := parse.ParseQuery("a + 1"); err == nil {
		t.Error("ParseQuery accepted an expression")
	}
	if _, err := parse.ParseQuery("INSERT INTO t VALUES (1)"); err == nil {
		t.Error("ParseQuery accepted a DML statement")
	}
	if _, err := parse.ParseExpression("'\xff'"); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("invalid UTF-8: %v", err)
	}
}
