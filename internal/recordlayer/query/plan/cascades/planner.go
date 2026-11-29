// Portions derived from FoundationDB Record Layer (CascadesRuleCall.java,
// CascadesPlanner.java, RecordQueryPlanComplexityException.java,
// ImplementFilterRule.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"reflect"
	"sync/atomic"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
)

// Planner is the task-stack driven cascades planner.
//
// The Java equivalent is `CascadesPlanner` — a task-stack driver over
// two phases (REWRITING → PLANNING) that explores the expression DAG
// bottom-up (leaves fire rules first, ancestors after), tracks
// per-Reference exploration rounds for convergence, and fires rules at
// per-(group, expression, rule) task granularity. PlanWithContext drives
// both phases and extracts the cost-cheapest plan via
// ExtractBestPlanFromSelector.
//
// Convergence: a Reference whose member set stops growing is committed
// (Reference.CommitExploration); the stack drains; the planner returns.
// MaxTasks optionally bounds the run; like Java it is unbounded by default.
//
// A Planner is single-use for non-nil planning runs.
// PlanWithContext(ctx, nil) remains a zero-work no-op; the first non-nil call
// claims the Planner and every later non-nil call fails with
// ErrPlannerAlreadyUsed, including a retry after an error or cancellation.
// Planning mutates both Planner-owned state and the entire Reference DAG, so a
// fresh Planner is required for every attempt. Configuration methods must
// therefore be called before the non-nil planning call.
//
// The planning run itself is single-threaded (Java's is too). The one-way
// claim is atomic so two accidental concurrent callers cannot both enter the
// stateful task driver.
type Planner struct {
	taskObserver func(Task)
	trace        *PlannerTrace

	// planStarted is a one-way lifecycle latch. It is deliberately never reset:
	// every non-nil planning exit (success, cap, task error, cancellation, or
	// extraction error, or a rejected nil context) leaves this Planner
	// consumed. PlanWithContext(ctx, nil) does no work and does not claim the
	// latch. Resetting Planner fields alone cannot make retry safe because
	// planning also mutates the caller-owned Reference DAG.
	planStarted atomic.Bool

	// stack MUST be LIFO: PlanWithContext pushes InitiatePlannerPhaseTask →
	// ExploreGroupTask/OptimizeGroupTask → ExploreExprTask/
	// TransformExprTask/TransformImplTask/OptimizeInputsTask, and
	// depends on LIFO pop order for bottom-up exploration (children
	// before parents).
	stack                 []Task
	pendingExploreGroups  map[exploreGroupTaskKey]int
	pendingExploreExprs   map[exploreExprTaskKey]struct{}
	pendingDataAccess     map[*expressions.Reference]struct{}
	pendingOptimizeGroups map[exploreGroupTaskKey]struct{}
	rules                 []ExpressionRule
	ctx                   PlanContext
	memo                  *Memo

	// rewritingImplRules run during PhaseRewriting. They yield
	// final expressions (FinalizeExpressionsRule promotes exploratory
	// to final for OptimizeGroup selection).
	rewritingImplRules []ImplementationRule

	// implementationRules run during PhasePlanning after the
	// REWRITING phase converges. They yield physical expressions
	// into FinalMembers via InsertFinal.
	implementationRules []ImplementationRule

	// planningExpressionRules are ExpressionRules that fire during
	// PLANNING (not EXPLORE). They yield into InsertFinal so their
	// results go to finalMembers and are authoritative for plan
	// selection: the scan/filter/agg rules that produce physical
	// wrappers (BatchAExpressionRules in production) fire here, with
	// full constraint and ordering information available.
	planningExpressionRules []ExpressionRule

	// MaxTasks is Java's maxTotalTaskCount: past it planning fails with
	// ErrPlannerCapHit. 0, the default as in Java, is unbounded.
	MaxTasks int

	// MaxTaskQueueSize caps the task stack's depth; 0 disables (Java
	// RecordQueryPlannerConfiguration.getMaxTaskQueueSize default). Hitting
	// it returns ErrPlannerQueueCapHit — Java throws
	// RecordQueryPlanComplexityException("Maximum task queue size...").
	MaxTaskQueueSize int

	// MaxNumMatchesPerRuleCall caps one rule call's bindings (Java's count where the rule
	// reports one, else Go's; see DIVERGENCES.md) with ErrPlannerRuleMatchCapHit; 0 disables.
	MaxNumMatchesPerRuleCall int

	// DisabledRules holds rule names excluded from selection — Java's
	// PlannerRuleSet filtering via configuration.isRuleEnabled(rule).
	// nil/empty = all rules enabled.
	//
	// Names are the SIMPLE type name ("PredicatePushDownRule"), not the %T
	// spelling ("*cascades.PredicatePushDownRule"): Java keys the same set by
	// `rule.getClass().getSimpleName()`, so this is the one spelling a
	// DISABLED_PLANNER_RULES value can carry across both engines, and it is
	// already the rule registry's key. An unrecognized name is ignored rather
	// than rejected — also Java's behaviour
	// (setDisabledTransformationRuleNames copies the strings verbatim and
	// never resolves them against the rule set).
	DisabledRules map[string]struct{}

	// capErr carries a complexity-guard trip or a violated planner invariant
	// raised inside a task (tasks have no error channel — Java throws
	// instead); the planning loop checks it after every task. One channel, not
	// two: both are "a task decided planning cannot legitimately continue",
	// and Java surfaces them the same way.
	capErr error

	// verifyExtractionUnambiguous turns on RFC-224's post-drain check of
	// the exact Reference path extraction selects. The report records reach,
	// dead ends, and retained-property coherence. Off by default because it
	// performs a second selected-path traversal.
	verifyExtractionUnambiguous bool
	extractionVerification      ExtractionVerificationReport

	// reach is the optional RFC-183 plan-reachability tally, scoped to this
	// Planner so two concurrent planning runs cannot sum into one number.
	// nil = collect nothing, which is the production path and costs one nil
	// compare per yield. See plan_reachability.go.
	reach *ReachabilityCollector

	// ruleObserver, when set, is told of every rule call (see ObservedRuleCall). Nil in
	// production: one nil compare per rule call.
	ruleObserver func(ObservedRuleCall)

	// withoutPlanningMerges keeps equivalent PLANNING groups apart: the
	// control that measures what merging them changes.
	withoutPlanningMerges bool

	tasksRun int

	// costModel is the comparator for OptimizeGroupTask. Defaults
	// to PlanningCostModelLess. Set to RewritingCostModelLess for the
	// REWRITING phase. Matches Java's per-phase cost model architecture.
	costModel func(a, b expressions.RelationalExpression) bool

	// stats is the optional table-level cardinality statistics. When
	// set, the cost model uses real record counts instead of the
	// default 1e6 constant.
	stats properties.StatisticsProvider

	// extractPlan is an invocation-local extraction seam. Production leaves it
	// nil and uses ExtractBestPlanFromSelectorContext; focused lifecycle tests
	// replace it to exercise post-drain error and cancellation exits without
	// admitting foreign expression implementations into the closed memo
	// manifest. It is planner-owned, so parallel planning tests share no state.
	extractPlan plannerPlanExtractor

	// maxObservedExplRounds records the maximum exploration rounds any
	// Reference started this planning run — the WS-P round-cap retirement
	// evidence (exported via MaxObservedExplorationRounds; the epoch
	// model makes maxRoundsPerRef obsolete at stage (d)).
	maxObservedExplRounds int

	// activePhase is the phase whose tasks are currently draining —
	// maintained by InitiatePlannerPhaseTask (phases run sequentially on
	// the one stack). Out-of-band re-exploration tasks scheduled through
	// the memo hook carry it.
	activePhase PlannerPhase

	// constraintMap holds ordering constraints propagated during
	// PLANNING's preorder rules. Shared across all tasks.
	constraintMap *ConstraintMap

	// Reconsume only when match identities or ordering requirements change.
	dataAccessConsumed map[*expressions.Reference][]matchConsumption
	// Union alternatives depend on eligible OR identities, not ordering requests.
	unionExploredOrs map[expressions.RelationalExpression]map[predicates.QueryPredicate]struct{}

	// intersectionConsumed is the corresponding growth guard for the
	// cross-candidate intersection path. It is keyed additionally by the
	// requested-ordering set: an ordering can arrive after an unordered
	// consumption at the same match count and unlock a different merge
	// direction. The old "any intersection final exists" guard permanently
	// hid later 3/4-way combinations when matches arrived incrementally.
	intersectionConsumed map[*expressions.Reference][]intersectionConsumption

	// exprRuleIdx / implRuleIdx bucket each phase's rules by their
	// matcher's typed root operator (ruleIndex), so ExploreExprTask only
	// pushes transform tasks for rules that can possibly match an
	// expression. Built lazily per phase; reset per planning run so a
	// reconfigured planner (DisabledRules, With*Rules) re-indexes.
	exprRuleIdx map[PlannerPhase]*ruleIndex[ExpressionRule]
	implRuleIdx map[PlannerPhase]*ruleIndex[ImplementationRule]

	// Candidate traversals and PlanContext metadata are immutable during a run.
	leafCandidateTypes map[reflect.Type]struct{}
}

// NewPlanner builds a planner with the given rule set + context.
// Pass DefaultExpressionRules() for the standard rule set.
//
// Pass nil ctx to use the empty PlanContext.
func NewPlanner(rules []ExpressionRule, ctx PlanContext) *Planner {
	if ctx == nil {
		ctx = EmptyPlanContext()
	}
	p := &Planner{
		rules:              rules,
		rewritingImplRules: RewritingImplementationRules(),
		ctx:                ctx,
		memo:               nil,
	}
	// The comparator ranks with the planner's configuration and metadata
	// whatever the statistics, as Java's PlanningCostModel does (RFC-257 WS-F
	// F-7a); WithStatistics replaces it with the statistics-aware one.
	p.costModel = NewPlanningCostModelLessWithContext(nil, ctx)
	return p
}

// Memo returns the planner's Memo structure. Available after
// PlanWithContext has been called (returns nil before that).
func (p *Planner) Memo() *Memo {
	return p.memo
}

// WithImplementationRules adds rules for PhasePlanning. These run
// after the REWRITING phase converges. Returns p for chaining.
func (p *Planner) WithImplementationRules(rules []ImplementationRule) *Planner {
	p.implementationRules = rules
	return p
}

// WithPlanningExpressionRules adds ExpressionRules that fire during
// PLANNING's bottom-up implementation pass. Unlike EXPLORE-phase
// expression rules (which yield to members via Insert), these yield
// to finalMembers via InsertFinal: physical scan/filter/agg wrappers
// are produced during PLANNING, where constraint and ordering
// information is available. Production passes BatchAExpressionRules.
func (p *Planner) WithPlanningExpressionRules(rules []ExpressionRule) *Planner {
	p.planningExpressionRules = append(PlanningExplorationRules(), rules...)
	return p
}

// WithCostModel sets the comparator used by OptimizeGroupTask.
// Use RewritingCostModelLess for the REWRITING phase, PlanningCostModelLess
// for the PLANNING phase. Matches Java's per-phase cost model. Returns p.
func (p *Planner) WithCostModel(less func(a, b expressions.RelationalExpression) bool) *Planner {
	p.costModel = less
	return p
}

// WithStatistics sets the table-level cardinality statistics for the cost
// model. Stats flow through EstimateCost and HintCost to give scan/index
// wrappers real cardinality instead of the default 1e6 constant.
// Replaces the cost model — call after WithCostModel if both are used.
func (p *Planner) WithStatistics(stats properties.StatisticsProvider) *Planner {
	p.stats = stats
	p.costModel = NewPlanningCostModelLessWithContext(stats, p.ctx)
	return p
}

// WithTaskObserver installs a synchronous diagnostic callback before each task.
func (p *Planner) WithTaskObserver(observer func(Task)) *Planner {
	p.taskObserver = observer
	return p
}

// Statistics returns the planner's statistics provider, or nil if none set.
func (p *Planner) Statistics() properties.StatisticsProvider { return p.stats }

// MaxObservedExplorationRounds reports the maximum exploration rounds
// any Reference started during planning — round-cap retirement evidence
// (RFC-181 WS-P).
func (p *Planner) MaxObservedExplorationRounds() int { return p.maxObservedExplRounds }

// WithMaxTasks overrides the task cap. Returns p for chaining.
func (p *Planner) WithMaxTasks(n int) *Planner {
	p.MaxTasks = n
	return p
}

// PlanWithContext runs the unified two-phase REWRITING → PLANNING pipeline
// under ctx and returns the cost-cheapest extracted plan tree. It is the only
// planning entry point production code can reach; the context-less variant is
// declared in a test file so cancellation and deadlines always have a
// caller-scoped context to travel on.
func (p *Planner) PlanWithContext(ctx context.Context, rootRef *expressions.Reference) (expressions.RelationalExpression, int, error) {
	return p.plan(ctx, rootRef)
}

// plan is the single lifecycle authority behind PlanWithContext. Keeping the
// claim, initialization, task loop, and cleanup in one function means every
// entry point — including the test-only background-context one — observes the
// identical lifecycle and cannot drift from it.
//
// It returns the cost-cheapest extracted plan tree.
//
// Pushes InitiatePlannerPhaseTask{PhaseRewriting} which chains to
// PhasePlanning via the unified task types (ExploreGroupTask,
// TransformExprTask, TransformImplTask, OptimizeGroupTask,
// OptimizeInputsTask). After the stack drains, extracts the best
// plan via ExtractBestPlanFromSelector.
//
// Returns:
//   - plan: the extracted RelationalExpression; nil if rootRef is empty.
//   - tasks: total tasks executed across both phases.
//   - err: nil on success; ctx.Err() when planning is canceled;
//     ErrPlannerCapHit if EXPLORE hit MaxTasks (no OPTIMIZE attempted);
//     ErrPlannerAlreadyUsed on a later non-nil call; extraction error otherwise.
//
// ctx must be non-nil. The context is passed down the task driver and
// extraction recursion; it is never retained on Planner after this call.
func (p *Planner) plan(ctx context.Context, rootRef *expressions.Reference) (expressions.RelationalExpression, int, error) {
	if rootRef == nil {
		return nil, 0, nil
	}
	if !p.planStarted.CompareAndSwap(false, true) {
		return nil, 0, ErrPlannerAlreadyUsed
	}
	// The latch is claimed BEFORE the context is validated, so a nil-context or
	// already-canceled call consumes the Planner. That is deliberate: those are
	// planning attempts, and letting them leave the Planner reusable would make
	// the single-use contract depend on how an attempt failed.
	if ctx == nil {
		return nil, 0, ErrPlannerNilContext
	}
	if err := plannerContextErr(ctx); err != nil {
		return nil, 0, err
	}
	if p.memo == nil {
		p.memo = NewMemo(rootRef)
	}
	if p.trace != nil {
		p.trace.attach(p.memo)
	}
	// Out-of-band member growth (Absorb, raw inserts into existing
	// groups) must schedule the re-round its epoch re-arm requires —
	// dirtiness without a task is silently never explored.
	p.memo.SetReExploreScheduler(func(ref *expressions.Reference) {
		p.push(&ExploreGroupTask{Phase: p.activePhase, Ref: ref, forceNew: true})
	})
	// The scheduler closes over this Planner's mutable task stack and is useful
	// only while the run is actively draining it. Memo is observable after the
	// run; detach the hook on every exit so later Memo operations cannot enqueue
	// orphaned work into a consumed Planner.
	defer p.memo.SetReExploreScheduler(nil)
	p.constraintMap = NewConstraintMap()
	p.dataAccessConsumed = make(map[*expressions.Reference][]matchConsumption)
	p.intersectionConsumed = make(map[*expressions.Reference][]intersectionConsumption)
	p.unionExploredOrs = nil
	p.pendingDataAccess = nil
	p.exprRuleIdx = nil
	p.implRuleIdx = nil
	p.capErr = nil
	p.extractionVerification = ExtractionVerificationReport{}

	// One task-stack drives both REWRITING and PLANNING phases.
	// InitiatePlannerPhase(REWRITING) pushes ExploreGroup + OptimizeGroup
	// for REWRITING, then chains to InitiatePlannerPhase(PLANNING).
	p.push(&InitiatePlannerPhaseTask{Phase: PhaseRewriting, RootRef: rootRef})

	if err := p.runTaskLoop(ctx); err != nil {
		return nil, p.tasksRun, err
	}
	plan, err := p.extractValidatedPlan(ctx, rootRef)
	if err != nil {
		return nil, p.tasksRun, err
	}
	return plan, p.tasksRun, nil
}

// runTaskLoop drains the LIFO task stack until convergence, cancellation,
// complexity-cap exit, or task-raised invariant failure.
func (p *Planner) runTaskLoop(ctx context.Context) error {
	// Cancellation and the caps sit on deliberately opposite sides of a task:
	// before Run, ctx wins over the caps, because tripping a cap is a decision
	// to do no further work and there is no point minting that diagnosis for a
	// run the caller has already abandoned. After Run, capErr wins over ctx,
	// because a task that actually executed and concluded planning cannot
	// legitimately continue carries strictly more diagnostic value than
	// "someone canceled" — losing it to a concurrent cancel would hide a real
	// invariant violation. Do not "harmonize" the two orderings. The queue
	// bound guards the next task, so it sits after the post-Run ctx check.
	for len(p.stack) > 0 {
		if err := plannerContextErr(ctx); err != nil {
			return err
		}
		// Java's isTaskTotalCountExceeded: checked before a task starts, against
		// the tasks already started, so a bound of N runs N+1 tasks before it trips.
		if p.MaxTasks > 0 && p.tasksRun > p.MaxTasks {
			return newTaskCapError(p.MaxTasks, p.tasksRun)
		}
		task := p.pop()
		if p.taskObserver != nil {
			p.taskObserver(task)
		}
		if p.trace != nil {
			p.runTraced(ctx, task)
		} else {
			task.Run(ctx, p)
		}
		p.tasksRun++
		// A memo admission failure is an invariant violation, so it ends the run
		// exactly as a rule failure does. It is drained here rather than reported
		// at its origin because memoization is the RULE-FACING api: no rule can
		// act on "this expression is outside the repository manifest", so making
		// MemoizeExpression fallible would push a decision no caller can make
		// onto every caller. This is the Go spelling of Java's Verify.verify,
		// which throws out of the same situation.
		if p.capErr == nil && p.memo != nil {
			if err := p.memo.AdmissionErr(); err != nil {
				p.capErr = err
			}
		}
		if p.capErr != nil {
			return p.capErr
		}
		if err := plannerContextErr(ctx); err != nil {
			return err
		}
		// Java's isTaskQueueSizeExceeded runs after each executed task.
		if p.MaxTaskQueueSize > 0 && len(p.stack) > p.MaxTaskQueueSize {
			return newQueueCapError(p.MaxTaskQueueSize, len(p.stack))
		}
	}
	return nil
}
