// Package publicdoc requires a doc comment on every exported top-level
// declaration of a public package. A package is public when its import path is
// under fdb.dev/pkg/ (IsPublicImportPath). internal/pkgmanifest enforces that
// this rule selects exactly the "public" class of packages.txt (every pkg/
// package is public, no internal path is), and sync_test.go pins the
// equivalence. The analyzer deliberately does not read the manifest: nogo links
// every analyzer into one binary, so a manifest dependency would relink nogo and
// re-run it on every package whenever a package is added or removed.
//
// Checked: exported functions, methods on exported types, types, constants and
// variables (a doc comment on a grouped const/var declaration covers its
// specs). Not checked: struct fields, interface methods, package comments,
// _test.go files and generated files (ast.IsGenerated).
//
// Baseline semantics: baseline.txt lists the exported symbols that were
// undocumented when the gate was introduced. A symbol in the baseline may
// stay undocumented; any other undocumented exported symbol fails the build.
// An entry whose symbol has since been documented (or removed) is tolerated:
// stale entries are never an error, so documenting a symbol cannot break the
// build. The baseline is frozen: sync_test.go holds the exact allowed set
// (frozenBaseline) and requires baseline.txt to equal it, so adding, swapping
// or re-filling an entry needs a reviewed edit to both files, and every prune
// (`just publicdoc-prune`) must also shrink frozenBaseline. The drain-to-zero
// step deletes baseline.txt.
package publicdoc

import (
	"bufio"
	_ "embed"
	"fmt"
	"go/ast"
	"go/token"
	"sort"
	"strings"

	"golang.org/x/tools/go/analysis"
)

//go:embed baseline.txt
var baselineText string

// Analyzer is the nogo entry point: the public-path rule and the shipped
// baseline.
var Analyzer = newAnalyzer(IsPublicImportPath, mustBaseline())

// IsPublicImportPath reports whether importPath names a public package: under
// fdb.dev/pkg/, without an internal path segment, and not an external test
// package (_test suffix).
func IsPublicImportPath(importPath string) bool {
	rest, ok := strings.CutPrefix(importPath, "fdb.dev/pkg/")
	if !ok || rest == "" || strings.HasSuffix(importPath, "_test") {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "internal" {
			return false
		}
	}
	return true
}

func mustBaseline() map[string]bool {
	set, err := ParseBaseline(baselineText)
	if err != nil {
		panic("publicdoc: " + err.Error())
	}
	return set
}

func newAnalyzer(public func(string) bool, baseline map[string]bool) *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: "publicdoc",
		Doc:  "requires doc comments on exported declarations of public packages (existing gaps are baselined)",
		Run: func(pass *analysis.Pass) (any, error) {
			return nil, run(pass, public, baseline)
		},
	}
}

// Decl is an exported top-level declaration without a doc comment.
type Decl struct {
	Kind string // func, method, type, const or var
	Name string // Name, or Recv.Name for a method
	Pos  token.Pos
	End  token.Pos
}

// Key is the baseline identity of a declaration within a package.
func (d Decl) Key(pkgPath string) string { return pkgPath + "\t" + d.Kind + "\t" + d.Name }

func run(pass *analysis.Pass, public func(string) bool, baseline map[string]bool) error {
	if pass.Pkg == nil || !public(pass.Pkg.Path()) {
		return nil
	}
	pkgPath := pass.Pkg.Path()
	for _, file := range pass.Files {
		if ast.IsGenerated(file) || strings.HasSuffix(pass.Fset.Position(file.Package).Filename, "_test.go") {
			continue
		}
		for _, d := range Undocumented(file) {
			if baseline[d.Key(pkgPath)] {
				continue
			}
			pass.Report(analysis.Diagnostic{
				Pos: d.Pos,
				End: d.End,
				Message: fmt.Sprintf("exported %s %s of public package %s has no doc comment; add one "+
					"(internal/linters/publicdoc/baseline.txt only tolerates symbols that were undocumented before the gate)",
					d.Kind, d.Name, pkgPath),
			})
		}
	}
	return nil
}

// Undocumented lists the exported top-level declarations of file that have no
// doc comment, in source order.
func Undocumented(file *ast.File) []Decl {
	var out []Decl
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if !d.Name.IsExported() || d.Doc != nil {
				continue
			}
			kind, name := "func", d.Name.Name
			if d.Recv != nil {
				base := receiverBase(d.Recv)
				if base == nil || !base.IsExported() {
					continue
				}
				kind, name = "method", base.Name+"."+d.Name.Name
			}
			out = append(out, Decl{kind, name, d.Name.Pos(), d.Name.End()})
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts := spec.(*ast.TypeSpec)
					if ts.Name.IsExported() && ts.Doc == nil && d.Doc == nil {
						out = append(out, Decl{"type", ts.Name.Name, ts.Name.Pos(), ts.Name.End()})
					}
				}
			case token.CONST, token.VAR:
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					if vs.Doc != nil || d.Doc != nil {
						continue
					}
					for _, n := range vs.Names {
						if n.IsExported() {
							out = append(out, Decl{strings.ToLower(d.Tok.String()), n.Name, n.Pos(), n.End()})
						}
					}
				}
			}
		}
	}
	return out
}

func receiverBase(recv *ast.FieldList) *ast.Ident {
	if recv == nil || len(recv.List) == 0 {
		return nil
	}
	e := recv.List[0].Type
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// ParseBaseline parses baseline text: "importpath<TAB>kind<TAB>name" lines,
// sorted and unique, with #-comments and blank lines ignored.
func ParseBaseline(text string) (map[string]bool, error) {
	set := map[string]bool{}
	prev := ""
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[0] == "" || f[2] == "" {
			return nil, fmt.Errorf("baseline.txt:%d: want \"importpath<TAB>kind<TAB>name\", got %q", n, line)
		}
		switch f[1] {
		case "func", "method", "type", "const", "var":
		default:
			return nil, fmt.Errorf("baseline.txt:%d: unknown kind %q", n, f[1])
		}
		if line <= prev {
			return nil, fmt.Errorf("baseline.txt:%d: not sorted/unique at %q", n, line)
		}
		prev = line
		set[line] = true
	}
	return set, sc.Err()
}

// FormatBaseline renders keys (as returned by Decl.Key) as baseline text.
func FormatBaseline(keys []string) string {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	var b strings.Builder
	b.WriteString(baselineHeader)
	for _, k := range sorted {
		b.WriteString(k + "\n")
	}
	return b.String()
}

const baselineHeader = `# Exported symbols of public packages that had no doc comment when the publicdoc
# gate was introduced. "importpath<TAB>kind<TAB>name" (methods are Recv.Name).
# A listed symbol may stay undocumented; stale entries (now documented or
# removed) are tolerated. Never add a line: document the symbol instead.
# Prune with: just publicdoc-prune
`
