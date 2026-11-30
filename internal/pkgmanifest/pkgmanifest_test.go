package pkgmanifest

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite internal/pkgmanifest/packages.txt: keep existing classes, drop vanished directories, add new ones with Suggest's class (run via `bazelisk run //internal/pkgmanifest:pkgmanifest_test -- -update`, then review the diff)")

const header = `Explicit classification of every Go package directory in the repository.
One "class<TAB>dir" line per package, sorted by dir; see pkgmanifest.go.
Maintained with: just manifest-update (adds new dirs with a suggested class, drops
vanished ones). Review every added line: the suggestion is a heuristic.`

func TestManifestCompleteness(t *testing.T) {
	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	pkgs, nested, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if *update {
		writeUpdated(t, root, entries, pkgs, nested)
		return
	}
	// Positive controls: the walk must see packages that certainly exist, and
	// the manifest must classify public API, so an empty or truncated population
	// cannot pass.
	have := map[string]bool{}
	for _, p := range pkgs {
		have[p.Dir] = true
	}
	for _, must := range []string{".", "pkg/fdbgo/fdb", "pkg/recordlayer", "internal/pkgmanifest", "internal/linters/publicdoc"} {
		if !have[must] {
			t.Fatalf("source-tree walk from %s did not find %s (walked %d packages)", root, must, len(pkgs))
		}
	}
	if len(nested) == 0 {
		t.Fatalf("walk found no nested module (layers/otel/grafana expected)")
	}
	if probs := append(Validate(entries), Check(entries, pkgs, nested)...); len(probs) > 0 {
		t.Fatalf("package manifest internal/pkgmanifest/packages.txt is out of sync with the repository (%d problems; `just manifest-update` rewrites it):\n  %s",
			len(probs), strings.Join(probs, "\n  "))
	}
	// Every non-nested entry is a Bazel package, so no listed package escapes the build.
	for _, e := range entries {
		if e.Class == NestedModule {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(e.Dir), "BUILD.bazel")); err != nil {
			t.Errorf("%s has no BUILD.bazel (run just gazelle)", e.Dir)
		}
	}
	t.Logf("manifest: %d entries, %d packages walked, %d nested modules", len(entries), len(pkgs), len(nested))
}

func writeUpdated(t *testing.T, root string, entries []Entry, pkgs []Package, nested []string) {
	t.Helper()
	listed := map[string]Class{}
	for _, e := range entries {
		listed[e.Dir] = e.Class
	}
	var out []Entry
	for _, p := range pkgs {
		c, ok := listed[p.Dir]
		if !ok || c == NestedModule {
			c = Suggest(p)
		}
		out = append(out, Entry{Class: c, Dir: p.Dir})
	}
	for _, n := range nested {
		out = append(out, Entry{Class: NestedModule, Dir: n})
	}
	target := filepath.Join(root, "internal", "pkgmanifest", "packages.txt")
	if err := os.WriteFile(target, []byte(Format(header, out)), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d entries to %s", len(out), target)
}

func TestParseFormatRoundTrip(t *testing.T) {
	t.Parallel()
	in := []Entry{{Public, "pkg/a"}, {Internal, "internal/b"}, {Tool, "."}}
	got, err := Parse(Format("h1\nh2", in))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != (Entry{Tool, "."}) || got[1] != (Entry{Internal, "internal/b"}) || got[2] != (Entry{Public, "pkg/a"}) {
		t.Fatalf("round trip = %v", got)
	}
	for _, bad := range []string{"public", "public\t", "\tpkg/a", "public pkg/a", "public\tpkg/a b"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted a malformed line", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()
	ok := []Entry{{Tool, "."}, {Internal, "internal/x"}, {NestedModule, "layers/otel/grafana"}, {Public, "pkg/a"}, {Public, "pkg/a/b"}}
	if p := Validate(ok); len(p) != 0 {
		t.Fatalf("valid manifest rejected: %v", p)
	}
	cases := map[string][]Entry{
		"unknown class":        {{"weird", "cmd/x"}},
		"unclean path":         {{Tool, "cmd//x"}},
		"absolute":             {{Tool, "/cmd/x"}},
		"duplicate":            {{Tool, "cmd/x"}, {Tool, "cmd/x"}},
		"out of order":         {{Tool, "cmd/y"}, {Tool, "cmd/x"}},
		"public outside pkg":   {{Public, "internal/x"}},
		"public with internal": {{Public, "pkg/a/internal/b"}},
		"pkg not public":       {{Internal, "pkg/a"}},
		"pkg root not public":  {{Test, "pkg/a/testutil"}},
	}
	for name, es := range cases {
		if p := Validate(es); len(p) == 0 {
			t.Errorf("%s: Validate accepted %v", name, es)
		}
	}
}

func TestCheckArms(t *testing.T) {
	t.Parallel()
	entries := []Entry{{Tool, "."}, {Public, "pkg/a"}, {NestedModule, "mod"}, {Internal, "internal/gone"}}
	pkgs := []Package{{Dir: "."}, {Dir: "pkg/a"}, {Dir: "pkg/new"}, {Dir: "internal/unlisted", NonTest: 2, Generated: 2}}
	probs := strings.Join(Check(entries, pkgs, []string{"mod", "other"}), "\n")
	for _, want := range []string{
		"package pkg/new is not in the manifest",
		"package internal/unlisted is not in the manifest; add \"generated\\tinternal/unlisted\"",
		"manifest entry \"internal\\tinternal/gone\" no longer exists",
		"nested module other is not in the manifest",
	} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing problem %q in:\n%s", want, probs)
		}
	}
	if strings.Contains(probs, "package pkg/a ") || strings.Contains(probs, "mod ") && strings.Contains(probs, "no go.mod") {
		t.Errorf("false positive in:\n%s", probs)
	}
	if p := Check(entries[:3], pkgs[:2], []string{"mod"}); len(p) != 0 {
		t.Errorf("complete manifest rejected: %v", p)
	}
	if p := Check(nil, nil, nil); len(p) == 0 {
		t.Errorf("empty population accepted")
	}
	if p := Check([]Entry{{Public, "pkg/a"}}, []Package{{Dir: "pkg/a"}}, []string{"pkg/a"}); len(p) == 0 {
		t.Errorf("class/go.mod mismatch accepted")
	}
	if p := Check([]Entry{{NestedModule, "pkg/a"}}, []Package{{Dir: "pkg/a"}}, nil); len(p) == 0 {
		t.Errorf("nested-module entry without go.mod accepted")
	}
}

func TestWalkSkipsAndNested(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	put := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("go.mod", "module x\n")
	put("a.go", "package x\n")
	put("pkg/p/p.go", "package p\n")
	put("pkg/p/gen.go", "// Code generated by x. DO NOT EDIT.\n\npackage p\n")
	put("pkg/p/p_test.go", "package p\n")
	put("only/only_test.go", "package only\n")
	put("pkg/p/testdata/t.go", "package t\n")
	put(".hidden/h.go", "package h\n")
	put("_under/u.go", "package u\n")
	put("ignored/i.go", "package i\n")
	put("nomod/readme.md", "x")
	put("nested/go.mod", "module n\n")
	put("nested/n.go", "package n\n")
	put(".bazelignore", "# c\nignored/\n")
	pkgs, nested, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range pkgs {
		got = append(got, p.Dir)
	}
	if want := ".,only,pkg/p"; strings.Join(got, ",") != want {
		t.Fatalf("packages = %v, want %s", got, want)
	}
	if len(nested) != 1 || nested[0] != "nested" {
		t.Fatalf("nested = %v", nested)
	}
	for _, p := range pkgs {
		if p.Dir == "pkg/p" && (p.NonTest != 2 || p.Generated != 1) {
			t.Errorf("pkg/p counts = %+v, want 2 non-test / 1 generated", p)
		}
	}
}

func TestSuggest(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		p    Package
		want Class
	}{
		{Package{Dir: "pkg/x"}, Public},
		{Package{Dir: "internal/pb/y", NonTest: 2, Generated: 2}, Generated},
		{Package{Dir: "internal/z", NonTest: 5, Generated: 1}, Internal},
		{Package{Dir: "tests/sql/a"}, Test},
		{Package{Dir: "cmd/c", NonTest: 1}, Tool},
		{Package{Dir: "bench/b"}, Bench},
		{Package{Dir: "example/sql", NonTest: 1}, Example},
		{Package{Dir: "layers/otel/x", NonTest: 1}, Layer},
		{Package{Dir: ".", NonTest: 1}, Tool},
	} {
		if got := Suggest(c.p); got != c.want {
			t.Errorf("Suggest(%+v) = %s, want %s", c.p, got, c.want)
		}
	}
}

func TestPublicImportPaths(t *testing.T) {
	t.Parallel()
	set := publicSet([]Entry{{Public, "pkg/a"}, {Internal, "internal/b"}})
	if len(set) != 1 || !set["fdb.dev/pkg/a"] {
		t.Fatalf("publicSet = %v", set)
	}
	real, err := PublicImportPaths()
	if err != nil {
		t.Fatal(err)
	}
	if !real["fdb.dev/pkg/fdbgo/fdb"] || !real["fdb.dev/pkg/recordlayer"] || real["fdb.dev/internal/dst"] {
		t.Fatalf("checked-in manifest public set wrong: %v", real)
	}
}
