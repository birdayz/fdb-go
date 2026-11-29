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

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
)

// Task is the task-stack driver's unit of work. Tasks receive the run-scoped
// context and may push more tasks. Implementations must stop at their bounded
// cancellation seams; the driver also checks before and after every task.
type Task interface {
	Run(ctx context.Context, p *Planner)
}

type exploreGroupTaskKey struct {
	phase PlannerPhase
	ref   *expressions.Reference
	// stage is captured for exploration tasks because a task that advances a
	// group into the next stage must enqueue its convergence continuation at
	// the new stage. A pre-transition task for a group later forwarded into the
	// same canonical Reference is not equivalent: it can sit below a parent
	// optimizer on the LIFO stack.
	stage expressions.PlannerStage
}

type exploreExprTaskKey struct {
	phase PlannerPhase
	ref   *expressions.Reference
	expr  expressions.RelationalExpression
}

// push appends a task to the stack (LIFO). Equivalent group exploration,
// expression exploration, and group optimization already waiting on the stack
// are coalesced. The running task is removed from the pending set by pop,
// before Run can schedule fresh work that observes newly admitted members or
// constraints.
func (p *Planner) push(t Task) {
	switch typed := t.(type) {
	case *OptimizeInputsTask:
		if !typed.hasWork() {
			return
		}
		if n := len(p.stack); n > 0 {
			if adjacent, ok := p.stack[n-1].(*OptimizeInputsTask); ok && adjacent.absorbLeafPrepass(typed) {
				return
			}
		}
	case *ExploreGroupTask:
		key := exploreGroupTaskKey{
			phase: typed.Phase,
			ref:   typed.Ref.Canonical(),
			stage: typed.Ref.Stage(),
		}
		if p.pendingExploreGroups == nil {
			p.pendingExploreGroups = make(map[exploreGroupTaskKey]int)
		}
		if !typed.forceNew {
			for pendingKey := range p.pendingExploreGroups {
				if pendingKey.phase == key.phase && pendingKey.stage == key.stage &&
					pendingKey.ref.Canonical() == key.ref {
					return
				}
			}
		}
		p.pendingExploreGroups[key]++
		typed.pendingKey = key
		typed.pending = true
	case *ExploreExprTask:
		if !typed.hasWork(p) {
			return
		}
		key := exploreExprTaskKey{phase: typed.Phase, ref: typed.Ref.Canonical(), expr: typed.Expr}
		if p.pendingExploreExprs == nil {
			p.pendingExploreExprs = make(map[exploreExprTaskKey]struct{})
		}
		for pendingKey := range p.pendingExploreExprs {
			if pendingKey.phase == key.phase && pendingKey.expr == key.expr && pendingKey.ref.Canonical() == key.ref {
				if !typed.ReExplore {
					for _, task := range p.stack {
						if pending, ok := task.(*ExploreExprTask); ok && pending.pendingKey == pendingKey {
							pending.ReExplore = false
							break
						}
					}
				}
				return
			}
		}
		p.pendingExploreExprs[key] = struct{}{}
		typed.pendingKey = key
		typed.pending = true
	case *OptimizeGroupTask:
		key := exploreGroupTaskKey{phase: typed.Phase, ref: typed.Ref.Canonical()}
		if p.pendingOptimizeGroups == nil {
			p.pendingOptimizeGroups = make(map[exploreGroupTaskKey]struct{})
		}
		for pendingKey := range p.pendingOptimizeGroups {
			if pendingKey.phase == key.phase && pendingKey.ref.Canonical() == key.ref {
				return
			}
		}
		p.pendingOptimizeGroups[key] = struct{}{}
		typed.pendingKey = key
		typed.pending = true
	}
	p.stack = append(p.stack, t)
}

// scheduleExploreGroupsBeforeBatch makes child exploration a real LIFO
// dependency without duplicating work. If a stage-transition task is already
// pending below the parent batch, move that exact task to the top; moving the
// whole parent batch below it would also cross unrelated work and needlessly
// expand the search. Children already in the target stage use ordinary global
// coalescing. Children with no pending task are pushed normally and run first.
func (p *Planner) scheduleExploreGroupsBeforeBatch(
	phase PlannerPhase,
	refs []*expressions.Reference,
	batchFloor int,
) {
	if len(refs) == 0 {
		return
	}
	if batchFloor < 0 {
		batchFloor = 0
	}
	if batchFloor > len(p.stack) {
		batchFloor = len(p.stack)
	}

	seen := make(map[*expressions.Reference]struct{}, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		canonical := ref.Canonical()
		if _, duplicate := seen[canonical]; duplicate {
			continue
		}
		seen[canonical] = struct{}{}
		// A pending match partition can still add child access paths. Keep
		// the entire unfinished child batch above its parent's pruning tasks.
		for i := 0; i < batchFloor; i++ {
			var pendingRef *expressions.Reference
			switch pending := p.stack[i].(type) {
			case *ConsumeMatchPartitionTask:
				pendingRef = pending.Ref
			case *ExploreGroupTask:
				if pending.Phase == phase && !pending.superseded {
					pendingRef = pending.Ref
				}
			}
			if pendingRef == nil || pendingRef.Canonical() != canonical {
				continue
			}
			childBatch := append([]Task(nil), p.stack[i:batchFloor]...)
			copy(p.stack[i:], p.stack[batchFloor:])
			copy(p.stack[len(p.stack)-len(childBatch):], childBatch)
			batchFloor = i
			break
		}
		stage := ref.Stage()
		// Once a child is already in this phase's stage, an existing pending
		// task may safely absorb the request: its current finals are visible to
		// the parent and any constraint-driven follow-up is independently
		// re-armed. The load-bearing ordering case is the stage boundary itself;
		// parent implementation must not run while the child is still canonical
		// (the nested-UNION no-plan regression).
		if !stage.Precedes(phase.TargetStage()) {
			constraints := ref.ConstraintsMap()
			if constraints.IsExplored() && !constraints.IsExploring() {
				continue
			}
			p.push(&ExploreGroupTask{Phase: phase, Ref: ref})
			continue
		}
		found := -1
		for i := batchFloor - 1; i >= 0; i-- {
			pending, ok := p.stack[i].(*ExploreGroupTask)
			if !ok || pending.superseded || pending.Phase != phase || pending.pendingKey.stage != stage {
				continue
			}
			if pending.Ref.Canonical() == canonical {
				found = i
				break
			}
		}
		if found < 0 {
			p.push(&ExploreGroupTask{Phase: phase, Ref: ref})
			continue
		}
		if found != len(p.stack)-1 {
			pending := p.stack[found]
			copy(p.stack[found:], p.stack[found+1:])
			p.stack[len(p.stack)-1] = pending
		}
	}
}

// pop removes and returns the top of stack. Caller must check
// len(stack) > 0.
func (p *Planner) pop() Task {
	n := len(p.stack)
	t := p.stack[n-1]
	p.stack = p.stack[:n-1]
	switch typed := t.(type) {
	case *ExploreGroupTask:
		if typed.pending {
			if remaining := p.pendingExploreGroups[typed.pendingKey] - 1; remaining > 0 {
				p.pendingExploreGroups[typed.pendingKey] = remaining
			} else {
				delete(p.pendingExploreGroups, typed.pendingKey)
			}
			typed.pending = false
		}
	case *ExploreExprTask:
		if typed.pending {
			delete(p.pendingExploreExprs, typed.pendingKey)
			typed.pending = false
		}
	case *OptimizeGroupTask:
		if typed.pending {
			delete(p.pendingOptimizeGroups, typed.pendingKey)
			typed.pending = false
		}
	}
	return t
}

// rulesForPhase returns the expression and implementation rules for the
// given planner phase.
func (p *Planner) rulesForPhase(phase PlannerPhase) ([]ExpressionRule, []ImplementationRule) {
	var er []ExpressionRule
	var ir []ImplementationRule
	switch phase {
	case PhaseRewriting:
		er, ir = p.rules, p.rewritingImplRules
	case PhasePlanning:
		er, ir = p.planningExpressionRules, p.implementationRules
	default:
		return nil, nil
	}
	// Java's configuration.isRuleEnabled filtering (PlannerRuleSet.getRules
	// passes the predicate): a rule named in DisabledRules is never
	// selected. Keyed by the simple type name, matching Java's
	// `rule.getClass().getSimpleName()`.
	if len(p.DisabledRules) > 0 {
		return enabledExpressionRules(er, p.DisabledRules), enabledImplementationRules(ir, p.DisabledRules)
	}
	return er, ir
}

// ruleIndexesForPhase returns the phase's rule indexes, building them from
// rulesForPhase on first use (per planning run — the run resets the maps).
func (p *Planner) ruleIndexesForPhase(phase PlannerPhase) (*ruleIndex[ExpressionRule], *ruleIndex[ImplementationRule]) {
	if p.exprRuleIdx == nil {
		p.exprRuleIdx = make(map[PlannerPhase]*ruleIndex[ExpressionRule])
	}
	if p.implRuleIdx == nil {
		p.implRuleIdx = make(map[PlannerPhase]*ruleIndex[ImplementationRule])
	}
	ei, ok := p.exprRuleIdx[phase]
	ii, ok2 := p.implRuleIdx[phase]
	if !ok || !ok2 {
		er, ir := p.rulesForPhase(phase)
		ei = newRuleIndex(er)
		ii = newRuleIndex(ir)
		p.exprRuleIdx[phase] = ei
		p.implRuleIdx[phase] = ii
	}
	return ei, ii
}

// costModelForPhase returns the cost model comparator for the given phase and
// the invariant violation it found, if any. REWRITING compares over each child
// group's one final (rewritingComparator); a child with other than one is a
// RewritingPruneError.
func (p *Planner) costModelForPhase(phase PlannerPhase) (func(a, b expressions.RelationalExpression) bool, func() error) {
	if phase == PhaseRewriting {
		comparator := &rewritingComparator{}
		return func(a, b expressions.RelationalExpression) bool {
				return comparator.compare(a, b) < 0
			}, func() error {
				return comparator.err
			}
	}
	return p.costModel, func() error { return nil }
}
