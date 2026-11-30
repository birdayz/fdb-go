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

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
)

// TransformExprTask fires a single ExpressionRule on a (group, expression)
// pair. Yields go to exploratory members (ref.Insert).
// Mirrors Java's TransformExpression for ExplorationCascadesRule.
type TransformExprTask struct {
	Phase PlannerPhase
	Ref   *expressions.Reference
	Expr  expressions.RelationalExpression
	Rule  ExpressionRule
	// conditionalIndex is the inner rule a conditional Rule runs next.
	conditionalIndex int
}

// ConsumeMatchPartitionTask runs after the expression's matching transforms,
// so each candidate is consumed against the completed match partition.
type ConsumeMatchPartitionTask struct{ Ref *expressions.Reference }

func (t *ConsumeMatchPartitionTask) Run(ctx context.Context, p *Planner) {
	delete(p.pendingDataAccess, t.Ref)
	if ctx.Err() != nil || t.Ref == nil {
		return
	}
	p.consumeDataAccessPartitions(t.Ref)
}

// TransformMatchPartitionTask reacts to new matches and publishes logical alternatives.
type TransformMatchPartitionTask struct{ TransformExprTask }

func (t *TransformMatchPartitionTask) Run(ctx context.Context, p *Planner) {
	t.TransformExprTask.Run(ctx, p)
}

func (t *TransformExprTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Ref == nil || t.Expr == nil || t.Rule == nil {
		return
	}
	cond, conditional := t.Rule.(*conditionalExpressionRule)
	if !conditional {
		t.runRule(ctx, p)
		return
	}
	// Java ConditionalTransformExpression: the next rule runs only when this
	// one made no progress.
	inner := *t
	inner.Rule = cond.rules[t.conditionalIndex]
	if !inner.runRule(ctx, p) && t.conditionalIndex+1 < len(cond.rules) && ctx.Err() == nil && p.capErr == nil {
		next := *t
		next.conditionalIndex++
		p.push(&next)
	}
}

// runRule applies the task's rule and reports progress as Java's
// executeRuleCall does: a new member inserted or a new partial match.
func (t *TransformExprTask) runRule(ctx context.Context, p *Planner) (progress bool) {
	if !t.Ref.ContainsExactly(t.Expr) {
		return
	}
	if p.ruleObserver != nil {
		defer func() {
			p.ruleObserver(ObservedRuleCall{Phase: t.Phase, Rule: shortTypeName(t.Rule), Expression: t.Expr, Progress: progress})
		}()
	}

	if t.fireExprRule(ctx, p, t.Expr, false) {
		progress = true
	}

	if t.Phase == PhasePlanning && p.capErr == nil {
		if sel, ok := t.Expr.(*expressions.SelectExpression); ok && sel.ChildrenAsSet() {
			qs := sel.GetQuantifiers()
			if len(qs) >= 2 && sel.GetJoinType() != expressions.JoinLeftOuter &&
				qs[0].Kind() == expressions.QuantifierForEach &&
				qs[1].Kind() == expressions.QuantifierForEach {
				if t.fireExprRule(ctx, p, sel.WithSwappedQuantifiers(), true) {
					progress = true
				}
			}
		}
	}
	return progress
}

// Java bounds one rule call's bindings; counted once (ruleCallMatches), so
// the swapped firing, whose orders a set-matcher rule reports, adds nothing.
func (t *TransformExprTask) fireExprRule(
	ctx context.Context,
	p *Planner,
	expr expressions.RelationalExpression,
	swapped bool,
) bool {
	if ctx.Err() != nil {
		return false
	}
	bindings := t.Rule.Matcher().BindMatches(matching.NewBindings(), expr)
	if ctx.Err() != nil {
		return false
	}
	if !swapped && p.MaxNumMatchesPerRuleCall > 0 &&
		ruleCallMatches(t.Rule, expr, len(bindings)) > p.MaxNumMatchesPerRuleCall {
		p.capErr = newRuleMatchCapError(p.MaxNumMatchesPerRuleCall)
		return false
	}
	progress := false
	for _, b := range bindings {
		if ctx.Err() != nil {
			return progress
		}
		matchedProgress, ok := t.runExprBinding(ctx, p, b)
		if matchedProgress {
			progress = true
		}
		if !ok {
			return progress
		}
	}
	return progress
}

func (t *TransformExprTask) runExprBinding(
	ctx context.Context,
	p *Planner,
	b *matching.PlannerBindings,
) (bool, bool) {
	call := &ExpressionRuleCall{
		Bindings:    b,
		Reference:   t.Ref,
		Context:     p.ctx,
		RunContext:  ctx,
		Constraints: p.constraintMap,
		Stats:       p.stats,
		memo:        p.memo,
	}
	// React to NEW PARTIAL MATCHES, not just new expressions. A matching
	// rule (MatchIntermediateRule / MatchLeafRule) seeds PartialMatches on
	// t.Ref without yielding any expression. Java's planner schedules a
	// follow-up task per new partial match (CascadesPlanner.executeRuleCall
	// iterating ruleCall.getNewPartialMatches()); Go's pushDataAccessTasks
	// instead runs inline at ExploreExprTask start — BEFORE the matching
	// rules have seeded this round's matches. So a match seeded here is only
	// consumed by a LATER, incidental re-exploration of t.Ref (e.g. when
	// ImplementFilterRule yields a physical filter member). When that
	// incidental trigger is absent — notably for an index-only filter, which
	// the Java !isIndexOnly() ImplementFilterRule gate legitimately
	// suppresses — the fully-bound match (e.g. a vector DistanceRank scan)
	// would never be consumed and the ref would stay logical. Re-run
	// data-access whenever this rule grew t.Ref's partial-match set, mirroring
	// Java's getNewPartialMatches() reaction. Self-bounded by the
	// match-growth re-entry guard inside pushDataAccessTasks (planner.go).
	var matchesBefore int
	if t.Phase == PhasePlanning {
		matchesBefore = len(t.Ref.GetAllPartialMatches())
	}
	t.Rule.OnMatch(call)
	if ctx.Err() != nil {
		return false, false
	}
	if err := call.Err(); err != nil {
		p.capErr = err
		return false, false
	}
	yielded := call.Yielded()
	inserted, ok := t.admitExprYields(p, call, yielded)
	if !ok {
		return false, false
	}
	progress := false
	if t.Phase == PhasePlanning && len(t.Ref.GetAllPartialMatches()) > matchesBefore {
		progress = true
		p.pushDataAccessTasks(t.Ref, t.Expr)
	}
	for _, in := range inserted {
		progress = progress || in
	}
	if !t.scheduleExprYields(ctx, p, yielded, inserted) {
		return progress, false
	}
	return progress, true
}

func (t *TransformExprTask) admitExprYields(
	p *Planner,
	call *ExpressionRuleCall,
	yielded []expressions.RelationalExpression,
) ([]bool, bool) {
	inserted := make([]bool, len(yielded))
	// Validate the complete invocation-local batch before publishing
	// any member. A later invalid yield must not leave an earlier
	// expression inserted into the memo.
	if t.Phase == PhasePlanning {
		for _, newExpr := range yielded {
			if err := verifyChildrenMemoized(newExpr, p.reach); err != nil {
				p.capErr = err
				return nil, false
			}
		}
	}
	// Exact-result admission and memo equality are prepared for the WHOLE
	// batch; apply is method-free and has no fallible operation after its
	// first write.
	var batch *preparedReferenceBatch
	if len(yielded) > 0 {
		intents := make([]referenceMemberIntent, len(yielded))
		for i, newExpr := range yielded {
			// Planning exploration stays visible to logical memo lookup;
			// only physical implementations belong in the final lane.
			set := expressions.ReferenceExploratoryMembers
			if t.Phase == PhasePlanning && isPhysical(newExpr) {
				set = expressions.ReferenceFinalMembers
			}
			intents[i] = referenceMemberIntent{set: set, expression: newExpr}
		}
		prepared, err := prepareReferenceMemberBatch(t.Ref, intents)
		if err != nil {
			p.capErr = err
			return nil, false
		}
		batch = prepared
	}
	// AFTER every fallible step — the verify above AND the prepare — not
	// merely after Err. A clear Err says only that the rule BODY
	// succeeded; the batch can still be rejected here, and an insert
	// committed earlier survives that rejection, which is the same leak
	// staging exists to close, moved one step later. Still before the
	// parent members land, so a parent lands over complete children.
	call.CommitStagedInserts()
	if batch != nil {
		if err := batch.commit(); err != nil {
			p.capErr = err
			return nil, false
		}
		copy(inserted, batch.inserted)
	}
	if p.memo != nil {
		for i, newExpr := range yielded {
			if !inserted[i] {
				continue
			}
			switch {
			case t.Phase != PhasePlanning:
				p.memo.Integrate(t.Ref, newExpr)
			case isPhysical(newExpr):
				p.memo.AddExpression(t.Ref, newExpr)
			default:
				p.integratePlanningYield(t.Ref, newExpr)
			}
		}
		if p.capErr != nil {
			return nil, false
		}
	}
	return inserted, true
}

func (t *TransformExprTask) scheduleExprYields(
	ctx context.Context,
	p *Planner,
	yielded []expressions.RelationalExpression,
	inserted []bool,
) bool {
	for i, newExpr := range yielded {
		if ctx.Err() != nil {
			return false
		}
		// A PLANNING yield found in another group merged the two; the
		// group already holds that expression, explored there.
		if !inserted[i] || t.Phase == PhasePlanning && !t.Ref.ContainsExactly(newExpr) {
			continue
		}
		// OptimizeInputs only for PHYSICAL yields — the other half of the B1
		// task-graph invariant (the executeRuleCall analog). Java's
		// CascadesPlanner.executeRuleCall (:1064-1070) splits ruleCall yields:
		// new FINAL expressions → OptimizeInputs, new EXPLORATORY → explore-only.
		// An ExpressionRule that yields a LOGICAL expression here (e.g.
		// PartitionBinarySelectRule's correlated SUBSEL SelectExpression) must NOT
		// drive child OptimizeGroupTask — otherwise a correlated leg could still be
		// pruned to a standalone winner from a logical parent, re-opening the
		// 0-row gap the muzzle covered. Gating this together with the
		// ExploreGroupTask site makes Go's OptimizeInputs scheduling match Java's
		// BOTH construction sites (ExploreGroup :744-748 + executeRuleCall :1064).
		if t.Phase == PhasePlanning && isPhysical(newExpr) {
			p.push(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: newExpr})
		}
		p.push(&ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: newExpr})
	}
	return true
}
