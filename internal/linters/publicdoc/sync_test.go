package publicdoc

import (
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fdb.dev/internal/pkgmanifest"
)

var update = flag.Bool("update", false, "rewrite baseline.txt from the current tree. Only for pruning (or the initial seeding): run via `just publicdoc-prune` and check that the diff is deletions only")

// frozenBaseline is the exact set of entries baseline.txt may contain: the
// exported symbols that were undocumented when the gate was introduced, minus
// those pruned since. TestBaselineMatchesTree requires baseline.txt to equal
// it, so adding, swapping or re-filling an entry is a reviewed edit to both
// files, and every prune (`just publicdoc-prune`) must delete the same lines
// here. Never add a line: document the symbol instead. P5.1 drains this to
// empty and deletes baseline.txt.
var frozenBaseline = []string{
	"fdb.dev/pkg/fdbgo/fdb/tuple\tfunc\tGetPacker",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tfunc\tPutPacker",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tDecodeError.Error",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tDecodeError.Unwrap",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.AppendInto",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.EncodeElement",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.EncodeInt",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.EncodeString",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.EncodeTuple",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tPacker.Reset",
	"fdb.dev/pkg/fdbgo/fdb/tuple\tmethod\tUUID.String",
	"fdb.dev/pkg/relational/sqlapi\tmethod\tCrossDatabaseDDLError.Error",
	"fdb.dev/pkg/relational/sqlapi\tmethod\tSchemaTemplateDDLRestrictedError.Error",
	"fdb.dev/pkg/relational/sqlapi\tmethod\tTransactionTimeLimitError.Error",
	"fdb.dev/pkg/relational/sqlapi\ttype\tTransactionTimeLimitError",
	"fdb.dev/pkg/relational/sqldriver\tconst\tPlanCacheHit",
	"fdb.dev/pkg/relational/sqldriver\tconst\tPlanCacheInconclusive",
	"fdb.dev/pkg/relational/sqldriver\tconst\tPlanCacheMiss",
	"fdb.dev/pkg/relational/sqldriver\tconst\tPlanCacheSkip",
	"fdb.dev/pkg/testcontainers/foundationdb\tmethod\tDockerUnavailableError.Error",
	"fdb.dev/pkg/testcontainers/foundationdb\tmethod\tDockerUnavailableError.Unwrap",
	"fdb.dev/pkg/testcontainers/foundationdb\tmethod\tTerminationError.Error",
	"fdb.dev/pkg/testcontainers/foundationdb\tmethod\tTerminationError.Unwrap",
}

// undocumentedInTree parses the non-test, non-generated files of the public
// package in dir and returns their undocumented exported declarations.
func undocumentedInTree(t *testing.T, dir, importPath string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	files := 0
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, n), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files++
		if ast.IsGenerated(f) {
			continue
		}
		for _, d := range Undocumented(f) {
			keys = append(keys, d.Key(importPath))
		}
	}
	if files == 0 {
		t.Fatalf("%s: no Go files; refusing to pass an empty population", dir)
	}
	return keys
}

func TestBaselineMatchesTree(t *testing.T) {
	root, err := pkgmanifest.RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := pkgmanifest.Load()
	if err != nil {
		t.Fatal(err)
	}
	baseline, err := ParseBaseline(baselineText)
	if err != nil {
		t.Fatal(err)
	}
	var current []string
	perPkg := map[string]int{} // undocumented now
	inBase := map[string]int{} // baseline entries per package
	var publicPkgs []string
	for _, e := range entries {
		if e.Class != pkgmanifest.Public {
			continue
		}
		ip := pkgmanifest.ImportPath(e.Dir)
		publicPkgs = append(publicPkgs, ip)
		keys := undocumentedInTree(t, filepath.Join(root, filepath.FromSlash(e.Dir)), ip)
		current = append(current, keys...)
		perPkg[ip] = len(keys)
	}
	if len(publicPkgs) < 10 {
		t.Fatalf("manifest lists %d public packages; expected the full public surface", len(publicPkgs))
	}
	if *update {
		target := filepath.Join(root, "internal", "linters", "publicdoc", "baseline.txt")
		// Prune only: keep entries that are still undocumented (plus everything
		// when seeding an empty baseline).
		var keep []string
		for _, k := range current {
			if len(baseline) == 0 || baseline[k] {
				keep = append(keep, k)
			}
		}
		if err := os.WriteFile(target, []byte(FormatBaseline(keep)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %d baseline entries to %s", len(keep), target)
		return
	}

	// Every undocumented export must be baselined (nogo reports the same set at
	// build time; this makes the failure readable and covers files nogo skips).
	for _, k := range current {
		if !baseline[k] {
			t.Errorf("undocumented exported symbol not in the baseline: %s (document it)", strings.ReplaceAll(k, "\t", " "))
		}
	}
	isPublic := map[string]bool{}
	for _, ip := range publicPkgs {
		isPublic[ip] = true
	}
	for k := range baseline {
		ip := strings.SplitN(k, "\t", 2)[0]
		if !isPublic[ip] {
			t.Errorf("baseline entry for a package that is not public in the manifest: %s", strings.ReplaceAll(k, "\t", " "))
		}
		inBase[ip]++
	}
	// Ratchet: baseline.txt must equal the frozen set exactly.
	frozen := map[string]bool{}
	for _, k := range frozenBaseline {
		frozen[k] = true
	}
	for k := range baseline {
		if !frozen[k] {
			t.Errorf("baseline.txt entry not in frozenBaseline (never add an entry; document the symbol): %s", strings.ReplaceAll(k, "\t", " "))
		}
	}
	for _, k := range frozenBaseline {
		if !baseline[k] {
			t.Errorf("frozenBaseline entry missing from baseline.txt: %s (after a prune, delete it from frozenBaseline too)", strings.ReplaceAll(k, "\t", " "))
		}
	}
	var report []string
	stale := 0
	for _, ip := range publicPkgs {
		report = append(report, ip+": undocumented="+strconv.Itoa(perPkg[ip])+" baseline="+strconv.Itoa(inBase[ip]))
		stale += inBase[ip] - perPkg[ip]
	}
	sort.Strings(report)
	t.Logf("publicdoc baseline per public package:\n  %s\n  stale (documented, still listed): %d", strings.Join(report, "\n  "), stale)
}

// TestPublicRuleMatchesManifest pins that the analyzer's import-path rule
// selects exactly the manifest's public packages, so the analyzer can stay
// independent of packages.txt.
func TestPublicRuleMatchesManifest(t *testing.T) {
	entries, err := pkgmanifest.Load()
	if err != nil {
		t.Fatal(err)
	}
	public := 0
	for _, e := range entries {
		if e.Class == pkgmanifest.NestedModule {
			continue
		}
		ip := pkgmanifest.ImportPath(e.Dir)
		want := e.Class == pkgmanifest.Public
		if want {
			public++
		}
		if got := IsPublicImportPath(ip); got != want {
			t.Errorf("%s (class %s): IsPublicImportPath = %v, want %v", ip, e.Class, got, want)
		}
	}
	if public < 10 {
		t.Fatalf("manifest lists %d public packages; expected the full public surface", public)
	}
}
