package planner

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/logical"
	api "fdb.dev/internal/relational/relapi"
)

// An aggregate's operands are bound by the binding the builder recorded of which
// column of aggCols each call was built from, and by the identity of the nodes of
// those columns, never by the text of an operand: two aggregates that differ in a
// literal's case (RFC-241) have the same text up to a fold and each its own
// operand. The binding is the planner's record, made where the operator is built
// and checked where its operands are bound.

// builtBlock classifies the block of sql and builds its operators, as a rebuild
// of the block does.
func builtBlock(t *testing.T, sql string) (*selectQuery, *logical.LogicalAggregate) {
	t.Helper()
	_, sq := classifiedBlock(t, sql)
	op := buildLogicalPlanForSelect(sq)
	if op == nil {
		t.Fatalf("no operators built for %q", sql)
	}
	agg := findAggregate(op)
	if agg == nil {
		t.Fatalf("%q has no aggregate", sql)
	}
	return sq, agg
}

// visitedAggregate is the aggregate of sql as the plan visitor builds and binds it.
func visitedAggregate(t *testing.T, sql string) *logical.LogicalAggregate {
	t.Helper()
	tmpl, err := buildSchemaTemplateFromDDL(rewriteDDL)
	if err != nil {
		t.Fatal(err)
	}
	op, err := NewPlanVisitor(tmpl.Underlying()).VisitQuery(parseQuery(t, sql))
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	agg := findAggregate(op)
	if agg == nil {
		t.Fatalf("%q has no aggregate", sql)
	}
	return agg
}

const (
	usCase = "SUM(CASE WHEN s = 'us' THEN 1 ELSE 0 END)"
	USCase = "SUM(CASE WHEN s = 'US' THEN 1 ELSE 0 END)"
)

func sameOperand(a, b values.Value) bool {
	return a != nil && b != nil && values.SemanticEqualsUnderAliasMap(a, b, values.EmptyAliasMap())
}

// The builder records, for each call, the column of aggCols it came from.
func TestAggregateBindingRecordsTheColumnOfEachCall(t *testing.T) {
	t.Parallel()
	sq, agg := builtBlock(t, "SELECT f, SUM(g), COUNT(*), MAX(id) FROM w GROUP BY f HAVING MIN(g + 1) > 2 ORDER BY AVG(f * 2)")
	b := sq.aggBind
	if b == nil || b.op != agg || len(b.calls) != len(agg.Calls) || b.cols != len(sq.aggCols) {
		t.Fatalf("the binding is %+v for %d calls and %d columns", b, len(agg.Calls), len(sq.aggCols))
	}
	var funcs []string
	for i, c := range b.calls {
		if c.col < 0 || c.col >= len(sq.aggCols) || c.fn != agg.Calls[i].Func || sq.aggCols[c.col].aggFunc != c.fn {
			t.Errorf("call %d (%s) is bound to column %d", i, agg.Calls[i].Func, c.col)
		}
		funcs = append(funcs, c.fn)
	}
	// Not vacuous: the list's aggregates, then the ones HAVING and ORDER BY harvested.
	if want := []string{"SUM", "COUNT", "MAX", "MIN", "AVG"}; !slices.Equal(funcs, want) {
		t.Errorf("the calls are %v, want %v", funcs, want)
	}
}

// A block built a second time (buildShellAggregate over the same selectQuery)
// records a binding of its own, and the one for the operator it replaced is stale:
// it is refused, by the identity of the operator.
func TestAggregateBindingOfAReplacedOperatorIsRefused(t *testing.T) {
	t.Parallel()
	sq, first := builtBlock(t, "SELECT f, SUM(g) FROM w GROUP BY f")
	old := sq.aggBind
	second := findAggregate(buildLogicalPlanForSelect(sq))
	if first == second || sq.aggBind == old || sq.aggBind.op != second {
		t.Fatalf("a rebuild did not record a binding of its own: %p %p, binding for %p", first, second, sq.aggBind.op)
	}
	if err := sq.aggBind.check(second, sq.aggCols); err != nil {
		t.Errorf("the rebuilt operator's binding is refused: %v", err)
	}
	if err := sq.aggBind.check(first, sq.aggCols); err == nil || !strings.Contains(err.Error(), "another operator") {
		t.Errorf("the replaced operator's binding is accepted: %v", err)
	}
	if err := old.check(second, sq.aggCols); err == nil || !strings.Contains(err.Error(), "another operator") {
		t.Errorf("the stale binding is accepted for the rebuilt operator: %v", err)
	}
	tmpl, err := buildSchemaTemplateFromDDL(rewriteDDL)
	if err != nil {
		t.Fatal(err)
	}
	// Binding the replaced operator's operands is an internal error, before any walk.
	sq.aggBind = old
	if err := bindAggregate(second, sq, tmpl.Underlying(), defaultEmbeddedTemplate, nil); err == nil || !strings.Contains(err.Error(), "another operator") {
		t.Errorf("binding with the stale record: %v", err)
	}
}

// Each arm of the check, driven as explicit state: the corpus reaches the success
// path every run and none of the refusals.
func TestAggregateBindingCheck(t *testing.T) {
	t.Parallel()
	const sql = "SELECT " + usCase + ", " + USCase + ", SUM(f), COUNT(*) FROM w"
	fresh := func(t *testing.T) (*aggBinding, *logical.LogicalAggregate, []aggSelectCol) {
		t.Helper()
		sq, agg := builtBlock(t, sql)
		return sq.aggBind, agg, slices.Clone(sq.aggCols)
	}
	t.Run("accepts what the builder recorded", func(t *testing.T) {
		t.Parallel()
		b, agg, cols := fresh(t)
		if err := b.check(agg, cols); err != nil {
			t.Fatal(err)
		}
		// Not vacuous: the pair has one function and one DISTINCT-ness, and its
		// operands read alike up to a fold, so only its nodes tell them apart.
		a, c := cols[0], cols[1]
		ta, tc := aggOperandCanonicalText(a.aggExpr), aggOperandCanonicalText(c.aggExpr)
		if a.aggFunc != c.aggFunc || a.aggDistinct != c.aggDistinct || ta == tc || !strings.EqualFold(ta, tc) || a.aggExpr == c.aggExpr {
			t.Fatalf("the pair is %s %q and %s %q", a.aggFunc, ta, c.aggFunc, tc)
		}
		if len(b.calls) != 4 || b.calls[0].col != 0 || b.calls[1].col != 1 || b.calls[2].col != 2 || b.calls[3].col != 3 {
			t.Fatalf("the calls are %+v", b.calls)
		}
	})
	for _, tc := range []struct {
		name   string
		mutate func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol)
		want   string
	}{
		{"another operator", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			other := *agg
			return &other, cols
		}, "another operator"},
		{"a table that is not parallel to the calls", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			b.calls = b.calls[:2]
			return agg, cols
		}, "entries for"},
		{"a population that moved", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			return agg, append(cols, aggSelectCol{aggFunc: "MIN", aggArg: "F"})
		}, "moved between lowering and operand binding"},
		{"an index past the end", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			b.calls[1].col = len(cols)
			return agg, cols
		}, "names parsed column"},
		{"a function that changed", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			cols[1].aggFunc = "MIN"
			return agg, cols
		}, "no longer matches parsed column"},
		{"a column that became DISTINCT", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			cols[1].aggDistinct = true
			return agg, cols
		}, "no longer matches parsed column"},
		{"the RFC-241 pair swapped", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			// Length, function, DISTINCT-ness and index are all as they were: only the
			// nodes of the arguments say the operands would be bound the wrong way
			// round.
			cols[0], cols[1] = cols[1], cols[0]
			return agg, cols
		}, "no longer matches parsed column"},
		{"a bare column that gained a qualifier", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			cols[2].aggArgSegs = []string{"W", "F"}
			return agg, cols
		}, "no longer matches parsed column"},
		{"a bare column that is another", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			cols[2].aggArgSegs = []string{"G"}
			return agg, cols
		}, "no longer matches parsed column"},
		{"a call whose function changed", func(b *aggBinding, agg *logical.LogicalAggregate, cols []aggSelectCol) (*logical.LogicalAggregate, []aggSelectCol) {
			agg.Calls[2].Func = "MAX"
			return agg, cols
		}, "no longer matches parsed column"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			sq, agg := builtBlock(t, sql)
			b := sq.aggBind
			agg, cols := tc.mutate(b, agg, slices.Clone(sq.aggCols))
			err := b.check(agg, cols)
			if err == nil {
				t.Fatalf("the binding is accepted after: %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the refusal is %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// Plain-column and COUNT(*) arguments carry no node of their own, so the call a
// column was taken from is what tells two of them apart: two columns that read
// alike up to their segments, or have none, are still two calls.
func TestAggregateBindingTellsArgumentlessColumnsApartByTheirCall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		clear     bool
	}{
		{"the same plain column twice", "SELECT SUM(f), SUM(f) FROM w", false},
		{"two plain columns with no segments", "SELECT SUM(f), SUM(g) FROM w", true},
		{"a COUNT(*) written in the list beside another", "SELECT f, COUNT(*), COUNT(*) FROM w GROUP BY f", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sq, agg := builtBlock(t, tc.sql)
			cols := slices.Clone(sq.aggCols)
			var calls []int
			for k, c := range cols {
				if c.aggFunc == "" {
					continue
				}
				calls = append(calls, k)
				if tc.clear {
					cols[k].aggArgSegs = nil
				}
			}
			if len(calls) < 2 {
				t.Fatalf("%q has %d aggregate columns, want 2 or more", tc.sql, len(calls))
			}
			i, j := calls[0], calls[1]
			if cols[i].aggCall == nil || cols[j].aggCall == nil || cols[i].aggCall == cols[j].aggCall {
				t.Fatalf("columns %d and %d of %q do not have a call each: %v %v", i, j, tc.sql, cols[i].aggCall, cols[j].aggCall)
			}
			// What the builder recorded accepts the columns as they are.
			if tc.clear {
				for k := range sq.aggBind.calls {
					sq.aggBind.calls[k].segs = nil
				}
			}
			if err := sq.aggBind.check(agg, cols); err != nil {
				t.Fatalf("the control is refused: %v", err)
			}
			cols[i].aggCall, cols[j].aggCall = cols[j].aggCall, cols[i].aggCall
			if err := sq.aggBind.check(agg, cols); err == nil || !strings.Contains(err.Error(), "no longer matches parsed column") {
				t.Errorf("the calls swapped are accepted or refused for another reason: %v", err)
			}
		})
	}
}

// An aggregate with no binding was built by a producer that does not say which
// column each call came from: its operands cannot be bound, and the plan fails with
// an internal error rather than leave the calls with none.
func TestAggregateWithoutABindingFailsClosed(t *testing.T) {
	t.Parallel()
	sq, agg := builtBlock(t, "SELECT SUM(f + g), COUNT(*) FROM w")
	if sq.aggBind == nil || len(agg.Calls) != 2 {
		t.Fatalf("the control block has binding %v and %d calls", sq.aggBind, len(agg.Calls))
	}
	sq.aggBind = nil
	for name, err := range map[string]error{
		"resolveAggregateCallOperands": func() error { _, err := resolveAggregateCallOperands(nil, agg, sq); return err }(),
		"bindAggregate": func() error {
			tmpl, err := buildSchemaTemplateFromDDL(rewriteDDL)
			if err != nil {
				t.Fatal(err)
			}
			return bindAggregate(agg, sq, tmpl.Underlying(), defaultEmbeddedTemplate, nil)
		}(),
	} {
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError || !strings.Contains(apiErr.Message, "no binding") {
			t.Errorf("%s: error %v, want the internal no-binding error", name, err)
		}
	}
}

// The RFC-241 pair: two aggregates that differ only in a literal's case each bind
// the operand of their own column, in either order, from the list, from HAVING and
// from ORDER BY.
func TestAggregateOperandsOfLiteralCaseTwins(t *testing.T) {
	t.Parallel()
	alone := func(t *testing.T, call string) values.Value {
		t.Helper()
		agg := visitedAggregate(t, "SELECT "+call+" FROM w")
		if len(agg.AggregateOperands) != 1 || agg.AggregateOperands[0] == nil {
			t.Fatalf("%s alone has the operands %v", call, agg.AggregateOperands)
		}
		return agg.AggregateOperands[0]
	}
	wantUS, wantus := alone(t, USCase), alone(t, usCase)
	if sameOperand(wantUS, wantus) {
		t.Fatalf("the twins have the same operand %v: the case of the literal is not in it", wantus)
	}
	for _, tc := range []struct {
		name, sql string
		want      []values.Value
	}{
		{"list, lower then upper", "SELECT " + usCase + ", " + USCase + " FROM w", []values.Value{wantus, wantUS}},
		{"list, upper then lower", "SELECT " + USCase + ", " + usCase + " FROM w", []values.Value{wantUS, wantus}},
		{"list and HAVING", "SELECT f, " + usCase + " FROM w GROUP BY f HAVING " + USCase + " > 1", []values.Value{wantus, wantUS}},
		{"list and ORDER BY", "SELECT f, " + USCase + " FROM w GROUP BY f ORDER BY " + usCase, []values.Value{wantUS, wantus}},
		{"HAVING and ORDER BY", "SELECT f FROM w GROUP BY f HAVING " + usCase + " > 1 ORDER BY " + USCase, []values.Value{wantus, wantUS}},
		{"after COUNT(*)", "SELECT COUNT(*) FROM w HAVING " + usCase + " > " + USCase, []values.Value{nil, wantus, wantUS}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agg := visitedAggregate(t, tc.sql)
			if len(agg.AggregateOperands) != len(tc.want) {
				t.Fatalf("%d operands, want %d", len(agg.AggregateOperands), len(tc.want))
			}
			for i, want := range tc.want {
				got := agg.AggregateOperands[i]
				switch {
				case want == nil && got != nil:
					t.Errorf("call %d (%s) has the operand %v, want none", i, agg.Calls[i].CanonicalName(), got)
				case want != nil && !sameOperand(got, want):
					t.Errorf("call %d (%s) has the operand %v, want %v", i, agg.Calls[i].CanonicalName(), got, want)
				}
			}
		})
	}
	t.Run("a third spelling is its own", func(t *testing.T) {
		t.Parallel()
		agg := visitedAggregate(t, "SELECT "+usCase+", "+USCase+", SUM(CASE WHEN s = 'Us' THEN 1 ELSE 0 END) FROM w")
		ops := agg.AggregateOperands
		if len(ops) != 3 || ops[2] == nil || sameOperand(ops[2], ops[0]) || sameOperand(ops[2], ops[1]) || sameOperand(ops[0], ops[1]) {
			t.Errorf("the operands are %v, want three that differ", ops)
		}
	})
}

// The synthesized COUNT(*) has no column and no operand, and every call after it
// is bound to its own column across it: a drift there rebinds each by one.
func TestAggregateBindingAcrossTheCountStarPrepend(t *testing.T) {
	t.Parallel()
	cols := []aggSelectCol{{aggFunc: "SUM", aggArg: "F", aggArgBare: "F", aggArgSegs: []string{"F"}, visible: true}}
	calls, sources, _ := logicalAggregateCalls(cols, true, func(s string) string { return s })
	if len(calls) != 2 || len(sources) != 2 || !calls[0].Star || sources[0].col != -1 || sources[1].col != 0 || sources[1].fn != "SUM" {
		t.Fatalf("calls %+v from %+v", calls, sources)
	}
	b := newAggBinding(nil, sources, len(cols))
	if got := b.callsOf(0); !slices.Equal(got, []int{1}) {
		t.Errorf("column 0 fed the calls %v, want [1]", got)
	}
	if got := b.callsOf(-1); !slices.Equal(got, []int{0}) {
		t.Errorf("the prepend is the calls %v, want [0]", got)
	}

	// Through the visitor: the prepend has no operand, and the harvested aggregates
	// after it have their own.
	agg := visitedAggregate(t, "SELECT COUNT(*) FROM w HAVING SUM(g) > 1 AND MAX(f + g) > 2")
	if len(agg.Calls) != 3 || !agg.Calls[0].Star || agg.AggregateOperands[0] != nil {
		t.Fatalf("calls %v operands %v", agg.Calls, agg.AggregateOperands)
	}
	g := visitedAggregate(t, "SELECT SUM(g) FROM w").AggregateOperands[0]
	fg := visitedAggregate(t, "SELECT MAX(f + g) FROM w").AggregateOperands[0]
	if !sameOperand(agg.AggregateOperands[1], g) || !sameOperand(agg.AggregateOperands[2], fg) {
		t.Errorf("operands %v, want SUM(g)'s %v and MAX(f + g)'s %v", agg.AggregateOperands, g, fg)
	}
}

// A harvested COUNT(*) that repeats the synthesized one is suppressed, in the
// calls and in the binding, so the calls after it stay bound to their columns.
func TestAggregateBindingSkipsTheDuplicateCountStarInBoth(t *testing.T) {
	t.Parallel()
	cols := []aggSelectCol{
		// The harvested duplicate of the synthesized COUNT(*).
		{aggFunc: "COUNT", aggArg: "*", visible: true},
		{aggFunc: "SUM", aggArg: "F", aggArgBare: "F", aggArgSegs: []string{"F"}, visible: true},
	}
	calls, sources, _ := logicalAggregateCalls(cols, true, func(s string) string { return s })
	if len(calls) != 2 || len(sources) != 2 {
		t.Fatalf("calls %+v from %+v: the skip must skip both", calls, sources)
	}
	if sources[0].col != -1 || sources[1].col != 1 {
		t.Errorf("columns %d and %d, want -1 and 1: the lists drifted across the skip", sources[0].col, sources[1].col)
	}

	agg := visitedAggregate(t, "SELECT COUNT(*) FROM w HAVING COUNT(*) > 1 AND SUM(g) > 1")
	if len(agg.Calls) != 2 || !agg.Calls[0].Star || agg.Calls[1].Func != "SUM" || agg.AggregateOperands[0] != nil || agg.AggregateOperands[1] == nil {
		t.Errorf("calls %v operands %v", agg.Calls, agg.AggregateOperands)
	}
}

// The columns the binder pairs are the nodes of the block's own calls: an
// argument that is an expression, ARRAY_AGG's ORDER BY, and those of the
// aggregates HAVING and ORDER BY harvested; a plain column has no node.
func TestAggregateColumnsAreTheNodesTheBlockPairedWithThem(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f, SUM(f + g), COUNT(*), MAX(id), ARRAY_AGG(f ORDER BY g, id) FROM w GROUP BY f HAVING MIN(g + 1) > 2 ORDER BY AVG(f * 2)")
	walker, cols, err := sq.aggColumns()
	if err != nil {
		t.Fatal(err)
	}
	if sq.block.bound == nil || walker.state != sq.block.bound.state {
		t.Fatal("the walker is not the statement's the block was located in")
	}
	q := sq.block.bound.block.Query
	call := func(i int) *ast.FuncCallExpr {
		return q.Items()[i].(*ast.SelectExpr).Expr().(*ast.FuncCallExpr)
	}
	var seen []string
	for i, ac := range sq.aggCols {
		if ac.aggFunc == "" {
			continue
		}
		seen = append(seen, ac.aggFunc)
		c := cols[i]
		if (c.Operand.Expr == nil) != (ac.aggExpr == nil) || (c.Operand.Site == nil) != (ac.aggExpr == nil) || len(c.OrderBy) != len(ac.aggOrderBy) {
			t.Errorf("column %d (%s): %+v", i, ac.aggFunc, c)
			continue
		}
		if ac.aggExpr != nil && c.Operand.Site != ac.aggExpr {
			t.Errorf("column %d (%s): the site is %v, want its legacy context", i, ac.aggFunc, c.Operand.Site)
		}
		var want ast.Expr
		switch ac.aggFunc {
		case "SUM":
			want = call(1).Args()[0].Value()
		case "MIN":
			want = q.Having().(*ast.BinaryExpr).Left().(*ast.FuncCallExpr).Args()[0].Value()
		case "AVG":
			want = q.OrderBy()[0].Expr().(*ast.FuncCallExpr).Args()[0].Value()
		case "ARRAY_AGG":
			for j, k := range c.OrderBy {
				if k.Expr != call(4).OrderBy()[j].Expr() || k.Site != ac.aggOrderBy[j] {
					t.Errorf("ARRAY_AGG ORDER BY item %d is %v at %v", j, k.Expr, k.Site)
				}
			}
			if len(c.OrderBy) != 2 {
				t.Errorf("ARRAY_AGG has %d ORDER BY items, want 2", len(c.OrderBy))
			}
		}
		if want != nil && c.Operand.Expr != want {
			t.Errorf("column %d (%s): the argument is %v, want %v", i, ac.aggFunc, c.Operand.Expr, want)
		}
	}
	if want := []string{"SUM", "COUNT", "MAX", "ARRAY_AGG", "MIN", "AVG"}; !slices.Equal(seen, want) {
		t.Errorf("the columns are %v, want %v", seen, want)
	}
}

// A block whose aggregates all take a plain column or a star is not located: the
// planner resolves them by name.
func TestAggregateColumnsOfPlainColumnsLocateNothing(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f, SUM(g), COUNT(*), MAX(w.id) FROM w GROUP BY f")
	_, cols, err := sq.aggColumns()
	if err != nil || len(cols) != len(sq.aggCols) {
		t.Fatalf("%v %v", cols, err)
	}
	for i, c := range cols {
		if c.Operand.Expr != nil || len(c.OrderBy) != 0 {
			t.Errorf("column %d has an expression", i)
		}
	}
	if sq.block.bound != nil {
		t.Error("a block with no expression argument was located")
	}
}

// A column the planner cannot pair with a call of the AST fails the plan: its
// operand is never resolved by a guess.
func TestAggregateColumnThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT SUM(f + g), MAX(f * 2), ARRAY_AGG(f ORDER BY g) FROM w"
	for _, tc := range []struct {
		name   string
		mutate func(*selectQuery)
		site   func(*selectQuery) any
	}{
		{"a function that is another", func(sq *selectQuery) { sq.aggCols[0].aggFunc = "MIN" }, func(sq *selectQuery) any { return sq.aggCols[0].aggExpr }},
		{"a DISTINCT that is not the call's", func(sq *selectQuery) { sq.aggCols[1].aggDistinct = true }, func(sq *selectQuery) any { return sq.aggCols[1].aggExpr }},
		{"an argument that is another call's", func(sq *selectQuery) { sq.aggCols[0].aggExpr = sq.aggCols[1].aggExpr }, func(sq *selectQuery) any { return sq.aggCols[1].aggExpr }},
		{"an ORDER BY item too many", func(sq *selectQuery) {
			sq.aggCols[2].aggOrderBy = append(sq.aggCols[2].aggOrderBy, sq.aggCols[2].aggOrderBy[0])
		}, func(sq *selectQuery) any { return sq.aggCols[2].aggOrderBy[0] }},
		{"an ORDER BY item of another call", func(sq *selectQuery) { sq.aggCols[2].aggOrderBy = []antlrgen.IExpressionContext{sq.aggCols[0].aggExpr} }, func(sq *selectQuery) any { return sq.aggCols[0].aggExpr }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, sql)
			tc.mutate(sq)
			exprshadow.ExpectUnlocated(tc.site(sq))
			_, _, err := sq.aggColumns()
			requireNoAST(t, "aggColumns", err)
		})
	}
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		sq.block = nil
		exprshadow.ExpectUnlocated(sq.aggCols[0].aggExpr)
		_, _, err := sq.aggColumns()
		requireNoAST(t, "aggColumns", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := extractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.aggColumns()
		requireNoAST(t, "aggColumns", err)
	})
}
