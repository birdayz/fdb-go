package archdeps

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
)

// stubPkgSources provides minimal compilable Go sources for every package
// imported by the test cases so types.Config.Check performs real Go
// type-checking in-process without shelling out to the go toolchain (which is
// unavailable inside the Bazel sandbox).
var stubPkgSources = map[string]string{
	"fdb.dev/internal/pb/storage":                   "package storage\ntype UUID struct{}\n",
	"fdb.dev/internal/relational/relapi":            "package api\nfunc Open() {}\n",
	"fdb.dev/internal/relational/functions":         "package functions\nfunc Call() {}\n",
	"fdb.dev/internal/relational/rowstruct":         "package rowstruct\ntype Row struct{}\n",
	"fdb.dev/pkg/relational/sqldriver":              "package sqldriver\nfunc Register() {}\n",
	"fdb.dev/internal/relational/core":              "package core\nfunc Init() {}\n",
	"fdb.dev/internal/relational/sqldriver":         "package sqldriver\nfunc Register() {}\n",
	"fdb.dev/relational/sqldriver":                  "package sqldriver\nfunc Register() {}\n",
	"fdb.dev/pkg/recordlayer":                       "package recordlayer\ntype Store struct{}\n",
	"fdb.dev/pkg/recordlayer/keyspace":              "package keyspace\ntype Keyspace struct{}\n",
	"fdb.dev/pkg/recordlayer/javanum":               "package javanum\nfunc Parse() {}\n",
	"fdb.dev/internal/recordlayer/javanum":          "package javanum\nfunc Parse() {}\n",
	"fdb.dev/recordlayer/javanum":                   "package javanum\nfunc Parse() {}\n",
	"fdb.dev/pkg/recordlayer/protoname":             "package protoname\nfunc Escape(s string) string { return s }\n",
	"fdb.dev/pkg/recordlayer/query/plan/plans":      "package plans\ntype Plan struct{}\n",
	"fdb.dev/internal/recordlayer/query/plan/plans": "package plans\ntype Plan struct{}\n",
	"fdb.dev/recordlayer/query/plan/plans":          "package plans\ntype Plan struct{}\n",
	"fdb.dev/pkg/recordlayer/query/executor":        "package executor\nfunc Execute() {}\n",
	"fdb.dev/internal/recordlayer/query/executor":   "package executor\nfunc Execute() {}\n",
	"fdb.dev/recordlayer/query/executor":            "package executor\nfunc Execute() {}\n",
	"fdb.dev/recordlayer":                           "package recordlayer\ntype Store struct{}\n",
	"fdb.dev/pkg/fdbgo/fdb/tuple":                   "package tuple\ntype Tuple []any\n",
	"fdb.dev/internal/fdbgo/client":                 "package client\ntype DB struct{}\n",
	"fdb.dev/fdb/client":                            "package client\ntype DB struct{}\n",
	"fdb.dev/internal/simfdb":                       "package simfdb\nfunc Start() {}\n",
	"fdb.dev/pkg/testcontainers/foundationdb":       "package foundationdb\nfunc Run() {}\n",
	"fdb.dev/pkg/dst":                               "package dst\nfunc Check() {}\n",
	"fdb.dev/internal/dst":                          "package dst\nfunc Check() {}\n",
	"fdb.dev/internal/linters/archdeps":             "package archdeps\nvar Name string\n",
	"github.com/docker/docker/client":               "package client\ntype Client struct{}\n",
	"github.com/stretchr/testify/require":           "package require\nfunc NoError(any, error) {}\n",
	"github.com/onsi/gomega":                        "package gomega\nfunc Expect(any) any { return nil }\n",
	"go.uber.org/mock/gomock":                       "package gomock\ntype Controller struct{}\n",
	"go.opentelemetry.io/otel":                      "package otel\nfunc Tracer(string) any { return nil }\n",
	"go.opentelemetry.io/otel/trace":                "package trace\ntype Span interface{}\n",
	"go.opentelemetry.io/otel/sdk/trace":            "package trace\ntype TracerProvider struct{}\n",
	"go.opentelemetry.io/proto/otlp/trace/v1":       "package v1\ntype Span struct{}\n",
}

type pkgImporter struct {
	fset *token.FileSet
	pkgs map[string]*types.Package
}

func (im *pkgImporter) Import(importPath string) (*types.Package, error) {
	if pkg, ok := im.pkgs[importPath]; ok {
		return pkg, nil
	}
	src, ok := stubPkgSources[importPath]
	if !ok {
		src = "package " + path.Base(importPath) + "\n"
	}
	f, err := parser.ParseFile(im.fset, importPath+".go", src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	conf := &types.Config{
		Importer: im,
		Sizes:    types.SizesFor("gc", "amd64"),
	}
	pkg, err := conf.Check(importPath, im.fset, []*ast.File{f}, nil)
	if err != nil {
		return nil, err
	}
	im.pkgs[importPath] = pkg
	return pkg, nil
}

type sourceFile struct {
	filename string
	src      string
}

func analyzeFiles(t *testing.T, pkgPath string, inputs []sourceFile) []analysis.Diagnostic {
	t.Helper()
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(inputs))
	for _, in := range inputs {
		file, err := parser.ParseFile(fset, in.filename, in.src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", in.filename, err)
		}
		files = append(files, file)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{},
		Defs:  map[*ast.Ident]types.Object{},
		Uses:  map[*ast.Ident]types.Object{},
	}
	sizes := types.SizesFor("gc", "amd64")
	conf := &types.Config{
		Importer: &pkgImporter{fset: fset, pkgs: map[string]*types.Package{}},
		Sizes:    sizes,
	}
	pkg, err := conf.Check(pkgPath, fset, files, info)
	if err != nil {
		t.Fatalf("typecheck %s: %v", pkgPath, err)
	}
	var diags []analysis.Diagnostic
	pass := &analysis.Pass{
		Analyzer:   Analyzer,
		Fset:       fset,
		Files:      files,
		Pkg:        pkg,
		TypesInfo:  info,
		TypesSizes: sizes,
		ResultOf:   map[*analysis.Analyzer]any{},
		Report:     func(d analysis.Diagnostic) { diags = append(diags, d) },
	}
	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("Analyzer.Run: %v", err)
	}
	return diags
}

func analyze(t *testing.T, pkgPath, filename, src string) []analysis.Diagnostic {
	t.Helper()
	return analyzeFiles(t, pkgPath, []sourceFile{{filename: filename, src: src}})
}

func srcImporting(pkgName, imp string) string {
	return "package " + pkgName + "\n\nimport _ \"" + imp + "\"\n"
}

func TestAnalyzerRegistration(t *testing.T) {
	t.Parallel()
	if err := analysis.Validate([]*analysis.Analyzer{Analyzer}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if Analyzer.Name != "archdeps" {
		t.Fatalf("Analyzer.Name = %q, want archdeps", Analyzer.Name)
	}
	if Analyzer.Doc == "" || Analyzer.Run == nil {
		t.Fatalf("Analyzer missing Doc or Run")
	}
}

func TestRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		pkgPath  string
		filename string
		src      string
		want     int
	}{
		// R1: Record Layer _|_ Relational
		{
			name:     "R1 prod recordlayer importing relational",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "pkg/recordlayer/query/executor/executor.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/relapi"),
			want:     1,
		},
		{
			name:     "R1 top-level recordlayer importing internal relational",
			pkgPath:  "fdb.dev/recordlayer/store",
			filename: "recordlayer/store/store.go",
			src:      srcImporting("store", "fdb.dev/internal/relational/core"),
			want:     1,
		},
		{
			name:     "R1 unallowlisted test file importing relational fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "pkg/recordlayer/query/executor/other_test.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/relapi"),
			want:     1,
		},
		{
			name:     "R1 retired executor_test importing relational fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "pkg/recordlayer/query/executor/executor_test.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/functions"),
			want:     1,
		},
		{
			name:     "R1 retired read_path_agreement_test with Bazel prefix fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "/b/f/w/execroot/_main/pkg/recordlayer/query/executor/read_path_agreement_test.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/rowstruct"),
			want:     1,
		},
		{
			name:     "R1 path boundary check prevents false suffix match",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "other_pkg/recordlayer/query/executor/executor_test.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/functions"),
			want:     1,
		},
		{
			name:     "R1 allowlisted file importing non-allowlisted relational fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "pkg/recordlayer/query/executor/executor_test.go",
			src:      srcImporting("executor", "fdb.dev/internal/relational/relapi"),
			want:     1,
		},
		{
			name:     "R1 sibling prefix is ignored",
			pkgPath:  "fdb.dev/pkg/recordlayerx",
			filename: "pkg/recordlayerx/x.go",
			src:      srcImporting("recordlayerx", "fdb.dev/internal/relational/relapi"),
			want:     0,
		},

		// R2: Pure Planner _|_ Storage & FDB
		{
			name:     "R2 planner importing recordlayer root fails",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades",
			filename: "internal/recordlayer/query/plan/cascades/x.go",
			src:      srcImporting("cascades", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "R2 planner test importing non-plan storage fails",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades",
			filename: "internal/recordlayer/query/plan/cascades/x_test.go",
			src:      srcImporting("cascades", "fdb.dev/pkg/recordlayer/keyspace"),
			want:     1,
		},
		{
			name:     "R2 planner importing executor fails",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades",
			filename: "internal/recordlayer/query/plan/cascades/x.go",
			src:      srcImporting("cascades", "fdb.dev/pkg/recordlayer/query/executor"),
			want:     1,
		},
		{
			name:     "R2 planner importing sanctioned shared-codec tuple passes in any file",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/plans",
			filename: "internal/recordlayer/query/plan/plans/other.go",
			src:      srcImporting("plans", "fdb.dev/pkg/fdbgo/fdb/tuple"),
			want:     0,
		},
		{
			name:     "R2 internal planner importing fdb fails",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan",
			filename: "internal/recordlayer/query/plan/x.go",
			src:      srcImporting("plan", "fdb.dev/fdb/client"),
			want:     1,
		},
		{
			name:     "R2 planner importing allowed leaves across pkg/internal/top-level and subplan passes",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades",
			filename: "internal/recordlayer/query/plan/cascades/x.go",
			src:      "package cascades\n\nimport (\n\t_ \"fdb.dev/pkg/recordlayer/javanum\"\n\t_ \"fdb.dev/internal/recordlayer/javanum\"\n\t_ \"fdb.dev/recordlayer/javanum\"\n\t_ \"fdb.dev/pkg/recordlayer/query/plan/plans\"\n)\n",
			want:     0,
		},
		{
			name:     "R2 retired text_comparison importing recordlayer fails",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades/predicates",
			filename: "/sandbox/execroot/_main/internal/recordlayer/query/plan/cascades/predicates/text_comparison.go",
			src:      srcImporting("predicates", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "R2 text_comparison importing L0 textcmp leaf passes",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades/predicates",
			filename: "/sandbox/execroot/_main/internal/recordlayer/query/plan/cascades/predicates/text_comparison.go",
			src:      srcImporting("predicates", "fdb.dev/internal/recordlayer/textcmp"),
			want:     0,
		},
		{
			name:     "R2 former allowlisted load_by_keys passes by tuple sanction",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/plans",
			filename: "internal/recordlayer/query/plan/plans/load_by_keys.go",
			src:      srcImporting("plans", "fdb.dev/pkg/fdbgo/fdb/tuple"),
			want:     0,
		},
		{
			name:     "R2 former allowlisted cascades values test passes by tuple sanction",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades/values",
			filename: "internal/recordlayer/query/plan/cascades/values/value_ordered_bytes_test.go",
			src:      srcImporting("values", "fdb.dev/pkg/fdbgo/fdb/tuple"),
			want:     0,
		},
		{
			name:     "R2 planner importing tuple subpackage is not sanctioned",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/plans",
			filename: "internal/recordlayer/query/plan/plans/other.go",
			src:      srcImporting("plans", "fdb.dev/pkg/fdbgo/fdb/tuple/tuplesub"),
			want:     1,
		},
		{
			name:     "R2 planner importing tuple lookalike prefix is not sanctioned",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/plans",
			filename: "internal/recordlayer/query/plan/plans/other.go",
			src:      srcImporting("plans", "fdb.dev/pkg/fdbgo/fdb/tuplex"),
			want:     1,
		},
		{
			name:     "R2 tuple sanction does not cover other fdb and record layer imports",
			pkgPath:  "fdb.dev/internal/recordlayer/query/plan/cascades/values",
			filename: "internal/recordlayer/query/plan/cascades/values/value_index_entry_object.go",
			src:      "package values\n\nimport (\n\t_ \"fdb.dev/pkg/fdbgo/fdb/tuple\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb/subspace\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb/directory\"\n\t_ \"fdb.dev/internal/fdbgo/client\"\n\t_ \"fdb.dev/pkg/recordlayer\"\n)\n",
			want:     5,
		},

		// R3: FDB Client _|_ Upper Layers
		{
			name:     "R3 fdbgo prod importing recordlayer fails",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "internal/fdbgo/client/x.go",
			src:      srcImporting("client", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "R3 fdb external test package importing relational fails",
			pkgPath:  "fdb.dev/pkg/fdbgo/fdb_test",
			filename: "pkg/fdbgo/fdb/x_test.go",
			src:      srcImporting("fdb_test", "fdb.dev/internal/relational/relapi"),
			want:     1,
		},
		{
			name:     "R3 internal fdbwire importing top-level recordlayer fails",
			pkgPath:  "fdb.dev/internal/fdbwire",
			filename: "internal/fdbwire/x.go",
			src:      srcImporting("fdbwire", "fdb.dev/recordlayer"),
			want:     1,
		},
		{
			name:     "R3 libfdbc differential_test external pkg importing recordlayer fails",
			pkgPath:  "fdb.dev/internal/fdbclient/libfdbc_test",
			filename: "/execroot/_main/internal/fdbclient/libfdbc/differential_test.go",
			src:      srcImporting("libfdbc_test", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "R3 libfdbc differential_test importing relational fails",
			pkgPath:  "fdb.dev/internal/fdbclient/libfdbc_test",
			filename: "internal/fdbclient/libfdbc/differential_test.go",
			src:      srcImporting("libfdbc_test", "fdb.dev/internal/relational/relapi"),
			want:     1,
		},

		// R4: Core Runtime Production Libraries
		{
			name:     "R4 prod fdbgo importing simfdb fails",
			pkgPath:  "fdb.dev/internal/fdbgo/transport",
			filename: "internal/fdbgo/transport/x.go",
			src:      srcImporting("transport", "fdb.dev/internal/simfdb"),
			want:     1,
		},
		{
			name:     "R4 prod recordlayer importing testcontainers fails",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "pkg/recordlayer/x.go",
			src:      srcImporting("recordlayer", "fdb.dev/pkg/testcontainers/foundationdb"),
			want:     1,
		},
		{
			name:     "R4 prod relational core importing unallowlisted dst fails",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/other.go",
			src:      srcImporting("embedded", "fdb.dev/pkg/dst"),
			want:     1,
		},
		{
			name:     "R4 prod relational sqldriver importing docker fails",
			pkgPath:  "fdb.dev/pkg/relational/sqldriver",
			filename: "pkg/relational/sqldriver/x.go",
			src:      srcImporting("sqldriver", "github.com/docker/docker/client"),
			want:     1,
		},
		{
			name:     "R4 prod recordlayer importing linters fails",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "pkg/recordlayer/x.go",
			src:      srcImporting("recordlayer", "fdb.dev/internal/linters/archdeps"),
			want:     1,
		},
		{
			name:     "R4 test file in core runtime importing dst and testcontainers passes",
			pkgPath:  "fdb.dev/pkg/relational/sqldriver",
			filename: "pkg/relational/sqldriver/x_test.go",
			src:      "package sqldriver\n\nimport (\n\t_ \"fdb.dev/pkg/dst\"\n\t_ \"fdb.dev/pkg/testcontainers/foundationdb\"\n)\n",
			want:     0,
		},
		{
			name:     "R4 chaos package exempt in prod",
			pkgPath:  "fdb.dev/internal/recordlayer/chaos",
			filename: "internal/recordlayer/chaos/sim.go",
			src:      srcImporting("chaos", "fdb.dev/internal/simfdb"),
			want:     0,
		},
		{
			name:     "R4 keystoretest package exempt in prod",
			pkgPath:  "fdb.dev/internal/recordlayer/keystoretest",
			filename: "internal/recordlayer/keystoretest/ks.go",
			src:      srcImporting("keystoretest", "fdb.dev/internal/dst"),
			want:     0,
		},
		{
			name:     "R4 retired dst prod import with Bazel prefix fails",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "/b/f/w/execroot/_main/pkg/recordlayer/store.go",
			src:      srcImporting("recordlayer", "fdb.dev/pkg/dst"),
			want:     1,
		},
		{
			name:     "R4 internal dst prod import fails",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "pkg/recordlayer/store.go",
			src:      srcImporting("recordlayer", "fdb.dev/internal/dst"),
			want:     1,
		},
		{
			name:     "R4 simgate package exempt in prod",
			pkgPath:  "fdb.dev/internal/relational/simgate",
			filename: "internal/relational/simgate/simgate.go",
			src:      srcImporting("simgate", "fdb.dev/internal/simfdb"),
			want:     0,
		},
		{
			name:     "R4 internal relational prod importing simfdb fails",
			pkgPath:  "fdb.dev/internal/relational/catalog",
			filename: "internal/relational/catalog/store.go",
			src:      srcImporting("catalog", "fdb.dev/internal/simfdb"),
			want:     1,
		},
		{
			name:     "R4+R5 prod relational importing gomock fails",
			pkgPath:  "fdb.dev/internal/relational/relapi",
			filename: "internal/relational/relapi/mocks.go",
			src:      srcImporting("api", "go.uber.org/mock/gomock"),
			want:     2,
		},

		// R5: Test-Framework Sprawl Freeze
		{
			name:     "R5 unallowlisted package importing testify fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/rlmetrics",
			filename: "pkg/recordlayer/rlmetrics/rlmetrics_test.go",
			src:      srcImporting("rlmetrics", "github.com/stretchr/testify/require"),
			want:     1,
		},
		{
			name:     "R5 unallowlisted external test package importing gomega fails",
			pkgPath:  "fdb.dev/internal/relational/embedded_test",
			filename: "internal/relational/embedded/x_test.go",
			src:      srcImporting("embedded_test", "github.com/onsi/gomega"),
			want:     1,
		},
		{
			name:     "R5 allowlisted external test package normalized passes",
			pkgPath:  "fdb.dev/pkg/fdbgo/fdb_test",
			filename: "pkg/fdbgo/fdb/error_test.go",
			src:      srcImporting("fdb_test", "github.com/onsi/gomega"),
			want:     0,
		},
		{
			name:     "R5 unembedded Bazel test package allowlisted passes",
			pkgPath:  "tests/sql/agg/agg_test",
			filename: "tests/sql/agg/agg_test.go",
			src:      srcImporting("sqltest", "github.com/stretchr/testify/require"),
			want:     0,
		},
		{
			name:     "R5 unembedded Bazel test package unallowlisted fails",
			pkgPath:  "tests/sql/dml/dml_test",
			filename: "tests/sql/dml/dml_test.go",
			src:      srcImporting("sqltest", "github.com/onsi/gomega"),
			want:     1,
		},
		{
			name:     "R5 unembedded bench Bazel test package unallowlisted fails",
			pkgPath:  "bench/recordlayer/bench/bench_test",
			filename: "bench/recordlayer/bench/vector_benchmark_test.go",
			src:      srcImporting("bench", "github.com/onsi/gomega"),
			want:     1,
		},

		// R6: FDB Client Production _|_ OpenTelemetry
		{
			name:     "R6 unallowlisted fdbgo prod file importing otel fails",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "internal/fdbgo/client/other.go",
			src:      srcImporting("client", "go.opentelemetry.io/otel"),
			want:     1,
		},
		{
			name:     "R6 unallowlisted fdbgo prod file importing otel/trace fails",
			pkgPath:  "fdb.dev/internal/fdbgo/transport",
			filename: "internal/fdbgo/transport/conn.go",
			src:      srcImporting("transport", "go.opentelemetry.io/otel/trace"),
			want:     1,
		},
		{
			name:     "R6 internal fdbwire prod file importing otel/sdk/trace fails",
			pkgPath:  "fdb.dev/internal/fdbwire",
			filename: "internal/fdbwire/wire.go",
			src:      srcImporting("fdbwire", "go.opentelemetry.io/otel/sdk/trace"),
			want:     1,
		},
		{
			name:     "R6 allowlisted fdbgo client span.go importing otel/trace passes",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "/execroot/_main/internal/fdbgo/client/span.go",
			src:      srcImporting("client", "go.opentelemetry.io/otel/trace"),
			want:     0,
		},
		{
			name:     "R6 allowlisted fdbgo client database.go importing otel/sdk/trace fails",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "internal/fdbgo/client/database.go",
			src:      srcImporting("client", "go.opentelemetry.io/otel/sdk/trace"),
			want:     1,
		},
		{
			name:     "R6 fdbgo test file importing otel/sdk/trace passes",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "internal/fdbgo/client/span_otel_test.go",
			src:      srcImporting("client", "go.opentelemetry.io/otel/sdk/trace"),
			want:     0,
		},
		{
			name:     "R6 proto otlp is not go.opentelemetry.io/otel",
			pkgPath:  "fdb.dev/internal/fdbgo/client",
			filename: "internal/fdbgo/client/other.go",
			src:      srcImporting("client", "go.opentelemetry.io/proto/otlp/trace/v1"),
			want:     0,
		},

		// L0: Leaf Primitives _|_ Upward Layers
		{
			name:     "L0 leaf importing recordlayer storage fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/javanum",
			filename: "pkg/recordlayer/javanum/x.go",
			src:      srcImporting("javanum", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "L0 leaf importing planner fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/protoname",
			filename: "pkg/recordlayer/protoname/x.go",
			src:      srcImporting("protoname", "fdb.dev/internal/recordlayer/query/plan/plans"),
			want:     1,
		},
		{
			name:     "L0 leaf importing executor fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/vectorcodec",
			filename: "pkg/recordlayer/vectorcodec/x.go",
			src:      srcImporting("vectorcodec", "fdb.dev/pkg/recordlayer/query/executor"),
			want:     1,
		},
		{
			name:     "L0 leaf test importing sanctioned fdbgo tuple passes",
			pkgPath:  "fdb.dev/pkg/recordlayer/javanum",
			filename: "pkg/recordlayer/javanum/x_test.go",
			src:      srcImporting("javanum", "fdb.dev/pkg/fdbgo/fdb/tuple"),
			want:     0,
		},
		{
			name:     "L0 former allowlisted tupleordering passes by tuple sanction",
			pkgPath:  "fdb.dev/internal/recordlayer/tupleordering",
			filename: "/execroot/_main/internal/recordlayer/tupleordering/tupleordering.go",
			src:      srcImporting("tupleordering", "fdb.dev/pkg/fdbgo/fdb/tuple"),
			want:     0,
		},
		{
			name:     "L0 leaf importing tuple subpackage is not sanctioned",
			pkgPath:  "fdb.dev/internal/recordlayer/tupleordering",
			filename: "internal/recordlayer/tupleordering/x.go",
			src:      srcImporting("tupleordering", "fdb.dev/pkg/fdbgo/fdb/tuple/tuplesub"),
			want:     1,
		},
		{
			name:     "L0 tuple sanction does not cover other fdb and record layer imports",
			pkgPath:  "fdb.dev/internal/recordlayer/tupleordering",
			filename: "internal/recordlayer/tupleordering/tupleordering.go",
			src:      "package tupleordering\n\nimport (\n\t_ \"fdb.dev/pkg/fdbgo/fdb/tuple\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb/subspace\"\n\t_ \"fdb.dev/pkg/fdbgo/fdb/directory\"\n\t_ \"fdb.dev/internal/fdbgo/client\"\n\t_ \"fdb.dev/pkg/recordlayer\"\n)\n",
			want:     5,
		},
		{
			name:     "L0 internal leaf importing top-level fdb client fails",
			pkgPath:  "fdb.dev/internal/recordlayer/javanum",
			filename: "internal/recordlayer/javanum/x.go",
			src:      srcImporting("javanum", "fdb.dev/fdb/client"),
			want:     1,
		},
		{
			name:     "L0 rlwire leaf importing recordlayer fails",
			pkgPath:  "fdb.dev/internal/recordlayer/rlwire",
			filename: "internal/recordlayer/rlwire/x.go",
			src:      srcImporting("rlwire", "fdb.dev/pkg/recordlayer"),
			want:     1,
		},
		{
			name:     "L0 rlcrypto leaf importing rlwire leaf passes",
			pkgPath:  "fdb.dev/internal/recordlayer/rlcrypto",
			filename: "internal/recordlayer/rlcrypto/x.go",
			src:      srcImporting("rlcrypto", "fdb.dev/internal/recordlayer/rlwire"),
			want:     0,
		},
		{
			name:     "L0 leaf importing internal/pb and sibling leaf passes",
			pkgPath:  "fdb.dev/pkg/recordlayer/indexpredicate",
			filename: "pkg/recordlayer/indexpredicate/normalize.go",
			src:      "package indexpredicate\n\nimport (\n\t_ \"fdb.dev/internal/pb/storage\"\n\t_ \"fdb.dev/pkg/recordlayer/protoname\"\n)\n",
			want:     0,
		},

		// L3: Storage _|_ Planner & Executor in Production
		{
			name:     "L3 prod recordlayer importing planner fails",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "pkg/recordlayer/store.go",
			src:      srcImporting("recordlayer", "fdb.dev/internal/recordlayer/query/plan/plans"),
			want:     1,
		},
		{
			name:     "L3 prod recordlayer subpackage importing executor fails",
			pkgPath:  "fdb.dev/pkg/recordlayer/keyspace",
			filename: "pkg/recordlayer/keyspace/k.go",
			src:      srcImporting("keyspace", "fdb.dev/pkg/recordlayer/query/executor"),
			want:     1,
		},
		{
			name:     "L3 internal prod storage importing top-level planner fails",
			pkgPath:  "fdb.dev/internal/recordlayer/storage",
			filename: "internal/recordlayer/storage/s.go",
			src:      srcImporting("storage", "fdb.dev/recordlayer/query/plan/plans"),
			want:     1,
		},
		{
			name:     "L3 test file importing planner passes",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "pkg/recordlayer/index_entry_reader_fdb_test.go",
			src:      srcImporting("recordlayer", "fdb.dev/internal/recordlayer/query/plan/plans"),
			want:     0,
		},
		{
			name:     "L5 executor prod importing planner passes",
			pkgPath:  "fdb.dev/pkg/recordlayer/query/executor",
			filename: "pkg/recordlayer/query/executor/executor.go",
			src:      srcImporting("executor", "fdb.dev/internal/recordlayer/query/plan/plans"),
			want:     0,
		},

		// L6: Relational Core/API _|_ SQL Driver in Production
		{
			name:     "L6 prod relational api importing sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/relapi",
			filename: "internal/relational/relapi/conn.go",
			src:      srcImporting("api", "fdb.dev/pkg/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "L6 prod relational core importing sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/conn.go",
			src:      srcImporting("embedded", "fdb.dev/pkg/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "L6 internal relational core importing top-level sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/core",
			filename: "internal/relational/core/x.go",
			src:      srcImporting("core", "fdb.dev/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "L6 relational core test importing sqldriver passes",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/x_test.go",
			src:      srcImporting("embedded", "fdb.dev/pkg/relational/sqldriver"),
			want:     0,
		},

		// R7: DDL compiler _|_ embedded engine and SQL driver
		{
			name:     "R7 prod ddl compiler importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/ddl/compiler",
			filename: "internal/relational/ddl/compiler/ddl_template.go",
			src:      srcImporting("compiler", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R7 ddl compiler test importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/ddl/compiler",
			filename: "internal/relational/ddl/compiler/compiler_test.go",
			src:      srcImporting("compiler", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R7 ddl compiler test importing sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/ddl/compiler",
			filename: "internal/relational/ddl/compiler/hooks_test.go",
			src:      srcImporting("compiler", "fdb.dev/pkg/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "R7 ddl compiler importing relational leaves passes",
			pkgPath:  "fdb.dev/internal/relational/ddl/compiler",
			filename: "internal/relational/ddl/compiler/ddl_table.go",
			src:      srcImporting("compiler", "fdb.dev/internal/relational/functions"),
			want:     0,
		},
		{
			name:     "R7 embedded importing ddl compiler passes",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/ddl_compiler.go",
			src:      srcImporting("embedded", "fdb.dev/internal/relational/ddl/compiler"),
			want:     0,
		},
		{
			name:     "R7 sibling ddl package importing embedded is not the compiler",
			pkgPath:  "fdb.dev/internal/relational/ddl",
			filename: "internal/relational/ddl/x.go",
			src:      srcImporting("ddl", "fdb.dev/internal/relational/embedded"),
			want:     0,
		},

		// R8: statement executor _|_ embedded engine and SQL driver
		{
			name:     "R8 prod executor importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/executor",
			filename: "internal/relational/executor/plan.go",
			src:      srcImporting("relexec", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R8 executor test importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/executor",
			filename: "internal/relational/executor/resource_limits_test.go",
			src:      srcImporting("relexec", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R8 executor test importing sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/executor",
			filename: "internal/relational/executor/rows_test.go",
			src:      srcImporting("relexec", "fdb.dev/pkg/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "R8 prod executor importing sqldriver fails both R8 and L6",
			pkgPath:  "fdb.dev/internal/relational/executor",
			filename: "internal/relational/executor/rows.go",
			src:      srcImporting("relexec", "fdb.dev/pkg/relational/sqldriver"),
			want:     2,
		},
		{
			name:     "R8 external executor test importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/executor_test",
			filename: "internal/relational/executor/x_test.go",
			src:      srcImporting("relexec_test", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R8 executor importing relational leaves passes",
			pkgPath:  "fdb.dev/internal/relational/executor",
			filename: "internal/relational/executor/errors.go",
			src:      srcImporting("relexec", "fdb.dev/internal/relational/exceptionutil"),
			want:     0,
		},
		{
			name:     "R8 embedded importing executor passes",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/exec_hooks.go",
			src:      srcImporting("embedded", "fdb.dev/internal/relational/executor"),
			want:     0,
		},
		{
			name:     "R8 name-prefix sibling is not the executor",
			pkgPath:  "fdb.dev/internal/relational/executorx",
			filename: "internal/relational/executorx/x.go",
			src:      srcImporting("executorx", "fdb.dev/internal/relational/embedded"),
			want:     0,
		},

		// R9: relational planner _|_ embedded engine and SQL driver
		{
			name:     "R9 prod planner importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/cascades_generator.go",
			src:      srcImporting("embedded", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R9 planner test importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/plan_harness_test.go",
			src:      srcImporting("embedded", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R9 planner test importing sqldriver fails",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/plan_cache_test.go",
			src:      srcImporting("sqldriver", "fdb.dev/pkg/relational/sqldriver"),
			want:     1,
		},
		{
			name:     "R9 prod planner importing sqldriver fails both R9 and L6",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/plan_cache.go",
			src:      srcImporting("sqldriver", "fdb.dev/pkg/relational/sqldriver"),
			want:     2,
		},
		{
			name:     "R9 external planner test importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/planner_test",
			filename: "internal/relational/planner/x_test.go",
			src:      srcImporting("embedded", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R9 planner importing executor and compiler passes",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/hooks.go",
			src:      srcImporting("relexec", "fdb.dev/internal/relational/executor"),
			want:     0,
		},
		{
			name:     "R9 embedded importing planner passes",
			pkgPath:  "fdb.dev/internal/relational/embedded",
			filename: "internal/relational/embedded/planner_hooks.go",
			src:      srcImporting("planner", "fdb.dev/internal/relational/planner"),
			want:     0,
		},
		{
			name:     "R9 name-prefix sibling is not the planner",
			pkgPath:  "fdb.dev/internal/relational/plannerx",
			filename: "internal/relational/plannerx/x.go",
			src:      srcImporting("plannerx", "fdb.dev/internal/relational/embedded"),
			want:     0,
		},

		// R10: SQL AST isolation
		{
			name:     "R10 ast prod importing query fails",
			pkgPath:  "fdb.dev/internal/relational/ast",
			filename: "internal/relational/ast/expr.go",
			src:      srcImporting("ast", "fdb.dev/internal/relational/query"),
			want:     1,
		},
		{
			name:     "R10 ast/parse prod importing catalog fails",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse.go",
			src:      srcImporting("parse", "fdb.dev/internal/relational/catalog"),
			want:     1,
		},
		{
			name:     "R10 ast/parse prod importing embedded fails",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse.go",
			src:      srcImporting("parse", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R10 ast/parse prod importing parser passes",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse.go",
			src:      srcImporting("parse", "fdb.dev/internal/relational/parser"),
			want:     0,
		},
		{
			name:     "R10 ast/parse prod importing generated parser and ANTLR passes",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse_expr.go",
			src:      srcImporting("parse", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},
		{
			name:     "R10 ast/parse prod importing ast and relapi passes",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse.go",
			src:      "package parse\n\nimport (\n\t_ \"fdb.dev/internal/relational/ast\"\n\t_ \"fdb.dev/internal/relational/relapi\"\n)\n",
			want:     0,
		},
		{
			name:     "R10 ast prod importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/ast",
			filename: "internal/relational/ast/format.go",
			src:      srcImporting("ast", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R10 ast prod importing parser wrapper fails",
			pkgPath:  "fdb.dev/internal/relational/ast",
			filename: "internal/relational/ast/format.go",
			src:      srcImporting("ast", "fdb.dev/internal/relational/parser"),
			want:     1,
		},
		{
			name:     "R10 ast prod importing ANTLR fails",
			pkgPath:  "fdb.dev/internal/relational/ast",
			filename: "internal/relational/ast/format.go",
			src:      srcImporting("ast", "github.com/antlr4-go/antlr/v4"),
			want:     1,
		},
		{
			name:     "R10 ast/parse prod importing ANTLR passes",
			pkgPath:  "fdb.dev/internal/relational/ast/parse",
			filename: "internal/relational/ast/parse/parse.go",
			src:      srcImporting("parse", "github.com/antlr4-go/antlr/v4"),
			want:     0,
		},
		{
			name:     "R10 ast test importing parse passes",
			pkgPath:  "fdb.dev/internal/relational/ast_test",
			filename: "internal/relational/ast/ast_test.go",
			src:      srcImporting("ast_test", "fdb.dev/internal/relational/ast/parse"),
			want:     0,
		},
		{
			name:     "R10 ast test importing parser passes",
			pkgPath:  "fdb.dev/internal/relational/ast_test",
			filename: "internal/relational/ast/ast_test.go",
			src:      srcImporting("ast_test", "fdb.dev/internal/relational/parser"),
			want:     0,
		},
		{
			name:     "R10 ast test importing query passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/ast_test",
			filename: "internal/relational/ast/ast_test.go",
			src:      srcImporting("ast_test", "fdb.dev/internal/relational/query"),
			want:     0,
		},
		{
			name:     "R10 other relational package importing ast passes",
			pkgPath:  "fdb.dev/internal/relational/query",
			filename: "internal/relational/query/x.go",
			src:      srcImporting("query", "fdb.dev/internal/relational/ast"),
			want:     0,
		},

		// R11: the binder and the lowerer are free of the parser, ANTLR, the planner
		// and the embedded engine
		{
			name:     "R11 binder file importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R11 binder file importing the parser wrapper fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/from.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/parser"),
			want:     1,
		},
		{
			name:     "R11 binder file importing ANTLR fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "github.com/antlr4-go/antlr/v4"),
			want:     1,
		},
		{
			name:     "R11 binder file importing the planner fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/planner"),
			want:     1,
		},
		{
			name:     "R11 binder file importing the embedded engine fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/embedded"),
			want:     1,
		},
		{
			name:     "R11 binder file importing the AST's text parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/ast/parse"),
			want:     1,
		},
		{
			name:     "R11 file of a binder subpackage importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/binder/sub",
			filename: "internal/relational/query/binder/sub/x.go",
			src:      srcImporting("sub", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R11 file of a lower subpackage importing the planner fails",
			pkgPath:  "fdb.dev/internal/relational/query/lower/sub",
			filename: "internal/relational/query/lower/sub/x.go",
			src:      srcImporting("sub", "fdb.dev/internal/relational/planner"),
			want:     1,
		},
		{
			name:     "R11 binder subpackage test file importing the parser passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/query/binder/sub",
			filename: "internal/relational/query/binder/sub/x_test.go",
			src:      srcImporting("sub", "fdb.dev/internal/relational/ast/parse"),
			want:     0,
		},
		{
			name:     "R11 binder test file importing the AST's text parser passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block_test.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/ast/parse"),
			want:     0,
		},
		{
			name:     "R11 sibling package sharing the binder's prefix passes",
			pkgPath:  "fdb.dev/internal/relational/query/bindersibling",
			filename: "internal/relational/query/bindersibling/x.go",
			src:      srcImporting("bindersibling", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},
		{
			name:     "R11 lower file importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/lower",
			filename: "internal/relational/query/lower/join_on.go",
			src:      srcImporting("lower", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R11 lower file importing ANTLR fails",
			pkgPath:  "fdb.dev/internal/relational/query/lower",
			filename: "internal/relational/query/lower/join_on.go",
			src:      srcImporting("lower", "github.com/antlr4-go/antlr/v4"),
			want:     1,
		},
		{
			name:     "R11 lower file importing the planner fails",
			pkgPath:  "fdb.dev/internal/relational/query/lower",
			filename: "internal/relational/query/lower/join_on.go",
			src:      srcImporting("lower", "fdb.dev/internal/relational/planner"),
			want:     1,
		},
		{
			name:     "R11 binder file importing the ast passes",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/ast"),
			want:     0,
		},
		{
			name:     "R11 lower file importing the binder passes",
			pkgPath:  "fdb.dev/internal/relational/query/lower",
			filename: "internal/relational/query/lower/join_on.go",
			src:      srcImporting("lower", "fdb.dev/internal/relational/query/binder"),
			want:     0,
		},
		{
			name:     "R11 binder test file importing the parser passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/query/binder",
			filename: "internal/relational/query/binder/block_test.go",
			src:      srcImporting("binder", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},
		{
			name:     "R11 binder external test file importing the planner passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/query/binder_test",
			filename: "internal/relational/query/binder/block_test.go",
			src:      srcImporting("binder_test", "fdb.dev/internal/relational/planner"),
			want:     0,
		},
		{
			name:     "R11 planner importing the generated parser passes (other package)",
			pkgPath:  "fdb.dev/internal/relational/planner",
			filename: "internal/relational/planner/ast_block.go",
			src:      srcImporting("planner", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},

		// R12: the expression walker's files are free of the generated parser and ANTLR
		{
			name:     "R12 expr ast_ file importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/ast_walk.go",
			src:      srcImporting("expr", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R12 expr ast_ file importing ANTLR fails",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/ast_atoms.go",
			src:      srcImporting("expr", "github.com/antlr4-go/antlr/v4"),
			want:     1,
		},
		{
			name:     "R12 expr file without the ast_ prefix importing ANTLR fails",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/bindings.go",
			src:      srcImporting("expr", "github.com/antlr4-go/antlr/v4"),
			want:     1,
		},
		{
			name:     "R12 expr file without the ast_ prefix importing generated parser fails",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/walk_observer.go",
			src:      srcImporting("expr", "fdb.dev/internal/relational/parser/gen"),
			want:     1,
		},
		{
			name:     "R12 expr file importing the ast and values passes",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/ast_walk.go",
			src:      srcImporting("expr", "fdb.dev/internal/relational/ast"),
			want:     0,
		},
		{
			name:     "R12 expr file importing the parser wrapper passes",
			pkgPath:  "fdb.dev/internal/relational/query/expr",
			filename: "internal/relational/query/expr/bindings.go",
			src:      srcImporting("expr", "fdb.dev/internal/relational/parser"),
			want:     0,
		},
		{
			name:     "R12 expr test file importing generated parser passes (test files exempt)",
			pkgPath:  "fdb.dev/internal/relational/query/expr_test",
			filename: "internal/relational/query/expr/ast_walk_test.go",
			src:      srcImporting("expr_test", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},
		{
			name:     "R12 exprshadow file importing generated parser passes (other package)",
			pkgPath:  "fdb.dev/internal/relational/query/expr/exprshadow",
			filename: "internal/relational/query/expr/exprshadow/install.go",
			src:      srcImporting("exprshadow", "fdb.dev/internal/relational/parser/gen"),
			want:     0,
		},

		// External files skipped
		{
			name:     "external dependency file skipped",
			pkgPath:  "fdb.dev/pkg/recordlayer",
			filename: "external/some_repo/foo.go",
			src:      srcImporting("recordlayer", "fdb.dev/internal/relational/relapi"),
			want:     0,
		},
		{
			name:     "non-fdb.dev package skipped",
			pkgPath:  "example.com/thirdparty/pkg",
			filename: "thirdparty/foo.go",
			src:      srcImporting("pkg", "fdb.dev/internal/relational/relapi"),
			want:     0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			diags := analyze(t, tc.pkgPath, tc.filename, tc.src)
			if len(diags) != tc.want {
				t.Fatalf("diagnostics = %d (%v), want %d", len(diags), diags, tc.want)
			}
		})
	}
}

func TestAnalyzerEndToEndMultiFileAndPositions(t *testing.T) {
	t.Parallel()

	t.Run("multi-file package with real symbol references", func(t *testing.T) {
		t.Parallel()
		diags := analyzeFiles(t, "fdb.dev/pkg/recordlayer/storage", []sourceFile{
			{
				filename: "pkg/recordlayer/storage/good.go",
				src:      "package storage\n\nimport \"fdb.dev/pkg/recordlayer/protoname\"\n\nfunc Clean(s string) string {\n\treturn protoname.Escape(s)\n}\n",
			},
			{
				filename: "pkg/recordlayer/storage/bad_rel.go",
				src:      "package storage\n\nimport \"fdb.dev/internal/relational/relapi\"\n\nfunc BadRel() {\n\tapi.Open()\n}\n",
			},
			{
				filename: "pkg/recordlayer/storage/bad_plan.go",
				src:      "package storage\n\nimport \"fdb.dev/pkg/recordlayer/query/plan/plans\"\n\nfunc BadPlan() plans.Plan {\n\treturn plans.Plan{}\n}\n",
			},
			{
				filename: "pkg/recordlayer/storage/ok_test.go",
				src:      "package storage\n\nimport \"fdb.dev/pkg/recordlayer/query/plan/plans\"\n\nfunc TestHelper() plans.Plan {\n\treturn plans.Plan{}\n}\n",
			},
		})
		if len(diags) != 2 {
			t.Fatalf("diagnostics = %d (%v), want 2", len(diags), diags)
		}
		var messages []string
		for _, d := range diags {
			if !d.Pos.IsValid() || !d.End.IsValid() || d.End <= d.Pos {
				t.Errorf("invalid diagnostic span: %+v", d)
			}
			messages = append(messages, d.Message)
		}
		joined := strings.Join(messages, "\n")
		if !strings.Contains(joined, "archdeps (R1):") {
			t.Errorf("expected R1 diagnostic, got:\n%s", joined)
		}
		if !strings.Contains(joined, "archdeps (L3):") {
			t.Errorf("expected L3 diagnostic, got:\n%s", joined)
		}
	})

	t.Run("L6 and R6 exact diagnostic tags and spans", func(t *testing.T) {
		t.Parallel()
		l6Diags := analyze(t, "fdb.dev/internal/relational/embedded", "internal/relational/embedded/bad.go",
			"package embedded\n\nimport \"fdb.dev/pkg/relational/sqldriver\"\n\nfunc f() { sqldriver.Register() }\n")
		if len(l6Diags) != 1 || !strings.Contains(l6Diags[0].Message, "archdeps (L6):") {
			t.Fatalf("L6 diagnostics = %+v, want 1 L6 diagnostic", l6Diags)
		}
		if !l6Diags[0].Pos.IsValid() || !l6Diags[0].End.IsValid() {
			t.Fatalf("L6 diagnostic missing valid Pos/End: %+v", l6Diags[0])
		}

		r6Diags := analyze(t, "fdb.dev/internal/fdbgo/client", "internal/fdbgo/client/bad.go",
			"package client\n\nimport \"go.opentelemetry.io/otel/trace\"\n\nvar _ trace.Span\n")
		if len(r6Diags) != 1 || !strings.Contains(r6Diags[0].Message, "archdeps (R6):") {
			t.Fatalf("R6 diagnostics = %+v, want 1 R6 diagnostic", r6Diags)
		}
	})

	t.Run("nil pass Pkg is handled safely", func(t *testing.T) {
		t.Parallel()
		var diags []analysis.Diagnostic
		pass := &analysis.Pass{
			Analyzer: Analyzer,
			Fset:     token.NewFileSet(),
			Report:   func(d analysis.Diagnostic) { diags = append(diags, d) },
		}
		if _, err := Analyzer.Run(pass); err != nil {
			t.Fatalf("Analyzer.Run(nil Pkg): %v", err)
		}
		if len(diags) != 0 {
			t.Fatalf("diagnostics = %v, want 0", diags)
		}
	})
}
