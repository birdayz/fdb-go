package planner

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// generatedAlias matches the correlation names a process-global counter mints
// (q$464), which EXPLAIN may print; the plan is compared without them.
var generatedAlias = regexp.MustCompile(`\$\d+`)

// TestPlanChoiceDoesNotDependOnPlanningHistory plans each statement after
// advancing the process-global correlation counter by 1..64, as earlier
// planning in a long-running process would, and requires one plan. The
// statements have equal-cost alternatives below an in-memory or
// streaming-aggregate sort whose key names a generated correlation; the final
// tie-break hashed that key's display text, so the join order alternated with
// the counter (NLJ(W, K) against NLJ(K, W) for the first statement).
func TestPlanChoiceDoesNotDependOnPlanningHistory(t *testing.T) {
	t.Parallel()
	const schema = `
CREATE TABLE w (id BIGINT, f BIGINT, g BIGINT, s STRING, PRIMARY KEY (id))
CREATE TABLE h (id BIGINT, f BIGINT, g BIGINT, PRIMARY KEY (id))
CREATE TABLE k (kid BIGINT, kf BIGINT, kg BIGINT, PRIMARY KEY (kid))
CREATE TABLE x (id BIGINT, v BIGINT, PRIMARY KEY (id))
CREATE TABLE y (id BIGINT, v BIGINT, PRIMARY KEY (id))`
	for _, q := range []string{
		"SELECT * FROM (SELECT SUM(f) FROM w, k WHERE f > 1 GROUP BY w.f ORDER BY 1) AS q",
		"SELECT w.f, COUNT(*) FROM w JOIN h ON w.id = h.id GROUP BY w.f",
		"SELECT x.id, COUNT(*) FROM x JOIN y ON x.id + 1 = y.id * 2 GROUP BY x.id",
		"SELECT w.f + 1, COUNT(*) FROM w, h GROUP BY w.f + 1",
	} {
		seen := map[string][]int{}
		for offset := 1; offset <= 64; offset++ {
			for range offset {
				values.UniqueCorrelationIdentifier()
			}
			plan, err := PlanPhysicalForTest(q, schema, nil)
			if err != nil {
				t.Fatalf("%s: plan: %v", q, err)
			}
			key := generatedAlias.ReplaceAllString(plan.Explain(), "$$N")
			seen[key] = append(seen[key], offset)
		}
		if len(seen) != 1 {
			var shapes []string
			for p, offsets := range seen {
				shapes = append(shapes, fmt.Sprintf("%s  (%d offsets, first %v)", p, len(offsets), offsets[:min(len(offsets), 6)]))
			}
			sort.Strings(shapes)
			t.Errorf("%s: %d plans depending on planning history:\n  %s", q, len(seen), strings.Join(shapes, "\n  "))
		}
	}
}
