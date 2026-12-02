package planner

import (
	_ "embed"
	"encoding/json"
	"strings"
	"testing"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/logical"
)

// A WHERE the walker cannot resolve (an unknown function) is built from its text
// and left a text-only filter, which the Cascades translation declines: the
// statement fails closed. A QUALIFY beside it is not part of that fallback. The
// outcome of the statements that put such a WHERE, or a faulty one, beside a QUALIFY
// (a plain one, a faulty one, one with a window function) is pinned here, in the
// top-level SELECT and in each place a block is built by another path: a derived
// table, a CTE, an EXISTS, a scalar and an IN subquery, a parenthesized and an
// unparenthesized UNION branch, and the SELECT of an INSERT. An INSERT's outcome is
// that of its SELECT body, built, translated and planned as the statement plans it.
// Each line of testdata/qualify_where_pins.jsonl is [name, sql, code, message, shape,
// pooled].
//
//go:embed testdata/qualify_where_pins.jsonl
var qualifyWherePinsData string

// insertBodyOutcome builds an INSERT … SELECT's logical plan, translates its SELECT
// body and plans it, and reports how that ended: the plan's explain and the
// predicates of every node that filters, as the SELECT corpora pin them.
func insertBodyOutcome(sql, key string) (code, message, shape string) {
	text, _ := splitStatementArgs(sql)
	md, err := harnessMetaData(projectionDDLOf(key))
	if err != nil {
		code, message = outcomeOf(err)
		return
	}
	root, err := parser.Parse(text)
	if err != nil {
		code, message = outcomeOf(err)
		return
	}
	op, err := buildLogicalPlanForInsertWithCatalog(root.Statements().AllStatement()[0].DmlStatement().InsertStatement(), md, defaultEmbeddedTemplate)
	if err != nil {
		code, message = outcomeOf(err)
		return
	}
	insert, ok := op.(*logical.LogicalInsert)
	if !ok || insert.Source == nil {
		return "", "", "no source"
	}
	ref, err := translateHarnessLogicalPlan(insert.Source, md)
	if err != nil {
		code, message = outcomeOf(err)
		return
	}
	plan, _, err := planReferenceToPhysical(ref, md, nil, cascades.BatchAExpressionRules(), false, nil, plannerOptionsFrom(nil))
	if err != nil {
		code, message = outcomeOf(err)
		return
	}
	return "", "", whereShape(plan)
}

// pinOutcome is projectionOutcome, with an INSERT planned through its body.
func pinOutcome(sql, key string) (code, message, shape, pooled string) {
	if text, _ := splitStatementArgs(sql); strings.HasPrefix(strings.ToUpper(text), "INSERT") {
		code, message, shape = insertBodyOutcome(sql, key)
		return
	}
	return projectionOutcome(sql, key)
}

func TestQualifyWithUnwalkableWhere(t *testing.T) {
	t.Parallel()
	var cases []projectionCase
	for _, line := range strings.Split(strings.TrimSpace(qualifyWherePinsData), "\n") {
		var f [6]string
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("corpus line %q: %v", line, err)
		}
		cases = append(cases, projectionCase{name: f[0], sql: f[1], ddl: "p", code: f[2], message: f[3], shape: f[4], pooled: f[5]})
	}
	if len(cases) < 500 {
		t.Fatalf("the corpus holds %d statements, want at least 500", len(cases))
	}
	t.Run("pins", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				code, message, shape, pooled := pinOutcome(tc.sql, tc.ddl)
				if code != tc.code || message != tc.message {
					t.Errorf("%s\n got  %s %q\n want %s %q", tc.sql, code, message, tc.code, tc.message)
				}
				if shape != tc.shape {
					t.Errorf("%s\n shape %q\n want  %q", tc.sql, shape, tc.shape)
				}
				if pooled != tc.pooled {
					t.Errorf("%s\n pooled %q\n want   %q", tc.sql, pooled, tc.pooled)
				}
			})
		}
	})
}
