package exprshadow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// Outcome is how one walker call fared against the AST.
type Outcome uint8

const (
	// Paired: the call's context maps to an AST expression.
	Paired Outcome = iota + 1
	// NoAST: the call's text parses with ANTLR but the AST rejects it with a
	// *parse.UnsupportedSyntaxError, so there is nothing to pair with.
	NoAST
	// Fragment: the call's text is not a statement (an expression or query
	// fragment that ParseSQL cannot take). PR1 adds ParseExpression and
	// ParseQuery entry points and turns these into pairs.
	Fragment
	// NoSpanMatch: the text lowers to an AST, but no AST expression spans the
	// context. This is the defect the pairing floor forbids.
	NoSpanMatch
)

func (o Outcome) String() string {
	switch o {
	case Paired:
		return "paired"
	case NoAST:
		return "unpaired-no-AST"
	case Fragment:
		return "unpaired-fragment"
	case NoSpanMatch:
		return "unpaired-no-span-match"
	default:
		return "unknown"
	}
}

// cpSpan is a half-open range of code points of a statement's text: the unit
// ANTLR token indexes are measured in (antlr.NewInputStream holds runes).
type cpSpan struct{ start, end int }

// Bridge relates the ANTLR contexts of one exact SQL text to the AST that
// ParseSQL lowers that text to. It is keyed by text, not by the statement a
// caller holds, so a context of any parse of the text pairs: rewritten and
// synthesized texts need no help from the planner. It is immutable.
type Bridge struct {
	// Text is the exact text the contexts were parsed from.
	Text string
	// Stmt is the AST of Text, or nil when Outcome says why there is none.
	Stmt ast.Statement
	// Outcome is NoAST or Fragment when Stmt is nil, and Paired otherwise.
	Outcome Outcome
	// Err is the ParseSQL error when Stmt is nil.
	Err error

	// exprs holds, per span, the OUTERMOST AST expression there: Inspect
	// visits parents first, so the first expression seen for a span wins.
	exprs map[cpSpan]ast.Expr
	// queries holds each AST SELECT block under its span, which is the span of
	// the ANTLR SimpleTableContext it was lowered from.
	queries map[cpSpan]*ast.SelectQuery
}

const bridgeCacheMax = 1 << 14

var (
	bridgeMu    sync.Mutex
	bridgeCache = map[string]*Bridge{}
)

// BridgeFor returns the Bridge of text, parsing it with parse.ParseSQL on
// first use and caching the result (errors included) by text.
func BridgeFor(text string) *Bridge {
	bridgeMu.Lock()
	b, ok := bridgeCache[text]
	bridgeMu.Unlock()
	if ok {
		return b
	}
	b = newBridge(text)
	bridgeMu.Lock()
	if len(bridgeCache) >= bridgeCacheMax {
		clear(bridgeCache)
	}
	bridgeCache[text] = b
	bridgeMu.Unlock()
	return b
}

func newBridge(text string) *Bridge {
	stmt, err := parse.ParseSQL(text)
	if err != nil {
		var unsupported *parse.UnsupportedSyntaxError
		if errors.As(err, &unsupported) {
			return &Bridge{Text: text, Outcome: NoAST, Err: err}
		}
		return &Bridge{Text: text, Outcome: Fragment, Err: err}
	}
	b := &Bridge{
		Text: text, Stmt: stmt, Outcome: Paired,
		exprs: map[cpSpan]ast.Expr{}, queries: map[cpSpan]*ast.SelectQuery{},
	}
	b.index()
	return b
}

// indexed is an AST node whose byte span is waiting for its code point span.
type indexed struct {
	expr       ast.Expr
	query      *ast.SelectQuery
	start, end int
}

// index fills exprs and queries. AST spans are byte offsets and ANTLR's are
// code points, so the offsets that occur are sorted and converted in one
// forward pass over the text with a cursor: no per-rune table is kept, and
// invalid UTF-8 counts one code point per byte as the ANTLR stream does.
func (b *Bridge) index() {
	var nodes []indexed
	var offsets []int
	ast.Inspect(b.Stmt, func(n ast.Node) bool {
		sp := n.Pos()
		if sp.IsZero() {
			return true
		}
		switch x := n.(type) {
		case ast.Expr:
			nodes = append(nodes, indexed{expr: x, start: sp.Start.Offset, end: sp.End.Offset})
		case *ast.SelectQuery:
			nodes = append(nodes, indexed{query: x, start: sp.Start.Offset, end: sp.End.Offset})
		default:
			return true
		}
		offsets = append(offsets, sp.Start.Offset, sp.End.Offset)
		return true
	})
	slices.Sort(offsets)
	offsets = slices.Compact(offsets)
	cps := make([]int, len(offsets))
	next, cp := 0, 0
	for byteOff := range b.Text {
		for next < len(offsets) && offsets[next] <= byteOff {
			cps[next] = cp
			next++
		}
		cp++
	}
	for ; next < len(offsets); next++ { // offsets at the end of the text
		cps[next] = cp
	}
	cpAt := func(byteOff int) int {
		i, _ := slices.BinarySearch(offsets, byteOff)
		return cps[i]
	}
	for _, n := range nodes {
		k := cpSpan{cpAt(n.start), cpAt(n.end)}
		if n.expr != nil {
			if _, dup := b.exprs[k]; !dup {
				b.exprs[k] = n.expr
			}
		} else if _, dup := b.queries[k]; !dup {
			b.queries[k] = n.query
		}
	}
}

// ctxSpan is the code point span of ctx, from its first token's start to its
// last token's stop; false for a context without tokens.
func ctxSpan(ctx antlr.ParserRuleContext) (cpSpan, bool) {
	start, stop := ctx.GetStart(), ctx.GetStop()
	if start == nil || stop == nil || start.GetStart() < 0 || stop.GetStop() < start.GetStart() {
		return cpSpan{}, false
	}
	return cpSpan{start.GetStart(), stop.GetStop() + 1}, true
}

// Expr returns the outermost AST expression spanning ctx's text.
func (b *Bridge) Expr(ctx antlr.ParserRuleContext) (ast.Expr, bool) {
	k, ok := ctxSpan(ctx)
	if !ok {
		return nil, false
	}
	e, ok := b.exprs[k]
	return e, ok
}

// SelectQuery returns the AST SELECT block lowered from ctx, which must be an
// ANTLR SimpleTableContext.
func (b *Bridge) SelectQuery(ctx antlr.ParserRuleContext) (*ast.SelectQuery, bool) {
	k, ok := ctxSpan(ctx)
	if !ok {
		return nil, false
	}
	q, ok := b.queries[k]
	return q, ok
}

// TextOf returns the exact text ctx was parsed from, read from the input
// stream of its first token (the stream keeps the original case; the lexer
// folds case on lookahead only).
func TextOf(ctx antlr.ParserRuleContext) (string, bool) {
	start := ctx.GetStart()
	if start == nil || start.GetInputStream() == nil {
		return "", false
	}
	in := start.GetInputStream()
	return in.GetText(0, in.Size()-1), true
}

// Pair finds the AST expression of ctx: the Bridge of the text ctx was parsed
// from, then the outermost expression spanning ctx. The outcome says why there
// is none when the expression is nil.
func Pair(ctx antlr.ParserRuleContext) (ast.Expr, Outcome) {
	text, ok := TextOf(ctx)
	if !ok {
		return nil, NoSpanMatch
	}
	b := BridgeFor(text)
	if b.Stmt == nil {
		return nil, b.Outcome
	}
	if e, ok := b.Expr(ctx); ok {
		return e, Paired
	}
	return nil, NoSpanMatch
}

// kindName is the AST type name of e, such as "BinaryExpr".
func kindName(e ast.Expr) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", e), "*ast.")
}
