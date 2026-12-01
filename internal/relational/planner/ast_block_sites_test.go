package planner

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
)

// A selectQuery that no classification made has no block to locate, and
// bindBlock leaves it as it is, so a block that needs its AST but was built
// without a classification would pass the pairing unseen. This guard keeps that
// from happening by construction: it lists, from the planner's own production
// source, every site that makes a selectQuery or a selectClassification, and
// every site that binds, and each is accounted for. A site that is new fails the
// test until it is classified here.

type siteKey struct{ file, fn, what string }

func (k siteKey) String() string { return k.file + ": " + k.fn + " (" + k.what + ")" }

// sourceSites is what a scan of production source found.
type sourceSites struct {
	// literals are the composite literals of selectQuery and selectClassification,
	// by the function that holds them (<package> for a package-level variable).
	literals map[siteKey]bool
	// blockKeys are the literals of selectClassification that set block.
	blockKeys map[siteKey]bool
	// emptyCalls are the calls of selectQueryFromClassification with an empty
	// classification literal as its argument.
	emptyCalls map[siteKey]bool
	// calls are the functions called by name, by the function that calls them.
	calls map[string]map[string]bool
}

func calleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func isClassLiteral(e ast.Expr, name string) (*ast.CompositeLit, bool) {
	lit, ok := e.(*ast.CompositeLit)
	if !ok {
		return nil, false
	}
	id, ok := lit.Type.(*ast.Ident)
	return lit, ok && id.Name == name
}

// scan adds the sites of the Go source src, named file, to s.
func (s *sourceSites) scan(file, src string) error {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		return err
	}
	for _, d := range f.Decls {
		fn := "<package>"
		if fd, ok := d.(*ast.FuncDecl); ok {
			fn = fd.Name.Name
		}
		ast.Inspect(d, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				id, ok := n.Type.(*ast.Ident)
				if !ok || (id.Name != "selectQuery" && id.Name != "selectClassification") {
					return true
				}
				s.literals[siteKey{file, fn, id.Name}] = true
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok && id.Name == "selectClassification" {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "block" {
							s.blockKeys[siteKey{file, fn, id.Name}] = true
						}
					}
				}
			case *ast.CallExpr:
				name := calleeName(n)
				if name == "" {
					return true
				}
				if s.calls[fn] == nil {
					s.calls[fn] = map[string]bool{}
				}
				s.calls[fn][name] = true
				if name == "selectQueryFromClassification" && len(n.Args) > 0 {
					if u, ok := n.Args[0].(*ast.UnaryExpr); ok && u.Op == token.AND {
						if lit, ok := isClassLiteral(u.X, "selectClassification"); ok && len(lit.Elts) == 0 {
							s.emptyCalls[siteKey{file, fn, name}] = true
						}
					}
				}
			}
			return true
		})
	}
	return nil
}

func newSourceSites() *sourceSites {
	return &sourceSites{
		literals: map[siteKey]bool{}, blockKeys: map[siteKey]bool{}, emptyCalls: map[siteKey]bool{}, calls: map[string]map[string]bool{},
	}
}

func scanPlannerSites(t *testing.T) *sourceSites {
	t.Helper()
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatalf("read planner sources: %v", err)
	}
	s := newSourceSites()
	files := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := fs.ReadFile(plannerSources, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		files++
		if err := s.scan(e.Name(), string(src)); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	return s
}

// blockCarriers are the functions that make a selectQuery from a classification
// that classifySelectElements made, and so carry the block's locator.
var blockCarriers = map[siteKey]string{
	{"select_classify.go", "classifySelectElements", "selectClassification"}: "the one site that sets block",
	{"select_parser.go", "selectQueryFromClassification", "selectQuery"}:     "copies a classification, block included",
}

// scopeShells are the sites that make a selectQuery or a selectClassification
// with no block: the shells that only describe FROM sources, or ORDER BY keys, to
// a resolver. None is a SELECT block the planner builds, so none needs binding.
var scopeShells = map[siteKey]string{
	{"logical_pred_dml.go", "upgradeDMLWhereWithCatalog", "selectQuery"}:             "the DML target's scope for its WHERE",
	{"logical_pred_dml.go", "resolveUpdateSetElements", "selectQuery"}:               "the UPDATE target's scope for its SET",
	{"logical_pred_union.go", "validateUnionOrderByColumns", "selectQuery"}:          "the keys of a set operation's ORDER BY",
	{"logical_pred_union.go", "validateUnionOrderByColumns", "selectClassification"}: "the keys of a set operation's ORDER BY",
	{"logical_predicate.go", "buildFromOnlySelectScope", "selectClassification"}:     "the FROM-only scope that star expansion reads",
	{"plan_visitor_from.go", "fromPrefixScope", "selectClassification"}:              "the scope of the FROM sources before a join",
}

// entryPoints are the functions that bind or build a block: a scope shell calls
// none of them, so none can be handed to the pairing.
var entryPoints = []string{
	"bindBlock", "needsBinding", "visitSimpleTableBodyUnfolded", "visitSimpleTableClauses",
	"buildLogicalPlanForSelectWithCTECatalog_postBuild", "buildLogicalPlanForSelectWithCTECatalog_postBuildUnfolded",
}

// bindSites are the functions that call bindBlock.
var bindSites = []string{"buildLogicalPlanForSelectWithCTECatalog_postBuildUnfolded", "visitSimpleTableBodyUnfolded"}

func TestEverySelectQuerySiteIsAccountedFor(t *testing.T) {
	t.Parallel()
	s := scanPlannerSites(t)

	want := map[siteKey]bool{}
	for k := range blockCarriers {
		want[k] = true
	}
	for k := range scopeShells {
		want[k] = true
	}
	for k := range s.literals {
		if !want[k] {
			t.Errorf("%s makes a selectQuery or a selectClassification the guard has not classified: a block-less one is never paired, so say here that it is a scope shell, or give it a classification", k)
		}
	}
	for k := range want {
		if !s.literals[k] {
			t.Errorf("%s is in the guard's table but no longer in the source", k)
		}
	}

	// Only the classifier gives a classification its block.
	carriers := map[siteKey]bool{{"select_classify.go", "classifySelectElements", "selectClassification"}: true}
	if !maps.Equal(s.blockKeys, carriers) {
		t.Errorf("block is set at %v, want only %v", slices.Collect(maps.Keys(s.blockKeys)), slices.Collect(maps.Keys(carriers)))
	}

	// A scope shell never reaches the pairing: it calls no entry point.
	for k := range scopeShells {
		for _, entry := range entryPoints {
			if s.calls[k.fn][entry] {
				t.Errorf("%s: a scope shell calls %s, so it may be paired without a block", k, entry)
			}
		}
	}

	// A classification literal handed to selectQueryFromClassification is empty
	// and belongs to a shell.
	for k := range s.emptyCalls {
		if _, shell := scopeShells[siteKey{k.file, k.fn, "selectClassification"}]; !shell {
			t.Errorf("%s builds a selectQuery from an empty classification outside a scope shell", k)
		}
	}
	if len(s.emptyCalls) != 2 {
		t.Errorf("%d calls of selectQueryFromClassification with an empty classification, want the 2 scope shells", len(s.emptyCalls))
	}

	// bindBlock is called by the two build sites and nowhere else.
	var callers []string
	for fn, called := range s.calls {
		if called["bindBlock"] {
			callers = append(callers, fn)
		}
	}
	slices.Sort(callers)
	if wantCallers := slices.Sorted(slices.Values(bindSites)); !slices.Equal(callers, wantCallers) {
		t.Errorf("bindBlock is called by %v, want %v", callers, wantCallers)
	}
}

// The scan finds a literal in a function, in a package-level variable and in an
// argument; a block key; an empty classification handed to the constructor; and
// the calls by name, methods included.
func TestSelectQuerySiteScanFindsEachShape(t *testing.T) {
	t.Parallel()
	s := newSourceSites()
	if err := s.scan("x.go", `package p

var shell = &selectQuery{}

func a() { use(&selectQuery{tableName: "T"}) }

func b() { sq := selectQueryFromClassification(&selectClassification{}, nil); v.bindBlock(sq) }

func c() { _ = &selectClassification{block: newBlockRef(nil), distinct: true} }

func d() { _ = selectQueryFromClassification(cls, nil) }
`); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint(map[siteKey]bool{
		{"x.go", "<package>", "selectQuery"}: true, {"x.go", "a", "selectQuery"}: true, {"x.go", "b", "selectClassification"}: true,
		{"x.go", "c", "selectClassification"}: true,
	})
	if got := fmt.Sprint(s.literals); got != want {
		t.Errorf("literals %s, want %s", got, want)
	}
	if !s.blockKeys[siteKey{"x.go", "c", "selectClassification"}] || len(s.blockKeys) != 1 {
		t.Errorf("block keys %v", s.blockKeys)
	}
	if !s.emptyCalls[siteKey{"x.go", "b", "selectQueryFromClassification"}] || len(s.emptyCalls) != 1 {
		t.Errorf("empty calls %v", s.emptyCalls)
	}
	if !s.calls["b"]["bindBlock"] || !s.calls["d"]["selectQueryFromClassification"] {
		t.Errorf("calls %v", s.calls)
	}
	if err := newSourceSites().scan("bad.go", "package"); err == nil {
		t.Error("a source that does not parse was scanned")
	}
}
