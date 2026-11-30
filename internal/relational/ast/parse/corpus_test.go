package parse_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
)

// yamsqlCorpusSubdir is the vendored corpus, relative to the repository root.
const yamsqlCorpusSubdir = "third_party/apple/fdb-record-layer/yaml-tests/src/test/resources"

// corpusStmt is one SQL statement extracted from a yamsql file.
type corpusStmt struct {
	file string
	sql  string
	kind string
}

// corpusReport tallies how a corpus fared against the AST.
type corpusReport struct {
	total, parserRejected, roundTripped, unsupported int
	failures                                         []string
	unsupportedBy                                    map[string]int
}

// checkCorpus lowers every statement the ANTLR parser accepts and requires
// that it is either rejected with *parse.UnsupportedSyntaxError, or survives
// all of: parse -> AST -> Format -> parse -> AST equality, Format idempotence,
// and token fidelity (the formatted text carries every token of the original,
// modulo the documented spelling folds in normTokens) so a clause the AST
// silently dropped cannot round-trip "equal" with itself.
func checkCorpus(stmts []corpusStmt) corpusReport {
	rep := corpusReport{total: len(stmts), unsupportedBy: map[string]int{}}
	fail := func(s corpusStmt, format string, args ...any) {
		rep.failures = append(rep.failures, s.file+": "+fmt.Sprintf(format, args...)+"\n  sql: "+s.sql)
	}
	for _, s := range stmts {
		if _, err := parser.Parse(s.sql); err != nil {
			rep.parserRejected++
			continue
		}
		st1, err := parse.ParseSQL(s.sql)
		if err != nil {
			var uErr *parse.UnsupportedSyntaxError
			if !errors.As(err, &uErr) {
				fail(s, "lowering failed with a non-Unsupported error: %v", err)
				continue
			}
			rep.unsupported++
			rep.unsupportedBy[uErr.Rule+": "+uErr.Detail]++
			continue
		}
		formatted := ast.Format(st1)
		st2, err := parse.ParseSQL(formatted)
		if err != nil {
			fail(s, "re-parse of formatted SQL failed: %v\n  formatted: %s", err, formatted)
			continue
		}
		if !ast.Equal(st1, st2) {
			fail(s, "round-trip AST mismatch\n  formatted: %s", formatted)
			continue
		}
		if again := ast.Format(st2); again != formatted {
			fail(s, "Format is not idempotent\n  first:  %s\n  second: %s", formatted, again)
			continue
		}
		if want, got := strings.Join(normTokens(s.sql), " "), strings.Join(normTokens(formatted), " "); want != got {
			fail(s, "token fidelity: formatted SQL differs from the original\n  want: %s\n  got:  %s", want, got)
			continue
		}
		rep.roundTripped++
	}
	return rep
}

func (r corpusReport) log(t *testing.T, name string) {
	t.Helper()
	t.Logf("%s: %d statements; parser rejected %d; round-tripped %d; unsupported %d; failed %d",
		name, r.total, r.parserRejected, r.roundTripped, r.unsupported, len(r.failures))
	reasons := make([]string, 0, len(r.unsupportedBy))
	for reason, n := range r.unsupportedBy {
		reasons = append(reasons, reason+" x"+strconv.Itoa(n))
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		t.Logf("%s: unsupported: %s", name, reason)
	}
	if n := len(r.failures); n > 0 {
		shown := r.failures[:min(n, 10)]
		t.Fatalf("%s: %d statements failed (first %d):\n%s", name, n, len(shown), strings.Join(shown, "\n"))
	}
	if accepted := r.roundTripped + r.unsupported; r.roundTripped*100 < accepted*99 {
		t.Fatalf("%s: round-tripped %d of %d parser-accepted statements (< 99%%)", name, r.roundTripped, accepted)
	}
}

// TestYamsqlCorpusRoundTrip runs the vendored Java yamsql corpus (schema
// templates plus every test-block/setup query) through checkCorpus.
func TestYamsqlCorpusRoundTrip(t *testing.T) {
	t.Parallel()
	rep := checkCorpus(loadCorpus(t))
	if rep.roundTripped < 2000 {
		t.Fatalf("only %d yamsql statements round-tripped; the corpus population is too small to be meaningful", rep.roundTripped)
	}
	rep.log(t, "yamsql")
}

// TestRepoSQLCorpusRoundTrip runs a committed, coverage-selected sample of SQL
// harvested from this repository's own Go tests (conformance probes, SQL
// integration suites, CLI tests) through checkCorpus. Statements are separated
// by a "----8<----" line.
func TestRepoSQLCorpusRoundTrip(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/repo_sql_corpus.txt")
	if err != nil {
		t.Fatalf("read repo corpus: %v", err)
	}
	var stmts []corpusStmt
	for _, chunk := range strings.Split(string(data), "\n----8<----\n") {
		if chunk = strings.TrimSpace(chunk); chunk != "" {
			stmts = append(stmts, corpusStmt{file: "repo_sql_corpus.txt", sql: chunk, kind: "repo"})
		}
	}
	rep := checkCorpus(stmts)
	if rep.roundTripped < 450 {
		t.Fatalf("only %d repo statements round-tripped; expected the committed sample to stay accepted", rep.roundTripped)
	}
	rep.log(t, "repo")
}

func loadCorpus(t *testing.T) []corpusStmt {
	t.Helper()
	root := findCorpusRoot()
	if root == "" {
		t.Fatalf("yamsql corpus not found: no %s above the working directory", yamsqlCorpusSubdir)
	}
	var out []corpusStmt
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".yamsql") {
			return nil
		}
		stmts, err := extractStatements(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for i := range stmts {
			stmts[i].file = rel
		}
		out = append(out, stmts...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	if len(out) == 0 {
		t.Fatalf("no statements extracted under %s", root)
	}
	return out
}

func findCorpusRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for range 10 {
		cand := filepath.Join(dir, filepath.FromSlash(yamsqlCorpusSubdir))
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
	return ""
}

// extractStatements pulls schema templates and test-block/setup queries out of
// one yamsql file, mirroring the parser package's corpus smoke test.
func extractStatements(path string) ([]corpusStmt, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []corpusStmt
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out, nil
		}
		if tmpl, ok := doc["schema_template"].(string); ok {
			out = append(out, corpusStmt{sql: "CREATE SCHEMA TEMPLATE test_template " + tmpl, kind: "schema_template"})
		}
		for _, key := range []string{"test_block", "setup"} {
			if tb, ok := doc[key].(map[string]any); ok {
				collectQueries(tb, &out)
			}
		}
	}
	return out, nil
}

func collectQueries(node any, out *[]corpusStmt) {
	switch v := node.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if k == "query" {
				if s, ok := v[k].(string); ok && isRealSQL(s) {
					*out = append(*out, corpusStmt{sql: s, kind: "query"})
				}
				continue
			}
			collectQueries(v[k], out)
		}
	case []any:
		for _, e := range v {
			if m, ok := e.(map[string]any); ok {
				if _, hasErr := m["error"]; hasErr {
					return
				}
			}
		}
		for _, e := range v {
			collectQueries(e, out)
		}
	}
}

func isRealSQL(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || strings.Contains(trimmed, "!!") {
		return false
	}
	upper := strings.ToUpper(trimmed)
	return !strings.HasPrefix(upper, "SHOULD ERROR") && !strings.HasPrefix(upper, "SHOULD NOT ERROR")
}
