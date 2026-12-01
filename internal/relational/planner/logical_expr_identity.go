package planner

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/unicode15"
)

// exprIdentityText renders the source text of an expression so that two
// spellings of one expression render alike and two different expressions do
// not: keywords and unquoted identifiers fold, whitespace is dropped, and a
// string literal or a delimited identifier that needs its quotes keeps its
// text, because that text is data. Folding the whole string would make
// 'pq' and 'PQ' the same constant.
//
// Text the lexer refuses is not SQL source (an internal label); it folds whole.
func exprIdentityText(text string) string {
	toks, err := parse.Tokenize(text)
	if err != nil {
		return unicode15.ToUpperString(text)
	}
	return toks.TokenText(ast.Span{End: ast.Position{Offset: len(text)}}, ast.StyleOperand, nil)
}

// sameExprText reports whether a and b spell one expression.
func sameExprText(a, b string) bool {
	return a == b || exprIdentityText(a) == exprIdentityText(b)
}
