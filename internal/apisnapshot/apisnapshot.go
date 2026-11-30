// Package apisnapshot renders the exported API of a Go package directory as
// stable text: the signature of every exported function, method, type, constant
// and variable, and nothing else. It works on syntax alone (no type checking, so
// it needs only the package's own files) and deliberately drops everything that
// is not API surface:
//
//   - doc comments, file names, positions and declaration order, so godoc edits
//     and pure file splits or moves leave the snapshot unchanged;
//   - receiver names, unexported struct fields, function bodies and the
//     arguments of var initialisers.
//
// Method sets are the methods declared on each exported type plus the embedded
// types and (sealing) unexported methods listed in its struct or interface body; methods promoted from a type in
// another package are not expanded (that would need type checking).
//
// Constants keep their value expression; a constant that relies on iota or on
// an implicit repetition is annotated with its iota index, so reordering a group
// changes the snapshot. Files are selected for linux/amd64 without cgo.
package apisnapshot

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Render returns the API snapshot of the package in dir (an absolute or
// working-directory-relative path), headed by importPath.
func Render(dir, importPath string) (string, error) {
	ctx := build.Context{GOOS: "linux", GOARCH: "amd64", Compiler: "gc", ReleaseTags: build.Default.ReleaseTags}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	r := &renderer{entries: map[string]string{}, fset: token.NewFileSet()}
	files := 0
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			continue
		}
		if ok, merr := ctx.MatchFile(dir, n); merr != nil || !ok {
			if merr != nil {
				return "", merr
			}
			continue
		}
		p := filepath.Join(dir, n)
		head, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return "", err
		}
		f, err := parser.ParseFile(r.fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return "", err
		}
		files++
		if err := r.file(f, ast.IsGenerated(head)); err != nil {
			return "", fmt.Errorf("%s: %w", n, err)
		}
	}
	if files == 0 {
		return "", fmt.Errorf("%s: no non-test Go files for linux/amd64", dir)
	}
	keys := make([]string, 0, len(r.entries))
	for k := range r.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("package " + importPath + "\n")
	for _, k := range keys {
		b.WriteString("\n" + r.entries[k] + "\n")
	}
	return b.String(), nil
}

type renderer struct {
	fset    *token.FileSet
	entries map[string]string // sort key -> text (no trailing newline)
}

func (r *renderer) add(key, text string) error {
	if _, dup := r.entries[key]; dup {
		return fmt.Errorf("%s declared twice", key)
	}
	r.entries[key] = text
	return nil
}

// str prints a node on one line with positions erased, so the output cannot
// depend on how the source was wrapped.
func str(n ast.Node) string {
	var b bytes.Buffer
	cfg := printer.Config{Mode: printer.UseSpaces, Tabwidth: 8}
	if err := cfg.Fprint(&b, token.NewFileSet(), n); err != nil {
		return fmt.Sprintf("<%v>", err)
	}
	return strings.Join(strings.Fields(strings.ReplaceAll(b.String(), "\n", " ")), " ")
}

func (r *renderer) file(f *ast.File, generated bool) error {
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if err := r.funcDecl(d); err != nil {
				return err
			}
		case *ast.GenDecl:
			var err error
			switch d.Tok {
			case token.TYPE:
				err = r.typeDecl(d, generated)
			case token.CONST:
				err = r.constDecl(d)
			case token.VAR:
				err = r.varDecl(d)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *renderer) funcDecl(d *ast.FuncDecl) error {
	if !d.Name.IsExported() {
		return nil
	}
	sig := strings.TrimPrefix(str(d.Type), "func")
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return r.add(d.Name.Name, "func "+d.Name.Name+sig)
	}
	recv := d.Recv.List[0].Type
	base := recvBase(recv)
	if base == "" || !ast.IsExported(base) {
		return nil
	}
	return r.add(base+"."+d.Name.Name, "func ("+str(recv)+") "+d.Name.Name+sig)
}

func recvBase(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		default:
			return ""
		}
	}
}

func (r *renderer) typeDecl(d *ast.GenDecl, generated bool) error {
	for _, s := range d.Specs {
		ts := s.(*ast.TypeSpec)
		if !ts.Name.IsExported() {
			continue
		}
		head := "type " + ts.Name.Name
		if ts.TypeParams != nil {
			head += typeParams(ts.TypeParams)
		}
		var text string
		switch t := ts.Type.(type) {
		case *ast.StructType:
			text = head + " struct" + structBody(t, generated)
			if ts.Assign.IsValid() {
				text = head + " = struct" + structBody(t, generated)
			}
		case *ast.InterfaceType:
			text = head + " interface" + interfaceBody(t)
			if ts.Assign.IsValid() {
				text = head + " = interface" + interfaceBody(t)
			}
		default:
			sep := " "
			if ts.Assign.IsValid() {
				sep = " = "
			}
			text = head + sep + str(ts.Type)
		}
		if err := r.add(ts.Name.Name, text); err != nil {
			return err
		}
	}
	return nil
}

func typeParams(fl *ast.FieldList) string {
	return "[" + strings.TrimSuffix(strings.TrimPrefix(str(&ast.FuncType{Params: fl}), "func("), ")") + "]"
}

func structBody(t *ast.StructType, generated bool) string {
	var lines []string
	for _, f := range t.Fields.List {
		tag := ""
		if f.Tag != nil && !generated {
			tag = " " + f.Tag.Value
		}
		if len(f.Names) == 0 { // embedded: its promoted members are part of the API
			lines = append(lines, "\t"+str(f.Type)+tag)
			continue
		}
		var names []string
		for _, n := range f.Names {
			if n.IsExported() {
				names = append(names, n.Name)
			}
		}
		if len(names) > 0 {
			lines = append(lines, "\t"+strings.Join(names, ", ")+" "+str(f.Type)+tag)
		}
	}
	if len(lines) == 0 {
		return " {}"
	}
	return " {\n" + strings.Join(lines, "\n") + "\n}"
}

func interfaceBody(t *ast.InterfaceType) string {
	var lines []string
	for _, f := range t.Methods.List {
		if len(f.Names) == 0 { // embedded interface or type-set element
			lines = append(lines, "\t"+str(f.Type))
			continue
		}
		if ft, ok := f.Type.(*ast.FuncType); ok {
			lines = append(lines, "\t"+f.Names[0].Name+strings.TrimPrefix(str(ft), "func"))
		}
	}
	if len(lines) == 0 {
		return " {}"
	}
	return " {\n" + strings.Join(lines, "\n") + "\n}"
}

func (r *renderer) constDecl(d *ast.GenDecl) error {
	var typ ast.Expr
	var vals []ast.Expr
	for i, s := range d.Specs {
		vs := s.(*ast.ValueSpec)
		inherited := false
		if len(vs.Values) > 0 {
			typ, vals = vs.Type, vs.Values
		} else {
			inherited = true
		}
		for j, n := range vs.Names {
			if !n.IsExported() {
				continue
			}
			text := "const " + n.Name
			if typ != nil {
				text += " " + str(typ)
			}
			if j < len(vals) {
				text += " = " + str(vals[j])
				if inherited || usesIota(vals[j]) {
					text += " /* iota=" + strconv.Itoa(i) + " */"
				}
			}
			if err := r.add(n.Name, text); err != nil {
				return err
			}
		}
	}
	return nil
}

func usesIota(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "iota" {
			found = true
		}
		return !found
	})
	return found
}

func (r *renderer) varDecl(d *ast.GenDecl) error {
	for _, s := range d.Specs {
		vs := s.(*ast.ValueSpec)
		for j, n := range vs.Names {
			if !n.IsExported() {
				continue
			}
			text := "var " + n.Name
			switch {
			case vs.Type != nil:
				text += " " + str(vs.Type)
			case len(vs.Values) == len(vs.Names):
				text += " = " + shorten(vs.Values[j])
			case len(vs.Values) == 1: // var a, b = f()
				text += " = " + shorten(vs.Values[0])
			}
			if err := r.add(n.Name, text); err != nil {
				return err
			}
		}
	}
	return nil
}

// shorten renders an untyped var initialiser without its arguments or body: the
// initialiser fixes the variable's type, its contents are not API.
func shorten(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.CallExpr:
		return str(x.Fun) + "(…)"
	case *ast.CompositeLit:
		if x.Type == nil {
			return "{…}"
		}
		return str(x.Type) + "{…}"
	case *ast.FuncLit:
		return str(x.Type) + " {…}"
	case *ast.UnaryExpr:
		return x.Op.String() + shorten(x.X)
	case *ast.ParenExpr:
		return "(" + shorten(x.X) + ")"
	}
	if s := str(e); len(s) <= 80 {
		return s
	}
	return "…"
}
