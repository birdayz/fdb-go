package planner

import (
	"errors"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/recordlayer"
)

func TestInsertSelectRejectsAnUnpairedOffset(t *testing.T) {
	// Serial: the paging observer is shared with the aggregate oracle.
	md, err := harnessMetaData(pagedAggregateDDL)
	if err != nil {
		t.Fatal(err)
	}
	const pairingMessage = "the planner has no AST node: its parse tree and the AST disagree on the text"
	for _, tc := range []struct {
		name, target, code, message string
		reuseLimitAsOffset          bool
	}{
		{name: "paired", target: "dst"},
		{name: "unpaired", target: "dst", code: "XX000", message: pairingMessage},
		{name: "wrong OFFSET parameter", target: "dst", code: "XX000", message: pairingMessage, reuseLimitAsOffset: true},
		{name: "column list precedes body", target: "dst(id, total)", code: "0AF00", message: "setting column ordering for insert with select is not supported"},
		{name: "missing target precedes column list and body", target: "missing_dst(id, total)", code: "42F01", message: "Unknown table MISSING_DST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql, args := splitStatementArgs("INSERT INTO " + tc.target + " " + pagedAggregateSource + aggregatePaging + "|3,2,1")
			root, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			// Use a private document and connection cache so Generator.Plan still
			// binds every authored parameter without editing a shared document.
			doc := &astDoc{kind: astStatement, text: sql}
			parser.Attach(root.GetStart().GetInputStream(), &astState{top: root, doc: doc})
			doc.index()
			st := insertSelectSimpleTable(root.Statements().AllStatement()[0].DmlStatement().InsertStatement())
			if st == nil || st.LimitClause() == nil || st.LimitClause().GetOffset() == nil {
				t.Fatal("expected the INSERT source to own the authored LIMIT/OFFSET")
			}
			fault := st.LimitClause().GetOffset()
			wantOffset, readCode, readMessage := int64(1), "", ""
			if tc.code != "" {
				span, ok := spanOfCtx(st)
				q, isSelect := doc.queries[span].(*ast.SelectQuery)
				if !ok || !isSelect {
					t.Fatal("the INSERT source was not paired before injection")
				}
				page, ok := q.Limit()
				if !ok || page.Limit() == nil || page.Offset() == nil {
					t.Fatal("the INSERT source LIMIT/OFFSET was not paired before injection")
				}
				params := ast.LimitClauseParams{Limit: page.Limit(), Span: page.Pos()}
				if tc.reuseLimitAsOffset {
					limitParam, limitOK := page.Limit().(*ast.ParamExpr)
					offsetParam, offsetOK := page.Offset().(*ast.ParamExpr)
					if !limitOK || !offsetOK || limitParam.Pos().Start.Offset == offsetParam.Pos().Start.Offset {
						t.Fatal("expected distinct LIMIT/OFFSET parameters before injection")
					}
					// Leave the span index intact: a wrong-slot lookup would bind OFFSET to 2.
					params.Offset = limitParam
				}
				limit := ast.NewLimitClause(params)
				doc.queries[span] = selectWithPaging(q, &limit)
				registerAggPairingFault(t, siteLimit, st, fault)
				wantOffset, readCode, readMessage = 0, "XX000", pairingMessage
			}

			previous := aggObserver.Load()
			var reads []aggRead
			observe := func(site aggSite, tree antlr.Tree, read aggRead) {
				if site == siteLimit && tree == st {
					reads = append(reads, read)
				}
				if previous != nil {
					(*previous)(site, tree, read)
				}
			}
			aggObserver.Store(&observe)
			t.Cleanup(func() { aggObserver.Store(previous) })

			// A non-nil DB selects the real DML planner; this schema needs no store reads.
			conn := &stubConn{md: md, sess: &session.Session{DB: &recordlayer.FDBDatabase{}}}
			conn.parses.trees = map[string]*parsedStatement{sql: {root: root}}
			t.Cleanup(func() {
				for _, release := range conn.releaseParams {
					release()
				}
			})
			g := NewGenerator(conn.failOnIOHooks(t))
			g.SetArgs(args)
			plan, err := g.Plan(t.Context(), sql)

			if len(reads) == 0 {
				t.Fatal("the planner never read paging for the INSERT source")
			}
			t.Logf("INSERT source LIMIT/OFFSET reads: %d", len(reads))
			for i, read := range reads {
				code, message := outcomeOf(read.err)
				if read.limit != 2 || read.offset != wantOffset || code != readCode || message != readMessage {
					t.Errorf("INSERT source paging read %d = (%d, %d), %s %q; want (2, %d), %s %q", i+1, read.limit, read.offset, code, message, wantOffset, readCode, readMessage)
				}
			}
			if code, message := outcomeOf(err); code != tc.code || message != tc.message {
				t.Errorf("INSERT returned %s %q; want %s %q", code, message, tc.code, tc.message)
			}
			if tc.code != "" {
				if plan != nil {
					t.Errorf("INSERT returned a plan with its error: %T", plan)
				}
				if seen := exprshadow.UnlocatedSeen(fault); exprshadow.Enabled() && seen != len(reads) {
					t.Errorf("authored OFFSET atom reported %d times, want once per read (%d)", seen, len(reads))
				}
				if tc.code == "XX000" && !errors.Is(err, reads[len(reads)-1].err) {
					t.Errorf("INSERT did not forward the last source paging fault: %v", err)
				}
				return
			}
			physical, ok := plan.(*cascadesPlan)
			if !ok || physical == nil {
				t.Fatalf("expected an executable Cascades plan, got %T (%v)", plan, plan)
			}
			insert, ok := physical.PhysicalPlan.(*plans.RecordQueryInsertPlan)
			if !ok || insert == nil || insert.GetTargetRecordType() != "DST" {
				t.Fatalf("expected a physical insert into DST, got %v", physical.PhysicalPlan)
			}
			inner := insert.GetInner()
			page, ok := inner.(*plans.RecordQueryLimitPlan)
			if !ok || page == nil || page.GetLimit() != 2 || page.GetOffset() != 1 {
				t.Fatalf("expected the insert source to have LIMIT 2 OFFSET 1, got %v", inner)
			}
		})
	}
}
