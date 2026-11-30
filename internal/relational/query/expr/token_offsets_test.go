package expr_test

import (
	"slices"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// ByteOffset maps every code point index of the stream to the byte offset the
// code point starts at in the stream's text, for text of every UTF-8 width, in
// any order of queries.
func TestTokenOffsetsByteOffsetPerCodePoint(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		"",
		"SELECT 1",
		"é",
		"a é b 日本語 c 😀 d",
		"😀😀😀",
		"-- 日本\nSELECT 'ñ' ",
		"x\xff\xfey\xc3", // invalid bytes are U+FFFD code points in the stream
	} {
		stream := antlr.NewInputStream(src)
		want := []int{0}
		text := ""
		for _, r := range src {
			text += string(r)
			want = append(want, len(text))
		}
		conv := expr.NewTokenOffsets(stream)
		if conv.Text() != text {
			t.Errorf("%q: Text() = %q, want %q", src, conv.Text(), text)
		}
		for cp := range want { // forward
			if got := conv.ByteOffset(cp); got != want[cp] {
				t.Errorf("%q: forward ByteOffset(%d) = %d, want %d", src, cp, got, want[cp])
			}
		}
		for cp := len(want) - 1; cp >= 0; cp-- { // backward, rescanning
			if got := conv.ByteOffset(cp); got != want[cp] {
				t.Errorf("%q: backward ByteOffset(%d) = %d, want %d", src, cp, got, want[cp])
			}
		}
		for _, cp := range []int{-1, len(want)} {
			if got := conv.ByteOffset(cp); got != -1 {
				t.Errorf("%q: ByteOffset(%d) = %d, want -1", src, cp, got)
			}
		}
	}
}

// Text with an invalid UTF-8 byte is not the source: its stream text holds the
// three-byte U+FFFD, so offsets into it differ from offsets into the source.
func TestTokenOffsetsInvalidUTF8IsReplaced(t *testing.T) {
	t.Parallel()
	conv := expr.NewTokenOffsets(antlr.NewInputStream("a\xffb"))
	if got, want := conv.Text(), "a\uFFFDb"; got != want {
		t.Fatalf("Text() = %q, want %q", got, want)
	}
	if got := conv.ByteOffset(2); got != 4 {
		t.Errorf("ByteOffset(2) = %d, want 4 (the source has 2)", got)
	}
}

func TestTokenOffsetsOfToken(t *testing.T) {
	t.Parallel()
	stream := antlr.NewInputStream("SELECT 'é' , ?")
	conv := expr.NewTokenOffsets(stream)
	if got := conv.TokenOffset(nil); got != -1 {
		t.Errorf("TokenOffset(nil) = %d, want -1", got)
	}
	var starts, offsets []int
	for _, tok := range antlrgen.NewRelationalLexer(stream).GetAllTokens() {
		starts = append(starts, tok.GetStart())
		offsets = append(offsets, conv.TokenOffset(tok))
	}
	// The tokens are SELECT, 'é', ',' and '?', in code points and in bytes.
	if want := []int{0, 7, 11, 13}; !slices.Equal(starts, want) {
		t.Fatalf("token starts %v, want %v", starts, want)
	}
	if want := []int{0, 7, 12, 14}; !slices.Equal(offsets, want) {
		t.Errorf("token byte offsets %v, want %v", offsets, want)
	}
}
