// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// walkColumnRef: an identifier from the parse tree → ResolveIdentifierPath.
// Every segment the grammar produced is carried through as its own
// Identifier — bare (`col`), qualified (`t.col`), and alias-qualified nested
// (`a.n.sk` and deeper). The grammar itself imposes no arity cap
// (`fullId : uid (DOT uid)*`) and neither does Java's resolver, so the walker
// must not either: an arity switch here refused a reference the resolver can
// answer, and the refusal surfaced downstream as UNDEFINED_COLUMN.
func (r *Resolver) walkColumnRef(fullId antlrgen.IFullIdContext) (values.Value, error) {
	if fullId == nil {
		return nil, fmt.Errorf("expr.walkColumnRef: nil FullId")
	}
	uids := fullId.AllUid()
	if len(uids) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "FullId with 0 segments"}
	}
	segs := make([]semantic.Identifier, len(uids))
	for i, u := range uids {
		segs[i] = semantic.FromUidContext(u, r.analyzer.CaseSensitive())
	}
	return r.ResolveIdentifierPath(segs)
}

// walkConstant: a literal from the parse tree → ResolveConstant.
// Handles integer / float / string / boolean / NULL constants.
// DecimalConstant covers both DECIMAL_LITERAL (int) and REAL_LITERAL
// (float) — DecimalLiteralContext exposes both terminal accessors
// and we dispatch by which is set.
func (r *Resolver) walkConstant(c antlrgen.IConstantContext) (values.Value, error) {
	if c == nil {
		return nil, fmt.Errorf("expr.walkConstant: nil Constant")
	}
	if bound, ok := BoundParameter(c.GetStart()); ok {
		return bound, nil
	}
	return ResolveLiteral(c)
}

// ResolveLiteral decodes a literal before the normalizer replaces it with a
// constant-pool reference. It shares the expression visitor's type semantics.
func ResolveLiteral(c antlrgen.IConstantContext) (values.Value, error) {
	r := &Resolver{}
	switch k := c.(type) {
	case *antlrgen.NullConstantContext:
		return r.ResolveConstant(nil)
	case *antlrgen.BooleanConstantContext:
		bl, ok := k.BooleanLiteral().(*antlrgen.BooleanLiteralContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("BooleanLiteral ctx %T", k.BooleanLiteral())}
		}
		switch {
		case bl.TRUE() != nil:
			return r.ResolveConstant(true)
		case bl.FALSE() != nil:
			return r.ResolveConstant(false)
		}
		return nil, &UnsupportedExpressionShapeError{Shape: "BooleanLiteral with no TRUE/FALSE"}
	case *antlrgen.DecimalConstantContext:
		return r.resolveDecimalText(k.GetText())
	case *antlrgen.NegativeDecimalConstantContext:
		// `-N`: the text keeps the minus, as Java's does.
		return r.resolveDecimalText(k.GetText())
	case *antlrgen.StringConstantContext:
		lit, ok := k.StringLiteral().(*antlrgen.StringLiteralContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("StringLiteral ctx %T", k.StringLiteral())}
		}
		text, err := decodeStringLiteral(lit)
		if err != nil {
			return nil, err
		}
		return r.ResolveConstant(text)
	case *antlrgen.BytesConstantContext:
		return r.walkBytesConstant(k)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("%T", c)}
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

// resolveDecimalText types one decimal literal token as Java's
// ParseHelpers.parseDecimal does (ParseDecimal). An L suffix PINS the width:
// `2L` is LONG, never re-narrowed; INT operands ride the int32-bounded
// arithmetic lane (ADD_II overflow → 22003) where LONG operands return the
// wide value.
func (r *Resolver) resolveDecimalText(text string) (values.Value, error) {
	lit, err := ParseDecimal(text)
	if err != nil {
		return nil, err
	}
	if v, ok := lit.(int64); ok {
		return &values.ConstantValue{Value: v, Typ: values.NullableLong}, nil
	}
	return r.ResolveConstant(lit)
}

// stripStringLiteral removes the single-quote delimiters from a
// STRING_LITERAL token's text and unescapes doubled quotes. Used
// by the grammar-Predicate handlers that receive STRING_LITERAL
// tokens directly (LikePredicate pattern) rather than going
// through the ConstantExpressionAtom dispatch.
func stripStringLiteral(text string) string {
	if len(text) >= 2 && text[0] == '\'' && text[len(text)-1] == '\'' {
		return strings.ReplaceAll(text[1:len(text)-1], "''", "'")
	}
	return text
}

// IsBareNullLiteral is Java's AstNormalizer.isNullLiteral: it descends through
// single-child nodes only, so a NULL token is found through the
// expression/predicate/atom chain above it, while `(NULL)` (a three-child
// node) and `CAST(NULL AS BIGINT)` are not bare.
func IsBareNullLiteral(tree antlr.Tree) bool {
	current := tree
	for {
		if _, ok := current.(*antlrgen.NullLiteralContext); ok {
			return true
		}
		if current == nil || current.GetChildCount() != 1 {
			return false
		}
		current = current.GetChild(0)
	}
}

// isNullConstant reports an IN item refused while the list is built: a
// NULL-TYPED item (a parenthesised NULL) or a bound NULL. A NULL of a declared
// type -- `CAST(NULL AS BIGINT)`, which CastValue.inject makes a typed
// NullValue -- is a nullable element, refused only when the list is evaluated,
// as Java's handleArray does (ExpressionVisitor.java:1186-1203), so an empty
// table answers.
func isNullConstant(v values.Value) bool {
	if nv, isNull := v.(*values.NullValue); isNull {
		return nv.Typ == nil || nv.Typ.Code() == values.TypeCodeNull || nv.Typ.Code() == values.TypeCodeUnknown
	}
	cv, isCon := v.(*values.ConstantValue)
	return isCon && cv.Value == nil
}

// errNullArrayElement is Java's SemanticException for a NULL array element
// (the IN list is an array).
func errNullArrayElement() error {
	return api.NewError(api.ErrCodeUnsupportedOperation,
		"The action is currently unsupported An ARRAY value cannot have NULL elements")
}

// walkBytesConstant handles hex (`x'CAFE'`) and base64 (`b64'yv4='`)
// byte literals. Matches Java's ExpressionVisitor.visitBytesLiteral
// + ParseHelpers.parseBytes: strips the prefix/suffix, decodes the
// body, and wraps the result in a ConstantValue with BYTES type.
//
// Invalid hex (odd length, non-hex chars) or invalid base64 surfaces
// as InvalidBinaryLiteralError so callers can map to SQLSTATE 22F03.
func (r *Resolver) walkBytesConstant(bc *antlrgen.BytesConstantContext) (values.Value, error) {
	bl := bc.BytesLiteral()
	if bl == nil {
		return nil, &InvalidBinaryLiteralError{Text: bc.GetText(), Reason: "empty bytes literal"}
	}
	blc, ok := bl.(*antlrgen.BytesLiteralContext)
	if !ok {
		return nil, &InvalidBinaryLiteralError{Text: bc.GetText(), Reason: fmt.Sprintf("unexpected BytesLiteral ctx %T", bl)}
	}
	if hexLit := blc.HEXADECIMAL_LITERAL(); hexLit != nil {
		text := hexLit.GetText()
		body := stripBytesPrefix(text, "x")
		out, err := hex.DecodeString(body)
		if err != nil {
			return nil, &InvalidBinaryLiteralError{Text: text, Reason: err.Error()}
		}
		return r.ResolveConstant(out)
	}
	if b64Lit := blc.BASE64_LITERAL(); b64Lit != nil {
		text := b64Lit.GetText()
		body := stripBytesPrefix(text, "b64")
		out, err := base64.StdEncoding.Strict().DecodeString(body)
		if err != nil {
			return nil, &InvalidBinaryLiteralError{Text: text, Reason: err.Error()}
		}
		return r.ResolveConstant(out)
	}
	return nil, &InvalidBinaryLiteralError{Text: bc.GetText(), Reason: "bytes literal must be hex or base64"}
}

// stripBytesPrefix removes the `<prefix>'...'` wrapping from a bytes
// literal text token (e.g. `x'CAFE'` → `CAFE`, `b64'yv4='` → `yv4=`).
// Case-insensitive on the prefix.
func stripBytesPrefix(text, prefix string) string {
	lower := unicode15.ToLowerString(text)
	if strings.HasPrefix(lower, prefix) {
		text = text[len(prefix):]
	}
	text = strings.TrimPrefix(text, "'")
	text = strings.TrimSuffix(text, "'")
	return text
}

// InvalidBinaryLiteralError signals a malformed hex or base64 byte
// literal. Should be mapped to SQLSTATE 22F03
// INVALID_BINARY_REPRESENTATION by the caller.
type InvalidBinaryLiteralError struct {
	Text   string
	Reason string
}

func (e *InvalidBinaryLiteralError) Error() string {
	return fmt.Sprintf("invalid binary literal %q: %s", e.Text, e.Reason)
}
