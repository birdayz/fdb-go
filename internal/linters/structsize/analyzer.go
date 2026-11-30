// Package structsize is a nogo analyzer that caps structural complexity of
// production Go code: a file may not exceed MaxFileLines lines and a top-level
// function or method may not exceed MaxFuncLines lines.
//
// The caps are hard limits with no allowlist: the baseline was zero when the
// analyzer landed, so any violation is a regression to fix by splitting the file
// or decomposing the function, never by adding an exception.
//
// Scope is the production population: packages under fdb.dev/{pkg,internal,cmd,
// layers,tools,fdb,recordlayer,relational}. *_test.go files and generated files
// (ast.IsGenerated) are exempt.
package structsize

import (
	"go/ast"
	"path"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	// MaxFileLines is the maximum number of lines in a production source file.
	MaxFileLines = 800
	// MaxFuncLines is the maximum number of lines, from the func keyword to the
	// closing brace, in a top-level function or method.
	MaxFuncLines = 120
)

const modulePath = "fdb.dev"

// populationRoots are the top-level directories whose packages are checked.
// fdb, recordlayer and relational are the planned public paths.
var populationRoots = []string{
	"pkg",
	"internal",
	"cmd",
	"layers",
	"tools",
	"fdb",
	"recordlayer",
	"relational",
}

// Analyzer is the nogo entry point.
var Analyzer = &analysis.Analyzer{
	Name: "structsize",
	Doc:  "caps production files at 800 lines and top-level functions at 120 lines; test and generated files are exempt",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	if pass.Pkg == nil || !inPopulation(normalizePkgPath(pass.Pkg.Path())) {
		return nil, nil
	}
	for _, file := range pass.Files {
		tf := pass.Fset.File(file.Pos())
		if tf == nil || strings.HasSuffix(tf.Name(), "_test.go") || ast.IsGenerated(file) {
			continue
		}
		if n := tf.LineCount(); n > MaxFileLines {
			pass.Reportf(file.Package, "file has %d lines (max %d); split it", n, MaxFileLines)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			n := pass.Fset.Position(fn.End()).Line - pass.Fset.Position(fn.Pos()).Line + 1
			if n > MaxFuncLines {
				pass.Reportf(fn.Pos(), "function %s has %d lines (max %d); decompose it", funcName(fn), n, MaxFuncLines)
			}
		}
	}
	return nil, nil
}

// funcName renders a function as Name or, for a method, Recv.Name.
func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	expr := ast.Unparen(fn.Recv.List[0].Type)
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = ast.Unparen(star.X)
	}
	switch idx := expr.(type) {
	case *ast.IndexExpr:
		expr = idx.X
	case *ast.IndexListExpr:
		expr = idx.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// normalizePkgPath strips external _test suffixes and maps unembedded Bazel
// go_test package paths (e.g. pkg/foo/foo_test) to fdb.dev/..., as archdeps does.
func normalizePkgPath(pkgPath string) string {
	if pkgPath == modulePath || strings.HasPrefix(pkgPath, modulePath+"/") {
		return strings.TrimSuffix(pkgPath, "_test")
	}
	for _, root := range populationRoots {
		if strings.HasPrefix(pkgPath, root+"/") {
			return modulePath + "/" + path.Dir(pkgPath)
		}
	}
	return strings.TrimSuffix(pkgPath, "_test")
}

func inPopulation(pkgPath string) bool {
	rest, ok := strings.CutPrefix(pkgPath, modulePath+"/")
	if !ok {
		return false
	}
	for _, root := range populationRoots {
		if rest == root || strings.HasPrefix(rest, root+"/") {
			return true
		}
	}
	return false
}
