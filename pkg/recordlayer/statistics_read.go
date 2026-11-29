// Portions derived from FoundationDB Record Layer (FDBRecordStoreKeyspace.java,
// SyntheticRecordTypeBuilder.java, RecordMetaDataBuilder.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

import (
	"context"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
)

// ReadRunner runs a read-only body with retries: an *FDBDatabase, or a caller's
// runner that configures each transaction (timeout, tags) first.
type ReadRunner interface {
	RunRead(ctx context.Context, fn func(fdb.ReadTransaction) (any, error)) (any, error)
}

// ReadStatistics returns the statistics collected for one store, or ok=false if
// there are none. It is a SNAPSHOT read: a planner read must never add a
// conflict range, or planning could make a transaction retry.
//
// Absent, malformed and unknown-format all return ok=false. There is no partial
// success: a caller gets a usable set or nothing.
func ReadStatistics(
	ctx context.Context,
	db *FDBDatabase,
	stats StatisticsSubspace,
	storeSubspace subspace.Subspace,
) (StoreStatistics, bool, error) {
	out, ok, _, err := ReadStatisticsAt(ctx, db, stats, storeSubspace)
	return out, ok, err
}

// StatisticsReadRefusal names WHY a statistics read produced no usable set.
//
// It exists because a bool cannot: ReadStatisticsAt has seven distinct ways to
// decline, and collapsing them into ok=false made the refusals
// INDISTINGUISHABLE TO TESTS. Two separate checks were found dead that way --
// each pinned by a spec asserting ok==false, each silently superseded by a
// later check that refused the same fixture first, and nothing went red at the
// moment either was superseded. Fixtures cannot fix that: an undecodable entry
// has no stamps BY CONSTRUCTION, so no fixture can make the decode arm the only
// thing able to refuse it.
//
// Asserting the REASON makes the mutation matrix diagonal by construction, and
// means the next arm added cannot inherit an older arm's test.
type StatisticsReadRefusal string

const (
	// StatisticsReadOK — a usable set.
	StatisticsReadOK StatisticsReadRefusal = ""
	// StatisticsReadAbsent — nothing is stored here at all: no header AND no
	// entries. The ordinary "never collected" case, and the ONLY refusal that
	// means the store is empty.
	StatisticsReadAbsent StatisticsReadRefusal = "no statistics stored"
	// StatisticsReadHeaderMissing — per-type entries survive but the header does
	// not. DISTINCT from Absent: something IS stored, and reporting it as
	// absence tells an operator the store is empty while it holds orphaned
	// entries that a collect would clear. The header is what makes a set
	// vouchable, so entries without one are torn, not missing.
	StatisticsReadHeaderMissing StatisticsReadRefusal = "entries present with no header"
	// StatisticsReadUndecodableKey — an entry key this build cannot parse.
	StatisticsReadUndecodableKey StatisticsReadRefusal = "entry key could not be decoded"
	// StatisticsReadUnknownIntegerKey — an integer key that is not THE header;
	// record-type names are strings, so this is corruption or a newer layout.
	StatisticsReadUnknownIntegerKey StatisticsReadRefusal = "unknown integer entry key"
	// StatisticsReadNonStringKey — a key element that is neither the header
	// integer nor a record-type string.
	StatisticsReadNonStringKey StatisticsReadRefusal = "entry key is neither header nor record type"
	// StatisticsReadUndecodableValue — an entry value this build cannot decode.
	StatisticsReadUndecodableValue StatisticsReadRefusal = "entry value could not be decoded"
	// StatisticsReadCountMismatch — more or fewer entries than the header says
	// the write put down.
	StatisticsReadCountMismatch StatisticsReadRefusal = "entry count disagrees with the header"
	// StatisticsReadVersionMismatch — an entry carrying a version that is not
	// the header's, so it came from a different collection run.
	StatisticsReadVersionMismatch StatisticsReadRefusal = "entry version disagrees with the header"
	// StatisticsReadTimestampMismatch — same, for the timestamp. SPLIT from the
	// version case deliberately: they are two arms of one condition, and a
	// single shared reason would leave their specs unable to tell each other
	// apart -- which is the exact confound this type exists to remove. The
	// timestamp arm shipped undriven once already because the only spec covering
	// the pair moved the version.
	StatisticsReadTimestampMismatch StatisticsReadRefusal = "entry timestamp disagrees with the header"
)

// ReadStatisticsAtWithRefusal is ReadStatistics plus the cluster version the
// read was taken at, from the SAME transaction, and why an unusable set was refused.
//
// The freshness gate needs both, and taking them separately costs a second
// round-trip on every uncached plan — for two numbers that are only meaningful
// relative to each other. Reading them together also removes a real (if narrow)
// window in which the entry could be replaced between the two reads, which
// would compare one run's stamp against a version drawn after another run.
func ReadStatisticsAtWithRefusal(
	ctx context.Context,
	db ReadRunner,
	stats StatisticsSubspace,
	storeSubspace subspace.Subspace,
	tags ...string,
) (StoreStatistics, StatisticsReadRefusal, int64, error) {
	target := stats.forStore(storeSubspace)
	var out StoreStatistics
	var found bool
	var readVersion int64
	var refusal StatisticsReadRefusal
	// headerTypeCount is the entry count the WRITE recorded; it is compared with
	// what this read actually assembled. Reset per attempt with everything else.
	var headerTypeCount int64
	// RunRead, not Run: this is on the PLAN path, and Run opens a read-write
	// transaction and pays a commit round-trip for a read that writes nothing.
	//
	// RunRead RETRIES, exactly as Run does, so everything the closure produces is
	// RESET at its top. This is the same hazard CollectStatistics guards against
	// one function away, and it bites differently here: a retry after a
	// concurrent ClearStatistics would otherwise keep attempt 1's entries and
	// found=true while taking attempt 2's read version — stale statistics wearing
	// a fresh stamp, which is precisely what the freshness gate exists to reject.
	_, err := db.RunRead(ctx, func(rtx fdb.ReadTransaction) (any, error) {
		if tErr := applyTagsTo(rtx.Options(), tags); tErr != nil {
			return nil, tErr
		}
		out = StoreStatistics{PerType: make(map[string]RecordTypeStatistic)}
		found = false
		readVersion = 0
		refusal = StatisticsReadOK
		headerTypeCount = 0
		// Propagate rather than swallow: the freshness gate turns a missing
		// version into a refusal either way, but an operator asking WHY wants
		// the cluster's own error, not a generic "no version" sentinel.
		v, vErr := rtx.GetReadVersion().Get()
		if vErr != nil {
			return nil, vErr
		}
		readVersion = v
		begin, end := target.FDBRangeKeys()
		kvs, rErr := rtx.Snapshot().GetRange(
			fdb.KeyRange{Begin: fdb.Key(begin.FDBKey()), End: fdb.Key(end.FDBKey())},
			fdb.RangeOptions{}).GetSliceWithError()
		if rErr != nil {
			return nil, rErr
		}
		for _, kv := range kvs {
			if ref := decodeStatisticKV(target, kv, &out, &headerTypeCount, &found); ref != StatisticsReadOK {
				refusal = ref
				return nil, nil
			}
		}
		return nil, nil
	})
	if err != nil {
		return StoreStatistics{}, StatisticsReadOK, 0, err
	}
	resOut, resRefusal, resVersion := validateReadStatistics(out, found, refusal, headerTypeCount, readVersion)
	return resOut, resRefusal, resVersion, nil
}

func decodeStatisticKV(
	target subspace.Subspace,
	kv fdb.KeyValue,
	out *StoreStatistics,
	headerTypeCount *int64,
	found *bool,
) StatisticsReadRefusal {
	key, uErr := target.Unpack(kv.Key)
	if uErr != nil || len(key) != 1 {
		// Same reasoning as an undecodable VALUE below: a key this build
		// cannot parse is a set it cannot vouch for, and skipping it
		// returns the rest with ok=true — the partial answer the
		// all-or-nothing contract exists to forbid.
		return StatisticsReadUndecodableKey
	}
	// The header is discriminated by tuple ELEMENT TYPE, not by a
	// reserved name. A string element is a record type; the integer
	// element is the header, and no record-type name can produce one.
	// A reserved string like "__header__" is reachable: Java-authored
	// metadata may legally declare a type with that exact name, whose
	// per-type write would then overwrite the header — after which the
	// type is missing and completeness can never pass.
	isHeader := false
	if n, isInt := key[0].(int64); isInt {
		if hdr, ok := statisticsHeaderKey[0].(int64); !ok || n != hdr {
			// An integer key that is not THE header cannot be a record
			// type — names are strings — so it is corruption or a newer
			// writer's layout. Skipping it and returning the rest is the
			// same partial answer a malformed value would give.
			return StatisticsReadUnknownIntegerKey
		}
		isHeader = true
	}
	name, isStr := key[0].(string)
	if !isHeader && !isStr {
		return StatisticsReadNonStringKey
	}
	st, ok := unpackStatistic(kv.Value)
	if !ok {
		// NOT a skip. This function promises all-or-nothing, and skipping
		// one malformed entry while the header stays valid returns a
		// PARTIAL map with ok=true — the shape the completeness gate is
		// built to make impossible, handed to it pre-broken. A caller
		// below the relational layer has no gate at all.
		return StatisticsReadUndecodableValue
	}
	if isHeader {
		out.CollectedAtVersion = st.CollectedAtVersion
		out.CollectedAtUnixNanos = st.CollectedAtUnixNanos
		*headerTypeCount = st.Count
		*found = true
		return StatisticsReadOK
	}
	out.PerType[name] = st
	return StatisticsReadOK
}

// The HEADER is what makes a set usable. Per-type entries without it are a
// torn or hand-written state, and the run's own stamps are what expiry is
// judged on.
func validateReadStatistics(
	out StoreStatistics,
	found bool,
	refusal StatisticsReadRefusal,
	headerTypeCount, readVersion int64,
) (StoreStatistics, StatisticsReadRefusal, int64) {
	if refusal != StatisticsReadOK {
		// All-or-nothing: a set with an entry this build cannot read is not a
		// usable set, and reporting the rest of it would be a partial answer
		// wearing a complete one's shape.
		return StoreStatistics{}, refusal, readVersion
	}
	if !found {
		// ENTRIES WITHOUT A HEADER ARE TORN, NOT ABSENT. The loop above populates
		// PerType regardless of whether the header turned up, so a range holding
		// per-type keys whose header was deleted lands here with a non-empty map
		// -- and calling that "nothing is stored" is the same absent-versus-stored
		// conflation this reader exists to remove, at the one arm that had not
		// been split yet.
		if len(out.PerType) > 0 {
			return StoreStatistics{}, StatisticsReadHeaderMissing, readVersion
		}
		return StoreStatistics{}, StatisticsReadAbsent, readVersion
	}
	// Header and entries are written atomically; a count mismatch identifies
	// an inconsistent stored set, which must not be reported as absent.
	if int64(len(out.PerType)) != headerTypeCount {
		return StoreStatistics{}, StatisticsReadCountMismatch, readVersion
	}
	// EVERY ENTRY MUST CARRY THE HEADER'S OWN STAMPS.
	//
	// writeStatistics puts the header and every entry down in ONE transaction and
	// stamps them all with the same version and nanos, so on any set this library
	// wrote they agree. A disagreement means at least one entry came from a
	// DIFFERENT collection run.
	//
	// The count check above does not catch that: replacing one entry in place
	// leaves the number of keys unchanged, so the set passes as whole while
	// mixing an old count with the header's fresh version -- and the freshness
	// gate, which reads only the header, then judges the stale count fresh. That
	// is the all-or-nothing contract broken in the one direction the gates above
	// cannot see, because every one of them is looking at the header.
	for _, st := range out.PerType {
		if st.CollectedAtVersion != out.CollectedAtVersion {
			return StoreStatistics{}, StatisticsReadVersionMismatch, readVersion
		}
		if st.CollectedAtUnixNanos != out.CollectedAtUnixNanos {
			return StoreStatistics{}, StatisticsReadTimestampMismatch, readVersion
		}
	}
	return out, StatisticsReadOK, readVersion
}

// ClearStatistics removes a store's statistics.
func ClearStatistics(
	ctx context.Context,
	db *FDBDatabase,
	stats StatisticsSubspace,
	storeSubspace subspace.Subspace,
	tags ...string,
) error {
	target := stats.forStore(storeSubspace)
	_, err := db.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		if tErr := applyTags(rtx.Transaction(), tags); tErr != nil {
			return nil, tErr
		}
		begin, end := target.FDBRangeKeys()
		rtx.Transaction().ClearRange(fdb.KeyRange{Begin: fdb.Key(begin.FDBKey()), End: fdb.Key(end.FDBKey())})
		return nil, nil
	})
	return err
}

// ReadStatisticsAt reduces ReadStatisticsAtWithRefusal to a usability boolean.
// Use the WithRefusal form to distinguish or report absent, torn, and unreadable sets.
func ReadStatisticsAt(
	ctx context.Context,
	db *FDBDatabase,
	stats StatisticsSubspace,
	storeSubspace subspace.Subspace,
	tags ...string,
) (StoreStatistics, bool, int64, error) {
	out, refusal, version, err := ReadStatisticsAtWithRefusal(ctx, db, stats, storeSubspace, tags...)
	return out, err == nil && refusal == StatisticsReadOK, version, err
}
