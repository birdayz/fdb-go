package sqltest

// `[(c)]` is an ARRAY of a one-field RECORD, and every function argument is
// flattened back to its single element. The flatten reaches INTO the array and
// rebuilds it around the scalar, which its record element type cannot take:
// Java's LightArrayConstructorValue.withChildren → PromoteValue.inject raises
// SemanticException INCOMPATIBLE_TYPE, 22000 "A value cannot be assigned to a
// variable …". Go's equivalent rebuild used to produce a nil Value, and the
// predicate lift dereferenced it: the connection recovered a panic, answered
// XX000 "internal error" and was logged as a serious fault.
//
// Every shape below was measured against the live JVM
// (conformance/array_one_field_record_java_probe_test.go). WHERE, JOIN ... ON
// and HAVING all reach the same predicate walk, so each is pinned here, along
// with the operand positions that flatten and the bare-array cases that must
// NOT. Three shapes differ from Java and are pinned as Go's answer, each
// recorded in DIVERGENCES.md: a parenthesised WHERE condition, a bare HAVING
// array, and a flatten error reported before an unresolved name.

import (
	"context"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/sqltest/testkit"
	"github.com/onsi/gomega"
)

const arrayRecordIncompatible = "A value cannot be assigned to a variable because the type of the value does not " +
	"match the type of the variable and cannot be promoted to the type of the variable."

func TestFDB_ArrayOfOneFieldRecord_NeverPanicsTheWalker(t *testing.T) {
	t.Parallel()
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	ctx := context.Background()
	db := testkit.SetupErrorDB(t, "/FRL/testdb_array_onefield", "arrayonefield",
		"CREATE TABLE t (id BIGINT, a BIGINT, b BIGINT, PRIMARY KEY (id)) "+
			"CREATE TABLE u (id BIGINT, c BIGINT, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t (id, a, b) VALUES (1, 1, 10), (2, 2, 20), (3, 1, 30)")
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO u (id, c) VALUES (1, 5), (2, 6)")

	// One connection for every case: a recovered panic poisons it, so the
	// follow-up query at the end fails if any case above panicked.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	incompatible := []struct{ name, sql string }{
		{"where_eq", "SELECT id FROM t WHERE [(id)] = [(id)]"},
		{"where_eq_literal", "SELECT id FROM t WHERE [(id)] = [(1)]"},
		{"where_eq_scalar_array", "SELECT id FROM t WHERE [(id)] = [id]"},
		{"where_lt", "SELECT id FROM t WHERE [(id)] < [(id)]"},
		{"where_is_null", "SELECT id FROM t WHERE [(id)] IS NULL"},
		{"where_not", "SELECT id FROM t WHERE NOT [(id)]"},
		{"where_and_bare_left", "SELECT id FROM t WHERE [(id)] AND id = 1"},
		{"where_or_bare_right", "SELECT id FROM t WHERE id = 1 OR [(id)]"},
		{"where_and", "SELECT id FROM t WHERE id = 1 AND [(id)] = [(id)]"},
		{"where_or", "SELECT id FROM t WHERE id = 1 OR [(id)] = [(id)]"},
		{"where_in", "SELECT id FROM t WHERE [(id)] IN ([(id)])"},
		{"where_between", "SELECT id FROM t WHERE [(id)] BETWEEN [(id)] AND [(id)]"},
		{"where_distinct", "SELECT id FROM t WHERE [(id)] IS NOT DISTINCT FROM [(id)]"},
		{"where_arith", "SELECT id FROM t WHERE [(id)] + 1 = 2"},
		{"where_subscript", "SELECT id FROM t WHERE [(id)][1] = 1"},
		{"where_subscript_paren", "SELECT id FROM t WHERE ([(id)])[1] = 1"},
		{"where_func_arg", "SELECT id FROM t WHERE ABS([(id)]) = 1"},
		{"where_coalesce", "SELECT id FROM t WHERE COALESCE([(id)], [(id)]) = [(id)]"},
		{"where_promotion_eq", "SELECT id FROM t WHERE [(1), (2.5)] = [(1), (2.5)]"},
		{"where_promotion_not", "SELECT id FROM t WHERE NOT [(1), (2.5)]"},
		{"proj_promotion_arg", "SELECT ABS([(1), (2.5)]) FROM t WHERE id = 1"},
		{"proj_eq", "SELECT [(id)] = [(id)] FROM t WHERE id = 1"},
		{"proj_arith", "SELECT [(id)] + 1 FROM t WHERE id = 1"},
		{"proj_func_arg", "SELECT ABS([(id)]) FROM t WHERE id = 1"},
		{"proj_subscript", "SELECT [(id)][1] FROM t WHERE id = 1"},
		{"proj_case_arm", "SELECT CASE WHEN a = 1 THEN [(id)] ELSE [(id)] END FROM t WHERE id = 1"},
		{"on_eq", "SELECT t.id FROM t JOIN u ON [(t.id)] = [(u.id)]"},
		{"having_eq", "SELECT a FROM t GROUP BY a HAVING [(a)] = [(a)]"},
		{"having_agg", "SELECT a FROM t GROUP BY a HAVING [(MAX(b))] = [(MAX(b))]"},
	}
	for _, c := range incompatible {
		t.Run(c.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			rows, err := conn.QueryContext(ctx, c.sql)
			if rows != nil {
				_ = rows.Close()
			}
			g.Expect(err).To(gomega.HaveOccurred(), c.sql)
			apiErr := testkit.AsAPIError(err)
			g.Expect(apiErr).NotTo(gomega.BeNil(), "%v", err)
			g.Expect(apiErr.Code).To(gomega.Equal(api.ErrCodeCannotConvertType), "%s: %v", c.sql, err)
			g.Expect(apiErr.Message).To(gomega.Equal(arrayRecordIncompatible))
		})
	}

	// A bare array is nobody's function argument: nothing flattens it, so it
	// is only not a boolean (WHERE, ON and a CASE condition; Java 42804).
	for _, c := range []struct{ name, sql string }{
		{"where_bare", "SELECT id FROM t WHERE [(id)]"},
		{"where_promotion_bare", "SELECT id FROM t WHERE [(1), (2.5)]"},
		{"on_bare", "SELECT t.id FROM t JOIN u ON [(t.id)]"},
		{"case_when_bare", "SELECT CASE WHEN [(id)] THEN 1 ELSE 2 END FROM t WHERE id = 1"},
		// The whole row of a single-column source is a one-field record that a bare
		// condition does not flatten (it answered before the flatten moved).
		{"where_whole_row_single_column", "SELECT 1 FROM (SELECT a = 1 AS flag FROM t) d WHERE d"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			rows, err := conn.QueryContext(ctx, c.sql)
			if rows != nil {
				_ = rows.Close()
			}
			g.Expect(err).To(gomega.HaveOccurred(), c.sql)
			apiErr := testkit.AsAPIError(err)
			g.Expect(apiErr).NotTo(gomega.BeNil(), "%v", err)
			g.Expect(apiErr.Code).To(gomega.Equal(api.ErrCodeDatatypeMismatch), "%s: %v", c.sql, err)
			g.Expect(apiErr.Message).To(gomega.HavePrefix("expected boolean expression"))
		})
	}

	// The three divergences from Java (DIVERGENCES.md), pinned as Go's answer.
	for _, c := range []struct {
		name, sql string
		code      api.ErrorCode
	}{
		// A parenthesised WHERE condition is read as the condition, so the array
		// inside it flattens: Go 22000, Java 42804.
		{"where_paren", "SELECT id FROM t WHERE ([(id)])", api.ErrCodeCannotConvertType},
		{"where_paren_paren", "SELECT id FROM t WHERE (([(id)]))", api.ErrCodeCannotConvertType},
		{"where_paren_promotion", "SELECT id FROM t WHERE ([(1), (2.5)])", api.ErrCodeCannotConvertType},
		// Go flattens each operand as it walks it, Java walks every operand first:
		// Go 22000, Java 42703.
		{"where_flatten_before_resolve", "SELECT id FROM t WHERE [(id)] = nosuch", api.ErrCodeCannotConvertType},
		// A bare HAVING array is 42804 in Go and 42803 in Java.
		{"having_bare", "SELECT a FROM t GROUP BY a HAVING [(a)]", api.ErrCodeDatatypeMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			rows, err := conn.QueryContext(ctx, c.sql)
			if rows != nil {
				_ = rows.Close()
			}
			g.Expect(err).To(gomega.HaveOccurred(), c.sql)
			apiErr := testkit.AsAPIError(err)
			g.Expect(apiErr).NotTo(gomega.BeNil(), "%v", err)
			g.Expect(apiErr.Code).To(gomega.Equal(c.code), "%s: %v", c.sql, err)
		})
	}

	// Controls: the array of a scalar, and the projection of the one-field
	// record array, still answer; so the verdicts above come from the flatten.
	t.Run("controls_answer", func(t *testing.T) {
		g := gomega.NewWithT(t)
		for _, q := range []string{
			"SELECT id FROM t WHERE [id] = [id] ORDER BY id",
			"SELECT t.id FROM t JOIN u ON [t.id] = [u.id] ORDER BY t.id",
			"SELECT [(id)] FROM t WHERE id = 1",
		} {
			rows, err := conn.QueryContext(ctx, q)
			g.Expect(err).NotTo(gomega.HaveOccurred(), q)
			g.Expect(rows.Close()).To(gomega.Succeed())
		}
	})

	t.Run("connection_not_poisoned", func(t *testing.T) {
		g := gomega.NewWithT(t)
		rows, err := conn.QueryContext(ctx, "SELECT id FROM t ORDER BY id")
		g.Expect(err).NotTo(gomega.HaveOccurred(), "a recovered panic poisons the connection")
		g.Expect(rows.Close()).To(gomega.Succeed())
	})
}
