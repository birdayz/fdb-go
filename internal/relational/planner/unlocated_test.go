package planner

import (
	"errors"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	api "fdb.dev/internal/relational/relapi"
)

// parseWithoutAST parses sql as a statement whose AST is the AST of the text
// astText, so that the expressions of the tree that astText does not span are not
// located. Every node of the tree is declared to the harness as expected to be
// unlocated.
func parseWithoutAST(t *testing.T, sql, astText string) antlrgen.IRootContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	parser.Attach(root.GetStart().GetInputStream(), &astState{top: root, doc: docFor(astStatement, astText)})
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		exprshadow.ExpectUnlocated(n)
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(root)
	return root
}

// parseWithoutQueryContexts parses sql as a statement whose AST is its own, but
// whose parse tree for the reverse locator is the tree of another text, so that
// no AST query of the statement has a query context. Every AST query is declared
// to the harness as expected to be unlocated.
func parseWithoutQueryContexts(t *testing.T, sql string) antlrgen.IRootContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	other, err := parser.Parse("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	doc := docFor(astStatement, sql)
	parser.Attach(root.GetStart().GetInputStream(), &astState{top: other, doc: doc})
	doc.index()
	if len(doc.queryKeys) < 2 {
		t.Fatalf("%q has %d AST queries, want a subquery in it", sql, len(doc.queryKeys))
	}
	for q := range doc.queryKeys {
		exprshadow.ExpectUnlocated(q)
	}
	return root
}

func selectOf(t *testing.T, root antlrgen.IRootContext) *selectQuery {
	t.Helper()
	sq, err := extractSelectParts(root.Statements().AllStatement()[0].SelectStatement())
	if err != nil {
		t.Fatal(err)
	}
	return sq
}

func requireNoAST(t *testing.T, what string, err error) {
	t.Helper()
	var apiErr *api.Error
	if internalWalkError(err) == nil || !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
		t.Errorf("%s: error %v, want the internal no-AST error", what, err)
	}
}

// The best-effort WHERE builders decline a shape they cannot walk, but a WHERE
// the planner cannot locate in the AST is its own defect: they return it.
func TestWhereBuildersReturnAnUnlocatableContext(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	const joined = "SELECT * FROM Order o JOIN Customer c ON o.order_id = c.customer_id WHERE o.price > 5"
	plain := parseSelect(t, "SELECT * FROM Order WHERE price > 5")
	if pred, ok, err := buildWherePredicate(md, defaultEmbeddedTemplate, plain, plain.whereExpr); pred == nil || !ok || err != nil {
		t.Fatalf("the control WHERE did not build: %v %v %v", pred, ok, err)
	}

	sq := selectOf(t, parseWithoutAST(t, "SELECT * FROM Order WHERE price > 5", "SELECT * FROM Order"))
	_, ok, err := buildWherePredicate(md, defaultEmbeddedTemplate, sq, sq.whereExpr)
	requireNoAST(t, "table", err)
	if ok {
		t.Error("table: a predicate was built")
	}
	_, _, err = buildWherePredicateForTable(md, sq.tableName, sq.tableAlias, sq.sourceSegments, sq.whereExpr)
	requireNoAST(t, "table, the unmapped entry", err)

	sq = selectOf(t, parseWithoutAST(t, joined, joined[:strings.Index(joined, " WHERE")]))
	_, _, err = buildWherePredicate(md, defaultEmbeddedTemplate, sq, sq.whereExpr)
	requireNoAST(t, "join", err)
	_, _, err = buildWherePredicateForJoinsWithCTEScopes(md, defaultEmbeddedTemplate, sq, sq.whereExpr, map[string]semantic.ScopeSource{})
	requireNoAST(t, "join with CTE scopes", err)

	sq = selectOf(t, parseWithoutAST(t, "SELECT V.A FROM VALUES (1), (2) AS V (A) WHERE V.A > 1", "SELECT V.A FROM VALUES (1), (2) AS V (A)"))
	if !selectHasInlineValuesSource(sq) || sq.whereExpr == nil || buildSelectScope(sq, md, defaultEmbeddedTemplate, nil) == nil {
		t.Fatalf("the inline VALUES source: %v, WHERE %v, scope %v", selectHasInlineValuesSource(sq), sq.whereExpr, buildSelectScope(sq, md, defaultEmbeddedTemplate, nil))
	}
	_, _, err = buildWherePredicate(md, defaultEmbeddedTemplate, sq, sq.whereExpr)
	requireNoAST(t, "inline VALUES", err)

	// The rows of the VALUES source are what has no AST node: the scope cannot be
	// built, and the WHERE builders return that rather than decline.
	sq = selectOf(t, parseWithoutAST(t, "SELECT V.A FROM VALUES (1), (2) AS V (A) WHERE V.A > 1", "SELECT 1"))
	_, ok, err = buildWherePredicate(md, defaultEmbeddedTemplate, sq, sq.whereExpr)
	requireNoAST(t, "inline VALUES rows", err)
	if ok {
		t.Error("inline VALUES rows: a predicate was built")
	}
	_, _, err = buildWherePredicateForJoinsWithCTEScopes(md, defaultEmbeddedTemplate, sq, sq.whereExpr, map[string]semantic.ScopeSource{})
	requireNoAST(t, "inline VALUES rows with CTE scopes", err)

	tbl, err := semantic.NewAnalyzer(rlcatalog.Wrap(md), false).ResolveTable(semantic.FromSegments([]string{"Order"}, true))
	if err != nil {
		t.Fatal(err)
	}
	sq = selectOf(t, parseWithoutAST(t, "SELECT * FROM Order WHERE price > 5", "SELECT * FROM Order"))
	src := semantic.ScopeSource{Table: tbl, Alias: semantic.FromNormalized("ORDER")}
	_, _, err = buildWherePredicateFromCTEScope(src, "", sq.whereExpr, md)
	requireNoAST(t, "CTE scope", err)
}

// A subquery whose AST query has no query context in the parse tree fails the
// statement as the internal no-AST error, in WHERE and in HAVING (which would
// otherwise decline the shape), and is reported to the harness.
func TestASubqueryWithoutAQueryContextDoesNotPlan(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	for _, sql := range []string{
		"SELECT order_id FROM Order WHERE EXISTS (SELECT 1 FROM Customer c WHERE c.customer_id = Order.order_id)",
		"SELECT order_id FROM Order WHERE order_id > (SELECT 1 FROM Customer)",
		"SELECT price, COUNT(*) FROM Order GROUP BY price HAVING EXISTS (SELECT 1 FROM Customer)",
		"SELECT price, COUNT(*) FROM Order GROUP BY price HAVING COUNT(*) > (SELECT 1 FROM Customer)",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()
			control, err := parser.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			attachStatementAST(control, sql)
			_, err = NewPlanVisitor(md).VisitQuery(control.Statements().AllStatement()[0].SelectStatement().Query())
			if internalWalkError(err) != nil {
				t.Fatalf("the control statement does not plan: %v", err)
			}

			root := parseWithoutQueryContexts(t, sql)
			op, err := NewPlanVisitor(md).VisitQuery(root.Statements().AllStatement()[0].SelectStatement().Query())
			if err == nil {
				t.Fatalf("planned %v", op)
			}
			requireNoAST(t, "plan", err)
			if exprshadow.Enabled() {
				seen := 0
				for q := range docFor(astStatement, sql).queryKeys {
					seen += exprshadow.UnlocatedSeen(q)
				}
				if seen == 0 {
					t.Error("the planner did not report the subquery to the harness")
				}
			}
		})
	}
}

// A tree with no state, which the planner never binds a value in, is reported to
// the harness when a bound value is read from it, and reads as unbound.
func TestABoundValueOfATreeWithoutStateIsReported(t *testing.T) {
	t.Parallel()
	ctx := antlr.NewBaseParserRuleContext(nil, -1)
	exprshadow.ExpectUnlocated(ctx)
	if v, ok := boundValueOf(ctx, nil); v != nil || ok {
		t.Errorf("a tree with no state has the bound value %v, %v", v, ok)
	}
	if exprshadow.Enabled() && exprshadow.UnlocatedSeen(ctx) != 1 {
		t.Errorf("%d reports to the harness, want 1", exprshadow.UnlocatedSeen(ctx))
	}
}

// A statement whose AST is the AST of another text does not plan: the planner
// reports each context it cannot locate to the harness and fails the statement
// with the internal error, in every clause a best-effort path reads.
func TestAStatementWithoutASTDoesNotPlan(t *testing.T) {
	t.Parallel()
	md := buildTestMetaData(t)
	for _, sql := range []string{
		"SELECT order_id FROM Order WHERE price > 5",
		"SELECT order_id FROM Order o JOIN Customer c ON o.order_id = c.customer_id WHERE o.price > 5",
		"SELECT price, COUNT(*) FROM Order GROUP BY price HAVING COUNT(*) > 1",
		"SELECT price, COUNT(*) FROM Order GROUP BY price + 1, price * 2",
		"SELECT order_id FROM Order ORDER BY order_id + 1",
		"SELECT order_id + 1 FROM Order",
	} {
		t.Run(sql, func(t *testing.T) {
			t.Parallel()
			root := parseWithoutAST(t, sql, "SELECT 1")
			op, err := NewPlanVisitor(md).VisitQuery(root.Statements().AllStatement()[0].SelectStatement().Query())
			if err == nil {
				t.Fatalf("planned %v", op)
			}
			requireNoAST(t, "plan", err)
			if exprshadow.Enabled() {
				seen := 0
				for _, ctx := range exprCtxs(root) {
					seen += exprshadow.UnlocatedSeen(ctx)
				}
				// A block with an ON, GROUP BY, aggregate or HAVING is located
				// before its clauses are walked, so it may be the first context
				// the planner cannot locate.
				for _, st := range simpleTablesOf(root) {
					seen += exprshadow.UnlocatedSeen(st)
				}
				if seen == 0 {
					t.Error("the planner did not report an unlocated context to the harness")
				}
			}
		})
	}
}
