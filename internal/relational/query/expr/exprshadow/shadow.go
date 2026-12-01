package exprshadow

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// The AST walker's comparison. For every observed walker call that pairs with an
// AST expression, the harness runs the AST walker on the pair with the input
// the legacy walk had, and compares everything the walk produced.
//
// Inputs. The AST walk runs on a fresh Resolver over the observed one's
// analyzer and scope, started with its positional-parameter counter and macro
// parameters as they were before the walk (expr.Replay), so the observed
// Resolver is never touched. Its bindings are a fork of the statement's table
// (the innermost one in force for the call's stream), pinned as the table was
// before the walk: the AST walk then pins into the fork alone, not into the
// planner's constraint set.
//
// Subqueries are not planned again: the legacy walk's planner is wrapped in a
// recorder while it runs (expr.WalkObserver), and the AST walk is answered from
// the recorded calls. The calls it makes must be the recorded ones, in order
// and by the span of the query.
//
// Compared, exactly: the error (errorKey, with the shape of an unsupported
// expression compared by type), the value or predicate (structurally), the
// ExplainValue and the Type of a value, the counter after the walk, the pinned
// set after the walk, and the subquery planner calls. Every paired call is
// compared: the AST walker walks every node kind, so the report has no skipped
// calls and a floor requires it (a paired call that was not compared fails).

// Mismatch kinds. Each is a floor: none may occur.
const (
	shadowError   = "error differs"
	shadowResult  = "value or predicate differs"
	shadowType    = "type differs"
	shadowExplain = "explain differs"
	shadowOrdinal = "positional-parameter counter differs"
	shadowPins    = "pinned set differs"
	// shadowSubqueries is a difference in the calls to the subquery planner, which
	// the AST walk replays: the calls it makes must be the legacy walk's.
	shadowSubqueries = "subquery planner calls differ"
)

// replayHookForTest, when set, runs just before the AST walk of every
// compared call; a test sets it to inject a panic through the real path.
var replayHookForTest func()

// shadowState is what the harness records before a walk.
type shadowState struct {
	table  *expr.Bindings
	pinned []int
}

// beforeWalk is the observer's Before: it notes the statement's table and what
// it had pinned.
func beforeWalk(_ expr.WalkKind, ctx antlrgen.IExpressionContext) any {
	if ctx == nil || ctx.GetStart() == nil || ctx.GetStart().GetInputStream() == nil {
		return (*shadowState)(nil)
	}
	st := &shadowState{table: activeTable(ctx.GetStart().GetInputStream())}
	if st.table != nil {
		st.pinned = st.table.Pinned()
	}
	return st
}

// pinnedOf is the observer's Pinned: what the statement's table has pinned now.
func pinnedOf(state any) []int {
	if st, _ := state.(*shadowState); st != nil && st.table != nil {
		return st.table.Pinned()
	}
	return nil
}

type hitKey struct {
	kind   expr.WalkKind
	family string
	pos    string
}

var (
	shMu       sync.Mutex
	shCompared = map[expr.WalkKind]int{}
	shMatched  = map[expr.WalkKind]int{}
	shHits     = map[hitKey]int{}
	shMismatch = map[string]int{}
	shExamples []string
)

const maxShadowExamples = 20

func resetShadow() {
	shMu.Lock()
	defer shMu.Unlock()
	clear(shCompared)
	clear(shMatched)
	clear(shHits)
	clear(shMismatch)
	shExamples = nil
}

// shadowCall runs the AST walker for one paired call and tallies the result.
func shadowCall(kind expr.WalkKind, e ast.Expr, text string, tokens *ast.Tokens, offsets *expr.TokenOffsets, res expr.WalkResult) {
	if res.Replay == nil {
		return
	}
	st, _ := res.Replay.State.(*shadowState)
	var fork *expr.Bindings
	if st != nil && st.table != nil {
		fork = st.table.Fork(st.pinned)
	}
	if replayHookForTest != nil {
		replayHookForTest()
	}
	out := res.Replay.Run(kind, e, fork, tokens, offsets)
	pins := pinSets{legacy: pinsOf(st), ast: fork.Pinned()}
	tally(kind, compareWalk(kind, text, res, res.Replay.Ordinal, out, pins), out.Hits)
}

// shadowCallAST is shadowCall for a walk the planner made with the AST walker,
// which the ANTLR walker replays: it walks ctx on the same input, against a fork
// of the table so that it pins none of the statement's own constants.
func shadowCallAST(kind expr.WalkKind, ctx antlrgen.IExpressionContext, text string, offsets *expr.TokenOffsets, res expr.WalkResult) {
	if res.Replay == nil {
		return
	}
	st, _ := res.Replay.State.(*shadowState)
	var fork *expr.Bindings
	if st != nil && st.table != nil {
		fork = st.table.Fork(st.pinned)
	}
	if replayHookForTest != nil {
		replayHookForTest()
	}
	out := res.Replay.RunLegacy(kind, ctx, fork, offsets)
	got := expr.ReplayResult{WalkResult: res, Ordinal: res.Replay.Ordinal, SubqueryMismatch: out.SubqueryMismatch}
	pins := pinSets{legacy: fork.Pinned(), ast: pinsOf(st)}
	tally(kind, compareWalk(kind, text, out.WalkResult, out.Ordinal, got, pins), res.Replay.Hits)
}

// tally records one compared walk: the mismatches it found, and the AST nodes
// the AST walk dispatched.
func tally(kind expr.WalkKind, found []foundMismatch, hits []expr.Hit) {
	shMu.Lock()
	defer shMu.Unlock()
	shCompared[kind]++
	if len(found) == 0 {
		shMatched[kind]++
	}
	for _, h := range hits {
		shHits[hitKey{kind, h.Family, h.Pos}]++
	}
	for _, m := range found {
		shMismatch[m.kind]++
		if len(shExamples) < maxShadowExamples {
			shExamples = append(shExamples, fmt.Sprintf("%s: %s", m.kind, m.err))
		}
	}
}

// pinSets are the positions each walk pinned in the statement's table, nil
// when the statement has none.
type pinSets struct{ legacy, ast []int }

func pinsOf(st *shadowState) []int {
	if st == nil || st.table == nil {
		return nil
	}
	return st.table.Pinned()
}

type foundMismatch struct {
	kind string
	err  error
}

// compareWalk compares the legacy walk's result with the AST walk's, and
// returns each way they differ.
func compareWalk(kind expr.WalkKind, text string, legacy expr.WalkResult, legacyOrdinal int, got expr.ReplayResult, pins pinSets) []foundMismatch {
	var found []foundMismatch
	add := func(k string, err error) {
		if err != nil {
			found = append(found, foundMismatch{k, err})
		}
	}
	clause := kind.String()
	add(shadowError, CompareErrors(text, clause, legacy.Err, got.Err))
	if legacy.Err == nil && got.Err == nil {
		if kind == expr.WalkKindPredicate {
			add(shadowResult, ComparePredicates(text, clause, legacy.Predicate, got.Predicate))
		} else {
			add(shadowResult, CompareValues(text, clause, []values.Value{legacy.Value}, []values.Value{got.Value}))
			add(shadowType, compareStrings(text, clause, typeString(legacy.Value), typeString(got.Value)))
			add(shadowExplain, compareStrings(text, clause, explainString(legacy.Value), explainString(got.Value)))
		}
	}
	if got.SubqueryMismatch != "" {
		add(shadowSubqueries, &ShadowMismatchError{SQL: text, Clause: clause, Legacy: "the walk's recorded planner calls", AST: got.SubqueryMismatch})
	}
	if legacyOrdinal != got.Ordinal {
		add(shadowOrdinal, compareStrings(text, clause, fmt.Sprint(legacyOrdinal), fmt.Sprint(got.Ordinal)))
	}
	if pins.legacy != nil || pins.ast != nil {
		add(shadowPins, compareStrings(text, clause, fmt.Sprint(pins.legacy), fmt.Sprint(pins.ast)))
	}
	return found
}

func compareStrings(sql, clause, legacy, got string) error {
	if legacy == got {
		return nil
	}
	return &ShadowMismatchError{SQL: sql, Clause: clause, Legacy: legacy, AST: got}
}

func typeString(v values.Value) string {
	if isTypedNil(v) || v.Type() == nil {
		return "<nil>"
	}
	return v.Type().String()
}

func explainString(v values.Value) string {
	if isTypedNil(v) {
		return "<nil>"
	}
	return values.ExplainValue(v)
}

// ShadowReport tallies the AST walker's comparison.
type ShadowReport struct {
	// Compared is the paired calls whose AST walk ran to a result or an error,
	// Matched those that agreed in everything.
	Compared, Matched map[expr.WalkKind]int
	// Hits is the AST nodes the compared calls dispatched, by entry kind, family
	// and the walk position of the node.
	Hits map[HitCell]int
	// Mismatches counts disagreements by kind; Examples keeps the first few.
	Mismatches map[string]int
	Examples   []string
}

// HitCell is a hit tally: an entry kind, a family and the walk position.
type HitCell struct {
	Kind   expr.WalkKind
	Family string
	Pos    string
}

func shadowSnapshot() ShadowReport {
	shMu.Lock()
	defer shMu.Unlock()
	r := ShadowReport{
		Compared: maps.Clone(shCompared), Matched: maps.Clone(shMatched),
		Hits:       map[HitCell]int{},
		Mismatches: maps.Clone(shMismatch), Examples: slices.Clone(shExamples),
	}
	for k, n := range shHits {
		r.Hits[HitCell{k.kind, k.family, k.pos}] = n
	}
	return r
}

// TotalMismatches is the number of mismatches of every kind.
func (r ShadowReport) TotalMismatches() int {
	n := 0
	for _, c := range r.Mismatches {
		n += c
	}
	return n
}

// HitsOf is the nodes of family that compared calls of kind dispatched, in
// every walk position.
func (r ShadowReport) HitsOf(kind expr.WalkKind, family string) int {
	n := 0
	for c, k := range r.Hits {
		if c.Kind == kind && c.Family == family {
			n += k
		}
	}
	return n
}

// FamilyFloorFailures describes each (entry kind, ported family) that compared
// calls of kind reached fewer than minHits times, over the entry kinds that
// have at least one compared call. An entry kind is not required to have any:
// whether the corpus calls it is the lane's own floor.
func (r ShadowReport) FamilyFloorFailures(minHits int) string {
	return r.FamilyFloorFailuresExcept(minHits, nil)
}

// FloorExemption excuses one cell of the family floor: a family a lane's corpus
// never carries in that entry kind, so the cell stays empty.
type FloorExemption struct {
	Kind   expr.WalkKind
	Family string
}

// FamilyFloorFailuresExcept is FamilyFloorFailures with the exempt cells not
// required. An exemption the corpus now satisfies fails instead, so that it
// is removed when the node it waited for is ported.
func (r ShadowReport) FamilyFloorFailuresExcept(minHits int, exempt []FloorExemption) string {
	var msgs []string
	for _, kind := range allKinds {
		// A macro body is a boolean shape the walk builds itself or the ordinary
		// projection walk: its floor is the shape floor (MacroShapeFloorFailures),
		// since a body of one shape cannot reach every family.
		if r.Compared[kind] == 0 || kind == expr.WalkKindMacroBody {
			continue
		}
		for _, fam := range expr.PortedFamilies() {
			n := r.HitsOf(kind, fam)
			switch {
			case !slices.Contains(exempt, FloorExemption{kind, fam}):
				if n < minHits {
					msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times in %d compared calls, want at least %d", kind, fam, n, r.Compared[kind], minHits))
				}
			case n >= minHits:
				msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times, so its floor exemption is stale", kind, fam, n))
			}
		}
	}
	return strings.Join(msgs, "\n")
}

// namedFamilyFailures describes each (entry kind, family) of want that compared
// calls reached fewer than minHits times.
func (r ShadowReport) namedFamilyFailures(minHits int, want map[expr.WalkKind][]string) string {
	var msgs []string
	for _, kind := range allKinds {
		for _, fam := range want[kind] {
			if n := r.HitsOf(kind, fam); n < minHits {
				msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times in %d compared calls, want at least %d", kind, fam, n, r.Compared[kind], minHits))
			}
		}
	}
	return strings.Join(msgs, "\n")
}

func (r ShadowReport) floorFailure() string {
	if n := r.TotalMismatches(); n != 0 {
		return fmt.Sprintf("%d mismatches between the ANTLR walker and the AST walker", n)
	}
	return ""
}

func (r ShadowReport) String(paired map[expr.WalkKind]int) string {
	var b strings.Builder
	b.WriteString("AST walker comparison (per entry kind: paired / compared / matched / skipped):\n")
	for _, k := range allKinds {
		fmt.Fprintf(&b, "  %-30s %7d %7d %7d %7d\n", k, paired[k], r.Compared[k], r.Matched[k], paired[k]-r.Compared[k])
	}
	b.WriteString(r.macroShapeString())
	b.WriteString("ported families reached by compared calls, per entry kind (and walk position):\n")
	for _, k := range allKinds {
		if r.Compared[k] == 0 {
			continue
		}
		for _, fam := range expr.PortedFamilies() {
			fmt.Fprintf(&b, "  %-30s %-12s %7d", k, fam, r.HitsOf(k, fam))
			for _, pos := range []string{"predicate", "projection", "operand"} {
				fmt.Fprintf(&b, "  %s=%d", pos, r.Hits[HitCell{k, fam, pos}])
			}
			b.WriteByte('\n')
		}
	}
	for _, k := range slices.Sorted(maps.Keys(r.Mismatches)) {
		fmt.Fprintf(&b, "  MISMATCH %q: %d\n", k, r.Mismatches[k])
	}
	for _, ex := range r.Examples {
		fmt.Fprintf(&b, "  example: %s\n", ex)
	}
	return b.String()
}
