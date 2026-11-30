// Portions derived from FoundationDB Record Layer (Reference.java,
// RelationalExpression.java, PlannerStage.java),
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expressions

import (
	"bytes"
	"slices"
	"sync/atomic"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ReferenceMemberSet identifies one of the two separately interned member
// lanes. It is intentionally smaller than planner stage: exploratory/final is
// member placement, while stage records planner progress.
type ReferenceMemberSet uint8

const (
	ReferenceExploratoryMembers ReferenceMemberSet = iota + 1
	ReferenceFinalMembers
)

// ReferenceAdmissionView is an immutable, defensive snapshot used by the
// RFC-232 transitional prepared-commit boundary. Its fields stay private so an
// apply can exact-recognize the view and tie it to the Reference/version from
// which it was read.
type ReferenceAdmissionView struct {
	reference   *Reference
	version     uint64
	resultType  values.ExactTypeHandle
	exploratory []RelationalExpression
	final       []RelationalExpression
}

// AdmissionView returns one defensive view without compressing a forwarded
// Reference chain. Avoiding path compression matters on a failed preparation:
// even memo topology and lazy forwarding caches must remain unchanged.
func (r *Reference) AdmissionView() *ReferenceAdmissionView {
	r = canonicalReferenceReadOnly(r)
	if r == nil {
		return nil
	}
	return &ReferenceAdmissionView{
		reference:   r,
		version:     r.memberVersion,
		resultType:  r.admittedResultType,
		exploratory: slices.Clip(r.members),
		final:       slices.Clip(r.finalMembers),
	}
}

// Members returns a defensive copy of the requested member lane.
func (v *ReferenceAdmissionView) Members(set ReferenceMemberSet) []RelationalExpression {
	if v == nil {
		return nil
	}
	switch set {
	case ReferenceExploratoryMembers:
		return append([]RelationalExpression(nil), v.exploratory...)
	case ReferenceFinalMembers:
		return append([]RelationalExpression(nil), v.final...)
	default:
		return nil
	}
}

// ResultType returns the immutable exact RELATION type already stored for this
// group, or nil while a legacy-created group has not crossed checked admission.
func (v *ReferenceAdmissionView) ResultType() values.ExactTypeHandle {
	if v == nil {
		return nil
	}
	return v.resultType
}

// BorrowedMembers returns the view's own member lane, read-only and clipped
// so an append copies.
func (v *ReferenceAdmissionView) BorrowedMembers(set ReferenceMemberSet) []RelationalExpression {
	if v == nil {
		return nil
	}
	switch set {
	case ReferenceExploratoryMembers:
		return slices.Clip(v.exploratory)
	case ReferenceFinalMembers:
		return slices.Clip(v.final)
	default:
		return nil
	}
}

// ApplyPreparedMemberBatch is the sole transitional method-free member apply
// adapter. The root cascades package first exact-recognizes and freezes the
// complete batch, validates one exact RELATION type, and precomputes dedup. This
// method then verifies the exact view/version and performs only slice/counter
// writes; it invokes no proposed expression method and cannot fail after its
// first mutation.
//
// RFC-232 slice 3 replaces this exported source-gated seam with memostore's
// locked transaction. Keeping it narrow makes that deletion mechanical.
func (r *Reference) ApplyPreparedMemberBatch(
	view *ReferenceAdmissionView,
	relationType values.ExactTypeHandle,
	exploratory []RelationalExpression,
	final []RelationalExpression,
	aliasAwareDedups int,
) error {
	return r.applyPreparedMemberBatch(view, relationType, exploratory, final, aliasAwareDedups, nil)
}

// ApplyPreparedMemberBatch is Reference.ApplyPreparedMemberBatch carrying the
// batch's proof, if it found one, that the new members leave the group's
// correlations unchanged; then no reader above the group needs to revalidate.
func (p *PreparedMemberEquality) ApplyPreparedMemberBatch(
	r *Reference,
	view *ReferenceAdmissionView,
	relationType values.ExactTypeHandle,
	exploratory []RelationalExpression,
	final []RelationalExpression,
	aliasAwareDedups int,
) error {
	return r.applyPreparedMemberBatch(view, relationType, exploratory, final, aliasAwareDedups, p.unchanged)
}

func (r *Reference) applyPreparedMemberBatch(
	view *ReferenceAdmissionView,
	relationType values.ExactTypeHandle,
	exploratory []RelationalExpression,
	final []RelationalExpression,
	aliasAwareDedups int,
	unchanged *unchangedCorrelations,
) error {
	canonical := canonicalReferenceReadOnly(r)
	if canonical == nil || view == nil || view.reference != canonical {
		return &values.ResolutionError{ErrorCode: values.MemoInvalidHandle, Path: "memo.reference", Detail: "prepared view does not belong to Reference"}
	}
	exact, ok := values.AsExactTypeHandle(relationType)
	if !ok || exact == nil {
		return &values.ResolutionError{ErrorCode: values.MemoMissingRelationWrapper, Path: "memo.resultType", Detail: "prepared batch has no exact relation type"}
	}
	inner, relation := exact.RelationInner()
	if !relation || inner == nil {
		return &values.ResolutionError{ErrorCode: values.MemoMissingRelationWrapper, Path: "memo.resultType", Detail: "prepared batch type is not RELATION<T>"}
	}
	if _, doubled := inner.RelationInner(); doubled {
		return &values.ResolutionError{ErrorCode: values.MemoDoubleRelationWrapper, Path: "memo.resultType", Detail: "prepared batch type is RELATION<RELATION<T>>"}
	}
	if canonical.memberVersion != view.version {
		return &values.ResolutionError{ErrorCode: values.MemoBatchConflict, Path: "memo.reference", Detail: "Reference members changed after preparation"}
	}
	if canonical.admittedResultType != nil &&
		!bytes.Equal(canonical.admittedResultType.CanonicalBytes(), exact.CanonicalBytes()) {
		return &values.ResolutionError{ErrorCode: values.MemoResultTypeMismatch, Path: "memo.resultType", Detail: "prepared relation type disagrees with Reference"}
	}
	if aliasAwareDedups < 0 {
		return &values.ResolutionError{ErrorCode: values.MemoBatchConflict, Path: "memo.reference", Detail: "negative alias-aware dedup delta"}
	}
	for _, member := range exploratory {
		if member == nil {
			return &values.ResolutionError{ErrorCode: values.MemoUnsupportedExpression, Path: "memo.member", Detail: "nil exploratory member in prepared batch"}
		}
	}
	for _, member := range final {
		if member == nil {
			return &values.ResolutionError{ErrorCode: values.MemoUnsupportedExpression, Path: "memo.member", Detail: "nil final member in prepared batch"}
		}
	}

	// Everything that can fail is above this line.
	if canonical.admittedResultType != nil && len(exploratory) == 0 && len(final) == 0 && aliasAwareDedups == 0 {
		return nil
	}
	canonical.members = append(canonical.members, exploratory...)
	canonical.finalMembers = append(canonical.finalMembers, final...)
	canonical.aliasAwareDedups += aliasAwareDedups
	canonical.admittedResultType = exact
	canonical.memberVersion++
	if len(exploratory)+len(final) > 0 {
		// Prepared admission is the planner's normal insertion path. A winner
		// ranks the member set that existed when it was stamped; publishing any
		// genuinely new member invalidates that snapshot just as Insert and
		// InsertFinal do.
		canonical.winner = nil
	}
	if !unchanged.install(canonical, view.version) {
		bumpCorrelationEpoch()
		if len(exploratory)+len(final) > 0 {
			canonical.saveCorrelationBase()
			canonical.correlatedToCache.Store(nil)
		}
	}
	return nil
}

// flowedTypeMemo pairs the memoized answer with the member version it was
// derived at, so the two are published and read as ONE value — see the
// flowedType field.
type flowedTypeMemo struct {
	typ     values.Type
	version uint64
	// prototypes cache the QOV prototypes of typ, plain and nullable-widened.
	prototypes [2]atomic.Pointer[values.QOVPrototype]
}

// cachedFlowedType returns the memoized GetFlowedObjectType answer when it was
// derived from the CURRENT member set. Every mutation of the member sets bumps
// memberVersion, so a stale entry cannot be observed.
func (r *Reference) cachedFlowedType() (values.Type, bool) {
	if r == nil {
		return nil, false
	}
	memo := r.flowedType.Load()
	if memo == nil || memo.version != r.memberVersion {
		return nil, false
	}
	return memo.typ, true
}

// cachedFlowedMemo is the flowed-type memo for the current member set, or nil.
func (r *Reference) cachedFlowedMemo() *flowedTypeMemo {
	if r == nil {
		return nil
	}
	if memo := r.flowedType.Load(); memo != nil && memo.version == r.memberVersion {
		return memo
	}
	return nil
}

func (r *Reference) setCachedFlowedType(typ values.Type) {
	if r == nil || typ == nil {
		return
	}
	r.flowedType.Store(&flowedTypeMemo{typ: typ, version: r.memberVersion})
}

// MemberHashes returns HashCodeWithoutChildren for each member, memoized on
// this Reference. See the memberHash field for why the memo is safe and why it
// lives here rather than on the expressions.
func (r *Reference) MemberHashes(members []RelationalExpression) []uint64 {
	if r == nil || len(members) == 0 {
		return nil
	}
	if r.memberHash == nil {
		r.memberHash = make(map[RelationalExpression]uint64, len(members))
	}
	hashes := make([]uint64, len(members))
	for i, m := range members {
		hashes[i] = r.MemberHash(m)
	}
	return hashes
}

// MemberHash memoizes an immutable admitted member's hash. Like MemberHashes,
// it must only be called from the owning planner's sequential task loop.
func (r *Reference) MemberHash(member RelationalExpression) uint64 {
	if cached, ok := r.memberHash[member]; ok {
		return cached
	}
	if r.memberHash == nil {
		r.memberHash = make(map[RelationalExpression]uint64)
	}
	hash := member.HashCodeWithoutChildren()
	r.memberHash[member] = hash
	return hash
}

// PreparedMemberDuplicate runs Reference's three memo-equality tiers without
// mutating a Reference. The root cascades admission boundary calls it only
// after every expression in the complete batch has been exact-recognized and
// result-type checked. It is not itself an admission API: it deliberately
// invokes expression hash/equality methods. Its dedicated equality traversal
// follows forwarding read-only and uses invocation-local correlation state, so
// preparation neither path-compresses child References nor fills shared caches.
//
// aliasAwareOnly reports that only the third tier found the duplicate, so the
// later method-free apply can preserve Reference's diagnostic counter.
func PreparedMemberDuplicate(members []RelationalExpression, e RelationalExpression) (duplicate bool, aliasAwareOnly bool) {
	return PreparedMemberDuplicateWithHashes(members, nil, e)
}

// PreparedMemberDuplicateWithHashes is PreparedMemberDuplicate with the
// members' HashCodeWithoutChildren already computed by the caller. A nil or
// short hashes slice falls back to computing the missing ones, so the two entry
// points cannot disagree about the answer — only about how often the hash is
// derived.
//
// WHY THE CALLER GETS TO HOIST IT. A batch tests every INTENT against every
// existing MEMBER, so computing each member's hash inside this function makes
// it O(intents × members) derivations of a value that cannot change: a memo
// member is immutable, and HashCodeWithoutChildren walks its whole result Value
// through FNV. Precomputing per batch makes it O(members). Measured on a
// six-way star, that walk and the garbage it made were a double-digit
// percentage of planning time.
func PreparedMemberDuplicateWithHashes(
	members []RelationalExpression, hashes []uint64, e RelationalExpression,
) (duplicate bool, aliasAwareOnly bool) {
	var preparation PreparedMemberEquality
	return preparation.DuplicateWithHashes(members, hashes, e)
}

// PreparedMemberEquality shares read-only derivations across a single admission
// batch. Its zero value is ready to use. After a successful commit, publish and
// discard it: local derivations must not outlive mutations to the graph.
type PreparedMemberEquality struct {
	equality  memoEquality
	inputs    map[*Reference]preparedInputSignature
	unchanged *unchangedCorrelations
}

// unchangedCorrelations is a group's correlation snapshot after a batch whose
// members add no correlation the group did not already have, derived on the
// graph of one correlation epoch.
type unchangedCorrelations struct {
	reference *Reference
	version   uint64
	epoch     uint64
	snapshot  *correlationMemo
}

// PrepareCorrelations records whether adding members to ref provably leaves
// ref's correlations unchanged. It reads only snapshots already current, so it
// never walks a stale subgraph, and it publishes nothing.
func (p *PreparedMemberEquality) PrepareCorrelations(ref *Reference, members []RelationalExpression) {
	p.unchanged = nil
	ref = canonicalReferenceReadOnly(ref)
	if ref == nil {
		return
	}
	reader := &p.equality.correlations
	epoch := correlationEpoch.Load()
	if reader.epoch != 0 && reader.epoch != epoch {
		return
	}
	old := reader.current(ref, epoch)
	if old == nil || old.version != ref.memberVersion {
		return
	}
	// The old snapshot's dependencies are shared until a member adds one.
	dependencies, owned := old.dependencies, false
	var seen map[*Reference]struct{}
	for _, member := range members {
		snapshot, ok := reader.expressions[member]
		if !ok {
			stale := false
			snapshot = &correlationMemo{content: newCorrelationContent()}
			snapshot.correlations = expressionCorrelations(member, func(child *Reference) map[values.CorrelationIdentifier]struct{} {
				current := reader.current(child, epoch)
				if current == nil {
					stale = stale || canonicalReferenceReadOnly(child) != nil
					return nil
				}
				snapshot.dependencies = append(snapshot.dependencies, correlationDependency{child, current})
				return current.correlations
			})
			if stale {
				return
			}
		}
		for alias := range snapshot.correlations {
			if _, ok := old.correlations[alias]; !ok {
				return
			}
		}
		for _, dependency := range snapshot.dependencies {
			if seen == nil {
				seen = make(map[*Reference]struct{}, len(dependencies)+len(snapshot.dependencies))
				for _, known := range dependencies {
					seen[known.reference] = struct{}{}
				}
			}
			if _, dup := seen[dependency.reference]; dup {
				continue
			}
			seen[dependency.reference] = struct{}{}
			if !owned {
				dependencies, owned = append([]correlationDependency(nil), dependencies...), true
			}
			dependencies = append(dependencies, dependency)
		}
	}
	p.unchanged = &unchangedCorrelations{
		reference: ref,
		version:   ref.memberVersion,
		epoch:     epoch,
		snapshot: &correlationMemo{
			correlations: old.correlations,
			content:      old.content,
			dependencies: dependencies,
		},
	}
}

// install publishes the prepared snapshot for r's new member version when the
// graph is still the one it was derived on.
func (u *unchangedCorrelations) install(r *Reference, version uint64) bool {
	if u == nil || u.reference != r || u.version != version || u.epoch != correlationEpoch.Load() {
		return false
	}
	u.snapshot.version = r.memberVersion
	u.snapshot.layout, u.snapshot.members, u.snapshot.finals = r.memberLayout, len(r.members), len(r.finalMembers)
	u.snapshot.validated.Store(u.epoch)
	r.correlatedToCache.Store(u.snapshot)
	return true
}

// SeedMemberCorrelations lets the batch reuse ref's member snapshots from
// earlier batches, each revalidated before use.
func (p *PreparedMemberEquality) SeedMemberCorrelations(ref *Reference) {
	if ref = canonicalReferenceReadOnly(ref); ref != nil {
		if prior := ref.memberCorrelations.Load(); prior != nil {
			p.equality.correlations.priors = *prior
		}
	}
}

// PublishMemberCorrelations records the batch's member snapshots on ref after
// a successful commit, for the next batch to seed from.
func (p *PreparedMemberEquality) PublishMemberCorrelations(ref *Reference) {
	if ref = canonicalReferenceReadOnly(ref); ref != nil {
		p.equality.correlations.publishMembers(ref)
	}
}

// PublishCorrelations retains completed derivations after successful admission.
// The owning planner must call this sequentially; dependency changes are still
// validated by every later reader, including changes made by the commit itself.
func (p *PreparedMemberEquality) PublishCorrelations() {
	for ref, snapshot := range p.equality.correlations.memo {
		if ref.forwardedTo != nil || ref.memberVersion != snapshot.version {
			continue
		}
		cached := ref.correlatedToCache.Load()
		if cached != snapshot {
			ref.correlatedToCache.CompareAndSwap(cached, snapshot)
		}
	}
}

// DuplicateWithHashes compares admitted members without publishing shared caches.
func (p *PreparedMemberEquality) DuplicateWithHashes(
	members []RelationalExpression, hashes []uint64, e RelationalExpression,
) (duplicate bool, aliasAwareOnly bool) {
	equality := &p.equality
	eHash := equality.hash(e)
	aliasAware := InternsAliasAware(e)
	mergeAliased := !aliasAware && bindsMergeAlias(e)
	eArity := len(e.GetQuantifiers())
	for i, m := range members {
		mHash := uint64(0)
		known := i < len(hashes)
		if known {
			mHash = hashes[i]
		} else {
			mHash = equality.hash(m)
		}
		// Every test below needs equal node hashes (node equality implies them)
		// and equal quantifier counts, and both are cheaper than node equality,
		// which ignores a select's quantifier list.
		if mHash != eHash || len(m.GetQuantifiers()) != eArity {
			continue
		}
		nodeEqual := m.EqualsWithoutChildren(e, EmptyAliasMap())
		if nodeEqual && (preparedSameChildReferences(m, e) || equality.equalWithHashes(nil, m, mHash, nil, e, eHash, EmptyAliasMap())) {
			return true, false
		}
		if aliasAware && equality.equalWithHashes(nil, m, mHash, nil, e, eHash, EmptyAliasMap()) {
			return true, true
		}
		if mergeAliased && ExactReplica(m, e) {
			return true, false
		}
	}
	return false, false
}
