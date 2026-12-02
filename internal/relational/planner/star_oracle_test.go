package planner

import (
	"flag"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	api "fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// A block's stars were expanded after the block was built, and the block was then
// built again over the expanded list: legacyExpandStarsAndRebuild is that path, kept
// as an oracle. The expansion is now made before the block is built, and the block is
// built once; the oracle is told of every block that writes a star, whether the
// expansion changed it, refused it or left it as it was (a block's aggregates do not
// exempt it, nor does the gate that admits it to the expansion: the population is
// what the select list was written as), in every test of this package, expands the very
// same block as it was and rebuilds it, and requires that
//
//   - a refusal is the same refusal (SQLSTATE and message);
//   - a block the expansion left as it was is one the legacy path leaves too;
//   - the select list, its output slots and the sole qualifier are the same field by
//     field, down to each bound attribute;
//   - the operator the block was built to is the rebuilt one, node by node and field
//     by field, and renders alike.
//
// The oracle is deleted when the planner's lists come from the AST (P3F.6-7).

// legacyNormalizeSoleQualifiedStar routes SELECT alias.* through the same expansion
// as a mixed projection. Both forms must use the visible source's carried row,
// including derived/CTE outputs, rather than interpreting its alias as a table.
func legacyNormalizeSoleQualifiedStar(sq *selectQuery) {
	sq.projItems = []projItem{starItem(projCol{name: "*", bare: "*"}, sq.projQualifier)}
	sq.projQualifier = ""
}

// legacyExpandProjectionStars replaces typed star projection slots (* or a.*)
// with explicit column names from the matching source table. Modifies
// sq.projItems in place.
//
// A `<qualifier>.*` over a lateral array unnest alias (`SELECT V.* FROM t,
// t.arr AS V`) is expanded to the unnest's element column(s) (and the ordinal
// under WITH ORDINALITY) via the SHARED unnest virtual source — NOT only real
// record types. Without this the star qualifier resolves to nothing and the
// query degrades to an UNQUALIFIED star → returns the ENTIRE FlatMap row (outer
// columns included) instead of just the unnest source's columns (silent-wrong).
// RFC-142.
func legacyExpandProjectionStars(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	if sq == nil || !hasProjectionStar(sq) {
		return nil
	}
	resolver, err := buildSelectScopeChecked(sq, md, templateName, cteScopes)
	if err != nil {
		return err
	}
	// A successful empty expansion is an explicit zero-column projection,
	// not the nil marker that elides SELECT *.
	newItems := make([]projItem, 0, len(sq.projItems))
	for _, item := range sq.projItems {
		if !item.isStar() {
			newItems = append(newItems, item)
			continue
		}
		columns, err := starColumnsFromScopeChecked(resolver, item.starQualifier)
		if err != nil {
			return err
		}
		for _, column := range columns {
			newItems = append(newItems, columnItem(column, column.bare))
		}
	}
	// Keep the output-slot contract in lockstep with the projection expansion.
	// Parse-only shells retained star placeholders before the exact scope existed.
	var slots []selectOutputSlot
	for _, slot := range sq.selectSlots {
		qualifier, star := "", false
		switch element := slot.element.(type) {
		case *antlrgen.SelectStarElementContext:
			star = true
		case *antlrgen.SelectQualifierStarElementContext:
			qualifier, star = functions.NormalizeIdentifier(element.Uid().GetText()), true
		}
		if !star {
			slots = append(slots, slot)
			continue
		}
		columns, err := starColumnsFromScopeChecked(resolver, qualifier)
		if err != nil {
			return err
		}
		for _, column := range columns {
			slots = append(slots, selectOutputSlot{column: &column, name: column.name, alias: column.bare})
		}
	}
	sq.selectSlots = slots
	sq.projItems = newItems
	return nil
}

// legacyExpandBareStarFromScope publishes the visible SQL attributes when they differ
// from the physical row. Projection elision requires the same names and ordinal
// mapping, not merely a SELECT *: a CTE can expose K,K over physical K,K_2.
func legacyExpandBareStarFromScope(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) (bool, error) {
	if sq == nil || md == nil || sq.projItems != nil || sq.projQualifier != "" || sq.countStar || len(sq.aggCols) > 0 {
		return false, nil
	}
	resolver, err := buildSelectScopeChecked(sq, md, templateName, cteScopes)
	if err != nil {
		return false, err
	}
	needsProjection := false
	for _, source := range resolver.Scope().Sources() {
		needed, err := starSourceNeedsProjection(source)
		if err != nil {
			return false, err
		}
		needsProjection = needsProjection || needed
	}
	if !needsProjection {
		return false, nil
	}
	columns, err := starColumnsFromScopeChecked(resolver, "")
	if err != nil {
		return false, err
	}
	sq.projItems = columnItems(columns, func(c projCol) string { return c.bare })
	return true, nil
}

// legacyExpandStarsAndRebuild is expandStarsAndRebuild as it was: it expands the
// stars of sq and, when any expanded, builds the block again over the result.
func legacyExpandStarsAndRebuild(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) (op logical.LogicalOperator, rebuilt bool, err error) {
	needRebuild := false
	if sq.projQualifier != "" && sq.projItems == nil {
		legacyNormalizeSoleQualifiedStar(sq)
		needRebuild = true
	}
	if expanded, err := legacyExpandBareStarFromScope(sq, md, templateName, cteScopes); err != nil {
		return nil, false, err
	} else if expanded {
		needRebuild = true
	}
	if hasProjectionStar(sq) {
		if err := legacyExpandProjectionStars(sq, md, templateName, cteScopes); err != nil {
			return nil, false, err
		}
		needRebuild = true
	}
	if !needRebuild {
		return nil, false, nil
	}
	sq.resolvesToTable = newUnnestTableResolver(md, templateName)
	return buildLogicalPlanForSelect(sq), true, nil
}

// treeDiff is one place two values differ: the path to it and what each side holds.
type treeDiff struct{ path, a, b string }

// differences are the places a and b differ, field by field. A pointer that is the
// same pointer is the same; pointers to different values are the same when what they
// point to is. The parse tree's nodes are shared by both sides, so they are never
// walked.
func differences(a, b reflect.Value) []treeDiff {
	var out []treeDiff
	differsAt(a, b, "", map[[2]uintptr]bool{}, &out)
	return out
}

// differsFrom is "" when a and b are the same value, and the first place they differ otherwise.
func differsFrom(a, b reflect.Value) string {
	if d := differences(a, b); len(d) > 0 {
		return fmt.Sprintf("%s: %s against %s", d[0].path, d[0].a, d[0].b)
	}
	return ""
}

func differsAt(a, b reflect.Value, path string, seen map[[2]uintptr]bool, out *[]treeDiff) {
	add := func(x, y any) { *out = append(*out, treeDiff{path, fmt.Sprint(x), fmt.Sprint(y)}) }
	if a.IsValid() != b.IsValid() {
		add(a.IsValid(), b.IsValid())
		return
	}
	if !a.IsValid() {
		return
	}
	if a.Type() != b.Type() {
		add(a.Type(), b.Type())
		return
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				add("nil: "+fmt.Sprint(a.IsNil()), "nil: "+fmt.Sprint(b.IsNil()))
			}
			return
		}
		if a.Kind() == reflect.Pointer {
			if a.Pointer() == b.Pointer() {
				return
			}
			key := [2]uintptr{a.Pointer(), b.Pointer()}
			if seen[key] {
				return
			}
			seen[key] = true
		}
		differsAt(a.Elem(), b.Elem(), path, seen, out)
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			differsAt(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name, seen, out)
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() || (a.Kind() == reflect.Slice && a.IsNil() != b.IsNil()) {
			add(fmt.Sprintf("%d entries", a.Len()), fmt.Sprintf("%d entries", b.Len()))
			return
		}
		for i := 0; i < a.Len(); i++ {
			differsAt(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i), seen, out)
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			add(fmt.Sprintf("%d entries", a.Len()), fmt.Sprintf("%d entries", b.Len()))
			return
		}
		for it := a.MapRange(); it.Next(); {
			other := b.MapIndex(it.Key())
			if !other.IsValid() {
				add(fmt.Sprintf("[%v] present", it.Key()), "absent")
				continue
			}
			differsAt(it.Value(), other, fmt.Sprintf("%s[%v]", path, it.Key()), seen, out)
		}
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		if a.IsNil() != b.IsNil() {
			add(a.IsNil(), b.IsNil())
		}
	case reflect.Bool:
		if a.Bool() != b.Bool() {
			add(a.Bool(), b.Bool())
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if a.Int() != b.Int() {
			add(a.Int(), b.Int())
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if a.Uint() != b.Uint() {
			add(a.Uint(), b.Uint())
		}
	case reflect.Float32, reflect.Float64:
		if a.Float() != b.Float() {
			add(a.Float(), b.Float())
		}
	case reflect.String:
		if a.String() != b.String() {
			add(fmt.Sprintf("%q", a.String()), fmt.Sprintf("%q", b.String()))
		}
	}
}

// legacyListDiffers is "" when the star-expanded fields of two classifications are the
// same: the select list, its output slots and the sole qualifier.
func legacyListDiffers(want, got *selectClassification) string {
	if want.projQualifier != got.projQualifier {
		return fmt.Sprintf("sole qualifier %q against %q", want.projQualifier, got.projQualifier)
	}
	if (want.projItems == nil) != (got.projItems == nil) || len(want.projItems) != len(got.projItems) {
		return fmt.Sprintf("select list of %d items (nil %v) against %d (nil %v)", len(want.projItems), want.projItems == nil, len(got.projItems), got.projItems == nil)
	}
	for i := range want.projItems {
		if d := sameProjItem(want.projItems[i], got.projItems[i]); d != "" {
			return fmt.Sprintf("select list item %d: %s", i, d)
		}
	}
	if len(want.selectSlots) != len(got.selectSlots) {
		return fmt.Sprintf("%d output slots against %d", len(want.selectSlots), len(got.selectSlots))
	}
	for i, w := range want.selectSlots {
		g := got.selectSlots[i]
		if w.name != g.name || w.alias != g.alias || w.element != g.element || w.source != g.source || (w.column == nil) != (g.column == nil) {
			return fmt.Sprintf("output slot %d: %+v against %+v", i, w, g)
		}
		if w.column != nil {
			if d := sameProjCol(*w.column, *g.column); d != "" {
				return fmt.Sprintf("output slot %d: %s", i, d)
			}
		}
	}
	return ""
}

func sameProjItem(w, g projItem) string {
	if w.kind != g.kind || w.alias != g.alias || w.expr != g.expr || w.starQualifier != g.starQualifier {
		return fmt.Sprintf("%+v against %+v", w, g)
	}
	return sameProjCol(w.col, g.col)
}

func sameProjCol(w, g projCol) string {
	wb, gb := w.bound, g.bound
	w.bound, g.bound = nil, nil
	if d := differsFrom(reflect.ValueOf(w), reflect.ValueOf(g)); d != "" {
		return d
	}
	if (wb == nil) != (gb == nil) {
		return "a bound attribute on one side only"
	}
	if wb != nil && !values.ValuesStructurallyEqual(wb, gb) && !values.SemanticEqualsUnderAliasMap(wb, gb, values.EmptyAliasMap()) {
		return fmt.Sprintf("bound attribute %v against %v", wb, gb)
	}
	return ""
}

func (o *starOracle) noteAllowed(kind string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.allowed[kind]++
}

// visitorBuildDifference is the kind of a place where the operator the visitor built
// over the expanded list differs from the one the text builder made of the same list
// (the old rebuild), "" when it is none of the two the visitor's own build has always
// had and the rebuild lacked:
//
//   - a source the build resolved: the rebuilt FROM held a scan that was never
//     resolved, a CTE whose producer was never prepared;
//   - a derived table's or CTE's qualifier stripped off the names a projection or a
//     sort key carries (the shell the visitor builds over a derived source strips it), and
//     the segment triple that no longer spells the stripped name unclaimed.
func visitorBuildDifference(d treeDiff) string {
	switch {
	case strings.HasSuffix(d.path, ".CTEProducer.prepared") && d.a == "false" && d.b == "true":
		return "a prepared CTE producer"
	case strings.Contains(d.path, ".CTEProducer.defining.") && d.a == "nil: true" && d.b == "nil: false":
		return "a prepared CTE producer"
	case strings.HasSuffix(d.path, ".Source.resolved") && d.a == "false" && d.b == "true":
		return "a resolved scan source"
	case strings.HasSuffix(d.path, ".Source.producer") && d.a == "nil: true" && d.b == "nil: false":
		return "a scan source's producer"
	case strippedNamePath.MatchString(d.path):
		legacy, err1 := strconv.Unquote(d.a)
		built, err2 := strconv.Unquote(d.b)
		if err1 == nil && err2 == nil && strings.HasSuffix(legacy, "."+built) {
			return "a stripped derived qualifier"
		}
	case unclaimedQualifierPath.MatchString(d.path):
		if d.a == "true" && d.b == "false" {
			return "a stripped derived qualifier"
		}
		legacy, err1 := strconv.Unquote(d.a)
		if err1 == nil && legacy != "" && d.b == `""` {
			return "a stripped derived qualifier"
		}
	}
	return ""
}

var (
	strippedNamePath       = regexp.MustCompile(`\.(Projections\[\d+\]|Keys\[\d+\]\.Expr)$`)
	unclaimedQualifierPath = regexp.MustCompile(`\.(ProjectionRefs|Keys)\[\d+\]\.Qualif(ied|ier)$`)
)

// starOracle records what the expansions of the test binary ended in, and where the
// oracle and the expansion parted.
type starOracle struct {
	mu         sync.Mutex
	calls      int
	refused    int
	shapes     map[string]int
	allowed    map[string]int
	mismatches []string
}

var starJudge = &starOracle{shapes: map[string]int{}, allowed: map[string]int{}}

func installStarOracle() {
	obs := starJudge.observe
	starObserver.Store(&obs)
}

// check is "" when the legacy path does what the expansion did, and what differs otherwise.
func (o *starOracle) check(x starExpansion) string {
	leg := *x.before
	op, rebuilt, err := legacyExpandStarsAndRebuild(&leg, x.md, x.templateName, x.cteScopes)
	wantCode, wantMessage := outcomeOf(err)
	gotCode, gotMessage := outcomeOf(x.err)
	if wantCode != gotCode || wantMessage != gotMessage {
		return fmt.Sprintf("legacy %s %q, expansion %s %q", wantCode, wantMessage, gotCode, gotMessage)
	}
	if err != nil {
		return ""
	}
	if rebuilt != x.changed {
		return fmt.Sprintf("legacy rebuilt %v, expansion changed %v", rebuilt, x.changed)
	}
	if d := legacyListDiffers(&leg.selectClassification, x.after); d != "" {
		return d
	}
	if !rebuilt {
		return "" // the block is the one the build made of it, and the legacy path kept it
	}
	if refusedAsUngrouped(x) {
		return "" // the grouping check refuses the block before its operator is used
	}
	if (op == nil) != (x.op == nil) {
		return fmt.Sprintf("the rebuilt operator is nil: %v, the built one: %v", op == nil, x.op == nil)
	}
	if op == nil {
		return ""
	}
	if legacyRebuildIsTheDefect(x) {
		o.noteAllowed("a legacy rebuild over the aggregate of HAVING or ORDER BY")
		return ""
	}
	var parts []string
	allowed := false
	for _, d := range differences(reflect.ValueOf(op), reflect.ValueOf(x.op)) {
		if kind := visitorBuildDifference(d); kind != "" {
			o.noteAllowed(kind)
			allowed = true
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s against %s", d.path, d.a, d.b))
	}
	if len(parts) > 0 {
		return "operator differs at " + strings.Join(parts, "; ")
	}
	// What is left to render is what the two have in common, so an explain that
	// differs where nothing else does is a field the walk does not reach.
	if want, got := op.Explain(""), x.op.Explain(""); want != got && !allowed {
		return fmt.Sprintf("explain differs:\nlegacy\n%s\nbuilt\n%s", want, got)
	}
	return ""
}

// ungroupedAggregateBlock is the block of x, as the expansion left it, when it is one
// group by its HAVING or ORDER BY aggregate (selectQuery.isUngroupedAggregate).
func ungroupedAggregateBlock(x starExpansion) (*selectQuery, bool) {
	if x.after == nil {
		return nil, false
	}
	sq := *x.before
	sq.selectClassification = *x.after
	return &sq, sq.isUngroupedAggregate()
}

// refusedAsUngrouped is whether a block that writes a star is one the grouping check
// refuses as one group (judgeGrouping over the block as the expansion left it): a column
// of the list, of HAVING or of ORDER BY that is not a value of the group, or a QUALIFY
// fault. The visitor and the text builder shape the operator of such a block alike only by
// accident, and it is never used; the list the expansion made of it, and its fault, are
// still compared. A block of the same population the check does not refuse
// (`EXISTS (SELECT o.* FROM w HAVING COUNT(*) > 1)`, whose star is a constant of the
// group) plans, and its operator is compared (legacyRebuildIsTheDefect).
func refusedAsUngrouped(x starExpansion) bool {
	sq, ok := ungroupedAggregateBlock(x)
	if !ok {
		return false
	}
	resolver := buildSelectScope(sq, x.md, x.templateName, x.cteScopes)
	return resolver != nil && judgeGrouping(sq, x.md, resolver) != nil
}

// legacyRebuildIsTheDefect is whether the legacy rebuild of the block, which is one group by
// its HAVING or ORDER BY aggregate and which the grouping check does not refuse, is not the
// operator to compare the built one with: the old deferred rebuild projected the list over
// the aggregate's row and answered XX000, the defect the visitor's build does not have. The
// built operator must hold the aggregate; what it plans is pinned by the corpus.
func legacyRebuildIsTheDefect(x starExpansion) bool {
	_, ok := ungroupedAggregateBlock(x)
	return ok && hasLogicalAggregate(x.op)
}

func hasLogicalAggregate(op logical.LogicalOperator) bool {
	if op == nil {
		return false
	}
	if _, ok := op.(*logical.LogicalAggregate); ok {
		return true
	}
	return slices.ContainsFunc(op.Children(), hasLogicalAggregate)
}

func (o *starOracle) observe(x starExpansion) {
	diff := o.check(x)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
	if x.err != nil {
		o.refused++
	}
	for name, present := range starShapes(x) {
		if present {
			o.shapes[name]++
		}
	}
	if diff != "" {
		o.mismatches = append(o.mismatches, fmt.Sprintf("%s: %s", describeStarBlock(x.before), diff))
	}
}

func starShapes(x starExpansion) map[string]bool {
	sq := x.before
	shapes := map[string]bool{
		"a sole bare star":      sq.projItems == nil && sq.projQualifier == "",
		"a sole qualified star": sq.projItems == nil && sq.projQualifier != "",
		"stars beside items":    hasStarItem(sq.projItems),
		// a star in a block with an aggregate and no GROUP BY (an aggregate of HAVING or
		// ORDER BY, or one in the list), which the expansion has to treat as it always did
		"a star beside an aggregate":                (sq.countStar || len(sq.aggCols) > 0) && len(sq.groupBy) == 0,
		"a sole qualified star beside an aggregate": sq.projItems == nil && sq.projQualifier != "" && (sq.countStar || len(sq.aggCols) > 0) && len(sq.groupBy) == 0,
		"a bare star beside an aggregate":           sq.projItems == nil && sq.projQualifier == "" && (sq.countStar || len(sq.aggCols) > 0) && len(sq.groupBy) == 0,
		"a block left as it was":                    !x.changed && x.err == nil,
		"a join":                                    len(sq.joins) > 0,
		"a derived table":                           sq.derivedQuery != nil,
		"a WHERE":                                   sq.whereExpr != nil,
		"an ORDER BY":                               len(sq.orderBy) > 0,
		"a LIMIT":                                   sq.limit >= 0 || sq.offset > 0,
		"DISTINCT":                                  sq.distinct,
		"an enclosing block":                        sq.enclosingScope != nil,
		"a refused star":                            x.err != nil,
		"a lateral source":                          false,
	}
	for _, j := range sq.joins {
		shapes["a lateral source"] = shapes["a lateral source"] || strings.Contains(j.tableName, ".") && j.derivedQuery == nil
	}
	return shapes
}

func describeStarBlock(sq *selectQuery) string {
	var items []string
	for _, it := range sq.projItems {
		switch {
		case it.isStar():
			items = append(items, it.starQualifier+".*")
		case it.expr != nil:
			items = append(items, it.expr.GetText())
		default:
			items = append(items, it.col.name)
		}
	}
	sole := ""
	if sq.projItems == nil {
		sole = sq.projQualifier + ".*"
	}
	return fmt.Sprintf("SELECT %s%s FROM %s (%d joins)", sole, strings.Join(items, ", "), sq.tableName, len(sq.joins))
}

// starOracleFloors are the populations the whole binary's run must reach: a count of
// zero would be an oracle that judged nothing.
var starOracleFloors = struct {
	calls   int
	refused int
	shapes  map[string]int
}{
	calls:   6300,
	refused: 480,
	shapes: map[string]int{
		"a sole bare star": 470, "a sole qualified star": 1100, "stars beside items": 75, "a join": 680, "a derived table": 340,
		"a WHERE": 430, "an ORDER BY": 240, "a LIMIT": 250, "DISTINCT": 225, "an enclosing block": 110, "a lateral source": 150,
		// the blocks the legacy path expanded and a gate that exempted aggregates skipped, the
		// blocks it left alone, and every block that was written with a star and ended unchanged
		"a star beside an aggregate": 450, "a sole qualified star beside an aggregate": 250, "a bare star beside an aggregate": 200,
		"a block left as it was": 2900,
	},
}

// starAllowedFloors are the visitor-build differences the whole binary's run must see:
// an allowance that no block uses is one that may be hiding nothing, or a rule that is dead.
// The counts move by a few between runs (a resolved scan source has been seen at 638-644),
// so each floor leaves a margin of about a tenth below what a run sees.
var starAllowedFloors = map[string]int{
	"a prepared CTE producer": 420, "a resolved scan source": 570, "a scan source's producer": 420, "a stripped derived qualifier": 1500,
}

// starAllowedExact are the allowances bounded from above as well as below: every block that
// uses one is a statement of the corpus, so a new block of the kind fails the oracle until it
// is pinned and counted here. The blocks with no GROUP BY whose HAVING or ORDER BY aggregate
// makes them one group, that the grouping check does not refuse (an outer-only star in
// EXISTS), have the old defect for a legacy rebuild; the allowance passes any such block
// whose operator holds the aggregate, so its count is exact.
var starAllowedExact = map[string]int{
	"a legacy rebuild over the aggregate of HAVING or ORDER BY": 2,
}

// assertStarOracle reports where the oracle and the expansion parted, and, when the
// whole suite ran, whether the oracle judged every kind of block.
func assertStarOracle(w io.Writer) bool {
	starJudge.mu.Lock()
	defer starJudge.mu.Unlock()
	failed := false
	shown := map[string]bool{}
	for _, m := range starJudge.mismatches {
		_, diff, _ := strings.Cut(m, ": ")
		if len(shown) >= 10 || shown[diff] {
			continue
		}
		shown[diff] = true
		fmt.Fprintf(w, "star oracle: %s\n", m)
	}
	failed = len(starJudge.mismatches) > 0
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "star oracle: population floors NOT checked (-test.run=%q narrowed the corpus); %d blocks, %d mismatches\n",
			f.Value.String(), starJudge.calls, len(starJudge.mismatches))
		return failed
	}
	fl := starOracleFloors
	if starJudge.calls < fl.calls {
		fmt.Fprintf(w, "star oracle: %d blocks, want at least %d\n", starJudge.calls, fl.calls)
		failed = true
	}
	if starJudge.refused < fl.refused {
		fmt.Fprintf(w, "star oracle: %d refused stars, want at least %d\n", starJudge.refused, fl.refused)
		failed = true
	}
	for shape, want := range fl.shapes {
		if got := starJudge.shapes[shape]; got < want {
			fmt.Fprintf(w, "star oracle: %d blocks with %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
	for kind, want := range starAllowedFloors {
		if got := starJudge.allowed[kind]; got < want {
			fmt.Fprintf(w, "star oracle: %d differences of the kind %q, want at least %d\n", got, kind, want)
			failed = true
		}
	}
	for kind, want := range starAllowedExact {
		if got := starJudge.allowed[kind]; got != want {
			fmt.Fprintf(w, "star oracle: %d differences of the kind %q, want exactly %d (pin a new block of the kind and count it)\n", got, kind, want)
			failed = true
		}
	}
	fmt.Fprintf(w, "star oracle: %d blocks, %d refused, shapes %v, differences of the visitor's build %v, %d mismatches\n", starJudge.calls, starJudge.refused, starJudge.shapes, starJudge.allowed, len(starJudge.mismatches))
	return failed
}

// The oracle is no vacuous comparison: an expansion that ends otherwise than the legacy
// path, or builds another operator, or leaves another list, is reported.
func TestStarOracleSeesADisagreement(t *testing.T) {
	t.Parallel()
	md, err := harnessMetaData(rewriteDDL)
	if err != nil {
		t.Fatal(err)
	}
	_, sq := classifiedBlock(t, "SELECT w.* FROM w")
	sq.resolvesToTable = newUnnestTableResolver(md, defaultEmbeddedTemplate)
	before := *sq
	if pass := expandStars(sq, md, defaultEmbeddedTemplate, nil); !pass.changed || pass.err != nil {
		t.Fatalf("the star was not expanded: %+v", pass)
	}
	sample := &starExpansion{before: &before, after: &sq.selectClassification, changed: true, op: buildLogicalPlanForSelect(sq), md: md, templateName: defaultEmbeddedTemplate}
	if diff := starJudge.check(*sample); diff != "" {
		t.Fatalf("the legacy path was reported as a disagreement: %s", diff)
	}
	mutations := map[string]func(x starExpansion) starExpansion{
		"another error": func(x starExpansion) starExpansion {
			x.err = api.NewError(api.ErrCodeUndefinedColumn, "Attempting to query non existing column G")
			return x
		},
		"no expansion": func(x starExpansion) starExpansion { x.changed = false; return x },
		"another operator": func(x starExpansion) starExpansion {
			x.op = logical.NewLimit(x.op, 1, 0)
			return x
		},
		"no operator": func(x starExpansion) starExpansion { x.op = nil; return x },
		"a column left out": func(x starExpansion) starExpansion {
			after := x.after.clone()
			after.projItems = after.projItems[1:]
			x.after = after
			return x
		},
		"another alias": func(x starExpansion) starExpansion {
			after := x.after.clone()
			after.projItems[0].alias = "OTHER"
			x.after = after
			return x
		},
		"another qualifier": func(x starExpansion) starExpansion {
			after := x.after.clone()
			after.projQualifier = "W"
			x.after = after
			return x
		},
		"another slot": func(x starExpansion) starExpansion {
			after := x.after.clone()
			after.selectSlots = after.selectSlots[1:]
			x.after = after
			return x
		},
	}
	for name, mutate := range mutations {
		if starJudge.check(mutate(*sample)) == "" {
			t.Errorf("an expansion with %s was not reported", name)
		}
	}
}

// The oracle's population is the blocks that write a star, not the blocks the gate
// admits. A sole qualified star beside an aggregate of HAVING or ORDER BY (no GROUP BY)
// was once left unexpanded by a gate that took any aggregate for a reason to skip the
// block; the legacy path expanded it, and an oracle that heard only of the admitted
// blocks never saw the two part. Such a block is reported, the gate admits it now, and
// a bare star beside the same aggregates, which the legacy path leaves as it is, is
// heard of, and agreed with.
func TestStarOracleSeesABlockTheGateSkips(t *testing.T) {
	t.Parallel()
	md, err := harnessMetaData(rewriteDDL)
	if err != nil {
		t.Fatal(err)
	}
	expansionOf := func(sq *selectQuery, pass starPass) starExpansion {
		return starExpansion{before: pass.before, after: &sq.selectClassification, changed: pass.changed, err: pass.err, op: buildLogicalPlanForSelect(sq), md: md, templateName: defaultEmbeddedTemplate}
	}
	for _, sql := range []string{
		"SELECT w.* FROM w HAVING COUNT(*) > 1",
		"SELECT w.* FROM w ORDER BY COUNT(*)",
		"SELECT w.* FROM w HAVING SUM(f) > 1 ORDER BY MAX(f)",
	} {
		_, sq := classifiedBlock(t, sql)
		sq.resolvesToTable = newUnnestTableResolver(md, defaultEmbeddedTemplate)
		if !(sq.countStar || len(sq.aggCols) > 0) {
			t.Fatalf("%s: the block holds no aggregate, so it is not the block this test is about", sql)
		}
		before := *sq
		// The block as a gate that exempts it would pass it on: not expanded.
		skipped := starExpansion{before: &before, after: &sq.selectClassification, op: buildLogicalPlanForSelect(sq), md: md, templateName: defaultEmbeddedTemplate}
		if starJudge.check(skipped) == "" {
			t.Errorf("%s: a block the legacy path expanded and the expansion skipped was not reported", sql)
		}
		pass := expandStars(sq, md, defaultEmbeddedTemplate, nil)
		if pass.before == nil || !pass.changed || pass.err != nil {
			t.Fatalf("%s: the sole qualified star beside an aggregate was not expanded: %+v", sql, pass)
		}
		if diff := starJudge.check(expansionOf(sq, pass)); diff != "" {
			t.Errorf("%s: the expansion parts from the legacy path: %s", sql, diff)
		}
	}
	for _, sql := range []string{
		"SELECT * FROM w HAVING COUNT(*) > 1",
		"SELECT * FROM w ORDER BY COUNT(*)",
	} {
		_, sq := classifiedBlock(t, sql)
		sq.resolvesToTable = newUnnestTableResolver(md, defaultEmbeddedTemplate)
		pass := expandStars(sq, md, defaultEmbeddedTemplate, nil)
		if pass.before == nil {
			t.Fatalf("%s: a block that writes a star was not offered to the observer", sql)
		}
		if pass.changed || pass.err != nil {
			t.Fatalf("%s: a bare star beside an aggregate was not left as it was: %+v", sql, pass)
		}
		if diff := starJudge.check(expansionOf(sq, pass)); diff != "" {
			t.Errorf("%s: the expansion parts from the legacy path: %s", sql, diff)
		}
	}
	// A block that writes no star is not the oracle's business.
	_, sq := classifiedBlock(t, "SELECT COUNT(*) FROM w HAVING COUNT(*) > 1")
	if pass := expandStars(sq, md, defaultEmbeddedTemplate, nil); pass.before != nil {
		t.Errorf("a block with no star was offered to the observer")
	}
}

func (c *selectClassification) clone() *selectClassification {
	out := *c
	out.projItems = slices.Clone(c.projItems)
	out.selectSlots = slices.Clone(c.selectSlots)
	return &out
}

// Each rule of the visitor-build allowance, and each direction it does not allow.
func TestVisitorBuildDifferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d    treeDiff
		want string
	}{
		{treeDiff{".Input.CTEProducer.prepared", "false", "true"}, "a prepared CTE producer"},
		{treeDiff{".Input.CTEProducer.prepared", "true", "false"}, ""},
		{treeDiff{".CTEProducer.defining.parent", "nil: true", "nil: false"}, "a prepared CTE producer"},
		{treeDiff{".CTEProducer.defining.parent", "nil: false", "nil: true"}, ""},
		{treeDiff{".Input.Source.resolved", "false", "true"}, "a resolved scan source"},
		{treeDiff{".Input.Source.resolved", "true", "false"}, ""},
		{treeDiff{".Source.producer", "nil: true", "nil: false"}, "a scan source's producer"},
		{treeDiff{".Source.producer", "nil: false", "nil: true"}, ""},
		{treeDiff{".Input.Projections[2]", `"Q.ID"`, `"ID"`}, "a stripped derived qualifier"},
		{treeDiff{".Input.Projections[2]", `"ID"`, `"Q.ID"`}, ""},
		{treeDiff{".Input.Projections[2]", `"Q.ID"`, `"NAME"`}, ""},
		{treeDiff{".Input.Keys[0].Expr", `"A.F"`, `"F"`}, "a stripped derived qualifier"},
		{treeDiff{".Input.Keys[0].Expr", `"F"`, `"A.F"`}, ""},
		{treeDiff{".ProjectionRefs[1].Qualified", "true", "false"}, "a stripped derived qualifier"},
		{treeDiff{".ProjectionRefs[1].Qualified", "false", "true"}, ""},
		{treeDiff{".ProjectionRefs[1].Qualifier", `"Q"`, `""`}, "a stripped derived qualifier"},
		{treeDiff{".ProjectionRefs[1].Qualifier", `""`, `"Q"`}, ""},
		{treeDiff{".Keys[3].Qualified", "true", "false"}, "a stripped derived qualifier"},
		{treeDiff{".Input.Limit", "1", "2"}, ""},
		{treeDiff{".Input.Alias", `"A"`, `"B"`}, ""},
		{treeDiff{".Input.Projections", "2 entries", "3 entries"}, ""},
	} {
		if got := visitorBuildDifference(tc.d); got != tc.want {
			t.Errorf("%+v is %q, want %q", tc.d, got, tc.want)
		}
	}
}

// The walk reports a difference wherever it is, and none between equal values that are
// not the same pointer.
func TestDifferencesWalk(t *testing.T) {
	t.Parallel()
	type inner struct {
		name string
		n    int
	}
	type outer struct {
		in   *inner
		xs   []string
		m    map[string]int
		any  any
		flag bool
	}
	mk := func() outer {
		return outer{in: &inner{"a", 1}, xs: []string{"x", "y"}, m: map[string]int{"k": 1}, any: &inner{"b", 2}, flag: true}
	}
	if d := differences(reflect.ValueOf(mk()), reflect.ValueOf(mk())); len(d) != 0 {
		t.Fatalf("equal values differ: %+v", d)
	}
	for name, mutate := range map[string]func(o *outer){
		"a pointee":     func(o *outer) { o.in.n = 2 },
		"a nil pointer": func(o *outer) { o.in = nil },
		"a slice entry": func(o *outer) { o.xs[1] = "z" },
		"a slice end":   func(o *outer) { o.xs = o.xs[:1] },
		"a map value":   func(o *outer) { o.m["k"] = 2 },
		"a map key":     func(o *outer) { o.m = map[string]int{"j": 1} },
		"an interface":  func(o *outer) { o.any = &inner{"b", 3} },
		"a bool":        func(o *outer) { o.flag = false },
	} {
		b := mk()
		mutate(&b)
		if len(differences(reflect.ValueOf(mk()), reflect.ValueOf(b))) == 0 {
			t.Errorf("a difference in %s was not reported", name)
		}
	}
	shared := &inner{"s", 1}
	if d := differences(reflect.ValueOf(shared), reflect.ValueOf(shared)); len(d) != 0 {
		t.Errorf("one pointer differs from itself: %+v", d)
	}
}

// starObserver is a test's hook on the star expansion. The planner's own code never
// installs one and never reads it but where the expansion tells it of its outcome, so
// that nothing in production depends on a test's oracle being there: the uses of the
// name in the production source are its declaration and the two Loads.
func TestOnlyTheStarExpansionReadsTheStarObserver(t *testing.T) {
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
		found, err := scanUsesOf("starObserver", e.Name(), string(src))
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		uses = append(uses, found...)
	}
	if files < 100 {
		t.Fatalf("scanned %d production files, want the whole planner package", files)
	}
	want := []observerUse{
		{"star_expand.go", "<package>", "decl"},
		{"star_expand.go", "expandStars", "Load"},
		{"star_expand.go", "observe", "Load"},
	}
	if !slices.Equal(sortedUses(uses), sortedUses(want)) {
		t.Errorf("production source uses starObserver as %v, want only %v: the observer is the tests', so it is never stored, swapped or read anywhere else", uses, want)
	}
}
