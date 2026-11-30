package parse_test

import (
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// wantPosition recomputes the Position of a byte offset the slow way.
func wantPosition(sql string, off int) ast.Position {
	line, col := 1, 0
	for _, r := range sql[:off] {
		if r == '\n' {
			line++
			col = 0
		} else {
			col++
		}
	}
	return ast.Position{Offset: off, Line: line, Column: col}
}

func contains(outer, inner ast.Span) bool {
	return outer.Start.Offset <= inner.Start.Offset && inner.End.Offset <= outer.End.Offset
}

// checkSpans verifies, for every node of sql's AST, that its span lies inside
// the source on rune boundaries, that line/column agree with the offset, and
// that each child lies inside its parent.
func checkSpans(t *testing.T, sql string) int {
	t.Helper()
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL(%q): %v", sql, err)
	}
	nodes := 0
	walk(st, func(parent, n positioned) {
		sp := n.Pos()
		if sp.IsZero() {
			return // synthesized nodes (e.g. NOT-less sugar) carry no location
		}
		nodes++
		s, e := sp.Start.Offset, sp.End.Offset
		if s < 0 || s > e || e > len(sql) {
			t.Errorf("%s span [%d,%d) outside source of %d bytes: %q", kindName(n), s, e, len(sql), sql)
			return
		}
		if !utf8.RuneStart(sql[s]) && s < len(sql) || e < len(sql) && !utf8.RuneStart(sql[e]) {
			t.Errorf("%s span [%d,%d) splits a rune in %q", kindName(n), s, e, sql)
		}
		if got, want := sp.Start, wantPosition(sql, s); got != want {
			t.Errorf("%s start = %+v, want %+v in %q", kindName(n), got, want, sql)
		}
		if got, want := sp.End, wantPosition(sql, e); got != want {
			t.Errorf("%s end = %+v, want %+v in %q", kindName(n), got, want, sql)
		}
		if parent != nil && !parent.Pos().IsZero() && !contains(parent.Pos(), sp) {
			t.Errorf("%s span %v escapes %s span %v in %q", kindName(n), sp, kindName(parent), parent.Pos(), sql)
		}
	})
	return nodes
}

func TestSpansAreConsistentAcrossCorpora(t *testing.T) {
	t.Parallel()

	total := 0
	for _, sql := range targetedSQL {
		total += checkSpans(t, sql)
	}
	for _, s := range loadCorpus(t) {
		total += checkSpans(t, s.sql)
	}
	data, err := os.ReadFile("testdata/repo_sql_corpus.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range strings.Split(string(data), "\n----8<----\n") {
		if chunk = strings.TrimSpace(chunk); chunk != "" {
			total += checkSpans(t, chunk)
		}
	}
	if total < 50000 {
		t.Fatalf("only %d spans checked; the walk is not reaching the tree", total)
	}
}

func TestSpansUseByteOffsetsAndRuneColumns(t *testing.T) {
	t.Parallel()

	// 'é' and '日本' are 2 and 3 bytes; the column counts runes, the offset bytes.
	sql := "SELECT 'é日本', zed\nFROM t"
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatal(err)
	}
	q := st.(*ast.SelectStmt).Query().(*ast.SelectQuery)
	col := q.Items()[1].(*ast.SelectExpr).Expr()
	sp := col.Pos()
	if got := sql[sp.Start.Offset:sp.End.Offset]; got != "zed" {
		t.Fatalf("span text = %q, want zed", got)
	}
	if sp.Start.Line != 1 || sp.Start.Column != 14 {
		t.Fatalf("zed starts at %d:%d, want 1:14 (rune column)", sp.Start.Line, sp.Start.Column)
	}
	from := q.From()[0].Pos()
	if from.Start.Line != 2 || from.Start.Column != 5 || sql[from.Start.Offset:from.End.Offset] != "t" {
		t.Fatalf("table span = %+v %q", from, sql[from.Start.Offset:from.End.Offset])
	}
	if stmt := st.Pos(); stmt.Start.Offset != 0 || stmt.End.Offset != len(sql) {
		t.Fatalf("statement span = %+v, want [0,%d)", stmt, len(sql))
	}
}

func TestUnsupportedErrorCarriesPosition(t *testing.T) {
	t.Parallel()

	_, err := parse.ParseSQL("SELECT 1;\n  SET autocommit = ON")
	uErr, ok := err.(*parse.UnsupportedSyntaxError)
	if !ok {
		t.Fatalf("got %T (%v), want *UnsupportedSyntaxError", err, err)
	}
	if uErr.Span.Start.Line != 2 || uErr.Span.Start.Column != 2 {
		t.Fatalf("error position = %d:%d, want 2:2", uErr.Span.Start.Line, uErr.Span.Start.Column)
	}
	if want := fmt.Sprintf("unsupported SQL syntax at 2:2 (%s)", uErr.Rule); !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("error text = %q, want prefix %q", err, want)
	}
}

// TestParseAPIHasNoANTLR checks that no exported declaration of package parse
// mentions an ANTLR type; the generated parser stays an implementation detail.
func TestParseAPIHasNoANTLR(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	exported, files := 0, 0
	mentionsANTLR := func(n goast.Node) bool {
		found := false
		goast.Inspect(n, func(x goast.Node) bool {
			if sel, ok := x.(*goast.SelectorExpr); ok {
				if id, ok := sel.X.(*goast.Ident); ok && (id.Name == "antlr" || id.Name == "antlrgen") {
					found = true
				}
			}
			return !found
		})
		return found
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		files++
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *goast.FuncDecl:
				if !d.Name.IsExported() || d.Recv != nil && !goast.IsExported(recvName(d)) {
					continue
				}
				exported++
				if mentionsANTLR(d.Type) {
					t.Errorf("%s: exported func %s exposes an ANTLR type", e.Name(), d.Name.Name)
				}
			case *goast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*goast.TypeSpec); ok && ts.Name.IsExported() {
						exported++
						if mentionsANTLR(ts) {
							t.Errorf("%s: exported type %s exposes an ANTLR type", e.Name(), ts.Name.Name)
						}
					}
				}
			}
		}
	}
	if files == 0 || exported == 0 {
		t.Fatalf("scanned %d files and %d exported declarations; nothing was checked", files, exported)
	}
}

func recvName(d *goast.FuncDecl) string {
	t := d.Recv.List[0].Type
	if star, ok := t.(*goast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*goast.Ident); ok {
		return id.Name
	}
	return ""
}
