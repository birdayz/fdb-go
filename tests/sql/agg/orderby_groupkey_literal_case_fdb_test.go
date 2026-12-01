package sqltest

// An ORDER BY expression is the same expression as a GROUP BY key only when the
// two agree on everything but the spelling of keywords, unquoted identifiers and
// whitespace. A string literal is DATA: `'pq'` and `'PQ'` are different
// constants, so `CASE WHEN s = 'PQ' …` is not the key `CASE WHEN s = 'pq' …`.
//
// The planner paired a sort key with a group key by case-folding their source
// text, so the pair above matched: the query planned and sorted by the 'pq' key
// instead of reporting that its ORDER BY expression is not a grouping
// expression. Java pulls an ORDER BY value up over the GROUP BY result by
// structural value equality, which compares constants exactly (a non-matching
// value is left unresolved, so Java cannot plan the query); Go reports it as the
// 42803 grouping error it uses for every ORDER BY expression outside the GROUP BY.
//
// Each rejected arm has an accepted twin whose two literals are spelled alike,
// and twins that differ only in keyword, identifier, parameter-name or
// type-suffix case must STILL match.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_OrderByGroupKeyDistinguishesLiteralCase(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_ob_groupkey_literal")
	exec := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	exec(setup, "CREATE DATABASE /FRL/testdb_ob_groupkey_literal")
	exec(setup, "CREATE SCHEMA TEMPLATE ob_groupkey_literal "+
		`CREATE TABLE t (id BIGINT, s STRING, "Mixed" STRING, PRIMARY KEY (id))`)
	exec(setup, "CREATE SCHEMA /FRL/testdb_ob_groupkey_literal/s WITH TEMPLATE ob_groupkey_literal")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_OB_GROUPKEY_LITERAL?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// Two 'pq' rows, one 'PQ', one 'xx': CASE WHEN s='pq' splits them 2/2 (key 1
	// holds the two 'pq' rows) and CASE WHEN s='PQ' splits them 1/3.
	exec(db, "INSERT INTO t VALUES (1, 'pq', 'a'), (2, 'pq', 'b'), (3, 'PQ', 'c'), (4, 'xx', 'd')")

	run := func(q string, args ...any) (string, error) {
		rows, err := db.QueryContext(ctx, q, args...)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return "", err
		}
		var out []string
		for rows.Next() {
			cells := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cells {
				ptrs[i] = &cells[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			parts := make([]string, len(cells))
			for i, c := range cells {
				parts[i] = fmt.Sprintf("%v", c)
			}
			out = append(out, "["+strings.Join(parts, " ")+"]")
		}
		return strings.Join(out, " "), rows.Err()
	}

	const key = "CASE WHEN s = 'pq' THEN 1 ELSE 0 END"
	for _, tc := range []struct {
		name string
		q    string
		args []any
		want string // rows, or "ERR <sqlstate>"
		why  string
	}{
		{
			name: "literal_case_differs",
			q:    "SELECT " + key + ", COUNT(*) FROM t GROUP BY " + key + " ORDER BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END",
			want: "ERR 42803",
			why:  "planned and returned [0 2] [1 2], sorted by the 'pq' key, with the fold",
		},
		{
			name: "literal_case_differs_desc",
			q:    "SELECT " + key + ", COUNT(*) FROM t GROUP BY " + key + " ORDER BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END DESC",
			want: "ERR 42803",
			why:  "returned [1 2] [0 2] with the fold",
		},
		{
			name: "literal_case_differs_aliased_key",
			q:    "SELECT " + key + " AS k, COUNT(*) FROM t GROUP BY " + key + " ORDER BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END",
			want: "ERR 42803",
			why:  "the aliased select item is a different projection shape from the bare one",
		},
		{
			name: "literal_case_differs_key_not_selected",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + key + " ORDER BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END",
			want: "ERR 42803",
			why:  "a group key read only by ORDER BY defers the strip: a different binding path",
		},
		{
			name: "literal_case_differs_reversed",
			q: "SELECT CASE WHEN s = 'PQ' THEN 1 ELSE 0 END, COUNT(*) FROM t GROUP BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END " +
				"ORDER BY " + key,
			want: "ERR 42803",
			why:  "the fold is symmetric: a 'PQ' key matched an ORDER BY on 'pq'",
		},
		{
			name: "two_order_keys_differing_in_literal_case_ungrouped",
			q:    "SELECT id FROM t ORDER BY CASE WHEN s = 'pq' THEN 1 ELSE 0 END, CASE WHEN s = 'PQ' THEN 1 ELSE 0 END, id",
			want: "[4] [3] [1] [2]",
			why:  "the second ORDER BY key is a different expression, not a repeat of the first",
		},
		{
			name: "two_order_keys_differing_in_literal_case_grouped",
			q:    "SELECT s FROM t GROUP BY s ORDER BY CASE WHEN s = 'pq' THEN 1 ELSE 0 END, CASE WHEN s = 'PQ' THEN 1 ELSE 0 END",
			want: "[xx] [PQ] [pq]",
			why:  "the same over a GROUP BY: each key is an expression of the group key s",
		},
		{
			name: "two_order_aggregates_differing_in_literal_case",
			q:    "SELECT s FROM t GROUP BY s ORDER BY COUNT(*), MIN(CASE WHEN s = 'pq' THEN id END) + 0, MIN(CASE WHEN s = 'PQ' THEN id END) + 0",
			want: "[xx] [PQ] [pq]",
			why:  "the second ORDER BY aggregate carries a synthesised name, so it is found by its raw text",
		},
		{
			name: "literal_case_differs_having",
			q: "SELECT " + key + ", COUNT(*) FROM t GROUP BY " + key +
				" HAVING " + key + " >= 0 ORDER BY CASE WHEN s = 'PQ' THEN 1 ELSE 0 END",
			want: "ERR 42803",
			why:  "a HAVING clause must not change what the ORDER BY key resolves to",
		},
		{
			name: "same_expression",
			q:    "SELECT " + key + ", COUNT(*) FROM t GROUP BY " + key + " ORDER BY " + key + " DESC",
			want: "[1 2] [0 2]",
			why:  "control: the identical expression is the key",
		},
		{
			name: "keyword_and_identifier_case_and_spacing_differ",
			q: "SELECT " + key + ", COUNT(*) FROM t GROUP BY " + key +
				" ORDER BY case  when S='pq' then 1 else 0 end DESC",
			want: "[1 2] [0 2]",
			why:  "control: keyword, unquoted identifier and whitespace spelling are not part of the expression",
		},
		{
			name: "aliased_key_keyword_case_differs",
			q: "SELECT " + key + " AS k, COUNT(*) FROM t GROUP BY " + key +
				" ORDER BY case when s = 'pq' then 1 else 0 end DESC",
			want: "[1 2] [0 2]",
			why:  "control: the aliased select item matches by expression, not by its alias",
		},
		{
			name: "plain_column_identifier_case_differs",
			q:    "SELECT s, COUNT(*) FROM t GROUP BY S ORDER BY s DESC",
			want: "[xx 1] [pq 2] [PQ 1]",
			why:  "control: ORDER BY a vs GROUP BY A still matches",
		},
		{
			name: "named_parameter_name_case_differs",
			q: "SELECT CASE WHEN s = ?p THEN 1 ELSE 0 END, COUNT(*) FROM t GROUP BY CASE WHEN s = ?p THEN 1 ELSE 0 END " +
				"ORDER BY CASE WHEN s = ?P THEN 1 ELSE 0 END DESC",
			args: []any{sql.Named("p", "pq")},
			want: "[1 2] [0 2]",
			why:  "control: ?p and ?P are one parameter, bound by upper-cased name",
		},
		{
			name: "type_suffix_case_differs",
			q: "SELECT CASE WHEN id > 2l THEN 1 ELSE 0 END, COUNT(*) FROM t GROUP BY CASE WHEN id > 2l THEN 1 ELSE 0 END " +
				"ORDER BY CASE WHEN id > 2L THEN 1 ELSE 0 END DESC",
			want: "[1 2] [0 2]",
			why:  "control: 2l and 2L are one number",
		},
		{
			name: "quoted_identifier_case_differs",
			q:    `SELECT "Mixed", COUNT(*) FROM t GROUP BY "Mixed" ORDER BY "Mixed" DESC`,
			want: "[d 1] [c 1] [b 1] [a 1]",
			why:  "control: a quoted identifier matches itself",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := run(tc.q, tc.args...)
			if err != nil {
				var ae *api.Error
				if errors.As(err, &ae) {
					got = "ERR " + string(ae.Code)
				} else {
					got = "ERR " + err.Error()
				}
			}
			if got != tc.want {
				t.Errorf("%s\n  query: %s\n  got:  %s\n  want: %s\n  %s", tc.name, tc.q, got, tc.want, tc.why)
			}
		})
	}
}

// Two GROUP BY keys that differ only in the case of a string literal are two
// keys: `CASE WHEN s = 'pq' …` and `CASE WHEN s = 'PQ' …` are different
// expressions, so each select item reads its own key's slot. The group-key and
// select-item bindings used to compare the keys' source text case-folded, so the
// second select item read the first key's slot and answered [0 0 1] [0 0 1]
// [1 1 2] for the rows below. Java binds a select item to a key, and rejects a
// duplicate key, by structural value equality, which compares constants exactly.
func TestFDB_GroupByKeysDistinguishLiteralCase(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_gb_key_literal")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_gb_key_literal")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA TEMPLATE gb_key_literal "+
		`CREATE TABLE t (id BIGINT, s STRING, PRIMARY KEY (id))`)
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_gb_key_literal/s WITH TEMPLATE gb_key_literal")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_GB_KEY_LITERAL?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t VALUES (1, 'pq'), (2, 'pq'), (3, 'PQ'), (4, 'xx')")

	// rows are sorted, so the check does not depend on the group order.
	run := func(q string) (string, error) {
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return "", err
		}
		var out []string
		for rows.Next() {
			cells := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cells {
				ptrs[i] = &cells[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			parts := make([]string, len(cells))
			for i, c := range cells {
				parts[i] = fmt.Sprintf("%v", c)
			}
			out = append(out, "["+strings.Join(parts, " ")+"]")
		}
		sort.Strings(out)
		return strings.Join(out, " "), rows.Err()
	}

	const (
		lower = "CASE WHEN s = 'pq' THEN 1 ELSE 0 END"
		upper = "CASE WHEN s = 'PQ' THEN 1 ELSE 0 END"
		// the same two expressions, spelled with other keyword, identifier and
		// whitespace case
		lowerSpelled = "case  when S='pq' then 1 else 0 end"
		upperSpelled = "Case When S = 'PQ' Then 1 Else 0 End"
	)
	for _, tc := range []struct {
		name string
		q    string
		want string // rows, or "ERR <sqlstate>"
		why  string
	}{
		{
			name: "both_keys_selected",
			q:    "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper,
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "answered [0 0 1] [0 0 1] [1 1 2]: the second item read the first key's slot",
		},
		{
			name: "both_keys_selected_reversed",
			q:    "SELECT " + upper + ", " + lower + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper,
			want: "[0 0 1] [0 1 2] [1 0 1]",
			why:  "select order is not group order: each item finds its own key",
		},
		{
			name: "both_keys_selected_group_reversed",
			q:    "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " + upper + ", " + lower,
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "group order is not select order",
		},
		{
			name: "second_key_only",
			q:    "SELECT " + upper + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper,
			want: "[0 1] [0 2] [1 1]",
			why:  "the 'PQ' item reads the 'PQ' key's slot, not the 'pq' key's",
		},
		{
			name: "second_key_only_alias",
			q:    "SELECT " + upper + " AS u, COUNT(*) FROM t GROUP BY " + lower + ", " + upper,
			want: "[0 1] [0 2] [1 1]",
			why:  "an aliased select item binds by expression too",
		},
		{
			name: "both_keys_spelled_differently",
			q: "SELECT " + lowerSpelled + ", " + upperSpelled + ", COUNT(*) FROM t GROUP BY " +
				lower + ", " + upper,
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "control: keyword, identifier and whitespace case is not part of the expression",
		},
		{
			name: "keys_spelled_differently",
			q: "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " +
				lowerSpelled + ", " + upperSpelled,
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "control: the same, with the spelling on the GROUP BY side",
		},
		{
			name: "having_on_lower_key",
			q: "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper +
				" HAVING " + lower + " = 1",
			want: "[1 0 2]",
			why:  "HAVING reads the 'pq' key",
		},
		{
			name: "having_on_upper_key",
			q: "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper +
				" HAVING " + upper + " = 1",
			want: "[0 1 1]",
			why:  "HAVING reads the 'PQ' key, not the 'pq' one",
		},
		{
			name: "having_on_upper_key_not_selected",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + lower + ", " + upper + " HAVING " + upper + " = 1",
			want: "[1]",
			why:  "a key read only by HAVING",
		},
		{
			name: "having_on_upper_key_spelled_differently",
			q: "SELECT " + upper + ", COUNT(*) FROM t GROUP BY " + lower + ", " + upper +
				" HAVING " + upperSpelled + " = 1",
			want: "[1 1]",
			why:  "control: HAVING matches a key whatever its keyword case",
		},
		{
			name: "having_unrelated_literal_case",
			q: "SELECT " + lower + ", COUNT(*) FROM t GROUP BY " + lower +
				" HAVING " + upper + " = 1",
			want: "ERR 42803",
			why:  "'PQ' is not a grouping expression when only the 'pq' key groups",
		},
		{
			name: "select_item_not_a_key",
			q:    "SELECT " + upper + ", COUNT(*) FROM t GROUP BY " + lower,
			want: "ERR 42803",
			why:  "the 'PQ' item is covered by no grouping expression",
		},
		{
			name: "select_item_not_a_key_reversed",
			q:    "SELECT " + lower + ", COUNT(*) FROM t GROUP BY " + upper,
			want: "ERR 42803",
			why:  "the fold is symmetric",
		},
		{
			name: "select_item_not_a_key_beside_a_key",
			q:    "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY " + lower,
			want: "ERR 42803",
			why:  "one covered item must not cover its literal-case twin",
		},
		{
			name: "select_item_under_column_key",
			q:    "SELECT " + upper + ", COUNT(*) FROM t GROUP BY s",
			want: "[0 1] [0 2] [1 1]",
			why:  "a function of the group key s is covered",
		},
		{
			name: "alias_prefixed_keys",
			q:    "SELECT x.s = 'pq', x.s = 'PQ', COUNT(*) FROM t x GROUP BY x.s = 'pq', x.s = 'PQ'",
			want: "[false false 1] [false true 1] [true false 2]",
			why:  "an expression key starting with the source alias is stripped, then still differs by literal",
		},
		{
			name: "mixed_prefix_keys",
			q:    "SELECT x.s = 'pq', s = 'PQ', COUNT(*) FROM t AS x GROUP BY x.s = 'pq', s = 'PQ'",
			want: "[false false 1] [false true 1] [true false 2]",
			why:  "one key loses its source prefix and the other has none: both become bare texts that differ by literal",
		},
		{
			name: "mixed_prefix_keys_select_reversed",
			q:    "SELECT s = 'PQ', x.s = 'pq', COUNT(*) FROM t AS x GROUP BY x.s = 'pq', s = 'PQ'",
			want: "[false false 1] [false true 2] [true false 1]",
			why:  "the unprefixed item first: it must not take the prefixed key's slot",
		},
		{
			name: "mixed_prefix_keys_group_by_aliases",
			q:    "SELECT x.s = 'pq' AS a, s = 'PQ' AS b, COUNT(*) FROM t x GROUP BY a, b",
			want: "[false false 1] [false true 1] [true false 2]",
			why:  "the same keys named by select aliases",
		},
		{
			name: "mixed_prefix_keys_derived_source",
			q:    "SELECT d.s = 'pq', s = 'PQ', COUNT(*) FROM (SELECT id, s FROM t) AS d GROUP BY d.s = 'pq', s = 'PQ'",
			want: "[false false 1] [false true 1] [true false 2]",
			why:  "the same over a derived table's alias",
		},
		{
			name: "unresolvable_alias_prefixed_keys",
			q:    "SELECT COUNT(*) FROM t x GROUP BY x.nope = 'pq', x.nope = 'PQ'",
			want: "ERR 42703",
			why:  "the keys fail on their own unknown column, not as duplicates of one another",
		},
		{
			name: "group_by_aliases",
			q:    "SELECT a, b, COUNT(*) FROM t GROUP BY " + lower + " AS a, " + upper + " AS b",
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "a GROUP BY alias names its own key",
		},
		{
			name: "group_by_positions",
			q:    "SELECT " + lower + ", " + upper + ", COUNT(*) FROM t GROUP BY 1, 2",
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "a position names the key of its own select item",
		},
		{
			name: "qualified_keys",
			q: "SELECT CASE WHEN x.s = 'pq' THEN 1 ELSE 0 END, CASE WHEN x.s = 'PQ' THEN 1 ELSE 0 END, COUNT(*) " +
				"FROM t x GROUP BY CASE WHEN x.s = 'pq' THEN 1 ELSE 0 END, CASE WHEN x.s = 'PQ' THEN 1 ELSE 0 END",
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "the qualifier is stripped from both sides, then the keys still differ",
		},
		{
			name: "derived_table",
			q: "SELECT a, b, c FROM (SELECT " + lower + " AS a, " + upper + " AS b, COUNT(*) AS c FROM t GROUP BY " +
				lower + ", " + upper + ") d",
			want: "[0 0 1] [0 1 1] [1 0 2]",
			why:  "the same select under a derived table",
		},
		{
			name: "duplicate_key_same_literal",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + lower + ", " + lower,
			want: "ERR 42702",
			why:  "control: a repeated expression is a duplicate key",
		},
		{
			name: "duplicate_key_other_spelling",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + lower + ", " + lowerSpelled,
			want: "ERR 42702",
			why:  "control: keyword and whitespace case do not make a key different",
		},
		{
			name: "no_duplicate_key_literal_case",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + lower + ", " + upper,
			want: "[1] [1] [2]",
			why:  "two keys that differ in a literal's case are not duplicates",
		},
		{
			name: "no_duplicate_key_literal_case_not_adjacent",
			q:    "SELECT COUNT(*) FROM t GROUP BY " + lower + ", s, " + upper,
			want: "[1] [1] [2]",
			why:  "the same, with a key between them",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := run(tc.q)
			if err != nil {
				var ae *api.Error
				if errors.As(err, &ae) {
					got = "ERR " + string(ae.Code)
				} else {
					got = "ERR " + err.Error()
				}
			}
			if got != tc.want {
				t.Errorf("%s\n  query: %s\n  got:  %s\n  want: %s\n  %s", tc.name, tc.q, got, tc.want, tc.why)
			}
		})
	}
}
