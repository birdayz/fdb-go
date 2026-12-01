// Package archdeps is a nogo analyzer that enforces the repository's layered
// dependency DAG (L0-L7) and architectural import rules (R1-R10) across pkg/,
// internal/, and future top-level packages.
//
// Layer hierarchy (L0-L7, lower layers must not depend on higher layers):
//   - L0 (r2AllowedLeaves): pure non-storage leaf primitives shared between
//     storage and planner (indexfetch, indexpredicate, javanum, protoname,
//     protoscope, protovalue, tupleordering, vectorcodec).
//   - L1/L2 (fdbClientRoots): FDB client, wire, transport, and low-level
//     libraries (pkg/fdbgo, internal/fdbgo, internal/fdbwire,
//     internal/fdbclient, fdb).
//   - L3: Record Layer storage (recordLayerRoots excluding L0 leaves, L4
//     plannerRoots, and L5 executorRoots).
//   - L4 (plannerRoots): Record Layer pure query planner (recordlayer/query/plan).
//   - L5 (executorRoots): Record Layer query executor (recordlayer/query/executor).
//   - L6 (relationalCoreAPIRoots): Relational engine core and API
//     (relational/api, relational/core).
//   - L7 (sqlDriverRoots): Relational database/sql driver (relational/sqldriver).
//
// Shared codec: fdb.dev/pkg/fdbgo/fdb/tuple (sharedCodecPackages, matched
// exactly, not its subpackages) is sanctioned for the planner (R2) and L0
// leaves. The planner and record layer exchange the same tuple.Tuple, UUID and
// Versionstamp values and type-switch on them, so the codec cannot sit behind
// aliases; Java's planner uses com.apple.foundationdb.tuple directly. Every
// other fdbClientRoots import from those layers is still rejected.
//
// Enforced rules:
//   - R1 (Record Layer _|_ Relational): all files (prod and _test.go) under
//     recordLayerRoots must not import relationalRoots (baseline: r1Allow).
//   - R2 (Pure Planner _|_ Storage & FDB): all files (prod and _test.go) under
//     plannerRoots (L4) must not import fdbClientRoots (L1/L2) or
//     recordLayerRoots outside plannerRoots and r2AllowedLeaves, blocking L4->L3
//     and L4->L5 edges (empty baseline: r2Allow). The one exception is the
//     shared-codec sanction above.
//   - R3 (FDB Client _|_ Upper Layers): all files (prod and _test.go) under
//     fdbClientRoots (L1/L2) must not import recordLayerRoots or relationalRoots
//     (empty baseline: r3Allow).
//   - R4 (Core Runtime Prod _|_ Test/Harness/Sim/Linter): production files
//     (!isTest) under coreRuntimeRoots (minus coreRuntimeExemptions: chaos,
//     keystoretest) must not import r4ForbiddenRoots (baseline: r4Allow).
//   - R5 (Test-Framework Sprawl Freeze): all files under fdb.dev outside the
//     frozen package set r5Allow must not import r5TestFrameworkRoots (testify,
//     ginkgo, gomega, gomock).
//   - R6 (FDB Client Prod _|_ OpenTelemetry): production files (!isTest) under
//     fdbClientRoots must not import go.opentelemetry.io/otel or subpackages
//     (baseline: r6Allow).
//   - L0 (L0 Leaves _|_ Upward Layers): all files (prod and _test.go) under
//     r2AllowedLeaves (L0) must not import upward into storage (recordLayerRoots
//     excluding r2AllowedLeaves), planner (L4), executor (L5), relational
//     (L6/L7), or fdbClientRoots (L1/L2) (empty baseline: l0Allow); the shared-codec sanction above applies.
//   - L3 (L3 Storage _|_ L4/L5 Planner & Executor in Prod): production files
//     (!isTest) in L3 must not import plannerRoots (L4) or executorRoots (L5)
//     (empty baseline: l3Allow).
//   - L6 (L6 Relational Core/API _|_ L7 SQL Driver in Prod): production files
//     (!isTest) under relationalCoreAPIRoots (L6) must not import sqlDriverRoots
//     (L7) (empty baseline: l6Allow).
//   - R7 (DDL Compiler _|_ Embedded Orchestrator): all files (prod and _test.go)
//     under ddlCompilerRoots (relational/ddl/compiler) must not import
//     embeddedEngineRoots (relational/embedded) or sqlDriverRoots (empty
//     baseline: r7Allow). The embedded engine imports the compiler, never the
//     reverse; the compiler reaches the planner through its Hooks.
//   - R8 (Statement Executor _|_ Embedded Orchestrator): all files (prod and
//     _test.go) under statementExecutorRoots (relational/executor) must not
//     import embeddedEngineRoots (relational/embedded) or sqlDriverRoots (empty
//     baseline: r8Allow). The embedded engine imports the executor, never the
//     reverse; the executor reaches the connection through its Hooks.
//   - R9 (Relational Planner _|_ Embedded Orchestrator): all files (prod and
//     _test.go) under relationalPlannerRoots (relational/planner) must not
//     import embeddedEngineRoots (relational/embedded) or sqlDriverRoots (empty
//     baseline: r9Allow). The embedded engine imports the planner, never the
//     reverse; the planner reaches the connection through its Hooks.
//   - R10 (SQL AST isolation): production files (!isTest) under
//     internal/relational/ast must import no relational package beyond the AST
//     itself, its parse subpackage, the ANTLR parser wrapper and relapi (never
//     query, embedded, catalog, ...); the ast package proper must not import
//     the parser, the generated parser or ANTLR at all (empty baseline).
//   - R11 (binder and lowerer free of ANTLR): production files of
//     internal/relational/query/binder and internal/relational/query/lower, and
//     of any package beneath them, must not import the parser (or its generated
//     package), the AST's text parser (ast/parse), ANTLR, the relational planner
//     or the embedded engine (empty baseline r11Allow). They read the AST and
//     are driven by the planner, never the reverse. Test files are exempt.
//   - R12 (expression walker free of ANTLR): production files of
//     internal/relational/query/expr must not import the generated parser or
//     ANTLR (empty baseline r12Allow). The planner's parse-tree skeleton and the
//     DDL compiler read ANTLR trees; the walker reads the AST. Test files are
//     exempt: they parse statements with ANTLR to pair them with their AST.
package archdeps

import (
	"go/ast"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Analyzer is the nogo entry point.
var Analyzer = &analysis.Analyzer{
	Name: "archdeps",
	Doc:  "enforces layered architecture import boundaries (R1-R12, L0-L7)",
	Run:  run,
}

var (
	recordLayerRoots = []string{
		"fdb.dev/pkg/recordlayer",
		"fdb.dev/internal/recordlayer",
		"fdb.dev/recordlayer",
	}
	relationalRoots = []string{
		"fdb.dev/pkg/relational",
		"fdb.dev/internal/relational",
		"fdb.dev/relational",
	}
	relationalCoreAPIRoots = []string{
		"fdb.dev/pkg/relational/api",
		"fdb.dev/internal/relational/api",
		"fdb.dev/internal/relational/core",
		"fdb.dev/internal/relational/relapi",
		"fdb.dev/internal/relational",
		"fdb.dev/relational/api",
		"fdb.dev/relational/core",
	}
	sqlDriverRoots = []string{
		"fdb.dev/pkg/relational/sqldriver",
		"fdb.dev/internal/relational/sqldriver",
		"fdb.dev/relational/sqldriver",
	}
	ddlCompilerRoots = []string{
		"fdb.dev/internal/relational/ddl/compiler",
	}
	statementExecutorRoots = []string{
		"fdb.dev/internal/relational/executor",
	}
	relationalPlannerRoots = []string{
		"fdb.dev/internal/relational/planner",
	}
	embeddedEngineRoots = []string{
		"fdb.dev/internal/relational/embedded",
	}
	plannerRoots = []string{
		"fdb.dev/pkg/recordlayer/query/plan",
		"fdb.dev/internal/recordlayer/query/plan",
		"fdb.dev/recordlayer/query/plan",
	}
	executorRoots = []string{
		"fdb.dev/pkg/recordlayer/query/executor",
		"fdb.dev/internal/recordlayer/query/executor",
		"fdb.dev/recordlayer/query/executor",
	}
	fdbClientRoots = []string{
		"fdb.dev/pkg/fdbgo",
		"fdb.dev/internal/fdbgo",
		"fdb.dev/internal/fdbwire",
		"fdb.dev/internal/fdbclient",
		"fdb.dev/fdb",
	}
	coreRuntimeRoots = []string{
		"fdb.dev/pkg/fdbgo/fdb",
		"fdb.dev/pkg/fdbgo/fdbmetrics",
		"fdb.dev/internal/fdbgo/fdb",
		"fdb.dev/internal/fdbgo/client",
		"fdb.dev/internal/fdbgo/transport",
		"fdb.dev/internal/fdbgo/diag",
		"fdb.dev/internal/fdbgo/hrtimer",
		"fdb.dev/internal/fdbgo/sendqueue",
		"fdb.dev/internal/fdbwire",
		"fdb.dev/internal/fdbclient",
		"fdb.dev/internal/fdbgo/fdbmetrics",
		"fdb.dev/fdb/fdb",
		"fdb.dev/fdb/client",
		"fdb.dev/fdb/transport",
		"fdb.dev/fdb/wire",
		"fdb.dev/fdb/fdbmetrics",
		"fdb.dev/pkg/recordlayer",
		"fdb.dev/internal/recordlayer",
		"fdb.dev/recordlayer",
		"fdb.dev/pkg/relational/api",
		"fdb.dev/pkg/relational/sqldriver",
		"fdb.dev/internal/relational/api",
		"fdb.dev/internal/relational/core",
		"fdb.dev/internal/relational/relapi",
		"fdb.dev/internal/relational",
		"fdb.dev/internal/relational/sqldriver",
		"fdb.dev/relational/api",
		"fdb.dev/relational/core",
		"fdb.dev/relational/sqldriver",
	}
	// sqlASTRoot is the immutable SQL AST package tree (R10). Only sqlASTPackage
	// itself is kept free of the parser; sqlASTRoot/parse lowers parse trees.
	sqlASTRoot    = "fdb.dev/internal/relational/ast"
	sqlASTPackage = "fdb.dev/internal/relational/ast"
	// sqlASTAllowedRelational are the only relational packages the AST tree's
	// production code may import.
	sqlASTAllowedRelational = []string{
		"fdb.dev/internal/relational/ast",
		"fdb.dev/internal/relational/parser",
		"fdb.dev/internal/relational/relapi",
	}
	// sqlASTForbiddenInASTPackage is what the pure ast package must never import.
	sqlASTForbiddenInASTPackage = []string{
		"fdb.dev/internal/relational/parser",
		"github.com/antlr4-go/antlr",
	}
	// exprWalkerPackage is the expression walker's package; its production files
	// are free of the generated parser and ANTLR (R12).
	exprWalkerPackage = "fdb.dev/internal/relational/query/expr"
	r12ForbiddenRoots = []string{
		"fdb.dev/internal/relational/parser/gen",
		"github.com/antlr4-go/antlr",
	}
	// binderRoots are the packages of the AST binder and lowerer (R11), and
	// r11ForbiddenRoots what their production files must not import: the parser
	// (its generated package included), the AST's text parser, ANTLR, and the
	// layers that call them.
	binderRoots = []string{
		"fdb.dev/internal/relational/query/binder",
		"fdb.dev/internal/relational/query/lower",
	}
	r11ForbiddenRoots = []string{
		"fdb.dev/internal/relational/parser",
		"fdb.dev/internal/relational/ast/parse",
		"github.com/antlr4-go/antlr",
		"fdb.dev/internal/relational/planner",
		"fdb.dev/internal/relational/embedded",
	}
	// relationalHarnessRoots are test/conformance harness subtrees under
	// internal/relational/ that are NOT L6 core runtime packages.
	relationalHarnessRoots = []string{
		"fdb.dev/internal/relational/conformance",
		"fdb.dev/internal/relational/sqltest",
	}
	coreRuntimeExemptions = []string{
		"fdb.dev/pkg/recordlayer/chaos",
		"fdb.dev/pkg/recordlayer/keystoretest",
		"fdb.dev/internal/recordlayer/chaos",
		"fdb.dev/internal/recordlayer/keystoretest",
		"fdb.dev/recordlayer/chaos",
		"fdb.dev/recordlayer/keystoretest",
		"fdb.dev/internal/relational/simgate",
		"fdb.dev/internal/relational/conformance",
		"fdb.dev/internal/relational/sqltest",
	}
	r4ForbiddenRoots = []string{
		"fdb.dev/pkg/testcontainers",
		"github.com/docker/docker",
		"github.com/onsi/ginkgo",
		"github.com/onsi/gomega",
		"github.com/stretchr/testify",
		"go.uber.org/mock",
		"fdb.dev/internal/simfdb",
		"fdb.dev/internal/linters",
		"fdb.dev/pkg/dst",
		"fdb.dev/internal/dst",
	}
	r5TestFrameworkRoots = []string{
		"github.com/stretchr/testify",
		"github.com/onsi/ginkgo",
		"github.com/onsi/gomega",
		"go.uber.org/mock",
	}
	otelRoot = "go.opentelemetry.io/otel"
	// r2AllowedLeaves lists pure, non-storage L0 leaf packages under
	// recordLayerRoots intentionally extracted so the planner and record layer
	// can share them (covering pkg/, internal/, and top-level paths).
	r2AllowedLeaves = []string{
		"fdb.dev/pkg/recordlayer/indexfetch",
		"fdb.dev/pkg/recordlayer/indexpredicate",
		"fdb.dev/pkg/recordlayer/internal/protovalue",
		"fdb.dev/pkg/recordlayer/javanum",
		"fdb.dev/pkg/recordlayer/protoname",
		"fdb.dev/pkg/recordlayer/protoscope",
		"fdb.dev/pkg/recordlayer/tupleordering",
		"fdb.dev/pkg/recordlayer/metadatapb",
		"fdb.dev/pkg/recordlayer/vectorcodec",
		"fdb.dev/internal/recordlayer/indexfetch",
		"fdb.dev/internal/recordlayer/indexpredicate",
		"fdb.dev/internal/recordlayer/javanum",
		"fdb.dev/internal/recordlayer/protoname",
		"fdb.dev/internal/recordlayer/protoscope",
		"fdb.dev/internal/recordlayer/protovalue",
		"fdb.dev/internal/recordlayer/rlcrypto",
		"fdb.dev/internal/recordlayer/rlwire",
		"fdb.dev/internal/recordlayer/textcmp",
		"fdb.dev/internal/recordlayer/tupleordering",
		"fdb.dev/internal/recordlayer/vectorcodec",
		"fdb.dev/recordlayer/indexfetch",
		"fdb.dev/recordlayer/indexpredicate",
		"fdb.dev/recordlayer/internal/protovalue",
		"fdb.dev/recordlayer/javanum",
		"fdb.dev/recordlayer/protoname",
		"fdb.dev/recordlayer/protoscope",
		"fdb.dev/recordlayer/tupleordering",
		"fdb.dev/recordlayer/metadatapb",
		"fdb.dev/recordlayer/vectorcodec",
	}
	// sharedCodecPackages are fdbClientRoots packages sanctioned as a shared codec
	// for the planner (L2/L4) and L0 leaf primitives. They exchange the same
	// runtime tuple.Tuple, tuple.UUID and tuple.Versionstamp values with the
	// record layer and type-switch on them, so type identity must be preserved
	// (Java's planner likewise uses com.apple.foundationdb.tuple directly).
	// Matching is exact: subpackages are not sanctioned. The accepted cost is
	// that tuple imports pkg/fdbgo/fdb, so the planner depends on the fdb
	// package transitively but never directly.
	sharedCodecPackages = []string{
		"fdb.dev/pkg/fdbgo/fdb/tuple",
	}
	repoTopDirs = []string{
		"bench/",
		"cmd/",
		"conformance/",
		"example/",
		"fdb/",
		"infra/",
		"internal/",
		"layers/",
		"pkg/",
		"recordlayer/",
		"relational/",
		"tests/",
		"tools/",
	}
)

// Baseline debt allowlists: every entry is an existing dependency to be
// retired rather than expanded. Keys are repo-relative file paths.
var (
	r1Allow = map[string]map[string]bool{}
	r2Allow = map[string]map[string]bool{}
	r3Allow = map[string]map[string]bool{}
	r4Allow = map[string]map[string]bool{}
	// r5Allow freezes the exact set of normalized packages allowed to import
	// testify, ginkgo, gomega, or gomock (sorted alphabetically).
	r5Allow = map[string]bool{
		"fdb.dev/cmd/bench-report":                                true,
		"fdb.dev/conformance":                                     true,
		"fdb.dev/internal/fdbgo/client":                           true,
		"fdb.dev/internal/fdbgo/transport":                        true,
		"fdb.dev/internal/recordlayer/query/executor":             true,
		"fdb.dev/internal/recordlayer/query/plan/cascades/values": true,
		"fdb.dev/internal/recordlayer/rtree":                      true,
		"fdb.dev/internal/relational/catalog":                     true,
		"fdb.dev/internal/relational/ddl":                         true,
		"fdb.dev/internal/relational/query/expr":                  true,
		"fdb.dev/pkg/fdbgo/fdb":                                   true,
		"fdb.dev/pkg/fdbgo/fdb/subspace":                          true,
		"fdb.dev/pkg/fdbgo/fdb/tuple":                             true,
		"fdb.dev/pkg/recordlayer":                                 true,
		"fdb.dev/pkg/recordlayer/keyspace":                        true,
		"fdb.dev/pkg/recordlayer/vectorindex":                     true,
		"fdb.dev/pkg/testcontainers/foundationdb":                 true,
		"fdb.dev/tests/sql/agg":                                   true,
		"fdb.dev/tests/sql/core":                                  true,
		"fdb.dev/tests/sql/cte":                                   true,
		"fdb.dev/tests/sql/join":                                  true,
		"fdb.dev/tests/sql/select":                                true,
		"fdb.dev/tests/sql/subquery":                              true,
		"fdb.dev/tests/sql/types":                                 true,
	}
	// r6Allow freezes the existing fdbClientRoots production files that
	// import go.opentelemetry.io/otel/trace (split from transaction.go into tx_lifecycle.go + tx_metrics.go).
	r6Allow = map[string]map[string]bool{
		"internal/fdbgo/client/database.go":     {"go.opentelemetry.io/otel/trace": true},
		"internal/fdbgo/client/options.go":      {"go.opentelemetry.io/otel/trace": true},
		"internal/fdbgo/client/span.go":         {"go.opentelemetry.io/otel/trace": true},
		"internal/fdbgo/client/tx_lifecycle.go": {"go.opentelemetry.io/otel/trace": true},
		"internal/fdbgo/client/tx_metrics.go":   {"go.opentelemetry.io/otel/trace": true},
		"pkg/fdbgo/fdb/database_options.go":     {"go.opentelemetry.io/otel/trace": true},
	}
	l0Allow  = map[string]map[string]bool{}
	l3Allow  = map[string]map[string]bool{}
	l6Allow  = map[string]map[string]bool{}
	r7Allow  = map[string]map[string]bool{}
	r8Allow  = map[string]map[string]bool{}
	r9Allow  = map[string]map[string]bool{}
	r11Allow = map[string]map[string]bool{}
	r12Allow = map[string]map[string]bool{}
)

func run(pass *analysis.Pass) (any, error) {
	if pass.Pkg == nil {
		return nil, nil
	}
	pkgPath := normalizePkgPath(pass.Pkg.Path())
	if !within(pkgPath, "fdb.dev") {
		return nil, nil
	}

	inR1 := withinAny(pkgPath, recordLayerRoots)
	inR2 := withinAny(pkgPath, plannerRoots)
	inR3 := withinAny(pkgPath, fdbClientRoots)
	inR4 := withinAny(pkgPath, coreRuntimeRoots) && !withinAny(pkgPath, coreRuntimeExemptions)
	inL0 := withinAny(pkgPath, r2AllowedLeaves)
	inL3 := inR1 && !inL0 && !inR2 && !withinAny(pkgPath, executorRoots)
	inL6 := withinAny(pkgPath, relationalCoreAPIRoots) && !withinAny(pkgPath, sqlDriverRoots) && !withinAny(pkgPath, relationalHarnessRoots)

	for _, file := range pass.Files {
		filename := filepath.ToSlash(pass.Fset.Position(file.Package).Filename)
		if strings.HasPrefix(filename, "external/") || strings.Contains(filename, "/external/") {
			continue
		}
		isTest := strings.HasSuffix(filename, "_test.go")

		for _, spec := range file.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}

			if inR1 && withinAny(imp, relationalRoots) && !isFileImportAllowed(r1Allow, filename, imp) {
				report(pass, spec, "archdeps (R1): record layer package "+pkgPath+" must not import relational package "+imp)
			}
			if inR2 && isR2Forbidden(imp) && !isFileImportAllowed(r2Allow, filename, imp) {
				report(pass, spec, "archdeps (R2): pure planner package "+pkgPath+" must not import storage/FDB package "+imp)
			}
			if inR3 && (withinAny(imp, recordLayerRoots) || withinAny(imp, relationalRoots)) && !isFileImportAllowed(r3Allow, filename, imp) {
				report(pass, spec, "archdeps (R3): FDB client package "+pkgPath+" must not import upper-layer package "+imp)
			}
			if inR4 && !isTest && withinAny(imp, r4ForbiddenRoots) && !isFileImportAllowed(r4Allow, filename, imp) {
				report(pass, spec, "archdeps (R4): core production package "+pkgPath+" must not import test/harness/sim/linter package "+imp)
			}
			if withinAny(imp, r5TestFrameworkRoots) && !r5Allow[pkgPath] {
				report(pass, spec, "archdeps (R5): package "+pkgPath+" is not allowlisted to import test framework "+imp+" (use stdlib testing)")
			}
			if inR3 && !isTest && within(imp, otelRoot) && !isFileImportAllowed(r6Allow, filename, imp) {
				report(pass, spec, "archdeps (R6): FDB client production package "+pkgPath+" must not import OpenTelemetry package "+imp)
			}
			if inL0 && isL0Forbidden(imp) && !isFileImportAllowed(l0Allow, filename, imp) {
				report(pass, spec, "archdeps (L0): leaf package "+pkgPath+" must not import upward package "+imp)
			}
			if inL3 && !isTest && (withinAny(imp, plannerRoots) || withinAny(imp, executorRoots)) && !isFileImportAllowed(l3Allow, filename, imp) {
				report(pass, spec, "archdeps (L3): storage production package "+pkgPath+" must not import planner/executor package "+imp)
			}
			checkEmbeddedBoundaries(pass, spec, pkgPath, filename, imp)
			checkSQLASTIsolation(pass, spec, pkgPath, imp, isTest)
			checkBinderIsolation(pass, spec, pkgPath, filename, imp, isTest)
			checkExprASTWalker(pass, spec, pkgPath, filename, imp, isTest)
			if inL6 && !isTest && withinAny(imp, sqlDriverRoots) && !isFileImportAllowed(l6Allow, filename, imp) {
				report(pass, spec, "archdeps (L6): relational core/api production package "+pkgPath+" must not import sqldriver package "+imp)
			}
		}
	}
	return nil, nil
}

// report raises one diagnostic over an import spec.
func report(pass *analysis.Pass, spec *ast.ImportSpec, message string) {
	pass.Report(analysis.Diagnostic{Pos: spec.Pos(), End: spec.End(), Message: message})
}

// embeddedBoundary is one package-boundary rule of the embedded engine's split
// (R7-R9): files under roots, production and test, must not import the embedded
// engine or the SQL driver, which import them. allow is its baseline.
type embeddedBoundary struct {
	id      string
	subject string
	roots   []string
	allow   map[string]map[string]bool
}

var embeddedBoundaries = []embeddedBoundary{
	{"R7", "DDL compiler", ddlCompilerRoots, r7Allow},
	{"R8", "statement executor", statementExecutorRoots, r8Allow},
	{"R9", "relational planner", relationalPlannerRoots, r9Allow},
}

// checkEmbeddedBoundaries reports imp when pkgPath is under an embeddedBoundary's
// roots and imp is the embedded engine or the SQL driver.
func checkEmbeddedBoundaries(pass *analysis.Pass, spec *ast.ImportSpec, pkgPath, filename, imp string) {
	if !withinAny(imp, embeddedEngineRoots) && !withinAny(imp, sqlDriverRoots) {
		return
	}
	for _, rule := range embeddedBoundaries {
		if withinAny(pkgPath, rule.roots) && !isFileImportAllowed(rule.allow, filename, imp) {
			report(pass, spec, "archdeps ("+rule.id+"): "+rule.subject+" package "+pkgPath+" must not import embedded engine or sqldriver package "+imp)
		}
	}
}

// checkSQLASTIsolation enforces R10 on production files: the ast tree imports
// only sqlASTAllowedRelational among relational packages, and the ast package
// proper imports neither the parser nor ANTLR.
func checkSQLASTIsolation(pass *analysis.Pass, spec *ast.ImportSpec, pkgPath, imp string, isTest bool) {
	if isTest || !within(pkgPath, sqlASTRoot) {
		return
	}
	if withinAny(imp, relationalRoots) && !withinAny(imp, sqlASTAllowedRelational) {
		report(pass, spec, "archdeps (R10): SQL AST package "+pkgPath+" must not import relational package "+imp)
	}
	if pkgPath == sqlASTPackage && withinAny(imp, sqlASTForbiddenInASTPackage) {
		report(pass, spec, "archdeps (R10): the ast package must stay free of parser and ANTLR imports, found "+imp)
	}
}

// isBinderFile reports whether a file is a production file of the binder or the
// lowerer: any non-test file of those packages or of a package beneath them.
func isBinderFile(pkgPath string, isTest bool) bool {
	return !isTest && withinAny(pkgPath, binderRoots)
}

// checkBinderIsolation enforces R11: a file of the binder or the lowerer imports
// neither the parser, the AST's text parser, ANTLR, the planner nor the embedded
// engine.
func checkBinderIsolation(pass *analysis.Pass, spec *ast.ImportSpec, pkgPath, filename, imp string, isTest bool) {
	if isBinderFile(pkgPath, isTest) && withinAny(imp, r11ForbiddenRoots) && !isFileImportAllowed(r11Allow, filename, imp) {
		report(pass, spec, "archdeps (R11): binder/lowerer file "+filename+" must not import parser, ast/parse, ANTLR, planner or embedded package "+imp)
	}
}

// isExprWalkerFile reports whether a file is a production file of the
// expression walker: any non-test file of the expr package itself (not a
// subpackage).
func isExprWalkerFile(pkgPath string, isTest bool) bool {
	return !isTest && pkgPath == exprWalkerPackage
}

// checkExprASTWalker enforces R12: a file of the expression walker imports
// neither the generated parser nor ANTLR.
func checkExprASTWalker(pass *analysis.Pass, spec *ast.ImportSpec, pkgPath, filename, imp string, isTest bool) {
	if isExprWalkerFile(pkgPath, isTest) && withinAny(imp, r12ForbiddenRoots) && !isFileImportAllowed(r12Allow, filename, imp) {
		report(pass, spec, "archdeps (R12): expression walker file "+filename+" must not import generated parser or ANTLR package "+imp)
	}
}

// normalizePkgPath strips external _test suffixes and maps unembedded Bazel
// go_test package paths (e.g. tests/sql/agg/agg_test) to fdb.dev/...
func normalizePkgPath(pkgPath string) string {
	if within(pkgPath, "fdb.dev") {
		return strings.TrimSuffix(pkgPath, "_test")
	}
	for _, prefix := range repoTopDirs {
		if strings.HasPrefix(pkgPath, prefix) {
			dir := path.Dir(pkgPath)
			if dir == "." {
				return "fdb.dev"
			}
			return "fdb.dev/" + dir
		}
	}
	return strings.TrimSuffix(pkgPath, "_test")
}

// isSharedCodec reports whether imp is exactly a sanctioned shared codec package.
func isSharedCodec(imp string) bool {
	return slices.Contains(sharedCodecPackages, imp)
}

func isR2Forbidden(imp string) bool {
	if isSharedCodec(imp) {
		return false
	}
	if withinAny(imp, fdbClientRoots) {
		return true
	}
	if withinAny(imp, recordLayerRoots) {
		if withinAny(imp, plannerRoots) || withinAny(imp, r2AllowedLeaves) {
			return false
		}
		return true
	}
	return false
}

func isL0Forbidden(imp string) bool {
	if isSharedCodec(imp) {
		return false
	}
	if withinAny(imp, fdbClientRoots) || withinAny(imp, relationalRoots) {
		return true
	}
	if withinAny(imp, recordLayerRoots) && !withinAny(imp, r2AllowedLeaves) {
		return true
	}
	return false
}

func within(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

func withinAny(p string, roots []string) bool {
	for _, root := range roots {
		if within(p, root) {
			return true
		}
	}
	return false
}

func hasPathSuffix(slashFilename, repoRel string) bool {
	return slashFilename == repoRel || strings.HasSuffix(slashFilename, "/"+repoRel)
}

func isFileImportAllowed(allow map[string]map[string]bool, slashFilename, imp string) bool {
	for relPath, imps := range allow {
		if hasPathSuffix(slashFilename, relPath) && imps[imp] {
			return true
		}
	}
	return false
}
