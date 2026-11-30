package exprshadow

import (
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/expr"
)

// A statement's walker calls all read the text of one input stream: its bridge,
// its token table and its offset converter. Reading the stream's text is linear
// in the statement, so a statement with thousands of walked cells would be
// quadratic. The last few streams keep what is derived from them.

const streamCacheMax = 16

// streamData is what the harness derives from one input stream.
type streamData struct {
	stream antlr.CharStream
	text   string
	size   int // code points in the stream

	bridgeOnce sync.Once
	bridge     *Bridge
	tokOnce    sync.Once
	tokens     *ast.Tokens
}

var (
	streamMu    sync.Mutex
	streamCache []*streamData // most recent last
)

// streamOf returns the data of ctx's input stream, or nil for a context
// without tokens or a stream.
func streamOf(ctx antlr.ParserRuleContext) *streamData {
	start := ctx.GetStart()
	if start == nil || start.GetInputStream() == nil {
		return nil
	}
	in := start.GetInputStream()
	streamMu.Lock()
	for i, d := range streamCache {
		if d.stream == in {
			copy(streamCache[i:], streamCache[i+1:])
			streamCache[len(streamCache)-1] = d
			streamMu.Unlock()
			return d
		}
	}
	streamMu.Unlock()
	// The stream keeps the original case; the lexer folds case on lookahead only.
	d := &streamData{stream: in, size: in.Size(), text: in.GetText(0, in.Size()-1)}
	streamMu.Lock()
	defer streamMu.Unlock()
	if len(streamCache) >= streamCacheMax {
		streamCache = append(streamCache[:0], streamCache[1:]...)
	}
	streamCache = append(streamCache, d)
	return d
}

func (d *streamData) bridgeOf() *Bridge {
	d.bridgeOnce.Do(func() { d.bridge = BridgeFor(d.text) })
	return d.bridge
}

// tokensOf is the token table of the text, nil when it does not lex.
func (d *streamData) tokensOf() *ast.Tokens {
	d.tokOnce.Do(func() { d.tokens, _ = parse.Tokenize(d.text) })
	return d.tokens
}

// offsets returns a fresh converter over the text, sharing its storage.
func (d *streamData) offsets() *expr.TokenOffsets {
	return expr.NewTokenOffsetsOfText(d.text, d.size)
}

func resetStreams() {
	streamMu.Lock()
	defer streamMu.Unlock()
	clear(streamCache)
	streamCache = streamCache[:0]
}
