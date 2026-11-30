package planner

// Differential test of the AST text helpers (ast.Tokens SourceText and
// TokenText) against the ANTLR planner's own renderings, over the SQL corpora:
//
//   - canonicalTextOf (the raw source slice)         == SourceText
//   - aggOperandCanonicalText (folded, concatenated) == TokenText(StyleOperand)
//   - planCacheText (folded, space-joined)           == TokenText(StyleCache)
//   - the binding program's cache text with bound literals as "?" == StyleCache + Substitute
//   - explainStatement / GetText (verbatim tokens)   == TokenText(StyleRaw)
//
// for every expression context of every statement both parsers accept, and the
// statement as a whole. Where the harness pairs the context with an AST
// expression, the AST node's span is used; otherwise the context's own token
// range, so no context is left out. The renderings must be string-equal.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	relexec "fdb.dev/internal/relational/executor"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

type textDiffReport struct {
	statements, skipped        int
	contexts, paired           int
	source, operand, cache     int
	raw, bound, program, whole int
	failures                   []string
}

func (r *textDiffReport) fail(sql, format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...)+"\n  sql: "+sql)
}

func (r *textDiffReport) log(t *testing.T, name string) {
	t.Helper()
	t.Logf("%s: %d statements (%d skipped: rejected by a parser); %d expression contexts, %d paired with an AST expression",
		name, r.statements, r.skipped, r.contexts, r.paired)
	t.Logf("%s: string-equal renderings: SourceText %d, StyleOperand %d (+%d with bound literals as @id), StyleCache %d, StyleRaw %d; whole statements %d (+%d binding programs)",
		name, r.source, r.operand, r.bound, r.cache, r.raw, r.whole, r.program)
	if n := len(r.failures); n > 0 {
		t.Fatalf("%s: %d mismatches (first %d):\n%s", name, n, min(n, 10), strings.Join(r.failures[:min(n, 10)], "\n"))
	}
}

// byteOffsets maps a code point index of text to its byte offset.
func byteOffsets(text string) []int {
	offs := make([]int, 0, len(text)+1)
	for off := range text {
		offs = append(offs, off)
	}
	return append(offs, len(text))
}

func ctxByteSpan(ctx antlr.ParserRuleContext, offs []int) ast.Span {
	return ast.Span{
		Start: ast.Position{Offset: offs[ctx.GetStart().GetStart()]},
		End:   ast.Position{Offset: offs[ctx.GetStop().GetStop()+1]},
	}
}

// checkTextStatement runs every comparison over one statement.
func checkTextStatement(rep *textDiffReport, sql string) {
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		rep.skipped++
		return
	}
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		rep.skipped++
		return
	}
	toks, err := parse.Tokenize(sql)
	if err != nil {
		rep.fail(sql, "Tokenize: %v", err)
		return
	}
	rep.statements++
	br := exprshadow.BridgeFor(sql)
	offs := byteOffsets(sql)
	literals := map[int]int{} // start offset of each AST literal and parameter -> end offset
	ast.Inspect(stmt, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.LiteralExpr, *ast.ParamExpr:
			literals[n.Pos().Start.Offset] = n.Pos().End.Offset
		}
		return true
	})

	var ctxs []antlrgen.IExpressionContext
	var constants []antlr.ParserRuleContext
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		switch x := n.(type) {
		case antlrgen.IExpressionContext:
			ctxs = append(ctxs, x)
		case antlrgen.IConstantContext:
			constants = append(constants, x.(antlr.ParserRuleContext))
		case *antlrgen.PreparedStatementParameterContext:
			constants = append(constants, x)
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(st.root)

	// Bind every constant as a pool reference, as the plan cache does, so the
	// operand text carries @id; unbind when done.
	subs := map[int]string{}
	bound := map[antlr.Token]bool{}
	for i, k := range constants {
		start := offs[k.GetStart().GetStart()]
		if _, ok := literals[start]; !ok {
			rep.fail(sql, "constant %q has no AST literal or parameter at byte %d", k.GetText(), start)
			continue
		}
		id := strconv.Itoa(i)
		subs[start] = "@" + id
		expr.BindParameter(k.GetStart(), values.NewConstantObjectValue(relexec.QueryConstantsAlias, id, values.NotNullInt))
		bound[k.GetStart()] = true
	}
	defer func() {
		for tok := range bound {
			expr.UnbindParameter(tok)
		}
	}()
	sub := func(off int) (string, int, bool) {
		text, ok := subs[off]
		return text, literals[off], ok
	}

	for _, ctx := range ctxs {
		rep.contexts++
		span := ctxByteSpan(ctx, offs)
		if e, ok := br.Expr(ctx); ok {
			rep.paired++
			if e.Pos().Start.Offset != span.Start.Offset || e.Pos().End.Offset != span.End.Offset {
				rep.fail(sql, "context %q: paired AST span %v differs from the context's %v", ctx.GetText(), e.Pos(), span)
				continue
			}
			span = e.Pos()
		}
		compareContext(rep, sql, ctx, toks, span, sub)
	}

	// Without bindings the operand text is the plain per-token rendering.
	for tok := range bound {
		expr.UnbindParameter(tok)
	}
	bound = map[antlr.Token]bool{}
	for _, ctx := range ctxs {
		span := ctxByteSpan(ctx, offs)
		if want, got := aggOperandCanonicalText(ctx), toks.TokenText(span, ast.StyleOperand, nil); want != got {
			rep.fail(sql, "operand text of %q: legacy %q, TokenText %q", ctx.GetText(), want, got)
		} else {
			rep.operand++
		}
	}
	compareStatement(rep, sql, st, toks, offs, literals)
}

// compareContext compares the renderings of one expression context, with every
// constant bound to a pool reference (the operand text then carries @id).
func compareContext(rep *textDiffReport, sql string, ctx antlrgen.IExpressionContext, toks *ast.Tokens, span ast.Span, sub ast.Substitute) {
	if want, got := canonicalTextOf(ctx), toks.SourceText(span); want != got {
		rep.fail(sql, "canonicalTextOf(%q): legacy %q, SourceText %q", ctx.GetText(), want, got)
	} else {
		rep.source++
	}
	if want, got := aggOperandCanonicalText(ctx), toks.TokenText(span, ast.StyleOperand, sub); want != got {
		rep.fail(sql, "aggOperandCanonicalText with bound literals of %q: legacy %q, TokenText %q", ctx.GetText(), want, got)
	} else {
		rep.bound++
	}
	if want, got := planCacheText(ctx), toks.TokenText(span, ast.StyleCache, nil); want != got {
		rep.fail(sql, "planCacheText of %q: legacy %q, TokenText %q", ctx.GetText(), want, got)
	} else {
		rep.cache++
	}
	if want, got := ctx.GetText(), toks.TokenText(span, ast.StyleRaw, nil); want != got {
		rep.fail(sql, "GetText of %q: TokenText %q", want, got)
	} else {
		rep.raw++
	}
}

// compareStatement compares the whole-statement renderings: the plan-cache
// text, the binding program's text (runtime literals as "?"), and explain's.
func compareStatement(rep *textDiffReport, sql string, st *parsedStatement, toks *ast.Tokens, offs []int, literals map[int]int) {
	whole := ast.Span{End: ast.Position{Offset: len(sql)}}
	if want, got := planCacheText(st.root), toks.TokenText(whole, ast.StyleCache, nil); want != got {
		rep.fail(sql, "planCacheText of the statement: legacy %q, TokenText %q", want, got)
	} else {
		rep.whole++
	}
	for _, stmt := range st.root.Statements().AllStatement() {
		want := explainStatement("SELECT", stmt)
		got := "SELECT: " + toks.TokenText(ctxByteSpan(stmt.(antlr.ParserRuleContext), offs), ast.StyleRaw, nil)
		if want != got {
			rep.fail(sql, "explainStatement: legacy %q, TokenText %q", want, got)
		} else {
			rep.whole++
		}
	}
	prog, err := compileBindingProgram(st.root, true)
	if err != nil {
		return // a literal the walker rejects: no program to compare
	}
	runtime := map[int]bool{}
	var texts []string
	for _, s := range prog.steps {
		switch {
		case s.token == nil:
			texts = append(texts, s.text)
		case s.literal != nil:
			runtime[offs[s.token.GetStart()]] = true
		}
	}
	sub := func(off int) (string, int, bool) { return "?", literals[off], runtime[off] }
	if want, got := strings.Join(texts, " "), toks.TokenText(whole, ast.StyleCache, sub); want != got {
		rep.fail(sql, "binding program text: legacy %q, TokenText %q", want, got)
	} else {
		rep.program++
	}
}

func TestASTTextMatchesLegacyOverCorpus(t *testing.T) {
	t.Parallel()
	rep := &textDiffReport{}
	queries := loadIdentityCorpus(t)
	for _, sql := range queries {
		checkTextStatement(rep, sql)
	}
	rep.log(t, "corpus")
	for what, got := range map[string]int{
		"statements": rep.statements, "expression contexts": rep.contexts, "paired contexts": rep.paired,
		"SourceText": rep.source, "StyleOperand": rep.operand, "StyleOperand with bound literals": rep.bound,
		"StyleCache": rep.cache, "StyleRaw": rep.raw, "whole statements": rep.whole, "binding programs": rep.program,
	} {
		if got < 1000 {
			t.Errorf("only %d %s compared; the corpus population is too small to be meaningful", got, what)
		}
	}
}

// TestASTTextMatchesLegacyOnHandwrittenShapes pins the shapes whose rendering
// the folding rules decide: quoted identifiers, mixed-case keywords, literal
// kinds, adjacent strings, parameters, comments, newlines and non-ASCII text.
func TestASTTextMatchesLegacyOnHandwrittenShapes(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"select  Sum( \"qty\" * Price ) ,\n  max(\"Mixed Case\".x) -- c\n from \"T\" where a   = 'x'  'y' and b <> -5 /* c */",
		"SELECT a FROM t WHERE s = 'It''s' AND n = N'é' AND b = B64'YQ==' AND h = X'AB' AND r = 1.5e3 AND l = 7L",
		"SELECT a FROM t WHERE x = ? AND y = ?foo AND z = $bar LIMIT 3",
		"SELECT \"é\" + 1, 'héllo😀' || '日本語' FROM \"tä\" WHERE \"tä\".n IN (1, 2, 3) AND NOT m IS NULL",
		"SELECT count(DISTINCT a), array_agg(b ORDER BY c DESC) FROM t GROUP BY d HAVING COUNT(*) > 1",
		"SELECT CASE WHEN a THEN 'Yes' ELSE 'No' END, CAST(a AS bigint), true, FALSE, null FROM t ORDER BY 1",
		"SELECT (SELECT max(x) FROM u WHERE u.k = t.k) FROM t WHERE EXISTS (SELECT 1 FROM u)",
		"INSERT INTO t VALUES (1, 'a'), (2, 'b')",
		"SELECT a FROM t WHERE a = -1 AND b = - 1 AND c = 2",
	} {
		rep := &textDiffReport{}
		checkTextStatement(rep, sql)
		if rep.statements != 1 {
			t.Fatalf("statement skipped: %s", sql)
		}
		rep.log(t, sql)
		if rep.contexts == 0 && !strings.HasPrefix(sql, "INSERT") {
			t.Errorf("no expression contexts in %s", sql)
		}
	}
}
