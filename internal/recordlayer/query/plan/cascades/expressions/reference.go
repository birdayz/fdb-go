// Portions derived from FoundationDB Record Layer (Reference.java,
// RelationalExpression.java, PlannerStage.java),
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expressions

import (
	"slices"
	"sync/atomic"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// PlannerStage tracks which planner phase has processed a Reference.
type PlannerStage int

const (
	StageInitial   PlannerStage = iota // client-created, no planner transformations
	StageCanonical                     // result of REWRITING phase
	StagePlanned                       // result of PLANNING phase
)

// Precedes returns true if s comes before other in the stage order.
func (s PlannerStage) Precedes(other PlannerStage) bool { return s < other }

// explorationState tracks per-Reference exploration progress within a phase.
type explorationState int

const (
	explorationNever      explorationState = iota // never explored in current phase
	explorationInProgress                         // exploration tasks pushed, not yet converged
	explorationDone                               // exploration converged
)

// ReferencePlanProperties keeps cached properties synchronized with final-member pruning.
type ReferencePlanProperties interface {
	RetainMembers([]RelationalExpression)
}

// Reference is the planner's handle on an equivalence class of
// RelationalExpressions — Cascades' "memo group".
//
// Members holds exploratory expressions (logical rewrites, physical
// wrappers from ExpressionRules). FinalMembers holds final expressions
// (physical plans from ImplementationRules). Mirrors Java's Reference
// which maintains exploratoryMembers and finalMembers as separate sets.
//
// # Cross-group merging (RFC-037)
//
// Two References that are independently created but later discovered to
// be logically equivalent are merged via union-find. The survivor keeps
// its state; the loser sets forwardedTo to the survivor and becomes a
// transparent forwarder: every state-bearing method below resolves the
// receiver to Canonical() at entry, so any pointer to a merged-away
// Reference (held by an in-flight task, a Quantifier, or a binding) reads
// the survivor's state. The raw fields of a forwarded Reference are inert
// but readable; nothing is cleared. See Memo.merge.
//
// Methods that MUST NOT canonicalize: Canonical, ID, IsForwarded, and the
// merge primitive absorb — they operate on the receiver's own identity.
type Reference struct {
	// The member lanes only grow by append; every other change installs a new
	// slice. A lane read once is therefore immutable, which lets an admission
	// view hold it without a copy.
	members      []RelationalExpression
	finalMembers []RelationalExpression
	// forced holds the members that arrived after the group's exploration
	// began (a merge's folded members, an out-of-band insert). The next
	// round explores each with every rule, Java's forceExploration for a
	// newly memoized expression; the others re-run only rules whose
	// declared constraints changed.
	forced map[RelationalExpression]struct{}
	// pinnedFinal marks a deliberately disentangled physical selection. Unlike
	// an ordinary one-member plan group, a pinned reference must not be grown by
	// physical rewrites: its parent was constructed over this exact member.
	pinnedFinal bool

	// These two fields are the transitional prepared-admission checkpoint.
	// The root cascades package freezes the exact RELATION result type before
	// any member hash/equality method is called; the version then proves that
	// the member sets did not change between pure preparation and apply.
	// RFC-232's memostore-backed immutable handle replaces both fields.
	admittedResultType values.ExactTypeHandle
	memberVersion      uint64

	// memberHash memoizes HashCodeWithoutChildren per member.
	//
	// A memo member is IMMUTABLE once admitted, so its hash cannot change — but
	// preparing an admission batch tests every intent against every existing
	// member, so without this the hash of each member is re-derived on every
	// batch, and deriving it walks that member's whole result Value and every
	// predicate through FNV. On a six-way star that walk, plus the garbage it
	// produced, dominated planning time.
	//
	// The memo lives on the Reference rather than on the expression so its
	// lifetime is the memo's: nothing survives the query, and no expression type
	// grows a mutable field that a shallow copy could carry across to a value
	// whose hash inputs differ.
	//
	// Admission and memo lookup use this map in the planner's sequential task
	// loop; unlike flowedType, expression constructors do not access it.
	memberHash map[RelationalExpression]uint64
	// signature caches the members' shapes for memo-equality pruning, keyed
	// by memberVersion like flowedType.
	signature atomic.Pointer[memberSignature]

	// flowedType memoizes GetFlowedObjectType's SUCCESSFUL answer, keyed by
	// memberVersion.
	//
	// That derivation walks every member and snapshots each one's result type
	// through ExactRelationOf, and it is called from inside rule bodies —
	// PartitionBinarySelectRule.tryPartition reaches it per match — so the same
	// unchanged member set was re-snapshotted continuously. On a planner sweep
	// snapshotExactType was 14.7% of samples and thaw a further 5.1%, feeding a
	// GC that was 44% of the run; a CI timeout's stack landed dead inside that
	// recursion.
	//
	// ONLY THE SUCCESS IS CACHED. The failures carry q.alias, and two
	// quantifiers can range over one Reference, so a cached error would report
	// the wrong alias to the second one. Failures are rare and short-circuit
	// the loop anyway, so re-deriving them costs nothing worth having.
	//
	// PUBLISHED AS ONE IMMUTABLE VALUE, not as three plain fields, because a
	// Reference is not private to a goroutine the way a Memo is. Nothing in the
	// planner shares one — the task loop is sequential — but a Reference is an
	// ordinary handle that tests and helpers pass around, and one of them
	// (TestRelationalAliasCompleteness) builds quantifiers over a single shared
	// scanRef from parallel subtests. That was safe until this memo existed:
	// before it, the derivation only READ the member list. Three separate fields
	// made every such reader a writer, and -race caught it intermittently — 4
	// runs in 6 — which is the worst possible way to own a data race.
	//
	// An atomic pointer makes concurrent publication safe for this getter. Two
	// goroutines racing to derive the same answer both store a self-consistent
	// (type, version) pair, so a duplicate derivation is wasted work and never a
	// wrong answer.
	flowedType atomic.Pointer[flowedTypeMemo]

	plannerStage PlannerStage
	explState    explorationState
	// constraintsMap is the Java-style tick/watermark exploration
	// bookkeeping (RFC-181 WS-P stage (a)) — maintained ALONGSIDE the
	// member-count convergence during REWRITING first visits; since
	// stage (b) it DRIVES convergence (NeedsExploration) — member
	// growth no longer re-rounds a group; every insert site pushes its
	// new expression's exploration tasks directly. Lazily allocated.
	constraintsMap *ConstraintsMap
	explRounds     int

	planProperties  ReferencePlanProperties
	partialMatchMap map[any][]any // MatchCandidate → []PartialMatch; typed via cascades helpers
	// partialMatchOrder records candidates in first-insertion order so iteration
	// is deterministic, mirroring Java's insertion-ordered LinkedHashMultimap.
	// Ranging over partialMatchMap directly made equal-cost index ties resolve by
	// Go's randomised map order → 2-3 distinct plans for one query (RFC-164
	// NONDETERMINISM / see RFC-167). The map stays for O(1) lookup; this slice fixes the order.
	partialMatchOrder []any

	// winner is the OPTIMIZE-chosen cheapest physical plan for this
	// group. Ordering-specific selection does NOT live here: a parent
	// with a directional requirement scans the members' derived rich
	// orderings (cascades getWinnerForOrdering), so satisfaction is
	// always judged on the full Value+sort-order representation —
	// never on a name-flattened key that would drop NULL placement
	// and collide distinct values sharing a rendered name.
	winner RelationalExpression

	// Publish a complete, read-only correlation set so concurrent readers of a
	// stable graph cannot race on lazy initialization. A non-nil pointer to an
	// empty map caches the uncorrelated case. Member edits and invalidation
	// remain sequential and must not overlap readers.
	correlatedToCache atomic.Pointer[correlationMemo]
	// memberCorrelations keeps each member's snapshot across membership
	// changes; a snapshot is reused only while every child it read still has
	// the snapshot it read, so adding one member does not recompute the rest.
	memberCorrelations atomic.Pointer[map[RelationalExpression]*correlationMemo]
	// correlationBase is the snapshot before the latest member appends; a read
	// extends it with the appended members instead of revisiting every member.
	// memberLayout counts the member changes other than appends, which
	// invalidate it.
	correlationBase atomic.Pointer[correlationMemo]
	memberLayout    uint64

	// aliasAwareDedups counts how many times the ALIAS-AWARE interning tier
	// (the MemoEqual branch in Insert/InsertFinal, gated to merge
	// re-enumeration selects) collapsed an incoming member that the two
	// alias-IDENTITY tiers did NOT catch — the "extra dedup" the alias-aware
	// tier buys (RFC-077 7.5). Per-Reference (each Plan owns its References),
	// so it is race-free without a global. Summed via Memo.AliasAwareDedups,
	// this count is the shadow of the sub-product-sharing that keeps the
	// join re-enumeration task count off the 29915→60044 blowup.
	aliasAwareDedups int

	// id is a monotonic identity assigned by the Memo on first
	// registration (0 ⇒ never registered, e.g. standalone-test
	// References). Merge picks the lower id as the survivor, giving a
	// deterministic winner independent of map iteration order.
	id uint64

	// forwardedTo is nil for a canonical (live) Reference. When this
	// Reference has been merged into another, forwardedTo points at the
	// survivor and all state access resolves through Canonical().
	forwardedTo *Reference
}

// InitialOf returns a Reference holding the single expression e as its
// only member. The Reference starts at StageCanonical so REWRITING-
// phase exploration doesn't need to advance it.
func InitialOf(e RelationalExpression) *Reference {
	return ExploratoryOfAtStage(e, StageCanonical)
}

// ExploratoryOfAtStage creates a logical group at the memoizing phase's target.
func ExploratoryOfAtStage(e RelationalExpression, stage PlannerStage) *Reference {
	return &Reference{members: []RelationalExpression{e}, plannerStage: stage}
}

// FinalOf returns a Reference holding e as its only FINAL member, at
// StagePlanned — Java's memoizePlan shape (Reference.ofFinalExpressions).
// Used for spine-pinned singletons minted DURING PLANNING: with an empty
// exploratory set and the target stage already reached, no ExploreGroup
// task can explore the singleton and grow it past the pin, and no stage
// advancement can promote-and-clear its finals.
func FinalOf(e RelationalExpression) *Reference {
	return &Reference{finalMembers: []RelationalExpression{e}, plannerStage: StagePlanned}
}

// PinnedFinalOf returns the exact physical-selection shape used by a parent
// alternative that was constructed over one concrete child member. It is
// intentionally distinct from FinalOf: an ordinary singleton plan group may
// still be explored and gain equivalent physical rewrites, while a pinned
// reference is the memo equivalent of baking that child into the parent.
func PinnedFinalOf(e RelationalExpression) *Reference {
	return &Reference{
		finalMembers: []RelationalExpression{e},
		plannerStage: StagePlanned,
		pinnedFinal:  true,
	}
}

// FinalOfAtStage returns a Reference holding e as its only FINAL member at
// the CALLER'S stage, decoupling "which member set" from "which planner
// stage".
//
// FinalOf bundles the two: it is the spine-pin shape, where StagePlanned is
// load-bearing (nothing may explore the singleton past the pin). But
// memoizePlan needs only the first half — a plan belongs in the FINAL set,
// per Java's Reference.ofFinalExpressions — and forcing StagePlanned as a
// side effect changes what ExploreGroupTask does with the reference, which is
// a different decision entirely.
//
// That conflation is why MemoizeFinalExpression still mints via InitialOf and
// lands plans in the EXPLORATORY set despite its name: the only
// final-set constructor available also stamped a stage the caller did not
// intend.
func FinalOfAtStage(e RelationalExpression, stage PlannerStage) *Reference {
	return &Reference{finalMembers: []RelationalExpression{e}, plannerStage: stage}
}

func canonicalReferenceReadOnly(r *Reference) *Reference {
	for r != nil && r.forwardedTo != nil {
		r = r.forwardedTo
	}
	return r
}

// Canonical follows the forwarding chain to the surviving Reference and
// compresses the path so subsequent lookups are O(1). For a live
// (non-forwarded) Reference it returns the receiver unchanged. Safe on
// nil (returns nil). Does NOT recurse into other Reference methods.
func (r *Reference) Canonical() *Reference {
	if r == nil || r.forwardedTo == nil {
		return r
	}
	// Find the root of the forwarding chain.
	root := r.forwardedTo
	for root.forwardedTo != nil {
		root = root.forwardedTo
	}
	// Path compression: point every node on the chain straight at root.
	for r.forwardedTo != root {
		next := r.forwardedTo
		r.forwardedTo = root
		r = next
	}
	return root
}

// ID returns the Reference's Memo-assigned identity (0 if unregistered).
// Does NOT canonicalize — callers comparing identity want this object's id.
func (r *Reference) ID() uint64 { return r.id }

// AssignMemoID sets the Memo identity if not already set. Idempotent;
// intended to be called only by the Memo on first registration.
func (r *Reference) AssignMemoID(id uint64) {
	if r.id == 0 {
		r.id = id
	}
}

// IsForwarded reports whether this Reference has been merged away.
func (r *Reference) IsForwarded() bool { return r.forwardedTo != nil }

// Absorb folds the loser's state into the receiver (the survivor) and
// marks the loser as forwarding to the survivor. The receiver must be
// canonical and distinct from loser; this is enforced by Memo.merge,
// the only intended caller.
//
// Folds exploratory + final members (pointer-preserving — Insert/
// InsertFinal append the same expression pointers, so pointer-identity
// scans elsewhere still find them) and re-arms exploration if genuinely
// new members were added, so the survivor re-explores them. The
// re-explore is bounded by the planner's maxRoundsPerRef backstop.
//
// Does NOT canonicalize either side: it operates on the two raw objects.
func (r *Reference) Absorb(loser *Reference) {
	before := len(r.members)
	for _, m := range loser.members {
		if r.Insert(m) {
			r.MarkForcedExploration(m)
		}
	}
	for _, m := range loser.finalMembers {
		if r.InsertFinal(m) {
			r.MarkForcedExploration(m)
		}
	}
	if len(r.members) > before {
		// New members arrived: re-arm exploration so the survivor
		// explores them under ITS OWN identity (rule bindings and
		// partial matches are (group, expression)-scoped). Bounded by
		// maxRoundsPerRef in the planner. The epoch tick is the same
		// re-arm in the tick/watermark model.
		if r.explState == explorationDone {
			r.explState = explorationInProgress
		}
		r.ConstraintsMap().ReArm()
	}
	// Fold the loser's alias-aware dedup shadow into the survivor. The
	// re-insertions above count only NEW dedups against the survivor's
	// members; the loser's HISTORICAL dedups (members it already suppressed —
	// never appended, so not reinserted here) are a disjoint quantity that
	// would otherwise be discarded when AliasAwareDedups canonicalizes to the
	// survivor, undercounting the shadow-delta metric after a Memo.merge.
	r.aliasAwareDedups += loser.aliasAwareDedups
	if loser.constraintsMap != nil {
		if r.constraintsMap == nil {
			// The survivor never explored, so no rule ever ran on ITS members
			// under its identity, however far the loser got with its own (the
			// loser's queued rule tasks then fail ContainsExactly on the
			// survivor). Take the loser's constraints but not its progress:
			// the survivor's first exploration runs every rule.
			r.constraintsMap = NewConstraintsMap()
			r.constraintsMap.InheritFromOther(loser.constraintsMap)
			r.constraintsMap.ForgetExploration()
		} else {
			// Both sides carry epoch state: fold the loser's constraints
			// in through the REAL per-key lattice combine (registered by
			// the cascades package) — a subsumed fold neither stores nor
			// ticks, exactly like a subsumed push (Java pushProperty).
			for _, k := range loser.constraintsMap.order {
				if e, ok := loser.constraintsMap.entries[k]; ok {
					r.constraintsMap.PushProperty(k, e.property, combineFor(k))
				}
			}
		}
	}
	r.correlatedToCache.Store(nil)
	r.memberLayout++
	bumpCorrelationEpoch()
	loser.forwardedTo = r
}

// AbsorbPlanningState completes a PLANNING merge whose caller already folded
// the loser's members into the receiver through checked admission: the
// loser's partial matches move over in its candidate order, its dedup shadow
// is kept, and it forwards to the receiver. Exploration state is the
// caller's, because only the planner knows which goals each side explored.
// Returns how many partial matches were new to the receiver.
func (r *Reference) AbsorbPlanningState(loser *Reference) int {
	added := 0
	for _, candidate := range loser.partialMatchOrder {
		for _, match := range loser.partialMatchMap[candidate] {
			if r.AddPartialMatch(candidate, match) {
				added++
			}
		}
	}
	r.aliasAwareDedups += loser.aliasAwareDedups
	r.correlatedToCache.Store(nil)
	r.memberLayout++
	bumpCorrelationEpoch()
	loser.forwardedTo = r
	return added
}

// Get returns the (first) member — the convenience accessor for
// single-member References (fresh InitialOf refs, matcher bindings);
// explored multi-member refs are iterated via Members / AllMembers.
// Returns nil if the Reference is empty (defensive; InitialOf never
// constructs one).
func (r *Reference) Get() RelationalExpression {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil
	}
	if len(r.members) == 0 {
		// A finals-only Reference (FinalOf — a spine-pinned singleton) has
		// no exploratory members; its identity for semantic equality and
		// child-cost lookups is the pinned FINAL. Without this fallback two
		// otherwise-identical wrappers over DIFFERENT pinned children both
		// exposed nil children, so SemanticEquals collapsed them and
		// InsertFinal deduplicated a distinct ordered alternative away —
		// and costing treated the pinned subtree as unknown cardinality.
		if len(r.finalMembers) > 0 {
			return r.finalMembers[0]
		}
		return nil
	}
	return r.members[0]
}

// Members returns a defensive copy of the exploratory members.
func (r *Reference) Members() []RelationalExpression {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil
	}
	return append([]RelationalExpression(nil), r.members...)
}

// HasExploratoryMember reports pointer-identity membership in the
// exploratory lane without copying it.
func (r *Reference) HasExploratoryMember(e RelationalExpression) bool {
	r = canonicalReferenceReadOnly(r)
	return r != nil && slices.Contains(r.members, e)
}

// HasFinalMember reports pointer-identity membership in the final lane
// without copying it.
func (r *Reference) HasFinalMember(e RelationalExpression) bool {
	r = canonicalReferenceReadOnly(r)
	return r != nil && slices.Contains(r.finalMembers, e)
}

// AllMembers returns all members of this Reference — both exploratory
// and final. Mirrors Java's getAllMembers() which unions the two sets.
func (r *Reference) AllMembers() []RelationalExpression {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil
	}
	all := make([]RelationalExpression, 0, len(r.members)+len(r.finalMembers))
	all = append(all, r.members...)
	all = append(all, r.finalMembers...)
	return all
}

// ResultType returns the exact stored RELATION result type for a group that
// has crossed checked root admission. Empty, legacy-unadmitted, and forwarded
// invalid reads are errors rather than absence. Type() thaws a fresh graph, so
// callers cannot mutate the Reference's identity.
func (r *Reference) ResultType() (values.Type, error) {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil, &values.ResolutionError{ErrorCode: values.MemoInvalidHandle, Path: "memo.reference", Detail: "Reference is nil"}
	}
	if len(r.members)+len(r.finalMembers) == 0 {
		return nil, &values.ResolutionError{ErrorCode: values.MemoEmptyReference, Path: "memo.reference", Detail: "Reference has no members"}
	}
	exact, ok := values.AsExactTypeHandle(r.admittedResultType)
	if !ok || exact == nil {
		return nil, &values.ResolutionError{ErrorCode: values.MemoInvalidHandle, Path: "memo.resultType", Detail: "Reference has not crossed checked result-type admission"}
	}
	return exact.Type(), nil
}

// GetBest returns the cheapest member of this Reference under the
// `less` comparator. Equivalent to Java's `Reference.get(comparator)`
// — the cost-driven extraction step.
//
// Returns nil if the Reference is empty. If multiple members are
// tied at the comparator's minimum, returns the FIRST such member
// (determinism — the comparator must be a total order on Cost; ties
// at Cost.Total + Cost.Cardinality break by insertion order). Single-
// member References return that member without invoking `less`.
//
// `less` must NOT be nil.
func (r *Reference) GetBest(less func(a, b RelationalExpression) bool) RelationalExpression {
	all := r.AllMembers()
	if len(all) == 0 {
		return nil
	}
	best := all[0]
	for _, m := range all[1:] {
		if less(m, best) {
			best = m
		}
	}
	return best
}

// MemberVersion identifies the current exploratory/final population. A cached
// dependency must also check canonical identity, since forwarding can change it.
func (r *Reference) MemberVersion() uint64 {
	return r.Canonical().memberVersion
}
