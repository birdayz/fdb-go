package planner

import (
	"strings"
	"testing"

	"fdb.dev/internal/relational/parser"
)

// The two pipelines that build a SELECT after the text pass (the unparenthesized
// right branch of a UNION, and the body of an INSERT … SELECT) used to end in a
// code of their own where the top-level SELECT ends in another. These tests pin
// the statements whose outcome differed, as whole statements, in the SQLSTATE
// and message each ends in.

// gapsDDL is the rewrite schema and target tables for INSERT … SELECT: k, and
// k4, k5 and k7, the widths of the star bodies.
const gapsDDL = rewriteDDL + " CREATE TABLE k(id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY(id))" +
	" CREATE TABLE k4(id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY(id))" +
	" CREATE TABLE k5(id BIGINT, f BIGINT, g BIGINT, s STRING, n BIGINT, PRIMARY KEY(id))" +
	" CREATE TABLE k7(id BIGINT, f BIGINT, g BIGINT, s STRING, hid BIGINT, hf BIGINT, hg BIGINT, PRIMARY KEY(id))"

// lowerInsertOutcome lowers an INSERT as the statement planner does, up to the
// translation to a Cascades reference, and reports how it ended.
func lowerInsertOutcome(t *testing.T, sql string) (code, message string) {
	t.Helper()
	tmpl, err := buildSchemaTemplateFromDDL(gapsDDL)
	if err != nil {
		t.Fatalf("schema DDL: %v", err)
	}
	root, err := parser.Parse(sql)
	if err != nil {
		return outcomeOf(err)
	}
	dml := root.Statements().AllStatement()[0].DmlStatement()
	if err := rejectUnsupportedDMLShapes(dml); err != nil {
		return outcomeOf(err)
	}
	_, err = (&Generator{}).lowerDML(dml, tmpl.Underlying())
	return outcomeOf(err)
}

// insertSelectBodyErrors are INSERT … SELECT statements whose body is faulty, with
// the error the same SELECT ends in on its own.
var insertSelectBodyErrors = []diagnosticOrderCase{
	{"a nested aggregate", "INSERT INTO k SELECT SUM(COUNT(f)), 1, 2 FROM w", "0A000", "unsupported nested aggregate(s)"},
	{"a nested aggregate in HAVING", "INSERT INTO k SELECT f, 1, 2 FROM w GROUP BY f HAVING SUM(MAX(g)) > 1", "0A000", "unsupported nested aggregate(s)"},
	{"a GROUP BY position out of range", "INSERT INTO k SELECT f, COUNT(*), 1 FROM w GROUP BY 9", "22023", "GROUP BY position 9 is out of range: SELECT list has 3 entries"},
	{"an ORDER BY position out of range", "INSERT INTO k SELECT f, 1, 2 FROM w GROUP BY f ORDER BY 9", "22023", "ORDER BY position 9 is out of range: SELECT list has 3 entries"},
	{"two GROUP BY aliases that clash", "INSERT INTO k SELECT f, g, COUNT(*) FROM w GROUP BY f AS a, g AS a", "42702", "duplicate alias \"A\" in GROUP BY"},
	{"a LIMIT that is not an integer", "INSERT INTO k SELECT id, f, g FROM w LIMIT 1.5", "42601", "LIMIT/OFFSET value must be an integer literal, got \"1.5\""},
	{"a derived table with a GROUP BY position out of range", "INSERT INTO k SELECT id, f, g FROM (SELECT id, f, g FROM w GROUP BY 9) q", "22023", "GROUP BY position 9 is out of range: SELECT list has 3 entries"},
	{"a derived table with a nested aggregate", "INSERT INTO k SELECT q.id, q.f, q.g FROM (SELECT SUM(COUNT(f)) FROM w) q", "0A000", "unsupported nested aggregate(s)"},
	{"a star with a GROUP BY", "INSERT INTO k SELECT * FROM w GROUP BY id, f, g", "42803", "column \"W.S\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"the body fails behind a missing target", "INSERT INTO nosuch SELECT SUM(COUNT(f)) FROM w", "42F01", "Unknown table NOSUCH"},
	{"the body fails behind a column list", "INSERT INTO k(id, f) SELECT SUM(COUNT(f)) FROM w", "0AF00", "setting column ordering for insert with select is not supported"},
}

func TestInsertSelectSurfacesBodyError(t *testing.T) {
	t.Parallel()
	for _, tc := range insertSelectBodyErrors {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, message := lowerInsertOutcome(t, tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// insertReplayGap says why an INSERT … SELECT is allowed to end otherwise than
// its body does as a SELECT on its own: each is a gap of the DML pipeline that is
// not the body's classification, or a limit of this replay, and "" is no gap. A
// body that plans never ends in a user fault (42xxx, 22xxx) through a gap.
func insertReplayGap(topCode, topMessage, code, message string) string {
	switch {
	case strings.HasPrefix(topMessage, "Ambiguous columns for"):
		return "a duplicate GROUP BY key: the visitor raises 42702 first, the postbuild pipeline last (D4-A, TODO.md)"
	case message == "an ORDER BY clause is not supported for ARRAY_AGG()":
		return "ARRAY_AGG's ORDER BY is refused by the DML shape check before the body is built"
	case code == "0AF00" && message == "INSERT has no exact source row" && topCode == "":
		return "a star under GROUP BY: the INSERT declines (TestInsertSelectStarWithGroupByDeclines)"
	case code == "0AF00" && strings.HasPrefix(message, "post-aggregate projection contains an invalid native output ordinal") && topCode == "":
		return "an aggregate body whose keys are spelled other than its select list's, which the INSERT's SELECT builder cannot rename to the target's columns"
	case code == "0AF00" && topCode == "0AF00":
		return "both decline: the DML path has no DISTINCT or projected-EXISTS guard and words its generic decline apart"
	case code == "0AF00" && strings.HasPrefix(topCode, "42"):
		return "the INSERT declines (a nested EXISTS, a width mismatch) before the fault the SELECT reaches"
	case code == "" && topCode != "":
		return "the SELECT fails in translation or physical planning, which this replay does not run for the INSERT"
	}
	return ""
}

// insertReplayKnownFault is the one pinned SELECT that plans on its own and ends in a
// user fault as an INSERT body, with the code it ends in: the INSERT's SELECT builder
// reads the HAVING reference to a template-qualified key as ungrouped. It is no gap of
// the body's classification (the body classifies as before) and is open in TODO.md.
var insertReplayKnownFault = map[string]string{
	"SELECT S.w.f FROM S.w GROUP BY S.w.f HAVING S.w.f > 1": "42803",
}

// Every pinned SELECT of the diagnostic-order corpora, replayed as the body of an
// INSERT: it must end as the same SELECT does at the top level, in the same
// SQLSTATE and message, except for the gaps insertReplayGap names; and when the
// SELECT plans the INSERT must not end in a user-fault (42xxx, 22xxx) error. A body
// whose classification fails ends the statement in its own error, not in the generic
// one the translation fails closed with.
func TestInsertSelectReplaysPinnedBodies(t *testing.T) {
	t.Parallel()
	var replayed, failing, planning int
	gaps, known := map[string]int{}, map[string]int{}
	for _, corpus := range [][]diagnosticOrderCase{
		aggregateOperandDiagnosticOrder, groupByDiagnosticOrder, groupingCheckDiagnosticOrder,
		groupingCheckStructDiagnosticOrder, earlyGroupingSiteDiagnosticOrder, havingDiagnosticOrder,
		joinOnDiagnosticOrder, whereDiagnosticOrder,
	} {
		for _, tc := range corpus {
			if !strings.HasPrefix(tc.sql, "SELECT") || strings.ContainsAny(tc.sql, "|?") || strings.Contains(tc.sql, "UNION") {
				continue
			}
			sql := "INSERT INTO k " + tc.sql
			root, err := parser.Parse(sql)
			if err != nil || insertSelectSimpleTable(root.Statements().AllStatement()[0].DmlStatement().InsertStatement()) == nil {
				continue
			}
			replayed++
			topCode, topMessage := planOutcome(tc.sql)
			code, message := lowerInsertOutcome(t, sql)
			if topCode == "" {
				planning++
			} else {
				failing++
			}
			if strings.Contains(message, "DBG") {
				t.Errorf("%s\n ends in debug text %q", sql, message)
			}
			if code == topCode && message == topMessage {
				continue
			}
			if want, ok := insertReplayKnownFault[tc.sql]; ok && topCode == "" && code == want {
				known[tc.sql]++
				continue
			}
			gap := insertReplayGap(topCode, topMessage, code, message)
			if gap == "" || (topCode == "" && (strings.HasPrefix(code, "42") || strings.HasPrefix(code, "22"))) {
				t.Errorf("%s\n INSERT got  %s %q\n SELECT got  %s %q", sql, code, message, topCode, topMessage)
				continue
			}
			gaps[gap]++
		}
	}
	if replayed < 1000 || failing < 400 || planning < 200 {
		t.Errorf("replayed %d bodies, %d failing and %d planning at the top level; the corpora shrank", replayed, failing, planning)
	}
	for sql := range insertReplayKnownFault {
		if known[sql] == 0 {
			t.Errorf("the known fault %q no longer occurs; remove it", sql)
		}
	}
	var allowed int
	for gap, n := range gaps {
		allowed += n
		t.Logf("%4d  %s", n, gap)
	}
	if len(gaps) != 7 || allowed > replayed/5 {
		t.Errorf("%d of %d replayed bodies fall in %d gaps; want every gap exercised, and a minority of the bodies", allowed, replayed, len(gaps))
	}
}

// A star under GROUP BY that the top-level SELECT plans: the INSERT declines (0AF00,
// the generic "no exact source row"), where it used to end in debug text or in a
// user fault that the SELECT does not reach. The SELECT builder the INSERT body goes
// through cannot build the columns the star expands to, which the same columns
// written out do (TODO.md). The target of each has the body's width.
var insertSelectStarGroupBy = []struct{ target, star, columns string }{
	{"k4", "SELECT * FROM w GROUP BY id, f, g, s", "SELECT id, f, g, s FROM w GROUP BY id, f, g, s"},
	{"k4", "SELECT * FROM w GROUP BY id, f, g, s HAVING COUNT(*) > 0", "SELECT id, f, g, s FROM w GROUP BY id, f, g, s HAVING COUNT(*) > 0"},
	{"k4", "SELECT * FROM w GROUP BY id, f, g, s ORDER BY id", "SELECT id, f, g, s FROM w GROUP BY id, f, g, s ORDER BY id"},
	{"k4", "SELECT * FROM w GROUP BY id, f, g, s ORDER BY f", "SELECT id, f, g, s FROM w GROUP BY id, f, g, s ORDER BY f"},
	{"k4", "SELECT * FROM w GROUP BY 1, 2, 3, 4", "SELECT id, f, g, s FROM w GROUP BY 1, 2, 3, 4"},
	{"k4", "SELECT w.* FROM w GROUP BY id, f, g, s", "SELECT w.id, w.f, w.g, w.s FROM w GROUP BY id, f, g, s"},
	{"k4", "SELECT d.* FROM w AS d GROUP BY id, f, g, s", "SELECT d.id, d.f, d.g, d.s FROM w AS d GROUP BY id, f, g, s"},
	{"k5", "SELECT *, f FROM w GROUP BY id, f, g, s", "SELECT id, f, g, s, f FROM w GROUP BY id, f, g, s"},
	{"k5", "SELECT *, COUNT(*) FROM w GROUP BY id, f, g, s", "SELECT id, f, g, s, COUNT(*) FROM w GROUP BY id, f, g, s"},
	{"k5", "SELECT w.*, SUM(g) FROM w GROUP BY id, f, g, s", "SELECT w.id, w.f, w.g, w.s, SUM(g) FROM w GROUP BY id, f, g, s"},
}

func TestInsertSelectStarWithGroupByDeclines(t *testing.T) {
	t.Parallel()
	for _, tc := range insertSelectStarGroupBy {
		t.Run(tc.star, func(t *testing.T) {
			t.Parallel()
			if code, message := planOutcome(tc.star); code != "" {
				t.Fatalf("the top-level SELECT %s ends in %s %q", tc.star, code, message)
			}
			if code, message := lowerInsertOutcome(t, "INSERT INTO "+tc.target+" "+tc.star); code != "0AF00" || message != "INSERT has no exact source row" {
				t.Errorf("INSERT INTO %s %s\n got  %s %q\n want the generic decline", tc.target, tc.star, code, message)
			}
			// The columns written out are the control: they lower, so the decline is
			// the star's alone.
			if code, message := lowerInsertOutcome(t, "INSERT INTO "+tc.target+" "+tc.columns); strings.Contains(message, "DBG") || code == "42803" {
				t.Errorf("INSERT INTO %s %s\n got  %s %q", tc.target, tc.columns, code, message)
			}
		})
	}
}

// A star the SELECT cannot expand ends in the SELECT's own error, not in debug text
// or in the generic decline.
var insertSelectStarFaults = []struct{ target, body string }{
	{"k4", "SELECT * FROM w WHERE nope = 1 GROUP BY f"},
	{"k4", "SELECT * FROM w GROUP BY 99"},
	{"k4", "SELECT * FROM w GROUP BY id, f, g"},
	{"k4", "SELECT w.*, COUNT(*) FROM w GROUP BY f"},
	{"k4", "SELECT zz.* FROM w GROUP BY f"},
	{"k5", "SELECT *, f FROM w GROUP BY f"},
	{"k5", "SELECT w.*, h.* FROM w JOIN h ON w.id = h.id GROUP BY w.f"},
	{"k4", "SELECT * FROM (SELECT f FROM nosuchtable) d GROUP BY f"},
}

func TestInsertSelectStarFaultsAreTheSelects(t *testing.T) {
	t.Parallel()
	for _, tc := range insertSelectStarFaults {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel()
			topCode, topMessage := planOutcome(tc.body)
			if topCode == "" {
				t.Fatalf("the top-level SELECT %s plans", tc.body)
			}
			code, message := lowerInsertOutcome(t, "INSERT INTO "+tc.target+" "+tc.body)
			if code != topCode || message != topMessage {
				t.Errorf("INSERT INTO %s %s\n got  %s %q\n want %s %q (the SELECT's)", tc.target, tc.body, code, message, topCode, topMessage)
			}
		})
	}
}

// ORDER BY zz.f, where no source is called zz: the top-level SELECT reports the
// qualifier (42703) from the ORDER BY validation, after the select list's own
// unknown columns and ahead of the grouping, aggregate and later-clause faults;
// the INSERT … SELECT build did not report it there. The bodies are
// INSERT-compatible (three columns) so one list serves both.
var orderByUnknownQualifier = []diagnosticOrderCase{
	{"alone", "SELECT id, f, g FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind an unknown select column", "SELECT nope, f, g FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column NOPE"},
	{"behind an unknown select qualifier", "SELECT yy.g, f, g FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column YY.G"},
	{"behind an unknown aggregate argument", "SELECT MAX(nope), 1, 2 FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind an ungrouped column", "SELECT g, COUNT(*), 1 FROM w GROUP BY f ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind an unknown GROUP BY key", "SELECT f, COUNT(*), 1 FROM w GROUP BY nope ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind an unknown HAVING column", "SELECT f, COUNT(*), 1 FROM w GROUP BY f HAVING nope > 1 ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind an ambiguous FROM column", "SELECT f, 1, 2 FROM w, h ORDER BY zz.f", "42702", "Ambiguous reference F"},
	{"behind a WHERE fault", "SELECT id, f, g FROM w WHERE nope = 1 ORDER BY zz.f", "42703", "Attempting to query non existing column NOPE"},
	{"behind an ON fault", "SELECT w.id, w.f, w.g FROM w JOIN h ON w.nope = h.id ORDER BY zz.f", "42703", "Attempting to query non existing column W.NOPE"},
	{"a qualifier that names a source", "SELECT id, f, g FROM w ORDER BY w.f", "", ""},
}

func TestOrderByUnknownQualifierInInsertSelect(t *testing.T) {
	t.Parallel()
	for _, tc := range orderByUnknownQualifier {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if code, message := planOutcome(tc.sql); code != tc.code || message != tc.message {
				t.Fatalf("the top-level SELECT %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			code, message := lowerInsertOutcome(t, "INSERT INTO k "+tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("INSERT INTO k %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// A trailing ORDER BY on an unparenthesized UNION binds to the right leg's scope
// in Java (the grammar attaches it to the last SELECT), so an unknown qualifier
// is an error as in the single SELECT. The ORDER BY is validated after the leg's
// own clauses, as Java visits it (select list, then ORDER BY).
var unionOrderByUnknownQualifier = []diagnosticOrderCase{
	{"alone", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"descending", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY zz.f DESC", "42703", "Attempting to query non existing column ZZ.F"},
	{"after a good key", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY id, zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"over three legs", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w UNION ALL SELECT id, f FROM h ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
	{"behind a fault in the right leg", "SELECT id, f FROM w UNION ALL SELECT id, nope FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column NOPE"},
	{"with a LIMIT", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY zz.f LIMIT 1", "42703", "Attempting to query non existing column ZZ.F"},
	{"a qualifier naming the right leg's source", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY w.f", "", ""},
	{"an alias of the right leg", "SELECT id, f FROM w UNION ALL SELECT x.id, x.f FROM w x ORDER BY x.f", "", ""},
	{"a bare key", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY f", "", ""},
	{"a position", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY 2", "", ""},
	{"an unknown bare key", "SELECT id, f FROM w UNION ALL SELECT id, f FROM w ORDER BY nope", "42703", "column \"NOPE\" not found in UNION result columns"},
	{"the single SELECT's own error", "SELECT id, f FROM w ORDER BY zz.f", "42703", "Attempting to query non existing column ZZ.F"},
}

func TestOrderByUnknownQualifierInUnion(t *testing.T) {
	t.Parallel()
	for _, tc := range unionOrderByUnknownQualifier {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, message := planOutcome(tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// A function that is neither a built-in nor a schema macro, in the select list:
// the top-level SELECT refuses it ("Unsupported operator") once the FROM, the WHERE
// and the GROUP BY keys have been resolved, before the select list's own
// validation, the HAVING, the ORDER BY and the QUALIFY. The two pipelines that build
// after the text pass did not check the whole list (the UNION leg's check is a static
// list of names, INSERT's is a walk of the built plan) and ended in
// "projection slot N has no resolved Value" or in the other fault. The bodies have
// three columns so one list serves a SELECT, an INSERT … SELECT and a UNION leg.
var unknownFunctionInSelectList = []diagnosticOrderCase{
	{"alone", "SELECT id, nosuch(f), g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"first of the list", "SELECT nosuch(id), f, g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"in an aggregate argument", "SELECT id, SUM(nofn(f)), 1 FROM w GROUP BY id", "0AF00", "Unsupported operator NOFN"},
	{"in an expression", "SELECT id, f + nosuch(g), g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"in a function's argument", "SELECT id, COALESCE(nosuch(f), 0), g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"in a CASE", "SELECT id, CASE WHEN f > 1 THEN nosuch(g) ELSE 0 END, g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an unknown select column", "SELECT nope, nosuch(f), g FROM w", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an ungrouped column", "SELECT g, nosuch(f), COUNT(*) FROM w GROUP BY f", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an unknown ORDER BY column", "SELECT id, nosuch(f), g FROM w ORDER BY nope", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an unknown ORDER BY qualifier", "SELECT id, nosuch(f), g FROM w ORDER BY zz.f", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an unknown HAVING column", "SELECT f, nosuch(g), COUNT(*) FROM w GROUP BY f HAVING nope > 1", "0AF00", "Unsupported operator NOSUCH"},
	{"behind an unknown aggregate argument", "SELECT id, SUM(nope), SUM(nofn(f)) FROM w GROUP BY id", "0AF00", "Unsupported operator NOFN"},
	{"behind a WHERE fault", "SELECT id, nosuch(f), g FROM w WHERE nope = 1", "42703", "Attempting to query non existing column NOPE"},
	{"behind an ON fault", "SELECT w.id, nosuch(w.f), w.g FROM w JOIN h ON w.nope = h.id", "42703", "Attempting to query non existing column W.NOPE"},
	{"a function that exists", "SELECT id, f, g FROM w", "", ""},
}

func TestUnknownFunctionInSelectList(t *testing.T) {
	t.Parallel()
	for _, tc := range unknownFunctionInSelectList {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if code, message := planOutcome(tc.sql); code != tc.code || message != tc.message {
				t.Fatalf("the top-level SELECT %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			code, message := lowerInsertOutcome(t, "INSERT INTO k "+tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("INSERT INTO k %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			union := "SELECT id, f, g FROM w UNION ALL " + tc.sql
			code, message = planOutcome(union)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", union, code, message, tc.code, tc.message)
			}
		})
	}
}

// A derived table over a missing table: the top-level SELECT answers 42F01 for the
// table, and a star over the derived table used to end in the derivation's own
// error ("projection result has 1 labels but 0 resolved values"), with no SQLSTATE.
var derivedOverMissingTable = []diagnosticOrderCase{
	{"a missing top-level table", "SELECT f FROM nosuchtable", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a star over a derived table", "SELECT * FROM (SELECT f FROM nosuchtable) d", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a qualified star", "SELECT d.* FROM (SELECT f FROM nosuchtable) d", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a named column", "SELECT d.f FROM (SELECT f FROM nosuchtable) d", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a star over a derived star", "SELECT * FROM (SELECT * FROM nosuchtable) d", "42F01", "Unknown table NOSUCHTABLE"},
	{"a derived table nested twice", "SELECT * FROM (SELECT * FROM (SELECT f FROM nosuchtable) e) d", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a star with a WHERE", "SELECT * FROM (SELECT f FROM nosuchtable WHERE f > 1) d WHERE d.f > 2", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a derived join leg", "SELECT * FROM w JOIN (SELECT f FROM nosuchtable) d ON w.f = d.f", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a derived comma leg", "SELECT * FROM w, (SELECT f FROM nosuchtable) d", "42F01", "table \"NOSUCHTABLE\" does not exist"},
	{"a derived table over a table that exists", "SELECT * FROM (SELECT f FROM w) d", "", ""},
	{"a derived table over a missing column", "SELECT * FROM (SELECT nope FROM w) d", "42703", "Attempting to query non existing column NOPE"},
	{"a derived table over a template-qualified table", "SELECT * FROM (SELECT f FROM S.w) d", "", ""},
}

func TestDerivedOverMissingTable(t *testing.T) {
	t.Parallel()
	for _, tc := range derivedOverMissingTable {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, message := planOutcome(tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// A table whose stored name is mixed-case, reached through a quoted identifier: a
// derived table over it is a table that exists, where the check for a missing one
// matches the stored name exactly. The unquoted spelling folds to upper case and
// names no table.
const mixedCaseDDL = rewriteDDL + ` CREATE TABLE "MixedCase"(id BIGINT, f BIGINT, PRIMARY KEY(id))`

var derivedOverMixedCaseTable = []diagnosticOrderCase{
	{"the quoted name", `SELECT f FROM "MixedCase"`, "", ""},
	{"a star over a derived table", `SELECT * FROM (SELECT f FROM "MixedCase") d`, "", ""},
	{"a named column", `SELECT d.f FROM (SELECT f FROM "MixedCase") d`, "", ""},
	{"a derived table nested twice", `SELECT * FROM (SELECT * FROM (SELECT f FROM "MixedCase") e) d`, "", ""},
	{"a derived join leg", `SELECT * FROM w JOIN (SELECT f FROM "MixedCase") d ON w.f = d.f`, "", ""},
	{"the unquoted name", "SELECT f FROM MixedCase", "42F01", "table \"MIXEDCASE\" does not exist"},
	{"a star over a derived table of the unquoted name", "SELECT * FROM (SELECT f FROM MixedCase) d", "42F01", "table \"MIXEDCASE\" does not exist"},
	{"the quoted name in another case", `SELECT * FROM (SELECT f FROM "mixedcase") d`, "42F01", "table \"mixedcase\" does not exist"},
}

func TestDerivedOverMixedCaseTable(t *testing.T) {
	t.Parallel()
	for _, tc := range derivedOverMixedCaseTable {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := PlanPhysicalForTestWithArgs(tc.sql, mixedCaseDDL, nil, nil, nil, nil)
			if code, message := outcomeOf(err); code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}

// The grouping fault (42803) of a column read beside a template-qualified source
// (`FROM S.w`): the top-level SELECT leaves the check of the columns to the Value
// binding, which says "Invalid reference to non-grouping expression W.G#2"
// (Java's text), where a plain source gets the planner's own 'column "G" must
// appear …'. The other two pipelines said the latter for both. The bodies have
// three columns so one list serves a SELECT, an INSERT … SELECT and a UNION leg.
var templateQualifiedGroupingFault = []diagnosticOrderCase{
	{"HAVING a qualified column", "SELECT f, 1, 2 FROM S.w GROUP BY f HAVING S.w.g > 1", "42803", "Invalid reference to non-grouping expression W.G#2"},
	{"HAVING a bare column", "SELECT f, 1, 2 FROM S.w GROUP BY f HAVING g > 1", "42803", "Invalid reference to non-grouping expression W.G#2"},
	{"HAVING a source-qualified column", "SELECT f, 1, 2 FROM S.w GROUP BY f HAVING w.g > 1", "42703", "Attempting to query non existing column W.G"},
	{"HAVING a column of an aliased source", "SELECT x.f, 1, 2 FROM S.w x GROUP BY x.f HAVING x.g > 1", "42803", "Invalid reference to non-grouping expression X.G#2"},
	{"HAVING a column of the other source of a join", "SELECT a.f, 1, 2 FROM S.w a JOIN S.h b ON a.id = b.id GROUP BY a.f HAVING b.g > 1", "42803", "Invalid reference to non-grouping expression B.G#2"},
	{"HAVING a column of a join, the first source qualified", "SELECT a.f, 1, 2 FROM S.w a JOIN h b ON a.id = b.id GROUP BY a.f HAVING b.g > 1", "42803", "Invalid reference to non-grouping expression B.G#2"},
	{"HAVING a column of a join, the second source qualified", "SELECT a.f, 1, 2 FROM w a JOIN S.h b ON a.id = b.id GROUP BY a.f HAVING b.g > 1", "42803", "Invalid reference to non-grouping expression B.G#2"},
	{"HAVING a column of a join, no source qualified", "SELECT a.f, 1, 2 FROM w a JOIN h b ON a.id = b.id GROUP BY a.f HAVING b.g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"the select list, a bare column", "SELECT g, 1, 2 FROM S.w GROUP BY f", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"the select list, a qualified column", "SELECT S.w.g, 1, 2 FROM S.w GROUP BY f", "42803", "column \"S.W.G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"an aggregate beside a bare column", "SELECT g, COUNT(*), 1 FROM S.w GROUP BY f", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a plain source: HAVING a qualified column", "SELECT f, 1, 2 FROM w GROUP BY f HAVING w.g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a plain source: HAVING a bare column", "SELECT f, 1, 2 FROM w GROUP BY f HAVING g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
	{"a plain source: HAVING a template-qualified column", "SELECT f, 1, 2 FROM w GROUP BY f HAVING S.w.g > 1", "42803", "column \"G\" must appear in the GROUP BY clause or be used in an aggregate function"},
}

// The same, in ORDER BY, which the UNION lifts to the combined result.
var templateQualifiedGroupingFaultOrderBy = []diagnosticOrderCase{
	{"ORDER BY a qualified column", "SELECT f, 1, 2 FROM S.w GROUP BY f ORDER BY S.w.g", "42803", "Invalid reference to non-grouping expression W.G#2"},
	{"ORDER BY a bare column", "SELECT f, 1, 2 FROM S.w GROUP BY f ORDER BY g", "42803", "Invalid reference to non-grouping expression W.G#2"},
	{"ORDER BY a column of an aliased source", "SELECT x.f, 1, 2 FROM S.w x GROUP BY x.f ORDER BY x.g", "42803", "Invalid reference to non-grouping expression X.G#2"},
	{"ORDER BY a source-qualified column", "SELECT f, 1, 2 FROM S.w GROUP BY f ORDER BY w.g", "42703", "Attempting to query non existing column W.G"},
	{"ORDER BY a plain source's column", "SELECT f, 1, 2 FROM w GROUP BY f ORDER BY w.g", "42803", "column \"W.G\" must appear in the GROUP BY clause or be used in an aggregate function"},
}

func TestTemplateQualifiedGroupingFault(t *testing.T) {
	t.Parallel()
	for _, tc := range templateQualifiedGroupingFault {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if code, message := planOutcome(tc.sql); code != tc.code || message != tc.message {
				t.Fatalf("the top-level SELECT %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			code, message := lowerInsertOutcome(t, "INSERT INTO k "+tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("INSERT INTO k %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			union := "SELECT id, f, g FROM w UNION ALL " + tc.sql
			code, message = planOutcome(union)
			if code != tc.code || message != tc.message {
				t.Errorf("%s\n got  %s %q\n want %s %q", union, code, message, tc.code, tc.message)
			}
		})
	}
	for _, tc := range templateQualifiedGroupingFaultOrderBy {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if code, message := planOutcome(tc.sql); code != tc.code || message != tc.message {
				t.Fatalf("the top-level SELECT %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			code, message := lowerInsertOutcome(t, "INSERT INTO k "+tc.sql)
			if code != tc.code || message != tc.message {
				t.Errorf("INSERT INTO k %s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
		})
	}
}
