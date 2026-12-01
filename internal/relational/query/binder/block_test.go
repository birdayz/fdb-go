package binder

import (
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

func selectOf(t *testing.T, sql string) *ast.SelectQuery {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	sel, ok := stmt.(*ast.SelectStmt)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT statement", sql, stmt)
	}
	q, ok := sel.Query().(*ast.SelectQuery)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT block", sql, sel.Query())
	}
	return q
}

var joinTypeNames = map[ast.JoinType]string{
	ast.JoinInner: "INNER", ast.JoinCross: "CROSS", ast.JoinLeft: "LEFT", ast.JoinRight: "RIGHT", ast.JoinFull: "FULL",
}

// describe renders a join as the planner's join list reads it.
func describe(j Join) string {
	var b strings.Builder
	if j.Comma {
		b.WriteString(", ")
	} else {
		b.WriteString(joinTypeNames[j.Type] + " ")
		if j.Outer {
			b.WriteString("OUTER ")
		}
	}
	b.WriteString(ast.Format(j.Right))
	if j.On != nil {
		b.WriteString(" ON " + ast.Format(j.On))
	}
	if len(j.Using) > 0 {
		names := make([]string, len(j.Using))
		for i, u := range j.Using {
			names[i] = u.String()
		}
		b.WriteString(" USING " + strings.Join(names, ","))
	}
	return b.String()
}

// The joins come in the planner's order: the primary's join parts, then each
// comma item followed by its own join parts.
func TestBindFlattensFROMInThePlannersOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		primary   string
		joins     []string
	}{
		{"no FROM", "SELECT 1", "", nil},
		{"one table", "SELECT * FROM a", "a", nil},
		{"join", "SELECT * FROM a JOIN b ON a.x = b.x", "a", []string{"INNER b ON a.x = b.x"}},
		{
			"two joins in source order", "SELECT * FROM a JOIN b ON a.x = b.x LEFT JOIN c ON b.y = c.y", "a",
			[]string{"INNER b ON a.x = b.x", "LEFT c ON b.y = c.y"},
		},
		{"comma", "SELECT * FROM a, b", "a", []string{", b"}},
		{"comma then join", "SELECT * FROM a, b JOIN c ON b.k = c.k", "a", []string{", b", "INNER c ON b.k = c.k"}},
		{
			"primary parts before the comma items", "SELECT * FROM a JOIN b ON a.x = b.x, c, d LEFT JOIN e ON d.k = e.k", "a",
			[]string{"INNER b ON a.x = b.x", ", c", ", d", "LEFT e ON d.k = e.k"},
		},
		{
			"each comma item keeps its own parts", "SELECT * FROM a, b JOIN c ON b.k = c.k, d JOIN e ON d.k = e.k", "a",
			[]string{", b", "INNER c ON b.k = c.k", ", d", "INNER e ON d.k = e.k"},
		},
		{"CROSS", "SELECT * FROM a CROSS JOIN b", "a", []string{"CROSS b"}},
		{"CROSS with an ON keeps it", "SELECT * FROM a CROSS JOIN b ON a.x = b.x", "a", []string{"CROSS b ON a.x = b.x"}},
		{"conditionless", "SELECT * FROM a JOIN b", "a", []string{"INNER b"}},
		{"USING", "SELECT * FROM a JOIN b USING (id, k)", "a", []string{"INNER b USING id,k"}},
		{"LEFT", "SELECT * FROM a LEFT JOIN b ON a.x = b.x", "a", []string{"LEFT b ON a.x = b.x"}},
		{"LEFT OUTER", "SELECT * FROM a LEFT OUTER JOIN b ON a.x = b.x", "a", []string{"LEFT OUTER b ON a.x = b.x"}},
		{"RIGHT", "SELECT * FROM a RIGHT JOIN b ON a.x = b.x", "a", []string{"RIGHT b ON a.x = b.x"}},
		{"FULL OUTER", "SELECT * FROM a FULL OUTER JOIN b ON a.x = b.x", "a", []string{"FULL OUTER b ON a.x = b.x"}},
		{"derived primary", "SELECT * FROM (SELECT 1 AS x FROM z) q JOIN t ON q.x = t.x", "(SELECT 1 AS x FROM z) AS q", []string{"INNER t ON q.x = t.x"}},
		{"derived on the right", "SELECT * FROM t JOIN (SELECT 1 AS x FROM z) q ON q.x = t.x", "t", []string{"INNER (SELECT 1 AS x FROM z) AS q ON q.x = t.x"}},
		{"derived comma item", "SELECT * FROM t, (SELECT 1 AS x FROM z) q", "t", []string{", (SELECT 1 AS x FROM z) AS q"}},
		{"inner joins are not the block's", "SELECT * FROM (SELECT * FROM x JOIN y ON x.i = y.i) q", "(SELECT * FROM x INNER JOIN y ON x.i = y.i) AS q", nil},
		{"inline VALUES primary", "SELECT * FROM VALUES (1), (2) AS v (a) JOIN t ON v.a = t.a", "VALUES (1), (2) AS v (a)", []string{"INNER t ON v.a = t.a"}},
		{"non-ASCII", "SELECT 'héllo😀' FROM \"tä\" JOIN \"ü\" ON \"tä\".\"é\" = \"ü\".\"ß\"", "\"tä\"", []string{"INNER \"ü\" ON \"tä\".\"é\" = \"ü\".\"ß\""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := selectOf(t, tc.sql)
			b := Bind(q)
			if b.Query != q {
				t.Errorf("Block.Query is not the bound query")
			}
			primary := ""
			if b.Primary != nil {
				primary = ast.Format(b.Primary)
			}
			if primary != tc.primary {
				t.Errorf("primary %q, want %q", primary, tc.primary)
			}
			var got []string
			for _, j := range b.Joins {
				got = append(got, describe(j))
			}
			if !slices.Equal(got, tc.joins) {
				t.Errorf("joins %q, want %q", got, tc.joins)
			}
		})
	}
}

func TestBindMarksCommaItems(t *testing.T) {
	t.Parallel()
	b := Bind(selectOf(t, "SELECT * FROM a, b JOIN c ON b.k = c.k"))
	if len(b.Joins) != 2 {
		t.Fatalf("%d joins, want 2", len(b.Joins))
	}
	if !b.Joins[0].Comma || b.Joins[0].Type != ast.JoinInner || b.Joins[0].On != nil {
		t.Errorf("comma item = %+v", b.Joins[0])
	}
	if b.Joins[1].Comma || b.Joins[1].On == nil {
		t.Errorf("join part of a comma item = %+v", b.Joins[1])
	}
}

func TestBindReadsGroupByHavingAndQualify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		groupBy   []string
		aliases   []string
		having    string
		qualify   string
	}{
		{"none", "SELECT a FROM t", nil, nil, "", ""},
		{"keys", "SELECT a, b, COUNT(*) FROM t GROUP BY a, b + 1", []string{"a", "b + 1"}, []string{"", ""}, "", ""},
		{"alias", "SELECT a AS x, COUNT(*) FROM t GROUP BY a AS x", []string{"a"}, []string{"x"}, "", ""},
		{"positional", "SELECT a, COUNT(*) FROM t GROUP BY 1", []string{"1"}, []string{""}, "", ""},
		{"having", "SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1", []string{"a"}, []string{""}, "COUNT(*) > 1", ""},
		{
			"qualify", "SELECT a FROM t QUALIFY ROW_NUMBER() OVER (PARTITION BY a ORDER BY b) <= 2", nil, nil, "",
			"ROW_NUMBER() OVER (PARTITION BY a ORDER BY b) <= 2",
		},
		{
			"having and qualify", "SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1 QUALIFY ROW_NUMBER() OVER (ORDER BY a) <= 2",
			[]string{"a"},
			[]string{""},
			"COUNT(*) > 1", "ROW_NUMBER() OVER (ORDER BY a) <= 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := selectOf(t, tc.sql)
			b := Bind(q)
			var keys, aliases []string
			for i, g := range b.GroupBy {
				keys = append(keys, ast.Format(g.Expr()))
				aliases = append(aliases, g.Alias().String())
				if g.Expr() != q.GroupBy()[i].Expr() {
					t.Errorf("key %d is not the query's", i)
				}
			}
			if !slices.Equal(keys, tc.groupBy) || (tc.aliases != nil && !slices.Equal(aliases, tc.aliases)) {
				t.Errorf("GROUP BY %q (aliases %q), want %q (%q)", keys, aliases, tc.groupBy, tc.aliases)
			}
			for _, c := range []struct {
				name string
				got  ast.Expr
				want string
			}{{"HAVING", b.Having, tc.having}, {"QUALIFY", b.Qualify, tc.qualify}} {
				if (c.got == nil) != (c.want == "") || (c.got != nil && ast.Format(c.got) != c.want) {
					t.Errorf("%s = %v, want %q", c.name, c.got, c.want)
				}
			}
		})
	}
}

func TestBindReadsWhere(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sql, where string }{
		{"none", "SELECT a FROM t", ""},
		{"a comparison", "SELECT a FROM t WHERE a > 1", "a > 1"},
		{"with a join", "SELECT * FROM t JOIN u ON t.x = u.x WHERE u.y = 2", "u.y = 2"},
		{"with a subquery", "SELECT a FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.x = t.x)", "EXISTS (SELECT 1 FROM u WHERE u.x = t.x)"},
		{"of the block, not of a subquery", "SELECT a FROM t WHERE a IN (SELECT x FROM u WHERE x > 1)", "a IN (SELECT x FROM u WHERE x > 1)"},
		{"with the rest", "SELECT a, COUNT(*) FROM t WHERE a > 1 GROUP BY a HAVING COUNT(*) > 1 QUALIFY a > 2", "a > 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q := selectOf(t, tc.sql)
			b := Bind(q)
			if (b.Where == nil) != (tc.where == "") || (b.Where != nil && ast.Format(b.Where) != tc.where) {
				t.Errorf("WHERE = %v, want %q", b.Where, tc.where)
			}
			if b.Where != q.Where() {
				t.Error("the WHERE is not the query's")
			}
		})
	}
}

func TestBindOfNilIsNil(t *testing.T) {
	t.Parallel()
	if Bind(nil) != nil {
		t.Error("Bind(nil) is not nil")
	}
}
