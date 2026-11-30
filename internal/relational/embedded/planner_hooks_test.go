package embedded

import (
	"testing"

	"google.golang.org/protobuf/proto"

	"fdb.dev/internal/relational/planner"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// The planner reads the connection through its hooks at the moment it needs
// each value, so a later change of the connection is what the planner sees.
func TestPlannerHooksReadConnectionStateAtCallTime(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	h := c.plannerHooks()
	if h != c.plannerHooks() {
		t.Fatal("plannerHooks built a second Hooks for one connection")
	}

	c.SetOptions(api.NewOptionsBuilder().Set(api.OptMaxRows, 3).Build())
	if got := api.OptInt64(h.Options(), api.OptMaxRows, -1); got != 3 {
		t.Fatalf("Options().MaxRows = %d, want the connection's 3", got)
	}
	if h.ReadOnly() || h.OfflineAllIndexesReadable() || h.SlowQueryThresholdMicros() != 0 {
		t.Fatal("a fresh connection reported read-only, offline or a slow-query threshold")
	}
	c.readOnly, c.offlineAllIndexesReadable, c.slowQueryThresholdMicros = true, true, 7
	if !h.ReadOnly() || !h.OfflineAllIndexesReadable() || h.SlowQueryThresholdMicros() != 7 {
		t.Fatalf("state = %v/%v/%v, want the connection's values", h.ReadOnly(), h.OfflineAllIndexesReadable(), h.SlowQueryThresholdMicros())
	}
	if h.PlanLogger() != nil {
		t.Fatal("a connection without a logger reported one")
	}
	c.planLogger = nopPlanLogger{}
	if h.PlanLogger() == nil {
		t.Fatal("the logger installed after the hooks were built is not visible")
	}
}

// The explicit transaction is read when the planner asks, not when the hooks
// are built: a transaction opened or closed later changes both answers.
func TestPlannerHooksTrackTheActiveTransaction(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	h := c.plannerHooks()
	if h.InTransaction() {
		t.Fatal("InTransaction() without a transaction")
	}
	if component, ok := h.PlanCacheComponent(); component != "" || !ok {
		t.Fatalf("PlanCacheComponent() without a transaction = %q, %v, want empty and cacheable", component, ok)
	}

	sqlFunction := func(definition string) *metadatapb.PUserDefinedFunction {
		return &metadatapb.PUserDefinedFunction{SpecificFunction: &metadatapb.PUserDefinedFunction_SqlFunction{
			SqlFunction: &metadatapb.PRawSqlFunction{Definition: proto.String(definition)},
		}}
	}
	c.activeTx = &embeddedTx{conn: c, tempFunctions: []*metadatapb.PUserDefinedFunction{sqlFunction("SELECT 1")}}
	if !h.InTransaction() {
		t.Fatal("InTransaction() does not see a transaction opened after the hooks were built")
	}
	want, wantOK := planner.PlanCacheComponent(c.activeTx.tempFunctions)
	if got, ok := h.PlanCacheComponent(); want == "" || !wantOK || got != want || !ok {
		t.Fatalf("PlanCacheComponent() = %q, %v, want the transaction's functions %q, true", got, ok, want)
	}
	c.activeTx.tempFunctions = append(c.activeTx.tempFunctions, sqlFunction("SELECT ?"))
	if got, ok := h.PlanCacheComponent(); got != "" || ok {
		t.Fatalf("PlanCacheComponent() = %q, %v after a function holding a parameter marker, want uncacheable", got, ok)
	}

	c.activeTx = nil
	if h.InTransaction() {
		t.Fatal("InTransaction() still true after the transaction ended")
	}
	if component, ok := h.PlanCacheComponent(); component != "" || !ok {
		t.Fatalf("PlanCacheComponent() after the transaction = %q, %v, want empty and cacheable", component, ok)
	}
}

// The connection's parse cache is the one the planner fills, so the hook hands
// out the connection's own cache every time.
func TestPlannerHooksParseCacheIsTheConnectionsOwn(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	h := c.plannerHooks()
	first := h.ParseCache()
	if first != &c.parses {
		t.Fatalf("ParseCache() = %p, want the connection's %p", first, &c.parses)
	}
	if later := h.ParseCache(); later != first {
		t.Fatal("ParseCache() returned a fresh cache on a later call")
	}
}

// The plan cache is made on first use and kept on the connection; one that a
// driver installed is used as is.
func TestPlannerHooksPlanCacheIsCreatedOnceAndStored(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	h := c.plannerHooks()
	if c.planCache != nil {
		t.Fatal("building the hooks made a plan cache")
	}
	first := h.PlanCache()
	if first == nil || c.planCache != first {
		t.Fatalf("PlanCache() = %v, connection holds %v, want one stored cache", first, c.planCache)
	}
	if h.PlanCache() != first {
		t.Fatal("PlanCache() made a second cache")
	}

	installed := planner.NewPlanCache(4)
	d := &EmbeddedConnection{planCache: installed}
	if got := d.plannerHooks().PlanCache(); got != installed {
		t.Fatalf("PlanCache() = %v, want the installed %v", got, installed)
	}
}
