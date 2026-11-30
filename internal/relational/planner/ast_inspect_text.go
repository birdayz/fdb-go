package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/unicode15"
)

// astSource is one statement's text as the AST inspectors read it: its token
// table, and the sites bound to pool references.
type astSource struct {
	toks  *ast.Tokens
	bound *expr.Bindings // nil: nothing is bound
}

// newASTSource returns the source of the statement toks was built from. bound
// holds the statement's bound constants by byte offset.
func newASTSource(toks *ast.Tokens, bound *expr.Bindings) astSource {
	return astSource{toks: toks, bound: bound}
}

// canonicalText is canonicalTextOf: the source text of n, whitespace and
// comments included. The legacy slice is read from ANTLR's rune stream, which
// differs from the source bytes only for invalid UTF-8, and the parser refuses
// that at its boundary (parser.checkSQLText).
func (s astSource) canonicalText(n ast.Node) string {
	if n == nil {
		return ""
	}
	return s.toks.SourceText(n.Pos())
}

// operandText is aggOperandCanonicalText: the per-token rendering of n that
// names an aggregate operand, with a constant planned as a pool reference
// written as @id.
func (s astSource) operandText(n ast.Node) string {
	if n == nil {
		return ""
	}
	var sub ast.Substitute
	if s.bound.Len() > 0 {
		ends := map[int]int{}
		ast.Inspect(n, func(c ast.Node) bool {
			switch c.(type) {
			case *ast.LiteralExpr, *ast.ParamExpr:
				ends[c.Pos().Start.Offset] = c.Pos().End.Offset
				return false
			}
			return true
		})
		sub = func(off int) (string, int, bool) {
			end, isSite := ends[off]
			if !isSite {
				return "", 0, false
			}
			v, ok := s.bound.BoundValue(off)
			if !ok {
				return "", 0, false
			}
			ref, isRef := v.(*values.ConstantObjectValue)
			if !isRef {
				return "", 0, false
			}
			return "@" + ref.ConstantID, end, true
		}
	}
	return s.toks.TokenText(n.Pos(), ast.StyleOperand, sub)
}

// selectOutputAlias is functions.SelectOutputAlias for a SELECT element of
// block: a trailing identifier names the output only when AS introduces it;
// without one, (T.*) and (*) are named as starRecordName names them.
func (s astSource) selectOutputAlias(item *ast.SelectExpr, block *ast.SelectQuery) string {
	if item.HasAlias() && s.aliasHasAS(item) {
		return item.Alias().Normalized()
	}
	return starRecordNameAST(item, block)
}

// aliasHasAS reports whether the token before an element's alias is AS: the
// AST keeps the alias but not how it was introduced.
func (s astSource) aliasHasAS(item *ast.SelectExpr) bool {
	rest := s.toks.Within(ast.Span{Start: item.Expr().Pos().End, End: item.Pos().End})
	return len(rest) > 1 && rest[0].Class == ast.TokenFold && unicode15.ToUpperString(s.toks.Raw(rest[0])) == "AS"
}

// starRecordNameAST is starRecordName: the name Java gives the record
// constructor (T.*), the qualifier, or (*), the sole FROM source.
func starRecordNameAST(item *ast.SelectExpr, block *ast.SelectQuery) string {
	rc, ok := item.Expr().(*ast.RecordConstructorExpr)
	if !ok || !rc.Star() {
		return ""
	}
	if q, ok := rc.StarQualifier(); ok {
		return q.Normalized()
	}
	if block == nil || len(block.From()) != 1 {
		return ""
	}
	switch t := block.From()[0].(type) {
	case *ast.TableRef:
		if t.HasAlias() {
			return t.Alias().Normalized()
		}
		return t.Name().Last().Normalized()
	case *ast.SubqueryTable:
		return t.Alias().Normalized()
	case *ast.TableFuncExpr:
		if t.HasAlias() {
			return t.Alias().Normalized()
		}
	case *ast.InlineValuesTable:
		return t.Alias().Last().Normalized()
	}
	return ""
}
