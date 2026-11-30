package planner

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// planWithOptions plans one SELECT through the SAME construction site the
// production SELECT path uses (newCascadesPlanner over the connection's
// resolved plannerOptions), returning the winning physical plan and the task
// count. It exists so the option plumbing can be exercised without a live
// store: everything from plannerOptionsFrom onward is the production code.
func planWithOptions(t testing.TB, sql, schemaDDL string, opts *api.Options) (plans.RecordQueryPlan, int, error) {
	t.Helper()
	return planWithOptionsDeadline(t, 0, sql, schemaDDL, opts)
}

// planWithOptionsDeadline arms a positive planTimeout only once setup is done,
// so the deadline bounds the planner and nothing else.
func planWithOptionsDeadline(t testing.TB, planTimeout time.Duration, sql, schemaDDL string, opts *api.Options) (plans.RecordQueryPlan, int, error) {
	t.Helper()
	tmpl, err := buildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		t.Fatalf("schema DDL: %v", err)
	}
	md := tmpl.Underlying()

	root, err := parser.Parse(sql)
	if err != nil {
		t.Fatalf("parse SQL: %v", err)
	}
	q := root.Statements().AllStatement()[0].SelectStatement().Query()
	logicalOp, buildErr := NewPlanVisitor(md).VisitQuery(q)
	if buildErr != nil {
		t.Fatalf("build logical: %v", buildErr)
	}
	if err := resolveQualifiedTableNames(logicalOp, "s"); err != nil {
		t.Fatalf("resolve table names: %v", err)
	}
	ref, _, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		t.Fatalf("translate: %v", translateErr)
	}

	planner := newCascadesPlanner(md, plannerOptionsFrom(opts), cascades.BatchAExpressionRules(), nil)
	ctx := context.Background()
	if planTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, planTimeout)
		defer cancel()
	}
	best, tasks, planErr := planner.PlanWithContext(ctx, ref)
	if planErr != nil {
		return nil, tasks, planErr
	}
	ph, ok := best.(interface {
		GetRecordQueryPlan() plans.RecordQueryPlan
	})
	if !ok {
		t.Fatalf("winner is not a physical plan: %T", best)
	}
	return ph.GetRecordQueryPlan(), tasks, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func explainWithOptions(t *testing.T, sql, schemaDDL string, opts *api.Options) string {
	t.Helper()
	plan, _, err := planWithOptions(t, sql, schemaDDL, opts)
	if err != nil {
		t.Fatalf("planning %q: %v", sql, err)
	}
	return plan.Explain()
}

// explainWithResult is the plan's explain followed by its root result value, in
// the stable correlation namespace plan explains use. A block's columns are the
// root's own result when the block folds into a join or flat-map, so a test
// pinning which slot a column reads must look there.
func explainWithResult(t *testing.T, sql, schemaDDL string) string {
	t.Helper()
	plan, _, err := planWithOptions(t, sql, schemaDDL, nil)
	if err != nil {
		t.Fatalf("planning %q: %v", sql, err)
	}
	return plan.Explain() + " => " + values.ExplainPlanValues([]values.Value{plan.GetResultValue()})[0]
}

// indexedTableDDL gives the planner a real access-path choice: without index
// matching, `WHERE a = ?` can only be a full scan plus a residual filter.
const indexedTableDDL = `CREATE TABLE T (id BIGINT, a BIGINT, b BIGINT, c STRING, PRIMARY KEY (id))
CREATE INDEX idx_a ON T(a)
CREATE INDEX idx_ab ON T(a, b)`

// starJoinDDL is the SQL spelling of the all-live star the Cascades-level
// budget gate uses (TestOrdinalStarRightDeepBudget): a hub joined to n
// identical spokes, every spoke projected so none can be pruned.
const starJoinDDL = `CREATE TABLE H (id BIGINT, v BIGINT, PRIMARY KEY (id))
CREATE TABLE S1 (id BIGINT, hid BIGINT, PRIMARY KEY (id))
CREATE TABLE S2 (id BIGINT, hid BIGINT, PRIMARY KEY (id))
CREATE TABLE S3 (id BIGINT, hid BIGINT, PRIMARY KEY (id))
CREATE TABLE S4 (id BIGINT, hid BIGINT, PRIMARY KEY (id))
CREATE TABLE S5 (id BIGINT, hid BIGINT, PRIMARY KEY (id))
CREATE TABLE S6 (id BIGINT, hid BIGINT, PRIMARY KEY (id))`

// sixSpokeStarSQL is the hub+6 all-live star, whose bushy search is far wider
// than its right-deep one.
const sixSpokeStarSQL = "SELECT H.id, S1.id, S2.id, S3.id, S4.id, S5.id, S6.id " +
	"FROM H, S1, S2, S3, S4, S5, S6 " +
	"WHERE H.id = S1.hid AND H.id = S2.hid AND H.id = S3.hid AND H.id = S4.hid AND H.id = S5.hid AND H.id = S6.hid"

// TestPlannerOptions_PlanRightDeep: under one task budget the bushy hub+6 star
// exhausts it and the PLAN_RIGHT_DEEP search converges.
func TestPlannerOptions_PlanRightDeep(t *testing.T) {
	t.Parallel()

	const budget = 20_000
	withBudget := func(rightDeep *bool) *api.Options {
		b := api.NewOptionsBuilder().Set(api.OptMaxTotalTaskCount, budget)
		if rightDeep != nil {
			b.Set(api.OptPlanRightDeep, *rightDeep)
		}
		return b.Build()
	}
	_, tasks, err := planWithOptions(t, sixSpokeStarSQL, starJoinDDL, withBudget(nil))
	if !errors.Is(err, cascades.ErrPlannerCapHit) {
		t.Fatalf("hub+6 bushy star: err=%v (tasks=%d), want the %d-task budget hit", err, tasks, budget)
	}

	on, off := true, false
	rightDeep := withBudget(&on)
	plan, rdTasks, rdErr := planWithOptions(t, sixSpokeStarSQL, starJoinDDL, rightDeep)
	if rdErr != nil {
		t.Fatalf("hub+6 star with PLAN_RIGHT_DEEP: %v (tasks=%d) — the option is not reaching "+
			"PartitionSelectRule", rdErr, rdTasks)
	}
	if plan == nil {
		t.Fatal("PLAN_RIGHT_DEEP converged but produced no plan")
	}

	tables := make(map[string]bool)
	var visit func(plans.RecordQueryPlan)
	visit = func(node plans.RecordQueryPlan) {
		if leaf, ok := node.(interface{ GetRecordTypes() []string }); ok && len(node.GetChildren()) == 0 {
			for _, name := range leaf.GetRecordTypes() {
				tables[name] = true
			}
		}
		for _, child := range node.GetChildren() {
			visit(child)
		}
	}
	visit(plan)
	for _, name := range []string{"H", "S1", "S2", "S3", "S4", "S5", "S6"} {
		if !tables[name] {
			t.Fatalf("all-live star lost table %s: %s", name, plan.Explain())
		}
	}
	// Keep both growth and collapse alarms over the hub+6 all-live population.
	// 9308→7071: a re-exploration re-queues only the rules whose declared
	// constraint changed (Java's dependency gate, RFC-257 WS-F D2); the table
	// check above confirms the star is still all-live.
	const rightDeepObservedTasks = 7071
	rdTol := rightDeepObservedTasks / 50 // +/-2%, matching the Cascades-level star sentinel
	if rdTasks < rightDeepObservedTasks-rdTol || rdTasks > rightDeepObservedTasks+rdTol {
		t.Errorf("PLAN_RIGHT_DEEP tasks=%d, want %d +/-2%% ([%d,%d]) over the hub+6 all-live star. "+
			"Above the band: consumption is climbing toward the %d ceiling (%.0f%% used at the "+
			"baseline, %.0f%% now) — re-measure and decide the tier, do not widen this. Below it: "+
			"re-baseline if the search genuinely shrank, but first check the star is still all-live.",
			rdTasks, rightDeepObservedTasks, rightDeepObservedTasks-rdTol, rightDeepObservedTasks+rdTol,
			budget,
			100*float64(rightDeepObservedTasks)/float64(budget),
			100*float64(rdTasks)/float64(budget))
	}
	t.Logf("hub+6 star: bushy CAPS; PLAN_RIGHT_DEEP converges in %d tasks (%.0f%% of the %d ceiling)",
		rdTasks, 100*float64(rdTasks)/float64(budget), budget)

	// Explicit false must behave exactly like unset — the default is
	// Java-identical and setting it must not be a way to change it.
	if _, _, offErr := planWithOptions(t, sixSpokeStarSQL, starJoinDDL, withBudget(&off)); !errors.Is(offErr, cascades.ErrPlannerCapHit) {
		t.Fatalf("PLAN_RIGHT_DEEP=false: err=%v, want the same cap the unset default hits", offErr)
	}
}

// TestPlannerOptions_DisabledPlannerRules pins DISABLED_PLANNER_RULES against
// a NAMED rule, with a plan-shape difference rather than a "did not crash".
// Disabling MatchLeafRule removes index-candidate matching, so the only plan
// left for an indexed equality is a full scan with a residual filter — the
// access path changes while the answer does not.
//
// The rule is named the way Java names it (`getClass().getSimpleName()`), so
// the same option value is portable between the engines.
func TestPlannerOptions_DisabledPlannerRules(t *testing.T) {
	t.Parallel()
	const sql = "SELECT id, c FROM T WHERE a = 1"

	base := explainWithOptions(t, sql, indexedTableDDL, nil)
	// A bare IndexScan IS a fetching scan since RFC-220 (Java semantics), and
	// MergeFetchIntoCoveringIndexRule collapses Fetch(Covering(Index)) into it.
	// The fixture still starts from an INDEX plan, which is all the contrast needs.
	const wantBase = "Map(IndexScan(IDX_A, [=]), {ID: _current.ID#0, C: _current.C#3})"
	if base != wantBase {
		t.Fatalf("default plan = %q, want %q — the fixture must start from an INDEX plan for "+
			"the disabled-rule contrast to mean anything", base, wantBase)
	}

	disabled := api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{"MatchLeafRule"}).Build()
	got := explainWithOptions(t, sql, indexedTableDDL, disabled)
	const wantDisabled = "Map(PredicatesFilter(Scan(T), [1 preds]), {ID: _current.ID#0, C: _current.C#3})"
	if got != wantDisabled {
		t.Fatalf("with MatchLeafRule disabled, plan = %q, want %q — the option is accepted and "+
			"ignored if the plan is unchanged", got, wantDisabled)
	}

	// A name that matches no rule is inert, not an error: Java's
	// setDisabledTransformationRuleNames copies the strings verbatim and never
	// resolves them, so rejecting here would fail queries Java accepts.
	unknown := api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{"NoSuchRule"}).Build()
	if got := explainWithOptions(t, sql, indexedTableDDL, unknown); got != base {
		t.Fatalf("an unknown rule name changed the plan: %q", got)
	}

	// The Go %T spelling must NOT work: accepting it would mean two spellings
	// for one concept, and the package-qualified one has no Java counterpart.
	goSpelling := api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{"*cascades.MatchLeafRule"}).Build()
	if got := explainWithOptions(t, sql, indexedTableDDL, goSpelling); got != base {
		t.Fatalf("the Go %%T spelling disabled a rule (%q) — rule names are Java simple class "+
			"names in both engines", got)
	}
}

// TestPlannerOptions_DisablePlannerRewriting pins DISABLE_PLANNER_REWRITING
// two ways: the rule SET it turns off is exactly Java's
// RewritingRuleSet.OPTIONAL_RULES, and turning it off visibly changes a plan.
//
// The visible case is a LEFT OUTER join. RewriteOuterJoinRule canonicalizes it
// into a correlated null-supplying form the data-access path can drive off an
// index; with rewriting disabled the planner is left with a plain nested-loop
// outer join over two full scans. Same rows, different plan — which is the
// point: this option is a planning stop-gap, not a semantic switch.
func TestPlannerOptions_DisablePlannerRewriting(t *testing.T) {
	t.Parallel()

	t.Run("disables_exactly_javas_optional_rewriting_rules", func(t *testing.T) {
		t.Parallel()

		// A LITERAL transcription of Java's RewritingRuleSet.OPTIONAL_RULES, not
		// a re-derivation from the Go function under test. OPTIONAL_RULES is
		// ALL_EXPRESSION_RULES minus FinalizeExpressionsRule, where
		// ALL_EXPRESSION_RULES = PREORDER{} + EXPLORATION{
		// QueryPredicateSimplificationRule, PredicatePushDownRule,
		// DecorrelateValuesRule, RewriteOuterJoinRule} + IMPLEMENTATION{
		// SelectMergeRule, FinalizeExpressionsRule} (RewritingRuleSet.java).
		//
		// Comparing against cascades.OptionalRewritingRuleNames() would be
		// circular — that function is derived from Go's RewritingRules(), which
		// is exactly where a future Go-only rewriting rule would land, so the
		// comparison would keep passing while the two engines drifted apart.
		// With the literal here, adding a rule to Go's REWRITING set reds this
		// test and forces a deliberate decision about whether Java disables it
		// too.
		want := []string{
			"DecorrelateValuesRule",
			"PredicatePushDownRule",
			"QueryPredicateSimplificationRule",
			"RewriteOuterJoinRule",
			"SelectMergeRule",
		}

		po := plannerOptionsFrom(api.NewOptionsBuilder().
			Set(api.OptDisablePlannerRewriting, true).Build())
		got := make([]string, 0, len(po.disabledRules))
		for n := range po.disabledRules {
			got = append(got, n)
		}
		sort.Strings(got)
		if !equalStrings(got, want) {
			t.Fatalf("DISABLE_PLANNER_REWRITING disabled %v, want Java's OPTIONAL_RULES %v", got, want)
		}

		// The helper the production path uses must agree with that literal too,
		// so a Go-side rule-set change cannot slip past by only touching the
		// helper.
		derived := append([]string(nil), cascades.OptionalRewritingRuleNames()...)
		sort.Strings(derived)
		if !equalStrings(derived, want) {
			t.Fatalf("cascades.OptionalRewritingRuleNames() = %v, want Java's OPTIONAL_RULES %v — "+
				"a rule was added to Go's REWRITING set; confirm against Java's RewritingRuleSet "+
				"before widening the literal", derived, want)
		}

		// FinalizeExpressionsRule stays ON — it is what stamps an expression
		// FINAL, and Java's OPTIONAL_RULES excludes it for that reason.
		if _, off := po.disabledRules["FinalizeExpressionsRule"]; off {
			t.Fatal("FinalizeExpressionsRule must never be disabled; planning cannot proceed without it")
		}
	})

	t.Run("changes_the_plan", func(t *testing.T) {
		t.Parallel()
		const sql = "SELECT T.id FROM T LEFT JOIN T AS U ON T.a = U.a"

		base := explainWithOptions(t, sql, indexedTableDDL, nil)
		// See the note above: the inner index scan fetches its own records now.
		//
		// IDX_A, not IDX_AB: the ON predicate binds `a` and nothing else, so the
		// single-column index leaves NO unmatched index field while IDX_AB leaves
		// one — which is the cost model's own unmatchedFieldCount rung, decided in
		// IDX_A's favour. IDX_AB used to win only because the IDX_A candidate was
		// refused at memo admission for carrying a differently-NAMED row, a
		// rejection that went away when record names left exact-type identity.
		// The fixture's point is the SHAPE (a rewritten outer join: FlatMap over a
		// DefaultOnEmpty index probe), which is unchanged. The preserved leg is
		// a full IDX_A scan: its match climbs to the candidate's MatchableSort
		// as Java's does (SelectExpression.adjustMatch), and Java's own plan
		// for this shape is ISCAN(..) | FLATMAP (WS-F w6_left_join_indexed).
		const wantBase = "FlatMap(outer=IndexScan(IDX_A, [*]), inner=DefaultOnEmpty(IndexScan(IDX_A, [=])))"
		if base != wantBase {
			t.Fatalf("default plan = %q, want %q — the fixture must start from the REWRITTEN "+
				"outer join for the contrast to mean anything", base, wantBase)
		}

		off := api.NewOptionsBuilder().Set(api.OptDisablePlannerRewriting, true).Build()
		got := explainWithOptions(t, sql, indexedTableDDL, off)
		const wantOff = "NestedLoopJoin(LEFT OUTER, [1 preds], IndexScan(IDX_A, [*]), IndexScan(IDX_A, [*]))"
		if got != wantOff {
			t.Fatalf("with rewriting disabled, plan = %q, want %q — the option is accepted and "+
				"ignored if the plan is unchanged", got, wantOff)
		}
	})

	t.Run("unions_with_explicitly_disabled_rules", func(t *testing.T) {
		t.Parallel()
		// Java feeds both DISABLED_PLANNER_RULES and disableRewritingRules()
		// into ONE disabledTransformationRules set; neither must clobber the
		// other.
		po := plannerOptionsFrom(api.NewOptionsBuilder().
			Set(api.OptDisablePlannerRewriting, true).
			Set(api.OptDisabledPlannerRules, []string{"MatchLeafRule"}).Build())
		if _, off := po.disabledRules["MatchLeafRule"]; !off {
			t.Fatal("an explicitly disabled rule was lost when DISABLE_PLANNER_REWRITING was also set")
		}
		for _, n := range cascades.OptionalRewritingRuleNames() {
			if _, off := po.disabledRules[n]; !off {
				t.Fatalf("rewriting rule %s was lost when DISABLED_PLANNER_RULES was also set", n)
			}
		}
	})
}

// TestPlannerOptions_Defaults pins that the no-options path is byte-identical
// to the Java defaults. A default that drifted would change every plan in the
// engine, so it gets its own assertion rather than riding on the tests above.
func TestPlannerOptions_Defaults(t *testing.T) {
	t.Parallel()

	for name, po := range map[string]plannerOptions{
		"nil":         plannerOptionsFrom(nil),
		"no options":  plannerOptionsFrom(api.NoOptions()),
		"empty build": plannerOptionsFrom(api.NewOptionsBuilder().Build()),
	} {
		if len(po.disabledRules) != 0 {
			t.Errorf("%s: disabled rules = %v, want none", name, po.disabledRules)
		}
		want := cascades.DefaultPlannerConfiguration()
		want.IndexScanPreference = cascades.PreferIndex // Java's SQL configuration
		want.AttemptFailedInJoinAsUnionMaxSize = 24     // PlannerConfiguration.java:161
		if !reflect.DeepEqual(po.config, want) {
			t.Errorf("%s: config = %+v, want %+v", name, po.config, want)
		}
		if po.config.ShouldJoinRightDeep {
			t.Errorf("%s: right-deep must default OFF (Java's JOIN_RIGHT_DEEP_MASK is unset)", name)
		}
		if !po.config.ShouldDeferCrossProducts {
			t.Errorf("%s: cross-product deferral must default ON (Java inverts DONT_DEFER_CROSS_PRODUCTS_MASK)", name)
		}
		if part := po.cacheKeyPart(); part != "" {
			t.Errorf("%s: default cache key part = %q, want empty so the default key is unchanged", name, part)
		}
	}
}

// TestPlanCacheScope_DefaultKeyUnchanged pins the claim that keying the plan
// cache by planner options changed NOTHING OBSERVABLE for a caller who sets
// none: the default scope must still be a function of (schema, version) alone,
// must still separate distinct (schema, version) pairs, and must still differ
// from a scope with options set.
//
// The assertion is deliberately NOT on a literal byte form. The scope is an
// in-memory cache key with no persisted or wire representation, and pinning its
// exact bytes here once blocked the encoding from being made injective over
// arbitrary component bytes — which is a correctness property, where the byte
// form is only a convention. What must not regress is over-partitioning (a
// default caller keying differently on each call, i.e. never hitting the cache)
// and under-partitioning (two different (schema, version) pairs sharing a key).
func TestPlanCacheScope_DefaultKeyUnchanged(t *testing.T) {
	t.Parallel()

	defaults := []struct {
		schema  string
		version int
	}{
		{"S", 0},
		{"SCHEMA_A", 17},
		{"", 0},
		// The pre-change rendering of ("S", 0) spelled out as a SCHEMA: the
		// default scope of this pair must not collide with the default scope of
		// ("S", 0) itself.
		{"S" + planCacheScopeDelim + "0", 0},
	}
	seen := map[string]string{}
	for _, tc := range defaults {
		got := planCacheScope("", tc.schema, tc.version, plannerOptionsFrom(nil).cacheKeyPart())
		// Stable: a default caller must key identically on every call, or the
		// cache would miss 100% of the time without any test going red.
		if again := planCacheScope("", tc.schema, tc.version, plannerOptionsFrom(nil).cacheKeyPart()); again != got {
			t.Errorf("default scope for (%q, %d) is unstable: %q then %q", tc.schema, tc.version, got, again)
		}
		// Distinct: no two (schema, version) pairs may share a default scope.
		if prev, dup := seen[got]; dup {
			t.Errorf("default scopes for %q and (%q, %d) both render %q — distinct schemas or "+
				"metadata versions must not share a plan-cache entry", prev, tc.schema, tc.version, got)
		}
		seen[got] = fmt.Sprintf("(%q, %d)", tc.schema, tc.version)
	}

	// And a scope WITH options must differ from the default one, or the
	// identity above would be bought by dropping the component entirely.
	rightDeep := plannerOptionsFrom(api.NewOptionsBuilder().Set(api.OptPlanRightDeep, true).Build())
	withOpts := planCacheScope("", "S", 0, rightDeep.cacheKeyPart())
	if withOpts == planCacheScope("", "S", 0, plannerOptionsFrom(nil).cacheKeyPart()) {
		t.Fatalf("a scope with PLAN_RIGHT_DEEP set (%q) collides with the default scope", withOpts)
	}
}

// TestPlanCacheScope_InjectiveWithOptions pins that adding a USER-CONTROLLED
// component to the plan-cache scope did not cost it injectivity.
//
// DISABLED_PLANNER_RULES is the first scope component whose content a caller
// chooses freely, and under the old delimiter-joined scope a delimiter byte
// inside a rule name was indistinguishable from a component boundary. This is
// the exact collision pair that resulted — two DIFFERENT (schema, options)
// inputs rendering one scope, which is a plan-cache collision.
//
// The property is now carried by planCacheScope's length-prefixed encoding,
// which holds for arbitrary component bytes (see
// TestPlanCacheScope_ArbitraryBytesInjective); this test keeps the option-path
// pair pinned end to end. The assertions below on optStringSet's drop are about
// the drop itself, which survives only because a rule name is matched against a
// Go simple type name and so a delimiter-bearing name could never have disabled
// anything — NOT because injectivity depends on it.
func TestPlanCacheScope_InjectiveWithOptions(t *testing.T) {
	t.Parallel()

	poisoned := plannerOptionsFrom(api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{planCacheScopeDelim + "0"}).Build())
	// Left side: schema "S", version 0, a rule name carrying the delimiter.
	left := planCacheScope("", "S", 0, poisoned.cacheKeyPart())
	// Right side: a schema that spells out the left side's own rendering, with
	// no options at all.
	right := planCacheScope("", "S"+planCacheScopeDelim+"0"+planCacheScopeDelim+",", 0,
		plannerOptionsFrom(nil).cacheKeyPart())

	if left == right {
		t.Fatalf("plan-cache scope is not injective: a delimiter-bearing rule name and a "+
			"delimiter-bearing schema render the same scope %q — two different queries would "+
			"share one cache entry", left)
	}

	// The mechanism, asserted directly so the property above cannot be
	// satisfied by accident: the poisoned name is dropped, leaving the
	// all-defaults scope.
	if _, kept := poisoned.disabledRules[planCacheScopeDelim+"0"]; kept {
		t.Fatal("a rule name containing the scope delimiter was kept; it can never match a rule " +
			"and it breaks scope injectivity")
	}
	if got := planCacheScope("", "S", 0, poisoned.cacheKeyPart()); got != planCacheScope("", "S", 0, "") {
		t.Fatalf("scope with only a dropped rule name = %q, want the all-defaults scope %q",
			got, planCacheScope("", "S", 0, ""))
	}

	// A legitimate rule name alongside a poisoned one must survive — the drop
	// must be surgical, not "reject the whole option".
	mixed := plannerOptionsFrom(api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{planCacheScopeDelim + "x", "MatchLeafRule"}).Build())
	if _, kept := mixed.disabledRules["MatchLeafRule"]; !kept {
		t.Fatal("a valid rule name was dropped alongside a delimiter-bearing one")
	}
	if len(mixed.disabledRules) != 1 {
		t.Fatalf("disabled set = %v, want only MatchLeafRule", mixed.disabledRules)
	}
}

// TestPlannerOptions_CacheKeyPart pins that the plan-cache key separates plans
// built under different planner options. Without this, changing an option on a
// connection would keep serving the plan built under the previous options — a
// wrong-plan bug, which is why Java's QueryCacheKey carries the whole
// PlannerConfiguration.
func TestPlannerOptions_CacheKeyPart(t *testing.T) {
	t.Parallel()

	part := func(b *api.OptionsBuilder) string {
		return plannerOptionsFrom(b.Build()).cacheKeyPart()
	}
	base := part(api.NewOptionsBuilder())
	rightDeep := part(api.NewOptionsBuilder().Set(api.OptPlanRightDeep, true))
	oneRule := part(api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, []string{"MatchLeafRule"}))
	noRewrite := part(api.NewOptionsBuilder().Set(api.OptDisablePlannerRewriting, true))
	both := part(api.NewOptionsBuilder().
		Set(api.OptPlanRightDeep, true).
		Set(api.OptDisabledPlannerRules, []string{"MatchLeafRule"}))
	// VECTOR_INDEX_ENGINE_PREFERENCE is part of Java's PlannerConfiguration
	// equality and hash (PlannerConfiguration.java:131,153), so each preference
	// keys its own plans; NO_PREFERENCE is the default's key.
	preferHNSW := part(api.NewOptionsBuilder().Set(api.OptVectorIndexEnginePreference, api.VectorIndexPreferHNSW))
	preferGuardiann := part(api.NewOptionsBuilder().Set(api.OptVectorIndexEnginePreference, api.VectorIndexPreferGuardiann))
	if noPreference := part(api.NewOptionsBuilder().Set(api.OptVectorIndexEnginePreference, api.VectorIndexNoPreference)); noPreference != base {
		t.Fatalf("NO_PREFERENCE keys %q, want the default's %q", noPreference, base)
	}

	seen := map[string]string{}
	for label, got := range map[string]string{
		"default":          base,
		"right-deep":       rightDeep,
		"one rule":         oneRule,
		"no rewrite":       noRewrite,
		"both":             both,
		"prefer hnsw":      preferHNSW,
		"prefer guardiann": preferGuardiann,
	} {
		if prev, dup := seen[got]; dup {
			t.Fatalf("%q and %q share cache key part %q — one would serve the other's plan", label, prev, got)
		}
		seen[got] = label
	}

	// Stable across orderings: a set rendered from a Go map must not make the
	// same options miss the cache on the next statement.
	a := part(api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, []string{"MatchLeafRule", "SelectMergeRule"}))
	b := part(api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, []string{"SelectMergeRule", "MatchLeafRule"}))
	if a != b {
		t.Fatalf("cache key part is order-dependent: %q vs %q", a, b)
	}
}

// TestPlannerOptions_CacheKeyPart_Injective pins that cacheKeyPart cannot
// collide two DIFFERENT disabled-rule sets into the same string. Before the
// rendering was length-prefixed, names were joined with a bare comma, so two
// real rule names given as separate entries and one inert (unrecognized, and
// therefore never rejected — see optStringSet) name that merely CONTAINS a
// comma rendered identically: {"PredicatePushDownRule", "SelectMergeRule"}
// and {"PredicatePushDownRule,SelectMergeRule"} both produced
// ",PredicatePushDownRule,SelectMergeRule". A caller who set the latter would
// then get served a plan built with BOTH real rules disabled — a wrong-plan
// bug from the plan cache, not merely a missed optimization.
func TestPlannerOptions_CacheKeyPart_Injective(t *testing.T) {
	t.Parallel()

	twoRules := plannerOptionsFrom(api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{"PredicatePushDownRule", "SelectMergeRule"}).Build()).
		cacheKeyPart()
	oneCommaJoinedName := plannerOptionsFrom(api.NewOptionsBuilder().
		Set(api.OptDisabledPlannerRules, []string{"PredicatePushDownRule,SelectMergeRule"}).Build()).
		cacheKeyPart()

	if twoRules == oneCommaJoinedName {
		t.Fatalf("cache key part collides two different disabled-rule sets: "+
			"{PredicatePushDownRule, SelectMergeRule} and {PredicatePushDownRule,SelectMergeRule} "+
			"both render %q", twoRules)
	}
}

// TestPlannerOptions_CacheKeyPart_InjectiveTable pins injectivity as a
// PROPERTY of cacheKeyPart's rendering scheme, not as a fact about one
// character. TestPlannerOptions_CacheKeyPart_Injective above only exercises a
// comma — the character the historical bug happened to use — which is not
// enough to pin the length-prefix mechanism itself: a mutant that drops the
// length prefix but keeps a bare ':' delimiter (rendering "N:name" as just
// ":name") still fails that one test's comma case, because ':' still isn't a
// comma, but it reintroduces the exact same class of collision one character
// later. Each pair below sets are DIFFERENT (as sets) and MUST render
// DIFFERENT cache-key parts; a scheme that merely swaps delimiter character
// collides every pair here.
//
// The sets are built directly against the plannerOptions{disabledRules: ...}
// field rather than through plannerOptionsFrom/optStringSet, because
// cacheKeyPart's own contract (see its doc comment) is injectivity over
// "disabledRules-as-a-set" — a property of the rendering function itself,
// independent of how the caller populated the set. Routing the empty-string
// case through optStringSet would only prove optStringSet drops blanks
// (already covered elsewhere), not that cacheKeyPart is safe if it didn't.
func TestPlannerOptions_CacheKeyPart_InjectiveTable(t *testing.T) {
	t.Parallel()

	set := func(names ...string) map[string]struct{} {
		out := make(map[string]struct{}, len(names))
		for _, n := range names {
			out[n] = struct{}{}
		}
		return out
	}
	part := func(names ...string) string {
		return plannerOptions{disabledRules: set(names...)}.cacheKeyPart()
	}

	for _, tc := range []struct {
		name string
		a, b []string
	}{
		// The historical bug: a bare comma join lets two real names and one
		// inert comma-joined name collide.
		{"comma", []string{"PredicatePushDownRule", "SelectMergeRule"}, []string{"PredicatePushDownRule,SelectMergeRule"}},
		// A bare ':' delimiter (what survives if the length prefix is
		// dropped but the delimiter kept) lets the same class of collision
		// happen one character later.
		{"colon", []string{"A", "B"}, []string{"A:B"}},
		// A name that is itself digits followed by ':' — adversarial against
		// a scheme that tries to recover the length prefix by scanning for
		// the first ':' instead of trusting a fixed-width count.
		{"digits-then-colon", []string{"3", "ab"}, []string{"3:ab"}},
		// A name shaped exactly like ITS OWN correct length prefix ("2:xy"
		// looks like the rendering of the single name "xy"): a
		// delimiter-based scheme cannot tell the two-name set {"2","xy"}
		// from the one-name set {"2:xy"}.
		{"looks-like-length-prefix", []string{"2", "xy"}, []string{"2:xy"}},
		// The empty string is a legal map key even though optStringSet never
		// produces one from user input (it trims and drops blanks) — the
		// rendering function must not rely on that upstream filtering to
		// stay injective. "" sorts first, so it lands adjacent to the
		// delimiter in the rendering.
		{"empty-name", []string{"", "A", "B"}, []string{":A:B"}},
	} {
		got, other := part(tc.a...), part(tc.b...)
		if got == other {
			t.Fatalf("%s: cache key part collides different disabled-rule sets %v and %v: both render %q",
				tc.name, tc.a, tc.b, got)
		}
	}
}

// TestReadableIndexesFrom_MintsAffirmativeOnlyFromASnapshot pins the tri-state
// at its producer. The affirmative all-readable form is a CLAIM — "I consulted
// the store and every index came back strictly READABLE" — and only the path
// that actually fetched a snapshot may make it. The degenerate early returns
// must mint UNKNOWN, because an affirmative manufactured from the absence of
// information is the same collapse the third state exists to prevent (RFC-210
// §5.1.1, corollary 1).
//
// Neither degenerate return changes a plan: UNKNOWN is equally permissive for
// scanning, which is exactly why nothing else in the suite can detect the
// difference and why this sentinel has to exist.
func TestReadableIndexesFrom_MintsAffirmativeOnlyFromASnapshot(t *testing.T) {
	t.Parallel()
	md := depsMetaData(t)

	for _, tc := range []struct {
		name   string
		md     *recordlayer.RecordMetaData
		states map[string]recordlayer.IndexState
		// want the three observable answers
		established bool
		restricted  bool
	}{
		{"nil metadata", nil, allReadable(md), false, false},
		{"nil snapshot — the offline convention", md, nil, false, false},
		{"empty snapshot", md, map[string]recordlayer.IndexState{}, false, false},
		{"fetched snapshot, all readable", md, allReadable(md), true, false},
	} {
		got := readableIndexesFrom(tc.md, tc.states)
		if got.IndexStatesEstablished() != tc.established {
			t.Errorf("%s: IndexStatesEstablished() = %v, want %v",
				tc.name, got.IndexStatesEstablished(), tc.established)
		}
		if got.IsRestricted() != tc.restricted {
			t.Errorf("%s: IsRestricted() = %v, want %v",
				tc.name, got.IsRestricted(), tc.restricted)
		}
		// Every state stays permissive for SCANNING — the demotion is of
		// evidence, never of permission. A degenerate path that started
		// refusing indexes would delete every index plan the offline harnesses
		// have.
		if !tc.restricted && !got.Allows("IDX_CUSTOMER") {
			t.Errorf("%s: refuses to let IDX_CUSTOMER back a scan", tc.name)
		}
	}

	// A real restriction still comes out restricted, and still establishes
	// state: it was derived from a snapshot.
	states := allReadable(md)
	states["IDX_STATUS"] = recordlayer.IndexStateWriteOnly
	restricted := readableIndexesFrom(md, states)
	if !restricted.IsRestricted() || !restricted.IndexStatesEstablished() {
		t.Fatalf("a snapshot with a WRITE_ONLY index yielded restricted=%v established=%v",
			restricted.IsRestricted(), restricted.IndexStatesEstablished())
	}
	if restricted.Allows("IDX_STATUS") {
		t.Fatal("a WRITE_ONLY index is still allowed to back a scan")
	}
}

// TestPlannerOptions_CacheKeyPart_SeparatesAllThreeIndexStateViews pins
// RFC-210 §5.1.1's third consequence. UNKNOWN and asserted-all-readable can now
// produce DIFFERENT PLANS for the same SQL — only the latter licenses a
// metadata-property proof — so a cache key that renders them identically would
// serve a proof-bearing plan to a run that established nothing, or the reverse.
// The restricted case already keyed; the affirmative one did not.
func TestPlannerOptions_CacheKeyPart_SeparatesAllThreeIndexStateViews(t *testing.T) {
	t.Parallel()

	part := func(v cascades.ReadableIndexes) string {
		po := plannerOptionsFrom(nil)
		po.config.ReadableIndexes = v
		return po.cacheKeyPart()
	}

	unknown := part(cascades.IndexStatesUnknown())
	allReadableKey := part(cascades.AllIndexesReadable())
	restricted := part(cascades.OnlyReadableIndexes(map[string]struct{}{"BY_EMAIL": {}}))
	restrictedEmpty := part(cascades.OnlyReadableIndexes(nil))

	seen := map[string]string{}
	for label, got := range map[string]string{
		"unknown":           unknown,
		"all-readable":      allReadableKey,
		"restricted{email}": restricted,
		"restricted{}":      restrictedEmpty,
	} {
		if prev, dup := seen[got]; dup {
			t.Fatalf("index-state views %q and %q share cache key part %q — one "+
				"planning run would be served the other's plan", label, prev, got)
		}
		seen[got] = label
	}

	// UNKNOWN specifically must render EMPTY: that is what keeps a caller who
	// consulted no store keying exactly as it did before any of this existed.
	if unknown != "" {
		t.Fatalf("the UNKNOWN index-state view renders %q, not the empty string; "+
			"every offline planning site's cache scope just moved", unknown)
	}
}

// The planner budgets a connection's options carry reach the planner options.
func TestPlannerOptions_BudgetsReachThePlanner(t *testing.T) {
	t.Parallel()
	for _, name := range []api.OptionName{api.OptMaxTotalTaskCount, api.OptMaxTaskQueueSize, api.OptMaxNumMatchesPerRuleCall} {
		po := plannerOptionsFrom(api.NoOptions().With(name, 5))
		if got := map[api.OptionName]int{
			api.OptMaxTotalTaskCount: po.maxTotalTaskCount, api.OptMaxTaskQueueSize: po.maxTaskQueueSize,
			api.OptMaxNumMatchesPerRuleCall: po.maxNumMatchesPerRuleCall,
		}[name]; got != 5 {
			t.Fatalf("%s reached the planner as %d, want 5", name, got)
		}
	}
}
