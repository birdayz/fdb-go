package exprshadow

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// What the harness checks of each walk the planner makes with the AST walker:
// that the planner's locator found the same AST expression as the harness's own
// pairing (the bridge, which parses the text independently), that the planner
// found an AST expression at all, that the walk did not panic, and which AST
// nodes it dispatched, so that a lane can floor the
// families its corpus reaches.

// Mismatch kinds. Each is a floor: none may occur.
const (
	// walkAborted is an AST walk that panicked: the planner's guard recovers the
	// panic, so it would otherwise be only a missing call.
	walkAborted = "AST walk panicked"
	// walkLocator is a located expression that is not the one the harness's own
	// pairing finds, or a walk whose expression the harness cannot pair at all.
	walkLocator = "locator differs from the bridge"
	// walkUnlocated is a planner context (of a walk, a guard or a bound value)
	// that has no AST node, or an AST query with no parse tree query (the
	// subquery handoff): the planner fails it as an internal error, which a
	// best-effort path may swallow, so it is tallied before it is failed.
	walkUnlocated = "planner context with no AST node"
	// walkBlock is a located SELECT block that is not the one the bridge finds
	// for its simple table, or one the bridge cannot find at all.
	walkBlock = "block locator differs from the bridge"
)

type hitKey struct {
	kind   expr.WalkKind
	family string
	pos    string
}

var (
	wMu       sync.Mutex
	wWalked   = map[expr.WalkKind]int{}
	wHits     = map[hitKey]int{}
	wMismatch = map[string]int{}
	wExamples []string
	// wBound is the walks that had bindings in force, and the bound sites and
	// statement-pool references they had, summed over those walks.
	wBound, wBoundSites, wPooledSites int
	// wBlocks is the SELECT blocks the planner located.
	wBlocks int
	// wExpected are the sites a test declared it would leave unlocated, and
	// wSeen how often each was reported.
	wExpected = map[any]bool{}
	wSeen     = map[any]int{}
)

const maxWalkExamples = 20

func resetWalks() {
	wMu.Lock()
	defer wMu.Unlock()
	clear(wWalked)
	clear(wHits)
	clear(wMismatch)
	clear(wExpected)
	clear(wSeen)
	wBound, wBoundSites, wPooledSites = 0, 0, 0
	wBlocks = 0
	wExamples = nil
}

func mismatch(kind, format string, args ...any) {
	wMu.Lock()
	defer wMu.Unlock()
	wMismatch[kind]++
	if len(wExamples) < maxWalkExamples {
		wExamples = append(wExamples, fmt.Sprintf("%s: %s", kind, fmt.Sprintf(format, args...)))
	}
}

// observe is the walk observer's Done: it tallies the walk and the nodes it
// dispatched, and checks the located expression against the harness's pairing.
func observe(kind expr.WalkKind, site any, e ast.Expr, res expr.WalkResult) {
	key := cellKey{kind: kind, astKind: kindName(e)}
	mu.Lock()
	cells[key]++
	mu.Unlock()
	wMu.Lock()
	wWalked[kind]++
	if res.Sites > 0 {
		wBound++
		wBoundSites += res.Sites
		wPooledSites += res.Pooled
	}
	for _, h := range res.Hits {
		wHits[hitKey{kind, h.Family, h.Pos}]++
	}
	wMu.Unlock()
	ctx, ok := site.(antlrgen.IExpressionContext)
	if !ok {
		mismatch(walkLocator, "%s walked a site that is not an expression context (%T)", kind, site)
		return
	}
	checkLocator(kind, ctx, e)
}

// observeBlock is the walk observer's Block: it tallies the located block and
// checks it against the SELECT block the bridge finds for the same simple table.
func observeBlock(site any, q ast.Node) {
	wMu.Lock()
	wBlocks++
	wMu.Unlock()
	ctx, ok := site.(*antlrgen.SimpleTableContext)
	if !ok {
		mismatch(walkBlock, "a block was located for a site that is not a simple table (%T)", site)
		return
	}
	d := streamOf(ctx)
	if d == nil {
		mismatch(walkBlock, "the simple table %q has no input stream", ctx.GetText())
		return
	}
	switch want, ok := d.bridgeOf().SelectQuery(ctx); {
	case !ok:
		mismatch(walkBlock, "located the SELECT block at %v, but the bridge has none for the simple table\n  sql: %s", q.Pos(), d.text)
	case want.Pos() != q.Pos():
		mismatch(walkBlock, "located the SELECT block at %v, the bridge at %v\n  sql: %s", q.Pos(), want.Pos(), d.text)
	}
}

// observeUnlocated is the walk observer's Unlocated: any unlocated context is a
// floor, except the site a test declared with ExpectUnlocated.
func observeUnlocated(kind expr.WalkKind, site any) {
	if site != nil && reflect.TypeOf(site).Comparable() {
		wMu.Lock()
		if wExpected[site] {
			wSeen[site]++
			wMu.Unlock()
			return
		}
		wMu.Unlock()
	}
	text := fmt.Sprintf("%T", site)
	switch s := site.(type) {
	case antlr.ParserRuleContext:
		text = s.GetText()
	case ast.Node:
		text = fmt.Sprintf("%T at %v", s, s.Pos())
	}
	mismatch(walkUnlocated, "%s of %q", kind, text)
}

// ExpectUnlocated declares that a test will have the planner fail site, an ANTLR
// context with no AST node, so that the unlocated report of that very site is no
// floor failure. Any other unlocated context still is.
func ExpectUnlocated(site any) {
	wMu.Lock()
	defer wMu.Unlock()
	wExpected[site] = true
}

// UnlocatedSeen is how often the planner reported site, declared with
// ExpectUnlocated, as having no AST node.
func UnlocatedSeen(site any) int {
	wMu.Lock()
	defer wMu.Unlock()
	return wSeen[site]
}

func observeAborted(kind expr.WalkKind, site any) {
	text := ""
	if ctx, ok := site.(antlrgen.IExpressionContext); ok {
		text = ctx.GetText()
	}
	mismatch(walkAborted, "%s of %q", kind, text)
}

func checkLocator(kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) {
	sql, _ := TextOf(ctx)
	want, outcome := Pair(ctx)
	switch {
	case outcome != Paired:
		mismatch(walkLocator, "%s located %s, but the bridge has no AST expression (%s)\n  sql: %s", kind, kindName(e), outcome, sql)
	case want.Pos() != e.Pos() || kindName(want) != kindName(e):
		mismatch(walkLocator, "%s located %s at %v, the bridge %s at %v\n  sql: %s", kind, kindName(e), e.Pos(), kindName(want), want.Pos(), sql)
	}
}

// WalkReport tallies the planner's walks.
type WalkReport struct {
	// Walked is the walks per entry kind.
	Walked map[expr.WalkKind]int
	// Hits is the AST nodes the walks dispatched, by entry kind, family and the
	// walk position of the node.
	Hits map[HitCell]int
	// Mismatches counts failures by kind; Examples keeps the first few.
	Mismatches map[string]int
	Examples   []string
	// BoundWalks are the walks that had bindings in force, with BoundSites bound
	// sites (PooledSites of them statement-pool references) summed over them: the
	// population of a corpus planned with its literals and parameters bound.
	BoundWalks, BoundSites, PooledSites int
	// Blocks is the SELECT blocks the planner located.
	Blocks int
}

// HitCell is a hit tally: an entry kind, a family and the walk position.
type HitCell struct {
	Kind   expr.WalkKind
	Family string
	Pos    string
}

func walkSnapshot() WalkReport {
	wMu.Lock()
	defer wMu.Unlock()
	r := WalkReport{
		Walked: maps.Clone(wWalked), Hits: map[HitCell]int{},
		Mismatches: maps.Clone(wMismatch), Examples: slices.Clone(wExamples),
		BoundWalks: wBound, BoundSites: wBoundSites, PooledSites: wPooledSites,
		Blocks: wBlocks,
	}
	for k, n := range wHits {
		r.Hits[HitCell{k.kind, k.family, k.pos}] = n
	}
	return r
}

// TotalMismatches is the number of mismatches of every kind.
func (r WalkReport) TotalMismatches() int {
	n := 0
	for _, c := range r.Mismatches {
		n += c
	}
	return n
}

// HitsOf is the nodes of family that walks of kind dispatched, in every walk
// position.
func (r WalkReport) HitsOf(kind expr.WalkKind, family string) int {
	n := 0
	for c, k := range r.Hits {
		if c.Kind == kind && c.Family == family {
			n += k
		}
	}
	return n
}

// FamilyFloorFailures describes each (entry kind, family) that walks of kind
// reached fewer than minHits times, over the entry kinds that have at least one
// walk. An entry kind is not required to have any: whether the corpus calls it
// is the lane's own floor.
func (r WalkReport) FamilyFloorFailures(minHits int) string {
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
// is removed when the corpus carries the family.
func (r WalkReport) FamilyFloorFailuresExcept(minHits int, exempt []FloorExemption) string {
	var msgs []string
	for _, kind := range allKinds {
		// A macro body is a boolean shape the walk builds itself or the ordinary
		// projection walk: its floor is the shape floor (MacroShapeFloorFailures),
		// since a body of one shape cannot reach every family.
		if r.Walked[kind] == 0 || kind == expr.WalkKindMacroBody {
			continue
		}
		for _, fam := range expr.PortedFamilies() {
			n := r.HitsOf(kind, fam)
			switch {
			case !slices.Contains(exempt, FloorExemption{kind, fam}):
				if n < minHits {
					msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times in %d walks, want at least %d", kind, fam, n, r.Walked[kind], minHits))
				}
			case n >= minHits:
				msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times, so its floor exemption is stale", kind, fam, n))
			}
		}
	}
	return strings.Join(msgs, "\n")
}

// namedFamilyFailures describes each (entry kind, family) of want that walks
// reached fewer than minHits times.
func (r WalkReport) namedFamilyFailures(minHits int, want map[expr.WalkKind][]string) string {
	var msgs []string
	for _, kind := range allKinds {
		for _, fam := range want[kind] {
			if n := r.HitsOf(kind, fam); n < minHits {
				msgs = append(msgs, fmt.Sprintf("%s: family %q reached %d times in %d walks, want at least %d", kind, fam, n, r.Walked[kind], minHits))
			}
		}
	}
	return strings.Join(msgs, "\n")
}

func (r WalkReport) floorFailure() string {
	if n := r.TotalMismatches(); n != 0 {
		return fmt.Sprintf("%d walks failed the harness's checks (%s)", n, strings.Join(slices.Sorted(maps.Keys(r.Mismatches)), ", "))
	}
	return ""
}

func (r WalkReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "walks with bindings in force: %d (%d bound sites, %d pooled)\n", r.BoundWalks, r.BoundSites, r.PooledSites)
	fmt.Fprintf(&b, "SELECT blocks located: %d\n", r.Blocks)
	b.WriteString(r.macroShapeString())
	b.WriteString("families reached by walks, per entry kind (and walk position):\n")
	for _, k := range allKinds {
		if r.Walked[k] == 0 {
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
		fmt.Fprintf(&b, "  FAILED %q: %d\n", k, r.Mismatches[k])
	}
	for _, ex := range r.Examples {
		fmt.Fprintf(&b, "  example: %s\n", ex)
	}
	return b.String()
}
