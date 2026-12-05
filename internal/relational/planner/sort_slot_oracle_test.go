package planner

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// The ORDER BY keys that name a select-list item or a group key were bound to them by
// two maps of text, each keyed on the identity text (exprIdentityText) of a rendering the
// logical operators carried: the select items' names, the projection's texts and the
// group keys' displays, against the key's own. They are bound now by the identity of
// the nodes the block's AST holds for the key, the item and the group key (sort_binding.go).
// legacyBindSortKeyOutputText is the old binding kept as an oracle: it is told of every
// block whose sort keys are bound, in every test of this package, binds the same keys
// the old way, and requires the same slot, the same group key, the same Value instance
// and the same flags, key for key.
//
// The oracle is deleted when the planner's lists come from the AST (P3F.6-7).

// legacyGroupKeyOrdinalsByDisplay maps each group key's identity text to its output
// ordinal; nil when the select has no keyed aggregate.
func legacyGroupKeyOrdinalsByDisplay(agg *logical.LogicalAggregate) map[string]int {
	var out map[string]int
	if agg != nil && len(agg.GroupKeys) > 0 {
		out = make(map[string]int)
		for ordinal, gk := range agg.GroupKeys {
			if gk.Value == nil {
				continue
			}
			out[exprIdentityText(gk.Display)] = ordinal
		}
	}
	return out
}

// legacySortKeyOutputIndex maps each select item's identity text to its select-list
// position: the plain items' names first, then the projection's texts, the first match
// of either winning.
func legacySortKeyOutputIndex(sq *selectQuery, proj *logical.LogicalProject) map[string]int {
	colToIdx := make(map[string]int, len(sq.projItems))
	for i, item := range sq.projItems {
		key := exprIdentityText(item.col.name)
		if _, dup := colToIdx[key]; !dup {
			colToIdx[key] = i
		}
	}
	if proj != nil {
		for i, ptext := range proj.Projections {
			key := exprIdentityText(ptext)
			if _, dup := colToIdx[key]; !dup {
				colToIdx[key] = i
			}
		}
	}
	return colToIdx
}

// legacyBindSortKeyOutputText binds the sort keys that name a select-list item or a
// group key by their text.
func legacyBindSortKeyOutputText(sort *logical.LogicalSort, proj *logical.LogicalProject, agg *logical.LogicalAggregate, colToIdx map[string]int, groupKeyOrdinalByDisplay map[string]int, outputBound []bool) {
	for i := range sort.Keys {
		if outputBound[i] || sort.Keys[i].Pos > 0 {
			continue
		}
		if idx, ok := colToIdx[exprIdentityText(sort.Keys[i].Expr)]; ok && proj != nil {
			if idx < len(proj.ProjectedValues) && proj.ProjectedValues[idx] != nil {
				sort.Keys[i].Value = proj.ProjectedValues[idx]
				if len(proj.AggregateOutputOrdinals) == len(proj.Projections) {
					sort.Keys[i].AggregateOutputValueExact = true
				}
			}
		}
		if groupKeyOrdinalByDisplay != nil && !sort.Keys[i].AggregateOutputValueExact {
			if gkOrdinal, ok := groupKeyOrdinalByDisplay[exprIdentityText(sort.Keys[i].Expr)]; ok {
				explain := aggregateNativeOutputName(agg, gkOrdinal)
				if proj != nil && !operatorContains(proj, sort) {
					for pi, ptext := range proj.Projections {
						if !sameExprText(ptext, sort.Keys[i].Expr) {
							continue
						}
						if pi < len(proj.Aliases) && proj.Aliases[pi] != "" {
							explain = unicode15.ToUpperString(proj.Aliases[pi])
						} else {
							explain = unicode15.ToUpperString(ptext)
						}
						break
					}
				}
				sort.Keys[i].Expr = explain
				sort.Keys[i].AggregateOutputOrdinal = gkOrdinal
				sort.Keys[i].HasAggregateOutputOrdinal = true
				sort.Keys[i].Value = nil
			}
		}
	}
}

// legacySortKeys are the keys of b as the old binding left them.
func legacySortKeys(b sortBinding) []logical.SortKey {
	after := b.sort.Keys
	defer func() { b.sort.Keys = after }()
	b.sort.Keys = slices.Clone(b.before)
	legacyBindSortKeyOutputText(b.sort, b.proj, b.agg, legacySortKeyOutputIndex(b.sq, b.proj), legacyGroupKeyOrdinalsByDisplay(b.agg), b.outputBound)
	return b.sort.Keys
}

// sortKeyDiffers is "" when two bound keys are the same, and what differs otherwise:
// the output slot or group key (the Value instance, the ordinal), the flags and the
// name the key reads.
func sortKeyDiffers(want, got logical.SortKey) string {
	var parts []string
	if want.Value != got.Value {
		parts = append(parts, fmt.Sprintf("Value %s against %s", valueText(want.Value), valueText(got.Value)))
	}
	if want.Expr != got.Expr {
		parts = append(parts, fmt.Sprintf("Expr %q against %q", want.Expr, got.Expr))
	}
	if want.AggregateOutputValueExact != got.AggregateOutputValueExact {
		parts = append(parts, fmt.Sprintf("exact %v against %v", want.AggregateOutputValueExact, got.AggregateOutputValueExact))
	}
	if want.HasAggregateOutputOrdinal != got.HasAggregateOutputOrdinal || want.AggregateOutputOrdinal != got.AggregateOutputOrdinal {
		parts = append(parts, fmt.Sprintf("ordinal %v/%d against %v/%d", want.HasAggregateOutputOrdinal, want.AggregateOutputOrdinal, got.HasAggregateOutputOrdinal, got.AggregateOutputOrdinal))
	}
	want.Value, got.Value = nil, nil
	if d := differsFrom(reflect.ValueOf(want), reflect.ValueOf(got)); d != "" && len(parts) == 0 {
		parts = append(parts, d)
	}
	return strings.Join(parts, "; ")
}

func valueText(v values.Value) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%p %s", v, values.ExplainPlanValues([]values.Value{v})[0])
}

// sortOracle records what the binding of the test binary's sort keys ended in, and where
// the oracle and the binding parted.
type sortOracle struct {
	mu         sync.Mutex
	blocks     int
	keys       int
	shapes     map[string]int
	mismatches []string
	taps       oracleBlockTaps[sortBinding]
}

var sortJudge = &sortOracle{shapes: map[string]int{}}

func installSortOracle() {
	obs := sortJudge.observe
	sortObserver.Store(&obs)
}

// check is "" when the old binding binds every key of b as the binding did, and what
// differs otherwise.
func (o *sortOracle) check(b sortBinding) string {
	if b.err != nil {
		return "the binding failed: " + b.err.Error()
	}
	want := legacySortKeys(b)
	var parts []string
	for i := range want {
		if d := sortKeyDiffers(want[i], b.after[i]); d != "" {
			parts = append(parts, fmt.Sprintf("key %d (%q): %s", i, b.before[i].Expr, d))
		}
	}
	return strings.Join(parts, "; ")
}

// keyKind is how the old binding bound key i of b.
func keyKind(b sortBinding, want []logical.SortKey, i int) string {
	switch {
	case b.outputBound[i] || b.before[i].Pos > 0 || b.sq.orderBy[i].pos > 0:
		return "by an ordinal"
	case want[i].HasAggregateOutputOrdinal && !b.before[i].HasAggregateOutputOrdinal:
		return "a group key"
	case want[i].Value != nil && want[i].Value != b.before[i].Value:
		return "an item"
	}
	return "unbound"
}

func (o *sortOracle) observe(b sortBinding) {
	diff := o.check(b)
	text := ""
	if b.sq.block != nil && b.sq.block.ctx != nil {
		text = canonicalTextOf(b.sq.block.ctx)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if b.sq.block != nil {
		if tap := o.taps.match(b.sq.block.ctx); tap != nil {
			tap.hits++
			if tap.hits == 1 {
				tap.sample = b
			}
		}
	}
	o.blocks++
	o.keys += len(b.after)
	if b.err != nil {
		o.shapes["a binding that failed"]++
		o.mismatches = append(o.mismatches, fmt.Sprintf("%s: %s", text, diff))
		return
	}
	want := legacySortKeys(b)
	for i := range want {
		o.shapes["key "+keyKind(b, want, i)]++
	}
	for name, present := range map[string]bool{
		"an aggregate":     b.agg != nil,
		"a projection":     b.proj != nil,
		"a plain item":     len(b.sq.projItems) > 0,
		"a group key":      len(b.sq.groupBy) > 0,
		"a join":           len(b.sq.joins) > 0,
		"a derived table":  b.sq.derivedQuery != nil,
		"several keys":     len(b.after) > 1,
		"a computed item":  slices.ContainsFunc(b.sq.projItems, func(it projItem) bool { return it.expr != nil }),
		"an aliased item":  slices.ContainsFunc(b.sq.projItems, func(it projItem) bool { return it.alias != "" }),
		"an enclosing one": b.sq.enclosingScope != nil,
	} {
		if present {
			o.shapes["block with "+name]++
		}
	}
	if diff != "" {
		o.mismatches = append(o.mismatches, fmt.Sprintf("%s: %s", text, diff))
	}
}

// sortOracleFloors are the populations the whole binary's run must reach: a count of
// zero would be an oracle that judged nothing.
var sortOracleFloors = struct {
	blocks, keys int
	shapes       map[string]int
}{
	blocks: 4500,
	keys:   4900,
	shapes: map[string]int{
		// how the old binding bound each key: an ordinal, an item, a group key, or none
		"key by an ordinal": 1400, "key an item": 1600, "key a group key": 90, "key unbound": 1700,
		// the blocks the keys are in
		"block with a computed item": 550, "block with a derived table": 340, "block with a group key": 1600,
		"block with a join": 740, "block with a plain item": 2600, "block with a projection": 4250,
		"block with an aggregate": 1650, "block with an aliased item": 1150, "block with an enclosing one": 200,
		"block with several keys": 340,
	},
}

// assertSortOracle reports where the oracle and the binding parted, and, when the whole
// suite ran, whether the oracle judged every kind of key.
func assertSortOracle(w io.Writer) bool {
	sortJudge.mu.Lock()
	defer sortJudge.mu.Unlock()
	shown := map[string]bool{}
	for _, m := range sortJudge.mismatches {
		_, diff, _ := strings.Cut(m, ": ")
		if len(shown) >= 10 || shown[diff] {
			continue
		}
		shown[diff] = true
		fmt.Fprintf(w, "sort oracle: %s\n", m)
	}
	failed := len(sortJudge.mismatches) > 0
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "sort oracle: population floors NOT checked (-test.run=%q narrowed the corpus); %d blocks, %d mismatches\n",
			f.Value.String(), sortJudge.blocks, len(sortJudge.mismatches))
		return failed
	}
	fl := sortOracleFloors
	if sortJudge.blocks < fl.blocks {
		fmt.Fprintf(w, "sort oracle: %d blocks, want at least %d\n", sortJudge.blocks, fl.blocks)
		failed = true
	}
	if sortJudge.keys < fl.keys {
		fmt.Fprintf(w, "sort oracle: %d keys, want at least %d\n", sortJudge.keys, fl.keys)
		failed = true
	}
	for shape, want := range fl.shapes {
		if got := sortJudge.shapes[shape]; got < want {
			fmt.Fprintf(w, "sort oracle: %d of %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
	fmt.Fprintf(w, "sort oracle: %d blocks, %d keys, shapes %v, %d mismatches\n", sortJudge.blocks, sortJudge.keys, sortJudge.shapes, len(sortJudge.mismatches))
	return failed
}

// tapped plans sql and returns the binding of the exact source block's sort keys.
func tapped(t *testing.T, sql string) sortBinding {
	t.Helper()
	key := oracleFixtureKey(t, sql)
	sortJudge.mu.Lock()
	err := sortJudge.taps.register(key)
	sortJudge.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	_, planErr := PlanPhysicalForTestWithArgs(sql, rewriteDDL, nil, nil, nil, nil)
	sortJudge.mu.Lock()
	b, err := sortJudge.taps.take(key)
	sortJudge.mu.Unlock()
	if planErr != nil {
		t.Fatalf("%s: %v", sql, planErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if b.sort == nil || b.err != nil {
		t.Fatalf("%s: missing successful sort binding: %v", sql, b.err)
	}
	return b
}

// The oracle is no vacuous comparison: a key bound to another slot, to none, to another
// group key, or read by another name than the old binding gave it, is reported; and the
// keys it judges are bound by the old binding to the kinds of output it says.
func TestSortOracleSeesADisagreement(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, sql, kind string
		mutations       map[string]func(k *logical.SortKey, b *sortBinding)
	}{
		{"an item", "SELECT f + 1 AS oracle_a, g + 1 AS oracle_b FROM w ORDER BY g + 1", "an item", map[string]func(k *logical.SortKey, b *sortBinding){
			"another slot": func(k *logical.SortKey, b *sortBinding) { k.Value = b.proj.ProjectedValues[0] },
			"no slot":      func(k *logical.SortKey, b *sortBinding) { k.Value = nil },
			"another name": func(k *logical.SortKey, b *sortBinding) { k.Expr = "OTHER" },
		}},
		{"a group key", "SELECT COUNT(*) AS oracle_c FROM w GROUP BY f ORDER BY f", "a group key", map[string]func(k *logical.SortKey, b *sortBinding){
			"another ordinal": func(k *logical.SortKey, b *sortBinding) { k.AggregateOutputOrdinal++ },
			"no group key":    func(k *logical.SortKey, b *sortBinding) { k.HasAggregateOutputOrdinal = false },
			"a Value":         func(k *logical.SortKey, b *sortBinding) { k.Value = b.proj.ProjectedValues[0] },
		}},
		{"an aggregate", "SELECT f, SUM(g) AS oracle_s FROM w GROUP BY f ORDER BY SUM(g)", "an item", map[string]func(k *logical.SortKey, b *sortBinding){
			"another slot": func(k *logical.SortKey, b *sortBinding) { k.Value = b.proj.ProjectedValues[0] },
			"not exact":    func(k *logical.SortKey, b *sortBinding) { k.AggregateOutputValueExact = false },
			"a group key":  func(k *logical.SortKey, b *sortBinding) { k.HasAggregateOutputOrdinal = true },
			"a position":   func(k *logical.SortKey, b *sortBinding) { k.Pos = 1 },
		}},
		{"a position", "SELECT f + 1 AS oracle_p, g FROM w ORDER BY 2", "by an ordinal", map[string]func(k *logical.SortKey, b *sortBinding){
			"another slot": func(k *logical.SortKey, b *sortBinding) { k.Value = b.proj.ProjectedValues[0] },
		}},
		{"a key that names nothing", "SELECT f + 1 AS oracle_u, g FROM w ORDER BY f", "unbound", map[string]func(k *logical.SortKey, b *sortBinding){
			"a slot": func(k *logical.SortKey, b *sortBinding) { k.Value = b.proj.ProjectedValues[0] },
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := tapped(t, tc.sql)
			if d := sortJudge.check(b); d != "" {
				t.Fatalf("the old binding was reported as a disagreement: %s", d)
			}
			want := legacySortKeys(b)
			if got := keyKind(b, want, 0); got != tc.kind {
				t.Fatalf("the old binding bound the key %s, want %s", got, tc.kind)
			}
			for name, mutate := range tc.mutations {
				saved := b.after[0]
				mutate(&b.after[0], &b)
				if sortJudge.check(b) == "" {
					t.Errorf("a binding with %s was not reported", name)
				}
				b.after[0] = saved
			}
		})
	}
}

// The binding by identity is the only reader of the observer: the oracle is the tests', so
// it is never stored, swapped or read anywhere else.
func TestOnlyTheSortKeyBindingReadsTheSortObserver(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(plannerSources, ".")
	if err != nil {
		t.Fatalf("read planner sources: %v", err)
	}
	var uses []observerUse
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
		found, err := scanUsesOf("sortObserver", e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		uses = append(uses, found...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	want := []observerUse{
		{"sort_binding.go", "<package>", "decl"},
		{"logical_pred_orderby.go", "bindSortKeys", "Load"},
	}
	if !slices.Equal(sortedUses(uses), sortedUses(want)) {
		t.Errorf("production source uses sortObserver as %v, want only %v", uses, want)
	}
}
