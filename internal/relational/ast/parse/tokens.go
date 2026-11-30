package parse

import (
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// Tokenize lexes sql into its token table: every token the parser sees, with
// its class and byte span, in source order. It runs the lexer only, so it
// works for statements and for fragments alike. Text the parser refuses at the
// lexical level fails with the same *api.Error as ParseSQL.
func Tokenize(sql string) (*ast.Tokens, error) {
	lexed, err := parser.Lex(sql)
	if err != nil {
		return nil, err
	}
	l := newLowerer(sql)
	toks := make([]ast.Token, len(lexed))
	for i, tok := range lexed {
		toks[i] = ast.Token{Class: tokenClass(tok.GetTokenType()), Span: l.tokenSpan(tok)}
	}
	return ast.NewTokens(sql, toks), nil
}

// lexerLiteralNames is the lexer vocabulary's literal spellings: a token type
// with one is a keyword or punctuation, which the lexer matches
// case-insensitively.
var lexerLiteralNames = antlrgen.NewRelationalLexer(nil).LiteralNames

// tokenClass classifies a lexer token type the way the legacy plan-cache text
// does (foldsInCacheText): an unquoted identifier or a token with a literal
// name folds, everything else is data.
func tokenClass(tokenType int) ast.TokenClass {
	switch tokenType {
	case antlrgen.RelationalLexerID:
		return ast.TokenFold
	case antlrgen.RelationalLexerDOUBLE_QUOTE_ID:
		return ast.TokenQuotedIdent
	case antlrgen.RelationalLexerQUESTION, antlrgen.RelationalLexerNAMED_PARAMETER:
		return ast.TokenParam
	case antlrgen.RelationalLexerSTRING_LITERAL, antlrgen.RelationalLexerSTART_NATIONAL_STRING_LITERAL,
		antlrgen.RelationalLexerDECIMAL_LITERAL, antlrgen.RelationalLexerREAL_LITERAL,
		antlrgen.RelationalLexerHEXADECIMAL_LITERAL, antlrgen.RelationalLexerBASE64_LITERAL,
		antlrgen.RelationalLexerBIT_STRING, antlrgen.RelationalLexerNULL_SPEC_LITERAL,
		antlrgen.RelationalLexerSTRING_CHARSET_NAME, antlrgen.RelationalLexerFILESIZE_LITERAL:
		return ast.TokenLiteral
	}
	if tokenType > 0 && tokenType < len(lexerLiteralNames) && lexerLiteralNames[tokenType] != "" {
		return ast.TokenFold
	}
	return ast.TokenOther
}
