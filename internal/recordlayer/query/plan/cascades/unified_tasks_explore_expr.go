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

// ExploreExprTask pushes rule-transform tasks and child-exploration tasks
// for a single (group, expression) pair. Mirrors Java's AbstractExploreExpression.
type ExploreExprTask struct {
	ReExplore bool
	Phase     PlannerPhase
	Ref       *expressions.Reference
	Expr      expressions.RelationalExpression

	// See ExploreGroupTask.pendingKey. Expression tasks need the same captured
	// identity because memo integration can forward Ref before this task pops.
	pendingKey exploreExprTaskKey
	pending    bool
}

func (t *ExploreExprTask) hasWork(p *Planner) bool {
	if t.Phase != PhasePlanning || t.Ref == nil || t.Expr == nil {
		return true
	}
	// Match-producing transforms schedule their own partition work. Pre-existing
	// matches still need this visit, even when the leaf itself has no rules.
	if len(t.Ref.GetAllPartialMatches()) != 0 {
		return true
	}
	exprIdx, implIdx := p.ruleIndexesForPhase(t.Phase)
	implRules := implIdx.rulesFor(t.Expr)
	if len(t.Expr.GetQuantifiers()) != 0 {
		// Only exact selected children are stable at enqueue time; ordinary
		// singleton groups can still gain implementations before this task pops.
		for _, q := range t.Expr.GetQuantifiers() {
			child := q.GetRangesOver()
			if child == nil || !child.IsPinnedFinal() || len(child.Members()) != 0 {
				return true
			}
			if finals := child.FinalMembers(); len(finals) != 1 || !isPhysical(finals[0]) {
				return true
			}
		}
		if !t.childMatchesAreSettled(p, nil, implRules) {
			return true
		}
	}
	return t.hasRulesWithSettledInputs(p, exprIdx, implRules)
}

func (t *ExploreExprTask) hasRulesWithSettledInputs(p *Planner, exprIdx *ruleIndex[ExpressionRule], implRules []ImplementationRule) bool {
	for _, rule := range exprIdx.rulesFor(t.Expr) {
		if t.shouldPushExpressionRule(p, rule) {
			if _, intermediate := rule.(*MatchIntermediateRule); intermediate && !hasIntermediateMatchCandidate(t.Expr) {
				continue
			}
			return true
		}
	}
	for _, rule := range implRules {
		if t.shouldPushRule(rule) {
			if matcher, ok := rule.Matcher().(matching.InputPredicateMatcher); ok && !matcher.MatchesInputs(t.Expr) {
				continue
			}
			return true
		}
	}
	return false
}

func (t *ExploreExprTask) shouldPushExpressionRule(p *Planner, rule ExpressionRule) bool {
	if isPredicateUnionRule(rule) || !t.shouldPushRule(rule) {
		return false
	}
	if _, leaf := rule.(*MatchLeafRule); leaf {
		return p.canMatchLeaf(t.Expr)
	}
	return true
}

func (t *ExploreExprTask) Run(ctx context.Context, p *Planner) {
	if ctx.Err() != nil || t.Ref == nil || t.Expr == nil {
		return
	}

	// Root-operator rule selection (Java AbstractRuleSet.getRules): only
	// rules whose matcher can possibly match t.Expr's concrete type get
	// transform tasks — the rest would pop, type-assert, and fail anyway.
	exprIdx, implIdx := p.ruleIndexesForPhase(t.Phase)
	exprRules := exprIdx.rulesFor(t.Expr)
	implRules := implIdx.rulesFor(t.Expr)
	if err := t.completeRulelessInput(ctx, p, implRules); err != nil {
		p.capErr = err
		return
	}
	// Everything pushed before child exploration is a dependent batch: it may
	// only run after every child group has reached its pending exploration.
	dependentFloor := len(p.stack)

	// 1. Push match-partition rules (fire LAST — deepest on LIFO).
	// Data access generation from PartialMatches.
	if t.Phase == PhasePlanning {
		p.pushDataAccessTasks(t.Ref, t.Expr)
	}

	// 2. Push non-preorder implementation rules.
	// Skip FinalizeExpressionsRule for expressions already in finals.
	for i := len(implRules) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return
		}
		rule := implRules[i]
		if isPreOrderRule(rule) || isPrunedInputsRule(rule) || !t.shouldPushRule(rule) {
			continue
		}
		if _, ok := rule.(*FinalizeExpressionsRule); ok {
			if isFinalMember(t.Ref, t.Expr) {
				continue
			}
		}
		if matcher, ok := rule.Matcher().(matching.InputPredicateMatcher); ok &&
			!matcher.MatchesInputs(t.Expr) && t.inputsAreSettled(p, exprRules, implRules[:i], implRules) {
			continue
		}
		p.push(&TransformImplTask{Phase: t.Phase, Ref: t.Ref, Expr: t.Expr, Rule: rule})
	}

	// 3. Push non-preorder expression rules.
	for i := len(exprRules) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return
		}
		if !t.shouldPushExpressionRule(p, exprRules[i]) {
			continue
		}
		if _, intermediate := exprRules[i].(*MatchIntermediateRule); intermediate &&
			t.childMatchesAreSettled(p, exprRules[:i], implRules) && !hasIntermediateMatchCandidate(t.Expr) {
			continue
		}
		p.push(&TransformExprTask{Phase: t.Phase, Ref: t.Ref, Expr: t.Expr, Rule: exprRules[i]})
	}

	// 4. Schedule every child exploration before the dependent batch. When a
	// matching task is already pending deeper in the LIFO stack, move the batch
	// behind that task rather than either running the parent early or minting a
	// duplicate exploration task.
	childRefs := make([]*expressions.Reference, 0, len(t.Expr.GetQuantifiers()))
	for _, q := range t.Expr.GetQuantifiers() {
		if ctx.Err() != nil {
			return
		}
		if childRef := q.GetRangesOver(); childRef != nil {
			childRefs = append(childRefs, childRef)
		}
	}
	p.scheduleExploreGroupsBeforeBatch(t.Phase, childRefs, dependentFloor)

	// 5. Push preorder implementation rules (fire FIRST — topmost on LIFO).
	preorder := t.preOrderRules(p, implRules)
	for i := len(preorder) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return
		}
		p.push(&TransformImplTask{Phase: t.Phase, Ref: t.Ref, Expr: t.Expr, Rule: preorder[i]})
	}
}

func (t *ExploreExprTask) preOrderRules(p *Planner, implRules []ImplementationRule) []ImplementationRule {
	var result []ImplementationRule
	for _, rule := range implRules {
		if !isPreOrderRule(rule) || isPrunedInputsRule(rule) || !t.shouldPushRule(rule) {
			continue
		}
		// Only an inert prefix is removable: an earlier rule can schedule
		// child work that changes a later rule's source or destination.
		if len(result) == 0 {
			if propagation, ok := rule.(constraintPropagationRule); ok && !propagation.hasConstraintEffect(p.constraintMap, t.Ref, t.Expr) {
				continue
			}
		}
		result = append(result, rule)
	}
	return result
}

// completeRulelessInput completes a physical input batch's ruleless closure
// before admitting parent transforms. The proof is local to this visit; no
// ordinary group becomes pinned.
func (t *ExploreExprTask) completeRulelessInput(ctx context.Context, p *Planner, implRules []ImplementationRule) error {
	qs := t.Expr.GetQuantifiers()
	if t.Phase != PhasePlanning || !isPhysical(t.Expr) || len(qs) == 0 {
		return nil
	}
	if len(t.preOrderRules(p, implRules)) != 0 {
		return nil
	}
	exprIdx, implIdx := p.ruleIndexesForPhase(t.Phase)
	visiting := make(map[*expressions.Reference]bool)
	var order []*expressions.Reference
	var prove func(*expressions.Reference) bool
	proveInputs := func(qs []expressions.Quantifier) bool {
		seen := make(map[*expressions.Reference]bool, len(qs))
		var refs []*expressions.Reference
		for _, q := range qs {
			ref := q.GetRangesOver().Canonical()
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
		// Match the dependency scheduler's reverse first-occurrence order.
		for i := len(refs) - 1; i >= 0; i-- {
			if !prove(refs[i]) {
				return false
			}
		}
		return true
	}
	prove = func(ref *expressions.Reference) bool {
		if ref == nil || ctx.Err() != nil {
			return false
		}
		ref = ref.Canonical()
		if active, seen := visiting[ref]; seen {
			return !active
		}
		visiting[ref] = true
		finals := ref.FinalMembers()
		constraints := ref.ConstraintsMap()
		if ref.Stage() != expressions.StagePlanned || len(ref.Members()) != 0 || len(finals) != 1 ||
			!isPhysical(finals[0]) || constraints.IsExploring() {
			return false
		}
		if constraints.IsExplored() {
			visiting[ref] = false
			return true
		}
		if ref.IsPinnedFinal() || len(ref.GetAllPartialMatches()) != 0 {
			return false
		}
		expr := finals[0]
		if !proveInputs(expr.GetQuantifiers()) {
			return false
		}
		explore := &ExploreExprTask{Phase: t.Phase, Ref: ref, Expr: expr}
		if explore.hasRulesWithSettledInputs(p, exprIdx, implIdx.rulesFor(expr)) {
			return false
		}
		if _, err := ordinalInputRequirementsOf(expr); err != nil {
			return false
		}
		visiting[ref] = false
		order = append(order, ref)
		return true
	}
	if !proveInputs(qs) || p.hasPendingInputWork(visiting) {
		return nil
	}
	for _, ref := range order {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		group := &ExploreGroupTask{Phase: t.Phase, Ref: ref}
		completed, err := group.completeRulelessGroup(ctx, p)
		if err != nil || !completed {
			return err
		}
		ref.StartExploration()
		ref.CommitExploration()
		computeRefPlanProperties(ref)
	}
	return nil
}

// Only the first rule over already explored children can use their current
// matches: neither a preorder rule nor a pending child batch may run first.
func (t *ExploreExprTask) childMatchesAreSettled(p *Planner, earlier []ExpressionRule, implRules []ImplementationRule) bool {
	for _, rule := range earlier {
		if t.shouldPushExpressionRule(p, rule) {
			return false
		}
	}
	if len(t.preOrderRules(p, implRules)) != 0 {
		return false
	}
	for _, q := range t.Expr.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		ref = ref.Canonical()
		constraints := ref.ConstraintsMap()
		if ref.Stage().Precedes(t.Phase.TargetStage()) || !constraints.IsExplored() || constraints.IsExploring() {
			return false
		}
		for pending := range p.pendingExploreGroups {
			if pending.phase == t.Phase && pending.ref.Canonical() == ref {
				return false
			}
		}
		for pending := range p.pendingDataAccess {
			if pending.Canonical() == ref {
				return false
			}
		}
	}
	return true
}

// Input patterns can be rejected before enqueueing only if every preceding
// transformation is absent, including matching and preorder constraint pushes.
func (t *ExploreExprTask) inputsAreSettled(p *Planner, exprRules []ExpressionRule, earlier, implRules []ImplementationRule) bool {
	if t.Phase != PhasePlanning || !t.childMatchesAreSettled(p, nil, implRules) {
		return false
	}
	for _, rule := range earlier {
		if !isPreOrderRule(rule) && t.shouldPushRule(rule) {
			return false
		}
	}
	for _, rule := range exprRules {
		if !t.shouldPushExpressionRule(p, rule) {
			continue
		}
		if _, intermediate := rule.(*MatchIntermediateRule); intermediate && !hasIntermediateMatchCandidate(t.Expr) {
			continue
		}
		return false
	}
	return true
}

func (t *ExploreExprTask) shouldPushRule(rule matcherHaver) bool {
	if matcher, ok := rule.Matcher().(matching.RootPredicateMatcher); ok && !matcher.MatchesRoot(t.Expr) {
		return false
	}
	if !t.ReExplore {
		return true
	}
	// Java's AbstractCascadesRule defaults to no constraint dependencies, so a
	// re-exploration re-queues a rule only when it declares a constraint pushed
	// since the group's last committed exploration (CascadesPlanner.java:956-970);
	// a member that arrived after exploration began is forced instead
	// (Reference.TakeForcedExploration, Java's ExploreExpression). Each rule that reads a
	// planner constraint declares it (ConstraintDependencies, RFC-257 WS-F D2).
	var deps []any
	if dependent, ok := rule.(interface{ ConstraintDependencies() []any }); ok {
		deps = dependent.ConstraintDependencies()
	}
	return !t.Ref.ConstraintsMap().IsExploredForAttributes(deps)
}
