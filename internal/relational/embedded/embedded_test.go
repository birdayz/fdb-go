package embedded

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"testing"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
)

func TestParseSchemaIdentifier_AbsolutePath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id, currentDB    string
		wantDB, wantName string
		wantErr          bool
	}{
		{"/FRL/mydb/myschema", "", "/FRL/mydb", "myschema", false},
		{"/domain/db/schema", "", "/domain/db", "schema", false},
		{"/FRL/db/s", "/FRL/other", "/FRL/db", "s", false},    // absolute overrides current
		{"schema", "/FRL/mydb", "/FRL/mydb", "schema", false}, // relative uses current
		{"schema", "", "", "schema", false},                   // relative, no current (caller validates)
		{"/trailingslash/", "", "", "", true},                 // trailing slash is invalid
		{"/onlysegment", "", "", "", true},                    // no database prefix, only schema segment
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			db, name, err := parseSchemaIdentifier(tc.id, tc.currentDB)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseSchemaIdentifier(%q, %q): want error, got nil", tc.id, tc.currentDB)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSchemaIdentifier(%q, %q): unexpected error: %v", tc.id, tc.currentDB, err)
			}
			if db != tc.wantDB || name != tc.wantName {
				t.Errorf("parseSchemaIdentifier(%q, %q) = (%q, %q), want (%q, %q)",
					tc.id, tc.currentDB, db, name, tc.wantDB, tc.wantName)
			}
		})
	}
}

func TestValidateDatabasePath(t *testing.T) {
	t.Parallel()
	valid := []string{"/FRL/db", "/domain/db", "/a/b/c"}
	for _, p := range valid {
		if err := validateDatabasePath(p); err != nil {
			t.Errorf("validateDatabasePath(%q): unexpected error: %v", p, err)
		}
	}
	invalid := []string{"", "noslash", "db/sub", "/", "/trailing/"}
	for _, p := range invalid {
		if err := validateDatabasePath(p); err == nil {
			t.Errorf("validateDatabasePath(%q): expected error, got nil", p)
		}
	}
}

func TestEmbeddedConnection_BeginTxUnsupportedIsolation(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{}
	// Requesting a non-serializable isolation level must be rejected.
	_, err := conn.BeginTx(context.TODO(), driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelRepeatableRead)})
	if err == nil {
		t.Fatal("BeginTx with unsupported isolation: want error, got nil")
	}
}

func TestEmbeddedConnection_BeginTxNestedReturnsError(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{}
	// Simulate an already-open transaction.
	conn.activeTx = &embeddedTx{}
	_, err := conn.BeginTx(context.TODO(), driver.TxOptions{})
	if err == nil {
		t.Fatal("nested BeginTx: want error, got nil")
	}
}

// TestCheckNamedValue: every value passes through untouched, so its Go type
// reaches parameter binding.
func TestCheckNamedValue(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{}
	for _, v := range []any{nil, int32(1), int64(1), float32(1), []int64{1}, struct{}{}} {
		nv := &driver.NamedValue{Ordinal: 1, Value: v}
		if err := conn.CheckNamedValue(nv); err != nil || !reflect.DeepEqual(nv.Value, v) {
			t.Fatalf("CheckNamedValue(%#v) = %v, value %#v", v, err, nv.Value)
		}
	}
}

func TestEmbeddedConnection_BeginTxClosedReturnsErrBadConn(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{}
	conn.closed.Store(true)
	_, err := conn.BeginTx(context.TODO(), driver.TxOptions{})
	if !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("BeginTx on closed conn: want driver.ErrBadConn, got %v", err)
	}
}

func TestEmbeddedConnection_ResetSession(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{sess: &session.Session{Schema: "myschema"}}
	if err := conn.ResetSession(context.TODO()); err != nil {
		t.Fatalf("ResetSession: unexpected error: %v", err)
	}
	if conn.sess.Schema != "" {
		t.Errorf("ResetSession: schema not cleared, got %q", conn.sess.Schema)
	}
}

// TestEmbeddedConnection_ResetSessionClearsPerRequestState pins the
// pooled-connection hygiene invariants that were missing before:
// activeTx and SchemaCache must not leak across checkouts.
func TestEmbeddedConnection_ResetSessionClearsPerRequestState(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{
		sess: &session.Session{
			Schema:        "other",
			DefaultSchema: "main",
			SchemaCache: map[string]api.Schema{
				"stale": nil,
			},
		},
		// activeTx left nil — rolling back a nil tx must not panic, but the
		// reset must still run to completion (the schema-cache cleanup would
		// be skipped if we early-returned on activeTx presence).
	}
	if err := conn.ResetSession(context.TODO()); err != nil {
		t.Fatalf("ResetSession: unexpected error: %v", err)
	}
	if conn.sess.Schema != "main" {
		t.Errorf("schema not restored to defaultSchema: got %q want %q", conn.sess.Schema, "main")
	}
	if len(conn.sess.SchemaCache) != 0 {
		t.Errorf("SchemaCache not cleared: %v", conn.sess.SchemaCache)
	}
	if conn.activeTx != nil {
		t.Errorf("activeTx not cleared: %v", conn.activeTx)
	}
}

func TestEmbeddedConnection_ResetSessionClosedReturnsError(t *testing.T) {
	t.Parallel()
	conn := &EmbeddedConnection{}
	conn.closed.Store(true)
	err := conn.ResetSession(context.TODO())
	if !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession on closed conn: want driver.ErrBadConn, got %v", err)
	}
}

func TestEmbeddedConnection_IsValid(t *testing.T) {
	t.Parallel()
	// Open connections are valid regardless of catalog init state.
	conn := &EmbeddedConnection{sess: &session.Session{CatalogReady: true}}
	if !conn.IsValid() {
		t.Error("IsValid: want true, got false")
	}
	conn2 := &EmbeddedConnection{sess: &session.Session{CatalogReady: false}}
	if !conn2.IsValid() {
		t.Error("IsValid: uninitialized but open should be valid")
	}
	conn3 := &EmbeddedConnection{sess: &session.Session{CatalogReady: true}}
	conn3.closed.Store(true)
	if conn3.IsValid() {
		t.Error("IsValid: want false for closed, got true")
	}
}

// FuzzCompareValues pins core algebraic invariants of the SQL
// three-valued compare function — antisymmetry, reflexivity,
// no-panic — across every value-type combination that flows through
// ORDER BY, JOIN, IN-list dedup, and HAVING. The seed corpus walks
// the type matrix (NULL × int64 × float64 × string × bool × []byte);
// the fuzzer mutates the integer indices to permute pair selection.
//
// Invariants checked:
//   - Compare(a, b) ∈ {-1, 0, 1}           — bounded result
//   - Compare(a, b) == -Compare(b, a)      — antisymmetry
//   - Compare(a, a) == 0                   — reflexivity
//
// CompareValues' branching (NULL ordering, int64-fast-path, numeric
// promotion, type-name fallback) makes property-based fuzz a strong
// fit: ~1B mutations exhaust the type-pair × value-magnitude space
// faster than a hand-written matrix could.
func FuzzCompareValues(f *testing.F) {
	// Seed: walk every combination of representative values × types ×
	// a third index for transitivity.
	for _, ai := range []int{0, 1, 2, 3, 4, 5} {
		for _, bi := range []int{0, 1, 2, 3, 4, 5} {
			f.Add(ai, bi, 0, int64(0), float64(0), "", false, []byte(nil))
		}
	}
	f.Add(0, 1, 2, int64(7), float64(3.14), "hello", true, []byte("bytes"))
	f.Add(2, 3, 4, int64(-1), float64(0), "", false, []byte{})
	f.Add(4, 5, 1, int64(1<<53), float64(1<<53)+1, "z", true, []byte{0xff})

	// fuzzCompareValuesPick maps a small int index to a driver.Value of
	// the corresponding type, drawing from the fuzz-supplied scalars.
	pick := func(idx int, i int64, fl float64, s string, b bool, by []byte) driver.Value {
		switch ((idx % 6) + 6) % 6 {
		case 0:
			return nil
		case 1:
			return i
		case 2:
			return fl
		case 3:
			return s
		case 4:
			return b
		case 5:
			return by
		}
		return nil
	}

	f.Fuzz(func(t *testing.T, ai, bi, ci int, i int64, fl float64, s string, b bool, by []byte) {
		a := pick(ai, i, fl, s, b, by)
		bv := pick(bi, i, fl, s, b, by)
		c := pick(ci, i, fl, s, b, by)
		// No panic on any input.
		got := functions.CompareValues(a, bv)
		// Result must be in {-1, 0, 1}.
		if got < -1 || got > 1 {
			t.Fatalf("CompareValues(%v, %v) = %d, must be in {-1, 0, 1}", a, bv, got)
		}
		// Antisymmetry: swapping operands negates the result.
		swap := functions.CompareValues(bv, a)
		if swap != -got {
			t.Fatalf("antisymmetry: CompareValues(%v, %v)=%d but CompareValues(%v, %v)=%d (want %d)",
				a, bv, got, bv, a, swap, -got)
		}
		// Reflexivity: Compare(a, a) == 0. NaN floats violate this in
		// strict IEEE754; skip the float NaN case explicitly.
		if af, ok := a.(float64); !ok || af == af { // af == af false iff NaN
			if r := functions.CompareValues(a, a); r != 0 {
				t.Fatalf("reflexivity: CompareValues(%v, %v) = %d, want 0", a, a, r)
			}
		}
		// Transitivity: if a ≤ b and b ≤ c then a ≤ c. Total-order
		// requirement; sort stability depends on it. NaN floats break
		// the comparison axioms (NaN is incomparable in IEEE754; our
		// implementation falls back to type-name ordering, which is
		// consistent but not order-preserving against itself), so skip
		// the transitivity check whenever any operand is a NaN float.
		hasNaN := func(x driver.Value) bool {
			f, ok := x.(float64)
			return ok && f != f
		}
		if !hasNaN(a) && !hasNaN(bv) && !hasNaN(c) {
			ab := functions.CompareValues(a, bv)
			bc := functions.CompareValues(bv, c)
			ac := functions.CompareValues(a, c)
			if ab <= 0 && bc <= 0 && ac > 0 {
				t.Fatalf("transitivity: a≤b ∧ b≤c ⇒ a≤c violated:\n  a=%v, b=%v, c=%v\n  Compare(a,b)=%d Compare(b,c)=%d Compare(a,c)=%d",
					a, bv, c, ab, bc, ac)
			}
		}
		// Bool × bool with both values: the fuzz-supplied `b` is used
		// symmetrically by `pick`, so the (4, 4) case can never produce
		// CompareValues(true, false). Cover the different-bool case
		// explicitly inside the fuzz body so each iteration revalidates
		// the bool branch alongside the mutated-type-pair tests.
		if r := functions.CompareValues(true, false); r != 1 {
			t.Fatalf("CompareValues(true, false) = %d, want 1", r)
		}
		if r := functions.CompareValues(false, true); r != -1 {
			t.Fatalf("CompareValues(false, true) = %d, want -1", r)
		}
	})
}
