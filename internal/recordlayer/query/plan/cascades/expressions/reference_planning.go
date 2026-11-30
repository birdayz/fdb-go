// Portions derived from FoundationDB Record Layer (Reference.java,
// RelationalExpression.java, PlannerStage.java),
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expressions

import "slices"

// Winner returns the OPTIMIZE-chosen cheapest plan for this group, or
// nil if none has been stored.
func (r *Reference) Winner() RelationalExpression {
	return r.Canonical().winner
}

// SetWinner stores the OPTIMIZE-chosen cheapest plan for this group.
func (r *Reference) SetWinner(expr RelationalExpression) {
	r.Canonical().winner = expr
}

// ClearWinners removes the stored winner. Used by advancePlannerStage
// to discard EXPLORE-phase winners before PLANNING.
func (r *Reference) ClearWinners() {
	r.Canonical().winner = nil
}

// HasWinner reports whether a winner has been stored.
func (r *Reference) HasWinner() bool {
	return r.Canonical().winner != nil
}

// HasWinnersOrMatches reports whether this Reference carries any
// PLANNING-phase bookkeeping (winners or partial matches). Used by the
// REWRITING Memo.merge as a scope tripwire: it folds neither (PLANNING
// merges go through AbsorbPlanningState).
func (r *Reference) HasWinnersOrMatches() bool {
	r = r.Canonical()
	return r.winner != nil || len(r.partialMatchMap) > 0
}

// MarkForcedExploration records that e's next exploration runs every rule.
func (r *Reference) MarkForcedExploration(e RelationalExpression) {
	r = r.Canonical()
	if r.forced == nil {
		r.forced = make(map[RelationalExpression]struct{})
	}
	r.forced[e] = struct{}{}
}

// TakeForcedExploration reports whether e's exploration is forced, and
// clears the mark: one forced exploration per arrival.
func (r *Reference) TakeForcedExploration(e RelationalExpression) bool {
	r = r.Canonical()
	if _, ok := r.forced[e]; !ok {
		return false
	}
	delete(r.forced, e)
	return true
}

// ConstraintsMap returns the Reference's tick/watermark constraint map
// (lazily allocated). Canonical-forwarding like every other accessor.
func (r *Reference) ConstraintsMap() *ConstraintsMap {
	r = r.Canonical()
	if r.constraintsMap == nil {
		r.constraintsMap = NewConstraintsMap()
	}
	return r.constraintsMap
}

// AdvancePlannerStage transitions this Reference to a new planner stage.
// Clears exploratory members, promotes final members as the new
// exploratory seed, clears finals and plan properties, resets
// exploration state. PartialMatchMap is preserved (data access rules
// consume it in PLANNING). Mirrors Java's advancePlannerStageUnchecked.
func (r *Reference) AdvancePlannerStage(newStage PlannerStage) {
	r = r.Canonical()
	r.plannerStage = newStage
	r.members = slices.Clone(r.finalMembers)
	r.finalMembers = nil
	r.memberVersion++
	r.memberLayout++
	bumpCorrelationEpoch()
	r.planProperties = nil
	r.explState = explorationNever
	r.explRounds = 0
	r.winner = nil
	if r.constraintsMap != nil {
		r.constraintsMap.AdvancePlannerStage()
	}
}

// Stage returns the current planner stage.
func (r *Reference) Stage() PlannerStage { r = r.Canonical(); return r.plannerStage }

// IsPinnedFinal reports whether this reference is an exact physical child
// selection rather than an ordinary equivalence group.
func (r *Reference) IsPinnedFinal() bool {
	r = canonicalReferenceReadOnly(r)
	return r != nil && r.pinnedFinal
}

// AdvanceStagePreservingMembers sets a reference's stage at CONSTRUCTION,
// keeping both member lanes as they are and resetting the per-stage
// exploration bookkeeping: a reference built directly at a stage (the memo's
// referenceOfAt, test fixtures). It is never a planner crossing: the planner
// crosses a group only through AdvancePlannerStage, which requires exactly
// one final (Java's Reference.advancePlannerStage), so no unfinalized or
// unpruned group carries its members into the next stage.
//
// Mirrors AdvancePlannerStage's reset EXCEPT the finals→members promotion and
// the member wipe. Members, partial matches, and forwarding are untouched.
func (r *Reference) AdvanceStagePreservingMembers(newStage PlannerStage) {
	r = r.Canonical()
	r.plannerStage = newStage
	// A prepared member lane is phase-sensitive: committing an exploratory
	// intent after this transition could publish it into the wrong phase. Make
	// the transition conflict with every earlier admission view even though it
	// deliberately preserves the member slices.
	r.memberVersion++
	r.memberLayout++
	bumpCorrelationEpoch()
	r.planProperties = nil
	r.explState = explorationNever
	r.explRounds = 0
	r.winner = nil
	if r.constraintsMap != nil {
		r.constraintsMap.AdvancePlannerStage()
	}
}

// NeedsExploration is Java Reference.needsExploration: EPOCH-driven
// (RFC-181 WS-P stage (b) — the convergence handover). A Reference
// needs exploration when it has never been explored, or when it is
// between rounds with constraint pushes newer than the last round's
// goal. Member growth no longer drives group re-rounds: every insert
// site pushes its new expression's exploration tasks directly (Java
// executeRuleCall), so the group loop re-runs only on epoch signals.
func (r *Reference) NeedsExploration() bool {
	r = r.Canonical()
	if r.constraintsMap == nil {
		// Never explored, never pushed: the fresh-group first visit.
		return r.explState == explorationNever
	}
	if r.constraintsMap.HasNeverBeenExplored() && !r.constraintsMap.IsExploring() {
		return true
	}
	return r.constraintsMap.NeedsExploration()
}

// StartExploration marks exploration as in-progress and records the
// current exploratory member count for convergence detection.
func (r *Reference) StartExploration() {
	r = r.Canonical()
	r.explState = explorationInProgress
	r.explRounds++
	r.ConstraintsMap().StartExploration()
}

// ExplRounds returns how many exploration rounds have been started.
func (r *Reference) ExplRounds() int { r = r.Canonical(); return r.explRounds }

// CommitExploration marks exploration as converged.
func (r *Reference) CommitExploration() {
	r = r.Canonical()
	r.explState = explorationDone
	r.ConstraintsMap().CommitExploration()
}

// GetPlanProperties returns the planner-phase property map stored on this Reference.
func (r *Reference) GetPlanProperties() ReferencePlanProperties {
	r = r.Canonical()
	return r.planProperties
}

// SetPlanProperties sets the planner-phase property map on this Reference.
func (r *Reference) SetPlanProperties(m ReferencePlanProperties) {
	r = r.Canonical()
	r.planProperties = m
}

// AddPartialMatch stores a partial match for the given candidate.
// Returns true if newly added. Uses any-typed parameters to avoid
// circular imports (cascades → expressions); the cascades package
// provides typed wrappers. Mirrors Java's
// Reference.addPartialMatchForCandidate.
func (r *Reference) AddPartialMatch(candidate any, match any) bool {
	r = r.Canonical()
	if r.partialMatchMap == nil {
		r.partialMatchMap = make(map[any][]any)
	}
	existing, seen := r.partialMatchMap[candidate]
	for _, e := range existing {
		if e == match {
			return false // already present
		}
	}
	if !seen {
		// First match for this candidate — record its insertion order.
		r.partialMatchOrder = append(r.partialMatchOrder, candidate)
	}
	r.partialMatchMap[candidate] = append(existing, match)
	return true
}

// GetPartialMatchesFor returns all partial matches for the given
// candidate. Mirrors Java's Reference.getPartialMatchesForCandidate.
func (r *Reference) GetPartialMatchesFor(candidate any) []any {
	r = r.Canonical()
	if r.partialMatchMap == nil {
		return nil
	}
	return r.partialMatchMap[candidate]
}

// GetAllPartialMatches returns all partial matches across all
// candidates. Mirrors Java's partialMatchMap.values().
func (r *Reference) GetAllPartialMatches() []any {
	r = r.Canonical()
	if r.partialMatchMap == nil {
		return nil
	}
	var result []any
	// Iterate in insertion order (Java LinkedHashMultimap.values()), not Go's
	// randomised map order, so tie resolution is deterministic.
	for _, candidate := range r.partialMatchOrder {
		result = append(result, r.partialMatchMap[candidate]...)
	}
	return result
}

// GetPartialMatchCandidates returns all candidates that have partial
// matches. Mirrors Java's partialMatchMap.keySet().
func (r *Reference) GetPartialMatchCandidates() []any {
	r = r.Canonical()
	if r.partialMatchMap == nil {
		return nil
	}
	// Insertion order (Java LinkedHashMultimap.keySet()), not Go's randomised map
	// order, so candidate iteration is deterministic.
	result := make([]any, 0, len(r.partialMatchOrder))
	result = append(result, r.partialMatchOrder...)
	return result
}

// saveCorrelationBase keeps r's snapshot as the base later reads extend, before
// members are appended and the cache dropped.
func (r *Reference) saveCorrelationBase() {
	if cached := r.correlatedToCache.Load(); cached != nil && cached.layout == r.memberLayout {
		r.correlationBase.Store(cached)
	}
}

// InvalidateCorrelatedToCache drops the cached correlation set so the
// next GetCorrelatedTo recomputes. Called by Memo.merge up the DAG after
// a merge (RFC-037 §3 step 5). Operates on the canonical Reference.
func (r *Reference) InvalidateCorrelatedToCache() {
	r = r.Canonical()
	r.correlatedToCache.Store(nil)
	r.memberLayout++
	bumpCorrelationEpoch()
}
