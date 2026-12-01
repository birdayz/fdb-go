package parse_test

import (
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

func TestTokenizeClassesAndSpans(t *testing.T) {
	t.Parallel()
	const sql = "select  a /* c */, \"Q x\", 'it''s', N'é', B64'YQ==', X'AB', 1.5e3, 7L, ? , $p, b <> 1 -- end\n from t"
	toks, err := parse.Tokenize(sql)
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		raw   string
		class ast.TokenClass
	}
	wants := []want{
		{"select", ast.TokenFold},
		{"a", ast.TokenFold},
		{",", ast.TokenFold},
		{"\"Q x\"", ast.TokenQuotedIdent},
		{",", ast.TokenFold},
		{"'it''s'", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"N'é'", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"B64'YQ=='", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"X'AB'", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"1.5e3", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"7L", ast.TokenLiteral},
		{",", ast.TokenFold},
		{"?", ast.TokenParam},
		{",", ast.TokenFold},
		{"$p", ast.TokenParam},
		{",", ast.TokenFold},
		{"b", ast.TokenFold},
		{"<", ast.TokenFold},
		{">", ast.TokenFold},
		{"1", ast.TokenLiteral},
		{"from", ast.TokenFold},
		{"t", ast.TokenFold},
	}
	if toks.Len() != len(wants) {
		var raws []string
		for i := range toks.Len() {
			raws = append(raws, toks.Raw(toks.At(i)))
		}
		t.Fatalf("%d tokens, want %d: %q", toks.Len(), len(wants), raws)
	}
	if toks.Source() != sql {
		t.Error("Source differs from the input")
	}
	for i, w := range wants {
		tok := toks.At(i)
		if got := toks.Raw(tok); got != w.raw || tok.Class != w.class {
			t.Errorf("token %d = %q (%v), want %q (%v)", i, got, tok.Class, w.raw, w.class)
		}
		if p := tok.Span.Start; p != wantPosition(sql, p.Offset) {
			t.Errorf("token %d start %+v, want %+v", i, p, wantPosition(sql, p.Offset))
		}
		if i > 0 && tok.Span.Start.Offset < toks.At(i-1).Span.End.Offset {
			t.Errorf("token %d overlaps the previous one", i)
		}
	}
}

// Spans are bytes: tokens after multi-byte text still slice the source exactly.
func TestTokenizeSpansAreBytes(t *testing.T) {
	t.Parallel()
	const sql = "SELECT 'héllo😀', \"é\" + 1 FROM \"tä\" WHERE n = '日本語'"
	toks, err := parse.Tokenize(sql)
	if err != nil {
		t.Fatal(err)
	}
	var raws []string
	for i := range toks.Len() {
		raws = append(raws, toks.Raw(toks.At(i)))
	}
	want := []string{"SELECT", "'héllo😀'", ",", "\"é\"", "+", "1", "FROM", "\"tä\"", "WHERE", "n", "=", "'日本語'"}
	if strings.Join(raws, "|") != strings.Join(want, "|") {
		t.Errorf("tokens %q, want %q", raws, want)
	}
	last := toks.At(toks.Len() - 1)
	if last.Span.End.Offset != len(sql) {
		t.Errorf("last token ends at %d, the text has %d bytes", last.Span.End.Offset, len(sql))
	}
}

func TestTokenizeEmptyAndErrors(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{"", "  -- only a comment\n/* x */"} {
		toks, err := parse.Tokenize(sql)
		if err != nil || toks.Len() != 0 {
			t.Errorf("Tokenize(%q) = %d tokens, %v", sql, toks.Len(), err)
		}
	}
	if _, err := parse.Tokenize("SELECT '\xff'"); err == nil {
		t.Error("Tokenize accepted invalid UTF-8")
	}
}

func TestSourceTextAndWithin(t *testing.T) {
	t.Parallel()
	const sql = "SELECT  a +\n  'é'  FROM t"
	e, err := parse.ParseQuery(sql)
	if err != nil {
		t.Fatal(err)
	}
	toks, _ := parse.Tokenize(sql)
	var plus *ast.BinaryExpr
	ast.Inspect(e, func(n ast.Node) bool {
		if b, ok := n.(*ast.BinaryExpr); ok {
			plus = b
		}
		return true
	})
	if got, want := toks.SourceText(plus.Pos()), "a +\n  'é'"; got != want {
		t.Errorf("SourceText = %q, want %q", got, want)
	}
	if n := len(toks.Within(plus.Pos())); n != 3 {
		t.Errorf("%d tokens inside the expression, want 3", n)
	}
	inside := toks.Within(plus.Pos())
	inside[0] = ast.Token{}
	if again := toks.Within(plus.Pos()); again[0] == (ast.Token{}) {
		t.Error("Within aliases the token table's storage")
	}
	if got := toks.SourceText(ast.Span{End: ast.Position{Offset: len(sql) + 1}}); got != "" {
		t.Errorf("out-of-range span rendered %q", got)
	}
	if got := toks.TokenText(plus.Pos(), ast.StyleRaw, nil); got != "a+'é'" {
		t.Errorf("StyleRaw = %q", got)
	}
}

func TestTokenTextStyles(t *testing.T) {
	t.Parallel()
	const sql = "select  Sum( \"qty\" * Price ) , 'x y' , B64'YQ==' , ? , \"A\".b from \"T\""
	e, err := parse.ParseQuery(sql)
	if err != nil {
		t.Fatal(err)
	}
	toks, _ := parse.Tokenize(sql)
	all := e.Pos()
	for _, c := range []struct {
		style ast.TokenStyle
		want  string
	}{
		{ast.StyleRaw, `selectSum("qty"*Price),'x y',B64'YQ==',?,"A".bfrom"T"`},
		{ast.StyleOperand, `SELECT SUM(qty*PRICE),'x y',B64'YQ==',?,A.B FROM T`},
		{ast.StyleCache, `SELECT SUM ( "qty" * PRICE ) , 'x y' , B64'YQ==' , ? , "A" . B FROM "T"`},
	} {
		if got := toks.TokenText(all, c.style, nil); got != c.want {
			t.Errorf("style %d:\n got %s\nwant %s", c.style, got, c.want)
		}
	}
}

// A word beside a word, or a literal beside a literal, would read as one
// different token once joined; a word beside an operator stays joined.
func TestTokenTextOperandSeparatesTokensThatWouldFuse(t *testing.T) {
	t.Parallel()
	text := func(sql string) string {
		t.Helper()
		e, err := parse.ParseExpression(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		toks, _ := parse.Tokenize(sql)
		return toks.TokenText(e.Pos(), ast.StyleOperand, nil)
	}
	for sql, want := range map[string]string{
		"a IS NULL":                  "A IS NULL",
		"aisnull":                    "AISNULL",
		"a  or\tb":                   "A OR B",
		"aorb":                       "AORB",
		"NOT a":                      "NOT A",
		"x IN (1, 2)":                "X IN(1,2)",
		"a + b * 2":                  "A+B*2",
		"a - -1":                     "A--1",
		"CASE WHEN x = 1 THEN 2 END": "CASE WHEN X=1 THEN 2 END",
		"'a' 'b'":                    "'a' 'b'",
		"'a''b'":                     "'a''b'",
		"\"a\" IS NULL":              "a IS NULL",
		"\"Q\"+\"r\"":                "Q+r",
		"t.x":                        "T.X",
		"a / b":                      "A / B",
		"a/b":                        "A/B",
		"\"A.B\"":                    "\"A.B\"",
		"a.b":                        "A.B",
		"\"A.B\" IS NULL":            "\"A.B\"IS NULL",
		"\"A IS NULL\"":              "\"A IS NULL\"",
		"\"A$B\"":                    "\"A$B\"",
		"\"1a\"":                     "\"1a\"",
		"\"NULL\"":                   "\"NULL\"",
		"\"null\"":                   "null",
		"\"TRUE\" OR TRUE":           "\"TRUE\"OR TRUE",
		"\"QTY\"":                    "QTY",
	} {
		if got := text(sql); got != want {
			t.Errorf("%q: operand text %q, want %q", sql, got, want)
		}
	}
}

func TestTokenTextSubstitute(t *testing.T) {
	t.Parallel()
	const sql = "a = 'x'  'y' AND b < -5 AND c = ?"
	e, err := parse.ParseExpression(sql)
	if err != nil {
		t.Fatal(err)
	}
	toks, _ := parse.Tokenize(sql)
	// Replace the literals by their start offsets, each running to its AST span end.
	ends := map[int]int{}
	ast.Inspect(e, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.LiteralExpr, *ast.ParamExpr:
			ends[n.Pos().Start.Offset] = n.Pos().End.Offset
		}
		return true
	})
	var seen []int
	sub := func(off int) (string, int, bool) {
		end, ok := ends[off]
		if ok {
			seen = append(seen, off)
		}
		return "@" + sql[off:off+1], end, ok
	}
	if got, want := toks.TokenText(e.Pos(), ast.StyleOperand, sub), "A=@'AND B<@-AND C=@?"; got != want {
		t.Errorf("operand = %q, want %q", got, want)
	}
	if got, want := toks.TokenText(e.Pos(), ast.StyleCache, sub), "A = @' AND B < @- AND C = @?"; got != want {
		t.Errorf("cache = %q, want %q", got, want)
	}
	if got := toks.TokenText(e.Pos(), ast.StyleRaw, sub); got != "a='x''y'ANDb<-5ANDc=?" {
		t.Errorf("raw ignores substitutions: %q", got)
	}
	if len(seen) != 6 {
		t.Errorf("substitute consulted for %v literals, want 6 (3 per styled rendering)", len(seen))
	}
}
