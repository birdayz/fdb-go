package planner

import (
	"database/sql/driver"
	"strconv"
	"strings"
	"testing"
)

// A statement with a GROUP BY key that faults, beside faults in other clauses,
// reports one error: the keys' own faults (a duplicate, an EXISTS, an unknown
// column, a position out of range, a subquery), and the FROM's ONs, the WHERE and
// the select list ahead of or behind them. The planner has no other way to
// choose, so the order is pinned here as an outcome of whole statements, as
// TestJoinOnDiagnosticOrder does for the ONs: the SQLSTATE and the message each
// ends in, "" and "" for a statement that plans. A statement's parameters follow
// its text after a "|": positional values by commas, or name=value pairs.

var groupByDiagnosticOrder = []diagnosticOrderCase{
	{"the same column twice", "SELECT f, COUNT(*) FROM w GROUP BY f, f", "42702", "Ambiguous columns for F"},
	{"a column and its qualified spelling", "SELECT f, COUNT(*) FROM w GROUP BY f, w.f", "42702", "Ambiguous columns for F"},
	{"a column and its template-qualified spelling", "SELECT f, COUNT(*) FROM w GROUP BY f, S.w.f", "42703", "Attempting to query non existing column S.W.F"},
	{"a column and a position naming it", "SELECT f, COUNT(*) FROM w GROUP BY f, 1", "42702", "Ambiguous columns for F"},
	{"a position and the column it names", "SELECT f, COUNT(*) FROM w GROUP BY 1, f", "42702", "Ambiguous columns for F"},
	{"a position twice", "SELECT f, COUNT(*) FROM w GROUP BY 1, 1", "42702", "Ambiguous columns for F"},
	{"two positions naming the same column", "SELECT f, f, COUNT(*) FROM w GROUP BY 1, 2", "42702", "Ambiguous columns for F"},
	{"an expression twice", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, f + g", "42702", "Ambiguous columns for f + g"},
	{"an expression and its respelling", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, (f + g)", "", ""},
	{"an expression and its commuted form", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, g + f", "", ""},
	{"an expression and a position naming it", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, 1", "42702", "Ambiguous columns for f + g"},
	{"a position and the expression it names", "SELECT f + g, COUNT(*) FROM w GROUP BY 1, f + g", "42702", "Ambiguous columns for f + g"},
	{"an expression and an alias naming it", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY f + g, x", "42702", "Ambiguous columns for f + g"},
	{"an alias and the expression it names", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY x, f + g", "42702", "Ambiguous columns for f + g"},
	{"an alias twice", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY x, x", "42702", "Ambiguous columns for f + g"},
	{"a column alias and the column", "SELECT f AS x, COUNT(*) FROM w GROUP BY x, f", "42703", "Attempting to query non existing column X"},
	{"two different expressions", "SELECT f + g, f * g, COUNT(*) FROM w GROUP BY f + g, f * g", "", ""},
	{"two different columns", "SELECT f, g, COUNT(*) FROM w GROUP BY f, g", "", ""},
	{"two GROUP BY aliases that clash", "SELECT f, g, COUNT(*) FROM w GROUP BY f AS a, g AS a", "42702", "duplicate alias \"A\" in GROUP BY"},
	{"two GROUP BY aliases that clash in case", "SELECT f, g, COUNT(*) FROM w GROUP BY f AS a, g AS A", "42702", "duplicate alias \"A\" in GROUP BY"},
	{"a GROUP BY alias on a repeated column", "SELECT f, COUNT(*) FROM w GROUP BY f AS a, f AS b", "42702", "Ambiguous columns for F"},
	{"a parameter twice, with equal values", "SELECT f + ?, COUNT(*) FROM w GROUP BY f + ?, f + ?|7,7,7", "42702", "Ambiguous columns for f + ?"},
	{"a parameter twice, with different values", "SELECT f + ?, COUNT(*) FROM w GROUP BY f + ?, f + ?|3,4,5", "", ""},
	{"a named parameter twice", "SELECT f + ?p, COUNT(*) FROM w GROUP BY f + ?p, f + ?p|p=5", "42702", "Ambiguous columns for f + ?p"},
	{"two named parameters, equal", "SELECT f + ?p, COUNT(*) FROM w GROUP BY f + ?p, f + ?q|p=5,q=5", "42702", "Ambiguous columns for f + ?q"},
	{"two named parameters, different", "SELECT f + ?p, COUNT(*) FROM w GROUP BY f + ?p, f + ?q|p=5,q=6", "", ""},
	{"a literal and a parameter, equal", "SELECT f + 7, COUNT(*) FROM w GROUP BY f + 7, f + ?|7", "42702", "Ambiguous columns for f + ?"},
	{"a literal and a parameter, different", "SELECT f + 7, COUNT(*) FROM w GROUP BY f + 7, f + ?|8", "", ""},
	{"a duplicate over a join", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f, w.f", "42702", "Ambiguous columns for W.F"},
	{"a column in two sources", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f, h.f", "", ""},
	{"a column in two sources, bare", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY f", "42702", "Ambiguous reference F"},
	{"an expression twice over a join", "SELECT w.f + h.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f + h.f, w.f + h.f", "42702", "Ambiguous columns for w.f + h.f"},
	{"a duplicate in a subquery", "SELECT w.id FROM w WHERE EXISTS (SELECT 1 FROM h GROUP BY f, f)", "42702", "Ambiguous columns for F"},
	{"a duplicate in a derived table", "SELECT * FROM (SELECT f, COUNT(*) FROM w GROUP BY f, f) q", "42702", "Ambiguous columns for F"},
	{"an expression duplicate in a derived table", "SELECT * FROM (SELECT f + g, COUNT(*) FROM w GROUP BY f + g, f + g) q", "42702", "Ambiguous columns for f + g"},
	{"a duplicate in a CTE", "WITH c AS (SELECT f, COUNT(*) FROM w GROUP BY f, f) SELECT * FROM c", "42702", "Ambiguous columns for F"},
	{"a duplicate in a union's later branch", "SELECT f, COUNT(*) FROM w GROUP BY f UNION ALL SELECT f, COUNT(*) FROM h GROUP BY f, f", "42702", "Ambiguous columns for F"},
	{"a duplicate in an INSERT … SELECT", "INSERT INTO h SELECT id, f, COUNT(*) FROM w GROUP BY id, f, f", "42702", "Ambiguous columns for F"},
	{"an EXISTS key", "SELECT COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key beside a column", "SELECT f, COUNT(*) FROM w GROUP BY f, EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"a NOT EXISTS key", "SELECT COUNT(*) FROM w GROUP BY NOT EXISTS (SELECT 1 FROM h)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key in an expression", "SELECT COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id) AND f > 1", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key named by a position", "SELECT EXISTS (SELECT 1 FROM h WHERE h.id = w.id), COUNT(*) FROM w GROUP BY 1", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key named by an alias", "SELECT EXISTS (SELECT 1 FROM h WHERE h.id = w.id) AS e, COUNT(*) FROM w GROUP BY e", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key before a duplicate", "SELECT f, COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id), f, f", "42702", "Ambiguous columns for F"},
	{"an EXISTS key after a duplicate", "SELECT f, COUNT(*) FROM w GROUP BY f, f, EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "42702", "Ambiguous columns for F"},
	{"an EXISTS key and an unknown column", "SELECT f, COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id), nope", "42703", "Attempting to query non existing column NOPE"},
	{"an unknown column and an EXISTS key", "SELECT f, COUNT(*) FROM w GROUP BY nope, EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "42703", "Attempting to query non existing column NOPE"},
	{"an EXISTS key and an ungrouped column", "SELECT g, COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key and a WHERE fault", "SELECT COUNT(*) FROM w WHERE nope = 1 GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "42703", "Attempting to query non existing column NOPE"},
	{"an EXISTS key and an ON fault", "SELECT COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an EXISTS key over a join", "SELECT COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key and a HAVING fault", "SELECT COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id) HAVING SUM(nope) > 1", "42703", "Attempting to query non existing column NOPE"},
	{"an EXISTS key in a subquery", "SELECT id FROM h WHERE EXISTS (SELECT COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id))", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key in a derived table", "SELECT * FROM (SELECT COUNT(*) FROM w GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)) q", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an EXISTS key in an ON's block", "SELECT COUNT(*) FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY EXISTS (SELECT 1 FROM h WHERE h.id = w.id)", "0AF00", "projected EXISTS in this query shape is not yet supported"},
	{"an unknown column", "SELECT COUNT(*) FROM w GROUP BY nope", "42703", "Attempting to query non existing column NOPE"},
	{"an unknown qualified column", "SELECT COUNT(*) FROM w GROUP BY w.nope", "42703", "Attempting to query non existing column W.NOPE"},
	{"an unknown source", "SELECT COUNT(*) FROM w GROUP BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"an unknown column in an expression", "SELECT COUNT(*) FROM w GROUP BY f + nope", "42703", "Attempting to query non existing column NOPE"},
	{"a position out of range", "SELECT f, COUNT(*) FROM w GROUP BY 3", "22023", "GROUP BY position 3 is out of range: SELECT list has 2 entries"},
	{"a position far out of range", "SELECT f, COUNT(*) FROM w GROUP BY 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 2 entries"},
	{"position zero", "SELECT f, COUNT(*) FROM w GROUP BY 0", "42803", "column \"F\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a negative number", "SELECT f, COUNT(*) FROM w GROUP BY -1", "42803", "column \"F\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a position out of range after an unknown column", "SELECT f, COUNT(*) FROM w GROUP BY nope, 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 2 entries"},
	{"an unknown column after a position out of range", "SELECT f, COUNT(*) FROM w GROUP BY 9, nope", "22023", "GROUP BY position 9 is out of range: SELECT list has 2 entries"},
	{"a position on a star", "SELECT *, COUNT(*) FROM w GROUP BY 1", "42803", "column \"W.F\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a position on a star, beyond it", "SELECT *, COUNT(*) FROM w GROUP BY 5", "42703", "Attempting to query non existing column COUNT(*)"},
	{"a position on a star, out of range", "SELECT * FROM w GROUP BY 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 4 entries"},
	{"a position after a qualified star", "SELECT w.*, COUNT(*) FROM w GROUP BY 3", "42803", "column \"W.ID\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a position on an aggregate", "SELECT f, COUNT(*) FROM w GROUP BY 2", "42703", "Attempting to query non existing column COUNT(*)"},
	{"a position on an expression", "SELECT f + g, COUNT(*) FROM w GROUP BY 1", "", ""},
	{"a position on an aliased expression", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY 1", "", ""},
	{"a position on a literal", "SELECT 1, COUNT(*) FROM w GROUP BY 1", "", ""},
	{"a position over a join", "SELECT w.f, h.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY 2", "0AF00", "post-aggregate projection contains an invalid native output ordinal"},
	{"an unknown column in a key, ON faults", "SELECT COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY nope", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an unknown column in a key, ON ok", "SELECT COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.nope", "42703", "Attempting to query non existing column W.NOPE"},
	{"an unknown column in a key, WHERE faults", "SELECT COUNT(*) FROM w WHERE w.nope2 = 1 GROUP BY nope", "42703", "Attempting to query non existing column W.NOPE2"},
	{"an unknown column in a key, select list faults", "SELECT w.nosel, COUNT(*) FROM w GROUP BY nope", "42703", "Attempting to query non existing column NOPE"},
	{"a position out of range, ON faults", "SELECT f, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 2 entries"},
	{"a position out of range, WHERE faults", "SELECT f, COUNT(*) FROM w WHERE nope = 1 GROUP BY 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 2 entries"},
	{"a duplicate, ON faults", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY w.f, w.f", "42702", "Ambiguous columns for W.F"},
	{"a duplicate, ON ok, WHERE faults", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id WHERE w.nope2 = 1 GROUP BY w.f, w.f", "42702", "Ambiguous columns for W.F"},
	{"a duplicate, select list faults", "SELECT w.nosel, COUNT(*) FROM w GROUP BY w.f, w.f", "42702", "Ambiguous columns for F"},
	{"a duplicate, ungrouped column", "SELECT g, COUNT(*) FROM w GROUP BY f, f", "42702", "Ambiguous columns for F"},
	{"a duplicate, HAVING faults", "SELECT f, COUNT(*) FROM w GROUP BY f, f HAVING SUM(nope) > 1", "42702", "Ambiguous columns for F"},
	{"a duplicate, aggregate operand faults", "SELECT f, SUM(nope) FROM w GROUP BY f, f", "42702", "Ambiguous columns for F"},
	{"a duplicate, ORDER BY faults", "SELECT f, COUNT(*) FROM w GROUP BY f, f ORDER BY nope", "42702", "Ambiguous columns for F"},
	{"a duplicate expression, ON faults", "SELECT f + g, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY f + g, f + g", "42703", "Attempting to query non existing column W.NOPE1"},
	{"a duplicate expression, WHERE faults", "SELECT f + g, COUNT(*) FROM w WHERE nope = 1 GROUP BY f + g, f + g", "42702", "Ambiguous columns for f + g"},
	{"a duplicate expression, select list faults", "SELECT nosel, COUNT(*) FROM w GROUP BY f + g, f + g", "42702", "Ambiguous columns for f + g"},
	{"a duplicate expression and an unknown column", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, f + g, nope", "42702", "Ambiguous columns for f + g"},
	{"an unknown column in a second expression key", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, f + nope", "42703", "Attempting to query non existing column NOPE"},
	{"an unknown column in a second expression key, a duplicate before it", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g, f + g, f + nope", "42702", "Ambiguous columns for f + g"},
	{"an unknown column in a first expression key, a duplicate after it", "SELECT f + g, COUNT(*) FROM w GROUP BY f + nope, f + g, f + g", "42702", "Ambiguous columns for f + g"},
	{"a duplicate column and an unknown expression key", "SELECT f, COUNT(*) FROM w GROUP BY f, f, f + nope", "42702", "Ambiguous columns for F"},
	{"a scalar subquery key", "SELECT COUNT(*) FROM w GROUP BY (SELECT MAX(id) FROM h)", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"a scalar subquery key beside a column", "SELECT f, COUNT(*) FROM w GROUP BY f, (SELECT MAX(id) FROM h)", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"a correlated subquery key", "SELECT COUNT(*) FROM w GROUP BY (SELECT COUNT(*) FROM h WHERE h.f = w.f)", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"an IN subquery key", "SELECT COUNT(*) FROM w GROUP BY f IN (SELECT id FROM h)", "none", "expr.WalkExpression: unsupported shape: IN with subquery"},
	{"an IN list key", "SELECT COUNT(*) FROM w GROUP BY f IN (1, 2)", "", ""},
	{"a subquery key that faults", "SELECT COUNT(*) FROM w GROUP BY (SELECT MAX(nope) FROM h)", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"two equal subquery keys", "SELECT COUNT(*) FROM w GROUP BY (SELECT MAX(id) FROM h), (SELECT MAX(id) FROM h)", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"a subquery key, a duplicate after it", "SELECT f, COUNT(*) FROM w GROUP BY (SELECT MAX(id) FROM h), f, f", "42702", "Ambiguous columns for F"},
	{"a subquery key, an ON fault", "SELECT COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY (SELECT MAX(id) FROM h)", "42703", "Attempting to query non existing column W.NOPE1"},
	{"a subquery key, a WHERE fault", "SELECT COUNT(*) FROM w WHERE nope = 1 GROUP BY (SELECT MAX(id) FROM h)", "42703", "Attempting to query non existing column NOPE"},
	{"a subquery key named by a position", "SELECT (SELECT MAX(id) FROM h), COUNT(*) FROM w GROUP BY 1", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"a subquery key named by an alias", "SELECT (SELECT MAX(id) FROM h) AS m, COUNT(*) FROM w GROUP BY m", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"a subquery key in a derived table", "SELECT * FROM (SELECT COUNT(*) FROM w GROUP BY (SELECT MAX(id) FROM h)) q", "none", "expr.WalkExpression: unsupported shape: scalar subquery (no SubqueryPlanner)"},
	{"an alias of an expression", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY x", "", ""},
	{"an alias of a column", "SELECT f AS x, COUNT(*) FROM w GROUP BY x", "42703", "Attempting to query non existing column X"},
	{"an alias that shadows a column", "SELECT g AS f, COUNT(*) FROM w GROUP BY f", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"an alias of an expression that shadows a column", "SELECT g + 1 AS f, COUNT(*) FROM w GROUP BY f", "", ""},
	{"an alias, different case", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY X", "", ""},
	{"an alias that is not defined", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY y", "42703", "Attempting to query non existing column Y"},
	{"an alias of an aggregate", "SELECT COUNT(*) AS c FROM w GROUP BY c", "42703", "Attempting to query non existing column C"},
	{"an alias of an expression, a qualified column beside it", "SELECT f + g AS x, w.g, COUNT(*) FROM w GROUP BY x, w.g", "", ""},
	{"two aliases of the same expression", "SELECT f + g AS x, f + g AS y, COUNT(*) FROM w GROUP BY x, y", "42702", "Ambiguous columns for f + g"},
	{"an alias, ON faults", "SELECT f + g AS x, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY x", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an alias, WHERE faults", "SELECT f + g AS x, COUNT(*) FROM w WHERE nope = 1 GROUP BY x", "42703", "Attempting to query non existing column NOPE"},
	{"an alias of an expression with an unknown column", "SELECT f + nope AS x, COUNT(*) FROM w GROUP BY x", "42703", "Attempting to query non existing column NOPE"},
	{"an alias of an expression with an unknown column, ON faults", "SELECT f + nope AS x, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY x", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an alias key, a duplicate after it", "SELECT f + g AS x, COUNT(*) FROM w GROUP BY x, f + g", "42702", "Ambiguous columns for f + g"},
	{"an alias in a derived table", "SELECT * FROM (SELECT f + g AS x, COUNT(*) FROM w GROUP BY x) q", "", ""},
	{"an alias over a join", "SELECT w.f + h.f AS x, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY x", "", ""},
	{"a GROUP BY alias of an expression", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g AS x", "", ""},
	{"a GROUP BY alias of a position", "SELECT f + g, COUNT(*) FROM w GROUP BY 1 AS x", "", ""},
	{"a column key", "SELECT f, COUNT(*) FROM w GROUP BY f", "", ""},
	{"an expression key", "SELECT f + g, COUNT(*) FROM w GROUP BY f + g", "", ""},
	{"a position key", "SELECT f + g, COUNT(*) FROM w GROUP BY 1", "", ""},
	{"a constant expression key", "SELECT COUNT(*) FROM w GROUP BY 3 + 4", "", ""},
	{"a parameter key", "SELECT COUNT(*) FROM w GROUP BY ?|3", "", ""},
	{"an expression with a parameter key", "SELECT f + ?, COUNT(*) FROM w GROUP BY f + ?|3,3", "", ""},
	{"an expression with a named parameter key", "SELECT f + ?p, COUNT(*) FROM w GROUP BY f + ?p|p=3", "", ""},
	{"expression keys over a join", "SELECT w.f + h.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f + h.f", "", ""},
	{"expression keys over a left join", "SELECT w.f + h.g, COUNT(*) FROM w LEFT JOIN h ON w.id = h.id GROUP BY w.f + h.g, w.g * 2", "", ""},
	{"a struct-free CASE key", "SELECT CASE WHEN f > 1 THEN 1 ELSE 0 END, COUNT(*) FROM w GROUP BY CASE WHEN f > 1 THEN 1 ELSE 0 END", "", ""},
	{"keys over a USING join", "SELECT w.f + h.f, COUNT(*) FROM w JOIN h USING (id) GROUP BY w.f + h.f, w.g", "", ""},
	{"keys over a derived table", "SELECT q.f + q.g, COUNT(*) FROM (SELECT f, g FROM w) q GROUP BY q.f + q.g, q.f", "", ""},
	{"a position on a star beside a column", "SELECT *, f FROM w GROUP BY 1, 2, 3, 4", "", ""},
	{"an ON exists, expression keys", "SELECT w.f + 1, COUNT(*) FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY w.f + 1, w.f + 2", "", ""},
	{"an ON subquery, expression keys", "SELECT w.f + 1, COUNT(*) FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) GROUP BY w.f + 1, w.f + 2", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"an ON that faults after a first valid join, a duplicate key", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id JOIN r ON r.nope1 = w.id GROUP BY w.f, w.f", "42702", "Ambiguous columns for W.F"},
	{"an ON that faults, an EXISTS key and a duplicate", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY w.f, w.f, EXISTS (SELECT 1 FROM r)", "42702", "Ambiguous columns for W.F"},
	{"keys beside a HAVING, a subquery in HAVING", "SELECT f, COUNT(*) FROM w GROUP BY f HAVING EXISTS (SELECT 1 FROM h)", "42803", "Invalid reference to non-grouping expression EXISTS(SELECT1FROMh)"},
}

func TestGroupByDiagnosticOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range groupByDiagnosticOrder {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sql, args := splitStatementArgs(tc.sql)
			code, message := planOutcomeWithArgs(sql, args)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// splitStatementArgs separates a case's text from its parameters.
func splitStatementArgs(s string) (string, []driver.NamedValue) {
	sql, params, found := strings.Cut(s, "|")
	if !found {
		return sql, nil
	}
	var args []driver.NamedValue
	for i, p := range strings.Split(params, ",") {
		if name, v, named := strings.Cut(p, "="); named {
			n, _ := strconv.ParseInt(v, 10, 64)
			args = append(args, driver.NamedValue{Name: name, Value: n})
			continue
		}
		n, _ := strconv.ParseInt(p, 10, 64)
		args = append(args, driver.NamedValue{Ordinal: i + 1, Value: n})
	}
	return sql, args
}

// planOutcomeWithArgs is planOutcome for a statement with parameters.
func planOutcomeWithArgs(sql string, args []driver.NamedValue) (code, message string) {
	if args == nil {
		return planOutcome(sql)
	}
	_, err := PlanPhysicalForTestWithArgs(sql, rewriteDDL, args, nil, nil, nil)
	return outcomeOf(err)
}
