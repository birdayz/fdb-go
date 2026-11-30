// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"encoding/binary"
	"errors"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// fetchTableStatistics reads per-record-type row counts from FDB using a
// read-only snapshot transaction. Returns nil (use defaults) on any error —
// statistics are best-effort; a failed stats read should never prevent
// query planning.
//
// DEAD ON EVERY PRODUCTION PATH for SQL-created schemas: relational
// templates carry NO record count key — Java's RecordMetadataSerializer
// never sets one (the stored bytes must match Java's, and Java core marks
// getRecordCountKey @API(DEPRECATED), superseded by COUNT-type indexes) —
// so the countKey==nil arm below returns nil and the cost model runs on
// defaults. The function is kept because it is still live for metadata
// that DOES carry a RecordTypeKeyExpression count key (hand-built stores,
// Java-authored legacy metadata opened through this engine). The
// Java-sanctioned replacement — COUNT-type index reads +
// CardinalitiesProperty — is booked in TODO.md.
//
// Only returns real statistics when the metadata uses RecordTypeKeyExpression
// as the count key. For an EmptyKey count key, per-type counts are
// unavailable — returns nil rather than fabricating an equal distribution
// that would mislead the cost model.
func (g *cascadesGenerator) fetchTableStatistics(ctx context.Context, md *recordlayer.RecordMetaData) properties.StatisticsProvider {
	c := g.c
	if c.sess == nil || c.sess.DB == nil || md == nil {
		return nil
	}
	countKey := md.GetRecordCountKey()
	if countKey == nil {
		return nil
	}
	if !recordlayer.IsRecordTypeExpression(countKey) {
		return nil
	}
	ss, err := c.sessionSchemaSubspace(ctx)
	if err != nil {
		return nil
	}

	countSubspace := ss.Sub(recordlayer.RecordCountKey)
	result, runErr := c.runner(c.Options()).RunRead(ctx, func(rtx fdb.ReadTransaction) (any, error) {
		counts := make(map[string]float64)
		for name := range md.RecordTypes() {
			rt := md.GetRecordType(name)
			if rt == nil {
				continue
			}
			fdbKey := countSubspace.Pack(tuple.Tuple{rt.GetRecordTypeKey()})
			value, readErr := rtx.Snapshot().Get(fdbKey).Get()
			if readErr != nil {
				return nil, readErr
			}
			if len(value) >= 8 {
				counts[name] = float64(int64(binary.LittleEndian.Uint64(value)))
			}
		}
		return counts, nil
	})
	if runErr != nil || result == nil {
		return nil
	}
	counts := result.(map[string]float64)
	if len(counts) == 0 {
		return nil
	}
	return properties.MapStatistics{PerType: counts}
}

// fetchIndexStateSnapshot opens the record store and returns the state of every
// index the METADATA names, with an index carrying no stored state defaulted to
// READABLE — Java's RecordStoreState default. The domain is the metadata's
// index set, deliberately and load-bearingly so; see the invariant at the
// GetAllIndexStates call below. A nil map means there is no authoritative
// snapshot (offline planning, or a schema with no indexes at all).
//
// This is the ONE store open on the planning path, shared by the readable-index
// view and the plan's index-state signature. Both must come from the same read:
// two reads could straddle a transition and disagree, and a view that disagrees
// with the signature guarding it is worse than either alone.
//
// WHERE THE STATE COMES FROM, and why it must be an OPENED store. Java reads
// the state off a store that is already open: PlanContext.Builder.fromRecordStore
// (PlanContext.java:249-252) passes recordStore.getRecordStoreState(), and the
// store reached that call through checkVersion, which has already reconciled
// every index added since the header's recorded metadata version
// (FDBRecordStore.checkRebuildIndexes, FDBRecordStore.java:4743-4767). So in
// Java the planner never sees an index whose state is still undecided.
//
// Reading the index-state subspace directly instead — cheaper — reproduces
// Java's answer only for indexes the metadata has already been reconciled
// against. An index added by a metadata EVOLUTION has no state key at all until
// some store open writes one, and "no stored state" means READABLE, so the
// planner would hand the query an index that holds no entries. Opening the
// store makes that structurally impossible.
//
// It also runs through the same storeIn as execution, so an explicit
// transaction reuses one open store across planning and every page rather than
// opening a second one.
//
// A FAILED OPEN IS AN ERROR, not a best-effort empty like fetchTableStatistics.
// It costs no availability: fetchPage opens this exact store in this exact way
// before it can return a row, so a store that cannot be opened here is a query
// that fails one step later regardless. Planning against a GUESSED all-readable
// state is precisely what the signature exists to prevent, so guessing it here
// and then validating the guess downstream would be incoherent.
func (g *cascadesGenerator) fetchIndexStateSnapshot(
	ctx context.Context,
	md *recordlayer.RecordMetaData,
) (map[string]recordlayer.IndexState, error) {
	c := g.c
	// planSelectCascades is also the package's DB-less planning harness entry
	// point. The public live SELECT/DML routes reject or divert before reaching
	// it when no DB exists, so nil here is an explicitly offline convention,
	// never a production fallback after an FDB failure.
	if c == nil || c.sess == nil || c.sess.DB == nil || md == nil {
		return nil, nil
	}
	// No indexes means no index-state dependency and nothing to restrict, so
	// the open is skipped entirely — the healthy fast path this had before.
	if len(md.GetAllIndexes()) == 0 {
		return nil, nil
	}
	ss, err := c.sessionSchemaSubspace(ctx)
	if err != nil {
		return nil, err
	}
	result, runErr := c.runInCapturedTx(ctx, c.activeTx, c.Options(), func(rctx *recordlayer.FDBRecordContext) (any, error) {
		store, storeErr := c.storeIn(rctx, c.activeTx, ss)
		if storeErr != nil {
			return nil, storeErr
		}
		// PeekIndexStates, NOT GetAllIndexStatesMap. The two answer in
		// different DOMAINS: this one iterates the METADATA's indexes and
		// defaults an absent entry to READABLE; the raw map returns whatever
		// keys the index-state subspace happens to hold, including a key for a
		// name the metadata no longer has.
		//
		// And PeekIndexStates, NOT GetAllIndexStates: planning reads the states
		// the store loaded at open and adds NO conflict, as Java's PlanContext
		// does (PlanContext.java:237-260). Each scan takes its own index's
		// conflict key; a key for every index made a reader abort (1020) on a
		// state change of an index it never scanned, where Java commits
		// (RFC-257 WS-E 6.4, measured by indexStateReadScopeProbe).
		//
		// THE INVARIANT: the signature comparison is ONE function evaluated
		// TWICE — here and again at execution — never two functions that
		// usually agree. Two domains that agree on healthy stores is not a
		// weaker version of that property, it is a different property, and the
		// disagreement is unbounded in consequence: a single stray state key
		// for a dropped index appears on the planning side and never on the
		// execution side, so EVERY query fails 40001, forever. 40001 tells the
		// client to retry, and the replan re-derives the same mismatch.
		//
		// Java scopes its equivalent to metadata objects for the same reason —
		// DatabaseObjectDependenciesPredicate.eval walks the plan's used
		// indexes and asks recordMetaData.hasIndex first
		// (DatabaseObjectDependenciesPredicate.java:90-101). Storage that
		// metadata does not name is not part of the dependency.
		return store.PeekIndexStates(), nil
	})
	if runErr != nil {
		return nil, runErr
	}
	states, ok := result.(map[string]recordlayer.IndexState)
	if !ok || states == nil {
		return nil, errors.New("embedded planner: record store returned no index-state snapshot")
	}
	return states, nil
}

// readableIndexesFrom turns an index-state snapshot into the planner's
// allow-list of scannable index names. Port of Java's
// PlanContext.Builder.getReadableIndexes (PlanContext.java:236-247):
//
//	if (storeState.allIndexesReadable()) return Optional.empty();
//	else return Optional.of(metaData.getAllIndexes().stream()
//	        .filter(storeState::isReadable)
//	        .filter(index -> !universalIndexes.contains(index))
//	        .map(Index::getName).collect(...));
//
// Two properties are load-bearing and both are Java's:
//
//   - The common case is UNRESTRICTED. When every index is readable the answer
//     is "no allow-list", not "an allow-list naming everything", so a healthy
//     store plans through exactly the code path it always did and the plan
//     cache is not keyed on a set that never varies.
//   - READABLE is strict. Java filters on `isReadable()`, not `isScannable()`,
//     so READABLE_UNIQUE_PENDING is excluded even though it can be scanned:
//     the planner may assume uniqueness from a unique index, and a
//     unique-pending one has not yet proven it.
//
// Only the path that actually FETCHED a snapshot and found every named index
// READABLE may mint the affirmative AllIndexesReadable form. The degenerate
// early returns below mint UNKNOWN instead: an affirmative claim manufactured
// from the absence of information is the same collapse ReadableIndexes' third
// state exists to prevent, one layer up. Neither changes a plan — UNKNOWN is
// equally permissive for scanning — but a downstream proof that asks "was
// index state established?" must not be answered yes by a nil snapshot.
//
// A nil snapshot is the offline convention and yields UNKNOWN.
func readableIndexesFrom(
	md *recordlayer.RecordMetaData,
	states map[string]recordlayer.IndexState,
) cascades.ReadableIndexes {
	if md == nil || len(states) == 0 {
		return cascades.IndexStatesUnknown()
	}
	allIndexes := md.GetAllIndexes()
	if len(allIndexes) == 0 {
		return cascades.IndexStatesUnknown()
	}
	allReadable := true
	for name := range allIndexes {
		if st, stored := states[name]; stored && st != recordlayer.IndexStateReadable {
			allReadable = false
			break
		}
	}
	if allReadable {
		return cascades.AllIndexesReadable()
	}
	readable := make(map[string]struct{}, len(allIndexes))
	for name := range allIndexes {
		if st, stored := states[name]; stored && st != recordlayer.IndexStateReadable {
			continue
		}
		readable[name] = struct{}{}
	}
	return cascades.OnlyReadableIndexes(readable)
}
