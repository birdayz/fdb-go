package planner

import "testing"

// The grouping check pairs a block's HAVING and QUALIFY at the early site, before the
// build binds the rest, and the faults the statement holds in its other clauses win or
// lose against it as they always did. A statement with an earlier user error (the
// select list, a key, an aggregate operand, ORDER BY, an ON) beside an odd ON (USING,
// a comma or cross join, a subquery, EXISTS, a parameter, quoted names, a derived table
// or a CTE as a source) or an odd HAVING or QUALIFY (after the aggregate, with both, a
// subquery, EXISTS, parameters, no GROUP BY, an alias, an outer reference) ends in the
// SQLSTATE and message pinned here, "" and "" for one that plans.

var earlyGroupingSiteDiagnosticOrder = []diagnosticOrderCase{
	{"USING join, select list faults, HAVING ok", "SELECT w.nosel, COUNT(*) FROM w JOIN h USING (id) GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"USING join, HAVING faults, select list ok", "SELECT w.f, COUNT(*) FROM w JOIN h USING (id) GROUP BY w.f HAVING SUM(w.nope1) > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"USING join, key faults, HAVING faults", "SELECT w.f, COUNT(*) FROM w JOIN h USING (id) GROUP BY w.nope1 HAVING g > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"USING then an ON, ORDER BY faults", "SELECT w.f FROM w JOIN h USING (id) JOIN r ON r.id = w.id GROUP BY w.f HAVING COUNT(*) > 1 ORDER BY w.nope1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"USING then an ON, ungrouped list column and HAVING", "SELECT w.g FROM w JOIN h USING (id) JOIN r ON r.id = w.id GROUP BY w.f HAVING COUNT(*) > 1", "42803", "column \"W.G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"comma join, select list faults, HAVING ok", "SELECT w.nosel FROM w, h WHERE w.id = h.id GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"comma join, ungrouped HAVING column", "SELECT w.f FROM w, h WHERE w.id = h.id GROUP BY w.f HAVING h.g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"comma join then an ON, HAVING ok, key faults", "SELECT w.f FROM w, h JOIN r ON r.id = h.id GROUP BY w.nope1 HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"cross join with an ON, select list faults", "SELECT w.nosel FROM w CROSS JOIN h ON w.id = h.id GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"cross join with an ON, QUALIFY faults", "SELECT w.f FROM w CROSS JOIN h ON w.id = h.id GROUP BY w.f QUALIFY w.g > 1", "42703", "Attempting to query non existing column G"},
	{"a left join's EXISTS ON, select list faults", "SELECT w.nosel FROM w LEFT JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"a left join's EXISTS ON, HAVING ungrouped", "SELECT w.f FROM w LEFT JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY w.f HAVING h.g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a scalar subquery ON, select list faults", "SELECT w.nosel FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"a scalar subquery ON, key faults", "SELECT w.f FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) GROUP BY w.nope1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an IN subquery ON, ORDER BY faults", "SELECT w.f FROM w JOIN h ON h.id IN (SELECT id FROM r) GROUP BY w.f ORDER BY w.nope1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"an IN list ON with NULL, HAVING faults", "SELECT w.f FROM w JOIN h ON h.id IN (1, NULL) GROUP BY w.f HAVING SUM(w.nope1) > 1", "42809", "NULL values are not allowed in the IN list"},
	{"a non-boolean ON, select list faults", "SELECT w.nosel FROM w JOIN h ON w.f GROUP BY w.f HAVING COUNT(*) > 1", "42804", "expected boolean expression, got type LONG NULL"},
	{"a non-boolean ON, HAVING ungrouped", "SELECT w.f FROM w JOIN h ON w.f GROUP BY w.f HAVING w.g > 1", "42804", "expected boolean expression, got type LONG NULL"},
	{"an ON type mismatch, ORDER BY faults", "SELECT w.f FROM w JOIN h ON w.s = h.id GROUP BY w.f ORDER BY w.nope1", "42804", "The operands of a comparison operator are not compatible."},
	{"an ON naming a later source, select list faults", "SELECT w.nosel FROM w JOIN h ON r.id = h.id JOIN r ON r.id = w.id GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"an ON naming a later source, HAVING ok", "SELECT w.f FROM w JOIN h ON r.id = h.id JOIN r ON r.id = w.id GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column R.ID"},
	{"a quoted ON, select list faults", "SELECT w.nosel FROM w JOIN h ON \"W\".\"ID\" = \"H\".\"ID\" GROUP BY w.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"a quoted lower-case ON, HAVING ungrouped", "SELECT w.f FROM w JOIN h ON \"w\".\"id\" = h.id GROUP BY w.f HAVING w.g > 1", "42703", "Attempting to query non existing column w.id"},
	{"a parameter in the ON, select list faults", "SELECT w.nosel FROM w JOIN h ON w.id = h.id AND w.f > ? GROUP BY w.f HAVING COUNT(*) > 1|5", "42703", "Attempting to query non existing column W.NOSEL"},
	{"a parameter in the ON and in HAVING, key faults", "SELECT w.f FROM w JOIN h ON w.id = h.id AND w.f > ? GROUP BY w.nope1 HAVING SUM(w.g) > ?|5,6", "42703", "Attempting to query non existing column W.NOPE1"},
	{"a named parameter in the ON, HAVING ungrouped", "SELECT w.f FROM w JOIN h ON w.id = h.id AND w.f > ?p GROUP BY w.f HAVING w.g > ?p|p=5", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a derived table's ON, select list faults", "SELECT q.nosel FROM w JOIN (SELECT id, f FROM h) q ON q.id = w.id GROUP BY q.f HAVING COUNT(*) > 1", "42703", "Attempting to query non existing column Q.NOSEL"},
	{"a derived table's ON, ORDER BY faults", "SELECT q.f FROM w JOIN (SELECT id, f FROM h) q ON q.id = w.id GROUP BY q.f ORDER BY q.nope1", "42703", "Attempting to query non existing column Q.NOPE1"},
	{"a CTE source's ON, HAVING ungrouped", "WITH c AS (SELECT id, f FROM h) SELECT c.f FROM w JOIN c ON c.id = w.id GROUP BY c.f HAVING w.g > 1", "42803", "Invalid reference to non-grouping expression W.G#2"},
	{"an ON faulting too, select list faults", "SELECT w.nosel FROM w JOIN h ON h.nope2 = w.id GROUP BY w.f HAVING SUM(w.nope1) > 1", "42703", "Attempting to query non existing column H.NOPE2"},
	{"an ON faulting, key faults", "SELECT w.f FROM w JOIN h ON h.nope2 = w.id GROUP BY w.nope1", "42703", "Attempting to query non existing column H.NOPE2"},
	{"an ON in a grouped subquery, select list faults", "SELECT id FROM r WHERE EXISTS (SELECT w.nosel FROM w JOIN h ON w.id = h.id GROUP BY w.f HAVING COUNT(*) > 1)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"an outer reference in an ON, HAVING ungrouped", "SELECT id FROM r WHERE EXISTS (SELECT w.f FROM w JOIN h ON w.id = h.id AND h.f = r.id GROUP BY w.f HAVING w.g > 1)", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"QUALIFY after the aggregate, select list faults", "SELECT w.nosel, COUNT(*) FROM w GROUP BY w.f QUALIFY w.f > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"QUALIFY after the aggregate, key faults", "SELECT w.f FROM w GROUP BY w.nope1 QUALIFY w.f > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"QUALIFY after the aggregate, ORDER BY faults", "SELECT w.f FROM w GROUP BY w.f QUALIFY w.f > 1 ORDER BY w.nope1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"HAVING and QUALIFY, select list faults", "SELECT w.nosel FROM w GROUP BY w.f HAVING COUNT(*) > 1 QUALIFY w.f > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING and QUALIFY, QUALIFY faults, HAVING ungrouped", "SELECT w.f FROM w GROUP BY w.f HAVING w.g > 1 QUALIFY w.nope1 > 1", "42703", "Attempting to query non existing column NOPE1"},
	{"HAVING with a scalar subquery, select list faults", "SELECT w.nosel FROM w GROUP BY w.f HAVING SUM(w.g) > (SELECT MAX(id) FROM r)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING with EXISTS, key faults", "SELECT w.f FROM w GROUP BY w.nope1 HAVING EXISTS (SELECT 1 FROM r WHERE r.id = w.f)", "42703", "Attempting to query non existing column W.NOPE1"},
	{"HAVING with EXISTS, select list faults", "SELECT w.nosel FROM w GROUP BY w.f HAVING EXISTS (SELECT 1 FROM r WHERE r.id = w.f)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING with a parameter, select list faults", "SELECT w.nosel FROM w GROUP BY w.f HAVING SUM(w.g) > ?|5", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING with a named parameter twice, ORDER BY faults", "SELECT w.f FROM w GROUP BY w.f HAVING SUM(w.g) > ?p AND MAX(w.g) < ?p ORDER BY w.nope1|p=5", "42703", "Attempting to query non existing column W.NOPE1"},
	{"HAVING without GROUP BY, select list faults", "SELECT w.nosel, SUM(w.g) FROM w HAVING SUM(w.g) > 1", "42803", "column \"W.NOSEL\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"HAVING without GROUP BY, ungrouped column", "SELECT SUM(w.g) FROM w HAVING w.f > 1", "42803", "Invalid reference to non-grouping expression W.F#1"},
	{"HAVING an alias of the list, select list faults", "SELECT w.nosel, SUM(w.g) AS t FROM w GROUP BY w.f HAVING t > 1", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING an aggregate the list lacks, key faults", "SELECT w.f FROM w GROUP BY w.nope1 HAVING MAX(w.g) > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"HAVING over a join, the other source's column, ORDER BY faults", "SELECT w.f FROM w JOIN h ON w.id = h.id GROUP BY w.f HAVING h.g > 1 ORDER BY w.nope1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"HAVING with an outer reference, select list faults", "SELECT id FROM r WHERE EXISTS (SELECT w.nosel FROM w GROUP BY w.g HAVING r.id > 1)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"HAVING with an outer reference, ungrouped column", "SELECT id FROM r WHERE EXISTS (SELECT w.g FROM w GROUP BY w.g HAVING r.id > 1 AND w.f > 1)", "42803", "column \"F\" must appear in the GROUP BY clause or be used in an aggregate function"},
}

func TestEarlyGroupingSiteDiagnosticOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range earlyGroupingSiteDiagnosticOrder {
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
