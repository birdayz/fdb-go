package exprshadow

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// Binding replay. The planner binds a statement's parameters and runtime
// constants twice: to ANTLR tokens (expr.BoundParameter, which the legacy
// walker reads) and to byte offsets (expr.Bindings, which the AST walker will
// read by Span.Start.Offset). The harness proves the two tables say the same.
//
// Per walker call, for every LiteralExpr and ParamExpr in the paired AST
// subtree it finds the token at the same offset and compares the two bindings.
// Per statement, when its Bindings is released, it compares every site token of
// the tree with the table and every table site with a site token.

// Binding mismatch kinds. Each is a floor: none may occur.
const (
	mismatchNoEntry    = "token bound, no offset entry"
	mismatchNoToken    = "offset entry, no bound token"
	mismatchValue      = "bound values differ"
	mismatchType       = "bound types differ"
	mismatchPooled     = "pool reference on one side only"
	mismatchLiteral    = "pool literals differ"
	mismatchSiteToken  = "AST site with no token at its offset"
	mismatchTokenSite  = "bound token with no AST site at its offset"
	mismatchEntryOrphn = "offset entry with no site token in its tree"
	mismatchUnmanaged  = "token bound with no Bindings for its statement"
)

// BindingReport tallies the binding replay.
type BindingReport struct {
	// Calls is the walker calls whose subtree held a site; Sites the AST
	// literals and parameters in them, compared with their token's binding.
	Calls, Sites int
	// Bound sites agree and are bound on both sides, Pooled of them as
	// statement-pool references; Unbound sites are bound on neither side.
	Bound, Pooled, Unbound int
	// Statements is the tables compared with their tree on release, Tokens
	// the site tokens that compared equal there (bound ones and unbound),
	// Entries the table sites each matched to a bound token.
	Statements, Tokens, Entries int
	// Mismatches counts disagreements by kind; Examples keeps the first few.
	Mismatches map[string]int
	Examples   []string
}

// Total is the number of mismatches of every kind.
func (r BindingReport) Total() int {
	n := 0
	for _, c := range r.Mismatches {
		n += c
	}
	return n
}

const maxBindingExamples = 20

var (
	bindMu    sync.Mutex
	bindTally = BindingReport{Mismatches: map[string]int{}}
	// active is the stack of tables in force per stream, innermost last.
	active = map[antlr.CharStream][]*expr.Bindings{}
)

func resetBindings() {
	bindMu.Lock()
	defer bindMu.Unlock()
	bindTally = BindingReport{Mismatches: map[string]int{}}
}

func bindingSnapshot() BindingReport {
	bindMu.Lock()
	defer bindMu.Unlock()
	r := bindTally
	r.Mismatches = map[string]int{}
	for k, v := range bindTally.Mismatches {
		r.Mismatches[k] = v
	}
	r.Examples = slices.Clone(bindTally.Examples)
	return r
}

func (r BindingReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "binding replay: %d walker calls with sites, %d AST sites (%d bound, %d pooled, %d unbound); %d statements, %d site tokens, %d table entries\n",
		r.Calls, r.Sites, r.Bound, r.Pooled, r.Unbound, r.Statements, r.Tokens, r.Entries)
	kinds := make([]string, 0, len(r.Mismatches))
	for k := range r.Mismatches {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		fmt.Fprintf(&b, "  mismatch %q: %d\n", k, r.Mismatches[k])
	}
	for _, ex := range r.Examples {
		fmt.Fprintf(&b, "  example: %s\n", ex)
	}
	return b.String()
}

func (r BindingReport) floorFailure() string {
	if n := r.Total(); n != 0 {
		return fmt.Sprintf("%d binding replay mismatches between the token-keyed and the offset-keyed bindings", n)
	}
	return ""
}

func bindingBound(b *expr.Bindings, _ antlr.Tree) {
	s := b.Stream()
	if s == nil {
		return
	}
	bindMu.Lock()
	defer bindMu.Unlock()
	active[s] = append(active[s], b)
}

func bindingReleased(b *expr.Bindings, tree antlr.Tree) {
	checkStatement(b, tree)
	s := b.Stream()
	bindMu.Lock()
	defer bindMu.Unlock()
	stack := active[s]
	if i := slices.Index(stack, b); i >= 0 {
		stack = slices.Delete(stack, i, i+1)
	}
	if len(stack) == 0 {
		delete(active, s)
	} else {
		active[s] = stack
	}
}

func activeTable(s antlr.CharStream) *expr.Bindings {
	bindMu.Lock()
	defer bindMu.Unlock()
	if st := active[s]; len(st) > 0 {
		return st[len(st)-1]
	}
	return nil
}

// replay accumulates one check's tally before it is merged.
type replay struct {
	r   BindingReport
	sql string
}

func (p *replay) mismatch(kind, format string, args ...any) {
	if p.r.Mismatches == nil {
		p.r.Mismatches = map[string]int{}
	}
	p.r.Mismatches[kind]++
	if len(p.r.Examples) < maxBindingExamples {
		p.r.Examples = append(p.r.Examples, fmt.Sprintf("%s: %s (sql %q)", kind, fmt.Sprintf(format, args...), p.sql))
	}
}

func mergeBindings(p *replay) {
	bindMu.Lock()
	defer bindMu.Unlock()
	t := &bindTally
	t.Calls += p.r.Calls
	t.Sites += p.r.Sites
	t.Bound += p.r.Bound
	t.Pooled += p.r.Pooled
	t.Unbound += p.r.Unbound
	t.Statements += p.r.Statements
	t.Tokens += p.r.Tokens
	t.Entries += p.r.Entries
	for k, n := range p.r.Mismatches {
		t.Mismatches[k] += n
	}
	for _, ex := range p.r.Examples {
		if len(t.Examples) < maxBindingExamples {
			t.Examples = append(t.Examples, ex)
		}
	}
}

// siteTokens returns every token of tree, and the first token of each
// parameter and constant context: the tokens the legacy binding is keyed by.
func siteTokens(tree antlr.Tree) (terminals, sites []antlr.Token) {
	seen := map[antlr.Token]bool{}
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		switch x := n.(type) {
		case antlr.TerminalNode:
			if t := x.GetSymbol(); t != nil && t.GetTokenType() != antlr.TokenEOF {
				terminals = append(terminals, t)
			}
			return
		case *antlrgen.PreparedStatementParameterContext:
			if t := x.GetStart(); t != nil && !seen[t] {
				seen[t] = true
				sites = append(sites, t)
			}
		case antlrgen.IConstantContext:
			if t := x.GetStart(); t != nil && !seen[t] {
				seen[t] = true
				sites = append(sites, t)
			}
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(tree)
	return terminals, sites
}

// astSites returns the AST literals and parameters under n by their start offset.
func astSites(n ast.Node) map[int]ast.Expr {
	out := map[int]ast.Expr{}
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.LiteralExpr:
			out[x.Pos().Start.Offset] = x
		case *ast.ParamExpr:
			out[x.Pos().Start.Offset] = x
		}
		return true
	})
	return out
}

// siteResult is how one site's two bindings compared.
type siteResult uint8

const (
	siteUnbound  siteResult = iota // bound on neither side
	siteAgreed                     // bound on both, equal
	sitePooled                     // bound on both, equal, as a pool reference
	siteMismatch                   // reported
)

// compareSite compares tok's token-keyed binding with the entry of table at
// offset off.
func (p *replay) compareSite(tok antlr.Token, off int, table *expr.Bindings) siteResult {
	tv, tBound := expr.BoundParameter(tok)
	var ent expr.Binding
	var eBound bool
	if table != nil {
		ent, eBound = table.Lookup(off)
	}
	switch {
	case !tBound && !eBound:
		return siteUnbound
	case tBound && !eBound:
		if table == nil {
			p.mismatch(mismatchUnmanaged, "token %q at byte %d", tok.GetText(), off)
		} else {
			p.mismatch(mismatchNoEntry, "token %q at byte %d is bound to %s", tok.GetText(), off, describe(tv))
		}
		return siteMismatch
	case !tBound && eBound:
		p.mismatch(mismatchNoToken, "token %q at byte %d, entry %s", tok.GetText(), off, describe(ent.Value))
		return siteMismatch
	}
	return p.compareBound(tok, off, tv, ent)
}

func (p *replay) compareBound(tok antlr.Token, off int, tv values.Value, ent expr.Binding) siteResult {
	if !values.ValuesStructurallyEqual(tv, ent.Value) {
		p.mismatch(mismatchValue, "token %q at byte %d: token %s, entry %s", tok.GetText(), off, describe(tv), describe(ent.Value))
		return siteMismatch
	}
	if tv.Type().String() != ent.Value.Type().String() {
		p.mismatch(mismatchType, "token %q at byte %d: token %s, entry %s", tok.GetText(), off, tv.Type(), ent.Value.Type())
		return siteMismatch
	}
	ref, isRef := tv.(*values.ConstantObjectValue)
	if isRef != ent.Pooled() {
		p.mismatch(mismatchPooled, "token %q at byte %d: token pooled %t, entry pooled %t", tok.GetText(), off, isRef, ent.Pooled())
		return siteMismatch
	}
	if isRef {
		lit, ok := expr.SpecializableLiteral(ref)
		if !ok || ent.Value != values.Value(ref) || !values.ValuesStructurallyEqual(lit, ent.Literal) ||
			lit.Type().String() != ent.Literal.Type().String() {
			p.mismatch(mismatchLiteral, "token %q at byte %d: token literal %s (%t), entry %s", tok.GetText(), off, describe(lit), ok, describe(ent.Literal))
			return siteMismatch
		}
		return sitePooled
	}
	return siteAgreed
}

func describe(v values.Value) string {
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s:%s", v.Type(), values.ExplainValue(v))
}

// checkCall replays the bindings of one paired walker call.
func checkCall(ctx antlr.ParserRuleContext, e ast.Expr, text string) {
	terminals, sites := siteTokens(ctx)
	asts := astSites(e)
	if len(sites) == 0 && len(asts) == 0 {
		return
	}
	start := ctx.GetStart()
	stream := start.GetInputStream()
	conv := expr.NewTokenOffsets(stream)
	byOff := make(map[int]antlr.Token, len(terminals))
	for _, t := range terminals {
		byOff[conv.TokenOffset(t)] = t
	}
	table := activeTable(stream)
	p := &replay{sql: text}
	p.r.Calls = 1
	for off := range asts {
		p.r.Sites++
		tok, ok := byOff[off]
		if !ok {
			p.mismatch(mismatchSiteToken, "AST %s at byte %d", kindName(asts[off]), off)
			continue
		}
		switch p.compareSite(tok, off, table) {
		case siteUnbound:
			p.r.Unbound++
		case sitePooled:
			p.r.Pooled++
			fallthrough
		case siteAgreed:
			p.r.Bound++
		}
	}
	for _, tok := range sites {
		off := conv.TokenOffset(tok)
		if _, ok := asts[off]; !ok {
			if _, bound := expr.BoundParameter(tok); bound {
				p.mismatch(mismatchTokenSite, "token %q at byte %d", tok.GetText(), off)
			}
		}
	}
	mergeBindings(p)
}

// checkStatement compares a released table with the tree it was built over.
func checkStatement(b *expr.Bindings, tree antlr.Tree) {
	terminals, sites := siteTokens(tree)
	if len(terminals) == 0 {
		return
	}
	stream := b.Stream()
	conv := expr.NewTokenOffsets(stream)
	p := &replay{sql: conv.Text()}
	p.r.Statements = 1
	byOff := make(map[int]antlr.Token, len(sites))
	for _, tok := range sites {
		off := conv.TokenOffset(tok)
		byOff[off] = tok
		p.r.Tokens++
		p.compareSite(tok, off, b)
	}
	b.EachOwn(func(s expr.Binding) {
		tok, ok := byOff[s.Offset]
		if !ok {
			p.mismatch(mismatchEntryOrphn, "entry %s at byte %d", describe(s.Value), s.Offset)
			return
		}
		if _, bound := expr.BoundParameter(tok); bound {
			p.r.Entries++
		}
	})
	mergeBindings(p)
}
