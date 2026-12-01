package ast

import (
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"fdb.dev/internal/unicode15"
)

// TokenClass is what a lexer token's spelling means to the text renderers.
type TokenClass uint8

const (
	// TokenFold is a keyword, punctuation or an unquoted identifier: its
	// spelling is case-insensitive and renders upper-cased.
	TokenFold TokenClass = iota + 1
	// TokenQuotedIdent is a double-quoted identifier, whose inner text is the name.
	TokenQuotedIdent
	// TokenLiteral is a string, number, bytes or bit-string literal: data, kept verbatim.
	TokenLiteral
	// TokenParam is a ? or named parameter marker.
	TokenParam
	// TokenOther is any other token (a quoted keyword, a user name, an
	// unrecognized character): kept verbatim.
	TokenOther
)

func (c TokenClass) String() string {
	switch c {
	case TokenFold:
		return "fold"
	case TokenQuotedIdent:
		return "quoted-ident"
	case TokenLiteral:
		return "literal"
	case TokenParam:
		return "param"
	case TokenOther:
		return "other"
	default:
		return "unknown"
	}
}

// Token is one lexer token of a statement's text: its class and byte span.
type Token struct {
	Class TokenClass
	Span  Span
}

// Tokens is the token table of one text: every token the parser sees, in
// source order, excluding whitespace, comments and the end of input. It is
// immutable and, with the node spans of an AST parsed from the same text, lets
// callers produce the text of any node without a parse tree.
type Tokens struct {
	src  string
	toks []Token
}

// NewTokens builds the table of src from tokens in increasing, non-overlapping
// span order. parse.Tokenize is the producer.
func NewTokens(src string, toks []Token) *Tokens {
	out := make([]Token, len(toks))
	copy(out, toks)
	return &Tokens{src: src, toks: out}
}

// Source returns the text the table was built from.
func (t *Tokens) Source() string { return t.src }

// Len returns the number of tokens.
func (t *Tokens) Len() int { return len(t.toks) }

// At returns the i-th token. It panics if i is out of range.
func (t *Tokens) At(i int) Token { return t.toks[i] }

// Raw returns the source bytes of tok.
func (t *Tokens) Raw(tok Token) string { return t.SourceText(tok.Span) }

// SourceText returns the exact source bytes of span, whitespace and comments
// included: what the ANTLR planner's canonicalTextOf returns for the context of
// the same span. A span outside the text yields "".
func (t *Tokens) SourceText(span Span) string {
	s, e := span.Start.Offset, span.End.Offset
	if s < 0 || e < s || e > len(t.src) {
		return ""
	}
	return t.src[s:e]
}

// Within returns a copy of the tokens that lie entirely inside span; the
// table itself stays immutable.
func (t *Tokens) Within(span Span) []Token { return slices.Clone(t.within(span)) }

// within returns the tokens inside span as a view of the table's storage, for
// read-only internal use.
func (t *Tokens) within(span Span) []Token {
	lo := sort.Search(len(t.toks), func(i int) bool { return t.toks[i].Span.Start.Offset >= span.Start.Offset })
	hi := lo
	for hi < len(t.toks) && t.toks[hi].Span.End.Offset <= span.End.Offset {
		hi++
	}
	return t.toks[lo:hi]
}

// TokenStyle selects how TokenText renders and joins tokens. Each style is the
// rendering of one ANTLR-planner path.
type TokenStyle uint8

const (
	// StyleOperand is aggOperandCanonicalText: tokens are concatenated without
	// whitespace (but for the one space OperandPiecesFuse asks for), a
	// TokenFold token is upper-cased, a TokenQuotedIdent is rendered by
	// OperandDelimitedIdent, and every other token is kept verbatim.
	StyleOperand TokenStyle = iota + 1
	// StyleCache is the plan-cache text (planCacheText and the binding program):
	// tokens are joined by one space, a TokenFold token is upper-cased and every
	// other token, a quoted identifier included, is kept verbatim.
	StyleCache
	// StyleRaw is the parse tree's GetText, which explain strings use: the
	// tokens are concatenated verbatim, with no whitespace and no folding.
	StyleRaw
)

// Substitute lets a caller replace a run of tokens, such as a literal planned
// as a pool reference. It is called with the byte offset of each token about to
// be written; when ok, text is written in place of every token that ends at or
// before byte offset end. StyleRaw ignores it.
type Substitute func(offset int) (text string, end int, ok bool)

// TokenText renders the tokens inside span in style. sub may be nil. The result
// equals the legacy per-token rendering of the parse-tree context that spans
// the same tokens; docs on each style say which path.
func (t *Tokens) TokenText(span Span, style TokenStyle, sub Substitute) string {
	var b strings.Builder
	toks := t.within(span)
	first := true
	write := func(s string) {
		if (style == StyleCache && !first) || (style == StyleOperand && OperandPiecesFuse(b.String(), s)) {
			b.WriteByte(' ')
		}
		first = false
		b.WriteString(s)
	}
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		if sub != nil && style != StyleRaw {
			if text, end, ok := sub(tok.Span.Start.Offset); ok {
				write(text)
				for i+1 < len(toks) && toks[i+1].Span.End.Offset <= end {
					i++
				}
				continue
			}
		}
		write(t.render(tok, style))
	}
	return b.String()
}

// OperandPiecesFuse reports whether the operand rendering of the next token
// needs a space after the text so far. StyleOperand writes tokens without
// separators, so two words (A IS NULL), a word and a slash (A / B against the
// identifier A/B, which the lexer reads as one word) or two adjacent string
// literals would read as one different token (AISNULL, A/B, or one literal with
// a doubled quote) and an operand would name the same text as another. It
// separates only there, so a word beside any other operator (A+B) is unchanged.
// A delimited identifier keeps its delimiters unless its name reads the same
// bare (OperandDelimitedIdent), so no name inside quotes can pose as tokens.
func OperandPiecesFuse(prev, next string) bool {
	if prev == "" || next == "" {
		return false
	}
	p, _ := utf8.DecodeLastRuneInString(prev)
	n, _ := utf8.DecodeRuneInString(next)
	return (isOperandWordRune(p) && isOperandWordRune(n)) || (p == '\'' && n == '\'')
}

func isOperandWordRune(r rune) bool {
	return r == '_' || r == '/' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// OperandDelimitedIdent renders a delimited identifier, given as written with
// its delimiters, in operand text. The name is written bare when that cannot
// read as anything else, so SUM("qty") stays SUM(qty), and as written
// otherwise: a name holding a dot, a dollar or a space ("A.B" against the
// qualified a.b) or spelling a keyword that is an expression of its own
// ("NULL" against the literal NULL) would otherwise name a different operand.
func OperandDelimitedIdent(raw string) string {
	if len(raw) < 2 {
		return raw
	}
	inner := raw[1 : len(raw)-1]
	if !operandBareName(inner) {
		return raw
	}
	return inner
}

// operandBareName reports whether a delimited identifier's name can be written
// bare in operand text: letters, digits and underscores, not starting with a
// digit, and, when it has no lower-case letter (so an unquoted spelling folds
// to it), not one of the keywords that are an expression atom by themselves.
// Such a bare name either holds a lower-case letter, which no folded token
// renders, or reads as the unquoted identifier that names the same column.
func operandBareName(name string) bool {
	if name == "" {
		return false
	}
	lower := false
	for i, r := range name {
		switch {
		case unicode.IsDigit(r):
			if i == 0 {
				return false
			}
		case r == '_' || unicode.IsLetter(r):
			lower = lower || unicode.IsLower(r)
		default:
			return false
		}
	}
	return lower || !keywordAtoms[name]
}

// keywordAtoms are the keywords that form an expression atom alone (the
// grammar's booleanLiteral, nullLiteral and simpleFunctionCall).
var keywordAtoms = map[string]bool{
	"NULL": true, "TRUE": true, "FALSE": true,
	"CURRENT_DATE": true, "CURRENT_TIME": true, "CURRENT_TIMESTAMP": true,
	"CURRENT_USER": true, "LOCALTIME": true,
}

func (t *Tokens) render(tok Token, style TokenStyle) string {
	raw := t.Raw(tok)
	switch {
	case style == StyleRaw:
		return raw
	case tok.Class == TokenFold:
		return unicode15.ToUpperString(raw)
	case tok.Class == TokenQuotedIdent && style == StyleOperand:
		return OperandDelimitedIdent(raw)
	default:
		return raw
	}
}
