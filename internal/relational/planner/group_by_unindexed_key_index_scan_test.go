package planner

import (
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// TestGroupByUnindexedKeyPlansTheIndexScan plans GROUP BY on a column no index
// provides over a table with a non-covering index. Both alternatives (primary
// scan, index scan with fetch) sit under the same in-memory sort, and the
// configured PREFER_INDEX decides between them, as it does without a sort.
// Criterion #7 used to abstain beneath a sort, so the plan hash chose: Scan(W)
// for some counter values and IndexScan(W_F) for others.
func TestGroupByUnindexedKeyPlansTheIndexScan(t *testing.T) {
	t.Parallel()
	const schema = `
CREATE TABLE w (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id))
CREATE INDEX w_f ON w(f)`
	const q = "SELECT g, COUNT(*) FROM w GROUP BY g"

	forms := map[string]func() (plans.RecordQueryPlan, error){
		"literal": func() (plans.RecordQueryPlan, error) { return PlanPhysicalForTest(q, schema, nil) },
		"bound": func() (plans.RecordQueryPlan, error) {
			return PlanPhysicalForTestWithBoundLiterals(q, schema, nil, nil, nil)
		},
	}
	for name, plan := range forms {
		for offset := range 48 {
			for range offset {
				values.UniqueCorrelationIdentifier()
			}
			p, err := plan()
			if err != nil {
				t.Fatalf("%s offset %d: plan: %v", name, offset, err)
			}
			explain := p.Explain()
			if !strings.Contains(explain, "InMemorySort") {
				t.Fatalf("%s offset %d: no in-memory sort, the test no longer covers the sorted case: %s", name, offset, explain)
			}
			if !strings.Contains(explain, "IndexScan(W_F, [*])") || strings.Contains(explain, "Scan(W)") {
				t.Fatalf("%s offset %d: want the index scan under the sort, got %s", name, offset, explain)
			}
		}
	}
}
