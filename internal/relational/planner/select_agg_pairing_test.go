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
		doc.queries[span] = selectWithPaging(q, nil)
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

func TestAggregateLimitAbsentOrOnlyInAST(t *testing.T) {
	t.Parallel()
	const sql = "SELECT DISTINCT order_id FROM Order WHERE order_id > 0 ORDER BY order_id"
	query, st, doc := privateAggBlock(t, sql)
	md := buildTestMetaData(t)
	v := NewPlanVisitor(md)
	source := logical.NewScan("ORDER", "")
	span, ok := spanOfCtx(st)
	q, isSelect := doc.queries[span].(*ast.SelectQuery)
	if !ok || !isSelect || st.LimitClause() != nil {
		t.Fatal("expected a paired SELECT block without authored paging")
	}
	if _, paged := q.Limit(); paged {
		t.Fatal("the unpaged SELECT unexpectedly has AST paging")
	}
	op, err := v.VisitQuery(query)
	if err != nil || op == nil || findSort(op) == nil {
		t.Fatalf("the paired unpaged SELECT must plan: %v, %v", op, err)
	}
	if _, paged := op.(*logical.LogicalLimit); paged {
		t.Fatal("the unpaged SELECT emitted a LIMIT")
	}

	// With no authored paging, this reader is not responsible for diagnosing a missing SELECT.
	delete(doc.queries, span)
	if op, err := v.visitLimit(source, st); err != nil || op != source {
		t.Fatalf("unpaged LIMIT visitor without an AST block must remain a no-op: %v, %v", op, err)
	}

	_, pagedST, pagedDoc := privateAggBlock(t, sql+" LIMIT 5 OFFSET 2")
	pagedSpan, _ := spanOfCtx(pagedST)
	pagedQ, ok := pagedDoc.queries[pagedSpan].(*ast.SelectQuery)
	if !ok {
		t.Fatal("expected a paired paged SELECT block")
	}
	lc, ok := pagedQ.Limit()
	if !ok || lc.Limit() == nil || lc.Offset() == nil {
		t.Fatal("expected AST LIMIT and OFFSET to inject")
	}
	doc.queries[span] = selectWithPaging(q, &lc)
	registerAggPairingFault(t, siteLimit, st, st)
	op, err = NewPlanVisitor(md).VisitQuery(query)
	requireNoAST(t, "SELECT build with paging only in the AST", err)
	if op != nil {
		t.Errorf("the SELECT build emitted a plan instead of rejecting AST-only paging: %v", op)
	}
	if exprshadow.Enabled() && exprshadow.UnlocatedSeen(st) != 1 {
		t.Errorf("AST-only paging must report the block, got %d reports", exprshadow.UnlocatedSeen(st))
	}
}

func TestAggregateLimitPairedForms(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	for _, tc := range []struct {
		name, clause string
		offset       int64
	}{
		{"limit only", "LIMIT 5", 0},
		{"limit and offset", "LIMIT 5 OFFSET 2", 2},
		{"bound atoms after Unicode", "/* π🙂 */ LIMIT ? OFFSET $off|5,off=2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, args := splitStatementArgs("SELECT order_id FROM Order " + tc.clause)
			query, _, _ := privateAggBlock(t, sql)
			release, err := bindStatementParameters(query, args)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			op, err := NewPlanVisitor(md).VisitQuery(query)
			limit, ok := op.(*logical.LogicalLimit)
			if err != nil || !ok || limit.Limit != 5 || limit.Offset != tc.offset {
				t.Fatalf("paired limit did not reach the full plan: %v, %v", op, err)
			}
		})
	}
	if _, err := parser.Parse("SELECT order_id FROM Order LIMIT 2, 5"); err == nil {
		t.Fatal("the unsupported comma form was parsed")
	} else if code, _ := outcomeOf(err); code != "42601" {
		t.Fatalf("the unsupported comma form returned %v, want 42601", err)
	}
}

// selectWithPaging replaces only the LIMIT clause of a SELECT for fault injection.
func selectWithPaging(q *ast.SelectQuery, limit *ast.LimitClause) *ast.SelectQuery {
	return ast.NewSelectQuery(ast.SelectQueryParams{
		Distinct: q.Distinct(), Items: q.Items(), From: q.From(), Where: q.Where(),
		GroupBy: q.GroupBy(), Having: q.Having(), Qualify: q.Qualify(), OrderBy: q.OrderBy(),
		Limit: limit, Span: q.Pos(),
	})
}

// injectAggregateLimitAtoms replaces only the clause, leaving the span index of its original atoms intact.
func injectAggregateLimitAtoms(t *testing.T, st *antlrgen.SimpleTableContext, doc *astDoc, mutate func(*ast.LimitClauseParams)) {
	t.Helper()
	span, ok := spanOfCtx(st)
	q, isSelect := doc.queries[span].(*ast.SelectQuery)
	if !ok || !isSelect {
		t.Fatal("the SELECT block was not paired before injection")
	}
	clause, ok := q.Limit()
	legacy, s := st.LimitClause(), astStateOf(st)
	if !ok || legacy == nil || s == nil || legacy.GetLimit() == nil || clause.Limit() == nil ||
		pairedExpr(s, legacy.GetLimit()) != clause.Limit() {
		t.Fatal("the LIMIT atom was not paired before injection")
	}
	offset := legacy.GetOffset()
	if (offset == nil) != (clause.Offset() == nil) || (offset != nil && pairedExpr(s, offset) != clause.Offset()) {
		t.Fatal("the OFFSET atom was not paired before injection")
	}
	params := ast.LimitClauseParams{Limit: clause.Limit(), Offset: clause.Offset(), Span: clause.Pos()}
	mutate(&params)
	limit := ast.NewLimitClause(params)
	doc.queries[span] = selectWithPaging(q, &limit)
	cls, err := classifyBlock(st, nil)
	if err != nil || len(cls.selectSlots) != 1 {
		t.Fatalf("the SELECT list must still classify: %v, %v", cls, err)
	}
}

func TestAggregateLimitAtomPairingFailsClosed(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	for _, tc := range []struct {
		name, clause string
		mutate       func(antlrgen.ILimitClauseContext, *ast.LimitClauseParams)
		site         func(antlrgen.ILimitClauseContext) antlr.Tree
		wantLimit    int64
	}{
		{
			"missing LIMIT atom", "LIMIT 5 OFFSET 2",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Limit = nil },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetLimit() },
			-1,
		},
		{
			"wrong LIMIT atom", "LIMIT 5 OFFSET 2",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Limit = p.Offset },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetLimit() },
			-1,
		},
		{
			"wrong LIMIT atom with the same spelling", "LIMIT 5 OFFSET 5",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Limit = p.Offset },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetLimit() },
			-1,
		},
		{
			"missing required parse-tree LIMIT atom", "LIMIT 5",
			func(c antlrgen.ILimitClauseContext, _ *ast.LimitClauseParams) { c.SetLimit(nil) },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c },
			-1,
		},
		{
			"missing OFFSET atom", "LIMIT 5 OFFSET 2",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Offset = nil },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetOffset() },
			5,
		},
		{
			"wrong OFFSET atom with the same spelling", "/* π🙂 */ LIMIT 5 OFFSET 5",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Offset = p.Limit },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetOffset() },
			5,
		},
		{
			"replacement OFFSET atom with the same span", "LIMIT 5 OFFSET 2",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) {
				off := p.Offset.(*ast.LiteralExpr)
				p.Offset = ast.NewLiteralExpr(ast.LiteralExprParams{Kind: off.Kind(), NumText: off.NumText(), Span: off.Pos()})
			},
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c.GetOffset() },
			5,
		},
		{
			"unexpected OFFSET atom", "LIMIT 5",
			func(_ antlrgen.ILimitClauseContext, p *ast.LimitClauseParams) { p.Offset = p.Limit },
			func(c antlrgen.ILimitClauseContext) antlr.Tree { return c },
			5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, st, doc := privateAggBlock(t, "SELECT order_id FROM Order "+tc.clause)
			injectAggregateLimitAtoms(t, st, doc, func(p *ast.LimitClauseParams) { tc.mutate(st.LimitClause(), p) })
			reported := tc.site(st.LimitClause())
			registerAggPairingFault(t, siteLimit, st, reported)
			limit, offset, err := parseLimitClause(st)
			requireNoAST(t, "reader with an unpaired atom", err)
			if limit != tc.wantLimit || offset != 0 {
				t.Errorf("the reader resolved the wrong atoms before failing: (%d, %d)", limit, offset)
			}
			op, err := NewPlanVisitor(md).VisitQuery(query)
			requireNoAST(t, "SELECT build with an unpaired atom", err)
			if op != nil {
				t.Error("an unpaired LIMIT/OFFSET reached the plan")
			}
			if exprshadow.Enabled() && exprshadow.UnlocatedSeen(reported) != 2 {
				t.Errorf("the reader and SELECT build must both report the faulty site, got %d reports", exprshadow.UnlocatedSeen(reported))
			}
		})
	}
}

func TestAggregateInvalidLimitWinsOverUnpairedOffset(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	for _, tc := range []struct {
		name   string
		mutate func(*ast.LimitClauseParams)
	}{
		{"missing OFFSET", func(p *ast.LimitClauseParams) { p.Offset = nil }},
		{"wrong OFFSET", func(p *ast.LimitClauseParams) { p.Offset = p.Limit }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, st, doc := privateAggBlock(t, "SELECT order_id FROM Order LIMIT 0.5 OFFSET 2")
			injectAggregateLimitAtoms(t, st, doc, tc.mutate)
			const message = "LIMIT/OFFSET value must be an integer literal, got \"0.5\""
			limit, offset, err := parseLimitClause(st)
			if code, got := outcomeOf(err); code != "42601" || got != message || limit != -1 || offset != 0 {
				t.Errorf("the invalid LIMIT must win: (%d, %d), %s %q", limit, offset, code, got)
			}
			op, err := NewPlanVisitor(md).VisitQuery(query)
			if code, got := outcomeOf(err); code != "42601" || got != message || op != nil {
				t.Errorf("the invalid LIMIT must win in the full plan: %v, %s %q", op, code, got)
			}
		})
	}
}

func TestAggregateLimitReadOnceWithOrWithoutStarWitness(t *testing.T) {
	// Keep this test serial: the planner's two observers are package-wide.
	md := buildTestMetaData(t)
	for _, tc := range []struct {
		name          string
		observeStar   bool
		wantWitnesses int
	}{
		{"witness disabled", false, 0},
		{"witness active", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, st, _ := privateAggBlock(t, "SELECT * FROM Order LIMIT 5 OFFSET 2")
			oldAgg, oldStar := aggObserver.Load(), starObserver.Load()
			t.Cleanup(func() {
				aggObserver.Store(oldAgg)
				starObserver.Store(oldStar)
			})
			reads, witnesses := 0, 0
			read := func(site aggSite, tree antlr.Tree, result aggRead) {
				if site == siteLimit && tree == st {
					reads++
				}
				if oldAgg != nil {
					(*oldAgg)(site, tree, result)
				}
			}
			aggObserver.Store(&read)
			starObserver.Store(nil)
			if tc.observeStar {
				witness := func(x starExpansion) {
					if x.before.block != nil && x.before.block.ctx == st {
						witnesses++
						if x.before.limit != 5 || x.before.offset != 2 {
							t.Errorf("star witness got LIMIT/OFFSET (%d, %d), want (5, 2)", x.before.limit, x.before.offset)
						}
					}
					if oldStar != nil {
						(*oldStar)(x)
					}
				}
				starObserver.Store(&witness)
			}
			op, err := NewPlanVisitor(md).VisitQuery(query)
			if limit, ok := op.(*logical.LogicalLimit); err != nil || !ok || limit.Limit != 5 || limit.Offset != 2 {
				t.Fatalf("the SELECT build lost LIMIT/OFFSET: %v, %v", op, err)
			}
			if reads != 1 || witnesses != tc.wantWitnesses {
				t.Errorf("got %d reads and %d witnesses, want 1 read and %d witnesses", reads, witnesses, tc.wantWitnesses)
			}
		})
	}
}

func aggregateUnionRightBlock(t *testing.T, q antlrgen.IQueryContext) *antlrgen.SimpleTableContext {
	t.Helper()
	set, ok := q.QueryExpressionBody().(*antlrgen.SetQueryContext)
	if !ok {
		t.Fatal("expected a set query")
	}
	term, ok := set.GetRight().(*antlrgen.QueryTermDefaultContext)
	if !ok {
		t.Fatal("expected a simple right leg")
	}
	right, ok := term.QueryTerm().(*antlrgen.SimpleTableContext)
	if !ok || right.LimitClause() == nil || right.LimitClause().GetOffset() == nil {
		t.Fatal("expected the right leg to own the authored LIMIT/OFFSET")
	}
	return right
}

func TestAggregateLiftedUnionRejectsAnUnpairedOffset(t *testing.T) {
	// Keep this test serial: the aggregate observer is shared with the whole-binary oracle.
	const sql = "SELECT id FROM t UNION ALL SELECT id FROM t LIMIT 5 OFFSET 2"
	_, md := newLoggingGenerator(t, orderByExactMetadataDDL, &captureLogger{})
	q, _, doc := privateAggBlock(t, sql)
	right := aggregateUnionRightBlock(t, q)
	op, err := NewPlanVisitor(md).VisitQuery(q)
	limit, ok := op.(*logical.LogicalLimit)
	if err != nil || !ok || limit.Limit != 5 || limit.Offset != 2 {
		t.Fatalf("paired UNION must lift LIMIT 5 OFFSET 2, got %v, %v", op, err)
	}
	union, ok := limit.Input.(*logical.LogicalUnion)
	if !ok || len(union.Inputs) != 2 {
		t.Fatalf("paired pagination must cover both UNION legs, got %v", limit.Input)
	}
	if _, ok := union.Inputs[1].(*logical.LogicalLimit); ok {
		t.Fatal("paired pagination must not also cap the right leg")
	}
	for _, paired := range []struct {
		name string
		read func() (*selectQuery, error)
	}{
		{"classifySelectBlock", func() (*selectQuery, error) { return NewPlanVisitor(md).classifySelectBlock(right) }},
		{"extractFromSimpleTableWithStar", func() (*selectQuery, error) { return extractFromSimpleTableWithStar(right, nil) }},
	} {
		sq, err := paired.read()
		if err != nil || sq == nil || sq.limit != 5 || sq.offset != 2 {
			t.Fatalf("%s did not retain paired LIMIT/OFFSET: %v, %v", paired.name, sq, err)
		}
	}

	injectAggregateLimitAtoms(t, right, doc, func(p *ast.LimitClauseParams) { p.Offset = nil })
	fault := right.LimitClause().GetOffset()
	registerAggPairingFault(t, siteLimit, right, fault)
	original := aggObserver.Load()
	var reads []aggRead
	observe := func(site aggSite, tree antlr.Tree, result aggRead) {
		if original != nil {
			(*original)(site, tree, result)
		}
		if site == siteLimit && tree == right {
			reads = append(reads, result)
		}
	}
	aggObserver.Store(&observe)
	t.Cleanup(func() { aggObserver.Store(original) })
	for _, consumer := range []struct {
		name  string
		build func() (bool, error)
	}{
		{"classifySelectBlock", func() (bool, error) {
			sq, err := NewPlanVisitor(md).classifySelectBlock(right)
			return sq != nil, err
		}},
		{"extractFromSimpleTableWithStar", func() (bool, error) {
			sq, err := extractFromSimpleTableWithStar(right, nil)
			return sq != nil, err
		}},
		{"lifted UNION build", func() (bool, error) {
			op, err := NewPlanVisitor(md).VisitQuery(q)
			return op != nil, err
		}},
	} {
		t.Run(consumer.name, func(t *testing.T) {
			reads = reads[:0]
			before := exprshadow.UnlocatedSeen(fault)
			built, err := consumer.build()
			requireNoAST(t, consumer.name, err)
			if len(reads) != 1 {
				t.Fatalf("the right LIMIT reader must run exactly once, got %d reads", len(reads))
			}
			read := reads[0]
			if built || err != read.err || read.limit != 5 || read.offset != 0 {
				t.Errorf("consumer must forward the right reader's error after resolving only LIMIT: built=%t, err=%v, read=%+v", built, err, read)
			}
			if reported := exprshadow.UnlocatedSeen(fault) - before; exprshadow.Enabled() && reported != 1 {
				t.Errorf("right OFFSET missing AST reported %d times, want one", reported)
			}
		})
	}
}

func TestAggregateLiftedUnionChecksLimitBeforeUnpairedOffset(t *testing.T) {
	t.Parallel()
	const sql = "SELECT id FROM t UNION ALL SELECT id FROM t LIMIT 0.5 OFFSET 2"
	_, md := newLoggingGenerator(t, orderByExactMetadataDDL, &captureLogger{})
	q, _, doc := privateAggBlock(t, sql)
	right := aggregateUnionRightBlock(t, q)
	injectAggregateLimitAtoms(t, right, doc, func(p *ast.LimitClauseParams) { p.Offset = nil })
	op, err := NewPlanVisitor(md).VisitQuery(q)
	const message = "LIMIT/OFFSET value must be an integer literal, got \"0.5\""
	if code, got := outcomeOf(err); op != nil || code != "42601" || got != message {
		t.Errorf("the UNION's invalid LIMIT must win: plan=%v, err=%s %q", op, code, got)
	}
}
