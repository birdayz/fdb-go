package planner

import (
	"fmt"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// fragmentMaxText bounds the expression texts re-parsed as fragments.
const fragmentMaxText = 4000

// checkFragments re-parses expression texts as the planner does for text it
// synthesizes (parser.ParseExpression): each distinct outermost expression of
// the statement, and the ON text the planner builds for each USING join. The
// fragment's contexts pair with the AST of the fragment's own text through the
// bridge, which is how a synthesized or rewritten context is paired.
func checkFragments(rep *inspectReport, ins astInspectors, sql string, cx contexts) {
	for _, ctx := range cx.exprs {
		switch ctx.GetParent().(type) {
		case antlrgen.IExpressionContext, antlrgen.IExpressionAtomContext:
			continue
		}
		checkFragment(rep, ins, sql, canonicalTextOf(ctx), "")
	}
	ti, err := newTextInfo(sql)
	if err != nil {
		return
	}
	ast.Inspect(ti.br.Root, func(n ast.Node) bool {
		if j, ok := n.(*ast.JoinExpr); ok && len(j.Using()) > 0 {
			for _, aliases := range [][2]string{{"L", "R"}, {"e", "D"}, {"S.T", "U"}} {
				checkFragment(rep, ins, sql, synthesizeUsingOn(aliases[0], aliases[1], j.Using()), "USING ON")
			}
		}
		return true
	})
}

// synthesizeUsingOn is the text the planner builds for a USING join
// (select_using_joins.go, select_join_parser.go): each column compared between
// the two aliases, a stored alias double-quoted unless it is a dotted path.
func synthesizeUsingOn(left, right string, cols []ast.Ident) string {
	quote := func(alias string) string {
		if strings.Contains(alias, ".") {
			return alias
		}
		return `"` + strings.ReplaceAll(alias, `"`, `""`) + `"`
	}
	terms := make([]string, len(cols))
	for i, col := range cols {
		terms[i] = fmt.Sprintf("%s.%s = %s.%s", quote(left), col, quote(right), col)
	}
	return strings.Join(terms, " AND ")
}

// checkFragment re-parses text as an expression fragment and checks every
// context of it; label, when set, counts the fragment's paired contexts under
// its own key, so a caller can require that the fragment was compared.
func checkFragment(rep *inspectReport, ins astInspectors, sql, text, label string) {
	if text == "" || len(text) > fragmentMaxText || rep.seen[text] {
		return
	}
	rep.seen[text] = true
	frag, err := parser.ParseExpression(text)
	if err != nil {
		rep.fragmentsRejected++
		return
	}
	ti, err := newTextInfo(text)
	if err != nil {
		rep.fragmentsRejected++
		return
	}
	rep.fragments++
	var root antlr.Tree = frag
	_, stmtErr := parse.ParseSQL(text)
	c := &checker{
		rep: rep, sql: text + "  [fragment of " + sql + "]", ti: ti, ins: ins, phase: "fragment: ",
		fragRoot: root, fragRootIsStatement: stmtErr == nil, fragLabel: label,
	}
	c.run(collectContexts(root), true)
	rep.hit("fragment", "expressions checked")
}
