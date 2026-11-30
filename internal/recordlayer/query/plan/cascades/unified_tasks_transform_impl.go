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

// TransformImplTask fires a single ImplementationRule on a (group, expression)
// pair. Yields go to final members (ref.InsertFinal).
// Mirrors Java's TransformExpression for ImplementationCascadesRule.
type TransformImplTask struct {
	Phase PlannerPhase
	Ref   *expressions.Reference
	Expr  expressions.RelationalExpression
	Rule  ImplementationRule
	// conditionalIndex is the inner rule a conditional Rule runs next.
	conditionalIndex int
}

// ActiveRule is the rule this task applies: a conditional rule's current inner
// rule, otherwise Rule.
func (t *TransformImplTask) ActiveRule() ImplementationRule {
	if cond, ok := t.Rule.(*conditionalImplementationRule); ok {
		return cond.rules[t.conditionalIndex]
	}
	return t.Rule
}

func (t *TransformImplTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Ref == nil || t.Expr == nil || t.Rule == nil {
		return
	}
	cond, conditional := t.Rule.(*conditionalImplementationRule)
	if !conditional {
		t.runRule(ctx, p, t.Rule)
		return
	}
	// Java ConditionalTransformExpression: the next rule runs only when this
	// one made no progress.
	if !t.runRule(ctx, p, cond.rules[t.conditionalIndex]) && t.conditionalIndex+1 < len(cond.rules) && ctx.Err() == nil && p.capErr == nil {
		p.push(&TransformImplTask{Phase: t.Phase, Ref: t.Ref, Expr: t.Expr, Rule: t.Rule, conditionalIndex: t.conditionalIndex + 1})
	}
}

// runRule applies rule to the task's expression and reports progress as Java's
// executeRuleCall does: a new member inserted or a constraint pushed.
func (t *TransformImplTask) runRule(ctx context.Context, p *Planner, rule ImplementationRule) (progress bool) {
	if !t.Ref.ContainsExactly(t.Expr) {
		return
	}
	if p.ruleObserver != nil {
		defer func() {
			p.ruleObserver(ObservedRuleCall{Phase: t.Phase, Rule: shortTypeName(rule), Expression: t.Expr, Progress: progress})
		}()
	}
	bindings := rule.Matcher().BindMatches(matching.NewBindings(), t.Expr)
	if ctx.Err() != nil {
		return
	}
	// Java CascadesPlanner.isMaxNumMatchesPerRuleCallExceeded, counted once per
	// call as in TransformExprTask (capErr: tasks have no error channel).
	if p.MaxNumMatchesPerRuleCall > 0 &&
		ruleCallMatches(rule, t.Expr, len(bindings)) > p.MaxNumMatchesPerRuleCall {
		p.capErr = newRuleMatchCapError(p.MaxNumMatchesPerRuleCall)
		return
	}
	matchedProgress, ok := t.runImplBindings(ctx, p, rule, bindings, isPreOrderRule(rule), true)
	if matchedProgress {
		progress = true
	}
	if !ok {
		return progress
	}

	// Also fire on swapped quantifiers for join commutativity.
	// The swapped expression is NOT a member of the Reference, so
	// it must bypass the ContainsExactly guard. Fire the rule
	// directly on the swapped expression.
	if ctx.Err() == nil {
		if sel, ok := t.Expr.(*expressions.SelectExpression); ok && sel.ChildrenAsSet() {
			qs := sel.GetQuantifiers()
			if len(qs) >= 2 && sel.GetJoinType() != expressions.JoinLeftOuter &&
				qs[0].Kind() == expressions.QuantifierForEach &&
				qs[1].Kind() == expressions.QuantifierForEach {
				swapped := sel.WithSwappedQuantifiers()
				swapBindings := rule.Matcher().BindMatches(matching.NewBindings(), swapped)
				if ctx.Err() != nil {
					return
				}
				if matchedProgress, _ := t.runImplBindings(ctx, p, rule, swapBindings, false, false); matchedProgress {
					progress = true
				}
			}
		}
	}
	return progress
}

func (t *TransformImplTask) runImplBindings(
	ctx context.Context,
	p *Planner,
	rule ImplementationRule,
	bindings []*matching.PlannerBindings,
	constraintOnly bool,
	gateOptimizeInputsToPhysical bool,
) (bool, bool) {
	progress := false
	for _, b := range bindings {
		if ctx.Err() != nil {
			return progress, false
		}
		matchedProgress, ok := t.runImplBinding(ctx, p, rule, b, constraintOnly, gateOptimizeInputsToPhysical)
		if matchedProgress {
			progress = true
		}
		if !ok {
			return progress, false
		}
	}
	return progress, true
}

func (t *TransformImplTask) runImplBinding(
	ctx context.Context,
	p *Planner,
	rule ImplementationRule,
	b *matching.PlannerBindings,
	constraintOnly bool,
	gateOptimizeInputsToPhysical bool,
) (bool, bool) {
	call := &ImplementationRuleCall{
		Bindings:    b,
		Reference:   t.Ref,
		Context:     p.ctx,
		RunContext:  ctx,
		Constraints: p.constraintMap,
		Stats:       p.stats,
		memo:        p.memo,
		// Preorder (constraint-push) rules fire in their top-down constraint-only
		// pass — PushRequestedOrderingThrough{Sort,Filter,Select,...}Rule and
		// PushReferencedFields*Rule gate on IsConstraintOnly(). Without this the
		// entire Java-faithful ordering/referenced-fields constraint-propagation
		// phase is wired but inert, so a requested ordering never reaches the scan
		// and sort elimination through a residual filter never fires (RFC-076 3a).
		constraintOnly: constraintOnly,
	}
	rule.OnMatch(call)
	if ctx.Err() != nil {
		return false, false
	}
	if err := call.Err(); err != nil {
		p.capErr = err
		return false, false
	}

	batch, ok := t.admitImplYields(p, call)
	if !ok {
		return false, false
	}
	call.applyPendingConstraints()

	return t.scheduleImplYields(ctx, p, call, batch, gateOptimizeInputsToPhysical)
}

func (t *TransformImplTask) admitImplYields(
	p *Planner,
	call *ImplementationRuleCall,
) (*preparedReferenceBatch, bool) {
	// Preflight every yield before applying either member insertions or
	// requested-ordering constraints. This makes the rule call atomic on
	// both an explicit Fail and an invalid later yield.
	for _, y := range call.yielded {
		if err := verifyChildrenMemoized(y, p.reach); err != nil {
			p.capErr = err
			return nil, false
		}
	}
	var batch *preparedReferenceBatch
	if len(call.yielded) > 0 {
		intents := make([]referenceMemberIntent, len(call.yielded))
		for i, y := range call.yielded {
			intents[i] = referenceMemberIntent{set: expressions.ReferenceFinalMembers, expression: y}
		}
		prepared, err := prepareReferenceMemberBatch(t.Ref, intents)
		if err != nil {
			p.capErr = err
			return nil, false
		}
		batch = prepared
	}
	// After EVERY fallible step — the preflight above AND the batch prepare
	// — and before the parent members land, so a parent still lands over
	// complete children.
	call.CommitStagedInserts()
	if batch != nil {
		if err := batch.commit(); err != nil {
			p.capErr = err
			return nil, false
		}
	}
	return batch, true
}

func (t *TransformImplTask) scheduleImplYields(
	ctx context.Context,
	p *Planner,
	call *ImplementationRuleCall,
	batch *preparedReferenceBatch,
	gateOptimizeInputsToPhysical bool,
) (bool, bool) {
	progress := false
	// New final expressions explore and optimize their detached inputs.
	for i, y := range call.yielded {
		if gateOptimizeInputsToPhysical {
			if ctx.Err() != nil {
				return progress, false
			}
			if !batch.inserted[i] {
				continue
			}
			progress = true
		} else {
			// Preserve original swapped-quantifier cancel ordering: mark progress
			// for an already-admitted yield before observing cancellation.
			if !batch.inserted[i] {
				continue
			}
			progress = true
			if ctx.Err() != nil {
				return progress, false
			}
		}
		// InsertFinal only — no re-prune of a stamped group on late final
		// growth, as in Java's executeRuleCall: the new final's inputs are
		// optimized below, and a REWRITING group that reached the stage
		// boundary with a late second final is refused there
		// (RewritingCrossingError), never carried.
		if p.memo != nil {
			p.memo.AddExpression(t.Ref, y)
		}
		if !isExploratoryMember(t.Ref, y) {
			if gateOptimizeInputsToPhysical {
				// Rewriting finals need child pruning too; planning logical
				// compensations must not prune correlated inputs standalone.
				if t.Phase == PhaseRewriting || isPhysical(y) {
					p.push(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: y})
				}
			} else {
				// NOTE: this 4th OptimizeInputs site — the
				// swapped-quantifier impl yield — is INTENTIONALLY NOT gated to
				// isPhysical. Unlike the other three, it is load-bearing, not a
				// no-op: gating it defers finalization in a way that breaks
				// TestFDB_ArrayUnnestOrdinality (HAVING on a shadowed grouped
				// unnest key). The B1 correlated-leg invariant doesn't need it —
				// the swapped path is join-commutativity over already-explored
				// members, not the correlated-SUBSEL yield path —
				// so the three gated sites are the complete set for the invariant.
				// A correlated INNER leg CAN reach this swap (ChildrenAsSet is true
				// for JoinInner, no correlation gate on the swap), but that is
				// HARMLESS: residual 0-row safety for any correlated leg is held
				// DOWNSTREAM and independently of which site drives the optimize —
				// by compensationSafeForYield's outer-correlation guard — not by B1's
				// gating. B1 only removes a premature standalone prune (the
				// :248 path above); it was never the sole 0-row guarantee.
				p.push(&OptimizeInputsTask{Phase: t.Phase, Ref: t.Ref, Expr: y})
			}
			p.push(&ExploreExprTask{Phase: t.Phase, Ref: t.Ref, Expr: y})
		}
	}

	// Handle constraint pushes: re-explore affected child References.
	if call.Constraints != nil {
		for _, childRef := range call.constraintPushedRefs {
			if ctx.Err() != nil {
				return progress, false
			}
			progress = true
			p.push(&ExploreGroupTask{Phase: t.Phase, Ref: childRef, forceNew: true})
		}
	}
	return progress, true
}
