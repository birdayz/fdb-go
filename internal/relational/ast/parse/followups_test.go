package parse_test

import (
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// callsIn returns every FuncCallExpr in sql's AST, in walk order.
func callsIn(t *testing.T, sql string) []*ast.FuncCallExpr {
	t.Helper()
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("ParseSQL(%q): %v", sql, err)
	}
	var out []*ast.FuncCallExpr
	walk(st, func(_, n positioned) {
		if fc, ok := n.(*ast.FuncCallExpr); ok {
			out = append(out, fc)
		}
	})
	return out
}

func TestFuncCallKindFollowsGrammarAlternative(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sql  string
		name string
		kind ast.FuncCallKind
	}{
		{"SELECT UPPER(a) FROM t", "UPPER", ast.FuncBuiltin},
		{"SELECT SUBSTR_X(a) FROM t", "SUBSTR_X", ast.FuncUserDefined},
		{"SELECT my_udf(a => 1) FROM t", "my_udf", ast.FuncUserDefined},
		{"SELECT \"upper\"(a) FROM t", "upper", ast.FuncUserDefined},
		{"SELECT \"UPPER\"(a) FROM t", "UPPER", ast.FuncUserDefined},
		{"SELECT COUNT(*) FROM t", "COUNT", ast.FuncAggregate},
		{"SELECT SUM(a) OVER w FROM t", "SUM", ast.FuncAggregate},
		{"SELECT ROW_NUMBER() OVER (ORDER BY a) FROM t", "ROW_NUMBER", ast.FuncWindow},
		{"SELECT LAG(a, 1) OVER (ORDER BY a) FROM t", "LAG", ast.FuncWindow},
		{"SELECT CURRENT_DATE FROM t", "CURRENT_DATE", ast.FuncSpecific},
		{"SELECT CHAR(65) FROM t", "CHAR", ast.FuncSpecific},
	}
	for _, tc := range tests {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()
			calls := callsIn(t, tc.sql)
			if len(calls) != 1 {
				t.Fatalf("got %d calls, want 1", len(calls))
			}
			if got := calls[0]; got.Kind() != tc.kind || got.Name().Name != tc.name {
				t.Fatalf("got kind %v name %q, want kind %v name %q", got.Kind(), got.Name().Name, tc.kind, tc.name)
			}
			// The kind must survive formatting and re-parsing.
			st, _ := parse.ParseSQL(tc.sql)
			again := callsIn(t, ast.Format(st))
			if len(again) != 1 || again[0].Kind() != tc.kind || again[0].Name() != calls[0].Name() {
				t.Fatalf("reparse of %q lost the call kind or name", ast.Format(st))
			}
		})
	}
}

func TestUserDefinedFunctionNamedLikeBuiltinKeepsKind(t *testing.T) {
	t.Parallel()

	calls := callsIn(t, "SELECT UPPER(a), \"upper\"(a) FROM t")
	if len(calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(calls))
	}
	if calls[0].Kind() != ast.FuncBuiltin || calls[1].Kind() != ast.FuncUserDefined {
		t.Fatalf("kinds = %v, %v; want builtin, user-defined", calls[0].Kind(), calls[1].Kind())
	}
	if n := calls[1].Name(); !n.Quoted || n.Name != "upper" {
		t.Fatalf("user-defined name = %+v, want quoted \"upper\"", n)
	}
}

// spanText returns the source text a node's span covers.
func spanText(sql string, n positioned) string {
	sp := n.Pos()
	return sql[sp.Start.Offset:sp.End.Offset]
}

func TestNegativeConstantSpanIncludesSign(t *testing.T) {
	t.Parallel()

	sql := "SELECT -7, -1.5, 7 FROM t"
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	walk(st, func(_, n positioned) {
		if lit, ok := n.(*ast.LiteralExpr); ok {
			got = append(got, lit.NumText()+"|"+spanText(sql, lit))
		}
	})
	want := []string{"-7|-7", "-1.5|-1.5", "7|7"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("literal %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestIndexOptionValueSpansAndKeywordValues(t *testing.T) {
	t.Parallel()

	sql := "CREATE SCHEMA TEMPLATE t " +
		"CREATE TABLE t1 (a STRING, v VECTOR(3, HALF), PRIMARY KEY (a)) " +
		"CREATE FULLTEXT INDEX i1 ON t1 (a) OPTIONS (tokenizer = 'x', tokenizer_version = 2) " +
		"CREATE VECTOR INDEX i2 USING HNSW ON t1 (v) OPTIONS (metric = COSINE_METRIC, m = 4, flag = TRUE)"
	st, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"tokenizer": "'x'", "tokenizer_version": "2", "metric": "COSINE_METRIC", "m": "4", "flag": "TRUE"}
	seen := 0
	walk(st, func(_, n positioned) {
		opt, ok := n.(ast.IndexOption)
		if !ok {
			return
		}
		seen++
		name := opt.Name().Name
		if got := spanText(sql, opt.Value()); got != want[name] {
			t.Errorf("option %s value span = %q, want %q", name, got, want[name])
		}
		if name == "metric" {
			kw, ok := opt.Value().(*ast.KeywordExpr)
			if !ok || kw.Keyword() != "COSINE_METRIC" {
				t.Errorf("metric value = %T %v, want KeywordExpr COSINE_METRIC", opt.Value(), opt.Value())
			}
		}
	})
	if seen != len(want) {
		t.Fatalf("saw %d index options, want %d", seen, len(want))
	}
	walk(st, func(_, n positioned) {
		if _, ok := n.(*ast.ColumnRefExpr); ok {
			t.Errorf("unexpected ColumnRefExpr %q: option values must not be column references", spanText(sql, n))
		}
	})
}
