package planner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// identityCorpusRoots are the SQL corpora the identity check runs over,
// relative to the repository root: the vendored Java yamsql suite and this
// repository's own yamsql-style conformance files.
var identityCorpusRoots = []string{
	"third_party/apple/fdb-record-layer/yaml-tests/src/test/resources",
	"internal/relational/conformance/yamsql/testdata",
}

// TestExprShadowIdentityOverCorpus asserts, for every query in the corpus that
// the ANTLR parser and the AST both accept, that each JOIN ON expression,
// GROUP BY item, HAVING expression and aggregate argument the legacy builders
// walk pairs through the harness with the AST node at that clause, and reports
// how many nodes that covered and what was set aside.
func TestExprShadowIdentityOverCorpus(t *testing.T) {
	t.Parallel()
	rep := newIdentityReport()
	queries := loadIdentityCorpus(t)
	for _, sql := range queries {
		checkIdentityStatement(rep, sql)
	}
	t.Logf("corpus: %d distinct statements", len(queries))
	rep.log(t, "corpus")
	for kind, want := range map[string]int{
		"JOIN ON expression":                                          100,
		"GROUP BY item expression":                                    700,
		"HAVING expression":                                           100,
		"aggregate argument expression":                               800,
		"aggregate argument == aggCol.aggExpr":                        50,
		"aggregate bare-column argument == extractAwfFields segments": 500,
		"aggregate name and DISTINCT == extractAwfFields":             800,
		"GROUP BY item == cls.groupBy[i].expr":                        25,
		"HAVING == cls.havingExpr":                                    100,
		"GROUP BY bare column == cls.groupBy[i] fields":               600,
	} {
		if got := rep.checked[kind]; got < want {
			t.Errorf("only %d %q nodes were checked, want at least %d: the corpus population is too small to be meaningful", got, kind, want)
		}
	}
}

// TestExprShadowIdentityOnHandwrittenShapes pins the shapes the corpus may
// thin out on: USING (excluded), positional and alias GROUP BY (excluded),
// expression keys, nested blocks and non-ASCII text.
func TestExprShadowIdentityOnHandwrittenShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		checked   map[string]int
		excluded  string
	}{
		{
			"join group having", "SELECT a, COUNT(*), SUM(b * 2) FROM t JOIN u ON t.id = u.id AND t.x > 1 GROUP BY a HAVING COUNT(*) > 1",
			map[string]int{"JOIN ON expression": 1, "GROUP BY item expression": 1, "HAVING expression": 1, "aggregate argument == aggCol.aggExpr": 1},
			"",
		},
		{
			"two joins", "SELECT t.a FROM t JOIN u ON t.id = u.id LEFT JOIN w ON (u.k = w.k) OR (u.j = w.j)",
			map[string]int{"JOIN ON expression": 2},
			"",
		},
		{"using join", "SELECT * FROM t JOIN u USING (id)", nil, "JOIN USING"},
		{"positional group by", "SELECT a, SUM(b) FROM t GROUP BY 1", map[string]int{"GROUP BY item expression": 1}, "GROUP BY N"},
		{"alias group by", "SELECT v / 10 AS bucket, COUNT(*) FROM t GROUP BY bucket", map[string]int{"GROUP BY item expression": 1}, "alias rewritten"},
		{"expression key", "SELECT a + 1, SUM(b) FROM t GROUP BY a + 1", map[string]int{"GROUP BY item == cls.groupBy[i].expr": 1}, ""},
		{
			"bare column aggregate argument", "SELECT SUM(t.b), MAX(\"c\"), COUNT(DISTINCT d) FROM t",
			map[string]int{"aggregate bare-column argument == extractAwfFields segments": 3, "aggregate name and DISTINCT == extractAwfFields": 3},
			"",
		},
		{
			"nested block", "SELECT x FROM t WHERE EXISTS (SELECT 1 FROM u JOIN w ON u.id = w.id GROUP BY u.k HAVING MAX(w.v) > 1)",
			map[string]int{"JOIN ON expression": 1, "HAVING expression": 1, "GROUP BY bare column == cls.groupBy[i] fields": 1},
			"",
		},
		{
			"non-ASCII", "SELECT 'héllo😀' AS s, COUNT(\"é\") FROM \"tä\" JOIN \"ü\" ON \"tä\".\"é\" = \"ü\".\"ß\" WHERE \"tä\".n = '日本語' GROUP BY \"é\" HAVING SUM(\"é\" * 2) > 3",
			map[string]int{"JOIN ON expression": 1, "GROUP BY item expression": 1, "HAVING expression": 1, "aggregate argument expression": 2},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep := newIdentityReport()
			checkIdentityStatement(rep, tc.sql)
			rep.log(t, tc.name)
			if len(rep.skipped) > 0 {
				t.Fatalf("statement was skipped: %v", rep.skipped)
			}
			for kind, n := range tc.checked {
				if rep.checked[kind] != n {
					t.Errorf("checked[%q] = %d, want %d", kind, rep.checked[kind], n)
				}
			}
			if tc.excluded != "" {
				found := false
				for reason := range rep.excluded {
					found = found || strings.Contains(reason, tc.excluded)
				}
				if !found {
					t.Errorf("no exclusion mentioning %q: %v", tc.excluded, rep.excluded)
				}
			}
		})
	}
}

// loadIdentityCorpus returns every distinct "query:" string of the corpus
// files. A file that does not decode fails the test: a decode error is not the
// end of the file's queries.
func loadIdentityCorpus(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	var out []string
	files := 0
	for _, sub := range identityCorpusRoots {
		root := findRepoDir(sub)
		if root == "" {
			t.Fatalf("corpus %s not found above the working directory", sub)
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || (!strings.HasSuffix(path, ".yamsql") && !strings.HasSuffix(path, ".yaml")) {
				return werr
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			dec := yaml.NewDecoder(bytes.NewReader(data))
			for {
				var doc yaml.Node
				if err := dec.Decode(&doc); err != nil {
					if errors.Is(err, io.EOF) {
						return nil
					}
					return fmt.Errorf("%s: %w", path, err)
				}
				collectQueryStrings(&doc, func(s string) {
					if !seen[s] {
						seen[s] = true
						out = append(out, s)
					}
				})
			}
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if len(out) == 0 || files == 0 {
		t.Fatalf("no queries extracted from %d files", files)
	}
	return out
}

// collectQueryStrings adds every scalar "query:" value under n. It reads the
// yaml.Node tree rather than decoding into any: the corpus uses sequences as
// map keys, which a Go map cannot hold, and a decode error must fail the test
// instead of ending the file's queries.
func collectQueryStrings(n *yaml.Node, add func(string)) {
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			collectQueryStrings(c, add)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind == yaml.ScalarNode && k.Value == "query" && v.Kind == yaml.ScalarNode && v.Tag == "!!str" {
				if sql := strings.TrimSpace(v.Value); sql != "" && !strings.Contains(sql, "!!") {
					add(sql)
				}
				continue
			}
			collectQueryStrings(v, add)
		}
	}
}

// findRepoDir walks up from the working directory (the runfiles tree under
// Bazel) to the first ancestor that has sub.
func findRepoDir(sub string) string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for range 12 {
		cand := filepath.Join(dir, filepath.FromSlash(sub))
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
