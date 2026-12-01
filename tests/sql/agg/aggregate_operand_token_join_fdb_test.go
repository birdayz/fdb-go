package sqltest

// Two aggregates whose operands are different token sequences must stay two
// aggregates when the operands' texts join to the same string.
//
// An operand's name is its tokens concatenated without separators, so
// `COUNT(a IS NULL)` and `COUNT(aisnull)` (a column named aisnull) both
// rendered COUNT(AISNULL). The SELECT list kept them apart by position, but a
// HAVING, ORDER BY or SELECT-expression aggregate is matched to the SELECT's
// aggregates by that name: an aggregate repeated from the list was dropped as
// already present. The result was a wrong error for HAVING (0AF00 "could not
// bind an aggregate call"), a duplicate-column error for two ORDER BY
// aggregates (42701), and a WRONG ORDER when ORDER BY named one of the pair
// while the SELECT list held the other.
//
// The data makes the two members of each pair differ in every group, so a
// cross-bound aggregate shows in the rows. Java binds by value identity and
// answers every query below.

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"fdb.dev/internal/relational/sqltest/testkit"
)

func TestFDB_AggregateOperandsThatJoinToOneTextStayDistinct(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_agg_tokjoin")
	exec := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	exec(setup, "CREATE DATABASE /FRL/testdb_agg_tokjoin")
	exec(setup, "CREATE SCHEMA TEMPLATE agg_tokjoin "+
		"CREATE TABLE t (id BIGINT, g BIGINT, a BOOLEAN, b BOOLEAN, aisnull BIGINT, aorb BIGINT, nota BIGINT, s STRING, PRIMARY KEY (id))")
	exec(setup, "CREATE SCHEMA /FRL/testdb_agg_tokjoin/s WITH TEMPLATE agg_tokjoin")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_AGG_TOKJOIN?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// g=1 holds ids 1-2 and g=2 holds ids 3-5. Per group:
	//   COUNT(a IS NULL)  2 | 3        COUNT(aisnull)  2 | 0
	//   COUNT(a OR b)     2 | 1        COUNT(aorb)     0 | 3
	//   COUNT(NOT a)      1 | 2        COUNT(nota)     2 | 0
	//   COUNT(s='pq')     2 | 0        COUNT(s='p''q') 0 | 1
	for _, v := range []string{
		"(1, 1, NULL, true, 5, NULL, 1, 'pq')",
		"(2, 1, true, false, 6, NULL, 2, 'pq')",
		"(3, 2, false, NULL, NULL, 3, NULL, 'p''q')",
		"(4, 2, true, true, NULL, 4, NULL, 'x')",
		"(5, 2, NULL, NULL, NULL, 5, NULL, 'y')",
	} {
		exec(db, "INSERT INTO t VALUES "+v)
	}

	rowsOf := func(t *testing.T, q string) (string, error) {
		t.Helper()
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatalf("columns %q: %v", q, err)
		}
		var out []string
		for rows.Next() {
			cells := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cells {
				ptrs[i] = &cells[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan %q: %v", q, err)
			}
			parts := make([]string, len(cells))
			for i, c := range cells {
				parts[i] = fmt.Sprintf("%v", c)
			}
			out = append(out, "["+strings.Join(parts, " ")+"]")
		}
		return strings.Join(out, " "), rows.Err()
	}

	for _, tc := range []struct {
		name string
		q    string
		want string
		why  string
	}{
		{
			name: "select_list_pair_control",
			q:    "SELECT COUNT(a IS NULL), COUNT(aisnull) FROM t",
			want: "[5 2]",
			why:  "green before the fix: the SELECT list binds by position",
		},
		{
			name: "having_repeats_the_other_member",
			q:    "SELECT COUNT(aisnull) FROM t HAVING COUNT(a IS NULL) = 5",
			want: "[2]",
			why:  "answered 0AF00: the HAVING aggregate was dropped as already present",
		},
		{
			name: "having_repeats_the_other_member_false",
			q:    "SELECT COUNT(a IS NULL) FROM t HAVING COUNT(aisnull) = 5",
			want: "",
			why:  "COUNT(aisnull) is 2, so no row — a cross-bound HAVING would see 5",
		},
		{
			name: "having_on_both_members_per_group",
			q:    "SELECT g FROM t GROUP BY g HAVING COUNT(a IS NULL) = 3 AND COUNT(aisnull) = 0 ORDER BY g",
			want: "[2]",
			why:  "answered 0AF00",
		},
		{
			name: "select_expressions_over_both_members",
			q:    "SELECT COUNT(aisnull) + 1, COUNT(a IS NULL) * 10 FROM t",
			want: "[3 50]",
			why:  "answered 0AF00: the second aggregate was dropped from the SELECT-expression harvest",
		},
		{
			name: "order_by_the_member_the_select_list_lacks",
			q:    "SELECT g, COUNT(aisnull) FROM t GROUP BY g ORDER BY COUNT(a IS NULL) DESC, g",
			want: "[2 0] [1 2]",
			why:  "answered [1 2] [2 0]: ORDER BY sorted by COUNT(aisnull), a WRONG ORDER with no error",
		},
		{
			name: "order_by_the_other_direction",
			q:    "SELECT g, COUNT(a IS NULL) FROM t GROUP BY g ORDER BY COUNT(aisnull) DESC, g",
			want: "[1 2] [2 3]",
			why:  "answered [2 3] [1 2]",
		},
		{
			name: "order_by_both_members",
			q:    "SELECT g FROM t GROUP BY g ORDER BY COUNT(a IS NULL) DESC, COUNT(aisnull)",
			want: "[2] [1]",
			why:  "answered 42701 duplicate column COUNT(AISNULL) in ORDER BY",
		},
		{
			name: "or_against_a_column_named_aorb",
			q:    "SELECT g, COUNT(aorb) FROM t GROUP BY g ORDER BY COUNT(a OR b) DESC",
			want: "[1 0] [2 3]",
			why:  "answered [2 3] [1 0]",
		},
		{
			name: "not_against_a_column_named_nota",
			q:    "SELECT g, COUNT(nota) FROM t GROUP BY g ORDER BY COUNT(NOT a) DESC",
			want: "[2 0] [1 2]",
			why:  "answered [1 2] [2 0]",
		},
		{
			name: "adjacent_string_literals_against_a_doubled_quote",
			q: "SELECT g, COUNT(CASE WHEN s = 'p' 'q' THEN 1 END) FROM t GROUP BY g " +
				"ORDER BY COUNT(CASE WHEN s = 'p''q' THEN 1 END) DESC",
			want: "[2 0] [1 2]",
			why: "'p' 'q' is the literal pq and 'p''q' is p'q. Planned literals name themselves by pool " +
				"reference, so this is a control for the planned path; the unplanned rendering " +
				"is pinned in the tokenizer's operand-text test",
		},
		{
			name: "repeating_one_aggregate_still_matches_itself",
			q:    "SELECT g, COUNT(a IS NULL) FROM t GROUP BY g HAVING COUNT(a IS NULL) = 3 ORDER BY COUNT(a IS NULL)",
			want: "[2 3]",
			why:  "control: the separator must not stop a genuine repeat matching its SELECT aggregate",
		},
		{
			name: "respelled_operand_still_matches_itself",
			q:    "SELECT g, COUNT(a IS NULL) FROM t GROUP BY g HAVING COUNT( a  IS   NULL ) = 3",
			want: "[2 3]",
			why:  "control: whitespace in the source is not part of the operand's identity",
		},
		{
			name: "group_keys_over_the_same_pair",
			q:    "SELECT a IS NULL, aisnull, COUNT(*) FROM t GROUP BY a IS NULL, aisnull ORDER BY aisnull, COUNT(*) DESC",
			want: "[false <nil> 2] [true <nil> 1] [true 5 1] [false 6 1]",
			why:  "control: grouping keys keep the source slice and never collided",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rowsOf(t, tc.q)
			if err != nil {
				t.Fatalf("%s\n  query: %s\n  error: %v\n  %s", tc.name, tc.q, err, tc.why)
			}
			if got != tc.want {
				t.Errorf("%s\n  query: %s\n  got:  %s\n  want: %s\n  %s", tc.name, tc.q, got, tc.want, tc.why)
			}
		})
	}
}

// A delimited identifier's name is written bare in operand text only where that
// cannot read as something else. A column named "A.B" written bare is the
// qualified reference a.b, and a column named "NULL" is the literal NULL, so
// each keeps its quotes and stays a different aggregate from its look-alike.
func TestFDB_AggregateOperandsOverDelimitedLookAlikesStayDistinct(t *testing.T) {
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	t.Parallel()
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_agg_tokdelim")
	exec := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	exec(setup, "CREATE DATABASE /FRL/testdb_agg_tokdelim")
	exec(setup, "CREATE SCHEMA TEMPLATE agg_tokdelim "+
		`CREATE TABLE u (id BIGINT, g BIGINT, b BIGINT, "A.B" BIGINT, "NULL" BIGINT, PRIMARY KEY (id))`)
	exec(setup, "CREATE SCHEMA /FRL/testdb_agg_tokdelim/s WITH TEMPLATE agg_tokdelim")
	db, err := sql.Open("fdbsql",
		fmt.Sprintf("fdbsql:///FRL/TESTDB_AGG_TOKDELIM?cluster_file=%s&schema=S", testkit.ClusterFile()))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// Per group:  COUNT(a.b) 2 | 1   COUNT("A.B") 0 | 2   COUNT("NULL") 0 | 1   COUNT(NULL) 0 | 0
	for _, v := range []string{
		"(1, 1, 10, NULL, NULL)",
		"(2, 1, 20, NULL, NULL)",
		"(3, 2, 30, 7, NULL)",
		"(4, 2, NULL, 8, 9)",
	} {
		exec(db, "INSERT INTO u VALUES "+v)
	}
	for _, tc := range []struct{ name, q, want string }{
		{"having_qualified_against_dotted_name", `SELECT g, COUNT("A.B") FROM u AS a GROUP BY g HAVING COUNT(a.b) = 2`, "[1 0]"},
		{"having_dotted_name_against_qualified", `SELECT g, COUNT(a.b) FROM u AS a GROUP BY g HAVING COUNT("A.B") = 2`, "[2 1]"},
		{"order_by_qualified_against_dotted_name", `SELECT g, COUNT("A.B") FROM u AS a GROUP BY g ORDER BY COUNT(a.b) DESC`, "[1 0] [2 2]"},
		{"order_by_dotted_name_against_qualified", `SELECT g, COUNT(a.b) FROM u AS a GROUP BY g ORDER BY COUNT("A.B") DESC`, "[2 1] [1 2]"},
		{"having_column_named_null_against_literal", `SELECT g, COUNT(NULL) FROM u GROUP BY g HAVING COUNT("NULL") = 1`, "[2 0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.QueryContext(ctx, tc.q)
			if err != nil {
				t.Fatalf("query: %s\n  error: %v", tc.q, err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var g, n any
				if err := rows.Scan(&g, &n); err != nil {
					t.Fatalf("scan %q: %v", tc.q, err)
				}
				out = append(out, fmt.Sprintf("[%v %v]", g, n))
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("query: %s\n  error: %v", tc.q, err)
			}
			if got := strings.Join(out, " "); got != tc.want {
				t.Errorf("query: %s\n  got:  %s\n  want: %s", tc.q, got, tc.want)
			}
		})
	}
}
