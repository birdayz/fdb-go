package parse_test

import (
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// firstCall is the first function call of sql's select list.
func firstCall(t *testing.T, sql string) *ast.FuncCallExpr {
	t.Helper()
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL(%q): %v", sql, err)
	}
	var found *ast.FuncCallExpr
	ast.Inspect(st, func(n ast.Node) bool {
		if f, ok := n.(*ast.FuncCallExpr); ok && found == nil {
			found = f
		}
		return found == nil
	})
	if found == nil {
		t.Fatalf("no function call in %q", sql)
	}
	return found
}

// ArgList mirrors the grammar alternative: it is what the ANTLR walker's
// FunctionArg() accessor cannot see.
func TestFuncCallArgListFollowsGrammarForm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		sql      string
		argList  bool
		args     int
		distinct bool
	}{
		{"SELECT COUNT(a) FROM t", false, 1, false},
		{"SELECT COUNT(ALL a) FROM t", false, 1, false},
		{"SELECT COUNT(DISTINCT a) FROM t", true, 1, true},
		{"SELECT COUNT(DISTINCT a, b) FROM t", true, 2, true},
		{"SELECT COUNT(*) FROM t", false, 0, false},
		{"SELECT SUM(a) FROM t", false, 1, false},
		{"SELECT SUM(DISTINCT a) FROM t", false, 1, true},
		{"SELECT AVG(ALL a) FROM t", false, 1, false},
		{"SELECT MAX(a + 1) OVER (PARTITION BY b) FROM t", false, 1, false},
		{"SELECT ARRAY_AGG(a) FROM t", false, 1, false},
		{"SELECT ARRAY_AGG(DISTINCT a ORDER BY a DESC) FROM t", false, 1, true},
		{"SELECT ARRAY_AGG(a IGNORE NULLS ORDER BY a LIMIT 3) FROM t", false, 1, false},
		{"SELECT GROUP_CONCAT(a, b) FROM t", true, 2, false},
		{"SELECT GROUP_CONCAT(DISTINCT a ORDER BY a SEPARATOR ',') FROM t", true, 1, true},
		{"SELECT UPPER(a) FROM t", true, 1, false},
		{"SELECT COALESCE(a, b, 1) FROM t", true, 3, false},
		{"SELECT CHAR(65, 66) FROM t", true, 2, false},
		{"SELECT my_udf(a, b) FROM t", false, 2, false},
		{"SELECT my_udf(x => a) FROM t", false, 1, false},
		{"SELECT ROW_NUMBER() OVER (ORDER BY a) FROM t", false, 0, false},
		{"SELECT CURRENT_DATE() FROM t", false, 0, false},
	} {
		f := firstCall(t, tc.sql)
		if f.ArgList() != tc.argList || len(f.Args()) != tc.args || f.Distinct() != tc.distinct {
			t.Errorf("%s: ArgList=%v args=%d distinct=%v; want %v, %d, %v", tc.sql, f.ArgList(), len(f.Args()), f.Distinct(), tc.argList, tc.args, tc.distinct)
		}
	}
}

// Equal sees the form, and a rebuilt node keeps it.
func TestFuncCallArgListIsPartOfTheNode(t *testing.T) {
	t.Parallel()
	a := firstCall(t, "SELECT COUNT(DISTINCT a) FROM t")
	b := firstCall(t, "SELECT COUNT(a) FROM t")
	if ast.Equal(a, b) {
		t.Error("COUNT(DISTINCT a) equals COUNT(a)")
	}
	p := ast.FuncCallExprParams{Kind: a.Kind(), Name: a.Name(), Distinct: true, Args: a.Args(), ArgList: a.ArgList()}
	if !ast.NewFuncCallExpr(p).ArgList() {
		t.Error("ArgList lost by the constructor")
	}
}
