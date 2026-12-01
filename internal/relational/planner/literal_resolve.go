package planner

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// resolveLiteral decodes a literal of the parse tree before the binding program
// replaces it with a constant-pool reference. It shares the expression walker's
// type semantics (expr.Resolver.ResolveConstant, ResolveDecimalText).
func resolveLiteral(c antlrgen.IConstantContext) (values.Value, error) {
	r := &expr.Resolver{}
	switch k := c.(type) {
	case *antlrgen.NullConstantContext:
		return r.ResolveConstant(nil)
	case *antlrgen.BooleanConstantContext:
		bl, ok := k.BooleanLiteral().(*antlrgen.BooleanLiteralContext)
		if !ok {
			return nil, &expr.UnsupportedExpressionShapeError{Shape: fmt.Sprintf("BooleanLiteral ctx %T", k.BooleanLiteral())}
		}
		switch {
		case bl.TRUE() != nil:
			return r.ResolveConstant(true)
		case bl.FALSE() != nil:
			return r.ResolveConstant(false)
		}
		return nil, &expr.UnsupportedExpressionShapeError{Shape: "BooleanLiteral with no TRUE/FALSE"}
	case *antlrgen.DecimalConstantContext:
		return r.ResolveDecimalText(k.GetText())
	case *antlrgen.NegativeDecimalConstantContext:
		// `-N`: the text keeps the minus, as Java's does.
		return r.ResolveDecimalText(k.GetText())
	case *antlrgen.StringConstantContext:
		lit, ok := k.StringLiteral().(*antlrgen.StringLiteralContext)
		if !ok {
			return nil, &expr.UnsupportedExpressionShapeError{Shape: fmt.Sprintf("StringLiteral ctx %T", k.StringLiteral())}
		}
		text, err := decodeStringLiteral(lit)
		if err != nil {
			return nil, err
		}
		return r.ResolveConstant(text)
	case *antlrgen.BytesConstantContext:
		return resolveBytesConstant(r, k)
	}
	return nil, &expr.UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", c)}
}

// decodeStringLiteral is Java's visitStringLiteral with
// SemanticAnalyzer.normalizeStringLiteral (ExpressionVisitor.java:848-856,
// SemanticAnalyzer.java:197-228): a charset, national or collated literal is
// refused, and adjacent tokens are each decoded before they are joined, so
// `'a' 'b'` is `ab`, while a doubled quote inside one token is one quote.
func decodeStringLiteral(lit *antlrgen.StringLiteralContext) (string, error) {
	switch {
	case lit.STRING_CHARSET_NAME() != nil:
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "charset not is supported")
	case lit.START_NATIONAL_STRING_LITERAL() != nil:
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "national string literal is not supported")
	case lit.COLLATE() != nil:
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "collation is not supported")
	}
	var b strings.Builder
	for _, part := range lit.AllSTRING_LITERAL() {
		b.WriteString(stripStringLiteral(part.GetText()))
	}
	return b.String(), nil
}

// stripStringLiteral removes the single-quote delimiters from a STRING_LITERAL
// token's text and unescapes doubled quotes.
func stripStringLiteral(text string) string {
	if len(text) >= 2 && text[0] == '\'' && text[len(text)-1] == '\'' {
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'")
	}
	return text
}

// resolveBytesConstant handles hex (`x'CAFE'`) and base64 (`b64'yv4='`) byte
// literals as Java's ExpressionVisitor.visitBytesLiteral and
// ParseHelpers.parseBytes do. A malformed body is an expr.InvalidBinaryLiteralError,
// which maps to SQLSTATE 22F03.
func resolveBytesConstant(r *expr.Resolver, bc *antlrgen.BytesConstantContext) (values.Value, error) {
	bl := bc.BytesLiteral()
	if bl == nil {
		return nil, &expr.InvalidBinaryLiteralError{Text: bc.GetText(), Reason: "empty bytes literal"}
	}
	blc, ok := bl.(*antlrgen.BytesLiteralContext)
	if !ok {
		return nil, &expr.InvalidBinaryLiteralError{Text: bc.GetText(), Reason: fmt.Sprintf("unexpected BytesLiteral ctx %T", bl)}
	}
	if hexLit := blc.HEXADECIMAL_LITERAL(); hexLit != nil {
		text := hexLit.GetText()
		out, err := hex.DecodeString(stripBytesPrefix(text, "x"))
		if err != nil {
			return nil, &expr.InvalidBinaryLiteralError{Text: text, Reason: err.Error()}
		}
		return r.ResolveConstant(out)
	}
	if b64Lit := blc.BASE64_LITERAL(); b64Lit != nil {
		text := b64Lit.GetText()
		out, err := base64.StdEncoding.Strict().DecodeString(stripBytesPrefix(text, "b64"))
		if err != nil {
			return nil, &expr.InvalidBinaryLiteralError{Text: text, Reason: err.Error()}
		}
		return r.ResolveConstant(out)
	}
	return nil, &expr.InvalidBinaryLiteralError{Text: bc.GetText(), Reason: "bytes literal must be hex or base64"}
}

// stripBytesPrefix removes the `<prefix>'...'` wrapping from a bytes literal
// text token (e.g. `x'CAFE'` → `CAFE`). Case-insensitive on the prefix.
func stripBytesPrefix(text, prefix string) string {
	lower := unicode15.ToLowerString(text)
	if strings.HasPrefix(lower, prefix) {
		text = text[len(prefix):]
	}
	text = strings.TrimPrefix(text, "'")
	text = strings.TrimSuffix(text, "'")
	return text
}
