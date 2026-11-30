package exprshadow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/semantic"
)

// The seed corpus of the walker fuzz differential is the yamsql statements: the
// vendored Java corpus and this repository's conformance suite. Each statement
// keeps the schema template of the file it comes from, so a column reference in
// it resolves against the tables the file declares.

// fuzzCorpusDirs are the yamsql roots, relative to the repository root.
var fuzzCorpusDirs = []string{
	"third_party/apple/fdb-record-layer/yaml-tests/src/test/resources",
	"internal/relational/conformance/yamsql/testdata",
}

// fuzzCase is one corpus statement and the schema of its file.
type fuzzCase struct {
	file, sql string
	schema    int
}

// fuzzSchema is the tables one schema template declares.
type fuzzSchema struct {
	text     string
	tables   []*semantic.StaticTable
	analyzer *semantic.Analyzer
}

var (
	fuzzCorpusOnce sync.Once
	fuzzCases      []fuzzCase
	fuzzSchemas    []*fuzzSchema
	fuzzCorpusErr  error
)

// loadFuzzCorpus reads the corpus once. Schema 0 is the empty schema, for a
// statement of a file with no template.
func loadFuzzCorpus(t testing.TB) ([]fuzzCase, []*fuzzSchema) {
	t.Helper()
	fuzzCorpusOnce.Do(func() { fuzzCases, fuzzSchemas, fuzzCorpusErr = readFuzzCorpus() })
	if fuzzCorpusErr != nil {
		t.Fatal(fuzzCorpusErr)
	}
	return fuzzCases, fuzzSchemas
}

func readFuzzCorpus() ([]fuzzCase, []*fuzzSchema, error) {
	schemas := []*fuzzSchema{newFuzzSchema("")}
	byText := map[string]int{"": 0}
	var cases []fuzzCase
	seen := map[string]bool{}
	for _, sub := range fuzzCorpusDirs {
		root := findFuzzRepoDir(sub)
		if root == "" {
			return nil, nil, fmt.Errorf("yamsql corpus %s not found above the working directory", sub)
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || (!strings.HasSuffix(path, ".yamsql") && !strings.HasSuffix(path, ".yaml")) {
				return werr
			}
			stmts, template, err := fuzzFileStatements(path)
			if err != nil {
				return err
			}
			idx, ok := byText[template]
			if !ok {
				idx = len(schemas)
				byText[template] = idx
				schemas = append(schemas, newFuzzSchema(template))
			}
			rel, _ := filepath.Rel(root, path)
			for _, s := range stmts {
				if key := fmt.Sprint(idx, "\x00", s); !seen[key] {
					seen[key] = true
					cases = append(cases, fuzzCase{file: rel, sql: s, schema: idx})
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("walk %s: %w", root, err)
		}
	}
	if len(cases) == 0 {
		return nil, nil, errors.New("no statements extracted from the yamsql corpus")
	}
	return cases, schemas, nil
}

// fuzzFileStatements is the SQL of one yamsql file (its schema template wrapped
// as a statement, its setup statements and its queries) and the template text.
func fuzzFileStatements(path string) (stmts []string, template string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return stmts, template, nil
			}
			return nil, "", fmt.Errorf("%s: %w", path, err)
		}
		collectFuzzStatements(&doc, func(kind, sql string) {
			if kind == "schema_template" && template == "" {
				template = sql
			}
			stmts = append(stmts, fuzzStatementSQL(kind, sql))
		})
	}
}

func fuzzStatementSQL(kind, sql string) string {
	if kind == "schema_template" {
		return "CREATE SCHEMA TEMPLATE fuzz_template " + sql
	}
	return sql
}

// collectFuzzStatements adds the SQL strings under n. It reads the yaml.Node
// tree because the corpus uses sequences as map keys.
func collectFuzzStatements(n *yaml.Node, add func(kind, sql string)) {
	scalar := func(v *yaml.Node) (string, bool) {
		if v.Kind != yaml.ScalarNode || v.Tag != "!!str" {
			return "", false
		}
		s := strings.TrimSpace(v.Value)
		return s, s != "" && isFuzzRealSQL(s)
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			collectFuzzStatements(c, add)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode {
				collectFuzzStatements(v, add)
				continue
			}
			switch k.Value {
			case "schema_template":
				if s, ok := scalar(v); ok {
					add("schema_template", s)
				}
			case "query":
				if s, ok := scalar(v); ok {
					add("query", s)
					continue
				}
				collectFuzzStatements(v, add)
			case "setup":
				for _, item := range v.Content {
					if s, ok := scalar(item); ok {
						add("setup", s)
					} else {
						collectFuzzStatements(item, add)
					}
				}
			default:
				collectFuzzStatements(v, add)
			}
		}
	}
}

func isFuzzRealSQL(s string) bool {
	upper := strings.ToUpper(s)
	return !strings.Contains(s, "!!") && !strings.HasPrefix(upper, "SHOULD ERROR") && !strings.HasPrefix(upper, "SHOULD NOT ERROR")
}

// findFuzzRepoDir walks up from the working directory (the runfiles tree under
// Bazel) to the first ancestor that has sub.
func findFuzzRepoDir(sub string) string {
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

// newFuzzSchema declares the tables of a schema template (its CREATE TABLE and
// CREATE TYPE AS STRUCT clauses). A template the AST does not lower declares
// none.
func newFuzzSchema(template string) *fuzzSchema {
	s := &fuzzSchema{text: template}
	if template != "" {
		s.tables = fuzzTablesOf("CREATE SCHEMA TEMPLATE fuzz_template " + template)
	}
	cat := make([]semantic.Table, len(s.tables))
	for i, t := range s.tables {
		cat[i] = t
	}
	s.analyzer = semantic.NewAnalyzer(semantic.NewInMemoryCatalog(cat...), false)
	return s
}

func fuzzTablesOf(sql string) []*semantic.StaticTable {
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		return nil
	}
	tmpl, ok := stmt.(*ast.CreateSchemaTemplateStmt)
	if !ok {
		return nil
	}
	structs := map[string]*ast.StructDef{}
	for _, c := range tmpl.Clauses() {
		if sd, ok := c.(*ast.StructDef); ok {
			structs[semantic.FromIdent(sd.Name(), false).Name()] = sd
		}
	}
	var tables []*semantic.StaticTable
	for _, c := range tmpl.Clauses() {
		td, ok := c.(*ast.TableDef)
		if !ok {
			continue
		}
		tables = append(tables, &semantic.StaticTable{
			TableName:    semantic.ParseQualifiedName(semantic.FromIdent(td.Name(), false).Name(), true),
			TableColumns: fuzzColumns(td.Columns(), structs, 0),
		})
	}
	return tables
}

// fuzzColumns maps DDL columns to the analyzer's. A struct that nests itself
// stops at a few levels, as the catalog's descent does.
func fuzzColumns(defs []ast.ColumnDef, structs map[string]*ast.StructDef, depth int) []semantic.Column {
	cols := make([]semantic.Column, 0, len(defs))
	for _, d := range defs {
		col := semantic.Column{
			Id:       semantic.FromIdent(d.Name(), false),
			Nullable: !d.NotNull(),
			IsArray:  d.Type().Array(),
		}
		switch d.Type().Kind() {
		case ast.TypeBoolean:
			col.Type = "BOOL"
		case ast.TypeInteger:
			col.Type = "INTEGER"
		case ast.TypeBigInt:
			col.Type = "BIGINT"
		case ast.TypeFloat:
			col.Type = "FLOAT"
		case ast.TypeDouble:
			col.Type = "DOUBLE"
		case ast.TypeString:
			col.Type = "STRING"
		case ast.TypeBytes:
			col.Type = "BYTES"
		case ast.TypeUUID:
			col.Type = "UUID"
		case ast.TypeVector:
			col.Type, col.VectorDimensions = "VECTOR", int(d.Type().VectorDims())
			col.VectorPrecision = map[ast.VectorElementType]int{ast.VecHalf: 16, ast.VecFloat: 32, ast.VecDouble: 64}[d.Type().VectorElem()]
		case ast.TypeCustom:
			name := semantic.FromIdent(d.Type().CustomName(), false).Name()
			if sd, ok := structs[name]; ok && depth < 4 {
				col.Type, col.StructTypeName = "RECORD", "fuzz."+name
				col.StructFields = fuzzColumns(sd.Columns(), structs, depth+1)
			} else {
				col.Type = "STRING"
			}
		default:
			col.Type = "BIGINT"
		}
		cols = append(cols, col)
	}
	return cols
}

// fuzzSchemaAt is schema i of the corpus, modulo their number.
func fuzzSchemaAt(schemas []*fuzzSchema, i uint8) int { return int(i) % len(schemas) }

// sampleFuzzCases picks about n cases, spread evenly over the corpus, in order.
func sampleFuzzCases(cases []fuzzCase, n int) []fuzzCase {
	if len(cases) <= n {
		return cases
	}
	out := make([]fuzzCase, 0, n)
	for i := range n {
		out = append(out, cases[i*len(cases)/n])
	}
	return slices.Clone(out)
}
