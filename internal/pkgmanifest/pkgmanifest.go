// Package pkgmanifest is the explicit, checked-in classification of every Go
// package directory in the repository (packages.txt) together with the checks
// that keep it complete. The manifest is the single source of truth for which
// packages are public API: the publicdoc analyzer and the exported-API snapshot
// both read it.
//
// packages.txt has one tab-separated "class<TAB>directory" line per package,
// sorted by directory. Directories are slash-separated and relative to the
// repository root ("." is the root package). A standalone nested module (its
// own go.mod) is one "nested-module" line; its packages are not listed.
package pkgmanifest

import (
	"bufio"
	_ "embed"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// ModulePath is the main module's import path prefix.
const ModulePath = "fdb.dev"

// Class says what a package is for.
type Class string

// The package classes. Every manifest entry has exactly one.
const (
	// Public is importable API for library users (everything under pkg/).
	Public Class = "public"
	// Internal is non-public library code (internal/ trees).
	Internal Class = "internal"
	// Generated is a package whose Go code is generated (protobuf, ANTLR, wire types).
	Generated Class = "generated"
	// Test is a test suite or test-support/harness library (tests/, conformance/, internal/testutil/...).
	Test Class = "test"
	// Bench is a benchmark package (bench/).
	Bench Class = "bench"
	// Tool is an executable or build/lint tool (cmd/, tools/, internal/linters/, the root package).
	Tool Class = "tool"
	// Example is user-facing example code (example/).
	Example Class = "example"
	// Layer is an application layer built on the public APIs (layers/otel).
	Layer Class = "layer"
	// NestedModule is a standalone module with its own go.mod; its packages are not enumerated.
	NestedModule Class = "nested-module"
)

// Classes lists every valid class.
var Classes = []Class{Public, Internal, Generated, Test, Bench, Tool, Example, Layer, NestedModule}

// Entry is one manifest line.
type Entry struct {
	Class Class
	Dir   string
}

//go:embed packages.txt
var embedded string

// Load returns the checked-in manifest.
func Load() ([]Entry, error) { return Parse(embedded) }

// Parse parses manifest text. Blank lines and #-comments are ignored.
func Parse(text string) ([]Entry, error) {
	var out []Entry
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		class, dir, ok := strings.Cut(line, "\t")
		if !ok || class == "" || dir == "" || strings.ContainsAny(dir, " \t") {
			return nil, fmt.Errorf("packages.txt:%d: want \"class<TAB>dir\", got %q", n, line)
		}
		out = append(out, Entry{Class: Class(class), Dir: dir})
	}
	return out, sc.Err()
}

// Format renders entries in manifest form (sorted by directory) under header.
func Format(header string, entries []Entry) string {
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Dir < sorted[j].Dir })
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(header, "\n"), "\n") {
		b.WriteString("# " + l + "\n")
	}
	for _, e := range sorted {
		b.WriteString(string(e.Class) + "\t" + e.Dir + "\n")
	}
	return b.String()
}

// ImportPath is the import path of a repository-relative package directory.
func ImportPath(dir string) string {
	if dir == "." {
		return ModulePath
	}
	return ModulePath + "/" + dir
}

// PublicImportPaths returns the import paths of the manifest's public packages.
func PublicImportPaths() (map[string]bool, error) {
	entries, err := Load()
	if err != nil {
		return nil, err
	}
	return publicSet(entries), nil
}

func publicSet(entries []Entry) map[string]bool {
	out := map[string]bool{}
	for _, e := range entries {
		if e.Class == Public {
			out[ImportPath(e.Dir)] = true
		}
	}
	return out
}

// Package is a Go package directory found in the source tree.
type Package struct {
	Dir       string // slash-separated, relative to the root; "." for the root
	NonTest   int    // non-test .go files
	Generated int    // non-test .go files carrying a "Code generated ... DO NOT EDIT." header
}

// Walk finds every Go package directory under root: directories with a .go
// file (testdata, hidden, underscore-prefixed, bazel-* and .bazelignore'd trees
// excluded). A subdirectory with its own go.mod is a nested module: it is
// returned in nested and not descended into.
func Walk(root string) (pkgs []Package, nested []string, err error) {
	ignored := bazelIgnore(root)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel != "." {
			if _, serr := os.Stat(filepath.Join(p, "go.mod")); serr == nil {
				nested = append(nested, rel)
				return filepath.SkipDir
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
				name == "testdata" || name == "node_modules" ||
				(strings.HasPrefix(name, "bazel-") && !strings.Contains(rel, "/")) || ignored[rel] {
				return filepath.SkipDir
			}
		}
		pkg, has, perr := scanDir(p)
		if perr != nil {
			return perr
		}
		if has {
			pkg.Dir = rel
			pkgs = append(pkgs, pkg)
		}
		return nil
	})
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].Dir < pkgs[j].Dir })
	sort.Strings(nested)
	return pkgs, nested, err
}

func bazelIgnore(root string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(root, ".bazelignore"))
	if err != nil {
		return out
	}
	for _, l := range strings.Split(string(data), "\n") {
		l = strings.Trim(strings.TrimSpace(l), "/")
		if l != "" && !strings.HasPrefix(l, "#") {
			out[l] = true
		}
	}
	return out
}

func scanDir(dir string) (Package, bool, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return Package{}, false, err
	}
	var pkg Package
	found := false
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			continue
		}
		found = true
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		pkg.NonTest++
		f, perr := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, n), nil, parser.PackageClauseOnly|parser.ParseComments)
		if perr != nil {
			return Package{}, false, perr
		}
		if ast.IsGenerated(f) {
			pkg.Generated++
		}
	}
	return pkg, found, nil
}

// Suggest proposes a class for a package not yet in the manifest. It is a
// starting point for a human edit, not a substitute for one.
func Suggest(p Package) Class {
	d := p.Dir
	has := func(prefix string) bool { return d == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(d, prefix) }
	switch {
	case has("pkg/"):
		return Public
	case p.NonTest > 0 && p.Generated*2 > p.NonTest:
		return Generated
	case has("tests/"), d == "conformance", d == "infra", has("internal/testutil/"), has("internal/testinstruments/"),
		has("internal/simfdb/"), has("internal/relational/conformance/"), has("internal/relational/sqltest/"),
		has("internal/recordlayer/chaos/"), has("internal/recordlayer/keystoretest/"), has("internal/fdbgo/bindingtest/"),
		has("internal/relational/connknob/"), has("internal/relational/queryfixtures/"), has("internal/relational/simgate/"):
		return Test
	case has("bench/"):
		return Bench
	case has("example/"):
		return Example
	case has("layers/"):
		return Layer
	case has("cmd/"), has("tools/"), has("internal/linters/"), d == ".":
		return Tool
	case has("internal/"):
		return Internal
	}
	return Internal
}

// Validate checks the manifest on its own: syntax-level invariants and the
// class-versus-location rules (every pkg/ package is public and nothing under
// internal/ or a nested internal/ can be).
func Validate(entries []Entry) []string {
	var probs []string
	valid := map[Class]bool{}
	for _, c := range Classes {
		valid[c] = true
	}
	seen := map[string]bool{}
	prev := ""
	for _, e := range entries {
		switch {
		case !valid[e.Class]:
			probs = append(probs, fmt.Sprintf("%s: unknown class %q", e.Dir, e.Class))
		case e.Dir != path.Clean(e.Dir) || strings.HasPrefix(e.Dir, "/") || strings.HasPrefix(e.Dir, "../") || strings.Contains(e.Dir, "\\"):
			probs = append(probs, fmt.Sprintf("%s: not a clean repo-relative slash path", e.Dir))
		}
		if seen[e.Dir] {
			probs = append(probs, fmt.Sprintf("%s: listed twice", e.Dir))
		}
		seen[e.Dir] = true
		if e.Dir < prev {
			probs = append(probs, fmt.Sprintf("%s: out of order (manifest is sorted by directory)", e.Dir))
		}
		prev = e.Dir

		underPkg := e.Dir == "pkg" || strings.HasPrefix(e.Dir, "pkg/")
		internalSeg := e.Dir == "internal" || strings.HasPrefix(e.Dir, "internal/") ||
			strings.HasSuffix(e.Dir, "/internal") || strings.Contains(e.Dir, "/internal/")
		switch {
		case e.Class == Public && !underPkg:
			probs = append(probs, fmt.Sprintf("%s: public packages live under pkg/", e.Dir))
		case e.Class == Public && internalSeg:
			probs = append(probs, fmt.Sprintf("%s: a path with an internal segment cannot be public", e.Dir))
		case underPkg && e.Class != Public:
			probs = append(probs, fmt.Sprintf("%s: every pkg/ package is public API, not %q (move it under internal/ instead)", e.Dir, e.Class))
		case e.Class == NestedModule && strings.Contains(e.Dir, "internal"):
			probs = append(probs, fmt.Sprintf("%s: nested module under an internal path", e.Dir))
		}
	}
	return probs
}

// Check compares the manifest with the packages and nested modules found in
// the source tree: every found directory must be listed with a matching kind
// of entry, and every entry must still exist. An empty population is itself a
// failure, so a broken walk cannot pass vacuously.
func Check(entries []Entry, pkgs []Package, nested []string) []string {
	var probs []string
	if len(pkgs) == 0 {
		probs = append(probs, "the source-tree walk found no Go packages (empty population)")
	}
	listed := map[string]Class{}
	for _, e := range entries {
		listed[e.Dir] = e.Class
	}
	found := map[string]bool{}
	for _, p := range pkgs {
		found[p.Dir] = true
		c, ok := listed[p.Dir]
		switch {
		case !ok:
			probs = append(probs, fmt.Sprintf("package %s is not in the manifest; add %q", p.Dir, string(Suggest(p))+"\t"+p.Dir))
		case c == NestedModule:
			probs = append(probs, fmt.Sprintf("%s is listed as a nested module but has no go.mod", p.Dir))
		}
	}
	for _, n := range nested {
		found[n] = true
		c, ok := listed[n]
		switch {
		case !ok:
			probs = append(probs, fmt.Sprintf("nested module %s is not in the manifest; add %q", n, string(NestedModule)+"\t"+n))
		case c != NestedModule:
			probs = append(probs, fmt.Sprintf("%s has its own go.mod, so its class must be %q, not %q", n, NestedModule, c))
		}
	}
	for _, e := range entries {
		if !found[e.Dir] {
			probs = append(probs, fmt.Sprintf("manifest entry %q no longer exists in the source tree; remove or fix it", string(e.Class)+"\t"+e.Dir))
		}
	}
	sort.Strings(probs)
	return probs
}

// RepoRoot locates the repository root. `bazel run` provides
// BUILD_WORKSPACE_DIRECTORY. Under `bazel test` the staged //:MODULE.bazel
// runfiles symlink resolves to the real tree (tests using this need
// local = True and tags = ["external"] so the workspace is readable and a
// cached pass cannot hide an edit outside the package). Otherwise it walks up
// from the working directory.
func RepoRoot() (string, error) {
	if ws := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); ws != "" {
		return ws, nil
	}
	if sd, ws := os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"); sd != "" && ws != "" {
		real, err := filepath.EvalSymlinks(filepath.Join(sd, ws, "MODULE.bazel"))
		if err != nil {
			return "", fmt.Errorf("resolving //:MODULE.bazel runfiles symlink: %w", err)
		}
		return checkRoot(filepath.Dir(real))
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "MODULE.bazel")); err == nil {
			return checkRoot(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("MODULE.bazel not found walking up from the working directory")
		}
		dir = parent
	}
}

func checkRoot(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return "", fmt.Errorf("resolved root %s has no go.mod: %w", dir, err)
	}
	return dir, nil
}
