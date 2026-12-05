package planner

import (
	"reflect"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/logical"
)

func TestAggregateLiftedUnionRejectsAnUnpairedOrderByKey(t *testing.T) {
	// Serial: both observers are shared with the whole-binary oracles.
	const sql = "SELECT id, v FROM t UNION ALL SELECT id AS right_id, v AS right_v FROM t r ORDER BY r.v DESC NULLS FIRST, r.id"
	_, md := newLoggingGenerator(t, orderByExactMetadataDDL, &captureLogger{})
	control, _, _ := privateAggBlock(t, sql)
	op, err := NewPlanVisitor(md).VisitQuery(control)
	if err != nil {
		t.Fatalf("paired UNION: %v", err)
	}
	sort, ok := op.(*logical.LogicalSort)
	if !ok {
		t.Fatalf("paired UNION must have an outer sort, got %T", op)
	}
	if union, ok := sort.Input.(*logical.LogicalUnion); !ok || len(union.Inputs) != 2 || findSort(union) != nil {
		t.Fatalf("paired sort must cover two unsorted UNION branches, got %v", sort.Input)
	}
	want := []logical.SortKey{
		{Expr: "R.V", Dir: logical.SortDesc, NullsFirst: true, Pos: 2, Bare: "V", Qualifier: "R", Qualified: true, Segs: []string{"R", "V"}},
		{Expr: "R.ID", Dir: logical.SortAsc, NullsFirst: true, Pos: 1, Bare: "ID", Qualifier: "R", Qualified: true, Segs: []string{"R", "ID"}},
	}
	if !reflect.DeepEqual(sort.Keys, want) {
		t.Fatalf("paired lifted keys = %#v, want %#v", sort.Keys, want)
	}

	q, _, doc := privateAggBlock(t, sql)
	set := q.QueryExpressionBody().(*antlrgen.SetQueryContext)
	right := set.GetRight().(*antlrgen.QueryTermDefaultContext).QueryTerm().(*antlrgen.SimpleTableContext)
	exprs := right.OrderByClause().AllOrderByExpression()
	first, fault := exprs[0].Expression(), exprs[1].Expression()
	span, ok := spanOfCtx(fault)
	if !ok || doc.exprs[span] == nil {
		t.Fatal("right ORDER BY key was not paired before injection")
	}
	registerAggPairingFault(t, siteColumnName, fault, fault)

	// Strip/lift consumes the already classified fields, then clears the right
	// block's ORDER BY before building it. The next name read must be the one
	// after the lifted sort's left-output ordinal lookup, not a clause walk.
	originalList := listObserver.Load()
	injected := false
	observeList := func(st *antlrgen.SimpleTableContext, expand starExpander, classify func(starExpander) (*selectClassification, error)) (*selectClassification, error) {
		var cls *selectClassification
		var err error
		if originalList == nil {
			cls, err = classify(expand)
		} else {
			cls, err = (*originalList)(st, expand, classify)
		}
		if st == right && err == nil {
			if injected || len(cls.orderBy) != 2 || cls.orderBy[0].rawExpr != first || cls.orderBy[1].rawExpr != fault ||
				cls.orderBy[1].colName != "R.ID" || cls.orderBy[1].pos != 0 || !reflect.DeepEqual(cls.orderBy[1].segs, []string{"R", "ID"}) {
				t.Fatalf("right leg did not classify the two named keys before injection: %+v", cls.orderBy)
			}
			delete(doc.exprs, span)
			injected = true
		}
		return cls, err
	}
	listObserver.Store(&observeList)
	t.Cleanup(func() { listObserver.Store(originalList) })

	originalAgg := aggObserver.Load()
	var names []antlr.Tree
	var faultErr error
	observeAgg := func(site aggSite, tree antlr.Tree, result aggRead) {
		if originalAgg != nil {
			(*originalAgg)(site, tree, result)
		}
		if site != siteColumnName || (tree != first && tree != fault) {
			return
		}
		names = append(names, tree)
		if tree == first && (result.err != nil || result.text != "R.V") {
			t.Fatalf("first lifted name = %q, %v; want R.V", result.text, result.err)
		}
		if tree == fault {
			faultErr = result.err
		}
	}
	aggObserver.Store(&observeAgg)
	t.Cleanup(func() { aggObserver.Store(originalAgg) })

	op, err = NewPlanVisitor(md).VisitQuery(q)
	if !injected || doc.exprs[span] != nil || !reflect.DeepEqual(names, []antlr.Tree{first, fault}) {
		t.Fatalf("expected the injected right key to reach the late name reader in order; injected=%v, reads=%v", injected, names)
	}
	requireNoAST(t, "lifted UNION right ORDER BY name", faultErr)
	if op != nil || err != faultErr {
		t.Fatalf("UNION did not forward its late name error: plan=%v, err=%v, want nil and %v", op, err, faultErr)
	}
	if exprshadow.Enabled() && exprshadow.UnlocatedSeen(fault) != 1 {
		t.Fatalf("right ORDER BY missing AST reported %d times, want one", exprshadow.UnlocatedSeen(fault))
	}
}
