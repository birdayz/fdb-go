package exprshadow

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/planner"
)

// The fuzz drives the planner's own locator (planner.LocateForTesting) over
// every expression context of a statement and compares it with the bridge's
// independent pairing (Pair), which parses the same text on its own. The two
// must agree on every context, and a context the planner cannot locate is a
// failure unless the statement is of a kind the planner never plans. It also
// drives the reverse locator of the subquery handoff
// (planner.QueryCtxForTesting): the query of every EXISTS and scalar subquery
// of the planner's AST must get the query context of the same span.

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

// queryCtx is the planner's reverse locator, replaceable like locate.
var queryCtx = planner.QueryCtxForTesting

// checkQueryHandoffs checks the reverse locator over the queries of the planner's
// AST of root that the walker hands to the subquery planner, and returns how many
// there are. Each must get a query context of the same span; a disagreement is
// reported with t.Errorf.
func checkQueryHandoffs(t testing.TB, root antlrgen.IRootContext, sql string) int {
	t.Helper()
	queries, err := planner.HandedOffQueriesForTesting(root)
	if err != nil {
		t.Errorf("the planner has no AST for a statement the AST parser lowers: %v\n%s", err, clip(sql))
		return 0
	}
	cp := func(off int) int { return utf8.RuneCountInString(sql[:off]) }
	for _, q := range queries {
		sp := q.Pos()
		start, end := cp(sp.Start.Offset), cp(sp.End.Offset)
		qc, err := queryCtx(root, q)
		switch {
		case err != nil:
			t.Errorf("the reverse locator fails the subquery at [%d,%d): %v\n%s", start, end, err, clip(sql))
		case qc == nil || qc.GetStart() == nil || qc.GetStop() == nil:
			t.Errorf("the reverse locator finds no tokens for the subquery at [%d,%d)\n%s", start, end, clip(sql))
		case qc.GetStart().GetStart() != start || qc.GetStop().GetStop()+1 != end:
			t.Errorf("the reverse locator finds the context at [%d,%d) for the subquery at [%d,%d)\n%s",
				qc.GetStart().GetStart(), qc.GetStop().GetStop()+1, start, end, clip(sql))
		}
	}
	return len(queries)
}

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
