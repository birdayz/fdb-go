package planner

import (
	"strings"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/unicode15"
)

// exprIdentityText renders the source text of an expression so that two
// spellings of one expression render alike and two different expressions do
// not: keywords and unquoted identifiers fold, whitespace and comments are
// dropped, and a string literal or a delimited identifier that needs its quotes
// keeps its text, because that text is data. Folding the whole string would
// make 'pq' and 'PQ' the same constant. A parameter name and the parts of a
// literal whose case does not change its value fold too (literalIdentity).
//
// This is still an identity by text: two unnamed ? markers are one identity
// whatever is bound to them (TODO.md).
//
// Text the lexer refuses is not SQL source: a synthesised label, or an unquoted
// column name holding a quote. It folds whole, as every such text did before.
func exprIdentityText(text string) string {
	toks, err := parse.Tokenize(text)
	if err != nil {
		return unicode15.ToUpperString(text)
	}
	byStart := make(map[int]ast.Token, toks.Len())
	for i := range toks.Len() {
		tok := toks.At(i)
		byStart[tok.Span.Start.Offset] = tok
	}
	sub := func(offset int) (string, int, bool) {
		tok, ok := byStart[offset]
		if !ok {
			return "", 0, false
		}
		switch tok.Class {
		case ast.TokenParam:
			// Parameters bind by upper-cased name (bindStatementTable).
			return unicode15.ToUpperString(toks.Raw(tok)), tok.Span.End.Offset, true
		case ast.TokenLiteral:
			if text, folded := literalIdentity(toks.Raw(tok)); folded {
				return text, tok.Span.End.Offset, true
			}
		}
		return "", 0, false
	}
	return toks.TokenText(ast.Span{End: ast.Position{Offset: len(text)}}, ast.StyleOperand, sub)
}

// literalIdentity folds the parts of a literal token whose case does not change
// its value: a number (1e1, 1E1), its type suffix, a charset name, the prefix of
// a prefixed string (N'…', B64'…', B'…', X'…') and a hexadecimal string's
// digits. A string's contents, plain, national or base64, are data and stay as
// written. It reports false for a plain string literal, which is left alone.
func literalIdentity(raw string) (string, bool) {
	q := strings.IndexByte(raw, '\'')
	switch {
	case q < 0:
		return strings.ToUpper(raw), true
	case q == 0:
		return raw, false
	}
	prefix := strings.ToUpper(raw[:q])
	if prefix == "X" {
		return prefix + strings.ToUpper(raw[q:]), true
	}
	return prefix + raw[q:], true
}

// sameExprText reports whether a and b spell one expression.
func sameExprText(a, b string) bool {
	return a == b || exprIdentityText(a) == exprIdentityText(b)
}
