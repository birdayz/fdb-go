package expr

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// boundAt is BoundParameter for the AST: the value bound at the byte offset of
// a literal's or parameter's first byte.
func (r *Resolver) boundAt(e ast.Expr) (values.Value, bool) {
	if r.bindings == nil {
		return nil, false
	}
	return r.bindings.BoundValue(e.Pos().Start.Offset)
}

// walkColumnRefAST is walkColumnRef: every segment is carried through as its
// own Identifier.
func (r *Resolver) walkColumnRefAST(c *ast.ColumnRefExpr) (values.Value, error) {
	return r.walkFullIDAST(c.Name())
}

// walkFullIDAST is walkColumnRef over a qualified name: the column reference
// of an expression and a PARTITION BY item.
func (r *Resolver) walkFullIDAST(name ast.QualifiedName) (values.Value, error) {
	parts := name.Parts()
	if len(parts) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "FullId with 0 segments"}
	}
	segs := make([]semantic.Identifier, len(parts))
	for i, p := range parts {
		segs[i] = semantic.FromIdent(p, r.analyzer.CaseSensitive())
	}
	return r.ResolveIdentifierPath(segs)
}

// walkLiteralAST is walkConstant: a bound literal reads its binding, any other
// is decoded by its kind.
func (r *Resolver) walkLiteralAST(l *ast.LiteralExpr) (values.Value, error) {
	if bound, ok := r.boundAt(l); ok {
		return bound, nil
	}
	switch l.Kind() {
	case ast.LitNull:
		return r.ResolveConstant(nil)
	case ast.LitBool:
		return r.ResolveConstant(l.BoolVal())
	case ast.LitInt, ast.LitFloat:
		return r.resolveDecimalText(l.NumText())
	case ast.LitString:
		return r.walkStringLiteralAST(l)
	case ast.LitBytes:
		return r.walkBytesLiteralAST(l)
	}
	// A bit string has no value in the ANTLR walker either.
	return nil, unsupportedShape(l)
}

// walkStringLiteralAST is decodeStringLiteral: the lowering already decoded and
// joined the tokens, and kept the flags the walker refuses.
func (r *Resolver) walkStringLiteralAST(l *ast.LiteralExpr) (values.Value, error) {
	switch {
	case l.Charset() != "":
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "charset not is supported")
	case l.National():
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "national string literal is not supported")
	case l.Collate() != "":
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "collation is not supported")
	}
	return r.ResolveConstant(l.StrVal())
}

// walkBytesLiteralAST is walkBytesConstant. The error quotes the literal as
// written, which the AST does not keep (it holds the body), so it is read from
// the token table.
func (r *Resolver) walkBytesLiteralAST(l *ast.LiteralExpr) (values.Value, error) {
	var out []byte
	var err error
	switch l.BytesKind() {
	case ast.BytesHex:
		out, err = hex.DecodeString(l.StrVal())
	case ast.BytesBase64:
		out, err = base64.StdEncoding.Strict().DecodeString(l.StrVal())
	default:
		return nil, &InvalidBinaryLiteralError{Text: r.literalSpelling(l), Reason: "bytes literal must be hex or base64"}
	}
	if err != nil {
		return nil, &InvalidBinaryLiteralError{Text: r.literalSpelling(l), Reason: err.Error()}
	}
	return r.ResolveConstant(out)
}

// literalSpelling is the source text of a bytes literal: from the token table
// when the resolver has one, else the canonical spelling.
func (r *Resolver) literalSpelling(l *ast.LiteralExpr) string {
	if r.tokens == nil && r.tokensFn != nil {
		r.tokens = r.tokensFn()
	}
	if r.tokens != nil {
		if text := r.tokens.SourceText(l.Pos()); text != "" {
			return text
		}
	}
	if l.BytesKind() == ast.BytesBase64 {
		return "b64'" + l.StrVal() + "'"
	}
	return "x'" + l.StrVal() + "'"
}

// walkParamAST is walkPreparedParameter: a bound parameter reads its binding,
// a named one keeps its name, and a positional one takes the next ordinal in
// source order.
func (r *Resolver) walkParamAST(p *ast.ParamExpr) (values.Value, error) {
	if bound, ok := r.boundAt(p); ok {
		return bound, nil
	}
	if p.Named() {
		if p.Name() == "" || (p.Prefix() != '?' && p.Prefix() != '$') {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("NAMED_PARAMETER token %q", string(p.Prefix())+p.Name())}
		}
		return values.NewNamedParameterValue(p.Name()), nil
	}
	r.nextOrdinal++
	return values.NewParameterValue(r.nextOrdinal), nil
}

// walkParenValueAST is walkRecordConstructorInner for the one-element
// unnamed constructor (x): a one-field record, not x. Java does not unwrap it
// either; an argument position flattens it back (walkFunctionOperandAST).
func (r *Resolver) walkParenValueAST(p *ast.ParenExpr, pos walkPos) (values.Value, error) {
	r.hit(famParen, pos)
	v, err := r.walkExpressionInnerAST(p.Inner(), pos)
	if err != nil {
		return nil, err
	}
	// The field keeps the name of a column reference, and is positional else.
	name := ""
	if col, ok := p.Inner().(*ast.ColumnRefExpr); ok && col.Name().Len() > 0 {
		name = semantic.FromIdent(col.Name().Part(col.Name().Len()-1), r.analyzer.CaseSensitive()).Name()
	}
	if name == "" {
		name = values.OrdinalFieldName(0)
	}
	return values.NewRecordConstructorValue(values.RecordConstructorField{Name: name, Value: v}), nil
}
