package parse_test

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

// conformanceCorpusSubdir is this repository's own yamsql-style conformance
// suite, relative to the repository root.
const conformanceCorpusSubdir = "internal/relational/conformance/yamsql/testdata"

// TestConformanceYamsqlCorpusRoundTrip runs every schema template, setup
// statement and query of the repository's conformance yamsql files through
// checkCorpus. The floor is exact: every statement the ANTLR parser accepts
// must lower.
func TestConformanceYamsqlCorpusRoundTrip(t *testing.T) {
	t.Parallel()
	rep := checkCorpus(loadYamlCorpus(t, conformanceCorpusSubdir))
	rep.log(t, "conformance")
	if rep.roundTripped < 4000 {
		t.Fatalf("only %d conformance statements round-tripped; the corpus population is too small to be meaningful", rep.roundTripped)
	}
}

// TestJavaYamsqlEveryQueryLowers is TestYamsqlCorpusRoundTrip over every
// query string of the vendored Java corpus, including the queries the suite
// expects to fail, which the extraction for that test skips: a statement the
// ANTLR parser accepts but the AST rejects is a coverage hole whether or not
// the engine later errors on it.
func TestJavaYamsqlEveryQueryLowers(t *testing.T) {
	t.Parallel()
	rep := checkCorpus(loadYamlCorpus(t, yamsqlCorpusSubdir))
	rep.log(t, "java-all")
	if rep.roundTripped < 3000 {
		t.Fatalf("only %d statements round-tripped; the corpus population is too small to be meaningful", rep.roundTripped)
	}
}

func loadYamlCorpus(t *testing.T, sub string) []corpusStmt {
	t.Helper()
	root := findRepoDir(sub)
	if root == "" {
		t.Fatalf("corpus %s not found above the working directory", sub)
	}
	var out []corpusStmt
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || (!strings.HasSuffix(path, ".yamsql") && !strings.HasSuffix(path, ".yaml")) {
			return werr
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		dec := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc yaml.Node
			if err := dec.Decode(&doc); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return fmt.Errorf("%s: %w", path, err)
			}
			collectConformanceStatements(&doc, func(kind, sql string) {
				out = append(out, corpusStmt{file: rel, sql: sql, kind: kind})
			})
		}
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

// collectConformanceStatements adds the SQL strings under n: schema_template
// bodies (wrapped as CREATE SCHEMA TEMPLATE), setup statements and queries.
// It reads the yaml.Node tree because the corpus uses sequences as map keys.
func collectConformanceStatements(n *yaml.Node, add func(kind, sql string)) {
	scalar := func(v *yaml.Node) (string, bool) {
		if v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
			return "", false
		}
		s := strings.TrimSpace(v.Value)
		return s, s != "" && isRealSQL(s)
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			collectConformanceStatements(c, add)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode {
				collectConformanceStatements(v, add)
				continue
			}
			switch k.Value {
			case "schema_template":
				if s, ok := scalar(v); ok {
					add("schema_template", "CREATE SCHEMA TEMPLATE conformance_template "+s)
				}
			case "query":
				if s, ok := scalar(v); ok {
					add("query", s)
					continue
				}
				collectConformanceStatements(v, add)
			case "setup":
				for _, item := range v.Content {
					if s, ok := scalar(item); ok {
						add("setup", s)
					} else {
						collectConformanceStatements(item, add)
					}
				}
			default:
				collectConformanceStatements(v, add)
			}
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
