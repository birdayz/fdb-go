// Package parse lowers ANTLR parse trees from internal/relational/parser
// into immutable internal/relational/ast nodes. ANTLR types are used only
// inside this package; no *antlrgen.* type appears in any exported API.
//
// Lowering fails closed: a construct the AST does not model is reported as an
// *UnsupportedSyntaxError and never dropped, so a successful ParseSQL is a
// faithful rendering of the input (see the token-fidelity corpus tests).
package parse

import (
	"fmt"
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	api "fdb.dev/internal/relational/relapi"
)

// UnsupportedSyntaxError reports a parse-tree construct that has no AST lowering
// implementation. Lowering always fails closed with this error rather than
// returning a nil or partial AST node.
type UnsupportedSyntaxError struct {
	Rule   string
	Detail string
	Span   ast.Span
}

func (e *UnsupportedSyntaxError) Error() string {
	if e.Span.Start.Line > 0 {
		return fmt.Sprintf("unsupported SQL syntax at %d:%d (%s): %s",
			e.Span.Start.Line, e.Span.Start.Column, e.Rule, e.Detail)
	}
	return fmt.Sprintf("unsupported SQL syntax (%s): %s", e.Rule, e.Detail)
}

// ParseSQL parses sql and lowers it into an immutable ast.Statement.
// Syntax errors from the underlying parser are returned unchanged (*relapi.Error).
// Unhandled parse-tree branches fail closed with *UnsupportedSyntaxError.
func ParseSQL(sql string) (ast.Statement, error) {
	root, err := parser.Parse(sql)
	if err != nil {
		return nil, err
	}
	return lowerWith(sql, func(l *lowerer) (ast.Statement, error) { return l.lowerRoot(root) })
}

// ParseQuery parses a query fragment (the grammar's query rule, as the planner
// parses view definitions and rewritten SELECTs) into an ast.QueryExpr whose
// spans are byte offsets into sql. Unlike the legacy fragment parser it
// requires the whole text to be one query: input after it is a syntax error
// rather than silently ignored.
func ParseQuery(sql string) (ast.QueryExpr, error) {
	ctx, err := parser.ParseView(sql)
	if err != nil {
		return nil, err
	}
	if err := requireConsumed(sql, ctx); err != nil {
		return nil, err
	}
	return lowerWith(sql, func(l *lowerer) (ast.QueryExpr, error) { return l.lowerQuery(ctx) })
}

// ParseView parses a view-definition query (the text after CREATE VIEW ... AS)
// into an ast.QueryExpr. It is ParseQuery.
func ParseView(sql string) (ast.QueryExpr, error) { return ParseQuery(sql) }

// ParseExpression parses a standalone scalar expression (the grammar's
// expression rule, as the planner parses the text it synthesizes for JOIN ...
// USING and correlated star columns) into an ast.Expr whose spans are byte
// offsets into sql. Unlike the legacy fragment parser it requires the whole
// text to be one expression: input after it is a syntax error.
func ParseExpression(sql string) (ast.Expr, error) {
	ctx, err := parser.ParseExpression(sql)
	if err != nil {
		return nil, err
	}
	if err := requireConsumed(sql, ctx); err != nil {
		return nil, err
	}
	return lowerWith(sql, func(l *lowerer) (ast.Expr, error) { return l.lowerExpr(ctx) })
}

// requireConsumed fails when a fragment rule stopped before the last token of
// sql: the legacy fragment entry points do not insist on end of input, so
// trailing tokens would otherwise be dropped from the AST.
func requireConsumed(sql string, ctx antlr.ParserRuleContext) error {
	toks, err := parser.Lex(sql)
	if err != nil {
		return err
	}
	stop := ctx.GetStop()
	if stop == nil {
		return nil
	}
	for _, tok := range toks {
		if tok.GetStart() > stop.GetStop() {
			return api.NewErrorf(api.ErrCodeSyntaxError, "syntax error: unexpected %q after the end of the fragment", tok.GetText())
		}
	}
	return nil
}

// ParseFunction parses a CREATE FUNCTION statement (the same text the schema
// template accepts after CREATE) into an *ast.FunctionDef.
func ParseFunction(sql string) (*ast.FunctionDef, error) {
	ctx, err := parser.ParseFunction(sql)
	if err != nil {
		return nil, err
	}
	return lowerWith(sql, func(l *lowerer) (*ast.FunctionDef, error) {
		return l.lowerFunctionSpecAndBody(ctx.FunctionSpecification(), ctx.RoutineBody(), false, l.span(ctx))
	})
}

// lowerWith runs fn over a fresh lowerer. On error it returns the zero value,
// never a typed-nil interface alongside the error.
func lowerWith[T any](sql string, fn func(*lowerer) (T, error)) (T, error) {
	out, err := fn(newLowerer(sql))
	if err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

type lowerer struct {
	sql       string
	runeBytes []int
	runeLines []int
	runeCols  []int
}

func newLowerer(sql string) *lowerer {
	n := utf8.RuneCountInString(sql)
	runeBytes := make([]int, n+1)
	runeLines := make([]int, n+1)
	runeCols := make([]int, n+1)
	line, col, idx := 1, 0, 0
	for byteOff, r := range sql {
		runeBytes[idx] = byteOff
		runeLines[idx] = line
		runeCols[idx] = col
		if r == '\n' {
			line++
			col = 0
		} else {
			col++
		}
		idx++
	}
	runeBytes[n] = len(sql)
	runeLines[n] = line
	runeCols[n] = col
	return &lowerer{
		sql:       sql,
		runeBytes: runeBytes,
		runeLines: runeLines,
		runeCols:  runeCols,
	}
}

func (l *lowerer) span(ctx antlr.ParserRuleContext) ast.Span {
	if ctx == nil {
		return ast.Span{}
	}
	return l.tokenRangeSpan(ctx.GetStart(), ctx.GetStop())
}

func (l *lowerer) tokenSpan(tok antlr.Token) ast.Span {
	return l.tokenRangeSpan(tok, tok)
}

func (l *lowerer) tokenRangeSpan(start, stop antlr.Token) ast.Span {
	if start == nil || stop == nil {
		return ast.Span{}
	}
	sIdx := start.GetStart()
	eIdx := stop.GetStop()
	if sIdx < 0 || eIdx < sIdx || eIdx+1 >= len(l.runeBytes) {
		return ast.Span{}
	}
	return ast.Span{
		Start: ast.Position{
			Offset: l.runeBytes[sIdx],
			Line:   l.runeLines[sIdx],
			Column: l.runeCols[sIdx],
		},
		End: ast.Position{
			Offset: l.runeBytes[eIdx+1],
			Line:   l.runeLines[eIdx+1],
			Column: l.runeCols[eIdx+1],
		},
	}
}

func (l *lowerer) unsupported(rule string, ctx antlr.ParserRuleContext, detail string) error {
	return &UnsupportedSyntaxError{Rule: rule, Detail: detail, Span: l.span(ctx)}
}

func (l *lowerer) lowerRoot(root antlrgen.IRootContext) (ast.Statement, error) {
	if root == nil || root.Statements() == nil {
		return nil, l.unsupported("root", root, "empty SQL input")
	}
	all := root.Statements().AllStatement()
	if len(all) == 0 {
		return nil, l.unsupported("root", root, "empty SQL input")
	}
	if len(all) == 1 {
		return l.lowerStatement(all[0])
	}
	stmts := make([]ast.Statement, len(all))
	for i, st := range all {
		lowered, err := l.lowerStatement(st)
		if err != nil {
			return nil, err
		}
		stmts[i] = lowered
	}
	return ast.NewBatchStmt(ast.BatchStmtParams{Stmts: stmts, Span: l.span(root)}), nil
}

func (l *lowerer) lowerStatement(s antlrgen.IStatementContext) (ast.Statement, error) {
	if s == nil {
		return nil, l.unsupported("statement", nil, "nil statement context")
	}
	switch {
	case s.SelectStatement() != nil:
		return liftStmt(l.lowerSelectStatement(s.SelectStatement()))
	case s.DmlStatement() != nil:
		return l.lowerDMLStatement(s.DmlStatement())
	case s.DdlStatement() != nil:
		return l.lowerDDLStatement(s.DdlStatement())
	case s.TransactionStatement() != nil:
		return l.lowerTransactionStatement(s.TransactionStatement())
	case s.AdministrationStatement() != nil:
		return l.lowerAdminStatement(s.AdministrationStatement())
	case s.UtilityStatement() != nil:
		return l.lowerUtilityStatement(s.UtilityStatement())
	case s.PreparedStatement() != nil:
		return nil, l.unsupported("preparedStatement", s.PreparedStatement(), "PREPARE/EXECUTE statements are not supported")
	default:
		return nil, l.unsupported("statement", s, fmt.Sprintf("unhandled statement %T", s))
	}
}

func (l *lowerer) lowerSelectStatement(sel antlrgen.ISelectStatementContext) (*ast.SelectStmt, error) {
	q, err := l.lowerQuery(sel.Query())
	if err != nil {
		return nil, err
	}
	opts, err := l.lowerStatementOptions(sel.StatementOptions())
	if err != nil {
		return nil, err
	}
	return ast.NewSelectStmt(ast.SelectStmtParams{Query: q, Options: opts, Span: l.span(sel)}), nil
}

func (l *lowerer) lowerUid(u antlrgen.IUidContext) (ast.Ident, error) {
	if u == nil {
		return ast.Ident{}, l.unsupported("uid", nil, "nil uid")
	}
	if dq := u.DOUBLE_QUOTE_ID(); dq != nil {
		text := dq.GetText()
		if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
			return ast.NewIdent(text[1:len(text)-1], true), nil
		}
		return ast.NewIdent(text, true), nil
	}
	return ast.NewIdent(u.GetText(), false), nil
}

func (l *lowerer) lowerFullId(f antlrgen.IFullIdContext) (ast.QualifiedName, error) {
	if f == nil {
		return ast.QualifiedName{}, l.unsupported("fullId", nil, "nil fullId")
	}
	uids := f.AllUid()
	parts := make([]ast.Ident, len(uids))
	for i, u := range uids {
		id, err := l.lowerUid(u)
		if err != nil {
			return ast.QualifiedName{}, err
		}
		parts[i] = id
	}
	return ast.NewQualifiedName(l.span(f), parts...), nil
}

func (l *lowerer) lowerUidList(list antlrgen.IUidListContext) ([]ast.Ident, error) {
	if list == nil {
		return nil, nil
	}
	uids := list.AllUid()
	out := make([]ast.Ident, len(uids))
	for i, u := range uids {
		id, err := l.lowerUid(u)
		if err != nil {
			return nil, err
		}
		out[i] = id
	}
	return out, nil
}

func (l *lowerer) lowerNestedUidList(list antlrgen.IUidListWithNestingsContext) ([]ast.ColumnNestedName, error) {
	if list == nil {
		return nil, nil
	}
	items := list.AllUidWithNestings()
	out := make([]ast.ColumnNestedName, len(items))
	for i, item := range items {
		id, err := l.lowerUid(item.Uid())
		if err != nil {
			return nil, err
		}
		var children []ast.ColumnNestedName
		if nested := item.UidListWithNestingsInParens(); nested != nil {
			children, err = l.lowerNestedUidList(nested.UidListWithNestings())
			if err != nil {
				return nil, err
			}
		}
		out[i] = ast.NewColumnNestedName(ast.ColumnNestedNameParams{Name: id, Children: children, Span: l.span(item)})
	}
	return out, nil
}
