// Portions derived from FoundationDB Record Layer (
// DatabaseObjectDependenciesPredicate.java, RecordStoreState.java,
// QueryPlan.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package relexec

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// storeIndexAvailability adapts a live store's metadata and index states to the
// question the predicate asks. Both come from the SAME store open, so they
// cannot describe two different moments.
//
// states MUST be complete over md — every index the metadata names, present
// with its state (fetchIndexStateSnapshot's contract, which PeekIndexStates
// satisfies by construction). IsIndexReadable requires presence and so fails
// CLOSED on a name it does not find, which is a deliberate divergence from
// Java's RecordStoreState, where an absent entry DEFAULTS to readable. Java can
// default because its map is definitionally the exceptions to a known universe;
// here an absent name means the caller passed a partial map, and treating that
// as "readable" would turn a caller's bug into a silently skipped check.
type storeIndexAvailability struct {
	md     *recordlayer.RecordMetaData
	states map[string]recordlayer.IndexState
}

func (a storeIndexAvailability) IndexLastModifiedVersion(name string) (int, bool) {
	if a.md == nil {
		return 0, false
	}
	idx := a.md.GetIndex(name)
	if idx == nil {
		return 0, false
	}
	return idx.LastModifiedVersion, true
}

// IsIndexReadable is strictly READABLE — Java's isReadable, which excludes
// READABLE_UNIQUE_PENDING even though it is scannable, because a unique-pending
// index has not proven the uniqueness a plan may have assumed from it.
func (a storeIndexAvailability) IsIndexReadable(name string) bool {
	state, present := a.states[name]
	return present && state == recordlayer.IndexStateReadable
}

// ValidateIndexDependencies evaluates the plan's dependency predicate
// against the store it is about to run on.
//
// SQLSTATE 40001 (serialization failure) rather than a plan error, because the
// condition is a lost race between two transactions and the caller's correct
// response is a retry, which replans against the new state.
func ValidateIndexDependencies(
	deps []predicates.UsedIndex,
	md *recordlayer.RecordMetaData,
	states map[string]recordlayer.IndexState,
) error {
	if len(deps) == 0 {
		return nil
	}
	avail := storeIndexAvailability{md: md, states: states}
	pred := predicates.NewDatabaseObjectDependenciesPredicate(deps)
	holds, err := pred.Eval(avail)
	if err != nil {
		return err
	}
	if holds == predicates.TriTrue {
		return nil
	}
	// The truth value is the decision; the diagnostic is a separate question,
	// because a predicate that returned prose instead of a TriBool would not be
	// a predicate.
	name, reason, found := pred.UnavailableDependency(avail)
	if !found {
		name, reason = "(unknown)", "it is no longer available"
	}
	return api.NewError(api.ErrCodeSerializationFailure, fmt.Sprintf(
		"query plan is stale: it depends on index %s and %s; replan the statement",
		name, reason))
}
