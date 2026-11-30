package parse_test

import (
	"reflect"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
)

// identsOf returns every ast.Ident reachable from n through its zero-argument
// accessors (single, pointer, slice and qualified-name parts).
func identsOf(n positioned) []ast.Ident {
	var out []ast.Ident
	walk(n, func(_, node positioned) {
		out = append(out, nodeIdents(node)...)
	})
	return out
}

func nodeIdents(n positioned) []ast.Ident {
	var out []ast.Ident
	v := reflect.ValueOf(n)
	for i := 0; i < v.NumMethod(); i++ {
		if v.Type().Method(i).Type.NumIn() != 1 {
			continue
		}
		for _, res := range v.Method(i).Call(nil) {
			out = append(out, identsIn(res)...)
		}
	}
	return out
}

var identType = reflect.TypeFor[ast.Ident]()

// identsIn extracts the identifiers held by one accessor result.
func identsIn(v reflect.Value) []ast.Ident {
	switch {
	case v.Type() == identType:
		return []ast.Ident{v.Interface().(ast.Ident)}
	case v.Kind() == reflect.Pointer && !v.IsNil() && v.Type().Elem() == identType:
		return []ast.Ident{v.Elem().Interface().(ast.Ident)}
	case v.Kind() == reflect.Slice && v.Type().Elem() == identType:
		var out []ast.Ident
		for i := range v.Len() {
			out = append(out, v.Index(i).Interface().(ast.Ident))
		}
		return out
	}
	return nil
}

// TestFromIdentMatchesFromUidContext checks, for every identifier the AST
// lowers out of the corpora, that FromIdent returns what FromUidContext reads
// from the uid the identifier was lowered from, for both case modes.
func TestFromIdentMatchesFromUidContext(t *testing.T) {
	t.Parallel()
	stmts := append(loadCorpus(t), loadYamlCorpus(t, conformanceCorpusSubdir)...)
	checked, unmatched := 0, 0
	for _, s := range stmts {
		root, err := parser.Parse(s.sql)
		if err != nil {
			continue
		}
		st, err := parse.ParseSQL(s.sql)
		if err != nil {
			continue
		}
		uids := map[string]antlrgen.IUidContext{}
		var collect func(antlr.Tree)
		collect = func(n antlr.Tree) {
			if u, ok := n.(antlrgen.IUidContext); ok {
				uids[u.GetText()] = u
			}
			for i := range n.GetChildCount() {
				collect(n.GetChild(i))
			}
		}
		collect(root)
		for _, id := range identsOf(st) {
			u, ok := uids[id.String()]
			if !ok {
				unmatched++ // upper-cased function and type names are not uids
				continue
			}
			for _, cs := range []bool{false, true} {
				if got, want := semantic.FromIdent(id, cs), semantic.FromUidContext(u, cs); got != want {
					t.Fatalf("FromIdent(%+v, %v) = %+v, FromUidContext = %+v in %q", id, cs, got, want, s.sql)
				}
			}
			checked++
		}
	}
	t.Logf("%d identifiers checked against their uid, %d lowered from other tokens", checked, unmatched)
	if checked < 20000 {
		t.Errorf("only %d identifiers checked; the corpus population is too small to be meaningful", checked)
	}
}

// The identifier shapes the corpus may thin out on.
func TestFromIdentSpellings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		id   ast.Ident
		want semantic.Identifier
	}{
		{ast.NewIdent("abc", false), semantic.New("abc", false)},
		{ast.NewIdent("ÄbC", false), semantic.New("ÄbC", false)},
		{ast.NewIdent("Q x", true), semantic.New("\"Q x\"", false)},
		{ast.NewIdent("é", true), semantic.New("\"é\"", false)},
		{ast.NewIdent("a", true), semantic.New("\"a\"", false)},
		{ast.NewIdent("", true), semantic.New("\"\"", false)},
		{ast.NewIdent("", false), semantic.Identifier{}},
		{ast.NewIdent("it's", true), semantic.New("\"it's\"", false)},
	} {
		for _, cs := range []bool{false, true} {
			want := c.want
			if !c.id.Quoted && c.id.Name != "" {
				want = semantic.New(c.id.Name, cs)
			}
			if got := semantic.FromIdent(c.id, cs); got != want {
				t.Errorf("FromIdent(%+v, %v) = %+v, want %+v", c.id, cs, got, want)
			}
		}
	}
	if got := semantic.FromIdent(ast.NewIdent("a", true), false); !got.WasQuoted() || got.Name() != "a" {
		t.Errorf("quoted identifier lost its flag: %+v", got)
	}
}
