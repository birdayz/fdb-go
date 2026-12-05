package planner

import (
	"maps"
	"testing"

	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/recordlayer"
)

const pagedAggregateDDL = "CREATE TABLE w(id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY(id)) " +
	"CREATE TABLE dst(id BIGINT, total BIGINT, PRIMARY KEY(id))"

const pagedAggregateSource = "SELECT f AS id, SUM(g + ?) AS total FROM w GROUP BY f ORDER BY f"

func planPagedAggregate(t *testing.T, sql string) (*cascadesPlan, error) {
	t.Helper()
	text, args := splitStatementArgs(sql)
	md, err := harnessMetaData(pagedAggregateDDL)
	if err != nil {
		t.Fatal(err)
	}
	// The schema has no indexes or statistics. A non-nil DB selects the real
	// DML planning path; the stub supplies metadata and requires no store I/O.
	conn := &stubConn{md: md, sess: &session.Session{DB: &recordlayer.FDBDatabase{}}}
	defer func() {
		for _, release := range conn.releaseParams {
			release()
		}
	}()
	g := newStubGenerator(conn)
	g.SetArgs(args)
	plan, err := g.Plan(t.Context(), text)
	if err != nil {
		return nil, err
	}
	physical, ok := plan.(*cascadesPlan)
	if !ok || physical.PhysicalPlan == nil {
		t.Fatalf("%s: expected physical plan, got %T", sql, plan)
	}
	return physical, nil
}

type aggregateContext uint8

const (
	aggInsert aggregateContext = iota
	aggPooledSelect
	aggScalar
	aggRefusedIn
)

type pagedAggregateCase struct {
	name, sql     string
	context       aggregateContext
	code, message string
	shape, inner  string
	pool          map[string]any
}

const (
	aggregatePaging = " LIMIT ? OFFSET ?"
	sumPageBody     = "SELECT SUM(g + ?) FROM w GROUP BY f ORDER BY f" + aggregatePaging
	maxPageBody     = "SELECT MAX(g) FROM w GROUP BY f ORDER BY f LIMIT $lim OFFSET $off"

	groupedW         = "StreamingAgg(keys=[_current.F#1], InMemorySort([_current.F#1 ASC], Scan(W)))"
	insertPageSource = "Map(" + groupedW + ", {ID: _current.F#0, TOTAL: _current.SUM(G+?)#1})"
	outerScalarPage  = "Map(Scan(W, [=]), {TOTAL: (SCALAR_SUBQUERY q$N)})"
	innerScalarSum   = "Map(Map(" + groupedW + ", {_0: _current.SUM(G+@0)#1, _1: _current.F#0}), {_0: _current._0#0})"
	innerScalarMax   = "Map(Map(" + groupedW + ", {_0: _current.MAX(G)#1, _1: _current.F#0}), {_0: _current._0#0})"
)

// Recorded with the parse-tree aggregate and LIMIT readers. INSERT deliberately
// does not pool its inputs; the matching SELECT checks the pooled operand.
var pagedAggregateCases = []pagedAggregateCase{
	{
		name: "insert_bound", context: aggInsert,
		sql:   "INSERT INTO dst " + pagedAggregateSource + aggregatePaging + "|3,1,1",
		shape: "Insert(DST, Limit(1, offset=1, " + insertPageSource + "))",
	},
	{
		name: "insert_larger_page", context: aggInsert,
		sql:   "INSERT INTO dst " + pagedAggregateSource + aggregatePaging + "|3,2,1",
		shape: "Insert(DST, Limit(2, offset=1, " + insertPageSource + "))",
	},
	// Supply only the aggregate operand, leaving both paging parameters missing.
	{
		name: "insert_missing_page_parameter", context: aggInsert,
		sql:  "INSERT INTO dst " + pagedAggregateSource + aggregatePaging + "|3",
		code: "42F02", message: "No value found for parameter 2",
	},
	{
		name: "insert_without_page", context: aggInsert,
		sql:   "INSERT INTO dst " + pagedAggregateSource + "|3",
		shape: "Insert(DST, " + insertPageSource + ")",
	},
	{
		name: "select_pooled_twin", context: aggPooledSelect,
		sql:   pagedAggregateSource + aggregatePaging + "|3,1,1",
		shape: "Limit(1, offset=1, Map(" + groupedW + ", {ID: _current.F#0, TOTAL: _current.SUM(G+@0)#1}))",
		pool:  map[string]any{"0": int64(3)},
	},
	{
		name: "projected_scalar", context: aggScalar,
		sql:   "SELECT (" + sumPageBody + ") AS total FROM w WHERE id = 1|3,1,1",
		shape: outerScalarPage, inner: "Limit(1, offset=1, " + innerScalarSum + ")",
		pool: map[string]any{"0": int64(3), "3": int64(1)},
	},
	{
		name: "scalar_predicate", context: aggScalar,
		sql:   "SELECT id FROM w WHERE id = (" + maxPageBody + ")|lim=1,off=1",
		shape: "Map(Scan(W, [=]), {ID: _current.ID#0})", inner: "Limit(1, offset=1, " + innerScalarMax + ")",
	},
	{
		name: "projected_scalar_zero_offset", context: aggScalar,
		sql:   "SELECT (" + sumPageBody + ") AS total FROM w WHERE id = 1|3,1,0",
		shape: outerScalarPage, inner: "Limit(1, " + innerScalarSum + ")",
		pool: map[string]any{"0": int64(3), "3": int64(1)},
	},
	// Use the very same inner queries as the scalar cases. IN (SELECT …)
	// is refused; a failure here is not evidence that the inner block planned.
	{
		name: "refused_in_positional", context: aggRefusedIn,
		sql:  "SELECT id FROM w WHERE id IN (" + sumPageBody + ")|3,1,1",
		code: "0AF00", message: "Cascades planner could not plan query",
	},
	{
		name: "refused_in_named", context: aggRefusedIn,
		sql:  "SELECT id FROM w WHERE id IN (" + maxPageBody + ")|lim=1,off=1",
		code: "0AF00", message: "Cascades planner could not plan query",
	},
}

func TestSelectAggregatePagedContexts(t *testing.T) {
	t.Parallel()
	for _, tc := range pagedAggregateCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			plan, err := planPagedAggregate(t, tc.sql)
			if code, message := outcomeOf(err); code != tc.code || message != tc.message {
				t.Fatalf("%s: got %s %q, want %s %q", tc.sql, code, message, tc.code, tc.message)
			}
			if err != nil {
				return
			}
			if got := whereShape(plan.PhysicalPlan); got != tc.shape {
				t.Errorf("physical plan = %q, want %q", got, tc.shape)
			}
			if !maps.Equal(plan.Constants, tc.pool) {
				t.Errorf("constant pool = %v, want %v", plan.Constants, tc.pool)
			}
			if tc.inner == "" {
				if len(plan.ScalarSubqueries) != 0 {
					t.Fatalf("got %d unexpected scalar subplans", len(plan.ScalarSubqueries))
				}
				return
			}
			if len(plan.ScalarSubqueries) != 1 {
				t.Fatalf("got %d scalar subplans, want one", len(plan.ScalarSubqueries))
			}
			if got := whereShape(plan.ScalarSubqueries[0].Plan); got != tc.inner {
				t.Errorf("physical scalar subplan = %q, want %q", got, tc.inner)
			}
		})
	}
}
