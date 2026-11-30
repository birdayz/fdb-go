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
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// Outcome is how one walker call fared against the AST.
type Outcome uint8

const (
	// Paired: the call's context maps to an AST expression.
	Paired Outcome = iota + 1
	// NoAST: the call's text parses with ANTLR but the AST rejects it with a
	// *parse.UnsupportedSyntaxError, so there is nothing to pair with.
	NoAST
	// Fragment: the call's context belongs to a fragment parse (its tree root
	// is not a statement root), and its text is taken by none of ParseExpression
	// and ParseQuery.
	Fragment
	// NoSpanMatch: the text lowers to an AST, but no AST expression spans the
	// context. This is the defect the pairing floor forbids.
	NoSpanMatch
	// LowerFailed: the call's context belongs to a full statement the ANTLR
	// parser accepted, but ParseSQL fails on its text with an error that is not
	// UnsupportedSyntaxError. It is a failure of the AST, not a fragment.
	LowerFailed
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
	case LowerFailed:
		return "unpaired-statement-not-lowered"
	default:
		return "unknown"
	}
}

// cpSpan is a half-open range of code points of a statement's text: the unit
// ANTLR token indexes are measured in (antlr.NewInputStream holds runes).
type cpSpan struct{ start, end int }

// Bridge relates the ANTLR contexts of one exact SQL text to the AST that
// the AST lowers that text to: a statement, else an expression fragment, else
// a query fragment. It is keyed by text, not by the statement a caller holds,
// so a context of any parse of the text pairs: rewritten and synthesized texts
// need no help from the planner. It is immutable.
type Bridge struct {
	// Text is the exact text the contexts were parsed from.
	Text string
	// Root is the AST of Text (an ast.Statement, ast.Expr or ast.QueryExpr),
	// or nil when Outcome says why there is none.
	Root ast.Node
	// Outcome is NoAST or Fragment when Root is nil, and Paired otherwise.
	Outcome Outcome
	// Err is the error of the entry point that decided the outcome when Root
	// is nil: the last one tried for Fragment and LowerFailed.
	Err error
	// StmtErr is ParseSQL's error when Root is nil.
	StmtErr error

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

// BridgeFor returns the Bridge of text, parsing it on first use and caching
// the result (errors included) by text.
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

// entries are the AST entry points newBridge tries, in order. Only a plain
// parse error moves on to the next: an UnsupportedSyntaxError means the text
// is the right kind and the AST lacks the construct.
var entries = []func(string) (ast.Node, error){
	func(s string) (ast.Node, error) { return liftNode(parse.ParseSQL(s)) },
	func(s string) (ast.Node, error) { return liftNode(parse.ParseExpression(s)) },
	func(s string) (ast.Node, error) { return liftNode(parse.ParseQuery(s)) },
}

func liftNode[T ast.Node](n T, err error) (ast.Node, error) {
	if err != nil {
		return nil, err
	}
	return n, nil
}

func newBridge(text string) *Bridge {
	var err, stmtErr error
	for i, entry := range entries {
		var root ast.Node
		root, err = entry(text)
		if err == nil {
			b := &Bridge{
				Text: text, Root: root, Outcome: Paired,
				exprs: map[cpSpan]ast.Expr{}, queries: map[cpSpan]*ast.SelectQuery{},
			}
			b.index()
			return b
		}
		if i == 0 {
			stmtErr = err
		}
		var unsupported *parse.UnsupportedSyntaxError
		if errors.As(err, &unsupported) {
			return &Bridge{Text: text, Outcome: NoAST, Err: err, StmtErr: stmtErr}
		}
	}
	return &Bridge{Text: text, Outcome: Fragment, Err: err, StmtErr: stmtErr}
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
	ast.Inspect(b.Root, func(n ast.Node) bool {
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
	if b.Root == nil {
		if b.Outcome == Fragment && isStatement(ctx) {
			return nil, LowerFailed
		}
		return nil, b.Outcome
	}
	if e, ok := b.Expr(ctx); ok {
		return e, Paired
	}
	return nil, NoSpanMatch
}

// isStatement reports whether ctx belongs to a full-statement parse: the root
// of its tree is a RootContext, which no fragment parse produces.
func isStatement(ctx antlr.ParserRuleContext) bool {
	var top antlr.Tree = ctx
	for {
		parent := top.GetParent()
		if parent == nil {
			break
		}
		top = parent
	}
	_, ok := top.(antlrgen.IRootContext)
	return ok
}

// kindName is the AST type name of e, such as "BinaryExpr".
func kindName(e ast.Expr) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", e), "*ast.")
}
