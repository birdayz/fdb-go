package parser

import (
	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// Lex runs only the lexer over sql and returns the tokens the parser sees, in
// source order: whitespace and comments are skipped by the lexer and the
// end-of-file token is left out. Token start and stop indexes count code
// points, as in the parse trees Parse returns. Text that is not valid UTF-8 is
// refused, as by every parse entry point.
func Lex(sql string) ([]antlr.Token, error) {
	if err := checkSQLText(sql); err != nil {
		return nil, err
	}
	lexer := antlrgen.NewRelationalLexer(newCaseInsensitiveCharStream(sql))
	state := relationalLexerPredictionStates.acquire()
	useLexerPredictionState(lexer, state)
	defer func() {
		detachLexerPredictionState(lexer, state.atn)
		relationalLexerPredictionStates.release(state)
	}()
	listener := &collectingErrorListener{sql: sql}
	lexer.RemoveErrorListeners()
	lexer.AddErrorListener(listener)
	var toks []antlr.Token
	for tok := lexer.NextToken(); tok.GetTokenType() != antlr.TokenEOF; tok = lexer.NextToken() {
		toks = append(toks, tok)
	}
	if len(listener.errs) > 0 {
		return nil, buildSyntaxError(listener.errs[0])
	}
	return toks, nil
}
