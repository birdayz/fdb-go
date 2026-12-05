package cascades

import (
	"context"
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

func mustPlannerTestConstruct[T any](value T, err error) T {
	if err != nil {
		panic("construct planner test fixture: " + err.Error())
	}
	return value
}

func plannerTestRowType() values.Type {
	return values.NewRecordType("PlannerTestRow", false, []values.Field{
		{Name: "active", FieldType: values.NotNullBoolean, Ordinal: 0},
		{Name: "x", FieldType: values.NotNullBoolean, Ordinal: 1},
	})
}

func plannerTestScan(recordTypes ...string) *expressions.FullUnorderedScanExpression {
	return mustPlannerTestConstruct(expressions.NewFullUnorderedScanExpression(
		recordTypes, plannerTestRowType()))
}

func plannerTestField(q expressions.Quantifier, ordinal int) values.Value {
	flowedType := mustPlannerTestConstruct(q.GetFlowedObjectType())
	root := mustPlannerTestConstruct(values.NewQuantifiedObjectValue(q.GetAlias(), flowedType))
	return mustPlannerTestConstruct(values.ResolveFieldOrdinals(root, []int{ordinal}))
}

func plannerTestFullPlanner() *Planner {
	return NewPlanner(DefaultExpressionRules(), nil).
		WithPlanningExpressionRules(BatchAExpressionRules()).
		WithImplementationRules(DefaultImplementationRules())
}

func plannerTestDataAccessScan() *expressions.FullUnorderedScanExpression {
	return mustPlannerTestConstruct(expressions.NewFullUnorderedScanExpression(
		[]string{"T"}, dataAccessTestRow))
}

// plannerTestDataAccessPlan is an exact, executable composite plan, so the
// data-access adapter keeps wrapping it in scanPlanExpression. A bare primary
// scan intentionally bypasses that adapter and would not exercise this seam.
func plannerTestDataAccessPlan() plans.RecordQueryPlan {
	scan := mustPlannerTestConstruct(plans.NewRecordQueryScanPlan(
		[]string{"T"}, dataAccessTestRow, false))
	return mustPlannerTestConstruct(plans.NewRecordQueryTypeFilterPlan(
		[]string{"T"}, scan))
}

// exploreRewriting drives the production unified task stack through the
// REWRITING phase only — the same ExploreGroupTask / ExploreExprTask /
// TransformExprTask / OptimizeGroupTask machinery Plan() uses, without
// chaining into PLANNING (which advances the planner stage and replaces
// each Reference's exploratory members with the pruned final winner).
// Rule tests use it to assert on the full set of explored alternatives.
//
// Returns (tasksRun, converged); converged=false means testTaskBound was hit
// (a non-termination signal, same contract as Plan's ErrPlannerCapHit).
func exploreRewriting(p *Planner, rootRef *expressions.Reference) (int, bool) {
	if rootRef == nil {
		return 0, true
	}
	pushRewritingTasks(p, rootRef)
	for len(p.stack) > 0 {
		if p.tasksRun >= testTaskBound(p) {
			return p.tasksRun, false
		}
		p.pop().Run(plannerTestContext(), p)
		p.tasksRun++
	}
	return p.tasksRun, true
}

// exploreRewritingChecked runs the same REWRITING-only stack as
// exploreRewriting through the production task loop, so a rule failure, a memo
// admission error or hitting the task cap is returned as an error instead of
// reading as convergence. A planner without MaxTasks gets the test backstop.
func exploreRewritingChecked(p *Planner, rootRef *expressions.Reference) (int, error) {
	if rootRef == nil {
		return 0, nil
	}
	pushRewritingTasks(p, rootRef)
	if p.MaxTasks <= 0 {
		p.MaxTasks = testTaskBound(p)
		defer func() { p.MaxTasks = 0 }()
	}
	err := p.runTaskLoop(plannerTestContext())
	return p.tasksRun, err
}

func pushRewritingTasks(p *Planner, rootRef *expressions.Reference) {
	if p.memo == nil {
		p.memo = NewMemo(rootRef)
	}
	if p.constraintMap == nil {
		p.constraintMap = NewConstraintMap()
	}
	if p.dataAccessConsumed == nil {
		p.dataAccessConsumed = make(map[*expressions.Reference][]matchConsumption)
	}
	// Mirror InitiatePlannerPhaseTask{PhaseRewriting} minus the chain to
	// PLANNING: OptimizeGroup deepest (fires last), ExploreGroup on top.
	p.push(&OptimizeGroupTask{Phase: PhaseRewriting, Ref: rootRef})
	p.push(&ExploreGroupTask{Phase: PhaseRewriting, Ref: rootRef})
}

func TestPlanner_NilRefIsNoOp(t *testing.T) {
	t.Parallel()
	p := NewPlanner(DefaultExpressionRules(), nil)
	plan, tasks, err := p.Plan(nil)
	if err != nil {
		t.Fatalf("Plan(nil) err=%v, want nil", err)
	}
	if plan != nil {
		t.Fatalf("Plan(nil) returned %T, want nil", plan)
	}
	if tasks != 0 {
		t.Fatalf("Plan(nil) ran %d tasks, want 0", tasks)
	}
}

func TestPlanner_ConvergesOnEmptyTree(t *testing.T) {
	t.Parallel()
	scan := plannerTestScan("T")
	ref := expressions.InitialOf(scan)
	p := NewPlanner(DefaultExpressionRules(), nil)
	tasks, conv := exploreRewriting(p, ref)
	if !conv {
		t.Fatalf("Scan exploration did not converge in %d tasks", tasks)
	}
	if tasks == 0 {
		t.Fatal("planner ran 0 tasks — initial Reference was not explored")
	}
	if got := len(ref.Members()); got != 1 {
		t.Fatalf("scan reference ended with %d members, want 1 (no rules apply to a bare scan)", got)
	}
}

func TestPlanner_FiltersThroughDistinct(t *testing.T) {
	t.Parallel()
	// Filter(P, Distinct(Scan)) — PushFilterThroughDistinct should
	// yield Distinct(Filter(P, Scan)) as an alternative member.
	scan := plannerTestScan("T")
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	pred := predicates.NewValuePredicate(plannerTestField(scanQ, 0))
	dist := mustPlannerTestConstruct(expressions.NewLogicalDistinctExpression(scanQ))
	distQ := expressions.ForEachQuantifier(expressions.InitialOf(dist))
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred}, distQ))
	ref := expressions.InitialOf(filter)

	p := NewPlanner(DefaultExpressionRules(), nil)
	if _, conv := exploreRewriting(p, ref); !conv {
		t.Fatal("planner did not converge")
	}
	// After PushFilterThroughDistinct, Reference holds at least 2
	// members.
	if got := len(ref.Members()); got < 2 {
		t.Fatalf("Reference has %d members; expected ≥2 after PushFilterThroughDistinct", got)
	}

	// Look for Distinct-rooted alternative.
	foundPushed := false
	for _, m := range ref.Members() {
		if _, ok := m.(*expressions.LogicalDistinctExpression); ok {
			foundPushed = true
			break
		}
	}
	if !foundPushed {
		t.Fatal("planner did not yield Distinct-rooted member — PushFilterThroughDistinct did not fire")
	}
}

// TestPlanner_IdempotentOnReExplore pins that re-driving the unified
// exploration on an already-converged Reference makes no progress:
// Reference.CommitExploration marks the group done, so a second pass
// adds no members.
func TestPlanner_IdempotentOnReExplore(t *testing.T) {
	t.Parallel()
	pred := predicates.NewConstantPredicate(predicates.TriTrue)
	src := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred},
		expressions.ForEachQuantifier(expressions.InitialOf(
			plannerTestScan("T"),
		)),
	))
	ref := expressions.InitialOf(src)

	p := NewPlanner(DefaultExpressionRules(), nil)
	if _, conv := exploreRewriting(p, ref); !conv {
		t.Fatal("first exploration did not converge")
	}
	membersAfter1 := len(ref.Members())

	if _, conv := exploreRewriting(p, ref); !conv {
		t.Fatal("second exploration did not converge")
	}
	if got := len(ref.Members()); got != membersAfter1 {
		t.Fatalf("second exploration grew Reference from %d to %d", membersAfter1, got)
	}
}

// TestPlanner_Plan_FullPipeline pins the production Plan entry point:
// REWRITING + PLANNING in one call. Returns the extracted best plan.
func TestPlanner_Plan_FullPipeline(t *testing.T) {
	t.Parallel()
	scan := plannerTestScan("T")
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	pred := predicates.NewValuePredicate(plannerTestField(scanQ, 0))
	dist := mustPlannerTestConstruct(expressions.NewLogicalDistinctExpression(scanQ))
	distQ := expressions.ForEachQuantifier(expressions.InitialOf(dist))
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred}, distQ))
	ref := expressions.InitialOf(filter)

	p := plannerTestFullPlanner()
	plan, tasks, err := p.Plan(ref)
	if err != nil {
		t.Fatalf("Plan err=%v", err)
	}
	if plan == nil {
		t.Fatal("Plan returned nil expression")
	}
	if tasks == 0 {
		t.Fatal("Plan ran 0 tasks")
	}
}

// testTaskBound is MaxTasks, or the hand-driven loops' non-termination guard
// when the planner leaves it unbounded as Java does.
func testTaskBound(p *Planner) int {
	if p.MaxTasks > 0 {
		return p.MaxTasks
	}
	return 100_000
}

// TestPlanner_Plan_MaxTasksHit pins the Plan method's error when
// the task stack hits MaxTasks.
func TestPlanner_Plan_MaxTasksHit(t *testing.T) {
	t.Parallel()
	scan := plannerTestScan("T")
	ref := expressions.InitialOf(scan)
	p := NewPlanner(DefaultExpressionRules(), nil)
	p.MaxTasks = 1
	plan, _, err := p.Plan(ref)
	// errors.Is, not identity: the cap error carries which budget was exhausted
	// and how far the run got, so it is a typed value wrapping the sentinel.
	if !errors.Is(err, ErrPlannerCapHit) {
		t.Fatalf("Plan with MaxTasks=1 err=%v, want ErrPlannerCapHit", err)
	}
	if plan != nil {
		t.Fatal("Plan should return nil on cap hit")
	}
	// The numbers are the diagnostic: without them a caller cannot tell a
	// near-miss from a query orders of magnitude past the bound.
	var budget *PlannerBudgetExceededError
	if !errors.As(err, &budget) {
		t.Fatalf("cap error carries no budget detail: %v", err)
	}
	if budget.Budget != "MaxTasks" {
		t.Fatalf("Budget = %q, want MaxTasks", budget.Budget)
	}
	if budget.Limit != 1 {
		t.Fatalf("Limit = %d, want the configured 1", budget.Limit)
	}
	if budget.Observed < budget.Limit {
		t.Fatalf("Observed = %d, want at least the limit %d", budget.Observed, budget.Limit)
	}
	// The message stays the sentinel's, so existing diagnostics do not change.
	if err.Error() != ErrPlannerCapHit.Error() {
		t.Fatalf("message = %q, want the sentinel's %q", err.Error(), ErrPlannerCapHit.Error())
	}
}

// TestPlanner_BudgetBoundariesMatchJava pins CascadesPlanner's guard order:
// the task bound N runs N+1 tasks, 0 is unbounded, the queue bound follows each task.
func TestPlanner_BudgetBoundariesMatchJava(t *testing.T) {
	t.Parallel()
	var last *Planner
	plan := func(ctx context.Context, maxTasks, maxQueue int, observe func(*Planner)) (int, error) {
		p := NewPlanner(DefaultExpressionRules(), nil)
		last = p
		p.MaxTasks, p.MaxTaskQueueSize = maxTasks, maxQueue
		if observe != nil {
			p.WithTaskObserver(func(Task) { observe(p) })
		}
		_, tasks, err := p.PlanWithContext(ctx, expressions.InitialOf(plannerTestScan("T")))
		return tasks, err
	}
	// queueAfter[k] is the stack size once task k+1 has run.
	var queueAfter []int
	total, err := plan(context.Background(), 0, 0, func(p *Planner) {
		if p.tasksRun > 0 {
			queueAfter = append(queueAfter, len(p.stack)+1)
		}
	})
	if err != nil {
		t.Fatalf("unbounded plan: %v", err)
	}
	if total < 4 || len(queueAfter) != total-1 {
		t.Fatalf("fixture ran %d tasks with %d queue samples, too few to probe the bounds", total, len(queueAfter))
	}
	for _, bound := range []int{1, total - 2} {
		tasks, err := plan(context.Background(), bound, 0, nil)
		var budget *PlannerBudgetExceededError
		if !errors.As(err, &budget) || !errors.Is(err, ErrPlannerCapHit) {
			t.Fatalf("MaxTasks=%d of %d: err=%v, want the task cap", bound, total, err)
		}
		if tasks != bound+1 || budget.Observed != bound+1 || budget.Limit != bound {
			t.Fatalf("MaxTasks=%d: ran %d, observed %d, limit %d; want %d run and observed",
				bound, tasks, budget.Observed, budget.Limit, bound+1)
		}
	}
	if tasks, err := plan(context.Background(), total-1, 0, nil); err != nil || tasks != total {
		t.Fatalf("MaxTasks=%d: tasks=%d err=%v, want the full %d-task plan", total-1, tasks, err, total)
	}

	// Task k first grows the queue past every earlier size. With MaxTasks=k-1
	// both bounds trip after task k; Java reports the queue.
	k, peak := 0, queueAfter[0]
	for i := 1; i < len(queueAfter); i++ {
		if queueAfter[i] > peak {
			k = i + 1
			break
		}
		peak = max(peak, queueAfter[i])
	}
	if k == 0 {
		t.Fatalf("queue never grew past its first size %v", queueAfter)
	}
	tasks, err := plan(context.Background(), k-1, peak, nil)
	var budget *PlannerBudgetExceededError
	if !errors.As(err, &budget) || !errors.Is(err, ErrPlannerQueueCapHit) || tasks != k ||
		budget.Limit != peak || budget.Observed != queueAfter[k-1] {
		t.Fatalf("MaxTasks=%d MaxTaskQueueSize=%d: tasks=%d err=%v, want the queue cap after task %d",
			k-1, peak, tasks, err, k)
	}

	// A cancel during the task that overflows the queue reports the cancel.
	if queueAfter[0] <= 1 {
		t.Fatalf("first task leaves %d queued, want more than 1", queueAfter[0])
	}
	tasks, err = plan(canceledAfterFirstTask{Context: context.Background(), p: &last}, 0, 1, nil)
	if !errors.Is(err, context.Canceled) || tasks != 1 || len(last.stack) <= 1 {
		t.Fatalf("canceled run: tasks=%d queued=%d err=%v, want context.Canceled over an overflowing queue",
			tasks, len(last.stack), err)
	}
}

// canceledAfterFirstTask lets the first task run uncanceled and reports the
// cancel at the planner's next check, the post-Run one.
type canceledAfterFirstTask struct {
	context.Context
	p **Planner
}

func (c canceledAfterFirstTask) Err() error {
	if (*c.p).tasksRun >= 1 {
		return context.Canceled
	}
	return nil
}

// TestPlanner_BestMember_StampedAfterPlan pins that Plan's OPTIMIZE
// phase stamps the group winner on the root Reference,
// accessible via BestMember(ref). A winner is stamped only when the
// group holds a physical final member (Java's OptimizeGroup picks
// from final expressions), so the production planning/implementation
// rules are registered. (Child References are optimized only as
// inputs of physical parents — Java CascadesPlanner's OptimizeInputs
// gating — so no per-child winner is asserted here.)
func TestPlanner_BestMember_StampedAfterPlan(t *testing.T) {
	t.Parallel()
	scan := plannerTestScan("T")
	innerRef := expressions.InitialOf(scan)
	innerQ := expressions.ForEachQuantifier(innerRef)
	pred := predicates.NewValuePredicate(plannerTestField(innerQ, 0))
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred},
		innerQ,
	))
	topRef := expressions.InitialOf(filter)

	p := NewPlanner(DefaultExpressionRules(), nil).
		WithPlanningExpressionRules(BatchAExpressionRules()).
		WithImplementationRules(DefaultImplementationRules())
	if _, _, err := p.Plan(topRef); err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !p.HasBestMember(topRef) {
		t.Fatal("top Reference has no BestMember stamp after Plan")
	}
	if p.BestMember(topRef) == nil {
		t.Fatal("top BestMember not stamped")
	}
}

// TestPlanner_MemoPopulatedAfterExploration pins that the Memo is
// built lazily on the first drive and indexes every reachable
// Reference.
func TestPlanner_MemoPopulatedAfterExploration(t *testing.T) {
	t.Parallel()
	scan := plannerTestScan("T")
	scanRef := expressions.InitialOf(scan)
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{predicates.NewConstantPredicate(predicates.TriTrue)},
		expressions.ForEachQuantifier(scanRef),
	))
	rootRef := expressions.InitialOf(filter)

	p := NewPlanner(DefaultExpressionRules(), nil)
	if _, conv := exploreRewriting(p, rootRef); !conv {
		t.Fatal("planner did not converge")
	}
	memo := p.Memo()
	if memo == nil {
		t.Fatal("Memo is nil after exploration")
	}
	if !memo.ContainsReference(rootRef) {
		t.Fatal("root Reference not in Memo")
	}
	if !memo.ContainsReference(scanRef) {
		t.Fatal("scan Reference not in Memo")
	}
	// The Memo should know about at least these 2 references.
	if got := len(memo.References()); got < 2 {
		t.Fatalf("Memo has %d references, expected at least 2", got)
	}
}

// TestPlanner_GenerateDataAccess_InsertsScans verifies that the data
// access phase runs between AdjustMatches and PLANNING and converts
// PartialMatches into scanPlanExpressions inserted into the Reference.
func TestPlanner_GenerateDataAccess_InsertsScans(t *testing.T) {
	t.Parallel()

	// Build a simple scan expression with a Reference.
	scan := plannerTestDataAccessScan()
	ref := expressions.InitialOf(scan)

	// Create a test PartialMatch with a known plan.
	plan := plannerTestDataAccessPlan()
	pm := makeDataAccessTestPartialMatch("idx_test", 2, plan)

	// Register the PartialMatch on the Reference for its candidate.
	AddPartialMatchForCandidate(ref, pm.GetMatchCandidate(), pm)

	// Before Plan, the Reference should have only the original scan member.
	if got := len(ref.Members()); got != 1 {
		t.Fatalf("before Plan: expected 1 member, got %d", got)
	}

	// Run the full pipeline. The data access phase should insert a
	// scanPlanExpression into the Reference.
	p := plannerTestFullPlanner()
	_, _, err := p.Plan(ref)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// After Plan, AllMembers should have at least 2 (original + data access scan).
	members := ref.AllMembers()
	if len(members) < 2 {
		t.Fatalf("after Plan: expected >= 2 members (original + data access scan), got %d", len(members))
	}

	// Find the scanPlanExpression among all members.
	var found *scanPlanExpression
	for _, m := range members {
		if spe, ok := m.(*scanPlanExpression); ok {
			found = spe
			break
		}
	}
	if found == nil {
		t.Fatal("data access phase did not insert a scanPlanExpression into the Reference")
	}
	if found.plan != plan {
		t.Fatalf("scanPlanExpression wraps wrong plan: got %v, want %v", found.plan, plan)
	}
}

// TestPlanner_GenerateDataAccess_NoMatchesIsNoOp verifies that the
// data access phase is a no-op when no PartialMatches exist.
func TestPlanner_GenerateDataAccess_NoMatchesIsNoOp(t *testing.T) {
	t.Parallel()

	scan := plannerTestDataAccessScan()
	ref := expressions.InitialOf(scan)

	p := plannerTestFullPlanner()
	_, _, err := p.Plan(ref)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// No PartialMatches registered — data access phase should be a
	// no-op; only the original scan member should be present.
	if got := len(ref.Members()); got != 1 {
		t.Fatalf("expected 1 member (no data access generation), got %d", got)
	}
}

// TestPlanner_GenerateDataAccess_BottomUp verifies that the data
// access phase processes child References before parent References
// (bottom-up order).
func TestPlanner_GenerateDataAccess_BottomUp(t *testing.T) {
	t.Parallel()

	// Build Filter(Scan) — two References.
	scan := plannerTestDataAccessScan()
	scanRef := expressions.InitialOf(scan)
	scanQ := expressions.ForEachQuantifier(scanRef)
	root := mustPlannerTestConstruct(values.NewQuantifiedObjectValue(
		scanQ.GetAlias(), dataAccessTestRow))
	field := mustPlannerTestConstruct(values.ResolveFieldOrdinals(root, []int{0}))
	pred := predicates.NewComparisonPredicate(field,
		predicates.NewLiteralComparison(predicates.ComparisonEquals, int64(1)))
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred},
		scanQ,
	))
	rootRef := expressions.InitialOf(filter)

	// Seed the detached child when planning starts, after rewriting finalized it.
	childPlan := plannerTestDataAccessPlan()
	pm := makeDataAccessTestPartialMatch("child_idx", 1, childPlan)
	p := plannerTestFullPlanner()
	seeded := false
	p.WithTaskObserver(func(task Task) {
		if phase, ok := task.(*InitiatePlannerPhaseTask); ok && phase.Phase == PhasePlanning {
			scanRef = rootRef.Winner().GetQuantifiers()[0].GetRangesOver()
			AddPartialMatchForCandidate(scanRef, pm.GetMatchCandidate(), pm)
			seeded = true
		}
	})
	_, _, err := p.Plan(rootRef)
	if !seeded {
		t.Fatal("planning never reached the partial-match injection")
	}
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// The inner Reference should have a scanPlanExpression (data access
	// phase processed it bottom-up, before the parent).
	var found bool
	for _, m := range scanRef.AllMembers() {
		if _, ok := m.(*scanPlanExpression); ok {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("data access phase did not insert scanPlanExpression into inner (scan) Reference")
	}
}

func TestPlanner_MemoSharesSubExpressions(t *testing.T) {
	t.Parallel()
	// Build a tree where the PullFilterAboveSort and PushFilterThroughSort
	// rules will independently construct sub-expressions that should be
	// shared via the Memo.
	//
	// Input: Filter(P, Sort(Scan))
	// PushFilterThroughSort yields: Sort(Filter(P, Scan)) — creates a
	//   new Reference for Filter(P, Scan).
	// If we then explore that, PullFilterAboveSort on Sort(Filter(P,Scan))
	//   would yield Filter(P, Sort(Scan)) — creating a new Reference
	//   for Sort(Scan).
	//
	// With the Memo, the "Sort(Scan)" sub-expression should be memoized:
	// the original Sort(Scan) and any rule-derived Sort(Scan) share the
	// same Reference.

	scan := plannerTestScan("T")
	scanRef := expressions.InitialOf(scan)

	sort := mustPlannerTestConstruct(expressions.NewLogicalSortExpression(
		nil, expressions.ForEachQuantifier(scanRef)))
	sortRef := expressions.InitialOf(sort)

	pred := predicates.NewConstantPredicate(predicates.TriTrue)
	filter := mustPlannerTestConstruct(expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{pred},
		expressions.ForEachQuantifier(sortRef),
	))
	rootRef := expressions.InitialOf(filter)

	p := NewPlanner(DefaultExpressionRules(), nil)
	if _, conv := exploreRewriting(p, rootRef); !conv {
		t.Fatal("planner did not converge")
	}

	memo := p.Memo()
	if memo == nil {
		t.Fatal("Memo is nil after exploration")
	}

	// After PushFilterThroughSort fires, the root Reference should have
	// at least 2 members (original Filter + Sort alternative).
	if got := len(rootRef.Members()); got < 2 {
		t.Fatalf("root Reference has %d members, expected >= 2 after rule chain", got)
	}

	// The Memo should track all reachable References.
	if got := len(memo.References()); got < 3 {
		t.Fatalf("Memo has %d references, expected at least 3 (root+sort+scan)", got)
	}
}

// errPlannerRuleBrokeExtractionContract is returned by
// plannerExtractionErrorExpr.WithChildren alongside a non-nil expression, to
// simulate a WithChildren implementer that violates the "return nil on
// error" convention every real one in internal/recordlayer/query/plan/plans
// happens to follow.
var errPlannerRuleBrokeExtractionContract = errors.New("simulated rebuild failure with a non-nil partial result")

// plannerExtractionErrorExpr is a leaf RelationalExpression whose
// WithChildren deliberately returns a non-nil expression together with a
// non-nil error — the shape TestPlanner_Plan_ExtractionErrorReturnsNilPlan
// needs to prove that plan()'s error path does not forward it.
type plannerExtractionErrorExpr struct {
	plan plans.RecordQueryPlan
}

func (e *plannerExtractionErrorExpr) GetResultValue() values.Value {
	return values.NewNullValue(values.NullableLong)
}

func (*plannerExtractionErrorExpr) GetQuantifiers() []expressions.Quantifier { return nil }
func (*plannerExtractionErrorExpr) CanCorrelate() bool                       { return false }
func (*plannerExtractionErrorExpr) ChildrenAsSet() bool                      { return false }

func (*plannerExtractionErrorExpr) HashCodeWithoutChildren() uint64 {
	return 0x0e11e6
}

func (*plannerExtractionErrorExpr) GetCorrelatedToWithoutChildren() map[values.CorrelationIdentifier]struct{} {
	return nil
}

func (e *plannerExtractionErrorExpr) EqualsWithoutChildren(
	other expressions.RelationalExpression,
	_ *expressions.AliasMap,
) bool {
	_, ok := other.(*plannerExtractionErrorExpr)
	return ok
}

func (e *plannerExtractionErrorExpr) WithQuantifiers(
	quantifiers []expressions.Quantifier,
) (expressions.RelationalExpression, error) {
	if err := requireTestQuantifierArity("plannerExtractionErrorExpr", len(quantifiers), 0); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *plannerExtractionErrorExpr) GetRecordQueryPlan() plans.RecordQueryPlan {
	return e.plan
}

// WithChildren returns itself alongside a non-nil error, breaking the
// nil-plan-on-error convention every concrete WithChildren implementer in
// internal/recordlayer/query/plan/plans otherwise follows.
func (e *plannerExtractionErrorExpr) WithChildren(
	_ []expressions.Quantifier,
) (expressions.RelationalExpression, error) {
	return e, errPlannerRuleBrokeExtractionContract
}

// TestPlanner_Plan_ExtractionErrorReturnsNilPlan pins that plan()'s
// extraction-error path returns an explicit nil plan rather than forwarding
// whatever ExtractBestPlanFromSelectorContext handed back on the error path.
// The fixture's WithChildren violates the nil-on-error convention on
// purpose: it is the one case that distinguishes an explicit nil from
// "the convention happened to hold."
func TestPlanner_Plan_ExtractionErrorReturnsNilPlan(t *testing.T) {
	t.Parallel()

	partial := mustPlannerTestConstruct(plans.NewRecordQueryValuesPlan(nil))
	p := plannerTestFullPlanner().withPlanExtractorForTest(func(
		context.Context,
		*expressions.Reference,
		BestMemberSelector,
		properties.StatisticsProvider,
	) (expressions.RelationalExpression, error) {
		return partial, errPlannerRuleBrokeExtractionContract
	})

	plan, _, err := p.Plan(plannerLifecycleTestRef())
	if !errors.Is(err, errPlannerRuleBrokeExtractionContract) {
		t.Fatalf("err=%v, want errPlannerRuleBrokeExtractionContract", err)
	}
	if plan != nil {
		t.Fatalf("plan=%T (%v), want nil on the extraction-error path", plan, plan)
	}
}

// TestPlanner_TestExtractorSeamIsInvocationLocal pins that the post-drain
// lifecycle hook belongs to one Planner. A package-global test hook would make
// the ordinary planner observe the injected error when these runs overlap.
func TestPlanner_TestExtractorSeamIsInvocationLocal(t *testing.T) {
	t.Parallel()

	injected := errors.New("injected local extraction failure")
	hooked := plannerTestFullPlanner().withPlanExtractorForTest(func(
		context.Context,
		*expressions.Reference,
		BestMemberSelector,
		properties.StatisticsProvider,
	) (expressions.RelationalExpression, error) {
		return nil, injected
	})
	ordinary := plannerTestFullPlanner()

	if plan, _, err := hooked.Plan(plannerLifecycleTestRef()); plan != nil || !errors.Is(err, injected) {
		t.Fatalf("hooked Plan = (%T, %v), want (nil, injected error)", plan, err)
	}
	if plan, tasks, err := ordinary.Plan(plannerLifecycleTestRef()); plan == nil || tasks == 0 || err != nil {
		t.Fatalf("ordinary Plan = (%T, %d, %v), want unaffected success", plan, tasks, err)
	}
}

// TestRebuildWithFreshChildren_WithChildrenErrorReturnsNilExpression pins the
// invariant at its source: rebuildWithFreshChildren's default arm — the choke
// point every WithChildren implementer's return value flows through during
// extraction — must not forward a non-nil expression alongside a non-nil
// error, regardless of what the implementer itself returned. Unlike
// TestPlanner_Plan_ExtractionErrorReturnsNilPlan, this calls the rebuilder
// directly and so does not exercise (or depend on) planner.go's Plan()
// top-level guard; it fails if the choke-point normalization regresses even
// though that guard is still in place.
func TestRebuildWithFreshChildren_WithChildrenErrorReturnsNilExpression(t *testing.T) {
	t.Parallel()

	expr := &plannerExtractionErrorExpr{
		plan: mustPlannerTestConstruct(plans.NewRecordQueryValuesPlan(nil)),
	}

	rebuilt, err := rebuildWithFreshChildren(expr, nil)
	if !errors.Is(err, errPlannerRuleBrokeExtractionContract) {
		t.Fatalf("err=%v, want errPlannerRuleBrokeExtractionContract", err)
	}
	if rebuilt != nil {
		t.Fatalf("rebuilt=%T (%v), want nil on the WithChildren error path", rebuilt, rebuilt)
	}
}

// TestExtractBestPlanWith_ChokePointErrorReturnsNilPlan pins the same
// invariant one layer up, through the public extraction entry point
// (ExtractBestPlanWith / extractBestPlanWithVisited / rebuildExpressionVisited)
// that callers other than Planner.Plan() use directly. None of those layers
// has its own nil-on-error guard — they pass the choke point's return value
// straight through — so this only stays green if the choke point itself is
// fixed.
func TestExtractBestPlanWith_ChokePointErrorReturnsNilPlan(t *testing.T) {
	t.Parallel()

	expr := &plannerExtractionErrorExpr{
		plan: mustPlannerTestConstruct(plans.NewRecordQueryValuesPlan(nil)),
	}
	ref := expressions.InitialOf(expr)

	plan, err := ExtractBestPlanWith(ref, nil)
	if !errors.Is(err, errPlannerRuleBrokeExtractionContract) {
		t.Fatalf("err=%v, want errPlannerRuleBrokeExtractionContract", err)
	}
	if plan != nil {
		t.Fatalf("plan=%T (%v), want nil on the extraction-error path", plan, plan)
	}
}

func TestDataAccessConsumesOnlyCompleteMatches(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"incomplete", "complete", "raw_then_adjusted", "adjusted_then_raw"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			row := values.NewRecordType("T", false, []values.Field{
				{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0},
				{Name: "A", FieldType: values.NotNullLong, Ordinal: 1},
				{Name: "B", FieldType: values.NotNullLong, Ordinal: 2},
			})
			duplicates := false
			candidate := NewValueIndexScanMatchCandidateWithFunctions("idx_a", []string{"T"}, []string{"A"},
				nil, []values.CorrelationIdentifier{values.UniqueCorrelationIdentifier()}, row,
				false, []string{"ID"}, &duplicates).WithKeyComponentTypes([]values.Type{values.NotNullLong}).
				WithPrimaryKeyComponentTypes([]values.Type{values.NotNullLong})
			ctx := testPlanContextForMatching{candidates: []MatchCandidate{candidate}}
			leaf := expressions.ExploratoryOfAtStage(mustMatchScan(t, []string{"T"}, row), expressions.StagePlanned)
			q := expressions.ForEachQuantifier(leaf)
			query := mustMatchSelect(t, mustMatchFlowed(t, q), []expressions.Quantifier{q}, []predicates.QueryPredicate{
				predicates.NewComparisonPredicate(mustMatchField(t, mustMatchFlowed(t, q), "A"), predicates.NewLiteralComparison(predicates.ComparisonEquals, int64(1))),
				predicates.NewComparisonPredicate(mustMatchField(t, mustMatchFlowed(t, q), "B"), predicates.NewLiteralComparison(predicates.ComparisonGreaterThan, int64(0))),
			})
			matched := expressions.ExploratoryOfAtStage(query, expressions.StagePlanned)
			mustFireExpressionRuleWithMemo(t, NewMatchLeafRule(), leaf, ctx, nil)
			mustFireExpressionRuleWithMemo(t, NewMatchIntermediateRule(), matched, ctx, nil)
			rawMatches := GetPartialMatchesForCandidate(matched, candidate)
			if len(rawMatches) != 1 || rawMatches[0].GetCandidateRef() == candidate.GetTraversal().GetRootReference() {
				t.Fatalf("expected one incomplete Select match, got %v", rawMatches)
			}
			AdjustPartialMatchesForRef(matched)
			matches := GetPartialMatchesForCandidate(matched, candidate)
			if len(matches) != 2 || matches[1].GetCandidateRef() != candidate.GetTraversal().GetRootReference() {
				t.Fatalf("adjustment must retain the raw match and add its complete twin, got %v", matches)
			}
			selected := matches
			want := 1
			switch mode {
			case "incomplete":
				selected, want = matches[:1], 0
			case "complete":
				selected = matches[1:]
			case "adjusted_then_raw":
				selected = []PartialMatch{matches[1], matches[0]}
			}
			ref := expressions.ExploratoryOfAtStage(query, expressions.StagePlanned)
			for _, pm := range selected {
				AddPartialMatchForCandidate(ref, candidate, pm)
			}
			p := NewPlanner(nil, ctx)
			p.memo = NewMemo(ref)
			orderings := []*properties.RequestedOrdering{properties.PreserveOrdering()}
			p.consumeMatchPartitions(ref, []MatchCandidate{candidate}, orderings, make(accessRealizations))
			if got := len(ref.AllMembers()) - 1; got != want {
				t.Errorf("realized %d compensated alternatives, want %d (only candidate-root matches)", got, want)
			}
			if mode == "complete" {
				if !p.shouldConsumeMatches(ref, []MatchCandidate{candidate}, orderings) {
					t.Fatal("complete match was not eligible for first consumption")
				}
				AddPartialMatchForCandidate(ref, candidate, matches[0])
				if p.shouldConsumeMatches(ref, []MatchCandidate{candidate}, orderings) {
					t.Error("a late incomplete match rearmed unchanged complete-match consumption")
				}
			}
		})
	}
}

func TestShouldConsumeMatchesTracksInputs(t *testing.T) {
	t.Parallel()
	pm, candidate, ref := makeRefTestPartialMatch(t, "first")
	AddPartialMatchForCandidate(ref, candidate, pm)
	p := NewPlanner(nil, nil)
	p.dataAccessConsumed = make(map[*expressions.Reference][]matchConsumption)
	candidates := []MatchCandidate{candidate}
	if !p.shouldConsumeMatches(ref, candidates, nil) {
		t.Fatal("first match must be consumed")
	}
	if p.shouldConsumeMatches(ref, candidates, nil) {
		t.Fatal("unchanged unordered input consumed twice")
	}
	ordered := []*properties.RequestedOrdering{properties.PreserveOrdering()}
	if !p.shouldConsumeMatches(ref, candidates, ordered) {
		t.Fatal("new ordering must be consumed")
	}
	if p.shouldConsumeMatches(ref, candidates, ordered) {
		t.Error("unchanged ordered input consumed twice")
	}
	other, otherCandidate, _ := makeRefTestPartialMatch(t, "second")
	AddPartialMatchForCandidate(ref, otherCandidate, other)
	if !p.shouldConsumeMatches(ref, []MatchCandidate{otherCandidate}, nil) {
		t.Error("different match at the same count must be consumed")
	}
	if !p.shouldConsumeMatches(ref, []MatchCandidate{candidate, otherCandidate}, ordered) {
		t.Fatal("match growth must be consumed")
	}
	if p.shouldConsumeMatches(ref, []MatchCandidate{otherCandidate, candidate}, ordered) {
		t.Error("candidate permutation must not reconsume matches")
	}
}

func TestDataAccessConsumptionFollowsExpressionTransforms(t *testing.T) {
	t.Parallel()
	pm, candidate, ref := makeRefTestPartialMatch(t, "after_transforms")
	AddPartialMatchForCandidate(ref, candidate, pm)
	p := NewPlanner(nil, testPlanContextForMatching{candidates: []MatchCandidate{candidate}})
	optimize := &OptimizeGroupTask{Phase: PhasePlanning, Ref: ref}
	implement := &TransformImplTask{Phase: PhasePlanning, Ref: ref, Expr: ref.Get(), Rule: NewImplementSimpleSelectRule()}
	match := &TransformExprTask{Phase: PhasePlanning, Ref: ref, Expr: ref.Get(), Rule: NewMatchIntermediateRule()}
	p.push(optimize)
	p.push(implement)
	p.push(match)
	p.pushDataAccessTasks(ref, ref.Get())
	p.pushDataAccessTasks(ref, ref.Get())
	if len(p.stack) != 4 {
		t.Fatalf("tasks=%d, want the original batch and one consumption", len(p.stack))
	}
	for _, want := range []Task{match, implement} {
		if got := p.pop(); got != want {
			t.Fatalf("next task=%T, want %T before access consumption", got, want)
		}
	}
	got := p.pop()
	if consume, ok := got.(*ConsumeMatchPartitionTask); !ok || consume.Ref != ref {
		t.Fatalf("next task=%T, want consumption of the matched reference", got)
	}
	if got := p.pop(); got != optimize {
		t.Fatal("access consumption escaped the group's exploration boundary")
	}
}

func TestDataAccessConsumptionIsDeferredAndCoalesced(t *testing.T) {
	t.Parallel()
	pm, candidate, ref := makeRefTestPartialMatch(t, "deferred")
	AddPartialMatchForCandidate(ref, candidate, pm)
	p := NewPlanner(nil, testPlanContextForMatching{candidates: []MatchCandidate{candidate}})
	p.pushDataAccessTasks(ref, ref.Get())
	p.pushDataAccessTasks(ref, ref.Get())
	if len(p.stack) != 1 {
		t.Fatalf("pending match-partition tasks=%d, want one deferred consumption", len(p.stack))
	}
	p.pop().Run(context.Background(), p)
	if p.capErr != nil {
		t.Fatal(p.capErr)
	}
	for len(p.stack) > 0 {
		p.pop()
	}
	p.pushDataAccessTasks(ref, ref.Get())
	if len(p.stack) != 0 {
		t.Fatal("unchanged match partition was rearmed")
	}
	other, otherCandidate, _ := makeRefTestPartialMatch(t, "later")
	AddPartialMatchForCandidate(ref, otherCandidate, other)
	p.pushDataAccessTasks(ref, ref.Get())
	if len(p.stack) != 1 {
		t.Fatal("new match failed to rearm completed consumption")
	}
}
