package planner

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// groupingObserver is a test's hook on the grouping check. The planner's own code
// never installs one and never reads it but where the check tells it of its verdict,
// so that nothing in production depends on a test's oracle being there: this guard
// lists the uses of the name in the production source, and the only ones are its
// declaration and the Load in checkGrouping.

// observerUse is one use of the name in a source: the function it is in
// (<package> for a declaration), and the method called on it, "decl" for the
// declaration and "bare" for any other mention of it, such as its address.
type observerUse struct{ file, fn, what string }

// scanObserverUses is the uses of groupingObserver in the Go source src, named file.
func scanObserverUses(file, src string) ([]observerUse, error) {
	return scanUsesOf("groupingObserver", file, src)
}

// scanUsesOf is the uses of the name in the Go source src, named file.
func scanUsesOf(observer, file, src string) ([]observerUse, error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		return nil, err
	}
	var uses []observerUse
	for _, d := range f.Decls {
		fn := "<package>"
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
		}
		seen := map[*ast.Ident]bool{}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for _, name := range n.Names {
					if name.Name == observer {
						seen[name] = true
						uses = append(uses, observerUse{file, fn, "decl"})
					}
				}
			case *ast.SelectorExpr:
				if id, ok := n.X.(*ast.Ident); ok && id.Name == observer {
					seen[id] = true
					uses = append(uses, observerUse{file, fn, n.Sel.Name})
				}
			case *ast.Ident:
				if n.Name == observer && !seen[n] {
					uses = append(uses, observerUse{file, fn, "bare"})
				}
			}
			return true
		})
	}
	return uses, nil
}

func TestOnlyTheGroupingCheckReadsTheGroupingObserver(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatalf("read planner sources: %v", err)
	}
	var uses []observerUse
	files := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := fs.ReadFile(plannerSources, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		files++
		found, err := scanObserverUses(e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		uses = append(uses, found...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	want := []observerUse{
		{"logical_pred_groupby.go", "<package>", "decl"},
		{"logical_pred_groupby.go", "checkGrouping", "Load"},
	}
	if !slices.Equal(sortedUses(uses), sortedUses(want)) {
		t.Errorf("production source uses groupingObserver as %v, want only %v: the observer is the tests', so it is never stored, swapped or read anywhere else", uses, want)
	}
}

func sortedUses(uses []observerUse) []observerUse {
	out := slices.Clone(uses)
	slices.SortFunc(out, func(a, b observerUse) int {
		return strings.Compare(a.file+a.fn+a.what, b.file+b.fn+b.what)
	})
	return out
}

// The scan finds the declaration, each method called on the name, whatever function
// it is in, and any other mention of it.
func TestGroupingObserverScanFindsEachUse(t *testing.T) {
	t.Parallel()
	uses, err := scanObserverUses("x.go", `package p

var groupingObserver atomic.Pointer[func()]

func a() { groupingObserver.Store(&f) }

func b() { _ = groupingObserver.Load() }

func c() { groupingObserver.Swap(nil); groupingObserver.CompareAndSwap(nil, nil) }

func d() { p := &groupingObserver; _ = p }

func e() { other.Store(&f); groupingObserverish.Store(&f) }

var (
	x, groupingObserver2 int
)
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []observerUse{
		{"x.go", "<package>", "decl"},
		{"x.go", "a", "Store"},
		{"x.go", "b", "Load"},
		{"x.go", "c", "Swap"},
		{"x.go", "c", "CompareAndSwap"},
		{"x.go", "d", "bare"},
	}
	if !slices.Equal(uses, want) {
		t.Errorf("uses %v, want %v", uses, want)
	}
	if _, err := scanObserverUses("bad.go", "package"); err == nil {
		t.Error("a source that does not parse was scanned")
	}
}
