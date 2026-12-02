package planner

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
)

// A select item is walked in one of two entries (lower.Item.AsExpression and
// AsProjection), and the entry is the site's, not the item's: the build of a
// computed slot and the projection of an aggregated block walk it as an expression,
// the validation of the list and the build of a regular projection walk it as a
// projection. Walking an item in the other entry changes what it resolves to, so
// each site's entry is pinned here by what the production source calls, and no
// other function may walk an item. An ORDER BY key is walked as an expression at
// each site that walks one, and as nothing else.
var projectionSiteEntries = map[string][]string{
	"resolveSortKeyExprValues":       {"AsExpression"},
	"validateOrderByKeyReference":    {"AsExpression"},
	"validateOrderByKeyColumn":       {"AsExpression"},
	"bindProjectionExpression":       {"AsExpression"},
	"bindProjectionExprValue":        {"AsExpression"},
	"resolvePostAggregateProjection": {"AsExpression"},
	"resolveRegularProjection":       {"AsProjection"},
	"validateProjectionItems":        {"AsProjection"},
}

// projectionSiteCallers are the functions that validate the select list through
// validateProjectionItems, and so take its entry.
var projectionSiteCallers = []string{"validateProjectionExprWalks", "validateGroupingAndProjectionExprs"}

// itemEntryCalls is, per function of the Go source src, the item entries it calls
// (a method of the name, on anything) and whether it calls validateProjectionItems.
func itemEntryCalls(file, src string) (entries map[string][]string, validators []string, err error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		return nil, nil, err
	}
	entries = map[string][]string{}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		validates := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if fn.Sel.Name == "AsExpression" || fn.Sel.Name == "AsProjection" {
					if !slices.Contains(entries[fd.Name.Name], fn.Sel.Name) {
						entries[fd.Name.Name] = append(entries[fd.Name.Name], fn.Sel.Name)
					}
				}
			case *ast.Ident:
				validates = validates || fn.Name == "validateProjectionItems"
			}
			return true
		})
		if validates {
			validators = append(validators, fd.Name.Name)
		}
	}
	return entries, validators, nil
}

func TestProjectionSitesKeepTheirEntry(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatalf("read planner sources: %v", err)
	}
	got := map[string][]string{}
	var validators []string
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
		found, v, err := itemEntryCalls(e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for fn, es := range found {
			got[fn] = append(got[fn], es...)
		}
		validators = append(validators, v...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	for _, fn := range slices.Sorted(maps.Keys(projectionSiteEntries)) {
		if want := projectionSiteEntries[fn]; !slices.Equal(got[fn], want) {
			t.Errorf("%s walks an item as %v, want %v", fn, got[fn], want)
		}
	}
	for fn := range got {
		if _, site := projectionSiteEntries[fn]; !site {
			t.Errorf("%s walks an item, and is not a site this test pins: add it with its entry", fn)
		}
	}
	slices.Sort(validators)
	if want := slices.Sorted(slices.Values(projectionSiteCallers)); !slices.Equal(validators, want) {
		t.Errorf("validateProjectionItems is called by %v, want %v", validators, want)
	}
}

// The scanner finds each shape it must tell apart: an entry in a function, a
// method of the same name on another receiver, two entries in one function, an
// entry in a closure, and the validator's callers.
func TestItemEntryScanFindsEachShape(t *testing.T) {
	t.Parallel()
	const src = `package p
func a(it item) { it.AsExpression() }
func b(it item) { _ = func() { it.AsProjection() } }
func c(it item) { it.AsExpression(); it.AsProjection(); it.AsExpression() }
func d() { validateProjectionItems(nil, nil, false) }
func e() { other.Expression() }
func f() { AsExpression() }
`
	entries, validators, err := itemEntryCalls("p.go", src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"a": {"AsExpression"}, "b": {"AsProjection"}, "c": {"AsExpression", "AsProjection"}}
	if !maps.EqualFunc(entries, want, slices.Equal) {
		t.Errorf("entries %v, want %v", entries, want)
	}
	if !slices.Equal(validators, []string{"d"}) {
		t.Errorf("validators %v, want [d]", validators)
	}
}
