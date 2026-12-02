package planner

import (
	"testing"

	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// The keys of an ORDER BY are walked over the nodes the block's AST holds at its
// ORDER BY items, paired with the contexts the planner's list holds. Only the keys
// are paired, so a fault in another clause is the build's to report, in its own order.
func TestOrderByKeysAreTheNodesTheBlockPairedWithThem(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f, g FROM w WHERE f > 1 ORDER BY g DESC, f + 1, 1")
	walker, keys, err := sq.orderByKeys(sq.orderBy)
	if err != nil {
		t.Fatal(err)
	}
	if sq.bound != nil {
		t.Error("the block was paired whole")
	}
	bb, err := sq.block.get()
	if err != nil {
		t.Fatal(err)
	}
	items := bb.block.Query.OrderBy()
	if len(keys) != 3 || len(items) != 3 {
		t.Fatalf("%d keys of %d ORDER BY items, want 3 of 3", len(keys), len(items))
	}
	for i, ob := range sq.orderBy {
		if keys[i].Site != ob.rawExpr || keys[i].Expr != items[i].Expr() || keys[i].Expr == nil {
			t.Errorf("key %d: %+v, want the block's node %v at its context", i, keys[i], items[i].Expr())
		}
	}
	if walker.state != bb.state {
		t.Error("the walker is not the block's")
	}
}

// A clause with no expression has no key, and a list with none is not located.
func TestOrderByClauseWithNoExpressionHasNoKey(t *testing.T) {
	t.Parallel()
	_, sq := classifiedBlock(t, "SELECT f FROM w ORDER BY f")
	sq.block = nil
	_, keys, err := sq.orderByKeys([]orderByClause{{colName: "F"}, {pos: 1}})
	if err != nil || len(keys) != 2 || keys[0].Expr != nil || keys[1].Expr != nil {
		t.Errorf("keys %+v, error %v, want two keys with no expression", keys, err)
	}
	_, keys, err = sq.orderByKeys(nil)
	if err != nil || len(keys) != 0 {
		t.Errorf("keys %+v, error %v, want none", keys, err)
	}
}

// A key that does not pair with the AST fails the plan: it is never walked by a
// guess.
func TestOrderByKeyThatDoesNotPairFailsClosed(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f FROM w WHERE f > 1 ORDER BY f"
	t.Run("an expression that is no key's", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		ctx := sq.whereExpr.Expression()
		exprshadow.ExpectUnlocated(ctx)
		_, _, err := sq.orderByKeys([]orderByClause{{rawExpr: ctx}})
		requireNoAST(t, "orderByKeys", err)
	})
	t.Run("no block", func(t *testing.T) {
		t.Parallel()
		_, sq := classifiedBlock(t, sql)
		ctx := sq.orderBy[0].rawExpr
		sq.block = nil
		exprshadow.ExpectUnlocated(ctx)
		_, _, err := sq.orderByKeys(sq.orderBy)
		requireNoAST(t, "orderByKeys", err)
		_, err = sq.orderByKey(nil, sq.orderBy[0])
		requireNoAST(t, "orderByKey", err)
	})
	t.Run("no AST", func(t *testing.T) {
		t.Parallel()
		root := parseWithoutAST(t, sql, "SELECT 1")
		sq, err := legacyExtractFromSimpleTable(simpleTablesOf(root)[0])
		if err != nil {
			t.Fatal(err)
		}
		expectAllUnlocated(root, sq)
		_, _, err = sq.orderByKeys(sq.orderBy)
		requireNoAST(t, "orderByKeys", err)
	})
}

// A key that holds a scalar subquery or an EXISTS at its own level is refused, the
// subquery first; an IN over a list or a query, and a subquery inside an EXISTS, are
// not what the refusal is for.
func TestOrderByKeyRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, key, code, message string
	}{
		{"a column", "f", "", ""},
		{"a sum", "f + 1", "", ""},
		{"a scalar subquery", "(SELECT MAX(id) FROM h)", "0AF01", "ORDER BY with scalar subquery is not supported"},
		{"a scalar subquery in a sum", "f + (SELECT MAX(id) FROM h)", "0AF01", "ORDER BY with scalar subquery is not supported"},
		{"a scalar subquery in a CASE", "CASE WHEN f > (SELECT 1) THEN 1 ELSE 0 END", "0AF01", "ORDER BY with scalar subquery is not supported"},
		{"an EXISTS", "EXISTS (SELECT 1 FROM h)", "0AF00", "EXISTS in an ORDER BY clause is not yet supported"},
		{"a NOT EXISTS", "NOT EXISTS (SELECT 1 FROM h)", "0AF00", "EXISTS in an ORDER BY clause is not yet supported"},
		{"an EXISTS in a CASE", "CASE WHEN EXISTS (SELECT 1 FROM h) THEN 1 ELSE 0 END", "0AF00", "EXISTS in an ORDER BY clause is not yet supported"},
		{"an EXISTS and a scalar subquery", "EXISTS (SELECT 1 FROM h) AND f > (SELECT 1)", "0AF01", "ORDER BY with scalar subquery is not supported"},
		{"an EXISTS over a scalar subquery", "EXISTS (SELECT (SELECT 1))", "0AF00", "EXISTS in an ORDER BY clause is not yet supported"},
		{"an IN list", "f IN (1, 2)", "", ""},
		{"an IN over a query", "f IN (SELECT id FROM h)", "", ""},
		{"an IN list holding a scalar subquery", "f IN (1, (SELECT 2))", "0AF01", "ORDER BY with scalar subquery is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlock(t, "SELECT f FROM w ORDER BY "+tc.key)
			_, keys, err := sq.orderByKeys(sq.orderBy)
			if err != nil {
				t.Fatal(err)
			}
			code, message := outcomeOf(orderByKeyRefusal(keys[0].Expr))
			if code != tc.code || message != tc.message {
				t.Errorf("ORDER BY %s: %s %q, want %s %q", tc.key, code, message, tc.code, tc.message)
			}
			if got := rejectUnsupportedOrderByKeys(sq); (got != nil) != (tc.code != "") {
				t.Errorf("rejectUnsupportedOrderByKeys returned %v, want a refusal: %v", got, tc.code != "")
			}
		})
	}
}
