package planner

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// A block's SELECT list and the clauses after it (GROUP BY, HAVING, QUALIFY, ORDER BY) are
// classified into the planner's projection items, aggregate columns, output slots, group
// keys, sort keys and the rest of selectClassification. The classification used to read the
// parse tree (select_list_legacy_test.go, select_clause_legacy_test.go); it reads the
// block's AST now. The legacy classifier is kept as an oracle: classifySelectElements tells
// listObserver of every block it classifies, in every test of this package, and the oracle
// classifies the same block the old way and requires the same classification, field by
// field, the same context and Value instances, and the same error, with the star
// expansions the binder asked for answered the same way.

// expansionLog records the star expansions a classification asked for and replays them to
// the oracle, so that both classifications are given the same columns and Values.
type expansionLog struct {
	calls   map[string][]expansion
	used    map[string]int
	overrun bool
}

type expansion struct {
	cols []projCol
	ok   bool
}

func (l *expansionLog) record(inner starExpander) starExpander {
	if inner == nil {
		return nil
	}
	l.calls = map[string][]expansion{}
	return func(qualifier string) ([]projCol, bool) {
		cols, ok := inner(qualifier)
		l.calls[qualifier] = append(l.calls[qualifier], expansion{cols, ok})
		return cols, ok
	}
}

func (l *expansionLog) replay(inner starExpander) starExpander {
	if inner == nil {
		return nil
	}
	l.used = map[string]int{}
	return func(qualifier string) ([]projCol, bool) {
		i := l.used[qualifier]
		l.used[qualifier]++
		if i >= len(l.calls[qualifier]) {
			l.overrun = true
			return nil, false
		}
		e := l.calls[qualifier][i]
		return e.cols, e.ok
	}
}

// unreplayed is "" when the oracle asked for every expansion the classification did, and no more.
func (l *expansionLog) unreplayed() string {
	if l.overrun {
		return "the oracle asked for an expansion the binder did not"
	}
	for q, calls := range l.calls {
		if l.used[q] != len(calls) {
			return fmt.Sprintf("the binder expanded %q %d times, the oracle %d", q, len(calls), l.used[q])
		}
	}
	return ""
}

// listRun is one block as the oracle was told of it.
type listRun struct {
	simpleTable *antlrgen.SimpleTableContext
	got, want   *selectClassification
	gotErr      error
	wantErr     error
}

// listDiffers is "" when two classifications are the same, and where they differ otherwise.
func listDiffers(got *selectClassification, gotErr error, want *selectClassification, wantErr error) string {
	if (gotErr == nil) != (wantErr == nil) {
		return fmt.Sprintf("error %v against %v", gotErr, wantErr)
	}
	if gotErr != nil {
		gc, gm := outcomeOf(gotErr)
		wc, wm := outcomeOf(wantErr)
		if gc != wc || gm != wm {
			return fmt.Sprintf("error %s %q against %s %q", gc, gm, wc, wm)
		}
		return ""
	}
	if got == nil || want == nil {
		return fmt.Sprintf("missing classification (got: %t, want: %t)", got == nil, want == nil)
	}
	a, b := *want, *got
	a.block, b.block = nil, nil
	return differsFrom(reflect.ValueOf(a), reflect.ValueOf(b))
}

type listOracle struct {
	mu         sync.Mutex
	blocks     int
	unlocated  int
	shapes     map[string]int
	mismatches []string
	taps       oracleBlockTaps[listRun]
}

var listJudge = &listOracle{shapes: map[string]int{}}

func installListOracle() {
	obs := listJudge.observe
	listObserver.Store(&obs)
}

func (o *listOracle) observe(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander, next func(starExpander) (*selectClassification, error)) (*selectClassification, error) {
	var log expansionLog
	got, gotErr := next(log.record(expandStar))
	want, wantErr := legacyClassifyBlock(simpleTable, log.replay(expandStar))
	diff := listDiffers(got, gotErr, want, wantErr)
	if diff == "" {
		diff = log.unreplayed()
	}
	// A block the AST has no node of is the planner's own defect, which the classification of
	// the list reports and the old one did not need the AST to find.
	unlocated := diff != "" && wantErr == nil && internalWalkError(gotErr) != nil
	text := canonicalTextOf(simpleTable)
	o.mu.Lock()
	defer o.mu.Unlock()
	if tap := o.taps.match(simpleTable); tap != nil {
		tap.hits++
		if tap.hits == 1 {
			// The build goes on to complete the classification it was given.
			snap := got
			if got != nil {
				snap = cloneClassification(got)
			}
			tap.sample = listRun{simpleTable, snap, want, gotErr, wantErr}
		}
	}
	o.blocks++
	for shape := range listShapes(want, wantErr) {
		o.shapes[shape]++
	}
	switch {
	case unlocated:
		o.unlocated++
	case diff != "":
		o.mismatches = append(o.mismatches, fmt.Sprintf("%s: %s", text, diff))
	}
	return got, gotErr
}

// listShapes are the kinds of list the old classification made of a block.
func listShapes(cls *selectClassification, err error) map[string]bool {
	out := map[string]bool{}
	if err != nil {
		out["an error"] = true
		_, m := outcomeOf(err)
		for sub, shape := range map[string]string{
			"nested aggregate":             "an error: a nested aggregate",
			"out of range":                 "an error: a position out of range",
			"duplicate column":             "an error: a repeated ORDER BY position",
			"duplicate alias":              "an error: a repeated GROUP BY alias",
			"must appear in the GROUP BY":  "an error: an ungrouped column",
			"cannot be used with GROUP BY": "an error: a star with GROUP BY",
			"cannot be expanded":           "an error: a star with GROUP BY",
		} {
			if strings.Contains(m, sub) {
				out[shape] = true
			}
		}
		return out
	}
	for name, present := range map[string]bool{
		"a plain item":           len(cls.projItems) > 0,
		"a computed item":        slices.ContainsFunc(cls.projItems, func(it projItem) bool { return it.expr != nil }),
		"an aliased item":        slices.ContainsFunc(cls.projItems, func(it projItem) bool { return it.alias != "" }),
		"a star item":            hasStarItem(cls.projItems),
		"a sole qualified star":  cls.projQualifier != "",
		"a count star":           cls.countStar,
		"an aggregate":           slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggFunc != "" && ac.visible }),
		"a hidden aggregate":     slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggFunc != "" && !ac.visible }),
		"a wrapped aggregate":    slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.visible && ac.outExpr != nil }),
		"a group column":         slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.groupCol != "" }),
		"a bound group column":   slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.groupColValue != nil }),
		"a DISTINCT aggregate":   slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggDistinct }),
		"an ARRAY_AGG":           slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggFunc == "ARRAY_AGG" }),
		"an aliased aggregate":   slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.outputAliased }),
		"an expression operand":  slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggExpr != nil }),
		"a qualified operand":    slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return ac.aggArgQualified }),
		"a struct path":          slices.ContainsFunc(cls.projItems, func(it projItem) bool { return len(it.col.segs) > 2 }) || slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return len(ac.groupColSegs) > 2 || len(ac.aggArgSegs) > 2 }),
		"an expanded star slot":  slices.ContainsFunc(cls.selectSlots, func(s selectOutputSlot) bool { return s.column != nil }),
		"a group by":             len(cls.groupBy) > 0,
		"an order by":            len(cls.orderBy) > 0,
		"a having":               cls.havingExpr != nil,
		"a group by position":    slices.ContainsFunc(cls.groupBy, func(k groupKeyRef) bool { return k.element != nil }),
		"a group by expression":  slices.ContainsFunc(cls.groupBy, func(k groupKeyRef) bool { return k.expr != nil }),
		"a group by alias":       len(cls.groupByAliases) > 0,
		"a group by struct path": slices.ContainsFunc(cls.groupBy, func(k groupKeyRef) bool { return len(k.segs) > 2 }),
		"a bound group by key":   slices.ContainsFunc(cls.groupBy, func(k groupKeyRef) bool { return k.bound != nil }),
		"an order by position":   slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return o.pos > 0 }),
		"an order by expression": slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return o.expr != nil }),
		"an order by name":       slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return o.bareRef }),
		"an order by path":       slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return o.qualified }),
		"an order by wrapper":    slices.ContainsFunc(cls.aggCols, func(ac aggSelectCol) bool { return !ac.visible && ac.aggFunc == "" && ac.outExpr != nil }),
		"a descending order by":  slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return !o.ascending }),
		"a NULLS order by":       slices.ContainsFunc(cls.orderBy, func(o orderByClause) bool { return o.nullsFirst != nil }),
		"a having qualify":       cls.havingIsQualify,
		"a qualify":              cls.qualifyExpr != nil || cls.qualifyAfterAggregate != nil || cls.havingIsQualify,
		"a having and qualify":   cls.havingExpr != nil && !cls.havingIsQualify && cls.qualifyAfterAggregate != nil,
		"a distinct block":       cls.distinct,
		"several slots":          len(cls.selectSlots) > 1,
		"a slot with an alias":   slices.ContainsFunc(cls.selectSlots, func(s selectOutputSlot) bool { return s.alias != "" && s.column == nil }),
	} {
		if present {
			out[name] = true
		}
	}
	return out
}

// listOracleFloors are the populations the whole binary's run must reach: a count of zero
// would be an oracle that judged nothing. They leave a margin of about a tenth below what a
// run measures: the counts move by a few between runs.
var listOracleFloors = struct {
	blocks int
	shapes map[string]int
}{
	blocks: 60000,
	shapes: map[string]int{
		"a DISTINCT aggregate":                   200,
		"a bound group column":                   1120,
		"a computed item":                        8240,
		"a count star":                           590,
		"a distinct block":                       730,
		"a group by":                             13440,
		"a group column":                         10420,
		"a having":                               6500,
		"a hidden aggregate":                     4970,
		"a plain item":                           29020,
		"a qualified operand":                    1300,
		"a slot with an alias":                   4150,
		"a sole qualified star":                  2000,
		"a star item":                            160,
		"a struct path":                          510,
		"a wrapped aggregate":                    3540,
		"an ARRAY_AGG":                           300,
		"an aggregate":                           7520,
		"an aliased aggregate":                   2730,
		"an aliased item":                        3740,
		"an error":                               1210,
		"an error: a nested aggregate":           120,
		"a NULLS order by":                       150,
		"a bound group by key":                   104,
		"a descending order by":                  1100,
		"a group by alias":                       1060,
		"a group by expression":                  2110,
		"a group by position":                    1110,
		"a group by struct path":                 650,
		"a having and qualify":                   560,
		"a having qualify":                       1220,
		"a qualify":                              3880,
		"an error: a position out of range":      710,
		"an error: a repeated GROUP BY alias":    51,
		"an error: a repeated ORDER BY position": 17,
		"an error: a star with GROUP BY":         165,
		"an error: an ungrouped column":          440,
		"an order by expression":                 1810,
		"an order by name":                       5740,
		"an order by path":                       2550,
		"an order by position":                   1240,
		"an order by wrapper":                    324,
		"an expanded star slot":                  2390,
		"an expression operand":                  1000,
		"an order by":                            10980,
		"several slots":                          15260,
	},
}

// listOracleUnlocatedFixtures is the number of blocks of trees whose AST was made not to
// have them, which the tests plan to see the plan fail closed.
const listOracleUnlocatedFixtures = 10

// assertListOracle reports where the oracle and the classification parted, and, when the
// whole suite ran, whether the oracle judged every kind of list.
func assertListOracle(w io.Writer) bool {
	listJudge.mu.Lock()
	defer listJudge.mu.Unlock()
	shown := map[string]bool{}
	for _, m := range listJudge.mismatches {
		_, diff, _ := strings.Cut(m, ": ")
		if len(shown) >= 10 || shown[diff] {
			continue
		}
		shown[diff] = true
		fmt.Fprintf(w, "list oracle: %s\n", m)
	}
	failed := len(listJudge.mismatches) > 0
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "list oracle: population floors NOT checked (-test.run=%q narrowed the corpus); %d blocks, %d mismatches\n",
			f.Value.String(), listJudge.blocks, len(listJudge.mismatches))
		return failed
	}
	if listJudge.unlocated > listOracleUnlocatedFixtures {
		fmt.Fprintf(w, "list oracle: %d blocks with no AST, want at most %d\n", listJudge.unlocated, listOracleUnlocatedFixtures)
		failed = true
	}
	fl := listOracleFloors
	if listJudge.blocks < fl.blocks {
		fmt.Fprintf(w, "list oracle: %d blocks, want at least %d\n", listJudge.blocks, fl.blocks)
		failed = true
	}
	for shape, want := range fl.shapes {
		if got := listJudge.shapes[shape]; got < want {
			fmt.Fprintf(w, "list oracle: %d of %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
	fmt.Fprintf(w, "list oracle: %d blocks, %d with no AST, shapes %v, %d mismatches\n", listJudge.blocks, listJudge.unlocated, listJudge.shapes, len(listJudge.mismatches))
	return failed
}

// oracleBlockKey identifies the block's span in the full, original SQL, not
// its rendered text or an alias that another parallel fixture might use.
type oracleBlockKey struct {
	sql  string
	span cpSpan
}

func oracleKeyOfBlock(block *antlrgen.SimpleTableContext) (oracleBlockKey, bool) {
	if block == nil {
		return oracleBlockKey{}, false
	}
	span, ok := spanOfCtx(block)
	if !ok {
		return oracleBlockKey{}, false
	}
	sql, ok := exprshadow.TextOf(block)
	return oracleBlockKey{sql, span}, ok
}

func onlyOracleBlock(t *testing.T, sql string) *antlrgen.SimpleTableContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	attachStatementAST(root, sql)
	blocks := simpleTablesOf(root)
	if len(blocks) != 1 {
		t.Fatalf("%q: want one block, got %d", sql, len(blocks))
	}
	return blocks[0]
}

func oracleFixtureKey(t *testing.T, sql string) oracleBlockKey {
	t.Helper()
	key, ok := oracleKeyOfBlock(onlyOracleBlock(t, sql))
	if !ok || key.sql != sql {
		t.Fatalf("%q: the fixture has no exact source block", sql)
	}
	return key
}

type oracleBlockTap[T any] struct {
	sample T
	hits   int
}

// oracleBlockTaps are accessed under the owning oracle's mutex.
type oracleBlockTaps[T any] map[oracleBlockKey]*oracleBlockTap[T]

func (taps *oracleBlockTaps[T]) register(key oracleBlockKey) error {
	if _, exists := (*taps)[key]; exists {
		return fmt.Errorf("a tap for %q at %v is already registered", key.sql, key.span)
	}
	if *taps == nil {
		*taps = make(oracleBlockTaps[T])
	}
	(*taps)[key] = &oracleBlockTap[T]{}
	return nil
}

func (taps oracleBlockTaps[T]) match(block *antlrgen.SimpleTableContext) *oracleBlockTap[T] {
	if len(taps) != 0 {
		if key, ok := oracleKeyOfBlock(block); ok {
			return taps[key]
		}
	}
	return nil
}

func (taps oracleBlockTaps[T]) take(key oracleBlockKey) (T, error) {
	tap := taps[key]
	delete(taps, key)
	if tap == nil || tap.hits != 1 {
		var zero T
		hits := 0
		if tap != nil {
			hits = tap.hits
		}
		return zero, fmt.Errorf("%q: oracle tap saw %d observations, want exactly 1", key.sql, hits)
	}
	return tap.sample, nil
}

// tappedList plans sql and returns its successful classification. Planning may
// still fail later; a rejected classification is not a sample to mutate.
func tappedList(t *testing.T, sql string) listRun {
	t.Helper()
	key := oracleFixtureKey(t, sql)
	listJudge.mu.Lock()
	err := listJudge.taps.register(key)
	listJudge.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = PlanPhysicalForTestWithArgs(sql, rewriteDDL, nil, nil, nil, nil)
	listJudge.mu.Lock()
	b, err := listJudge.taps.take(key)
	listJudge.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.sampleError(); err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	return b
}

func (b listRun) sampleError() error {
	if b.got == nil || b.want == nil || b.gotErr != nil || b.wantErr != nil {
		return fmt.Errorf("need two successful classifications, got actual=%t (%v), legacy=%t (%v)",
			b.got != nil, b.gotErr, b.want != nil, b.wantErr)
	}
	return nil
}

// cloneClassification is cls with its lists copied, so a mutation does not reach the
// classification the planner holds.
func cloneClassification(cls *selectClassification) *selectClassification {
	c := *cls
	c.projItems = slices.Clone(cls.projItems)
	c.aggCols = slices.Clone(cls.aggCols)
	c.selectSlots = slices.Clone(cls.selectSlots)
	c.groupBy = slices.Clone(cls.groupBy)
	c.orderBy = slices.Clone(cls.orderBy)
	c.groupByAliases = maps.Clone(cls.groupByAliases)
	return &c
}

func col(c *selectClassification, is func(aggSelectCol) bool) *aggSelectCol {
	i := slices.IndexFunc(c.aggCols, is)
	if i < 0 {
		panic("the classification has no such aggregate column")
	}
	return &c.aggCols[i]
}

func isHidden(ac aggSelectCol) bool  { return !ac.visible }
func isMax(ac aggSelectCol) bool     { return ac.aggFunc == "MAX" }
func isWrapped(ac aggSelectCol) bool { return ac.visible && ac.outExpr != nil }
func isGroup(ac aggSelectCol) bool   { return ac.groupCol != "" }

// The oracle is no vacuous comparison: a list classified with another item, aggregate
// column, slot, name, alias, ordinal, qualifier or error than the old one is reported.
func TestListOracleSeesADisagreement(t *testing.T) {
	t.Parallel()
	type mutation = func(c *selectClassification)
	cases := []struct {
		name, sql string
		mutations map[string]mutation
	}{
		{"items", "SELECT f AS oracle_a, g + 1 FROM w", map[string]mutation{
			"an alias":         func(c *selectClassification) { c.projItems[0].alias = "x" },
			"no expression":    func(c *selectClassification) { c.projItems[1].expr = nil },
			"another name":     func(c *selectClassification) { c.projItems[0].col.name = "G" },
			"another ordinal":  func(c *selectClassification) { c.projItems[1].col.selectOrdinal++ },
			"another segments": func(c *selectClassification) { c.projItems[0].col.segs = []string{"W", "F"} },
			"a dropped item":   func(c *selectClassification) { c.projItems = c.projItems[:1] },
			"another kind":     func(c *selectClassification) { c.projItems[0].kind = projItemStar },
			"a slot name":      func(c *selectClassification) { c.selectSlots[0].name = "G" },
			"a slot alias":     func(c *selectClassification) { c.selectSlots[1].alias = "y" },
			"a slot source":    func(c *selectClassification) { c.selectSlots[1].source = c.selectSlots[0].source },
		}},
		{"aggregates", "SELECT f, COALESCE(SUM(g), 0) AS oracle_b, MAX(f) FROM w GROUP BY f", map[string]mutation{
			"another order":     func(c *selectClassification) { c.aggCols[0], c.aggCols[1] = c.aggCols[1], c.aggCols[0] },
			"a visible hidden":  func(c *selectClassification) { col(c, isHidden).visible = true },
			"another name":      func(c *selectClassification) { col(c, isMax).outName = "other" },
			"no expression":     func(c *selectClassification) { col(c, isWrapped).outExpr = nil },
			"another group col": func(c *selectClassification) { col(c, isGroup).groupCol = "G" },
			"not aliased":       func(c *selectClassification) { col(c, isWrapped).outputAliased = false },
			"no call":           func(c *selectClassification) { col(c, isMax).aggCall = nil },
			"another operand":   func(c *selectClassification) { col(c, isMax).aggArg = "G" },
			"other segments":    func(c *selectClassification) { col(c, isMax).aggArgSegs = []string{"G"} },
			"a dropped column":  func(c *selectClassification) { c.aggCols = c.aggCols[1:] },
			"a distinct":        func(c *selectClassification) { col(c, isMax).aggDistinct = true },
		}},
		{"group keys", "SELECT f + 1 AS oracle_g, COUNT(*) FROM w GROUP BY f + 1 AS k, g", map[string]mutation{
			"another display":   func(c *selectClassification) { c.groupBy[0].display = "x" },
			"no expression":     func(c *selectClassification) { c.groupBy[0].expr = nil },
			"another bare":      func(c *selectClassification) { c.groupBy[1].bare = "F" },
			"another segments":  func(c *selectClassification) { c.groupBy[1].segs = []string{"W", "G"} },
			"another qualifier": func(c *selectClassification) { c.groupBy[1].qualifier = "W" },
			"a qualified key":   func(c *selectClassification) { c.groupBy[1].qualified = true },
			"a dropped key":     func(c *selectClassification) { c.groupBy = c.groupBy[:1] },
			"another order":     func(c *selectClassification) { c.groupBy[0], c.groupBy[1] = c.groupBy[1], c.groupBy[0] },
			"another alias":     func(c *selectClassification) { c.groupByAliases["K"] = 1 },
			"no aliases":        func(c *selectClassification) { c.groupByAliases = nil },
		}},
		{"a GROUP BY position", "SELECT f AS oracle_p, g FROM w GROUP BY 1, 2", map[string]mutation{
			"no element":     func(c *selectClassification) { c.groupBy[0].element = nil },
			"another source": func(c *selectClassification) { c.groupBy[0].element = c.groupBy[1].element },
			"another name":   func(c *selectClassification) { c.groupBy[1].display = "F" },
		}},
		{"sort keys", "SELECT f AS oracle_o, COUNT(*) FROM w GROUP BY f ORDER BY 1 DESC NULLS LAST, f + 1, SUM(g) * 2", map[string]mutation{
			"another name":        func(c *selectClassification) { c.orderBy[0].colName = "x" },
			"another position":    func(c *selectClassification) { c.orderBy[0].pos = 2 },
			"ascending":           func(c *selectClassification) { c.orderBy[0].ascending = true },
			"another nulls":       func(c *selectClassification) { c.orderBy[0].nullsFirst = nil },
			"no raw":              func(c *selectClassification) { c.orderBy[1].rawExpr = nil },
			"another raw":         func(c *selectClassification) { c.orderBy[1].rawExpr = c.orderBy[0].rawExpr },
			"a bare ref":          func(c *selectClassification) { c.orderBy[1].bareRef = true },
			"another bare":        func(c *selectClassification) { c.orderBy[0].bare = "F" },
			"a wrapper":           func(c *selectClassification) { c.orderBy[2].expr = c.orderBy[1].expr },
			"a name":              func(c *selectClassification) { c.orderBy[2].colName = "F" },
			"a dropped key":       func(c *selectClassification) { c.orderBy = c.orderBy[:2] },
			"a harvested wrapper": func(c *selectClassification) { c.aggCols = c.aggCols[:len(c.aggCols)-1] },
			"a harvested aggregate": func(c *selectClassification) {
				col(c, func(ac aggSelectCol) bool { return ac.aggFunc == "SUM" }).visible = true
			},
		}},
		{"having", "SELECT COUNT(*) AS oracle_h FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY MAX(g) > 1", map[string]mutation{
			"no having":        func(c *selectClassification) { c.havingExpr = nil },
			"another having":   func(c *selectClassification) { c.havingExpr = c.qualifyAfterAggregate },
			"no qualify":       func(c *selectClassification) { c.qualifyAfterAggregate = nil },
			"a qualify":        func(c *selectClassification) { c.qualifyExpr = c.havingExpr },
			"a having qualify": func(c *selectClassification) { c.havingIsQualify = true },
			"no harvest":       func(c *selectClassification) { c.aggCols = c.aggCols[:len(c.aggCols)-1] },
		}},
		{"qualify", "SELECT COUNT(*) AS oracle_u FROM w GROUP BY f QUALIFY SUM(g) > 1", map[string]mutation{
			"not a having qualify": func(c *selectClassification) { c.havingIsQualify = false },
			"no having":            func(c *selectClassification) { c.havingExpr = nil },
		}},
		{"count star", "SELECT COUNT(*) AS oracle_c FROM w", map[string]mutation{
			"not a count star": func(c *selectClassification) { c.countStar = false },
			"another alias":    func(c *selectClassification) { c.countStarAlias = "X" },
			"an aggregate":     func(c *selectClassification) { c.aggCols = append(c.aggCols, aggSelectCol{outName: "x"}) },
		}},
		{"a qualified star", "SELECT w.* FROM w WHERE s = 'oracle_d'", map[string]mutation{
			"another qualifier": func(c *selectClassification) { c.projQualifier = "H" },
			"no qualifier":      func(c *selectClassification) { c.projQualifier = "" },
		}},
		{"array_agg", "SELECT ARRAY_AGG(f ORDER BY g) AS oracle_e FROM w", map[string]mutation{
			"another limit":    func(c *selectClassification) { c.aggCols[0].aggLimit++ },
			"ignore nulls":     func(c *selectClassification) { c.aggCols[0].aggIgnoreNulls = true },
			"no order by":      func(c *selectClassification) { c.aggCols[0].aggOrderBy = nil },
			"another operand":  func(c *selectClassification) { c.aggCols[0].aggArg = "G" },
			"another function": func(c *selectClassification) { c.aggCols[0].aggFunc = "SUM" },
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := tappedList(t, tc.sql)
			if d := listDiffers(run.got, run.gotErr, run.want, run.wantErr); d != "" {
				t.Fatalf("the old classification was reported as a disagreement: %s", d)
			}
			for name, mutate := range tc.mutations {
				c := cloneClassification(run.got)
				mutate(c)
				if listDiffers(c, nil, run.want, nil) == "" {
					t.Errorf("a classification with %s was not reported", name)
				}
			}
			if listDiffers(run.got, fmt.Errorf("failed"), run.want, nil) == "" {
				t.Error("a classification that failed was not reported")
			}
		})
	}
}

// Two classifications that fail with the same error agree; with another code or message,
// or one of them with none, they do not.
func TestListOracleComparesErrors(t *testing.T) {
	t.Parallel()
	plan := func(sql string) error {
		_, err := PlanPhysicalForTestWithArgs(sql, rewriteDDL, nil, nil, nil, nil)
		return err
	}
	nested, other := plan("SELECT SUM(COUNT(*)) FROM w"), plan("SELECT nope FROM w")
	if nested == nil || other == nil {
		t.Fatalf("the statements planned: %v, %v", nested, other)
	}
	if d := listDiffers(nil, nested, nil, nested); d != "" {
		t.Errorf("the same error was reported: %s", d)
	}
	if listDiffers(nil, nested, nil, other) == "" {
		t.Error("two different errors were not reported")
	}
	if listDiffers(nil, nested, &selectClassification{}, nil) == "" {
		t.Error("an error against none was not reported")
	}
}

// The kinds of list the oracle counts are the ones it says: each shape is found in a list
// of the shape, and in none of another.
func TestListShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ sql, shape string }{
		{"SELECT f AS oracle_s1, g + 1 FROM w", "a computed item"},
		{"SELECT f, SUM(g) + 1 AS oracle_s2 FROM w GROUP BY f", "a wrapped aggregate"},
		{"SELECT f, COUNT(*) AS oracle_s3 FROM w GROUP BY f", "a group column"},
		{"SELECT COUNT(DISTINCT f) AS oracle_s4 FROM w", "a DISTINCT aggregate"},
		{"SELECT w.*, f AS oracle_s5 FROM w", "an expanded star slot"},
		{"SELECT f + 1 AS oracle_s6 FROM w GROUP BY f + 1 AS k", "a group by alias"},
		{"SELECT f AS oracle_s7 FROM w GROUP BY 1", "a group by position"},
		{"SELECT f + 1 AS oracle_s8, COUNT(*) FROM w GROUP BY f + 1", "a group by expression"},
		{"SELECT f AS oracle_s9 FROM w ORDER BY 1 DESC NULLS FIRST", "an order by position"},
		{"SELECT f AS oracle_s10 FROM w ORDER BY f + 1", "an order by expression"},
		{"SELECT f AS oracle_s11 FROM w GROUP BY f ORDER BY SUM(g) * 2", "an order by wrapper"},
		{"SELECT f AS oracle_s12 FROM w GROUP BY f QUALIFY SUM(g) > 1", "a having qualify"},
		{"SELECT f AS oracle_s13 FROM w GROUP BY f HAVING SUM(g) > 1 QUALIFY MAX(g) > 1", "a having and qualify"},
		{"SELECT f AS oracle_s14 FROM w ORDER BY f DESC NULLS LAST", "a NULLS order by"},
	} {
		run := tappedList(t, tc.sql)
		if !listShapes(run.want, run.wantErr)[tc.shape] {
			t.Errorf("%s: the shape %q was not found", tc.sql, tc.shape)
		}
		if listShapes(&selectClassification{}, nil)[tc.shape] {
			t.Errorf("an empty classification has the shape %q", tc.shape)
		}
	}
}

// Observe the decoy last so a substring tap deterministically returns it.
func TestListOracleTapSelectsExactBlock(t *testing.T) {
	t.Parallel()
	const positions = "SELECT f AS oracle_p, g FROM w GROUP BY 1, 2"
	const computed = "SELECT f AS oracle_s1, g + 1 FROM w"
	for _, tc := range []struct{ name, target, decoy, shape string }{
		{"same alias", positions, "SELECT f + 1 AS oracle_p, g FROM w ORDER BY 2", "a group by position"},
		{"alias prefix", computed, "SELECT f AS oracle_s10 FROM w ORDER BY f + 1", "a computed item"},
		{"SQL prefix", computed, computed + " ORDER BY f", "a computed item"},
		{"same block text and span, different source", positions, positions + " -- é", "a group by position"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := &listOracle{shapes: map[string]int{}}
			key := oracleFixtureKey(t, tc.target)
			if err := o.taps.register(key); err != nil {
				t.Fatal(err)
			}
			classify := func(sql string) *antlrgen.SimpleTableContext {
				t.Helper()
				block := onlyOracleBlock(t, sql)
				if cls, err := o.observe(block, nil, func(expand starExpander) (*selectClassification, error) {
					return classifyBlock(block, expand)
				}); cls == nil || err != nil {
					t.Fatalf("%q failed to classify: %v", sql, err)
				}
				return block
			}
			target := classify(tc.target)
			classify(tc.decoy)
			if o.blocks != 2 || o.unlocated != 0 || len(o.mismatches) != 0 {
				t.Fatalf("expected two agreeing classifications, got %d blocks, %d unlocated, %v mismatches", o.blocks, o.unlocated, o.mismatches)
			}
			got, err := o.taps.take(key)
			if err != nil {
				t.Fatal(err)
			}
			if got.simpleTable != target {
				t.Errorf("tap captured %q instead of %q", canonicalTextOf(got.simpleTable), tc.target)
			}
			if err := got.sampleError(); err != nil {
				t.Fatal(err)
			}
			if !listShapes(got.got, got.gotErr)[tc.shape] {
				t.Errorf("tap is missing the target's %q shape", tc.shape)
			}
		})
	}
}

func TestOracleBlockTapRequiresOneObservationOfTheExactSpan(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f FROM w UNION ALL SELECT f FROM w"
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	blocks := simpleTablesOf(root)
	if len(blocks) != 2 || canonicalTextOf(blocks[0]) != canonicalTextOf(blocks[1]) {
		t.Fatalf("want two blocks with identical text, got %d blocks", len(blocks))
	}
	key, ok := oracleKeyOfBlock(blocks[0])
	if !ok || key.sql != sql {
		t.Fatal("first block has no exact source")
	}
	var taps oracleBlockTaps[int]
	if err := taps.register(key); err != nil {
		t.Fatal(err)
	}
	if err := taps.register(key); err == nil {
		t.Error("duplicate registration was accepted")
	}
	if taps.match(blocks[1]) != nil {
		t.Error("matched the wrong block of the same statement")
	}
	if _, err := taps.take(key); err == nil {
		t.Error("a tap with no observations was accepted")
	}
	if err := taps.register(key); err != nil {
		t.Fatal(err)
	}
	tap := taps.match(blocks[0])
	if tap == nil {
		t.Fatal("did not match the registered block")
	}
	tap.hits = 2
	if _, err := taps.take(key); err == nil {
		t.Error("a tap with two observations was accepted")
	}
}

func TestListOracleTapRejectsFailedSamples(t *testing.T) {
	t.Parallel()
	cls := &selectClassification{}
	fault := fmt.Errorf("classification failed")
	for _, tc := range []struct {
		name string
		run  listRun
	}{
		{"absent actual", listRun{want: cls}},
		{"absent legacy", listRun{got: cls}},
		{"actual error", listRun{got: cls, want: cls, gotErr: fault}},
		{"legacy error", listRun{got: cls, want: cls, wantErr: fault}},
	} {
		if err := tc.run.sampleError(); err == nil {
			t.Errorf("sample with %s was accepted", tc.name)
		}
	}
}

// The classification is the only reader of the observer: the oracle is the tests', so it
// is never stored, swapped or read anywhere else.
func TestOnlyTheClassificationReadsTheListObserver(t *testing.T) {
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
		found, err := scanUsesOf("listObserver", e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		uses = append(uses, found...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	want := []observerUse{
		{"select_classify.go", "<package>", "decl"},
		{"select_classify.go", "classifySelectElements", "Load"},
	}
	if !slices.Equal(sortedUses(uses), sortedUses(want)) {
		t.Errorf("production source uses listObserver as %v, want only %v", uses, want)
	}
}
