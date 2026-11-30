// Portions derived from FoundationDB Record Layer (CascadesPlanner.java,
// AbstractRuleSet.java, AbstractCascadesRule.java, CascadesRule.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
)

// InitiatePlannerPhaseTask starts a planner phase. Pushed once per phase.
// LIFO ordering ensures: ExploreGroup fires first, then OptimizeGroup,
// then the next phase's InitiatePlannerPhaseTask.
// Mirrors Java's CascadesPlanner.InitiatePlannerPhase.
type InitiatePlannerPhaseTask struct {
	Phase   PlannerPhase
	RootRef *expressions.Reference
}

func (t *InitiatePlannerPhaseTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil {
		return
	}
	p.activePhase = t.Phase
	if t.Phase.HasNextPhase() {
		p.push(&InitiatePlannerPhaseTask{Phase: t.Phase.NextPhase(), RootRef: t.RootRef})
	}

	// Before PLANNING starts, adjust partial matches from REWRITING.
	if t.Phase == PhasePlanning {
		AdjustMatches(t.RootRef)
		if p.memo != nil {
			p.memo.MarkPlanningActive()
		}
	}

	p.push(&OptimizeGroupTask{Phase: t.Phase, Ref: t.RootRef})
	p.push(&ExploreGroupTask{Phase: t.Phase, Ref: t.RootRef})
}

// ExploreGroupTask explores a Reference within a phase. If the Reference's
// stage is behind the phase's target, it calls advancePlannerStage to
// transition. Then pushes exploration tasks for all members.
// Mirrors Java's CascadesPlanner.ExploreGroup.
type ExploreGroupTask struct {
	Phase PlannerPhase
	Ref   *expressions.Reference
	// forceNew keeps an explicit constraint/member-growth re-arm from being
	// absorbed by older pending work. Stage continuations are distinguished by
	// their captured stage; child dependency batches use the stack-ordering
	// helper below instead.
	forceNew bool

	// pendingKey is the canonical group identity captured when the planner
	// enqueues this task. A group can forward to another group while the task
	// is waiting on the LIFO stack, so pop must remove the captured key rather
	// than recomputing it from Ref.
	pendingKey exploreGroupTaskKey
	pending    bool

	// superseded marks a task queued for a group a PLANNING merge folded
	// away; the merge scheduled the exploration the fold needs.
	superseded bool
}

func (t *ExploreGroupTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Ref == nil || t.superseded {
		return
	}

	if t.advanceGroupStage(p) {
		return
	}

	// Round tripwire (WS-P stage (d)): under EPOCH convergence rounds
	// happen only on verdict-gated constraint growth, and both constraint
	// lattices are finite chains — convergence is structural, so the old
	// load-level cap (10) is obsolete. The bound stays only as a LOUD
	// divergence tripwire (a combine that always reports growth, a
	// tick leak) far above any real workload; never a silent commit of a
	// half-explored group.
	const maxRoundsPerRef = 100
	if t.Ref.NeedsExploration() && t.Ref.ExplRounds() >= maxRoundsPerRef {
		p.capErr = ErrPlannerRoundCapHit
		return
	}
	if !t.Ref.NeedsExploration() {
		// A task queued for a group since merged away does not own the
		// survivor's round in flight; committing it here would close that
		// round before its member tasks ran.
		if t.Ref.IsForwarded() && t.Ref.ConstraintsMap().IsExploring() {
			return
		}
		t.Ref.CommitExploration()
		if t.Phase == PhasePlanning {
			computeRefPlanProperties(t.Ref)
		}
		return
	}

	// Observed-rounds evidence: exported so stress/conformance runs can
	// show how far below the divergence tripwire real workloads sit.
	if r := t.Ref.ExplRounds() + 1; r > p.maxObservedExplRounds {
		p.maxObservedExplRounds = r
	}

	if completed, err := t.completeRulelessGroup(ctx, p); err != nil {
		p.capErr = err
		return
	} else if completed {
		t.Ref.StartExploration()
		t.Ref.CommitExploration()
		computeRefPlanProperties(t.Ref)
		return
	}

	p.push(&ExploreGroupTask{Phase: t.Phase, Ref: t.Ref})

	if !t.pushFinalMembers(ctx, p) || !t.pushExploratoryMembers(ctx, p) {
		return
	}

	t.Ref.StartExploration()
}

func (t *ExploreGroupTask) advanceGroupStage(p *Planner) bool {
	targetStage := t.Phase.TargetStage()
	refStage := t.Ref.Stage()

	if targetStage != refStage {
		if targetStage.Precedes(refStage) {
			return true
		}
		// Java Reference.advancePlannerStage: Verify(finalMembers.size() == 1).
		// REWRITING prunes every group it reaches to its one winning final
		// (OptimizeInputs → OptimizeGroup over each final's inputs, the physical
		// prune), so the group crosses as that one final, which becomes the
		// seed PLANNING explores. A group with no final is one REWRITING never
		// reached and one with several was never pruned: both are scheduling
		// defects, refused here rather than carried into PLANNING, where a
		// member no REWRITING rule ran on would compete. The promote-and-clear
		// applies to PHYSICAL finals too (a mid-PLANNING MemoizeFinalExpression
		// mint visited later).
		if finals := len(t.Ref.FinalMembers()); finals != 1 {
			crossing := &RewritingCrossingError{Finals: finals}
			for _, member := range t.Ref.Members() {
				crossing.Members = append(crossing.Members, fmt.Sprintf("%T", member))
			}
			p.capErr = crossing
			return true
		}
		t.Ref.AdvancePlannerStage(targetStage)
	}

	if targetStage == expressions.StagePlanned {
		completed, err := p.completePinnedFinal(t.Ref)
		if err != nil {
			p.capErr = err
			return true
		}
		if completed {
			return true
		}
	}
	return false
}

func (t *ExploreGroupTask) pushFinalMembers(ctx context.Context, p *Planner) bool {
	// FINALS ROUTING (Java ExploreGroup: getFinalExpressions() →
	// exploreExpressionAndOptimizeInputs). Physical yields insert as
	// finals ONLY, so this loop is what explores them; the
	// isExploratoryMember skip covers finals that are ALSO canonical
	// members (FinalizeExpressionsRule promotes the same pointer),
	// which the member loop below owns.
	for _, expr := range t.Ref.FinalMembers() {
		if ctx.Err() != nil {
			return false
		}
		if isExploratoryMember(t.Ref, expr) {
			continue // also an exploratory member — the member loop owns it
		}
		// OptimizeInputs routing per phase (Java ExploreGroup routes
		// EVERY final through exploreExpressionAndOptimizeInputs):
		//   - REWRITING: finals are the canonical LOGICAL forms
		//     FinalizeExpressionsRule yielded; OptimizeInputs → OptimizeGroup
		//     prunes each final's input groups to their one winning final
		//     before the group itself is costed (Java's physical prune; the
		//     crossing above and the REWRITING comparator check it).
		//   - PLANNING: physical finals only — the correlated-leg
		//     muzzle (a logical parent must not drive standalone child
		//     pruning with the correlation unbound; see the member-loop
		//     comment below).
		if t.Phase == PhaseRewriting || (t.Phase == PhasePlanning && isPhysical(expr)) {
			p.push(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: expr})
		}
		// PLANNING explores PHYSICAL finals only (match re-consumption).
		// A LOGICAL PLANNING final is an UNSAFE compensation
		// (consumeMatchPartitions' InsertFinal arm) — a fail-to-plan
		// sentinel that rules must never physicalize: exploring it let
		// ImplementFilterRule build top-K-before-filter (silent wrong
		// rows; the vector unsafe-residual pin is the red shape).
		if t.Phase == PhasePlanning && !isPhysical(expr) {
			continue
		}
		p.push(&ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: expr, ReExplore: !t.Ref.TakeForcedExploration(expr)})
	}
	return true
}

func (t *ExploreGroupTask) pushExploratoryMembers(ctx context.Context, p *Planner) bool {
	// Explore ALL members each round (Java ExploreGroup): rounds are
	// EPOCH-bounded now — a round runs only on first visit or after a
	// verdict-gated constraint push — and re-fired rules' yields hit the
	// memo dedup, so re-exploration is idempotent. The former
	// only-new-members slice was the member-count model's optimization.
	for _, expr := range t.Ref.Members() {
		if ctx.Err() != nil {
			return false
		}
		// OptimizeInputs only for PHYSICAL (plan) members — the 1:1 port of Java's
		// CascadesPlanner. Java constructs OptimizeInputs in exactly one place
		// (CascadesPlanner.java:524), and its only callers push it ONLY for final/plan
		// expressions: ExploreGroup splits getFinalExpressions()→…AndOptimizeInputs vs
		// getExploratoryExpressions()→exploreExpression (:744-748), and executeRuleCall
		// makes the same new-final vs new-exploratory split (:1064-1070). Since
		// OptimizeInputsTask.Run pushes OptimizeGroupTask per child, gating it to
		// physical members means a child reference is pruned to a winner ONLY as the
		// inner of an IMPLEMENTED parent — so a CORRELATED leg is optimized only as the
		// inner child of the binding physical FlatMap, with the outer alias live, never
		// as a free-standing group with the correlation unbound. That structural
		// property (not a `refIsJoinLeg` flag) is why a correlated SUBSEL scan is never
		// stamped as a standalone winner → no 0-row. Child EXPLORATION is unaffected —
		// it is driven independently by ExploreExprTask step 4 (children's ExploreGroup),
		// not by OptimizeInputsTask — so this removes only premature standalone pruning.
		//
		// REWRITING: a member that is ALSO a final — a leaf, which
		// FinalizeExpressionsRule yields as itself — routes through
		// OptimizeInputs exactly like Java's getFinalExpressions split.
		if (t.Phase == PhaseRewriting && isFinalMember(t.Ref, expr)) ||
			(t.Phase == PhasePlanning && isPhysical(expr)) {
			p.push(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: expr})
		}
		p.push(&ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: expr, ReExplore: !t.Ref.TakeForcedExploration(expr)})
	}
	return true
}

// With no possible leaf transformation or input validation, the exploration
// epoch can finish immediately instead of scheduling an empty continuation.
func (t *ExploreGroupTask) isRulelessLeafGroup(p *Planner) bool {
	if t.Phase != PhasePlanning {
		return false
	}
	members := t.Ref.AllMembers()
	if len(members) == 0 {
		return false
	}
	for _, member := range members {
		if (&ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: member}).hasWork(p) ||
			(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: member}).hasWork() {
			return false
		}
	}
	return true
}

// No continuation is needed when neither the group nor its settled singleton
// inputs have a transformation or cost choice. Input contracts still apply.
func (t *ExploreGroupTask) completeRulelessGroup(ctx context.Context, p *Planner) (bool, error) {
	if t.isRulelessLeafGroup(p) {
		return true, nil
	}
	if t.Phase != PhasePlanning || len(t.Ref.GetAllPartialMatches()) != 0 {
		return false, nil
	}
	members := t.Ref.AllMembers()
	var inputs []*expressions.Reference
	for _, member := range members {
		if !isPhysical(member) {
			return false, nil
		}
		for _, q := range member.GetQuantifiers() {
			if ref := q.GetRangesOver(); ref != nil {
				inputs = append(inputs, ref)
			}
		}
	}
	if _, settled := p.settledSingletonInputs(inputs); !settled {
		return false, nil
	}
	exprIdx, implIdx := p.ruleIndexesForPhase(t.Phase)
	for _, member := range members {
		explore := &ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: member}
		if explore.hasRulesWithSettledInputs(p, exprIdx, implIdx.rulesFor(member)) {
			return false, nil
		}
	}
	if err := pushOrdinalInputRequirementsForMembers(p.constraintMap, members); err != nil {
		return false, err
	}
	return p.completeSingletonInputs(ctx, inputs)
}

// A pinned child is an exact selection, not a search space. Layout requirements
// still apply, including those pushed after its exploration completed.
func (p *Planner) completePinnedFinal(ref *expressions.Reference) (bool, error) {
	if ref.Stage() != expressions.StagePlanned || !ref.IsPinnedFinal() || len(ref.Members()) != 0 {
		return false, nil
	}
	finals := ref.FinalMembers()
	if len(finals) != 1 || !isPhysical(finals[0]) {
		return false, nil
	}
	pinned := finals[0]
	if requirements, ok := Get(p.constraintMap, ref, OrdinalLayoutConstraintKey); ok {
		for _, requirement := range requirements {
			compatible, err := memberSatisfiesOrdinalRequirement(pinned, requirement)
			if err != nil {
				return false, fmt.Errorf("pinned child ordinal layout: %w", err)
			}
			if !compatible {
				return false, fmt.Errorf("pinned child ordinal layout: selected final is incompatible")
			}
		}
	}
	ref.SetWinner(pinned)
	computeRefPlanProperties(ref)
	ref.ConstraintsMap().SetExplored()
	return true, nil
}

// isExploratoryMember reports pointer-identity membership in the
// EXPLORATORY set only (ContainsExactly admits finals too).
func isExploratoryMember(ref *expressions.Reference, expr expressions.RelationalExpression) bool {
	return ref.HasExploratoryMember(expr)
}

// isFinalMember checks if expr is already in the Reference's final members.
func isFinalMember(ref *expressions.Reference, expr expressions.RelationalExpression) bool {
	return ref.HasFinalMember(expr)
}

// isPrunedInputsRule reports Java's CascadesRule.onlyOnPrunedInputs: such a
// rule never fires while an expression is explored, only from OptimizeInputs
// once every input group has been pruned to its cheapest final member.
func isPrunedInputsRule(rule ImplementationRule) bool {
	type prunedInputs interface {
		OnlyOnPrunedInputs() bool
	}
	if pi, ok := rule.(prunedInputs); ok {
		return pi.OnlyOnPrunedInputs()
	}
	return false
}

// isPreOrderRule returns true for rules that should fire BEFORE child
// exploration (constraint-push rules). These are pushed last on LIFO
// so they execute first.
func isPreOrderRule(rule ImplementationRule) bool {
	type preOrder interface {
		IsPreOrder() bool
	}
	if po, ok := rule.(preOrder); ok {
		return po.IsPreOrder()
	}
	return false
}
