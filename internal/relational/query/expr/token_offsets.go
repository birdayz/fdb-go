package expr

import (
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"
)

// TokenOffsets converts the code point indexes ANTLR tokens carry
// (Token.GetStart) into byte offsets of the text of their stream, the unit the
// AST measures spans in. The text is the stream's own: it keeps the original
// case, and each invalid UTF-8 byte of the source, which the stream holds as
// U+FFFD, is three bytes of it.
//
// A conversion in increasing index order costs one pass over the text, with no
// per-rune table; going backwards rescans from the start. Pure ASCII text
// (every rune one byte) is the identity and is never scanned. It is not safe
// for concurrent use.
type TokenOffsets struct {
	text    string
	size    int // code points in the stream
	cp, off int // the cursor: code point index and the byte offset it starts at
}

// NewTokenOffsets returns the converter for stream's text, which it copies
// once.
func NewTokenOffsets(stream antlr.CharStream) *TokenOffsets {
	size := stream.Size()
	return &TokenOffsets{text: stream.GetText(0, size-1), size: size}
}

// NewTokenOffsetsOfText returns the converter for a stream whose text and code
// point count the caller already holds; it shares text, where NewTokenOffsets
// copies it.
func NewTokenOffsetsOfText(text string, size int) *TokenOffsets {
	return &TokenOffsets{text: text, size: size}
}

// Text returns the stream's text, the string offsets are into.
func (t *TokenOffsets) Text() string { return t.text }

// ByteOffset returns the byte offset of the code point at index cp, or the text
// length for cp at the end of the stream. It returns -1 for an index outside
// the stream.
func (t *TokenOffsets) ByteOffset(cp int) int {
	if cp < 0 || cp > t.size {
		return -1
	}
	if len(t.text) == t.size {
		return cp
	}
	if cp < t.cp {
		t.cp, t.off = 0, 0
	}
	for t.cp < cp {
		_, w := utf8.DecodeRuneInString(t.text[t.off:])
		t.off += w
		t.cp++
	}
	return t.off
}

// TokenOffset is ByteOffset of tok's first code point, or -1 for a token
// without a position.
func (t *TokenOffsets) TokenOffset(tok antlr.Token) int {
	if tok == nil {
		return -1
	}
	return t.ByteOffset(tok.GetStart())
}
