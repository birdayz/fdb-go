package exprshadow

import (
	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// GuardTally counts what runs of CompareExistsGuards reached, per guard and
// split by the answer: a guard that is true, or false, everywhere proves
// nothing.
type GuardTally struct {
	// Statements parsed by both parsers, Exprs their expression contexts and
	// Unpaired those with no AST expression.
	Statements, Exprs, Unpaired int

	ExistsTrue, ExistsFalse                 int
	SubqueryTrue, SubqueryFalse             int
	ScalarPositionTrue, ScalarPositionFalse int
	AnyWhereTrue, AnyWhereFalse             int
}

// CompareExistsGuards runs each structural EXISTS guard on the parse tree of sql
// and on its AST and returns each way they differ: ContainsExistsAtom,
// ContainsSubqueryAtom and WhereExistsInScalarPosition on every expression
// context and the AST expression that pairs with it, and
// AnyWhereExistsInScalarPosition on the whole statement. A text either parser
// rejects is not counted.
func CompareExistsGuards(sql string, tally *GuardTally) []string {
	root, err := parser.Parse(sql)
	if err != nil {
		return nil
	}
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		return nil
	}
	var diffs []string
	diff := func(guard string, legacy, got bool, what string) {
		if legacy != got {
			diffs = append(diffs, guard+" on "+what+": parse tree "+boolText(legacy)+", AST "+boolText(got)+"\n  sql: "+sql)
		}
	}
	tally.Statements++
	legacy := expr.AnyWhereExistsInScalarPosition(root)
	diff("AnyWhereExistsInScalarPosition", legacy, expr.AnyWhereExistsInScalarPositionAST(stmt), "the statement")
	count(legacy, &tally.AnyWhereTrue, &tally.AnyWhereFalse)
	for _, ctx := range exprContextsOf(root) {
		tally.Exprs++
		e, outcome := Pair(ctx)
		if outcome != Paired {
			tally.Unpaired++
			continue
		}
		what := "the expression " + ctx.GetText()
		legacy = expr.ContainsExistsAtom(ctx)
		diff("ContainsExistsAtom", legacy, expr.ContainsExistsAtomAST(e), what)
		count(legacy, &tally.ExistsTrue, &tally.ExistsFalse)
		legacy = expr.ContainsSubqueryAtom(ctx)
		diff("ContainsSubqueryAtom", legacy, expr.ContainsSubqueryAtomAST(e), what)
		count(legacy, &tally.SubqueryTrue, &tally.SubqueryFalse)
		legacy = expr.WhereExistsInScalarPosition(ctx)
		diff("WhereExistsInScalarPosition", legacy, expr.WhereExistsInScalarPositionAST(e), what)
		count(legacy, &tally.ScalarPositionTrue, &tally.ScalarPositionFalse)
	}
	return diffs
}

// exprContextsOf is every expression context under n, parents first.
func exprContextsOf(n antlr.Tree) []antlrgen.IExpressionContext {
	var out []antlrgen.IExpressionContext
	if ec, ok := n.(antlrgen.IExpressionContext); ok {
		out = append(out, ec)
	}
	for i := range n.GetChildCount() {
		out = append(out, exprContextsOf(n.GetChild(i))...)
	}
	return out
}

func count(v bool, yes, no *int) {
	if v {
		*yes++
	} else {
		*no++
	}
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
