package apisnapshot

import (
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fdb.dev/internal/pkgmanifest"
)

var update = flag.Bool("update", false, "rewrite the golden API snapshots under internal/apisnapshot/testdata from the current source (run via `bazelisk run //internal/apisnapshot:apisnapshot_test -- -update` / `just api-update`, then review the diff: every changed line is a public API change)")

// goldenName maps a package directory to its snapshot file name.
func goldenName(dir string) string { return strings.ReplaceAll(dir, "/", "__") + ".api" }

// TestPublicAPISnapshot compares the exported API of every public package in
// the package manifest with its checked-in snapshot. A mismatch means the
// public API changed (or a public package was added or removed): if that is
// intended, run `just api-update` and review the diff; snapshots carry no doc
// comments or file names, so documentation edits and file splits never need it.
func TestPublicAPISnapshot(t *testing.T) {
	root, err := pkgmanifest.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := pkgmanifest.Load()
	if err != nil {
		t.Fatal(err)
	}
	var public []string
	for _, e := range entries {
		if e.Class == pkgmanifest.Public {
			public = append(public, e.Dir)
		}
	}
	if len(public) < 10 {
		t.Fatalf("manifest lists only %d public packages; expected the full public surface", len(public))
	}
	goldenDir := filepath.Join(root, "internal", "apisnapshot", "testdata")

	want := map[string]bool{}
	for _, dir := range public {
		want[goldenName(dir)] = true
		got, err := Render(filepath.Join(root, filepath.FromSlash(dir)), pkgmanifest.ImportPath(dir))
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		if !strings.Contains(got, "\nfunc ") && !strings.Contains(got, "\ntype ") && !strings.Contains(got, "\nconst ") && !strings.Contains(got, "\nvar ") {
			t.Fatalf("%s: snapshot has no exported declarations; refusing to treat an empty API as a pass", dir)
		}
		golden := filepath.Join(goldenDir, goldenName(dir))
		if *update {
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		wantText, err := os.ReadFile(golden)
		if err != nil {
			t.Errorf("%s: no golden snapshot (%v); run just api-update", dir, err)
			continue
		}
		if string(wantText) != got {
			t.Errorf("%s: exported API differs from internal/apisnapshot/testdata/%s (run just api-update and review the diff):\n%s",
				dir, goldenName(dir), lineDiff(string(wantText), got))
		}
	}

	ents, err := os.ReadDir(goldenDir)
	if err != nil && !*update {
		t.Fatal(err)
	}
	for _, e := range ents {
		if want[e.Name()] {
			continue
		}
		if *update {
			if err := os.Remove(filepath.Join(goldenDir, e.Name())); err != nil {
				t.Fatal(err)
			}
			continue
		}
		t.Errorf("testdata/%s is a snapshot of a package that is no longer public; run just api-update", e.Name())
	}
}

// lineDiff lists lines present in only one of a and b (a multiset difference;
// enough to see which declarations changed).
func lineDiff(a, b string) string {
	count := map[string]int{}
	for _, l := range strings.Split(a, "\n") {
		count[l]++
	}
	for _, l := range strings.Split(b, "\n") {
		count[l]--
	}
	var out []string
	for l, n := range count {
		switch {
		case n > 0 && strings.TrimSpace(l) != "":
			out = append(out, "- "+l)
		case n < 0 && strings.TrimSpace(l) != "":
			out = append(out, "+ "+l)
		}
	}
	sort.Strings(out)
	if len(out) > 40 {
		out = append(out[:40], "... (truncated)")
	}
	return strings.Join(out, "\n")
}

func render(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Render(dir, "x.test/p")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const sample = `package p

import "fmt"

// Doc comments never reach the snapshot.
type Store struct {
	Name  string "json:\"name\""
	count int
	fmt.Stringer
	A, b, C int
}

func (s *Store) Open(ctx fmt.Stringer, opts ...int) (n int, err error) { return }
func (Store) Name2() string { return "" }
func (s *Store) hidden()  {}

type hiddenT struct{}

func (hiddenT) Exported() {}

type Iface interface {
	M(x int) error
	m()
	fmt.Stringer
}

type Pair[K comparable, V any] struct{ Key K }

func (p Pair[K, V]) Get() V { var v V; return v }

func Map[T, U any](xs []T, f func(T) U) []U { return nil }

type Alias = Store

type Num int

const (
	A Num = iota
	B
	C
	_
	E
)

const Fixed = 1 << 4
const lower = 2

var ErrX = fmt.Errorf("x %d", 1)
var Table = map[string]int{"a": 1}
var Typed []int = nil
var Fn = func(x int) int { return x * 2 }
var P, Q = fmt.Sprint(1)
var hiddenV = 3

func helper() {}
`

func TestRenderSample(t *testing.T) {
	t.Parallel()
	got := render(t, map[string]string{"a.go": sample})
	for _, want := range []string{
		"package x.test/p\n",
		"type Store struct {\n\tName string " + strconv.Quote("json:\"name\"") + "\n\tfmt.Stringer\n\tA, C int\n}",
		"func (*Store) Open(ctx fmt.Stringer, opts ...int) (n int, err error)",
		"func (Store) Name2() string",
		"type Iface interface {\n\tM(x int) error\n\tm()\n\tfmt.Stringer\n}", // an unexported method seals the interface: API-relevant
		"type Pair[K comparable, V any] struct {\n\tKey K\n}",
		"func (Pair[K, V]) Get() V",
		"func Map[T, U any](xs []T, f func(T) U) []U",
		"type Alias = Store",
		"const A Num = iota /* iota=0 */",
		"const C Num = iota /* iota=2 */",
		"const E Num = iota /* iota=4 */",
		"const Fixed = 1 << 4",
		"var ErrX = fmt.Errorf(…)",
		"var Table = map[string]int{…}",
		"var Typed []int",
		"var Fn = func(x int) int {…}",
		"var P = fmt.Sprint(…)",
		"var Q = fmt.Sprint(…)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("snapshot lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"hiddenV", "hiddenT", "hidden()", "lower", "count", "Doc comments", " b,", "Exported()", "helper"} {
		if strings.Contains(got, bad) {
			t.Errorf("snapshot leaks %q:\n%s", bad, got)
		}
	}
}

// Moving declarations between files, reordering them and editing docs must not
// change the snapshot; changing a signature or a constant value must.
func TestRenderStability(t *testing.T) {
	t.Parallel()
	base := render(t, map[string]string{"a.go": sample})
	i := strings.Index(sample, "type Alias")
	split := render(t, map[string]string{
		"z.go": "package p\n\nimport \"fmt\"\n\n// Moved.\n" + sample[strings.Index(sample, "type Store"):i],
		"a.go": "package p\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n\n// New doc\n" + sample[i:],
	})
	if base != split {
		t.Errorf("file split changed the snapshot:\n%s", lineDiff(base, split))
	}
	reflowed := strings.ReplaceAll(sample, "func Map[T, U any](xs []T, f func(T) U) []U", "func Map[T, U any](\n\txs []T,\n\tf func(T) U,\n) []U")
	if got := render(t, map[string]string{"a.go": reflowed}); got != base {
		t.Errorf("re-wrapping a signature changed the snapshot:\n%s", lineDiff(base, got))
	}
	for name, mut := range map[string][2]string{
		"param type":   {"xs []T, f", "xs [][]T, f"},
		"const value":  {"1 << 4", "1 << 5"},
		"iota order":   {"\tB\n\tC\n\t_\n\tE", "\t_\n\tB\n\tC\n\tE"},
		"field type":   {"A, b, C int", "A, b, C int64"},
		"new method":   {"func (Store) Name2()", "func (Store) Name3() string { return \"\" }\nfunc (Store) Name2()"},
		"receiver ptr": {"func (Store) Name2()", "func (*Store) Name2()"},
	} {
		if got := render(t, map[string]string{"a.go": strings.Replace(sample, mut[0], mut[1], 1)}); got == base {
			t.Errorf("%s: mutation did not change the snapshot", name)
		}
	}
}

func TestRenderFiltersAndErrors(t *testing.T) {
	t.Parallel()
	got := render(t, map[string]string{
		"a.go":         "package p\n\nfunc A() {}\n",
		"a_test.go":    "package p\n\nfunc InTest() {}\n",
		"b_windows.go": "package p\n\nfunc OnWindows() {}\n",
		"c.go":         "//go:build ignore\n\npackage p\n\nfunc Ignored() {}\n",
		"gen.pb.go":    "// Code generated by x. DO NOT EDIT.\n\npackage p\n\ntype M struct {\n\tF int `protobuf:\"1\"`\n}\n",
	})
	if !strings.Contains(got, "func A()") || !strings.Contains(got, "\tF int\n") {
		t.Errorf("missing expected declarations:\n%s", got)
	}
	for _, bad := range []string{"InTest", "OnWindows", "Ignored", "protobuf"} {
		if strings.Contains(got, bad) {
			t.Errorf("snapshot contains %q:\n%s", bad, got)
		}
	}
	dir := t.TempDir()
	if _, err := Render(dir, "x"); err == nil {
		t.Error("empty directory accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package p\nfunc A() {}\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Render(dir, "x"); err == nil {
		t.Error("duplicate declaration accepted")
	}
}
