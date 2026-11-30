package ast_test

import (
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
)

// recvTypeName is the type of a method receiver or of a type-switch case as
// written: "T" or "*T". The pointer is kept, so a node whose methods are on *T
// but whose switch case names T (or the reverse) is not taken for covered.
func recvTypeName(e goast.Expr) string {
	star := ""
	if s, ok := e.(*goast.StarExpr); ok {
		e, star = s.X, "*"
	}
	if id, ok := e.(*goast.Ident); ok {
		return star + id.Name
	}
	return ""
}

func TestRecvTypeNameKeepsThePointer(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{"T": "T", "*T": "*T", "pkg.T": "", "[]T": ""} {
		e, err := parser.ParseExpr(src)
		if err != nil {
			t.Fatal(err)
		}
		if got := recvTypeName(e); got != want {
			t.Errorf("recvTypeName(%s) = %q, want %q", src, got, want)
		}
	}
}

// nodeTypesInSource returns every type of the package that has both Pos and
// formatTo methods, which is exactly the method set of ast.Node.
func nodeTypesInSource(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob: %v (%d files)", err, len(files))
	}
	methods := map[string]map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*goast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			if tn := recvTypeName(fd.Recv.List[0].Type); tn != "" {
				if methods[tn] == nil {
					methods[tn] = map[string]bool{}
				}
				methods[tn][fd.Name.Name] = true
			}
		}
	}
	var out []string
	for tn, ms := range methods {
		if ms["Pos"] && ms["formatTo"] {
			out = append(out, tn)
		}
	}
	sort.Strings(out)
	return out
}

// handledTypesInSource returns the types named by the cases of the type
// switches in inspect*.go.
func handledTypesInSource(t *testing.T) []string {
	t.Helper()
	files, _ := filepath.Glob("inspect*.go")
	fset := token.NewFileSet()
	seen := map[string]bool{}
	switches := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		goast.Inspect(f, func(n goast.Node) bool {
			ts, ok := n.(*goast.TypeSwitchStmt)
			if !ok {
				return true
			}
			switches++
			for _, c := range ts.Body.List {
				for _, e := range c.(*goast.CaseClause).List {
					if tn := recvTypeName(e); tn != "" {
						seen[tn] = true
					}
				}
			}
			return true
		})
	}
	if switches == 0 {
		t.Fatal("no type switch found in inspect*.go")
	}
	out := make([]string, 0, len(seen))
	for tn := range seen {
		out = append(out, tn)
	}
	sort.Strings(out)
	return out
}

// TestInspectCoversEveryNodeType fails when a type that implements Node (has
// Pos and formatTo) is not handled by an Inspect type switch, and when
// Inspect handles a type that is not a Node.
func TestInspectCoversEveryNodeType(t *testing.T) {
	t.Parallel()
	nodes, handled := nodeTypesInSource(t), handledTypesInSource(t)
	if len(nodes) < 80 {
		t.Fatalf("found only %d node types in the package source; the scan is broken", len(nodes))
	}
	for _, n := range nodes {
		if !slices.Contains(handled, n) {
			t.Errorf("node type %s has no case in the Inspect type switches (inspect*.go)", n)
		}
	}
	for _, h := range handled {
		if !slices.Contains(nodes, h) {
			t.Errorf("Inspect handles %s, which is not a Node (needs Pos and formatTo)", h)
		}
	}
}

// foreignNode implements Node through embedding, as a type added without
// Inspect support would.
type foreignNode struct{ ast.Node }

func TestInspectPanicsOnUnknownNodeType(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("Inspect did not panic on an unhandled node type")
		} else if msg, _ := r.(string); !strings.Contains(msg, "foreignNode") {
			t.Fatalf("panic = %v, want the type named", r)
		}
	}()
	ast.Inspect(foreignNode{}, func(ast.Node) bool { return true })
}

func TestInspectNilAndPruning(t *testing.T) {
	t.Parallel()
	ast.Inspect(nil, func(ast.Node) bool { t.Fatal("visited nil"); return true })

	sp := func(s, e int) ast.Span { return ast.Span{Start: ast.Position{Offset: s}, End: ast.Position{Offset: e}} }
	col := func(name string, s, e int) *ast.ColumnRefExpr {
		return ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: ast.NewQualifiedName(sp(s, e), ast.NewIdent(name, false)), Span: sp(s, e)})
	}
	bin := ast.NewBinaryExpr(ast.BinaryExprParams{Op: ast.OpAdd, Left: col("a", 1, 2), Right: col("b", 5, 6), Span: sp(1, 6)})
	root := ast.NewParenExpr(ast.ParenExprParams{Inner: bin, Span: sp(0, 7)})

	var order []string
	ast.Inspect(root, func(n ast.Node) bool {
		order = append(order, fmt.Sprintf("%T", n))
		return true
	})
	want := []string{"*ast.ParenExpr", "*ast.BinaryExpr", "*ast.ColumnRefExpr", "ast.QualifiedName", "*ast.ColumnRefExpr", "ast.QualifiedName"}
	if !slices.Equal(order, want) {
		t.Fatalf("visit order = %v, want %v", order, want)
	}

	order = nil
	ast.Inspect(root, func(n ast.Node) bool {
		order = append(order, fmt.Sprintf("%T", n))
		_, isBin := n.(*ast.BinaryExpr)
		return !isBin
	})
	if len(order) != 2 {
		t.Fatalf("pruned walk visited %v, want only the paren and the binary expression", order)
	}
	if kids := ast.Children(root); len(kids) != 1 || kids[0] != ast.Node(bin) {
		t.Fatalf("Children(paren) = %v, want [bin]", kids)
	}
}
