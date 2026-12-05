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
	"testing/fstest"
)

// Count calls to live locator helpers per file to ratchet down the planner's ANTLR reliance.
// Stale allowances fail alongside new calls so that each removal lowers the bound.
var locatorHelpers = []string{
	"walkPredicate", "walkExpression", "walkProjection", "walkSubqueryPredicate", "walkMacroBody",
	"containsExistsAtom", "containsSubqueryAtom", "whereExistsInScalarPosition", "anyWhereExistsInScalarPosition",
	"rejectWindowedAggregate", "rejectArrayAggOrderBy", "tableInForce", "useTable",
	// The pairing of a block's clauses with its AST's: it is deleted when the
	// binder builds the planner's lists itself.
	"bindBlock",
}

// Retired locator readers belong only to the independent test oracle.
var (
	retiredLocatorHelpers = []string{"arrayAggOptions", "boundValueOf"}
	allLocatorHelpers     = append(slices.Clone(locatorHelpers), retiredLocatorHelpers...)
)

// locatorFiles define the helpers and the pairing, so their own calls are not the
// planner's reliance on the locator.
var locatorFiles = []string{"ast_walk.go", "ast_locator.go", "ast_block.go"}

// locatorCensus is the calls of each helper in each production file of the
// planner outside locatorFiles.
var locatorCensus = map[string]map[string]int{
	"block_upgrades.go":        {"bindBlock": 1},
	"bound_query.go":           {"rejectArrayAggOrderBy": 1, "rejectWindowedAggregate": 1},
	"cascades_gen_dml.go":      {"anyWhereExistsInScalarPosition": 1, "rejectArrayAggOrderBy": 1, "rejectWindowedAggregate": 1, "whereExistsInScalarPosition": 2},
	"cascades_gen_select.go":   {"rejectArrayAggOrderBy": 1, "rejectWindowedAggregate": 1},
	"inline_values.go":         {"walkProjection": 1},
	"insert_cascades.go":       {"walkExpression": 1, "walkProjection": 2},
	"logical_pred_dml.go":      {"containsExistsAtom": 1, "containsSubqueryAtom": 1, "walkExpression": 1, "walkSubqueryPredicate": 1},
	"logical_pred_where.go":    {"walkPredicate": 1},
	"macro_function.go":        {"walkMacroBody": 1, "walkProjection": 1},
	"param_binding.go":         {"useTable": 1},
	"plan_harness.go":          {"rejectArrayAggOrderBy": 1, "rejectWindowedAggregate": 1},
	"plan_harness_dml.go":      {"rejectArrayAggOrderBy": 1, "rejectWindowedAggregate": 1},
	"query_bindings.go":        {"tableInForce": 1, "useTable": 1},
	"subquery_clause.go":       {"walkPredicate": 1},
	"system_tables.go":         {"walkPredicate": 1},
	"table_function_source.go": {"walkProjection": 1},
}

// locatorCalls counts direct unqualified calls, not methods, definitions or mentions.
func locatorCalls(name, src string, helpers []string) (map[string]int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && slices.Contains(helpers, id.Name) {
				out[id.Name]++
			}
		}
		return true
	})
	return out, nil
}

// scanLocatorCensus counts retired calls even inside the locator implementation.
func scanLocatorCensus(sources fs.FS, skipLive []string, minFiles int) (map[string]map[string]int, error) {
	entries, err := fs.ReadDir(sources, ".")
	if err != nil {
		return nil, fmt.Errorf("read planner sources: %w", err)
	}
	got := map[string]map[string]int{}
	liveFiles := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := fs.ReadFile(sources, name)
		if err != nil {
			return nil, err
		}
		helpers := allLocatorHelpers
		if slices.Contains(skipLive, name) {
			helpers = retiredLocatorHelpers
		} else {
			liveFiles++
		}
		counts, err := locatorCalls(name, string(src), helpers)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if len(counts) > 0 {
			got[name] = counts
		}
	}
	if liveFiles < minFiles {
		return nil, fmt.Errorf("scanned %d production files for live calls, want at least %d", liveFiles, minFiles)
	}
	return got, nil
}

func measureLocatorCensus(t *testing.T, skipLive []string) map[string]map[string]int {
	t.Helper()
	got, err := scanLocatorCensus(plannerSources, skipLive, 100)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// censusDiff lists the files whose counts differ from the table, saying which way.
func censusDiff(got, want map[string]map[string]int) []string {
	var msgs []string
	files := map[string]bool{}
	for f := range got {
		files[f] = true
	}
	for f := range want {
		files[f] = true
	}
	for _, f := range slices.Sorted(maps.Keys(files)) {
		for _, h := range retiredLocatorHelpers {
			if n := got[f][h]; n != 0 {
				msgs = append(msgs, fmt.Sprintf("%s: retired helper %s is called %d times, want zero", f, h, n))
			}
			if _, listed := want[f][h]; listed {
				msgs = append(msgs, fmt.Sprintf("%s: retired helper %s must not be in the table", f, h))
			}
		}
		for _, h := range locatorHelpers {
			g, w := got[f][h], want[f][h]
			switch {
			case g > w:
				msgs = append(msgs, fmt.Sprintf("%s: %s is called %d times, the table allows %d: the locator must not grow", f, h, g, w))
			case g < w:
				msgs = append(msgs, fmt.Sprintf("%s: %s is called %d times, the table says %d: lower the table", f, h, g, w))
			}
		}
	}
	return msgs
}

func TestLocatorCallSitesOnlyGoDown(t *testing.T) {
	t.Parallel()
	got := measureLocatorCensus(t, locatorFiles)
	if msgs := censusDiff(got, locatorCensus); len(msgs) > 0 {
		t.Errorf("the locator call-site census changed:\n%s", strings.Join(msgs, "\n"))
	}
	// A census that counts nothing proves nothing: every helper is called somewhere.
	total := map[string]int{}
	for _, counts := range locatorCensus {
		for h, n := range counts {
			total[h] += n
		}
	}
	for _, h := range locatorHelpers {
		if total[h] == 0 {
			t.Errorf("the table has no call of %s", h)
		}
	}
	t.Logf("locator call sites: %d files, %v", len(locatorCensus), total)
}

func TestRetiredAggregateLocatorGuardDetectsEachCall(t *testing.T) {
	t.Parallel()
	const locator = `package p

// Merely mentioning boundValueOf() or arrayAggOptions() is not a call.
func arrayAggOptions() {}
func boundValueOf() {}
func decoys() {
	x.arrayAggOptions()
	(x.boundValueOf)()
	_ = arrayAggOptions
	_ = boundValueOf
	walkPredicate() // A live call in an excluded file is not measured.
}
`
	const other = "package p; func f() { walkPredicate() }"
	const testOnly = "package p; func f() { arrayAggOptions(); (boundValueOf)() }"
	const excluded = "ast_locator.go"
	sources := fstest.MapFS{
		excluded:    {Data: []byte(locator)},
		"other.go":  {Data: []byte(other)},
		"p_test.go": {Data: []byte(testOnly)},
	}
	want := map[string]map[string]int{"other.go": {"walkPredicate": 1}}
	got, err := scanLocatorCensus(sources, locatorFiles, 1)
	if err != nil {
		t.Fatal(err)
	}
	if msgs := censusDiff(got, want); len(msgs) != 0 {
		t.Fatalf("decoys changed the live census: %v", msgs)
	}
	for _, name := range []string{"arrayAggOptions", "boundValueOf"} {
		call := "\nfunc regression() { nested(" + name + "(), ((" + name + "))()) }"
		sources[excluded] = &fstest.MapFile{Data: []byte(locator + call)}
		sources["other.go"] = &fstest.MapFile{Data: []byte(other + call)}
		got, err := scanLocatorCensus(sources, locatorFiles, 1)
		if err != nil {
			t.Fatal(err)
		}
		callDiff := ": retired helper " + name + " is called 2 times, want zero"
		if msgs := censusDiff(got, want); !slices.Equal(msgs, []string{excluded + callDiff, "other.go" + callDiff}) {
			t.Errorf("retired calls of %s: expected two calls per production file, got %v", name, msgs)
		}
		allowed := map[string]map[string]int{excluded: {name: 2}, "other.go": {"walkPredicate": 1, name: 2}}
		tableDiff := ": retired helper " + name + " must not be in the table"
		if msgs := censusDiff(got, allowed); !slices.Equal(msgs, []string{excluded + callDiff, excluded + tableDiff, "other.go" + callDiff, "other.go" + tableDiff}) {
			t.Errorf("table entry excused retired calls of %s: %v", name, msgs)
		}
	}
}

func TestLocatorCensusRejectsAnEmptyProductionPopulation(t *testing.T) {
	t.Parallel()
	sources := fstest.MapFS{"p_test.go": {Data: []byte("package p; func f() { walkPredicate(); boundValueOf() }")}}
	got, err := scanLocatorCensus(sources, locatorFiles, 1)
	if got != nil || err == nil || !strings.Contains(err.Error(), "scanned 0 production files") {
		t.Errorf("empty production census: got %v, error %v", got, err)
	}
}

// Every live helper the census names is a function of the planner's locator, so a
// rename cannot leave the census counting nothing.
func TestLocatorHelpersAreDefined(t *testing.T) {
	t.Parallel()
	defined := map[string]bool{}
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := fs.ReadFile(plannerSources, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), e.Name(), src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && slices.Contains(locatorHelpers, fn.Name.Name) {
				defined[fn.Name.Name] = true
			}
		}
	}
	for _, h := range locatorHelpers {
		if !defined[h] {
			t.Errorf("%s is not a function of the planner", h)
		}
	}
}

// The census counts calls of the named functions and nothing else, and its
// comparison fails in both directions.
func TestLocatorCensusCountsOnlyCalls(t *testing.T) {
	t.Parallel()
	src := `package p

func walkPredicate() {}

func f() {
	walkPredicate()
	(walkPredicate)()
	_ = walkExpression((walkProjection)())
	x.walkPredicate()
	g := walkPredicate
	_ = g
	go useTable()
	defer tableInForce()
	notAHelper()
}
`
	got, err := locatorCalls("p.go", src, locatorHelpers)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"walkPredicate": 2, "walkExpression": 1, "walkProjection": 1, "useTable": 1, "tableInForce": 1}
	if !maps.Equal(got, want) {
		t.Errorf("counted %v, want %v", got, want)
	}
	if _, err := locatorCalls("bad.go", "package", locatorHelpers); err == nil {
		t.Error("a source that does not parse was counted")
	}

	table := map[string]map[string]int{"a.go": {"walkPredicate": 2}}
	for _, tc := range []struct {
		name string
		got  map[string]map[string]int
		want string
	}{
		{"equal", map[string]map[string]int{"a.go": {"walkPredicate": 2}}, ""},
		{"grown", map[string]map[string]int{"a.go": {"walkPredicate": 3}}, "must not grow"},
		{"a new call in a new file", map[string]map[string]int{"a.go": {"walkPredicate": 2}, "b.go": {"useTable": 1}}, "b.go: useTable is called 1 times, the table allows 0"},
		{"lowered", map[string]map[string]int{"a.go": {"walkPredicate": 1}}, "lower the table"},
		{"gone", map[string]map[string]int{}, "lower the table"},
	} {
		msgs := strings.Join(censusDiff(tc.got, table), "\n")
		if (tc.want == "") != (msgs == "") || !strings.Contains(msgs, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, msgs, tc.want)
		}
	}
}

// The files the census skips are the locator's own, and exist.
func TestLocatorCensusSkipsOnlyTheLocator(t *testing.T) {
	t.Parallel()
	for _, f := range locatorFiles {
		if _, err := fs.Stat(plannerSources, f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	// The locator's own files call none of the helpers, so skipping them hides
	// no call.
	if all := measureLocatorCensus(t, nil); len(censusDiff(all, locatorCensus)) != 0 {
		t.Errorf("the locator's own files call the helpers: %v", censusDiff(all, locatorCensus))
	}
}
