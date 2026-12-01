package exprshadow

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/planner"
)

// The fuzz drives the planner's own locator (planner.LocateForTesting) over
// every expression context of a statement and compares it with the bridge's
// independent pairing (Pair), which parses the same text on its own. The two
// must agree on every context, and a context the planner cannot locate is a
// failure unless the statement is of a kind the planner never plans.

// outcomeKey counts the contexts of one statement kind by how the bridge paired
// them.
type outcomeKey struct {
	outcome Outcome
	stmt    string
}

// neverPlanned are the statement kinds whose expressions the planner never
// walks, so that an expression context of theirs with no AST node is no defect.
// It is empty: over the yamsql corpus and its mutants every expression context of
// every statement kind pairs, including the DDL statements the planner does not
// plan, so an unpaired context is a finding in any kind. A kind is added here only
// with the reason the planner never walks it.
var neverPlanned = map[string]bool{}

// locate is the planner's locator; a test may replace it to prove the check
// notices a locator that is wrong.
var locate = planner.LocateForTesting

// statementKind names the kind of the first statement of root, such as
// "SelectStatement" or "DdlStatement/CreateSchemaTemplateStatement".
func statementKind(root antlrgen.IRootContext) string {
	if root == nil || root.Statements() == nil {
		return "empty"
	}
	stmts := root.Statements().AllStatement()
	if len(stmts) == 0 || stmts[0].GetChildCount() == 0 {
		return "empty"
	}
	first, ok := stmts[0].GetChild(0).(antlr.Tree)
	if !ok {
		return "empty"
	}
	kind := trimContext(first)
	if kind == "DdlStatement" || kind == "DmlStatement" {
		if first.GetChildCount() > 0 {
			kind += "/" + trimContext(first.GetChild(0))
		}
	}
	return kind
}

func trimContext(n antlr.Tree) string {
	name := fmt.Sprintf("%T", n)
	name = name[strings.LastIndex(name, ".")+1:]
	return strings.TrimSuffix(name, "Context")
}

// unpairedFailure says why a context the bridge cannot pair fails the fuzz, or
// is empty when the statement is of a kind that is never planned.
func unpairedFailure(outcome Outcome, stmt string) string {
	switch outcome {
	case Paired:
		return ""
	case NoAST, Fragment:
		if neverPlanned[stmt] {
			return ""
		}
	}
	return fmt.Sprintf("%s in a %s", outcome, stmt)
}

// checkLocatorAgainstBridge compares the planner's locator with the bridge for
// ctx, and returns the bridge's expression and outcome. A disagreement is
// reported with t.Errorf.
func checkLocatorAgainstBridge(t testing.TB, ctx antlrgen.IExpressionContext, sql string) (ast.Expr, Outcome) {
	t.Helper()
	want, outcome := Pair(ctx)
	got, err := locate(ctx)
	switch {
	case outcome == Paired && err != nil:
		t.Errorf("the bridge pairs %q with %s, the planner's locator fails: %v\n%s", ctx.GetText(), kindName(want), err, clip(sql))
	case outcome == Paired && (got.Pos() != want.Pos() || kindName(got) != kindName(want)):
		t.Errorf("the planner locates %s at %v, the bridge %s at %v, for %q\n%s",
			kindName(got), got.Pos(), kindName(want), want.Pos(), ctx.GetText(), clip(sql))
	case outcome != Paired && err == nil:
		t.Errorf("the planner locates %s for %q, the bridge has none (%s)\n%s", kindName(got), ctx.GetText(), outcome, clip(sql))
	}
	return want, outcome
}

// outcomeSummary renders the counts per outcome and statement kind.
func (ft *fuzzTally) outcomeSummary() string {
	keys := make([]outcomeKey, 0, len(ft.outcomes))
	for k := range ft.outcomes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].outcome != keys[j].outcome {
			return keys[i].outcome < keys[j].outcome
		}
		return keys[i].stmt < keys[j].stmt
	})
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "  contexts %-32s %-48s %d\n", k.outcome, k.stmt, ft.outcomes[k])
	}
	return b.String()
}

// outcomeCount is the contexts of outcome, in every statement kind.
func (ft *fuzzTally) outcomeCount(outcome Outcome) int {
	n := 0
	for k, c := range ft.outcomes {
		if k.outcome == outcome {
			n += c
		}
	}
	return n
}
