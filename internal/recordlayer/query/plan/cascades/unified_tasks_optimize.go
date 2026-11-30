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
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// OptimizeGroupTask picks the best final expression and prunes losers.
// Mirrors Java's CascadesPlanner.OptimizeGroup.
type OptimizeGroupTask struct {
	Phase PlannerPhase
	Ref   *expressions.Reference

	// Captured at enqueue time for the same forwarding-safe pending-only
	// coalescing used by ExploreGroupTask. A single eventual optimizer observes
	// the group's latest final set and accumulated constraints when it pops.
	pendingKey exploreGroupTaskKey
	pending    bool
}

func (t *OptimizeGroupTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Ref == nil {
		return
	}

	// Compute plan properties from final members so ToPlanPartitions
	// can find physical plans during PLANNING.
	if t.Phase == PhasePlanning {
		computeRefPlanProperties(t.Ref)
	}

	costModel, costModelErr := p.costModelForPhase(t.Phase)

	var bestFinal expressions.RelationalExpression
	for _, m := range t.Ref.FinalMembers() {
		if ctx.Err() != nil {
			return
		}
		if bestFinal == nil || costModel(m, bestFinal) {
			bestFinal = m
		}
	}
	if err := costModelErr(); err != nil {
		p.capErr = err
		return
	}

	if bestFinal == nil {
		// No finals at all — nothing to prune to and no winner to stamp.
		return
	}

	// Winner-per-(group, properties) retention (Graefe 1995 §2): pruning to
	// the single overall cost winner would destroy a costlier final required
	// by a parent — either an ordered provider needed to avoid an enforcer
	// sort, or an ordinal layout against which the parent's retained Values
	// were finalized. Java parents usually bake concrete child plans at rule
	// time (memoizePlan); Go plans range over child References resolved at
	// lookup/extraction, so the group retains the cheapest final satisfying
	// each pushed property in addition to its global winner.
	keep := map[expressions.RelationalExpression]struct{}{bestFinal: {}}
	if t.Phase == PhasePlanning {
		if !t.retainPlanningWinners(ctx, p, costModel, keep) {
			return
		}
	}
	t.Ref.PruneToSet(keep)
	t.Ref.SetWinner(bestFinal)
}

func (t *OptimizeGroupTask) retainPlanningWinners(
	ctx context.Context,
	p *Planner,
	costModel func(a, b expressions.RelationalExpression) bool,
	keep map[expressions.RelationalExpression]struct{},
) bool {
	tieBrokenLess := lessWithHashTieBreak(costModel)
	t.retainNonOrderingPartitionWinners(tieBrokenLess, keep)
	if !t.retainOrderingConstraintWinners(ctx, p, tieBrokenLess, keep) {
		return false
	}
	return t.retainOrdinalLayoutWinners(ctx, p, tieBrokenLess, keep)
}

func (t *OptimizeGroupTask) retainNonOrderingPartitionWinners(
	tieBrokenLess func(a, b expressions.RelationalExpression) bool,
	keep map[expressions.RelationalExpression]struct{},
) {
	// DistinctRecords and StoredRecord are also parent-visible interesting
	// properties even when no explicit constraint was pushed. A parent rule can
	// make a locally costlier partition member globally cheaper: most notably a
	// Projection can push through Fetch(Covering(Index)) and remove the Fetch,
	// while it cannot perform that rewrite over the locally cheaper fetching
	// Index member. Retaining only the global child winner therefore prevents the
	// cheaper parent tree from ever being constructed. Keep the cheapest member
	// of every (distinct, stored) class; ordering is deliberately excluded here
	// and remains demand-driven below, so an unrequested sort is still pruned.
	type nonOrderingPartition struct {
		distinct bool
		stored   bool
	}
	partitionWinners := make(map[nonOrderingPartition]expressions.RelationalExpression)
	if planProperties := GetRefPlanPropertiesMap(t.Ref); planProperties != nil {
		for _, member := range t.Ref.FinalMembers() {
			memberProperties := planProperties.GetProperties(member)
			if memberProperties == nil {
				continue
			}
			partition := nonOrderingPartition{
				distinct: memberProperties.GetBool(properties.PropDistinctRecords),
				stored:   memberProperties.GetBool(properties.PropStoredRecord),
			}
			winner := partitionWinners[partition]
			if winner == nil || tieBrokenLess(member, winner) {
				partitionWinners[partition] = member
			}
		}
	}
	for _, winner := range partitionWinners {
		keep[winner] = struct{}{}
	}
}

func (t *OptimizeGroupTask) retainOrderingConstraintWinners(
	ctx context.Context,
	p *Planner,
	tieBrokenLess func(a, b expressions.RelationalExpression) bool,
	keep map[expressions.RelationalExpression]struct{},
) bool {
	ros, ok := Get(p.constraintMap, t.Ref, RequestedOrderingConstraintKey)
	if !ok {
		return true
	}
	for _, ro := range ros {
		if ctx.Err() != nil {
			return false
		}
		if ro == nil || ro.IsPreserve() {
			continue
		}
		var best expressions.RelationalExpression
		for _, m := range t.Ref.FinalMembers() {
			if ctx.Err() != nil {
				return false
			}
			if !memberSatisfiesOrdering(m, ro) {
				continue
			}
			if best == nil || tieBrokenLess(m, best) {
				best = m
			}
		}
		if best != nil {
			keep[best] = struct{}{}
		}
	}
	return true
}

func (t *OptimizeGroupTask) retainOrdinalLayoutWinners(
	ctx context.Context,
	p *Planner,
	tieBrokenLess func(a, b expressions.RelationalExpression) bool,
	keep map[expressions.RelationalExpression]struct{},
) bool {
	requirements, ok := Get(p.constraintMap, t.Ref, OrdinalLayoutConstraintKey)
	if !ok {
		return true
	}
	for _, requirement := range requirements {
		if ctx.Err() != nil {
			return false
		}
		best, err := bestOrdinalCompatiblePhysicalMemberAmong(
			t.Ref.FinalMembers(), requirement, tieBrokenLess,
		)
		if err != nil {
			p.capErr = fmt.Errorf("ordinal layout winner for child group: %w", err)
			return false
		}
		if best == nil {
			p.capErr = fmt.Errorf("ordinal layout winner for child group: no compatible final member remains")
			return false
		}
		keep[best] = struct{}{}
	}
	return true
}

// OptimizeInputsTask pushes OptimizeGroup for each child quantifier.
// Mirrors Java's CascadesPlanner.OptimizeInputs.
type OptimizeInputsTask struct {
	Phase PlannerPhase
	Ref   *expressions.Reference
	Expr  expressions.RelationalExpression

	// Adjacent leaf tasks share this prepass, but retain their identity guards.
	prepassLeaves []expressions.RelationalExpression
}

func (t *OptimizeInputsTask) absorbLeafPrepass(leaf *OptimizeInputsTask) bool {
	if t.Phase != PhasePlanning || leaf.Phase != t.Phase || t.Ref == nil || leaf.Ref == nil ||
		t.Ref.Canonical() != leaf.Ref.Canonical() || t.Expr == nil || leaf.Expr == nil || len(leaf.Expr.GetQuantifiers()) != 0 {
		return false
	}
	if requirements, err := ordinalInputRequirementsOf(leaf.Expr); err != nil || len(requirements) != 0 {
		return false
	}
	t.prepassLeaves = append(t.prepassLeaves, leaf.Expr)
	return true
}

func (t *OptimizeInputsTask) hasWork() bool {
	if t.Expr == nil || len(t.Expr.GetQuantifiers()) != 0 {
		return true
	}
	if _, err := ordinalInputRequirementsOf(t.Expr); err != nil {
		return true
	}
	if t.Phase == PhasePlanning && t.Ref != nil {
		// Even a leaf task must retain a sibling's input prepass or validation error.
		for _, member := range t.Ref.AllMembers() {
			if member == nil || member == t.Expr {
				continue
			}
			if len(member.GetQuantifiers()) != 0 {
				return true
			}
			if _, err := ordinalInputRequirementsOf(member); err != nil {
				return true
			}
		}
	}
	return false
}

func (t *OptimizeInputsTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Expr == nil {
		return
	}
	// Identity guard (Java CascadesPlanner.OptimizeInputs:
	// `if (!group.containsExactly(expression)) return;`): an expression
	// pruned OUT of its group between task push and pop is dead — it
	// must not drive child-group pruning on behalf of a plan that lost.
	// With dual insertion retired (WS-P stage (b)) a physical yield's
	// only home is the final set, so Java's containsExactly and the
	// former finals-only check coincide — the compensation reverts.
	live := t.Ref == nil || t.Ref.ContainsExactly(t.Expr)
	prepass := live
	if !prepass && t.Ref != nil {
		for _, leaf := range t.prepassLeaves {
			if t.Ref.ContainsExactly(leaf) {
				prepass = true
				break
			}
		}
	}
	if !prepass {
		return
	}
	if t.Phase == PhasePlanning && t.Ref != nil {
		// OptimizeInputs tasks for sibling physical alternatives are popped in
		// LIFO order. Accumulate every still-live sibling's positional
		// requirements before the first one is allowed to schedule a child
		// prune; otherwise the last-pushed parent could prune away a layout
		// required by an earlier sibling whose task has not run yet.
		if err := pushOrdinalInputRequirementsForMembers(p.constraintMap, t.Ref.AllMembers()); err != nil {
			p.capErr = err
			return
		}
	}
	if !live {
		return
	}
	requirements, err := ordinalInputRequirementsOf(t.Expr)
	if err != nil {
		p.capErr = err
		return
	}
	dependentFloor := len(p.stack)
	// Java OptimizeInputs: the pruned-inputs rules are pushed beneath the
	// input groups' OptimizeGroup tasks, so they see every input pruned.
	if t.Ref != nil {
		_, implIdx := p.ruleIndexesForPhase(t.Phase)
		rules := implIdx.rulesFor(t.Expr)
		for i := len(rules) - 1; i >= 0; i-- {
			if isPrunedInputsRule(rules[i]) {
				p.push(&TransformImplTask{Phase: t.Phase, Ref: t.Ref, Expr: t.Expr, Rule: rules[i]})
			}
		}
	}
	childRefs := make([]*expressions.Reference, 0, len(t.Expr.GetQuantifiers()))
	for i, q := range t.Expr.GetQuantifiers() {
		if ctx.Err() != nil {
			return
		}
		childRef := q.GetRangesOver()
		if childRef == nil {
			continue
		}
		if t.Phase == PhasePlanning && len(requirements) != 0 {
			// The positional vector was validated against quantifier arity by
			// ordinalInputRequirementsOf. Set combines requirements from
			// multiple finalized parents sharing this child group; the
			// immediately scheduled Explore/Optimize pair observes the grown
			// constraint before it can prune the compatible alternative.
			Set(p.constraintMap, childRef, OrdinalLayoutConstraintKey,
				[]plans.OrdinalLayoutRequirement{requirements[i]})
		}
		if t.Phase == PhasePlanning {
			completed, err := p.completePinnedFinal(childRef)
			if err != nil {
				p.capErr = err
				return
			}
			if completed {
				continue
			}
		}
		childRefs = append(childRefs, childRef)
	}
	if t.Phase == PhasePlanning {
		completed, err := p.completeSingletonInputs(ctx, childRefs)
		if err != nil {
			p.capErr = err
			return
		}
		if completed {
			return
		}
	}
	for _, childRef := range childRefs {
		p.push(&OptimizeGroupTask{Phase: t.Phase, Ref: childRef})
	}
	p.scheduleExploreGroupsBeforeBatch(t.Phase, childRefs, dependentFloor)
}

// A settled singleton has no cost choice. Complete only whole input batches:
// another child's scheduled work could otherwise change an omitted sibling.
func (p *Planner) settledSingletonInputs(refs []*expressions.Reference) ([]*expressions.Reference, bool) {
	if len(refs) == 0 {
		return nil, false
	}
	members := make(map[*expressions.Reference]bool, len(refs))
	ordered := make([]*expressions.Reference, 0, len(refs))
	for _, ref := range refs {
		ref = ref.Canonical()
		constraints := ref.ConstraintsMap()
		finals := ref.FinalMembers()
		if ref.Stage() != expressions.StagePlanned || len(ref.Members()) != 0 || len(finals) != 1 ||
			!isPhysical(finals[0]) || !constraints.IsExplored() || constraints.IsExploring() {
			return nil, false
		}
		if _, duplicate := members[ref]; !duplicate {
			ordered = append(ordered, ref)
			members[ref] = true
		}
	}
	if p.hasPendingInputWork(members) {
		return nil, false
	}
	return ordered, true
}

func (p *Planner) hasPendingInputWork(refs map[*expressions.Reference]bool) bool {
	for _, task := range p.stack {
		var ref *expressions.Reference
		switch task := task.(type) {
		case *ExploreGroupTask:
			ref = task.Ref
		case *ExploreExprTask:
			ref = task.Ref
		case *OptimizeGroupTask:
			ref = task.Ref
		case *OptimizeInputsTask:
			ref = task.Ref
		case *TransformExprTask:
			ref = task.Ref
		case *TransformImplTask:
			ref = task.Ref
		case *ConsumeMatchPartitionTask:
			ref = task.Ref
		case *TransformMatchPartitionTask:
			ref = task.Ref
		default:
			return true
		}
		if _, pending := refs[ref.Canonical()]; pending {
			return true
		}
	}
	return false
}

func (p *Planner) completeSingletonInputs(ctx context.Context, refs []*expressions.Reference) (bool, error) {
	ordered, settled := p.settledSingletonInputs(refs)
	if !settled {
		return false, nil
	}
	// Preserve the reverse input order of the LIFO optimizer batch.
	for i := len(ordered) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		ref := ordered[i]
		member := ref.FinalMembers()[0]
		computeRefPlanProperties(ref)
		if requirements, ok := Get(p.constraintMap, ref, OrdinalLayoutConstraintKey); ok {
			for _, requirement := range requirements {
				compatible, err := memberSatisfiesOrdinalRequirement(member, requirement)
				if err != nil {
					return false, fmt.Errorf("ordinal layout winner for child group: %w", err)
				}
				if !compatible {
					return false, fmt.Errorf("ordinal layout winner for child group: no compatible final member remains")
				}
			}
		}
		ref.SetWinner(member)
	}
	return true, nil
}

// pushOrdinalInputRequirementsForMembers performs the group-local prepass used
// by OptimizeInputs. It is deliberately limited to members already live in the
// same parent group; requirements from unrelated groups still flow only when
// their own physical parent is optimized. Repeated members and repeated exact
// requirements are harmless because the constraint lattice subsumes them.
func pushOrdinalInputRequirementsForMembers(
	constraints *ConstraintMap,
	members []expressions.RelationalExpression,
) error {
	seen := make(map[expressions.RelationalExpression]struct{}, len(members))
	for _, member := range members {
		if member == nil {
			continue
		}
		if _, duplicate := seen[member]; duplicate {
			continue
		}
		seen[member] = struct{}{}
		requirements, err := ordinalInputRequirementsOf(member)
		if err != nil {
			return err
		}
		if len(requirements) == 0 {
			continue
		}
		for i, q := range member.GetQuantifiers() {
			childRef := q.GetRangesOver()
			if childRef == nil {
				continue
			}
			Set(constraints, childRef, OrdinalLayoutConstraintKey,
				[]plans.OrdinalLayoutRequirement{requirements[i]})
		}
	}
	return nil
}
