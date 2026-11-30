package sqltest

// Non-finite float64 parameters (NaN / ±Infinity) are bound as typed DOUBLE
// constants, so a DOUBLE column stores them through `?` exactly as through
// INSERT … VALUES. Each value gets its own primary key so a duplicate-key
// rejection cannot stand in for the assertion.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"fdb.dev/internal/relational/sqltest/testkit"

	"fdb.dev/internal/relational/relapi"
)

func TestFDB_FloatSpecialParamProbe(t *testing.T) {
	t.Parallel()
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_fspecialp")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_fspecialp")
	testkit.MustExecCtx(t, setup, ctx,
		"CREATE SCHEMA TEMPLATE fspecialp CREATE TABLE t (id BIGINT, d DOUBLE, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_fspecialp/s WITH TEMPLATE fspecialp")
	dsn := fmt.Sprintf("fdbsql:///FRL/TESTDB_FSPECIALP?cluster_file=%s&schema=S", testkit.ClusterFile())
	db, err := sql.Open("fdbsql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	roundTrips := func(id int64, name string, v float64, ok func(float64) bool) {
		t.Run(name, func(t *testing.T) {
			if _, err := db.ExecContext(ctx,
				"INSERT INTO t (id, d) VALUES (?, ?)", id, v); err != nil {
				if strings.Contains(err.Error(), "42601") {
					t.Fatalf("%s param produced a SYNTAX error (%v) — the interpolated form "+
						"is not parseable", name, err)
				}
				t.Fatalf("%s param rejected: %v — a DOUBLE column carries every IEEE-754 "+
					"value through every other syntax", name, err)
			}
			var got float64
			if err := db.QueryRowContext(ctx,
				fmt.Sprintf("SELECT d FROM t WHERE id = %d", id)).Scan(&got); err != nil {
				t.Fatalf("%s readback: %v", name, err)
			}
			if !ok(got) {
				t.Errorf("%s param round-tripped as %v (bits %#016x)", name, got, math.Float64bits(got))
			}
		})
	}
	roundTrips(1, "nan", math.NaN(), func(v float64) bool { return math.IsNaN(v) })
	roundTrips(2, "pos_inf", math.Inf(1), func(v float64) bool { return math.IsInf(v, 1) })
	roundTrips(3, "neg_inf", math.Inf(-1), func(v float64) bool { return math.IsInf(v, -1) })

	t.Run("finite_floats_roundtrip", func(t *testing.T) {
		for i, v := range []float64{0.0, -1.5, 1e300, -1e-300, math.MaxFloat64} {
			id := 100 + i
			if _, err := db.ExecContext(ctx, "INSERT INTO t (id, d) VALUES (?, ?)", int64(id), v); err != nil {
				t.Fatalf("finite %v insert: %v", v, err)
			}
			var got float64
			if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT d FROM t WHERE id = %d", id)).Scan(&got); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if got != v {
				t.Errorf("finite float %v round-trip = %v", v, got)
			}
		}
	})
}

// A bound NaN must either round-trip BIT-EXACT or be refused. What it must
// never do is arrive as different bits than were bound.
//
// A NaN carries a sign and a 51-bit payload, and those bits are OBSERVABLE:
// they come back on readback, and an aggregate index packs its grouping key
// from them, so two payloads are two physical entries (which is exactly what
// TestFDB_FloatAggregateIndexSplitsNaNPayloads pins). Rendering every NaN as
// CAST('NaN' AS DOUBLE) would silently replace the bound bits with the parse
// constant — the same class of defect the write-symmetry work removed, one
// level down: a stored value that depends on which syntax carried it.
//
// Parameters are bound as typed constants, so every NaN payload is carried
// bit-exact; the test states the contract as a disjunction (exact or refused).
func TestFDB_FloatSpecialParam_NaNBitsAreExactOrRefused(t *testing.T) {
	t.Parallel()
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_fnanbits")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_fnanbits")
	testkit.MustExecCtx(t, setup, ctx,
		"CREATE SCHEMA TEMPLATE fnanbits CREATE TABLE t (id BIGINT, d DOUBLE, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_fnanbits/s WITH TEMPLATE fnanbits")
	dsn := fmt.Sprintf("fdbsql:///FRL/TESTDB_FNANBITS?cluster_file=%s&schema=S", testkit.ClusterFile())
	db, err := sql.Open("fdbsql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	for i, tc := range []struct {
		name string
		bits uint64
	}{
		// What math.NaN() and CAST('NaN' AS DOUBLE) both produce. This one MUST
		// be accepted: refusing it would break the ordinary case, and it is the
		// pattern the write-symmetry test binds.
		{name: "go_default_nan", bits: 0x7ff8000000000001},
		// JAVA'S Double.NaN — and the pattern a Go caller gets from
		// float32(math.NaN()) widened back to float64. It MUST be accepted, and
		// for a reason beyond convenience: this is the value Java WRITES, so
		// refusing it would mean a Go client could not re-bind a NaN it had just
		// read out of a Java-written record. That is the shared-cluster
		// invariant this port exists to hold, broken over a value that is
		// perfectly representable — CAST('NaN' AS FLOAT) evaluates to exactly
		// these bits, because ParseFloat with bitSize 32 returns
		// float64(float32(NaN)) and the cast path returns it unchanged.
		//
		// An earlier revision of this fix accepted only the pattern above and
		// rejected this one with 22023. MEASURED then, and pinned now.
		{name: "java_canonical_nan", bits: 0x7ff8000000000000},
		// Sign bit set — (+Inf)+(-Inf). Storable through UPDATE arithmetic, so
		// the column can hold it; the question is only whether the BIND path
		// can carry it truthfully.
		{name: "negative_nan", bits: 0xfff8000000000000},
		// An arbitrary payload.
		{name: "payload_nan", bits: 0x7ff123456789abcd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(500 + i)
			bound := math.Float64frombits(tc.bits)
			_, execErr := db.ExecContext(ctx,
				"INSERT INTO t (id, d) VALUES (?, ?)", id, bound)
			if execErr != nil {
				// Refusal is allowed — but it must be a clear typed rejection,
				// not the confusing 42601 that an unrenderable literal produces.
				if strings.Contains(execErr.Error(), "42601") {
					t.Fatalf("%s produced a SYNTAX error (%v); a refusal must say what it "+
						"cannot represent", tc.name, execErr)
				}
				var apiErr *api.Error
				if !errors.As(execErr, &apiErr) || apiErr.Code != api.ErrCodeInvalidParameter {
					t.Fatalf("%s refused with %v, want a typed %s", tc.name, execErr,
						api.ErrCodeInvalidParameter)
				}
				return
			}
			var got float64
			if scanErr := db.QueryRowContext(ctx,
				fmt.Sprintf("SELECT d FROM t WHERE id = %d", id)).Scan(&got); scanErr != nil {
				t.Fatalf("%s readback: %v", tc.name, scanErr)
			}
			if math.Float64bits(got) != tc.bits {
				t.Errorf("%s was ACCEPTED but stored %#016x instead of the bound %#016x. A bound "+
					"value that is neither preserved nor refused is silent corruption: the sign "+
					"and payload are observable on readback and in index keys",
					tc.name, math.Float64bits(got), tc.bits)
			}
		})
	}

	// An accepted pattern is not merely "some NaN" — it must be the bound bits.
	// Both go through the Go values a caller actually has in hand, rather than
	// through hex constants, so the test fails if either of those ordinary
	// expressions stops being bindable.
	for _, tc := range []struct {
		name string
		id   int64
		val  float64
		why  string
	}{
		{
			name: "math_NaN", id: 600, val: math.NaN(),
			why: "math.NaN() is what any Go caller passes",
		},
		{
			name: "widened_float32_NaN", id: 601, val: float64(float32(math.NaN())),
			why: "float32(math.NaN()) widened is Java's Double.NaN — the pattern read " +
				"back from a Java-written record",
		},
	} {
		t.Run("accepted_"+tc.name+"_is_bit_exact", func(t *testing.T) {
			if _, e := db.ExecContext(ctx,
				"INSERT INTO t (id, d) VALUES (?, ?)", tc.id, tc.val); e != nil {
				t.Fatalf("%s must bind (%s): %v", tc.name, tc.why, e)
			}
			var got float64
			if e := db.QueryRowContext(ctx,
				fmt.Sprintf("SELECT d FROM t WHERE id = %d", tc.id)).Scan(&got); e != nil {
				t.Fatalf("readback: %v", e)
			}
			if math.Float64bits(got) != math.Float64bits(tc.val) {
				t.Errorf("%s round-tripped as %#016x, want %#016x",
					tc.name, math.Float64bits(got), math.Float64bits(tc.val))
			}
		})
	}

	// The two accepted patterns must be DISTINCT. If the toolchain ever made
	// ParseFloat("NaN", 32) and ParseFloat("NaN", 64) agree, the cases above
	// would silently become one test run twice and the FLOAT-cast rendering
	// would stop being covered.
	t.Run("the_two_accepted_patterns_are_distinct", func(t *testing.T) {
		if math.Float64bits(math.NaN()) == math.Float64bits(float64(float32(math.NaN()))) {
			t.Fatal("math.NaN() and its float32-widened form share a bit pattern; the " +
				"two-rendering distinction this test rests on has collapsed")
		}
	})
}

// A bound parameter's STATIC TYPE must not depend on its value.
//
// A float64 parameter is a DOUBLE whatever its bits. When parameters were
// rendered as SQL text a NaN travelled as a CAST, which could retype it; the
// leak was observable in two ways that have nothing to do with the bits:
//
//   - `SELECT ?` reported FLOAT column metadata, where every other bound
//     float64 (including the OTHER NaN pattern, and every finite value) reports
//     DOUBLE. A client reading result metadata would see the declared type of a
//     column change based on which NaN payload happened to be bound.
//   - `CAST(? AS FLOAT)` collapsed into an identity cast and SUCCEEDED, while a
//     genuine DOUBLE→FLOAT cast of a NaN must fail 22F3H. Go rejects it at
//     cascades/values/value_cast_targets.go's float64 arm, matching CastValue.java:168-170
//     ("Cannot cast NaN or Infinite to FLOAT") — so the leak did not merely
//     mislabel a type, it skipped a Java-parity rejection.
//
// Both were MEASURED on the bare rendering before the outer DOUBLE cast was
// added, which is why this test asserts the type surface rather than trusting
// that a value-preserving rendering is value-preserving in every dimension.
func TestFDB_FloatSpecialParam_BoundNaNKeepsDoubleStaticType(t *testing.T) {
	t.Parallel()
	if testkit.ClusterFile() == "" {
		t.Skip("FDB not available (no Docker)")
	}
	ctx := context.Background()
	setup := testkit.OpenDB(t, "/FRL/testdb_fnantype")
	testkit.MustExecCtx(t, setup, ctx, "CREATE DATABASE /FRL/testdb_fnantype")
	testkit.MustExecCtx(t, setup, ctx,
		"CREATE SCHEMA TEMPLATE fnantype CREATE TABLE t (id BIGINT, d DOUBLE, PRIMARY KEY (id))")
	testkit.MustExecCtx(t, setup, ctx, "CREATE SCHEMA /FRL/testdb_fnantype/s WITH TEMPLATE fnantype")
	dsn := fmt.Sprintf("fdbsql:///FRL/TESTDB_FNANTYPE?cluster_file=%s&schema=S", testkit.ClusterFile())
	db, err := sql.Open("fdbsql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// A projection of a bound parameter still needs a row to project over.
	testkit.MustExecCtx(t, db, ctx, "INSERT INTO t (id, d) VALUES (1, 1.0)")

	cases := []struct {
		name string
		val  float64
		nan  bool
	}{
		{name: "java_canonical_nan", val: float64(float32(math.NaN())), nan: true},
		{name: "go_default_nan", val: math.NaN(), nan: true},
		// The control. A finite double has never gone through a CAST rendering,
		// so it fixes what "correct" looks like independently of the NaN arms —
		// without it, a change that retyped EVERY parameter would still pass.
		{name: "finite_control", val: 1.5},
	}

	t.Run("select_param_advertises_DOUBLE", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rows, qErr := db.QueryContext(ctx, "SELECT ? FROM t", tc.val)
				if qErr != nil {
					t.Fatalf("SELECT ?: %v", qErr)
				}
				defer rows.Close()
				colTypes, ctErr := rows.ColumnTypes()
				if ctErr != nil {
					t.Fatalf("ColumnTypes: %v", ctErr)
				}
				if len(colTypes) != 1 {
					t.Fatalf("got %d columns, want 1", len(colTypes))
				}
				if got := colTypes[0].DatabaseTypeName(); got != "DOUBLE" {
					t.Errorf("a bound float64 %s advertises %s, want DOUBLE — the parameter's "+
						"static type must not depend on its VALUE", tc.name, got)
				}
				// And the value still survives, so a fix that corrected the type
				// by rendering different bits cannot pass this.
				if !rows.Next() {
					t.Fatal("no row")
				}
				var got float64
				if sErr := rows.Scan(&got); sErr != nil {
					t.Fatalf("scan: %v", sErr)
				}
				if math.Float64bits(got) != math.Float64bits(tc.val) {
					t.Errorf("%s projected as %#016x, want %#016x",
						tc.name, math.Float64bits(got), math.Float64bits(tc.val))
				}
			})
		}
	})

	// With the static type correct, an explicit DOUBLE→FLOAT cast of a bound NaN
	// reaches the real cast and is refused, exactly as the same cast of a NaN
	// from any other source is. This is the Java-parity behaviour the type leak
	// was skipping, so it is asserted for BOTH patterns.
	t.Run("cast_param_to_FLOAT_rejects_NaN_like_java", func(t *testing.T) {
		for _, tc := range cases {
			if !tc.nan {
				continue
			}
			t.Run(tc.name, func(t *testing.T) {
				var out sql.NullFloat64
				cErr := db.QueryRowContext(ctx, "SELECT CAST(? AS FLOAT) FROM t", tc.val).Scan(&out)
				if cErr == nil {
					t.Fatalf("CAST(? AS FLOAT) of %s SUCCEEDED (returned %v). A DOUBLE→FLOAT "+
						"cast of a NaN must be refused — Java fails it at CastValue.java:168-170, "+
						"and success here means the parameter was typed FLOAT and the cast "+
						"collapsed into an identity", tc.name, out)
				}
				var apiErr *api.Error
				if !errors.As(cErr, &apiErr) || apiErr.Code != api.ErrCodeInvalidCast {
					t.Errorf("CAST(? AS FLOAT) of %s failed with %v, want %s (InvalidCast)",
						tc.name, cErr, api.ErrCodeInvalidCast)
				}
			})
		}
	})
}
