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

// gapsDDL is the rewrite schema and a target table k for INSERT … SELECT.
const gapsDDL = rewriteDDL + " CREATE TABLE k(id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY(id))"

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

// insertBodyExtractError is the error the INSERT's SELECT body ends the
// classification of its block in, nil when the body classifies.
func insertBodyExtractError(t *testing.T, sql string) error {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	ins := root.Statements().AllStatement()[0].DmlStatement().InsertStatement()
	block := insertSelectSimpleTable(ins)
	if block == nil {
		t.Fatalf("%q has no simple SELECT body", sql)
	}
	_, err = extractFromSimpleTable(block)
	return err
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
	{"a star with a GROUP BY", "INSERT INTO k SELECT * FROM w GROUP BY id, f, g", "42803", "SELECT * cannot be used with GROUP BY (every column must be in GROUP BY or aggregated)"},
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

// Every pinned SELECT of the diagnostic-order corpora, replayed as the body of an
// INSERT: a body whose classification fails ends the statement in that error, not
// in the generic one the translation fails closed with.
func TestInsertSelectReplaysPinnedBodies(t *testing.T) {
	t.Parallel()
	var replayed, failing int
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
			bodyErr := insertBodyExtractError(t, sql)
			code, message := lowerInsertOutcome(t, sql)
			if code == "0AF00" && message == "INSERT has no exact source row" {
				t.Errorf("%s\n ends in the generic error that discards the body's", sql)
			}
			if bodyErr == nil {
				continue
			}
			failing++
			wantCode, wantMessage := outcomeOf(bodyErr)
			if code != wantCode || message != wantMessage {
				t.Errorf("%s\n got  %s %q\n want %s %q", sql, code, message, wantCode, wantMessage)
			}
		}
	}
	if replayed < 1000 || failing < 40 {
		t.Errorf("replayed %d bodies, %d of them failing to classify; the corpora shrank", replayed, failing)
	}
}
