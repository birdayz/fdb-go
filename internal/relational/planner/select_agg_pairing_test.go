package planner

import (
	"sync"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/logical"
	api "fdb.dev/internal/relational/relapi"
)

type injectedAggPairingFault struct {
	site aggSite
	tree antlr.Tree
}

var injectedAggPairingFaults sync.Map

func registerAggPairingFault(t *testing.T, site aggSite, tree antlr.Tree, reportedSite any) {
	t.Helper()
	key := injectedAggPairingFault{site, tree}
	if _, loaded := injectedAggPairingFaults.LoadOrStore(key, struct{}{}); loaded {
		t.Fatal("this reader and tree already have an injected pairing fault")
	}
	t.Cleanup(func() { injectedAggPairingFaults.Delete(key) })
	exprshadow.ExpectUnlocated(reportedSite)
}

// isInjectedAggPairingFault allows an intentional no-AST error only at the tested reader and tree.
func isInjectedAggPairingFault(site aggSite, tree antlr.Tree, err error) bool {
	if internalWalkError(err) == nil {
		return false
	}
	_, injected := injectedAggPairingFaults.Load(injectedAggPairingFault{site, tree})
	return injected
}

func TestInjectedAggPairingFaultScope(t *testing.T) {
	t.Parallel()
	st := parsedBlock(t, "SELECT 1 LIMIT 2")
	other := parsedBlock(t, "SELECT 1 LIMIT 2")
	fault := errNoAST("a block")
	if isInjectedAggPairingFault(siteLimit, st, fault) {
		t.Fatal("an unregistered no-AST error was exempted")
	}
	t.Run("registered reader and tree", func(t *testing.T) {
		registerAggPairingFault(t, siteLimit, st, st)
		if !isInjectedAggPairingFault(siteLimit, st, fault) {
			t.Fatal("the registered no-AST error was not recognized")
		}
		if isInjectedAggPairingFault(siteColumnName, st, fault) || isInjectedAggPairingFault(siteLimit, other, fault) {
			t.Error("an unrelated site or tree was exempted")
		}
		if isInjectedAggPairingFault(siteLimit, st, nil) ||
			isInjectedAggPairingFault(siteLimit, st, api.NewError(api.ErrCodeInternalError, "unrelated internal error")) {
			t.Error("a missing or unrelated error was exempted")
		}
	})
	if isInjectedAggPairingFault(siteLimit, st, fault) {
		t.Fatal("the exemption outlived its subtest")
	}
}

// privateAggBlock uses a fresh AST document so fault injection never changes a cached tree.
func privateAggBlock(t *testing.T, sql string) (antlrgen.IQueryContext, *antlrgen.SimpleTableContext, *astDoc) {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	doc := &astDoc{kind: astStatement, text: sql}
	parser.Attach(root.GetStart().GetInputStream(), &astState{top: root, doc: doc})
	doc.index()
	st := simpleTablesOf(root)[0]
	query := root.Statements().AllStatement()[0].SelectStatement().Query()
	return query, st, doc
}

func TestAggregateOrderByConsumersRejectAnUnpairedKey(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	_, st, doc := privateAggBlock(t, "SELECT order_id FROM Order ORDER BY order_id + 1")
	v := NewPlanVisitor(md)
	fs, cls, _, err := v.classifySimpleTable(st)
	if err != nil {
		t.Fatal(err)
	}
	source, err := v.visitSimpleTableSource(st, fs)
	if err != nil || source == nil {
		t.Fatalf("FROM plan: %v, %v", source, err)
	}
	sq := selectQueryFromClassification(cls, fs)
	op, err := v.visitSimpleTableClauses(source, st, cls, fs)
	if err != nil {
		t.Fatalf("paired ORDER BY: %v", err)
	}
	sort := findSort(op)
	if sort == nil || len(sort.Keys) != 1 || sort.Keys[0].Expr != "order_id + 1" {
		t.Fatalf("the paired computed expression did not use the normal fallback: %v", sort)
	}
	if err := validateNamedSortColumns(sq); err != nil {
		t.Fatalf("named-key validation rejected a paired computed key: %v", err)
	}

	ctx := st.OrderByClause().AllOrderByExpression()[0].Expression()
	span, ok := spanOfCtx(ctx)
	if !ok || doc.exprs[span] == nil {
		t.Fatal("the ORDER BY expression was not paired before injection")
	}
	delete(doc.exprs, span)
	registerAggPairingFault(t, siteColumnName, ctx, ctx)
	op, err = v.visitSimpleTableClauses(source, st, cls, fs)
	requireNoAST(t, "SELECT clause build with unpaired ORDER BY", err)
	if op != nil {
		t.Error("the visitor emitted a plan instead of rejecting an unpaired ORDER BY key")
	}
	requireNoAST(t, "duplicate-name validation of unpaired ORDER BY", validateNamedSortColumns(sq))
}

func TestAggregateOrderByBuildRejectsAnUnpairedKey(t *testing.T) {
	// Keep this test serial: the list observer is shared with the whole-binary oracle.
	const sql = "SELECT order_id FROM Order ORDER BY order_id + 1"
	md := buildTestMetaData(t)
	control, _, _ := privateAggBlock(t, sql)
	op, err := NewPlanVisitor(md).VisitQuery(control)
	if err != nil || op == nil || findSort(op) == nil {
		t.Fatalf("the paired SELECT build lost ORDER BY: %v, %v", op, err)
	}

	query, st, doc := privateAggBlock(t, sql)
	ctx := st.OrderByClause().AllOrderByExpression()[0].Expression()
	span, ok := spanOfCtx(ctx)
	if !ok || doc.exprs[span] == nil {
		t.Fatal("the ORDER BY expression was not paired before injection")
	}
	registerAggPairingFault(t, siteColumnName, ctx, ctx)
	previous := listObserver.Load()
	injected := false
	observe := func(block *antlrgen.SimpleTableContext, expand starExpander, classify func(starExpander) (*selectClassification, error)) (*selectClassification, error) {
		var cls *selectClassification
		var err error
		if previous == nil {
			cls, err = classify(expand)
		} else {
			cls, err = (*previous)(block, expand, classify)
		}
		if block == st && err == nil && len(cls.selectSlots) == 1 {
			delete(doc.exprs, span)
			injected = true
		}
		return cls, err
	}
	listObserver.Store(&observe)
	t.Cleanup(func() { listObserver.Store(previous) })
	op, err = NewPlanVisitor(md).VisitQuery(query)
	if !injected {
		t.Fatal("the fault was not injected after successful SELECT-list classification")
	}
	requireNoAST(t, "SELECT build without a paired ORDER BY key", err)
	if op != nil {
		t.Error("the SELECT build emitted a plan instead of rejecting an unpaired ORDER BY key")
	}
}

func TestAggregateNamedSortChecksDuplicateBeforeLaterFault(t *testing.T) {
	t.Parallel()
	_, st, doc := privateAggBlock(t, "SELECT order_id FROM Order ORDER BY order_id, order_id, order_id + 1")
	cls, err := classifyBlock(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := cls.orderBy[2].rawExpr
	span, ok := spanOfCtx(ctx)
	if !ok || doc.exprs[span] == nil {
		t.Fatal("the third key was not paired before injection")
	}
	delete(doc.exprs, span)
	code, message := outcomeOf(validateNamedSortColumns(selectQueryFromClassification(cls, nil)))
	if code != string(api.ErrCodeColumnAlreadyExists) || message != "duplicate column \"ORDER_ID\" in ORDER BY" {
		t.Fatalf("the earlier duplicate must win: %s %q", code, message)
	}
}

func TestAggregateLimitVisitorRejectsAClauseWithoutAPair(t *testing.T) {
	t.Parallel()
	const sql = "SELECT order_id FROM Order LIMIT 5 OFFSET 2"
	md := buildTestMetaData(t)
	query, st, doc := privateAggBlock(t, sql)
	v := NewPlanVisitor(md)
	source := logical.NewScan("ORDER", "")
	withLimit, err := v.visitLimit(source, st)
	if limit, ok := withLimit.(*logical.LogicalLimit); err != nil || !ok || limit.Limit != 5 || limit.Offset != 2 {
		t.Fatalf("the paired LIMIT/OFFSET did not wrap the operator: %v, %v", withLimit, err)
	}
	built, err := v.VisitQuery(query)
	if limit, ok := built.(*logical.LogicalLimit); err != nil || !ok || limit.Limit != 5 || limit.Offset != 2 {
		t.Fatalf("the paired SELECT build lost LIMIT/OFFSET: %v, %v", built, err)
	}
	span, ok := spanOfCtx(st)
	q, isSelect := doc.queries[span].(*ast.SelectQuery)
	if !ok || !isSelect {
		t.Fatal("the SELECT block was not paired before injection")
	}

	t.Run("missing block", func(t *testing.T) {
		delete(doc.queries, span)
		registerAggPairingFault(t, siteLimit, st, st)
		op, err := v.visitLimit(source, st)
		requireNoAST(t, "LIMIT visitor without a paired block", err)
		if op != nil {
			t.Error("the LIMIT visitor emitted a plan for an unpaired block")
		}
	})

	t.Run("intact SELECT list without a paired LIMIT", func(t *testing.T) {
		doc.queries[span] = ast.NewSelectQuery(ast.SelectQueryParams{Items: q.Items(), From: q.From(), Span: q.Pos()})
		cls, err := classifyBlock(st, nil)
		if err != nil || len(cls.selectSlots) != 1 {
			t.Fatalf("the SELECT list must still classify: %v, %v", cls, err)
		}
		registerAggPairingFault(t, siteLimit, st, st.LimitClause())
		op, err := v.visitLimit(source, st)
		requireNoAST(t, "LIMIT visitor without a paired clause", err)
		if op != nil {
			t.Error("the LIMIT visitor emitted a plan for an unpaired clause")
		}
		op, err = NewPlanVisitor(md).VisitQuery(query)
		requireNoAST(t, "SELECT build without a paired LIMIT", err)
		if op != nil {
			t.Error("the SELECT build emitted a plan instead of rejecting its unpaired LIMIT")
		}
	})
}
