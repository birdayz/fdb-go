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
