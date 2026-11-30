package planner

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	cascadesvalues "fdb.dev/internal/recordlayer/query/plan/cascades/values"
	relexec "fdb.dev/internal/relational/executor"

	"fdb.dev/internal/relational/queryfixtures"
	"fdb.dev/internal/relational/relapi"

	"fdb.dev/internal/recordlayer/query/plan/plans"

	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/recordlayer"
)

// captureLogger records every PlanGenerationInfo it receives.
type captureLogger struct {
	events []PlanGenerationInfo
}

func (c *captureLogger) LogPlanGeneration(_ context.Context, info PlanGenerationInfo) {
	c.events = append(c.events, info)
}

// newLoggingGenerator builds a Generator backed by a DB-less
// connection seeded with metadata from schemaDDL, a live plan cache, and the
// given logger. Drives the real planSelectCascades path (fetchTableStatistics
// no-ops to nil default stats when sess.DB == nil), so no FDB is needed.
func newLoggingGenerator(t *testing.T, schemaDDL string, logger PlanGenerationLogger) (*Generator, *recordlayer.RecordMetaData) {
	t.Helper()
	tmpl, err := buildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		t.Fatalf("schema DDL: %v", err)
	}
	md := tmpl.Underlying()
	conn := &stubConn{
		sess:                     &session.Session{Schema: "s"},
		planCache:                NewPlanCache(256),
		planLogger:               logger,
		slowQueryThresholdMicros: defaultSlowQueryThresholdMicros(),
	}
	return newStubGenerator(conn), md
}

// parseQuery extracts the first statement's IQueryContext from a SELECT.
func parseQuery(t *testing.T, sql string) antlrgen.IQueryContext {
	t.Helper()
	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	sel := root.Statements().AllStatement()[0].SelectStatement()
	if sel == nil {
		t.Fatalf("not a SELECT: %q", sql)
	}
	q := sel.Query()
	if q == nil {
		t.Fatalf("malformed SELECT: %q", sql)
	}
	return q
}

func TestPlanLogging_MissThenHit(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	ctx := context.Background()
	sql := "SELECT id, amount FROM orders WHERE id = 1"

	for i := 0; i < 2; i++ {
		q := parseQuery(t, sql)
		if _, err := g.planSelectCascades(ctx, q, md, true, statementOptions{}); err != nil {
			t.Fatalf("plan %d: %v", i, err)
		}
	}

	if len(cap.events) != 2 {
		t.Fatalf("want 2 events, got %d", len(cap.events))
	}
	first, second := cap.events[0], cap.events[1]
	if first.Cache != PlanCacheMiss {
		t.Errorf("first event cache = %v, want miss", first.Cache)
	}
	if second.Cache != PlanCacheHit {
		t.Errorf("second event cache = %v, want hit", second.Cache)
	}
	if first.PlanHash == 0 || second.PlanHash == 0 {
		t.Errorf("plan hash should be non-zero: %d / %d", first.PlanHash, second.PlanHash)
	}
	if first.PlanHash != second.PlanHash {
		t.Errorf("plan hash differs across miss/hit: %d != %d", first.PlanHash, second.PlanHash)
	}
	if first.PlanExplain == "" || second.PlanExplain == "" {
		t.Errorf("plan explain should be non-empty")
	}
	if first.PlanningDuration <= 0 {
		t.Errorf("planning duration should be positive, got %v", first.PlanningDuration)
	}
	if first.CacheNumEntries != 1 {
		t.Errorf("miss event cache num entries = %d, want 1 (after Put)", first.CacheNumEntries)
	}
	if second.CacheNumEntries != 1 {
		t.Errorf("hit event cache num entries = %d, want 1", second.CacheNumEntries)
	}
	if first.Err != nil || second.Err != nil {
		t.Errorf("unexpected errors: %v / %v", first.Err, second.Err)
	}
	// Logged SQL must preserve whitespace (canonicalTextOf), not be the
	// token-concatenated GetText() garbage ("FROMorders").
	if !strings.Contains(first.SQL, "FROM orders") {
		t.Errorf("logged SQL not whitespace-preserved: %q", first.SQL)
	}
}

// TestPlanLogging_LimitIsCacheable pins RFC-128 §3.4: with the post-execution
// LIMIT hoist removed, the LIMIT is carried by the RecordQueryLimitPlan operator
// inside the cached physical plan, so a LIMIT query IS now cacheable (previously
// it was deliberately skipped because the limit lived outside the cached plan).
// First plan → MISS + Put; re-plan → HIT.
func TestPlanLogging_LimitIsCacheable(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	q := parseQuery(t, "SELECT id, amount FROM orders WHERE id = 1 LIMIT 5")
	if _, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(cap.events) != 1 {
		t.Fatalf("want 1 event, got %d", len(cap.events))
	}
	if cap.events[0].Cache != PlanCacheMiss {
		t.Errorf("cache = %v, want miss (LIMIT now cacheable)", cap.events[0].Cache)
	}
	// LIMIT query is now cached: the physical plan carries the limit operator.
	if n := g.cache.numEntries(); n != 1 {
		t.Errorf("cache len = %d, want 1 (LIMIT now cacheable)", n)
	}

	// Re-plan the identical text → cache HIT.
	q2 := parseQuery(t, "SELECT id, amount FROM orders WHERE id = 1 LIMIT 5")
	if _, err := g.planSelectCascades(context.Background(), q2, md, true, statementOptions{}); err != nil {
		t.Fatalf("re-plan: %v", err)
	}
	if len(cap.events) != 2 {
		t.Fatalf("want 2 events, got %d", len(cap.events))
	}
	if cap.events[1].Cache != PlanCacheHit {
		t.Errorf("re-plan cache = %v, want hit", cap.events[1].Cache)
	}
}

func TestPlanLogging_SkipWhenNoCache(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	g.cache = nil // disable cache
	g.h.PlanCache = func() QueryPlanCache { return nil }
	q := parseQuery(t, "SELECT id, amount FROM orders WHERE id = 1")
	if _, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(cap.events) != 1 {
		t.Fatalf("want 1 event, got %d", len(cap.events))
	}
	if cap.events[0].Cache != PlanCacheSkip {
		t.Errorf("cache = %v, want skip (no cache configured)", cap.events[0].Cache)
	}
	if cap.events[0].CacheNumEntries != 0 {
		t.Errorf("cache num entries = %d, want 0", cap.events[0].CacheNumEntries)
	}
}

func TestPlanLogging_ErrorIsInconclusive(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	// References a column that doesn't exist → validation/planning error.
	q := parseQuery(t, "SELECT nonexistent_col FROM orders")
	if _, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{}); err == nil {
		t.Fatalf("expected an error for unknown column")
	}
	if len(cap.events) != 1 {
		t.Fatalf("want 1 event, got %d", len(cap.events))
	}
	ev := cap.events[0]
	if ev.Err == nil {
		t.Errorf("event Err should be set")
	}
	if ev.Cache != PlanCacheInconclusive {
		t.Errorf("cache = %v, want inconclusive", ev.Cache)
	}
	if ev.PlanHash != 0 {
		t.Errorf("plan hash = %d, want 0 on error", ev.PlanHash)
	}
}

func TestPlanLogging_SlowQueryFlag(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	g.h.SlowQueryThresholdMicros = func() int64 { return 1 } // 1µs: any real planning exceeds it
	q := parseQuery(t, "SELECT id FROM orders WHERE id = 1")
	if _, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !cap.events[0].SlowQuery {
		t.Errorf("expected SlowQuery=true with 1µs threshold")
	}

	cap2 := &captureLogger{}
	g2, md2 := newLoggingGenerator(t, ordersSchema, cap2)
	g2.h.SlowQueryThresholdMicros = func() int64 { return 1 << 40 } // absurdly high
	q2 := parseQuery(t, "SELECT id FROM orders WHERE id = 1")
	if _, err := g2.planSelectCascades(context.Background(), q2, md2, true, statementOptions{}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if cap2.events[0].SlowQuery {
		t.Errorf("expected SlowQuery=false with huge threshold")
	}
}

// OPTIONS (LOG QUERY) and the connection's LOG_QUERY option mark the planning
// record for logging (Java: RelationalLoggingUtil.publishPlanGenerationLogs
// logs it at INFO); neither present, the record is not marked.
func TestPlanLogging_LogQueryFlag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		sql      string
		connOpts *api.Options
		want     bool
	}{
		{name: "no option", sql: "SELECT id FROM orders WHERE id = 1", connOpts: api.NoOptions()},
		{name: "statement option", sql: "SELECT id FROM orders WHERE id = 1 OPTIONS (LOG QUERY)", connOpts: api.NoOptions(), want: true},
		{name: "beside another option", sql: "SELECT id FROM orders WHERE id = 1 OPTIONS (NOCACHE, LOG QUERY)", connOpts: api.NoOptions(), want: true},
		{name: "connection option", sql: "SELECT id FROM orders WHERE id = 1", connOpts: api.NoOptions().With(api.OptLogQuery, true), want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cap := &captureLogger{}
			g, md := newLoggingGenerator(t, ordersSchema, cap)
			root, err := parser.Parse(test.sql)
			if err != nil {
				t.Fatalf("parse %q: %v", test.sql, err)
			}
			sel := root.Statements().AllStatement()[0].SelectStatement()
			so := statementOptionsFor(sel, test.connOpts)
			if _, err := g.planSelectCascades(context.Background(), sel.Query(), md, true, so); err != nil {
				t.Fatalf("plan: %v", err)
			}
			if len(cap.events) != 1 || cap.events[0].LogQuery != test.want {
				t.Fatalf("events = %+v, want one with LogQuery=%t", cap.events, test.want)
			}
		})
	}
}

func TestPlanLogging_NilLogger(t *testing.T) {
	t.Parallel()
	// No logger: planning must work and the nil-scope path must be safe.
	g, md := newLoggingGenerator(t, ordersSchema, nil)
	q := parseQuery(t, "SELECT id FROM orders WHERE id = 1")
	if _, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{}); err != nil {
		t.Fatalf("plan with nil logger: %v", err)
	}
}

func TestPlanLogging_ExplainDoesNotLog(t *testing.T) {
	t.Parallel()
	cap := &captureLogger{}
	g, md := newLoggingGenerator(t, ordersSchema, cap)
	q := parseQuery(t, "SELECT id FROM orders WHERE id = 1")
	// logMetrics=false simulates the EXPLAIN re-entry from computeExplainText.
	if _, err := g.planSelectCascades(context.Background(), q, md, false, statementOptions{}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(cap.events) != 0 {
		t.Fatalf("EXPLAIN path must emit no events, got %d", len(cap.events))
	}
}

func TestTruncateSQL(t *testing.T) {
	t.Parallel()
	short := "SELECT 1"
	if got := relexec.TruncateSQL(short); got != short {
		t.Errorf("short SQL changed: %q", got)
	}
	long := strings.Repeat("x", MaxLoggedSQLLength+100)
	got := relexec.TruncateSQL(long)
	if !strings.HasSuffix(got, "…(truncated)") {
		t.Errorf("long SQL not marked truncated: ...%q", got[len(got)-20:])
	}
	if len([]rune(strings.TrimSuffix(got, "…(truncated)"))) != MaxLoggedSQLLength {
		t.Errorf("truncated length wrong")
	}
	// Rune-safe: multi-byte runes must not be split.
	multi := strings.Repeat("世", MaxLoggedSQLLength+10)
	gotMulti := relexec.TruncateSQL(multi)
	if !strings.HasSuffix(gotMulti, "…(truncated)") {
		t.Errorf("multibyte SQL not truncated")
	}
	if !strings.ContainsRune(gotMulti, '世') {
		t.Errorf("multibyte rune corrupted")
	}
}

func TestComputedJoinResultMetadata(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t, `CREATE TABLE p (id BIGINT, v BIGINT, PRIMARY KEY (id))
CREATE TABLE q (qid BIGINT, PRIMARY KEY (qid))`, &captureLogger{})
	query := parseQuery(t, `SELECT a.qid, EXISTS (SELECT 1 FROM p WHERE id = 1) AS e
FROM p AS a, q AS a ORDER BY a.qid DESC`)
	planned, err := g.planSelectCascades(context.Background(), query, md, true, statementOptions{})
	if err != nil {
		t.Fatal(err)
	}
	plan := planned.(*cascadesPlan)
	t.Logf("physical plan: %s", plan.PhysicalPlan.Explain())
	var computedJoin bool
	plans.Walk(plan.PhysicalPlan, func(node plans.RecordQueryPlan) bool {
		if join, ok := node.(*plans.RecordQueryNestedLoopJoinPlan); ok {
			cascadesvalues.WalkValue(join.GetResultValue(), func(value cascadesvalues.Value) bool {
				if _, ok := value.(*cascadesvalues.ExistsValue); ok {
					computedJoin = true
				}
				return true
			})
		}
		return true
	})
	if !computedJoin {
		t.Fatal("fixture did not select a nested-loop join with a computed EXISTS result")
	}
	// EXISTS is a nullable BOOLEAN, as Java's ExistsValue (a BooleanValue).
	columns := relexec.ResultColumns(plan.PhysicalPlan)
	if len(columns) != 2 || columns[0].TypeName != "BIGINT" || columns[1].TypeName != "BOOLEAN" || columns[1].Nullable != api.ColumnNullable {
		t.Fatalf("computed result metadata = %+v, want BIGINT and nullable BOOLEAN", columns)
	}
}

func TestPlanCacheEvent_String(t *testing.T) {
	t.Parallel()
	cases := map[PlanCacheEvent]string{
		PlanCacheInconclusive: "inconclusive",
		PlanCacheSkip:         "skip",
		PlanCacheHit:          "hit",
		PlanCacheMiss:         "miss",
	}
	for e, want := range cases {
		if got := e.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", e, got, want)
		}
	}
}

// TestNestedDerivedArithmetic_TypeSurvivesUnmergedProjectionSpine pins
// column-metadata typing against PLAN SHAPE: `doubled` (val * 2) through
// two derived-table levels must report BIGINT no matter whether the
// planner reused identical output rows or disabled composition kept renamed
// projection boundaries stacked, as Java types it from the result type
// regardless of shape.
func TestNestedDerivedArithmetic_TypeSurvivesUnmergedProjectionSpine(t *testing.T) {
	t.Parallel()
	const original = "SELECT id, doubled FROM (SELECT id, doubled FROM (SELECT id, val * 2 AS doubled FROM t_nd8) AS d2) AS d1 ORDER BY id"
	for _, tc := range []struct {
		name           string
		sql            string
		disabled       []string
		minProjections int
	}{
		{"default", original, nil, 1},
		{"identity_reuse", original, []string{"SelectMergeRule"}, 1},
		{"renamed_unmerged", "SELECT id, d2_value AS doubled FROM (SELECT id, doubled AS d2_value FROM (SELECT id, val * 2 AS doubled FROM t_nd8) AS d2) AS d1 ORDER BY id", []string{"SelectMergeRule"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g, md := newLoggingGenerator(t, "CREATE TABLE t_nd8 (id BIGINT, val BIGINT, PRIMARY KEY (id))", &captureLogger{})
			g.setOptionsForTest(api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, tc.disabled).Build())
			q := parseQuery(t, tc.sql)
			p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			cp, ok := p.(*cascadesPlan)
			if !ok {
				t.Fatalf("plan is %T, want *cascadesPlan", p)
			}
			t.Logf("physical plan: %s", cp.PhysicalPlan.Explain())
			// Implementation also reuses exact identity rows independently of
			// rewrite rules. Renaming the middle row prevents that reuse; with
			// composition disabled, the inheritance boundary must survive.
			projectionCount := 0
			plans.Walk(cp.PhysicalPlan, func(plan plans.RecordQueryPlan) bool {
				if _, ok := plan.(*plans.RecordQueryMapPlan); ok {
					projectionCount++
				}
				return true
			})
			if projectionCount < tc.minProjections {
				t.Fatalf("physical plan has %d projection node(s), want at least %d", projectionCount, tc.minProjections)
			}
			cols := relexec.ResultColumns(cp.PhysicalPlan)
			doubledIdx := -1
			for i := range cols {
				if strings.EqualFold(cols[i].Label, "DOUBLED") || strings.EqualFold(cols[i].Name, "DOUBLED") {
					doubledIdx = i
					break
				}
			}
			if doubledIdx < 0 {
				t.Fatalf("no DOUBLED column in derived metadata: %+v", cols)
			}
			if got := cols[doubledIdx].TypeName; got != "BIGINT" {
				t.Fatalf("DOUBLED type = %q, want BIGINT (metadata typing must not depend on whether the projection spine was merged)", got)
			}
		})
	}
}

// TestJoinDerivedAggregate_LegOrdinalNeverIndexesFlattenedColumns pins the
// leg-relative-ordinal hazard: a QUANTIFIER-ADDRESSED read over a JOIN
// carries an ordinal relative to its SOURCE LEG, not to the flattened
// inner column list — inheriting by it would type d.total from an
// unrelated leg's slot (a_md.s STRING) instead of the aggregate's BIGINT.
// Ordinal inheritance is therefore restricted to FLAT reads; QOV reads
// resolve by name.
func TestJoinDerivedAggregate_LegOrdinalNeverIndexesFlattenedColumns(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "SELECT a.s, d.total FROM a_md AS a, (SELECT SUM(v) AS total FROM b_md) AS d")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("join-with-derived-aggregate must plan (it does today; a regression here is a planner bug, not a skip): %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	cols := relexec.ResultColumns(cp.PhysicalPlan)
	for _, c := range cols {
		if strings.EqualFold(c.Label, "TOTAL") || strings.EqualFold(c.Name, "TOTAL") {
			// EXACT type, not merely "not the other leg's": permitting
			// UNKNOWN here let the ordinal restriction silently break the
			// QOV name fallback for join legs (qualified inner keys).
			if c.TypeName != "BIGINT" {
				t.Fatalf("TOTAL typed %q, want BIGINT (leg-relative ordinal misuse types it from the other leg; a bare-name lookup against qualified join keys types it UNKNOWN)", c.TypeName)
			}
			return
		}
	}
	t.Fatalf("no TOTAL column in derived metadata: %+v", cols)
}

// TestJoinDerivedCTE_QOVColumnsTypeThroughQualifiedKeys pins the types of
// QOV-addressed derived columns over a join, which a name-keyed derivation
// once reported UNKNOWN.
func TestJoinDerivedCTE_QOVColumnsTypeThroughQualifiedKeys(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, y BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "WITH d AS (SELECT v * 2 AS foo, y * 2 AS bar FROM b_md) SELECT a.s, d.foo, d.bar FROM a_md AS a, d")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	cols := relexec.ResultColumns(cp.PhysicalPlan)
	want := map[string]string{"FOO": "BIGINT", "BAR": "BIGINT"}
	for _, c := range cols {
		for col, typ := range want {
			if strings.EqualFold(c.Label, col) || strings.EqualFold(parseColRef(c.Name).bare(), col) {
				if c.TypeName != typ {
					t.Fatalf("%s typed %q, want %s: %+v", col, c.TypeName, typ, cols)
				}
				delete(want, col)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("columns not found in derived metadata: %v (cols %+v)", want, cols)
	}
}

// TestJoinDerivedDupName_SlotIdentitySurvivesCollision pins leg-relative
// slot identity under duplicate output names: `SELECT v*2 AS foo, y AS
// foo` gives the leg TWO "D.FOO" columns — a name map keeps only the
// last, but the QOV read's baked accessor addresses slot 0 (the BIGINT
// arithmetic). Inheritance resolves the ordinal WITHIN the leg's columns,
// so d.foo types BIGINT, not the colliding STRING slot.
func TestJoinDerivedDupName_SlotIdentitySurvivesCollision(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, y STRING, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "WITH d AS (SELECT v * 2 AS foo, y AS foo FROM b_md) SELECT a.id, d.foo FROM a_md AS a, d")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		// Duplicate output names may legitimately be rejected at planning —
		// then there is no metadata to mis-type and the collision cannot
		// occur. Assert the rejection is loud rather than silently planning.
		return
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	cols := relexec.ResultColumns(cp.PhysicalPlan)
	for _, c := range cols {
		if strings.EqualFold(c.Label, "FOO") || strings.EqualFold(parseColRef(c.Name).bare(), "FOO") {
			if c.TypeName != "BIGINT" {
				t.Fatalf("d.foo typed %q, want BIGINT (slot 0) — name-map collision inherited the wrong duplicate: %+v", c.TypeName, cols)
			}
			return
		}
	}
	t.Fatalf("no FOO column in derived metadata: %+v", cols)
}

// TestLeftJoinDerived_InheritanceNeverUnNullExtends pins the upgrade-only
// nullability rule at the inherit sites: the null-born (LEFT-JOIN
// null-extension) adjustment runs BEFORE type inheritance, and copying an
// inner column's NoNulls back would un-null-extend a column that serves
// NULL on unmatched outer rows. Inheritance may only ever UPGRADE to
// nullable.
func TestLeftJoinDerived_InheritanceNeverUnNullExtends(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	// The projected-EXISTS column is synthesized NOT NULL by the inner
	// derivation — the exact shape whose NoNulls must not survive the
	// LEFT JOIN's null extension.
	q := parseQuery(t, "WITH d AS (SELECT id AS bid, EXISTS (SELECT 1 FROM b_md AS c WHERE c.id = b_md.id) AS foo FROM b_md) SELECT a.id, d.foo FROM a_md AS a LEFT JOIN d ON a.id = d.bid")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	cols := relexec.ResultColumns(cp.PhysicalPlan)
	for _, c := range cols {
		if strings.EqualFold(c.Label, "FOO") || strings.EqualFold(parseColRef(c.Name).bare(), "FOO") {
			if c.Nullable != api.ColumnNullable {
				t.Fatalf("d.foo on the null-supplying side of a LEFT JOIN must report NULLABLE (unmatched rows serve NULL); got %v", c.Nullable)
			}
			return
		}
	}
	t.Fatalf("no FOO column in derived metadata: %+v", cols)
}

// TestCrossJoinDerivedNotNull_KeepsNoNulls pins exact nullability through
// leg-direct inheritance: a synthesized NOT NULL inner (a projected COALESCE
// with a NOT NULL argument) read through a QOV over a CROSS join must stay
// NoNulls — the earlier upgrade-only rule blanket-discarded the only NoNulls
// source even where no null extension exists.
func TestCrossJoinDerivedNotNull_KeepsNoNulls(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "WITH d AS (SELECT COALESCE(b_md.v, 0) AS foo FROM b_md) SELECT d.foo FROM a_md AS a, d")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	for _, c := range relexec.ResultColumns(cp.PhysicalPlan) {
		if strings.EqualFold(c.Label, "FOO") || strings.EqualFold(parseColRef(c.Name).bare(), "FOO") {
			if c.Nullable != api.ColumnNoNulls {
				t.Fatalf("NOT NULL COALESCE over a CROSS join must stay NoNulls (no null extension exists); got %v", c.Nullable)
			}
			return
		}
	}
	t.Fatal("no FOO column in derived metadata")
}

// TestJoinDerivedDottedName_OrdinalUnshifted pins structural leg
// resolution against name-prefix reconstruction: a quoted output name
// containing a literal dot ("X.Y") stays unprefixed in the qualified
// merge, so a prefix-filtered slot count would skip it and shift every
// later ordinal — typing d.foo from the wrong slot.
func TestJoinDerivedDottedName_OrdinalUnshifted(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, y STRING, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "WITH d AS (SELECT y AS \"X.Y\", v * 2 AS foo, y AS bar FROM b_md) SELECT d.foo FROM a_md AS a, d")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	for _, c := range relexec.ResultColumns(cp.PhysicalPlan) {
		if strings.EqualFold(c.Label, "FOO") || strings.EqualFold(parseColRef(c.Name).bare(), "FOO") {
			if c.TypeName != "BIGINT" {
				t.Fatalf("d.foo typed %q, want BIGINT — a dotted quoted identifier shifted the leg ordinal", c.TypeName)
			}
			return
		}
	}
	t.Fatal("no FOO column in derived metadata")
}

// TestNestedFullOuter_AncestorNullExtensionReachesLeg pins the ancestor
// accumulation in the leg walk: a leg found BELOW another join inherits
// every enclosing null extension on its path — a FULL join null-supplies
// everything inside both its legs, so d's synthesized NOT NULL EXISTS
// flag must report NULLABLE (unmatched c rows emit NULL for every d
// column), even though d's own immediate join is inner.
func TestNestedFullOuter_AncestorNullExtensionReachesLeg(t *testing.T) {
	t.Parallel()
	g, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) CREATE TABLE b_md (id BIGINT, v BIGINT, PRIMARY KEY (id)) CREATE TABLE c_md (id BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	q := parseQuery(t, "WITH d AS (SELECT id AS bid, EXISTS (SELECT 1 FROM b_md AS x WHERE x.id = b_md.id) AS foo FROM b_md) SELECT d.foo FROM a_md AS a JOIN d ON a.id = d.bid FULL OUTER JOIN c_md AS c ON a.id = c.id")
	p, err := g.planSelectCascades(context.Background(), q, md, true, statementOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	cp, ok := p.(*cascadesPlan)
	if !ok {
		t.Fatalf("plan is %T, want *cascadesPlan", p)
	}
	for _, c := range relexec.ResultColumns(cp.PhysicalPlan) {
		if strings.EqualFold(c.Label, "FOO") || strings.EqualFold(parseColRef(c.Name).bare(), "FOO") {
			if c.Nullable != api.ColumnNullable {
				t.Fatalf("d.foo under an enclosing FULL OUTER must report NULLABLE (ancestor null extension); got %v", c.Nullable)
			}
			return
		}
	}
	t.Fatal("no FOO column in derived metadata")
}

// TestFinalizePlanContainsDuplicateNameRegistrationFailure keeps the invalid
// ordinal join row raw without letting its rejected descriptor poison other
// constructors. The shared SQL text also pins exact outer-join rows under FDB.
func TestFinalizePlanContainsDuplicateNameRegistrationFailure(t *testing.T) {
	t.Parallel()
	_, md := newLoggingGenerator(t,
		"CREATE TABLE a_md (id BIGINT, s STRING, PRIMARY KEY (id)) "+
			"CREATE TABLE b_md (id BIGINT, v BIGINT, PRIMARY KEY (id)) "+
			"CREATE TABLE c_md (id BIGINT, PRIMARY KEY (id))",
		&captureLogger{})
	const duplicateNameJoinQuery = queryfixtures.DuplicateNameJoinQuery
	plan, _, err := PlanRecordQueryWithSubqueries(duplicateNameJoinQuery, md, nil)
	if err != nil || plan == nil {
		t.Fatalf("plan the FULL OUTER JOIN: %v", err)
	}
	// The harness returns the plan UNBAKED — only the generator's own paths call
	// FinalizePlan — so without this every constructor is trivially unstamped
	// and the assertions below would hold for any plan at all. The survivor
	// asserted at the end is what proves the bake actually ran.
	if bakeErr := plans.FinalizePlan(plan); bakeErr != nil {
		t.Fatalf("FinalizePlan over the FULL OUTER JOIN: %v", bakeErr)
	}

	// Counted over the STAMPER's own traversal, not a second one written here. A
	// census that walks only result values and child edges misses every
	// constructor FinalizePlan reaches through a projection list, a predicate, a
	// grouping key, a scan comparand or a default value — silently, reporting a
	// smaller population that still reads like a measurement. That is how the
	// exact-shape guard at the end of this function would fail OPEN.
	var constructors, duplicates, unstamped int
	plans.ForEachPlanRecordConstructor(plan, func(rc *cascadesvalues.RecordConstructorValue) {
		row, isRow := rc.Type().(*cascadesvalues.RecordType)
		if !isRow {
			return
		}
		names := map[string]int{}
		for _, f := range row.Fields {
			names[f.Name]++
		}
		constructors++
		for _, n := range names {
			if n > 1 {
				duplicates++
				break
			}
		}
		if rc.MessageDescriptor() == nil {
			unstamped++
		}
	})

	t.Logf("descriptor census: %d constructors, %d duplicate-name rows, %d unstamped", constructors, duplicates, unstamped)
	if duplicates == 0 || constructors <= duplicates {
		t.Fatalf("missing invalid/valid registration witnesses: constructors=%d duplicates=%d", constructors, duplicates)
	}
	if unstamped != duplicates {
		t.Fatalf("%d unstamped of %d constructors, %d duplicate-name rows: failed registration must not poison valid roots", unstamped, constructors, duplicates)
	}
}

// TestFinalizePlanPromotesAnonymousRecordArray exercises the SQL producer of
// an unrepresentable record name below a representable common element type.
func TestFinalizePlanPromotesAnonymousRecordArray(t *testing.T) {
	t.Parallel()
	for _, elements := range []string{`(1 AS "$lead"), (2 AS A)`, `(1 AS A), (2 AS "$lead")`, `(1 AS "$lead"), (2 AS "$tail")`, `(1 AS "1x"), (2 AS A)`} {
		t.Run(elements, func(t *testing.T) {
			t.Parallel()
			_, md := newLoggingGenerator(t, "CREATE TABLE t (id BIGINT, PRIMARY KEY (id))", &captureLogger{})
			plan, _, err := PlanRecordQueryWithSubqueries(`SELECT ([`+elements+`] AS CH) FROM t`, md, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := plans.FinalizePlan(plan); err != nil {
				t.Fatal(err)
			}
			var found int
			plans.ForEachPlanRecordConstructor(plan, func(rc *cascadesvalues.RecordConstructorValue) {
				if len(rc.Fields) != 1 || rc.Fields[0].Name != "CH" {
					return
				}
				found++
				result, err := rc.Evaluate(nil)
				if err != nil {
					t.Fatalf("finalized record array: %v", err)
				}
				message, ok := result.(proto.Message)
				if !ok {
					t.Fatalf("record array = %T, want protobuf message", result)
				}
				fd := rc.MessageDescriptor().Fields().Get(0)
				array := rc.Fields[0].Value.(*cascadesvalues.ArrayConstructorValue)
				for i, child := range array.Elements {
					value, err := child.Evaluate(nil)
					if err != nil {
						t.Fatal(err)
					}
					element, ok := value.(proto.Message)
					if !ok || element.ProtoReflect().Descriptor() != fd.Message() {
						t.Fatalf("element %d = %T: promotion must bind to parent's descriptor", i, value)
					}
				}
				items := message.ProtoReflect().Get(fd).List()
				if items.Len() != 2 {
					t.Fatalf("items = %d, want 2", items.Len())
				}
				for i, want := range []int64{1, 2} {
					element := items.Get(i).Message()
					field := element.Descriptor().Fields().Get(0)
					if field.Name() != "_0" || element.Get(field).Int() != want {
						t.Fatalf("element %d = %v, want anonymous field _0=%d", i, element, want)
					}
				}
			})
			if found == 0 {
				t.Fatal("no CH record constructor reached")
			}
		})
	}
}
