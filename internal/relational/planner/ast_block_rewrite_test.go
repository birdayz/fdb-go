package planner

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	api "fdb.dev/internal/relational/relapi"
)

// The planner rewrites the sources of a block after it classifies it and before it
// pairs it with its AST: the schema template's qualifier is stripped off the
// sources of a block built apart from the top-level visitor (a set operation's
// later branch, a subquery, an INSERT … SELECT body), and a FROM name that is an
// enclosing FROM item is read again as the table or common table expression it
// names (Java's findCteMaybe). Neither changes what the text wrote, so neither may
// change whether the block pairs with its AST: each query below plans, or fails,
// exactly as it did before the pairing existed. A mismatch the pairing finds in
// these is the planner's own defect and shows as XX000.

// rewriteDDL is the schema of every query below: tables W and H (the template
// qualifier is S, the harness's) and R, whose TAGS is an array.
const rewriteDDL = "CREATE SCHEMA TEMPLATE S " +
	"CREATE TABLE w(id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY(id)) " +
	"CREATE TABLE h(id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY(id)) " +
	"CREATE TABLE r(id BIGINT, tags STRING ARRAY, PRIMARY KEY(id))"

// rewriteCase is a statement and the SQLSTATE planning it ended in before the
// pairing was added, "" when it planned.
type rewriteCase struct{ sql, want string }

var rewriteCases = []struct {
	path  string
	cases []rewriteCase
}{
	{"the review's table", []rewriteCase{
		{"SELECT f FROM w UNION ALL SELECT f FROM S.w GROUP BY f", ""},
		{"SELECT f FROM w UNION ALL SELECT x.f FROM S.w AS x GROUP BY x.f", ""},
		{"SELECT f FROM w UNION ALL SELECT f FROM S.w WHERE f > 1 GROUP BY f HAVING COUNT(*) > 1", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a AS b GROUP BY f)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a ON h.id = a.id)", ""},
		{"WITH c AS (SELECT id, f FROM h) SELECT id FROM c AS x WHERE EXISTS (SELECT f FROM x GROUP BY f)", ""},
		{"SELECT (w.*), COUNT(*) FROM w GROUP BY w", ""},
	}},
	{"template qualifier stripped (UNION right branch, subqueries, INSERT … SELECT)", []rewriteCase{
		{"SELECT f FROM S.w UNION ALL SELECT f FROM S.w GROUP BY f", ""},
		{"SELECT f FROM w GROUP BY f UNION ALL SELECT f FROM S.w GROUP BY f", ""},
		{"SELECT f FROM w UNION ALL SELECT w.f FROM S.w JOIN S.h ON w.id = h.id GROUP BY w.f", "42703"},
		{"SELECT f FROM w UNION ALL SELECT x.f FROM S.w x JOIN S.h y ON x.id = y.id", ""},
		{"SELECT f FROM w UNION ALL SELECT f FROM S.w, S.h GROUP BY f", "42702"},
		{"SELECT f FROM w UNION ALL SELECT COUNT(*) FROM S.w", ""},
		{"SELECT f FROM w UNION ALL SELECT SUM(f) FROM S.w", ""},
		{"SELECT f FROM w UNION ALL SELECT f FROM S.w AS x GROUP BY 1", ""},
		{"SELECT f FROM w UNION ALL SELECT f FROM S.w GROUP BY 1", ""},
		{"SELECT f FROM w UNION ALL SELECT f + 1 AS y FROM S.w GROUP BY y", ""},
		{"SELECT f FROM w UNION ALL SELECT (S.w.*) FROM S.w", "42601"},
		{"SELECT id FROM w WHERE id IN (SELECT id FROM S.w GROUP BY id)", "0AF00"},
		{"SELECT id FROM w WHERE EXISTS (SELECT 1 FROM S.w x JOIN S.h y ON x.id = y.id)", ""},
		{"SELECT id FROM w WHERE EXISTS (SELECT 1 FROM S.w x JOIN S.h y ON x.id = y.id GROUP BY x.f)", ""},
		{"SELECT q.f FROM (SELECT f FROM S.w GROUP BY f) q", ""},
		{"SELECT q.f FROM (SELECT f FROM S.w GROUP BY f) q JOIN S.h ON q.f = h.f", "42703"},
		{"SELECT * FROM S.w JOIN S.h ON w.id = h.id", "42703"},
		{"SELECT * FROM S.w x JOIN S.h y ON x.id = y.id", ""},
		{"SELECT f, COUNT(*) FROM S.w GROUP BY f", ""},
		{"SELECT S.w.f, COUNT(*) FROM S.w GROUP BY S.w.f", ""},
		{"WITH c AS (SELECT f FROM S.w GROUP BY f) SELECT * FROM c", ""},
		{"WITH c AS (SELECT f FROM w) SELECT f FROM c UNION ALL SELECT f FROM S.w GROUP BY f", ""},
		{"SELECT (SELECT MAX(f) FROM S.w) FROM h", ""},
		{"SELECT (SELECT MAX(x.f) FROM S.w x JOIN S.h y ON x.id = y.id) FROM h", ""},
		{"INSERT INTO h SELECT id, f, g FROM S.w GROUP BY id, f, g", ""},
		{"INSERT INTO h SELECT w.id, w.f, w.g FROM S.w JOIN S.h x ON w.id = x.id", "42703"},
		{"INSERT INTO h SELECT id, f, g FROM w GROUP BY id, f, g", ""},
		{"INSERT INTO h SELECT w.id, w.f, w.g FROM w JOIN h x ON w.id = x.id", ""},
		{"INSERT INTO h SELECT id, f, g FROM S.w WHERE f > 1", ""},
		{"INSERT INTO h SELECT id, SUM(f), SUM(g) FROM S.w GROUP BY id", ""},
		{"INSERT INTO h SELECT id, f, g FROM w UNION ALL SELECT id, f, g FROM S.w GROUP BY id, f, g", ""},
		{"INSERT INTO h SELECT x.id, x.f, x.g FROM S.w x GROUP BY x.id, x.f, x.g HAVING COUNT(*) > 0", ""},
	}},
	{"enclosing alias read again", []rewriteCase{
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY 1)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT COUNT(*) FROM a)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a JOIN h ON a.id = h.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a AS b ON h.id = b.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h, a WHERE h.id = a.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h LEFT JOIN a ON h.id = a.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a USING (id))", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f HAVING COUNT(*) > 1)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f, COUNT(*) FROM a GROUP BY f)", ""},
		{"SELECT id FROM w AS a WHERE id IN (SELECT f FROM a GROUP BY f)", "0AF00"},
		{"SELECT id FROM w AS a WHERE id = (SELECT MAX(f) FROM a)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a x JOIN a y ON x.id = y.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a, a b GROUP BY a.f)", ""},
		{"WITH c AS (SELECT id, f FROM h) SELECT id FROM c AS x WHERE EXISTS (SELECT 1 FROM x JOIN h ON x.id = h.id)", ""},
		{"WITH c AS (SELECT id, f FROM h) SELECT id FROM c x WHERE EXISTS (SELECT SUM(f) FROM x)", ""},
		{"SELECT a.id FROM w AS a JOIN h AS b ON a.id = b.id WHERE EXISTS (SELECT f FROM b GROUP BY f)", ""},
		{"SELECT a.id FROM w AS a JOIN h AS b ON a.id = b.id WHERE EXISTS (SELECT 1 FROM a JOIN b ON a.id = b.id)", ""},
		{"SELECT id FROM (SELECT id, f FROM w) q WHERE EXISTS (SELECT f FROM q GROUP BY f)", "42F01"},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM w AS a2 WHERE EXISTS (SELECT f FROM a GROUP BY f))", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM w a2 WHERE EXISTS (SELECT 1 FROM a JOIN a2 ON a.id = a2.id))", ""},
	}},
	{"record constructors, stars and names as GROUP BY keys", []rewriteCase{
		{"SELECT (*), COUNT(*) FROM w GROUP BY 1", ""},
		{"SELECT (w.*), COUNT(*) FROM w GROUP BY 1", ""},
		{"SELECT (*), COUNT(*) FROM w GROUP BY w", ""},
		{"SELECT (x.*), COUNT(*) FROM w x GROUP BY x", ""},
		{"SELECT (w.*) AS r, COUNT(*) FROM w GROUP BY r", ""},
		{"SELECT (w.*) AS r, COUNT(*) FROM w GROUP BY 1", ""},
		{"SELECT * , COUNT(*) FROM w GROUP BY 1, 2, 3, 4", ""},
		{"SELECT w.*, COUNT(*) FROM w GROUP BY 1, 2, 3, 4", ""},
		{"SELECT *, COUNT(*) FROM w GROUP BY 5", "42703"},
		{"SELECT f, *, COUNT(*) FROM w GROUP BY 1, 2", "42803"},
		{"SELECT f, w.*, COUNT(*) FROM w GROUP BY f, id, g, s", ""},
		{"SELECT f + 1 AS x, COUNT(*) FROM w GROUP BY x", ""},
		{"SELECT f + 1 x, COUNT(*) FROM w GROUP BY x", "42703"},
		{"SELECT f AS x, COUNT(*) FROM w GROUP BY x", "42703"},
		{"SELECT f x, COUNT(*) FROM w GROUP BY x", "42703"},
		{"SELECT f + 1, COUNT(*) FROM w GROUP BY 1", ""},
		{"SELECT COUNT(*), f FROM w GROUP BY 2", ""},
		{"SELECT COUNT(*), f + g FROM w GROUP BY 2", ""},
		{"SELECT (w.*), COUNT(*) FROM w, h GROUP BY w", ""},
		{"SELECT (w.*), COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w", ""},
		{"SELECT (h.*), (w.*), COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY 1, 2", ""},
		{"SELECT (S.w.*), COUNT(*) FROM S.w GROUP BY 1", "42601"},
		{"SELECT (*), COUNT(*) FROM S.w GROUP BY 1", ""},
		{"SELECT (*) FROM S.w UNION ALL SELECT (*) FROM S.w GROUP BY 1", ""},
		{"SELECT f FROM S.w x UNION ALL SELECT (x.*) FROM S.w x GROUP BY x", "42F65"},
	}},
	{"no rewrite", []rewriteCase{
		{"SELECT f, COUNT(*) FROM w GROUP BY f HAVING COUNT(*) > 1", ""},
		{"SELECT w.f FROM w JOIN h ON w.id = h.id GROUP BY w.f", ""},
		{"SELECT w.f, h.g FROM w LEFT JOIN h ON w.id = h.id", ""},
	}},
	{"more rewrite shapes", []rewriteCase{
		{"INSERT INTO h SELECT x.id, x.f, x.g FROM S.w x JOIN S.h y ON x.id = y.id", ""},
		{"INSERT INTO h SELECT x.id, x.f, x.g FROM S.w x JOIN S.h y ON x.id = y.id GROUP BY x.id, x.f, x.g", ""},
		{"INSERT INTO h SELECT id, f, g FROM S.w GROUP BY id, f, g HAVING COUNT(*) > 1", ""},
		{"INSERT INTO h(id, f, g) SELECT id, f, g FROM S.w GROUP BY 1, 2, 3", ""},
		{"INSERT INTO h SELECT id, f, g FROM S.w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)", ""},
		{"INSERT INTO h SELECT id, f, g FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)", ""},
		{"INSERT INTO h SELECT id, f, g FROM w WHERE id IN (SELECT id FROM S.w GROUP BY id)", ""},
		{"SELECT x FROM r, r.tags AS x", ""},
		{"SELECT t.id, COUNT(*) FROM r t, t.tags x GROUP BY t.id", ""},
		{"SELECT t.id FROM r t JOIN t.tags AS x ON x = 'a'", ""},
		{"SELECT id FROM r AS a WHERE EXISTS (SELECT 1 FROM a.tags AS t GROUP BY t)", ""},
		{"SELECT id FROM r AS a WHERE EXISTS (SELECT 1 FROM a, a.tags b GROUP BY b)", "42702"},
		{"SELECT id FROM r AS a WHERE EXISTS (SELECT 1 FROM S.r x, x.tags b GROUP BY b)", ""},
		{"SELECT id FROM r AS a WHERE EXISTS (SELECT 1 FROM a x, x.tags b GROUP BY b)", ""},
		{"SELECT id FROM S.w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)", ""},
		{"SELECT id FROM S.w a WHERE EXISTS (SELECT 1 FROM S.h JOIN a ON h.id = a.id)", "42703"},
		{"SELECT id FROM w WHERE EXISTS (SELECT f FROM w GROUP BY f)", ""},
		{"SELECT id FROM w WHERE EXISTS (SELECT f FROM S.w GROUP BY f)", ""},
		{"SELECT a.id FROM w a, h b WHERE EXISTS (SELECT 1 FROM b JOIN a ON a.id = b.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a ON h.id = a.id JOIN a AS c ON c.id = a.id)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN S.w ON h.id = w.id JOIN a ON a.id = h.id)", "42703"},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM S.h JOIN a ON h.id = a.id)", "42703"},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h CROSS JOIN a)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a CROSS JOIN h)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM (SELECT f FROM a GROUP BY f) q)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN (SELECT f FROM a GROUP BY f) q ON q.f = h.f)", ""},
		{"SELECT id FROM w AS a WHERE id IN (SELECT id FROM a UNION ALL SELECT id FROM S.h GROUP BY id)", "0AF00"},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a UNION ALL SELECT f FROM S.w GROUP BY f)", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM S.h UNION ALL SELECT f FROM a GROUP BY f)", "42F01"},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a WHERE EXISTS (SELECT 1 FROM a b JOIN h ON b.id = h.id))", ""},
		{"SELECT w.id FROM w WHERE EXISTS (SELECT 1 FROM w JOIN h ON w.id = h.id)", ""},
		{"SELECT f FROM S.h x UNION ALL SELECT f FROM S.w GROUP BY f UNION ALL SELECT f FROM S.h GROUP BY f", ""},
		{"SELECT f FROM w UNION SELECT f FROM S.w GROUP BY f", "0AF00"},
		{"SELECT f FROM w EXCEPT SELECT f FROM S.w GROUP BY f", "42601"},
		{"SELECT q.f FROM (SELECT f FROM w UNION ALL SELECT f FROM S.w GROUP BY f) q", ""},
		{"SELECT q.f FROM (SELECT f FROM S.w GROUP BY f) q JOIN S.h x ON q.f = x.f", ""},
		{"SELECT q.f FROM S.h x JOIN (SELECT f FROM S.w GROUP BY f) q ON q.f = x.f", ""},
		{"WITH c AS (SELECT f FROM w GROUP BY f) SELECT c.f FROM c JOIN S.h ON c.f = h.f", "42703"},
		{"WITH c AS (SELECT f FROM w) SELECT f FROM c WHERE EXISTS (SELECT f FROM S.w GROUP BY f)", ""},
		{"WITH c AS (SELECT f FROM S.w) SELECT f FROM c UNION ALL SELECT f FROM S.h GROUP BY f", ""},
		{"SELECT f FROM w x, S.h y WHERE x.id = y.id GROUP BY f", "42702"},
		{"SELECT x.f FROM S.w x JOIN S.h y USING (id) GROUP BY x.f", ""},
		{"SELECT x.f FROM w x JOIN h y USING (id) GROUP BY x.f", ""},
		{"SELECT f FROM w UNION ALL SELECT x.f FROM S.w x JOIN S.h y USING (id) GROUP BY x.f", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a USING (id) GROUP BY h.f)", ""},
		{"SELECT id FROM w WHERE EXISTS (SELECT 1 FROM h x JOIN h y ON x.id = y.id GROUP BY x.f HAVING COUNT(*) > 1)", ""},
		{"SELECT (*), COUNT(*) FROM w GROUP BY w.f", "42803"},
		{"SELECT (w.*), COUNT(*) FROM S.w GROUP BY w", ""},
		{"SELECT (S.w.*), COUNT(*) FROM w GROUP BY 1", "42601"},
		{"SELECT (x.*), (y.*), COUNT(*) FROM w x JOIN h y ON x.id = y.id GROUP BY x, y", ""},
		{"SELECT (x.*) AS q, COUNT(*) FROM w x GROUP BY x", "42803"},
		{"SELECT (*) FROM w GROUP BY w", ""},
		{"SELECT (w.*) FROM w GROUP BY w", ""},
		{"SELECT (w.*) FROM w GROUP BY 1", ""},
		{"SELECT (w.*), f FROM w GROUP BY w, f", ""},
		{"SELECT *, (w.*) FROM w GROUP BY 1, 2, 3, 4, 5", ""},
		{"SELECT w.*, h.* FROM w, h GROUP BY 1", "42803"},
	}},
	{"DML, inline sources, recursion", []rewriteCase{
		{"DELETE FROM w WHERE EXISTS (SELECT f FROM S.h GROUP BY f)", ""},
		{"DELETE FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)", "42601"},
		{"DELETE FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a ON h.id = a.id)", "42601"},
		{"DELETE FROM w WHERE EXISTS (SELECT 1 FROM S.h x JOIN S.w y ON x.id = y.id)", ""},
		{"UPDATE w SET f = (SELECT MAX(f) FROM S.h) WHERE id = 1", "0AF00"},
		{"UPDATE w AS a SET f = 1 WHERE EXISTS (SELECT f FROM a GROUP BY f)", "42F01"},
		{"UPDATE w SET f = 1 WHERE id IN (SELECT id FROM S.h GROUP BY id)", "0AF00"},
		{"SELECT t.f, COUNT(*) FROM w t, VALUES (1) AS v (a) GROUP BY t.f", ""},
		{"SELECT t.f FROM S.w t, VALUES (1) AS v (a), S.h x WHERE t.id = x.id GROUP BY t.f", ""},
		{"SELECT f FROM w UNION ALL SELECT t.f FROM S.w t, VALUES (1) AS v (a) GROUP BY t.f", ""},
		{"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM VALUES (1) AS v (n), a GROUP BY n)", ""},
		{"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) SELECT n FROM r GROUP BY n", "42703"},
		{"WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 3) SELECT x.n FROM r x JOIN S.h ON x.n = h.id GROUP BY x.n", "42703"},
		{"SELECT w.id FROM w WHERE w.f IN (SELECT S.h.f FROM S.h JOIN S.w x ON S.h.id = x.id GROUP BY S.h.f)", "0AF00"},
		{"SELECT f, (SELECT COUNT(*) FROM S.h WHERE h.f = w.f) FROM w", "42703"},
		{"SELECT f FROM w WHERE EXISTS (SELECT 1 FROM S.h x WHERE x.f = w.f GROUP BY x.g HAVING COUNT(*) > 0)", ""},
		{"SELECT a.f FROM w a WHERE EXISTS (SELECT 1 FROM a JOIN S.h ON a.id = h.id) AND EXISTS (SELECT g FROM a GROUP BY g)", "42703"},
		{"SELECT a.f FROM S.w a JOIN S.h b ON a.id = b.id WHERE EXISTS (SELECT 1 FROM a x JOIN b y ON x.id = y.id GROUP BY x.f)", ""},
		{"SELECT a.f FROM w a WHERE EXISTS (SELECT 1 FROM a x WHERE EXISTS (SELECT 1 FROM x y JOIN S.h z ON y.id = z.id GROUP BY y.g))", ""},
	}},
}

// planRewriteCase plans sql as its statement kind is planned without a connection:
// INSERT … SELECT builds its logical plan (the harness plans only DELETE and
// UPDATE DML), a query plans physically.
func planRewriteCase(sql string) error {
	upper := strings.ToUpper(sql)
	switch {
	case strings.HasPrefix(upper, "INSERT"):
		md, err := harnessMetaData(rewriteDDL)
		if err != nil {
			return err
		}
		root, err := parser.Parse(sql)
		if err != nil {
			return err
		}
		ins := root.Statements().AllStatement()[0].DmlStatement().InsertStatement()
		_, err = buildLogicalPlanForInsertWithCatalog(ins, md, defaultEmbeddedTemplate)
		return err
	case strings.HasPrefix(upper, "DELETE"), strings.HasPrefix(upper, "UPDATE"):
		_, err := PlanPhysicalDMLForTest(sql, rewriteDDL, nil)
		return err
	}
	_, err := PlanPhysicalForTest(sql, rewriteDDL, nil)
	return err
}

// boundBlocks is how many blocks of sql need their AST (an ON, a GROUP BY, an
// aggregate or a HAVING), and so are paired when planned.
func boundBlocks(t *testing.T, sql string) int {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		return 0 // a statement that does not parse has no block
	}
	n := 0
	for _, block := range simpleTablesOf(root) {
		if sq, err := extractFromSimpleTable(block); err == nil && needsBinding(sq) {
			n++
		}
	}
	return n
}

func TestBlockPairingSurvivesPlannerRewrites(t *testing.T) {
	t.Parallel()
	var statements, paired, planned atomic.Int64
	t.Run("plan", func(t *testing.T) {
		for _, group := range rewriteCases {
			t.Run(group.path, func(t *testing.T) {
				for _, tc := range group.cases {
					t.Run(tc.sql, func(t *testing.T) {
						t.Parallel()
						err := planRewriteCase(tc.sql)
						if internalWalkError(err) != nil {
							t.Fatalf("the block does not pair with its AST: %v", err)
						}
						var apiErr *api.Error
						switch {
						case tc.want == "" && err != nil:
							t.Fatalf("planning failed: %v", err)
						case tc.want != "" && !errors.As(err, &apiErr):
							t.Fatalf("planning ended in %v, want SQLSTATE %s", err, tc.want)
						case tc.want != "" && string(apiErr.Code) != tc.want:
							t.Fatalf("SQLSTATE %s (%v), want %s", apiErr.Code, err, tc.want)
						}
						statements.Add(1)
						if boundBlocks(t, tc.sql) > 0 {
							paired.Add(1)
							if tc.want == "" {
								planned.Add(1)
							}
						}
					})
				}
			})
		}
	})
	// The population: most of the statements have a block that is paired, and most
	// of those plan. A table that thinned out would pass without testing a rewrite.
	if got := statements.Load(); got < 115 {
		t.Errorf("%d statements planned, want at least 115", got)
	}
	if got := paired.Load(); got < 100 {
		t.Errorf("%d statements with a block that needs its AST, want at least 100", got)
	}
	t.Logf("%d statements, %d with a block that needs its AST, %d of them plan", statements.Load(), paired.Load(), planned.Load())
	if got := planned.Load(); got < 78 {
		t.Errorf("%d statements with such a block that plan, want at least 78", got)
	}
}

// blockOf is the ith SELECT block of sql, parsed as the planner parses a statement
// and classified without a catalog.
func blockOf(t *testing.T, sql string, i int) (*antlrgen.SimpleTableContext, *selectQuery) {
	t.Helper()
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	block := simpleTablesOf(st.root)[i]
	sq, err := extractFromSimpleTable(block)
	if err != nil {
		t.Fatalf("extract %q: %v", sql, err)
	}
	return block, sq
}

// Each rewrite of a block's sources is applied by the planner's own function to a
// block of the planner's own classification, and the block still pairs: the
// rewrite is seen to change the lists, and the pairing reads the text.
func TestRewrittenSourcesStillPair(t *testing.T) {
	t.Parallel()
	md, err := harnessMetaData(rewriteDDL)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog sub-build path: a set operation's later branch, and the body of an
	// INSERT … SELECT, are built apart from the visitor, and strip the template's
	// qualifier off their sources before they are paired.
	for _, tc := range []struct {
		name, sql string
		block     int
		segments  [][]string // the sources' segments before the strip and after it
	}{
		{
			"UNION right branch", "SELECT f FROM w UNION ALL SELECT x.f FROM S.w AS x JOIN S.h y ON x.id = y.id GROUP BY x.f", 1,
			[][]string{{"S", "W"}, {"W"}, {"S", "H"}, {"H"}},
		},
		{
			"UNION right branch, no alias", "SELECT f FROM w UNION ALL SELECT S.w.f FROM S.w JOIN S.h ON S.w.id = S.h.id GROUP BY S.w.f", 1,
			[][]string{{"S", "W"}, {"W"}, {"S", "H"}, {"H"}},
		},
		{
			"INSERT … SELECT", "INSERT INTO h SELECT x.id, x.f, x.g FROM S.w x JOIN S.h y ON x.id = y.id GROUP BY x.id, x.f, x.g", 0,
			[][]string{{"S", "W"}, {"W"}, {"S", "H"}, {"H"}},
		},
		{
			"INSERT … SELECT, aggregate", "INSERT INTO h SELECT id, SUM(f), SUM(g) FROM S.w GROUP BY id", 0,
			[][]string{{"S", "W"}, {"W"}},
		},
		{
			"subquery", "SELECT id FROM w WHERE id IN (SELECT id FROM S.w GROUP BY id)", 1,
			[][]string{{"S", "W"}, {"W"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := blockOf(t, tc.sql, tc.block)
			if !needsBinding(sq) {
				t.Fatal("the block needs no binding")
			}
			if !slices.Equal(sq.sourceSegments, tc.segments[0]) {
				t.Fatalf("the classified source is %v, want %v", sq.sourceSegments, tc.segments[0])
			}
			if _, err := buildLogicalPlanForSelectWithCatalog(sq, md, defaultEmbeddedTemplate); err != nil {
				t.Fatalf("the block does not build: %v", err)
			}
			if !slices.Equal(sq.sourceSegments, tc.segments[1]) {
				t.Errorf("the planner left the source as %v, want it stripped to %v", sq.sourceSegments, tc.segments[1])
			}
			if len(tc.segments) > 2 && (len(sq.joins) != 1 || !slices.Equal(sq.joins[0].segments, tc.segments[3])) {
				t.Errorf("the planner left the join's source as %v, want it stripped to %v", sq.joins, tc.segments[3])
			}
			if sq.bound == nil {
				t.Error("the rewritten block is not bound to its AST")
			}
		})
	}

	// A FROM name that is an enclosing FROM item (findCteMaybe): the visitor reads
	// it again as the table the item names, under the name as its explicit alias.
	t.Run("enclosing alias", func(t *testing.T) {
		t.Parallel()
		for _, sql := range []string{
			"SELECT id FROM w AS a WHERE EXISTS (SELECT f FROM a GROUP BY f)",
			"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM h JOIN a ON h.id = a.id)",
			"SELECT id FROM w AS a WHERE EXISTS (SELECT 1 FROM a JOIN h ON a.id = h.id GROUP BY a.f)",
		} {
			_, outer := blockOf(t, sql, 0)
			scope := resolverScope(buildSelectScope(outer, md, defaultEmbeddedTemplate, nil))
			if scope == nil {
				t.Fatalf("%q: no scope for the enclosing block", sql)
			}
			block, _ := blockOf(t, sql, 1)
			v := NewPlanVisitor(md)
			v.enclosingScope = scope
			fs, cls, _, err := v.classifySimpleTable(block)
			if err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
			sq := selectQueryFromClassification(cls, fs)
			rewritten := sq.tableAliasExplicit && slices.Equal(sq.sourceSegments, []string{"W"})
			for _, j := range sq.joins {
				rewritten = rewritten || j.aliasExplicit && slices.Equal(j.segments, []string{"W"})
			}
			if !rewritten {
				t.Fatalf("%q: the visitor did not read the enclosing alias again: %v %v", sql, sq.sourceSegments, sq.joins)
			}
			if err := bindBlock(sq); err != nil {
				t.Errorf("%q: the rewritten block does not pair: %v", sql, err)
			}
		}
	})
}

// A source the AST writes differently from the parse tree (another table, another
// alias, none, another AT alias) is the planner's own defect and fails the pairing,
// whatever the lists say: the same text parsed as the AST's is the control.
func TestPairBlockFailsOnASourceTheASTWritesDifferently(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sql, astText string }{
		{"a join's table", "SELECT a.x, COUNT(*) FROM a JOIN b y USING (i) GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a JOIN c y USING (i) GROUP BY a.x"},
		{"a join's alias", "SELECT a.x, COUNT(*) FROM a JOIN b y USING (i) GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a JOIN b z USING (i) GROUP BY a.x"},
		{"a join's alias dropped", "SELECT a.x, COUNT(*) FROM a JOIN b y USING (i) GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a JOIN b   USING (i) GROUP BY a.x"},
		{"a join's alias added", "SELECT a.x, COUNT(*) FROM a JOIN b   USING (i) GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a JOIN b y USING (i) GROUP BY a.x"},
		{"an AT alias", "SELECT a.x, COUNT(*) FROM a, a.arr AS e AT o GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a, a.arr AS e AT p GROUP BY a.x"},
		{"an AT alias dropped", "SELECT a.x, COUNT(*) FROM a, a.arr AS e AT o GROUP BY a.x", "SELECT a.x, COUNT(*) FROM a, a.arr AS e      GROUP BY a.x"},
		{"the primary table", "SELECT a, COUNT(*) FROM t x GROUP BY a", "SELECT a, COUNT(*) FROM u x GROUP BY a"},
		{"the primary alias", "SELECT a, COUNT(*) FROM t x GROUP BY a", "SELECT a, COUNT(*) FROM t y GROUP BY a"},
		{"the primary alias dropped", "SELECT a, COUNT(*) FROM t x GROUP BY a", "SELECT a, COUNT(*) FROM t   GROUP BY a"},
		{"a derived table's alias", "SELECT q.x, COUNT(*) FROM (SELECT 1 AS x FROM z) q GROUP BY q.x", "SELECT q.x, COUNT(*) FROM (SELECT 1 AS x FROM z) r GROUP BY q.x"},
		{"a qualified table", "SELECT a, COUNT(*) FROM s.t GROUP BY a", "SELECT a, COUNT(*) FROM u.t GROUP BY a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len(tc.sql) != len(tc.astText) {
				t.Fatal("the AST's text is not the same length, so its block would not span the block's")
			}
			bind := func(astText string) (*selectQuery, error) {
				root := parseWithoutAST(t, tc.sql, astText)
				sq, err := extractFromSimpleTable(simpleTablesOf(root)[0])
				if err != nil {
					t.Fatal(err)
				}
				expectAllUnlocated(root, sq)
				return sq, bindBlock(sq)
			}
			if sq, err := bind(tc.sql); err != nil || sq.bound == nil {
				t.Fatalf("the control block does not pair: %v", err)
			}
			sq, err := bind(tc.astText)
			requireNoAST(t, "a source written differently", err)
			if sq.bound != nil {
				t.Error("a block that failed to pair is bound")
			}
			if bb, err := sq.block.get(); err != nil || bb == nil {
				t.Errorf("the block was not located, so it is not the source that failed to pair: %v", err)
			}
		})
	}
}

// classifiedBlockWithStars is classifiedBlock with a star that expands to the
// named columns, as a block over a catalog classifies.
func classifiedBlockWithStars(t *testing.T, sql string, columns ...string) (*antlrgen.SimpleTableContext, *selectQuery) {
	t.Helper()
	var c ParseCache
	st, err := c.parseStatement(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	block := simpleTablesOf(st.root)[0]
	sq, err := extractFromSimpleTableWithStar(block, func(string) ([]projCol, bool) {
		cols := make([]projCol, len(columns))
		for i, name := range columns {
			cols[i] = projCol{name: name, bare: name, segs: []string{name}}
		}
		return cols, true
	})
	if err != nil {
		t.Fatalf("extract %q: %v", sql, err)
	}
	return block, sq
}

// A position key names the item its classifier took it from, whatever number of
// columns a star before it expands to: the item after a star is not the item the
// key names when the star expanded to two columns, to one, or to none.
func TestPositionKeysNameTheirItemPastAStar(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		columns   []string
	}{
		{"a star of two columns", "SELECT *, b, COUNT(*) FROM t GROUP BY 1, 2, 3", []string{"X", "Y"}},
		{"the item after it", "SELECT *, b, COUNT(*) FROM t GROUP BY 3", []string{"X", "Y"}},
		{"a star of one column", "SELECT *, b, c, COUNT(*) FROM t GROUP BY 2, 3", []string{"X"}},
		{"a star of no columns", "SELECT *, b, c, COUNT(*) FROM t GROUP BY 1, 2", nil},
		{"an item, a star, an item", "SELECT a, *, b, COUNT(*) FROM t GROUP BY 1, 2, 3, 4", []string{"X", "Y"}},
		{"an expression after a star", "SELECT *, b + 1, COUNT(*) FROM t GROUP BY 3", []string{"X", "Y"}},
		{"a qualified star", "SELECT t.*, b, COUNT(*) FROM t GROUP BY 1, 2, 3", []string{"X", "Y"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sq := classifiedBlockWithStars(t, tc.sql, tc.columns...)
			if len(sq.groupBy) == 0 || sq.groupBy[0].element == nil {
				t.Fatalf("the classifier recorded no element for its position key: %+v", sq.groupBy)
			}
			if err := bindBlock(sq); err != nil {
				t.Fatalf("the block does not pair: %v", err)
			}
		})
	}
	// The item after a star is exact: a key that moves to another item does not pair,
	// and neither does a column key that moves onto the star.
	for _, tc := range []struct {
		name, sql string
		columns   []string
		key, to   int // the key whose element moves, and the element it moves to
	}{
		{"a column of the star onto the item after it", "SELECT *, b, COUNT(*) FROM t GROUP BY 1", []string{"X", "Y"}, 0, 1},
		{"the item after a star onto the one after that", "SELECT *, b, c, COUNT(*) FROM t GROUP BY 3", []string{"X", "Y"}, 0, 2},
		{"the item after a star onto the one before it", "SELECT a, *, c, COUNT(*) FROM t GROUP BY 4", []string{"X", "Y"}, 0, 0},
		{"an expression onto the star", "SELECT *, b + 1, COUNT(*) FROM t GROUP BY 3", []string{"X", "Y"}, 0, 0},
	} {
		t.Run("moved: "+tc.name, func(t *testing.T) {
			t.Parallel()
			block, sq := classifiedBlockWithStars(t, tc.sql, tc.columns...)
			before := sq.groupBy[tc.key].element
			sq.groupBy[tc.key].element = block.SelectElements().AllSelectElement()[tc.to]
			if sq.groupBy[tc.key].element == before {
				t.Fatal("the mutation did not move the key")
			}
			expectAllUnlocated(block, sq)
			requireNoAST(t, "moved key", bindBlock(sq))
		})
	}
}

// A name that is the name of a record constructor, (T.*) or (*), is redirected to
// that item by the classifier as an alias is, and pairs with it.
func TestBlockPairsRecordConstructorNames(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"SELECT (t.*), COUNT(*) FROM t GROUP BY t",
		"SELECT (*), COUNT(*) FROM t GROUP BY t",
		"SELECT (x.*), COUNT(*) FROM t x GROUP BY x",
		"SELECT (t.*) AS r, COUNT(*) FROM t GROUP BY r",
		"SELECT (t.*), (u.*), COUNT(*) FROM t JOIN u ON t.i = u.i GROUP BY u",
	} {
		_, sq := classifiedBlock(t, sql)
		if len(sq.groupBy) == 0 || sq.groupBy[0].expr == nil {
			t.Errorf("%q: the classifier did not redirect the key to the item: %+v", sql, sq.groupBy)
			continue
		}
		if err := bindBlock(sq); err != nil {
			t.Errorf("%q: %v", sql, err)
		}
	}
}
