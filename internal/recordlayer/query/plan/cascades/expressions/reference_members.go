// Portions derived from FoundationDB Record Layer (Reference.java,
// RelationalExpression.java, PlannerStage.java),
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expressions

import "iter"

// RemoveExploratoryMember drops e from the exploratory members — the memo
// removing a duplicate that a merge made of two members of one group. Tasks
// still holding e skip it through ContainsExactly.
func (r *Reference) RemoveExploratoryMember(e RelationalExpression) bool {
	r = r.Canonical()
	for i, member := range r.members {
		if member != e {
			continue
		}
		r.members = append(r.members[:i:i], r.members[i+1:]...)
		delete(r.memberHash, e)
		r.memberVersion++
		r.memberLayout++
		bumpCorrelationEpoch()
		r.correlatedToCache.Store(nil)
		return true
	}
	return false
}

// MembersWithHash iterates exploratory members without copying their slice.
// Like MemberHash, it requires the owning planner's sequential task loop;
// membership must not change during iteration.
func (r *Reference) MembersWithHash(hash uint64) iter.Seq[RelationalExpression] {
	return func(yield func(RelationalExpression) bool) {
		ref := canonicalReferenceReadOnly(r)
		if ref == nil || !ref.memberSignature().hasExploratoryHash(hash) {
			return
		}
		for _, member := range ref.members {
			if ref.MemberHash(member) == hash && !yield(member) {
				return
			}
		}
	}
}

// AliasAwareDedups returns how many incoming members this Reference collapsed
// via the alias-aware interning tier (the extra dedup beyond alias-identity).
// A regression test sums this across the memo to bound the join
// re-enumeration task count.
func (r *Reference) AliasAwareDedups() int {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return 0
	}
	return r.aliasAwareDedups
}

// Insert adds e to the equivalence class if no existing member already
// matches. Returns true if the member was inserted, false if a duplicate
// was found.
//
// Dedup contract — four-tier:
//
//  1. Fast path: EqualsWithoutChildren on the local node + pointer-
//     identity on every Quantifier's child Reference. Hits when a
//     rule yields output that reuses the input's existing Quantifiers
//     (the pattern most rules follow). O(1) check.
//  2. SemanticEquals walk (recursive structural match with alias-aware
//     child comparison, under the EmptyAliasMap = alias-IDENTITY at the
//     top level). Catches the case where a rule yields output wrapping a
//     FRESH Reference whose held expression is structurally equivalent to
//     an existing member's child Reference. Without this, rules like
//     PushFilterThroughDistinctRule would non-terminate. Gated on
//     hash equality (HashCodeWithoutChildren) for early-exit on
//     non-matching shapes — the HashConsistency invariant
//     (FuzzSemanticEquals_Properties) guarantees SemanticEquals can
//     only return true when local hashes agree.
//  3. MemoEqual (alias-AWARE): members equal up to a consistent
//     quantifier-alias renaming are one member (RFC-039/077). Tiers 1–2
//     are alias-identity, so a rule yielding an alternative that differs
//     only in a fresh quantifier alias would slip past them; this tier
//     interns it, matching memoizeNonLeaf's child interning and Java's
//     containsInMemo. Strictly additive — never dedups less than 1–2.
//  4. ExactReplica: any expression equal up to a renaming of planner merge
//     aliases, which nothing outside the expression can name.
//
// Soundness of the fallback: SemanticEquals's recursion compares
// child-Reference contents structurally with alias-aware AliasMap
// composition. Two Filters over scanA-References with structurally-
// equal scans ARE equivalent — they hold the same row stream,
// even if the Reference pointers differ. The doc comment's earlier
// "different inner row streams" warning was about cross-scan
// false-equivalence (different record types) — SemanticEquals
// correctly distinguishes those via EqualsWithoutChildren on the
// scan node info. Cross-Reference merging (RFC-037) generalises this
// further: when an equivalent member already lives in a *different*
// Reference, Memo.merge collapses the two groups.
func (r *Reference) Insert(e RelationalExpression) bool {
	r = r.Canonical()
	if e == nil {
		panic("Reference.Insert: nil expression")
	}
	eHash := e.HashCodeWithoutChildren()
	// e is invariant across the loop, so resolve the alias-aware opt-in once
	// (hoisted out of the hot inner loop — avoids a type-switch + virtual call
	// per member). See the alias-aware tier below.
	aliasAware := InternsAliasAware(e)
	mergeAliased := !aliasAware && bindsMergeAlias(e)
	for _, m := range r.members {
		// Every tier below needs equal node hashes: node equality implies them
		// (the HashConsistency invariant, pinned in fuzz), and a hash is
		// memoized while node equality is not.
		if r.MemberHash(m) != eHash {
			continue
		}
		// Fast path: pointer-identity on child References + local
		// EqualsWithoutChildren. Hits when a rule yields output that
		// reuses the input's existing Quantifiers (the pattern most
		// rules follow).
		if m.EqualsWithoutChildren(e, EmptyAliasMap()) && sameChildReferences(m, e) {
			return false
		}
		// Fallback: full SemanticEquals walk. Catches the case where a
		// rule yields output wrapping a fresh Reference whose held
		// expression IS structurally equal to an existing member's
		// child Reference. Without this fallback, rules like
		// PushFilterThroughDistinctRule would non-terminate (each fire
		// adds a fresh-Reference duplicate). SemanticEquals is O(tree
		// size) but only walks when the pointer-identity fast path
		// misses AND the local hash matches — non-matching hashes prove
		// inequality without the deep walk (HashCodeWithoutChildren
		// must agree when SemanticEquals returns true at the top
		// level, by HashConsistency invariant pinned in fuzz).
		if r.MemberHash(m) == eHash && m.EqualsWithoutChildren(e, EmptyAliasMap()) && MemoEqualWithHashes(m, e, eHash, eHash) {
			return false
		}
		// Alias-aware tier (RFC-077 7.5), GATED to expressions that opt in via
		// InternsAliasAware (merge selects and local filter bindings — see
		// SelectExpression.InternsAliasAware). Two such members equal up to a
		// CONSISTENT quantifier-alias renaming are the same memo member: MemoEqual
		// builds the node's own quantifier-alias map (RFC-039) and compares under
		// it, exactly as memoizeNonLeaf already does for child interning and as
		// Java's Reference.containsInMemo does for insert. The two tiers above are
		// alias-IDENTITY only (EmptyAliasMap), so a re-enumeration that wraps a
		// shared merge sub-product under a fresh uniqueId merge quantifier would
		// otherwise add a duplicate member and re-explore it per path (super-linear
		// blowup with join arity). The gate confines this to planner-internal merge
		// aliases — expressions whose aliases external consumers resolve by identity
		// keep alias-IDENTITY dedup. Added (not substituted), so it can only ever
		// dedup MORE, never less, than the alias-identity tiers — termination holds.
		// Hash pre-filter mirrors tier 2: MemoEqual also hash-guards internally, but
		// the explicit guard keeps the early-exit symmetric across tiers and cheap if
		// an opt-in type's hash is not alias-invariant.
		if aliasAware && r.MemberHash(m) == eHash && MemoEqualWithHashes(m, e, eHash, eHash) {
			r.aliasAwareDedups++
			return false
		}
		// A planner merge alias has no consumer outside its expression, so a
		// twin differing only in one is the same member (ExactReplica).
		if mergeAliased && r.MemberHash(m) == eHash && ExactReplica(m, e) {
			return false
		}
	}
	r.members = append(r.members, e)
	// A winner is a choice over the member set that existed when OptimizeGroup
	// stamped it. Growing that set invalidates the choice: implementation and
	// data-access rules can publish a cheaper alternative after an earlier
	// OptimizeGroup task has run. Leaving the old winner installed makes every
	// winner-first consumer (plan construction, ordering lookup, extraction)
	// permanently prefer the earlier member and turns task order into plan
	// quality. Duplicate insertions do not mutate the set and therefore keep the
	// existing winner.
	r.winner = nil
	// A direct legacy insertion did not cross the root registry. Never retain
	// stale exact authority across it; the next prepared ingress re-admits the
	// complete group before hashing.
	r.admittedResultType = nil
	r.memberVersion++
	bumpCorrelationEpoch()
	r.saveCorrelationBase()
	r.correlatedToCache.Store(nil)
	return true
}

// aliasAwareInterner is implemented by expressions whose quantifier aliases are
// planner-internal (no external consumer resolves them by identity), so they
// intern ALIAS-AWARE in Insert/InsertFinal. See SelectExpression.InternsAliasAware
// (RFC-077 7.5). Merge selects and filters with local bindings opt in.
type aliasAwareInterner interface{ InternsAliasAware() bool }

// InternsAliasAware reports whether e opts into the ALIAS-AWARE memo-interning
// tier (RFC-077 7.5): true only for expressions whose quantifier aliases are
// planner-internal (merge selects and local filter bindings — see
// SelectExpression.InternsAliasAware). Exported so every site that runs
// MemoEqual across expressions NOT already known to be the same memo member —
// not just Insert/InsertFinal — gates identically. Reference.Insert /
// InsertFinal collapse MEMBERS within one group; Memo.findEquivalentRef (in
// package cascades) decides whether to merge two DIFFERENT groups — both
// widen memo equivalence beyond alias-identity and both hit the same landmine
// documented on SelectExpression.InternsAliasAware if left ungated: a
// non-opted-in expression's alias-renamed twin can survive as the sole member
// of a merged/collapsed group, orphaning any external structure (Go's
// identity-based column resolution) that resolved through the discarded
// alias.
func InternsAliasAware(e RelationalExpression) bool {
	aware := false
	if interner, ok := e.(aliasAwareInterner); ok {
		aware = interner.InternsAliasAware()
	}
	if disableAliasAwareInterning {
		aware = false // test-only alias-identity baseline (shadow-delta pin)
	}
	return aware
}

// disableAliasAwareInterning is a TEST-ONLY switch that suppresses the
// alias-aware interning tier, so a corpus can be planned in the
// alias-IDENTITY baseline to recover the pre-interning member population.
// It is read in Insert/InsertFinal's hot path but only ever WRITTEN by a
// NON-PARALLEL test: Go runs non-parallel tests sequentially, before the parallel
// phase, with a happens-before barrier between the phases, so a plain bool is
// race-free (the write is never concurrent with a read). The same
// non-parallel test-only global-flag discipline is used for other
// planner test switches.
//
// The non-parallel constraint is enforced by -race, NOT just convention: adding
// t.Parallel() to the setter's caller makes the write concurrent with a hot-path
// read, which -race reports — so a regression is loud, not silent. The clean
// removal (thread the flag through per-Memo state, as mergeAliasCounter does, so
// no global is read in Insert at all) is tracked in TODO.md as a follow-up; it
// is deferred because Reference.Insert has no Memo handle today.
var disableAliasAwareInterning bool

// SetDisableAliasAwareInterning toggles the alias-identity baseline mode. MUST
// be called only from a NON-PARALLEL test and reset via defer (see the var doc).
func SetDisableAliasAwareInterning(v bool) { disableAliasAwareInterning = v }

// FinalMembers returns PLANNING-phase physical plans. Empty until
// implementation rules or data access generation populate it.
func (r *Reference) FinalMembers() []RelationalExpression {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil
	}
	return append([]RelationalExpression(nil), r.finalMembers...)
}

// InsertFinal adds e to the finalMembers set only. Does NOT add to
// exploratory members. Mirrors Java's Reference.insertFinalExpression.
func (r *Reference) InsertFinal(e RelationalExpression) bool {
	var comparison MemoComparison
	return r.insertFinal(e, &comparison, false)
}

// FinalsOfAtStage is a Reference over members as finals, each admitted as
// InsertFinal admits it, at stage; pinned makes a single member a pinned final.
// Nothing can read the new Reference while it is built, so its insertions
// share one comparison and move no correlation epoch.
func FinalsOfAtStage(members []RelationalExpression, stage PlannerStage, pinned bool) *Reference {
	if len(members) == 0 {
		return nil
	}
	var r *Reference
	if pinned && len(members) == 1 {
		r = PinnedFinalOf(members[0])
	} else {
		r = FinalOfAtStage(members[0], stage)
	}
	var comparison MemoComparison
	for _, m := range members[1:] {
		r.insertFinal(m, &comparison, true)
	}
	return r
}

// insertFinal is InsertFinal comparing through comparison, which must not
// outlive a graph change other than r's own appends. A fresh r, which no
// other Reference ranges over, needs no correlation epoch bump.
func (r *Reference) insertFinal(e RelationalExpression, comparison *MemoComparison, fresh bool) bool {
	r = r.Canonical()
	if e == nil {
		panic("Reference.InsertFinal: nil expression")
	}
	eHash := e.HashCodeWithoutChildren()
	// Resolve the alias-aware opt-in once (hoisted out of the loop) — see Insert.
	aliasAware := InternsAliasAware(e)
	mergeAliased := !aliasAware && bindsMergeAlias(e)
	for _, m := range r.finalMembers {
		// Every tier needs equal node hashes; see Insert.
		if r.MemberHash(m) != eHash {
			continue
		}
		if m.EqualsWithoutChildren(e, EmptyAliasMap()) && (sameChildReferences(m, e) || comparison.MemberEqual(r, m, e, eHash)) {
			return false
		}
		// Alias-aware tier (GATED) — see Insert. finalMembers intern the same way
		// (RFC-077 7.5); the PLANNING yield path inserts into BOTH member sets, so
		// both must dedup alias-aware or the merge re-enumeration's physical
		// alternatives duplicate under fresh merge-quantifier aliases.
		if aliasAware && comparison.MemberEqual(r, m, e, eHash) {
			r.aliasAwareDedups++
			return false
		}
		if mergeAliased && ExactReplica(m, e) {
			return false
		}
	}
	r.finalMembers = append(r.finalMembers, e)
	// See Insert: the previously stamped winner was computed over a smaller
	// physical candidate set and is no longer authoritative.
	r.winner = nil
	r.admittedResultType = nil
	r.memberVersion++
	if !fresh {
		bumpCorrelationEpoch()
		r.saveCorrelationBase()
	}
	r.correlatedToCache.Store(nil)
	return true
}

// ContainsExactly returns true if expr is a member of this Reference
// (by pointer identity). Used by transform tasks to skip rules on
// expressions that have been removed or replaced.
func (r *Reference) ContainsExactly(expr RelationalExpression) bool {
	r = r.Canonical()
	for _, m := range r.members {
		if m == expr {
			return true
		}
	}
	for _, m := range r.finalMembers {
		if m == expr {
			return true
		}
	}
	return false
}

// PruneWith replaces final members with the single best expression.
// Mirrors Java's Reference.pruneWith.
func (r *Reference) PruneWith(expr RelationalExpression) {
	r = r.Canonical()
	r.finalMembers = []RelationalExpression{expr}
	if r.planProperties != nil {
		r.planProperties.RetainMembers(r.finalMembers)
	}
	r.winner = nil
	r.memberVersion++
	r.memberLayout++
	bumpCorrelationEpoch()
}

// PruneToSet keeps exactly the final members present in `keep` (by
// identity), preserving their existing order, and drops the rest.
// Exploratory members are untouched — same contract as PruneWith.
func (r *Reference) PruneToSet(keep map[RelationalExpression]struct{}) {
	r = r.Canonical()
	kept := make([]RelationalExpression, 0, len(r.finalMembers))
	for _, m := range r.finalMembers {
		if _, ok := keep[m]; ok {
			kept = append(kept, m)
		}
	}
	r.finalMembers = kept
	if r.planProperties != nil {
		r.planProperties.RetainMembers(r.finalMembers)
	}
	r.winner = nil
	r.memberVersion++
	r.memberLayout++
	bumpCorrelationEpoch()
}

// ClearFinalMembers removes all final members.
func (r *Reference) ClearFinalMembers() {
	r = r.Canonical()
	r.finalMembers = nil
	if r.planProperties != nil {
		r.planProperties.RetainMembers(nil)
	}
	r.winner = nil
	r.memberVersion++
	r.memberLayout++
	bumpCorrelationEpoch()
}

// sameChildReferences returns true if a and b have the same
// Quantifier count AND every Quantifier's Reference resolves to the
// same canonical Reference on both sides. Used by Reference.Insert as
// the second clause of the dedup contract. Comparison is via
// GetRangesOver (which resolves forwarding read-only), so a merged-away child
// and its survivor compare equal without mutating topology during comparison.
func sameChildReferences(a, b RelationalExpression) bool {
	return preparedSameChildReferences(a, b)
}
