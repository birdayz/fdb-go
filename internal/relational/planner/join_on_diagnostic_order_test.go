package planner

import (
	"errors"
	"strings"
	"testing"

	api "fdb.dev/internal/relational/relapi"
)

// A statement with a fault in two or more clauses reports one of them: the
// FROM's ONs come first, in join order, then the WHERE, then the select list,
// and a fault in two clauses on one column keeps the select list's qualified
// spelling. The planner has no other way to choose, so the order is pinned here
// as an outcome of whole statements: the SQLSTATE and the message each ends in,
// "" and "" for a statement that plans.

type diagnosticOrderCase struct{ name, sql, code, message string }

var joinOnDiagnosticOrder = []diagnosticOrderCase{
	{"on and where: the ON's fault comes first", "SELECT w.id FROM w JOIN h ON w.nope1 = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"on ok, where faults", "SELECT w.id FROM w JOIN h ON w.id = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"on ok, where faults in its second conjunct", "SELECT w.id FROM w JOIN h ON w.id = h.id WHERE w.f = 1 AND h.nope2 = 2", "42703", "Attempting to query non existing column H.NOPE2"},
	{"on and where: ON's ambiguity before WHERE's missing column", "SELECT w.id FROM w JOIN h ON id = h.id WHERE w.nope2 = 1", "42702", "Ambiguous reference ID"},
	{"on and where: ON's missing source", "SELECT w.id FROM w JOIN h ON zz.id = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column ZZ.ID"},
	{"two ONs: the first's fault first", "SELECT w.id FROM w JOIN h ON h.nope1 = 1 JOIN r ON r.nope2 = 1 WHERE w.nope3 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"two ONs: only the second faults", "SELECT w.id FROM w JOIN h ON h.id = w.id JOIN r ON r.nope2 = w.id WHERE w.nope3 = 1", "42703", "Attempting to query non existing column R.NOPE2"},
	{"an ON naming a later source", "SELECT w.id FROM w JOIN h ON r.id = h.id JOIN r ON r.id = w.id WHERE w.nope3 = 1", "42703", "Attempting to query non existing column W.NOPE3"},
	{"comma item, ON, WHERE", "SELECT w.id FROM w, h JOIN r ON r.nope1 = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column R.NOPE1"},
	{"left join ON and WHERE", "SELECT w.id FROM w LEFT JOIN h ON h.nope1 = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"right join ON and WHERE", "SELECT w.id FROM w RIGHT JOIN h ON h.nope1 = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"full join ON and WHERE", "SELECT w.id FROM w FULL JOIN h ON h.nope1 = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"cross join with an ON", "SELECT w.id FROM w CROSS JOIN h ON h.nope1 = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"non-boolean ON", "SELECT w.id FROM w JOIN h ON w.f WHERE w.nope2 = 1", "42804", "expected boolean expression, got type LONG NULL"},
	{"non-boolean ON alone", "SELECT w.id FROM w JOIN h ON w.f", "42804", "expected boolean expression, got type LONG NULL"},
	{"on type mismatch", "SELECT w.id FROM w JOIN h ON w.s = h.id", "42804", "The operands of a comparison operator are not compatible."},
	{"on and select list: the ON's fault comes first", "SELECT w.nosel FROM w JOIN h ON w.nope1 = h.id", "42703", "Attempting to query non existing column W.NOPE1"},
	{"on ok, select list faults", "SELECT w.nosel FROM w JOIN h ON w.id = h.id", "42703", "Attempting to query non existing column W.NOSEL"},
	{"on, select list and where", "SELECT w.nosel FROM w JOIN h ON w.nope1 = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"select list and where, ON ok", "SELECT w.nosel FROM w JOIN h ON w.id = h.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"select list ambiguity, ON missing column", "SELECT id FROM w JOIN h ON w.nope1 = h.id", "42703", "Attempting to query non existing column W.NOPE1"},
	{"select list ambiguity, ON ok", "SELECT id FROM w JOIN h ON w.id = h.id", "42702", "Ambiguous reference ID"},
	{"select star, ON faults", "SELECT * FROM w JOIN h ON w.nope1 = h.id", "42703", "Attempting to query non existing column W.NOPE1"},
	{"aggregate over an ON fault", "SELECT COUNT(*) FROM w JOIN h ON w.nope1 = h.id", "42703", "Attempting to query non existing column W.NOPE1"},
	{"group by fault, ON ok", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.nope3", "42703", "Attempting to query non existing column W.NOPE3"},
	{"group by fault, ON faults", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY w.nope3", "42703", "Attempting to query non existing column W.NOPE1"},
	{"having fault, ON faults", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.nope1 = h.id GROUP BY w.f HAVING SUM(w.nope4) > 1", "42703", "Attempting to query non existing column W.NOPE1"},
	{"having fault, ON ok", "SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f HAVING SUM(w.nope4) > 1", "42703", "Attempting to query non existing column W.NOPE4"},
	{"aggregate operand fault, ON faults", "SELECT SUM(w.nope4) FROM w JOIN h ON w.nope1 = h.id", "42703", "Attempting to query non existing column W.NOPE1"},
	{"order by fault, ON faults", "SELECT w.id FROM w JOIN h ON w.nope1 = h.id ORDER BY w.nope5", "42703", "Attempting to query non existing column W.NOPE1"},
	{"order by fault, ON ok", "SELECT w.id FROM w JOIN h ON w.id = h.id ORDER BY w.nope5", "42703", "Attempting to query non existing column W.NOPE5"},
	{"the same column in select, ON and WHERE", "SELECT d.cc FROM w d JOIN h ON d.cc = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column in ON and WHERE", "SELECT d.id FROM w d JOIN h ON d.cc = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column in select and ON", "SELECT d.cc FROM w d JOIN h ON d.cc = h.id", "42703", "Attempting to query non existing column D.CC"},
	{"the same column in select and WHERE", "SELECT d.cc FROM w d JOIN h ON d.id = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column, bare in the select list", "SELECT cc FROM w d JOIN h ON d.cc = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column, bare in the WHERE", "SELECT d.cc FROM w d JOIN h ON d.cc = h.id WHERE cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column, bare in the ON", "SELECT d.cc FROM w d JOIN h ON cc = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column in a second ON", "SELECT d.cc FROM w d JOIN h ON d.id = h.id JOIN r ON r.id = d.cc WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column in a left join", "SELECT d.cc FROM w d LEFT JOIN h ON d.cc = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column, another case", "SELECT d.CC FROM w d JOIN h ON d.cc = h.id WHERE D.Cc = 1", "42703", "Attempting to query non existing column D.CC"},
	{"the same column, quoted", "SELECT d.\"cc\" FROM w d JOIN h ON d.\"cc\" = h.id WHERE d.cc = 1", "42703", "Attempting to query non existing column D.cc"},
	{"different columns of one source", "SELECT d.c1 FROM w d JOIN h ON d.c2 = h.id WHERE d.c3 = 1", "42703", "Attempting to query non existing column D.C2"},
	{"the same column of an unaliased source", "SELECT w.cc FROM w JOIN h ON w.cc = h.id WHERE w.cc = 1", "42703", "Attempting to query non existing column W.CC"},
	{"the same column of a second source", "SELECT h.cc FROM w JOIN h ON h.cc = w.id WHERE h.cc = 1", "42703", "Attempting to query non existing column H.CC"},
	{"EXISTS in an inner ON, WHERE faults", "SELECT w.id FROM w JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"EXISTS in an inner ON, select list faults", "SELECT w.nosel FROM w JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"EXISTS in an inner ON, another conjunct faults", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) AND h.nope1 = w.id", "42703", "Attempting to query non existing column H.NOPE1"},
	{"EXISTS in an inner ON, another conjunct faults, WHERE too", "SELECT w.id FROM w JOIN h ON h.nope1 = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column H.NOPE1"},
	{"EXISTS in an inner ON, its body faults", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.nope1 = w.id)", "42703", "Attempting to query non existing column R.NOPE1"},
	{"EXISTS in an inner ON, its body faults, WHERE too", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.nope1 = w.id) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"EXISTS in an inner ON, its body faults, select list too", "SELECT w.nosel FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.nope1 = w.id)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"EXISTS in an inner ON naming a later source", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) JOIN r ON r.id = h.id", "", ""},
	{"EXISTS in an inner ON, a second ON faults", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) JOIN r ON r.nope1 = h.id", "42703", "Attempting to query non existing column R.NOPE1"},
	{"EXISTS in an inner ON, a first ON faults", "SELECT w.id FROM w JOIN h ON h.nope1 = 1 JOIN r ON EXISTS (SELECT 1 FROM r r2 WHERE r2.id = w.id)", "42703", "Attempting to query non existing column H.NOPE1"},
	{"EXISTS in an ON, ok", "SELECT w.id FROM w JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "", ""},
	{"EXISTS in an ON, ok, with WHERE", "SELECT w.id FROM w JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) WHERE w.f > 1", "", ""},
	{"NOT EXISTS in an ON", "SELECT w.id FROM w JOIN h ON h.id = w.id AND NOT EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "", ""},
	{"EXISTS in a left join's ON", "SELECT w.id FROM w LEFT JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "0AF00", "EXISTS in an OUTER JOIN ON clause is not yet supported"},
	{"EXISTS in a left join's ON, WHERE faults", "SELECT w.id FROM w LEFT JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"EXISTS in a left join's ON, select list faults", "SELECT w.nosel FROM w LEFT JOIN h ON h.id = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"EXISTS in a left join's ON, another conjunct faults", "SELECT w.id FROM w LEFT JOIN h ON h.nope1 = w.id AND EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "42703", "Attempting to query non existing column H.NOPE1"},
	{"EXISTS in a right join's ON", "SELECT w.id FROM w RIGHT JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "0AF00", "EXISTS in an OUTER JOIN ON clause is not yet supported"},
	{"EXISTS in a full join's ON", "SELECT w.id FROM w FULL JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id)", "0AF00", "EXISTS in an OUTER JOIN ON clause is not yet supported"},
	{"EXISTS in an ON with a scalar subquery beside it", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) AND h.id = (SELECT MAX(id) FROM r)", "", ""},
	{"EXISTS in an ON, over a derived table", "SELECT w.id FROM w JOIN (SELECT id FROM h) q ON EXISTS (SELECT 1 FROM r WHERE r.id = q.id)", "", ""},
	{"EXISTS in an ON, the comma item before it", "SELECT w.id FROM w, h JOIN r ON EXISTS (SELECT 1 FROM w x WHERE x.id = r.id)", "", ""},
	{"EXISTS in an ON, correlated to the second source", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = h.id)", "", ""},
	{"two EXISTS in an ON", "SELECT w.id FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) AND EXISTS (SELECT 1 FROM r WHERE r.id = h.id)", "", ""},
	{"EXISTS in an ON, with grouping", "SELECT w.f, COUNT(*) FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY w.f", "", ""},
	{"EXISTS in an ON, grouping faults", "SELECT w.f, COUNT(*) FROM w JOIN h ON EXISTS (SELECT 1 FROM r WHERE r.id = w.id) GROUP BY w.nope3", "42703", "Attempting to query non existing column W.NOPE3"},
	{"EXISTS in an ON, in a subquery's block", "SELECT w.id FROM w WHERE EXISTS (SELECT 1 FROM h JOIN r ON EXISTS (SELECT 1 FROM w x WHERE x.id = r.id))", "", ""},
	{"a scalar subquery in an ON", "SELECT w.id FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"an IN subquery in an ON", "SELECT w.id FROM w JOIN h ON h.id IN (SELECT id FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"a scalar subquery in an ON, WHERE faults", "SELECT w.id FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"a scalar subquery in an ON, select list faults", "SELECT w.nosel FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"a scalar subquery in an ON, another conjunct faults", "SELECT w.id FROM w JOIN h ON h.nope1 = w.id AND h.id = (SELECT MAX(id) FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"a scalar subquery in an ON, the subquery faults", "SELECT w.id FROM w JOIN h ON h.id = (SELECT MAX(nope6) FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"a scalar subquery in a second ON, the first faults", "SELECT w.id FROM w JOIN h ON h.nope1 = w.id JOIN r ON r.id = (SELECT MAX(id) FROM h)", "42703", "Attempting to query non existing column H.NOPE1"},
	{"a scalar subquery in a first ON, the second faults", "SELECT w.id FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) JOIN r ON r.nope1 = w.id", "42703", "Attempting to query non existing column R.NOPE1"},
	{"a scalar subquery in a left join's ON", "SELECT w.id FROM w LEFT JOIN h ON h.id = (SELECT MAX(id) FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"an IN subquery in an ON, WHERE faults", "SELECT w.id FROM w JOIN h ON h.id IN (SELECT id FROM r) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"an IN list in an ON", "SELECT w.id FROM w JOIN h ON h.id IN (1, 2, 3)", "", ""},
	{"an IN list with NULL in an ON", "SELECT w.id FROM w JOIN h ON h.id IN (1, NULL)", "42809", "NULL values are not allowed in the IN list"},
	{"an IN list in an ON, WHERE faults", "SELECT w.id FROM w JOIN h ON h.id IN (1, NULL) WHERE w.nope2 = 1", "42809", "NULL values are not allowed in the IN list"},
	{"a subquery in an ON, with grouping", "SELECT w.f, COUNT(*) FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) GROUP BY w.f", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"a subquery in an ON, a derived table", "SELECT w.id FROM w JOIN (SELECT id FROM h) q ON q.id = (SELECT MAX(id) FROM r)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"USING then an ON that faults", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON r.nope1 = w.id", "42703", "Attempting to query non existing column R.NOPE1"},
	{"USING that faults", "SELECT w.id FROM w JOIN h USING (nope1)", "42703", "Unknown reference NOPE1"},
	{"USING that faults, WHERE too", "SELECT w.id FROM w JOIN h USING (nope1) WHERE w.nope2 = 1", "42703", "Unknown reference NOPE1"},
	{"USING ok, WHERE faults", "SELECT w.id FROM w JOIN h USING (id) WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"USING ok, select list faults", "SELECT w.nosel FROM w JOIN h USING (id)", "42703", "Attempting to query non existing column W.NOSEL"},
	{"USING then an ON, WHERE faults", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON r.id = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column W.NOPE2"},
	{"USING then an ON that faults, WHERE too", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON r.nope1 = w.id WHERE w.nope2 = 1", "42703", "Attempting to query non existing column R.NOPE1"},
	{"an ON that faults, then USING", "SELECT w.id FROM w JOIN h ON h.nope1 = w.id JOIN r USING (id)", "42702", "Ambiguous reference ID"},
	{"an ON, then USING that faults", "SELECT w.id FROM w JOIN h ON h.id = w.id JOIN r USING (nope1)", "42703", "Unknown reference NOPE1"},
	{"an ON that faults, then USING that faults", "SELECT w.id FROM w JOIN h ON h.nope1 = w.id JOIN r USING (nope2)", "42703", "Unknown reference NOPE2"},
	{"USING then an ON, select list faults", "SELECT w.nosel FROM w JOIN h USING (id) JOIN r ON r.id = w.id", "42703", "Attempting to query non existing column W.NOSEL"},
	{"USING then an ON, both ok", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON r.id = w.id", "", ""},
	{"USING then an EXISTS ON", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON EXISTS (SELECT 1 FROM h x WHERE x.id = r.id)", "", ""},
	{"USING then a subquery ON", "SELECT w.id FROM w JOIN h USING (id) JOIN r ON r.id = (SELECT MAX(id) FROM h)", "0AF00", "subquery in a JOIN ON clause is not supported"},
	{"a subquery ON then USING that faults", "SELECT w.id FROM w JOIN h ON h.id = (SELECT MAX(id) FROM r) JOIN r USING (nope1)", "42703", "Unknown reference NOPE1"},
	{"USING ambiguity", "SELECT id FROM w JOIN h USING (id) JOIN r ON r.id = h.id", "42702", "Ambiguous reference ID"},
	{"USING then an ON, a left join", "SELECT w.id FROM w LEFT JOIN h USING (id) LEFT JOIN r ON r.nope1 = w.id", "42703", "Attempting to query non existing column R.NOPE1"},
	{"USING then an ON in a subquery's block", "SELECT w.id FROM w WHERE EXISTS (SELECT 1 FROM h JOIN r USING (id) JOIN w x ON x.nope1 = h.id)", "42703", "Attempting to query non existing column X.NOPE1"},
}

func TestJoinOnDiagnosticOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range joinOnDiagnosticOrder {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, message := planOutcome(tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// planOutcome plans sql against the rewrite schema and reports how it ended: the
// SQLSTATE and message of the error, and "" for both when it planned. An error
// that carries no SQLSTATE is reported under "none".
func planOutcome(sql string) (code, message string) {
	return outcomeOf(planRewriteCase(sql))
}

// outcomeOf is how a plan ended: the SQLSTATE and message of its error, "" and ""
// for none.
func outcomeOf(err error) (code, message string) {
	if err == nil {
		return "", ""
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return string(apiErr.Code), apiErr.Message
	}
	return "none", strings.TrimSpace(err.Error())
}
