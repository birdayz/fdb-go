// Portions derived from FoundationDB Record Layer (FDBRecordStoreKeyspace.java,
// SyntheticRecordTypeBuilder.java, RecordMetaDataBuilder.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package recordlayer

// Collected planner statistics (RFC-236).
//
// Offline collection scans records because sampled range-size estimates can
// miss small non-empty tables. Plan-time reads are opt-in per connection.
//
// WHAT IS STORED, AND WHERE IT IS NOT. Statistics live OUTSIDE the record
// store's subspace. That namespace belongs to Java: FDBRecordStoreKeyspace
// defines 0-10 and is @API(UNSTABLE) — it has already grown once past this
// port's original transcription (see constants.go). Taking a prefix inside a
// store is not a question of whether Java reads it; it is a collision waiting
// for an upstream release to claim the number.
//
// A store IS its subspace prefix, whatever produced it — a relational schema, a
// hand-built store, a Java-authored layout — so that prefix is the key. Nothing
// here knows about the SQL layer, and nothing needs to.
//
// FDB TENANTS are separate keyspaces, so a store's prefix is only meaningful
// within its tenant: two tenants may hold byte-identical prefixes for entirely
// different stores. The caller supplies the root, and a tenant-scoped caller
// must supply a root inside that tenant. Getting this backwards makes tenant A's
// statistics describe tenant B's tables, and the symptom is a bad plan rather
// than an error.

import (
	"context"
	"fmt"
	"time"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
)

// statisticsFormatVersion is written with every entry so a reader can refuse a
// layout it does not understand rather than misparse one. Bump it when the
// tuple below changes shape; readers reject anything they do not recognise.
const statisticsFormatVersion = 1

// statisticsHeaderKey names the per-store header entry. It is a distinct tuple
// element rather than a reserved record-type name so it can never collide with
// a real type, whatever a schema calls its tables.
var statisticsHeaderKey = tuple.Tuple{int64(0)}

// RecordTypeStatistic is one collected per-record-type statistic.
//
// Count is COUNTED, not sampled. That is the point of collecting offline: it
// removes the floor, the quantization and the bytes-to-rows conversion that make
// plan-time sampling unusable for small tables.
//
// It is EXACT for a store that is not being mutated under the scan, and only
// then. Collection spans transactions -- it must, since a full scan cannot fit
// in one -- and each batch is a consistent snapshot of its own, not of the run.
// So a record whose PRIMARY KEY MOVES concurrently, from an already-scanned key
// to a later one, is observed by both batches and counted twice; the reverse
// move is observed by neither and counted zero times. Ordinary inserts and
// deletes are not a problem in the same way -- they are simply seen or not,
// which is the usual meaning of "as of collection time" -- but a key move can
// make the total differ from any count the store ever actually had.
//
// This is not fixable by scanning harder. A run-wide snapshot needs one read
// version across the whole store, and FDB expires a read version in 5s -- the
// same limit that forces the batching. The honest statement is therefore the
// narrower one, and it is enough for the purpose: a count that is exact at rest
// and near-exact under churn still separates a 150-row table from a 1,000,000-row
// one, which is the decision this feature exists to inform, and it is a class
// better than the estimator it replaced.
type RecordTypeStatistic struct {
	// Count is the number of records of this type observed by the scan. Exact
	// for a store at rest; see the type comment for what concurrent key moves do.
	Count int64
	// CollectedAtVersion is the read version the count was taken at.
	CollectedAtVersion int64
	// CollectedAtUnixNanos is the collector's wall clock at collection.
	// Used for expiry; see StatisticsReader.
	CollectedAtUnixNanos int64
}

// StoreStatistics is everything collected for one record store.
type StoreStatistics struct {
	// PerType maps record type name to its statistic. A type ABSENT here has
	// no statistic — which is a normal outcome, never an implied zero.
	PerType map[string]RecordTypeStatistic
	// CollectedAtVersion / CollectedAtUnixNanos are the run's own stamps, from
	// the header entry.
	CollectedAtVersion   int64
	CollectedAtUnixNanos int64
}

// StatisticsSubspace addresses collected statistics for record stores under one
// root. The root MUST be outside every record store's subspace, and for a
// tenant-scoped deployment must be inside the tenant.
type StatisticsSubspace struct {
	root subspace.Subspace
}

// NewStatisticsSubspace returns statistics addressing rooted at root.
func NewStatisticsSubspace(root subspace.Subspace) StatisticsSubspace {
	return StatisticsSubspace{root: root}
}

// forStore returns the subspace holding one store's statistics, keyed by that
// store's subspace prefix bytes. Layout-agnostic by construction: a store is
// its prefix, however the prefix was derived.
func (s StatisticsSubspace) forStore(storeSubspace subspace.Subspace) subspace.Subspace {
	return s.root.Sub(storeSubspace.Bytes())
}

// packStatistic encodes one statistic. The format version leads so a reader can
// reject an unknown layout before interpreting anything after it.
func packStatistic(st RecordTypeStatistic) []byte {
	return tuple.Tuple{
		int64(statisticsFormatVersion),
		st.Count,
		st.CollectedAtVersion,
		st.CollectedAtUnixNanos,
	}.Pack()
}

// unpackStatistic decodes one statistic. ok=false means the bytes are absent,
// malformed, or a format this build does not understand — all of which are
// "no statistic", never a guessed one.
func unpackStatistic(b []byte) (RecordTypeStatistic, bool) {
	if len(b) == 0 {
		return RecordTypeStatistic{}, false
	}
	t, err := tuple.Unpack(b)
	if err != nil || len(t) != 4 {
		return RecordTypeStatistic{}, false
	}
	version, ok := t[0].(int64)
	if !ok || version != statisticsFormatVersion {
		return RecordTypeStatistic{}, false
	}
	count, ok1 := t[1].(int64)
	ver, ok2 := t[2].(int64)
	nanos, ok3 := t[3].(int64)
	if !ok1 || !ok2 || !ok3 {
		return RecordTypeStatistic{}, false
	}
	// A negative count is not a small table; it is corruption. Refuse rather
	// than hand the cost model a number that would invert its comparisons.
	if count < 0 {
		return RecordTypeStatistic{}, false
	}
	return RecordTypeStatistic{
		Count:                count,
		CollectedAtVersion:   ver,
		CollectedAtUnixNanos: nanos,
	}, true
}

// CollectOptions tunes a collection run.
type CollectOptions struct {
	// BatchSize is the maximum number of records scanned per transaction.
	// Collection is continuation-driven, so a large store costs many small
	// transactions rather than one big one.
	//
	// It is a ROW bound and therefore NOT what keeps a transaction inside FDB's
	// 5s limit: a record can be a hundred bytes or, split across KV pairs,
	// hundreds of kilobytes, so a fixed row count is anywhere from ~100KB to
	// hundreds of megabytes of reading. TimeLimit and ScannedBytesLimit are the
	// bounds that hold whatever the records weigh; a batch ends at whichever of
	// the three comes first.
	BatchSize int
	// MaxRecordsPerType ABORTS the collection as soon as any one record type
	// exceeds this many rows. Nothing is stored, and the report names the type
	// that blew the budget. Zero means no cap.
	//
	// Abort rather than skip-and-continue, because skipping cannot produce a
	// usable outcome. A type with no entry fails the reader's schema-wide
	// completeness gate, so the OTHER types' counts are refused along with it —
	// the old behaviour bought a full scan and an unusable result, which is
	// strictly worse than not collecting. Aborting reaches the same end state
	// having read a bounded prefix, and says which type to look at.
	//
	// It also cannot bound work any other way: collection is a SINGLE PASS over
	// all records (a per-type scan needs a record-type-prefixed primary key,
	// which not every layout has), so there is no way to keep scanning while
	// skipping one type's rows.
	MaxRecordsPerType int64
	// TimeLimit bounds how long ONE scan transaction spends reading before it
	// stops and hands back a continuation. Zero means DefaultCollectTimeLimit.
	//
	// This, not BatchSize, is what keeps a transaction inside FDB's 5s limit.
	// BatchSize bounds ROWS, and a row is not a fixed number of bytes.
	// TimeLimit uses ScanLimiterState.Elapsed, so simulations use their own clock.
	TimeLimit time.Duration
	// ScannedBytesLimit bounds how many bytes ONE scan transaction reads before
	// it stops and hands back a continuation. Zero means
	// DefaultCollectScannedBytesLimit.
	ScannedBytesLimit int64
	// Tags are FDB transaction tags applied to EVERY transaction this collection
	// opens — each scan batch and the replacing write.
	//
	// EmbeddedConnection.CollectStatistics OVERWRITES this with the connection's
	// own tags: at that layer the connection owns them, and a caller passing
	// CollectOptions should not have to know they exist. Callers of this package
	// directly (the fleet fan-out, tests) set it themselves and it is honoured.
	//
	// Threaded explicitly rather than wrapped around the database, because a
	// wrapper has to reconstruct an *FDBDatabase and this package's copy-method
	// gate forbids the field-by-field form for good reason: the first attempt
	// dropped env, which silently swaps a persisted timestamp's seeded clock for
	// the wall clock. A parameter is visible at every call site; a dropped field
	// is visible nowhere.
	Tags []string
}

// DefaultCollectTimeLimit is the per-batch time bound when CollectOptions.TimeLimit
// is zero. It leaves room under FDB's 5s transaction limit for the read-version
// fetch and the commit around the scan itself.
//
// Exported so an operator-facing description of collection can RENDER the bound
// rather than restate it: a help text carrying a hand-typed "3s" goes stale the
// first time this changes, and says so to the one reader who cannot check it.
const DefaultCollectTimeLimit = 3 * time.Second

// DefaultCollectScannedBytesLimit is the per-batch read bound when
// CollectOptions.ScannedBytesLimit is zero. Exported for the same reason as
// DefaultCollectTimeLimit. Generous enough that
// an ordinary batch never reaches it, small enough that a batch of split
// multi-hundred-KB records stops long before the time limit would have to.
const DefaultCollectScannedBytesLimit int64 = 16 << 20

func (o CollectOptions) batchSize() int {
	if o.BatchSize <= 0 {
		return 1000
	}
	return o.BatchSize
}

func (o CollectOptions) timeLimit() time.Duration {
	if o.TimeLimit <= 0 {
		return DefaultCollectTimeLimit
	}
	return o.TimeLimit
}

func (o CollectOptions) scannedBytesLimit() int64 {
	if o.ScannedBytesLimit <= 0 {
		return DefaultCollectScannedBytesLimit
	}
	return o.ScannedBytesLimit
}

// CollectionReport describes one run.
type CollectionReport struct {
	// Collected is the per-type statistics written.
	Collected map[string]RecordTypeStatistic
	// Skipped maps a record type to why it has NO statistic. Present so a
	// caller can tell "not collected" from "collected as zero" — the two are
	// different facts and only one of them is a table with no rows.
	Skipped map[string]string
	// RecordsScanned is the total records read across all types.
	RecordsScanned int64
}

type statsBatchResult struct {
	counts        map[string]int64
	scanned       int64
	version       int64
	continuation  []byte
	done          bool
	capped        map[string]struct{}
	storeSubspace subspace.Subspace
	declaredTypes map[string]*RecordType
}

// CollectStatistics scans a record store and writes per-record-type counts into
// stats -- exact for a store at rest; see RecordTypeStatistic for what concurrent
// primary-key moves do to the total.
//
// It is an OFFLINE maintenance job, not a query path: it reads every record. The
// signature mirrors RebalanceSPFreshIndex so it composes with the maintainers
// already in this library.
//
// Counting is a SINGLE PASS over all records, tallying by type, rather than one
// scan per type. That is deliberate: a per-type scan is only cheaper when the
// primary key carries a record-type prefix, and this must work for every store
// layout, including the ones that do not. One pass is uniform and correct
// everywhere.
func CollectStatistics(
	ctx context.Context,
	db *FDBDatabase,
	storeBuilder func(*FDBRecordContext) (*FDBRecordStore, error),
	stats StatisticsSubspace,
	opts CollectOptions,
) (*CollectionReport, error) {
	if db == nil || storeBuilder == nil {
		return nil, fmt.Errorf("CollectStatistics: db and storeBuilder are required")
	}

	counts := make(map[string]int64)
	var scanned int64
	var continuation []byte
	var storeSubspace subspace.Subspace
	var collectedAtVersion int64
	var declaredTypes map[string]*RecordType
	// Merge cap violations only after a successful attempt: retries may see different rows.
	cappedTypes := make(map[string]struct{})

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := collectStatisticsBatch(ctx, db, storeBuilder, opts, continuation, counts, storeSubspace)
		if err != nil {
			return nil, err
		}
		if storeSubspace == nil {
			storeSubspace = batch.storeSubspace
		}
		declaredTypes = batch.declaredTypes
		// The batch committed: fold its tally in exactly once.
		for name, c := range batch.counts {
			counts[name] += c
		}
		scanned += batch.scanned
		if batch.version != 0 && (collectedAtVersion == 0 || batch.version < collectedAtVersion) {
			collectedAtVersion = batch.version
		}
		for name := range batch.capped {
			cappedTypes[name] = struct{}{}
		}
		continuation = batch.continuation
		if len(cappedTypes) > 0 {
			// Aborted. Store nothing: a partial pass has partial counts for every
			// type it had not finished, and writing those would be worse than the
			// capped type's absence — a wrong number for a table nobody capped.
			break
		}
		if batch.done {
			break
		}
	}

	if len(cappedTypes) > 0 {
		return buildAbortedCollectionReport(cappedTypes, scanned, opts.MaxRecordsPerType), nil
	}

	if storeSubspace == nil {
		// A successful collection must persist its report; missing the store
		// subspace is an invariant failure, not an empty successful refresh.
		return nil, fmt.Errorf(
			"internal: collection finished without resolving the store subspace, so nothing was persisted")
	}
	report := buildCollectionReport(counts, declaredTypes, collectedAtVersion, scanned)
	nowNanos, wErr := writeStatistics(ctx, db, stats, storeSubspace, report, collectedAtVersion, opts.Tags)
	if wErr != nil {
		return nil, wErr
	}
	// Stamp the returned report from what was actually PERSISTED, so a caller
	// reading report.Collected sees the same instant a reader will.
	for name, st := range report.Collected {
		st.CollectedAtUnixNanos = nowNanos
		report.Collected[name] = st
	}
	return report, nil
}

// PER-ATTEMPT accumulators. db.Run RETRIES its closure — that is the
// whole point of a transactor — and a batch that trips
// transaction_too_old after tallying most of its rows re-runs from the
// same continuation and re-reads them. Tallying straight into the
// durable counters would then add those rows twice.
//
// It fails in the worst possible direction: a retry is likeliest on the
// LONGEST batches, so the inflation lands preferentially on the biggest
// tables — the ones a join-order decision is most sensitive to — and it
// is silent, because an inflated count is a perfectly well-formed number
// that every gate downstream passes through.
//
// So each attempt accumulates into its own map, RESET at the top of the
// closure, and the merge in CollectStatistics happens only after Run returns without
// error, i.e. exactly once per committed batch.
//
// The outer variables written inside this closure split into two
// groups with different safety arguments. They are ENUMERATED, not
// counted, and not left to a grep. A list can be checked against the
// code by reading it; every attempt here to state the same thing as a
// number or a command has drifted instead — naming three while seven
// are written, counting assignments and missing the increments, and two
// counting commands that each absorbed something they should not have.
// One of those was a write-only batch counter that nothing read; it
// is deleted now, which is the actual lesson. The arithmetic was never
// the thing worth pinning; the grouping is.
//
// FIVE are the per-attempt accumulators (batchCounts, batchScanned,
// batchContinuation, batchDone, batchVersion). They are assigned here
// BECAUSE they are reset here; that reset is the fix.
//
// batchVersion joined them when the run stopped being stamped by its
// LAST batch and started being stamped by its OLDEST. As an overwrite it
// was idempotent; as a minimum it is an accumulator, and a retried
// attempt's version describes reads that were discarded. Merging after
// Run returns keeps the minimum over versions that contributed data.
//
// TWO are not accumulators — storeSubspace above and declaredTypes on
// the next line — and they are safe under retry by IDEMPOTENCE: each is
// an overwrite with a value the same attempt would produce again. That is
// a weaker property than the accumulators get, so it is stated rather
// than glossed.
//
// What is checkable by reading is the narrower claim that matters:
// no DURABLE counter is touched in here. Counters ARE incremented —
// batchScanned and batchCounts, two lines of the scan loop — but they
// are the per-attempt locals reset at the top, and the MERGE into the
// durable counts runs only after Run returns without error. So a retry
// cannot add anything twice, which is the failure this structure exists
// to prevent and the one idempotence would not have covered.
//
// The merge is what carries that, not the seeding further down: seeding
// assigns zero to declared types the scan never saw, so it cannot
// double anything and is not part of this argument.
func collectStatisticsBatch(
	ctx context.Context,
	db *FDBDatabase,
	storeBuilder func(*FDBRecordContext) (*FDBRecordStore, error),
	opts CollectOptions,
	continuation []byte,
	priorCounts map[string]int64,
	storeSubspace subspace.Subspace,
) (statsBatchResult, error) {
	var res statsBatchResult
	_, err := db.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		if err := applyTags(rtx.Transaction(), opts.Tags); err != nil {
			return nil, err
		}
		res = statsBatchResult{
			counts:        make(map[string]int64),
			continuation:  continuation,
			capped:        make(map[string]struct{}),
			storeSubspace: storeSubspace,
		}
		store, declared, v, err := openStatisticsStoreAndVersion(rtx, storeBuilder, &res.storeSubspace)
		if err != nil {
			return nil, err
		}
		res.declaredTypes = declared
		res.version = v
		props := collectScanProperties(rtx, opts)
		cur := store.ScanRecords(res.continuation, props)
		defer func() { _ = cur.Close() }()
		return nil, scanStatisticsBatch(ctx, cur, priorCounts, &res, opts.MaxRecordsPerType)
	})
	return res, err
}

// REFUSE UNMODELED SYNTHETIC TYPES HERE, not only at the SQL and fleet
// boundaries. RecordTypes() deliberately OMITS joined and unnested
// declarations -- this port carries them opaquely -- so for such metadata
// the line below returns a PARTIAL view, and a run over it writes a header
// vouching for a set that can never be complete. The reader below the
// relational layer has no completeness gate to catch that.
//
// The two callers inside this repo already refuse it before opening a
// store, which is cheaper and says so earlier. This is the check that
// makes the invariant belong to the COLLECTOR rather than to whoever
// happens to call it -- the same reason the entry stamps are set by the
// writer instead of trusted from its caller.
func openStatisticsStoreAndVersion(
	rtx *FDBRecordContext,
	storeBuilder func(*FDBRecordContext) (*FDBRecordStore, error),
	storeSubspace *subspace.Subspace,
) (*FDBRecordStore, map[string]*RecordType, int64, error) {
	store, sErr := storeBuilder(rtx)
	if sErr != nil {
		return nil, nil, 0, sErr
	}
	if *storeSubspace == nil {
		*storeSubspace = store.Subspace()
	}
	if md := store.GetRecordMetaData(); md.DeclaresSyntheticRecordTypes() {
		return nil, nil, 0, &SyntheticRecordTypesNotModeledError{
			TypeNames: md.SyntheticRecordTypeNames(),
		}
	}
	declaredTypes := store.GetRecordMetaData().RecordTypes()
	// The read version of the LAST batch stamps the run. Collection
	// spans transactions, so no single version describes all of it;
	// this one bounds how recent the newest reading is.
	//
	// Propagated, not swallowed, and the argument is stronger here than
	// on the read side: this version is PERSISTED. Swallowing it stamps
	// the entry with 0 or with a previous batch's version, the freshness
	// gate then refuses the schema on every plan, and the operator sees
	// a silent refusal instead of the cluster's actual error.
	v, vErr := rtx.ReadTransaction(true).GetReadVersion().Get()
	if vErr != nil {
		return nil, nil, 0, vErr
	}
	// THE OLDEST batch stamps the run, not the newest.
	//
	// Collection spans transactions, so no single version describes all of
	// it. Recording the LAST one dates the set by its most recent reading,
	// which makes the whole set look as fresh as its freshest part -- so a
	// long collection can hold counts already past the freshness bound while
	// the reader treats the set as good for another full window.
	//
	// The oldest is the conservative direction: age is then judged from the
	// stalest observation in the set, so the gate expires it no later than
	// the truth and never later than it should.
	return store, declaredTypes, v, nil
}

// BOUND THE BATCH BY TIME AND BYTES, NOT ONLY BY ROWS.
//
// A row limit alone bounds nothing an FDB transaction cares about: a
// record can be a hundred bytes or, split across KV pairs, hundreds of
// kilobytes, so the default 1000-row batch is anywhere from ~100KB to
// hundreds of megabytes. The large end exceeds the 5s limit, db.Run
// retries it, and it exceeds the limit again -- so collection fails on
// exactly the stores whose size makes it worth collecting.
//
// FailOnScanLimitReached stays false (the default), so reaching either
// limit STOPS the cursor with a continuation rather than erroring. The
// loop below already routes HasStoppedBeforeEnd through that
// continuation, so a bounded batch resumes in the next transaction and
// the total stays exact.
//
// Built from DefaultExecutePropertiesIn, never a bare struct literal.
// The zero value gets three separate behaviours by accident: ScanState
// nil (the seeded-simulation seam -- see ScanState's doc comment, which
// names the raw-literal case exactly), StreamingModeSmall (the slowest
// mode, on a job that is nothing but a full-store scan), and snapshot
// isolation.
//
// Snapshot is right here, so it is set EXPLICITLY rather than inherited:
// a serializable full-store scan adds a read conflict range over the
// whole store, so any concurrent write would abort a collection that is
// by design an offline job running against a live store. Counting is a
// read; it must not make writers fail.
func collectScanProperties(rtx *FDBRecordContext, opts CollectOptions) ScanProperties {
	return ScanProperties{
		ExecuteProperties: DefaultExecutePropertiesIn(rtx.Env()).
			WithIsolationLevel(IsolationLevelSnapshot).
			WithReturnedRowLimit(opts.batchSize()).
			WithTimeLimit(opts.timeLimit()).
			WithScannedBytesLimit(opts.scannedBytesLimit()),
		CursorStreamingMode: StreamingModeIterator,
	}
}

// The cap has to fire DURING the scan or it bounds nothing.
// Applying it only to the finished tally — which is what this
// did — reads and decodes every row of a million-row type and
// then throws the number away, so the knob documented as
// limiting work limited only the output.
//
// Once a type is over, it is ABANDONED: no further counting,
// and it lands in Skipped. The count is then meaningless and
// is not reported, which is the same contract as before —
// absent, never partial — reached without the work.
func scanStatisticsBatch(
	ctx context.Context,
	cur RecordCursor[*FDBStoredRecord[proto.Message]],
	priorCounts map[string]int64,
	res *statsBatchResult,
	maxPerType int64,
) error {
	for {
		r, cErr := cur.OnNext(ctx)
		if cErr != nil {
			return cErr
		}
		if !r.HasNext() {
			// No next: either the scan is exhausted or the batch limit
			// stopped it. HasStoppedBeforeEnd distinguishes them, and
			// conflating the two would silently truncate the count.
			if !r.HasStoppedBeforeEnd() {
				res.done = true
				return nil
			}
			c, bErr := r.GetContinuation().ToBytes()
			if bErr != nil {
				return bErr
			}
			if c == nil {
				res.done = true
			}
			res.continuation = c
			return nil
		}
		rec := r.GetValue()
		if rec != nil && rec.RecordType != nil {
			name := rec.RecordType.Name
			res.counts[name]++
			if maxPerType > 0 && priorCounts[name]+res.counts[name] > maxPerType {
				// Stop here: nothing collected after this point can be
				// used, so reading it is pure cost.
				res.capped[name] = struct{}{}
				res.scanned++
				return nil
			}
		}
		res.scanned++
	}
}

func buildAbortedCollectionReport(cappedTypes map[string]struct{}, scanned, maxPerType int64) *CollectionReport {
	report := &CollectionReport{
		Collected:      map[string]RecordTypeStatistic{},
		Skipped:        map[string]string{},
		RecordsScanned: scanned,
	}
	for name := range cappedTypes {
		report.Skipped[name] = fmt.Sprintf(
			"exceeds MaxRecordsPerType (%d); collection aborted and stored nothing",
			maxPerType)
	}
	return report
}

// SEED EVERY DECLARED TYPE AT ZERO.
//
// Counting only what the scan observed would leave a declared type with no
// rows ABSENT — and the reader requires every declared type to be present,
// so ONE empty table would refuse statistics for the whole schema,
// permanently, until somebody inserted a row. A freshly created schema is
// mostly empty tables, so the feature would be off exactly where it had just
// been switched on.
//
// An exact 0 from a full scan is as trustworthy as an exact 5, and it is not
// a hazard downstream: NewCollectedStatistics clamps a count below 1 up to 1,
// so an empty table costs as a one-row table rather than collapsing every
// cost above it to zero. ABSENT stays reserved for "not counted" — a capped
// type — which is a different fact from "counted, and there were none".
func buildCollectionReport(
	counts map[string]int64,
	declaredTypes map[string]*RecordType,
	collectedAtVersion, scanned int64,
) *CollectionReport {
	for name := range declaredTypes {
		if _, seen := counts[name]; !seen {
			counts[name] = 0
		}
	}

	// The cap is applied DURING the scan and aborts the run above, so nothing
	// here can be over it — this loop only turns finished tallies into the
	// report.
	report := &CollectionReport{
		Collected:      make(map[string]RecordTypeStatistic),
		Skipped:        map[string]string{},
		RecordsScanned: scanned,
	}
	for name, c := range counts {
		report.Collected[name] = RecordTypeStatistic{
			Count:              c,
			CollectedAtVersion: collectedAtVersion,
		}
	}
	return report
}

// writeStatistics replaces a store's statistics atomically: the previous set is
// cleared and the new one written in ONE transaction, so a reader never sees a
// half-updated mixture of two runs. A mixture would be worse than either, since
// counts from different versions are not comparable.
//
// THE TIMESTAMP IS DRAWN HERE, from the DST env rather than time.Now, and that
// is a requirement rather than a style: these bytes are PERSISTED, so a raw
// wall-clock read makes a seeded simulation run unreplayable (RFC-199 Tier 0).
// Env() is nil-safe and falls back
// to real time in production.
//
// Stamping here rather than in the caller also makes the stamp describe the
// WRITE, which is the instant a reader's freshness check is really about.
func writeStatistics(
	ctx context.Context,
	db *FDBDatabase,
	stats StatisticsSubspace,
	storeSubspace subspace.Subspace,
	report *CollectionReport,
	version int64,
	tags []string,
) (int64, error) {
	target := stats.forStore(storeSubspace)
	var nanos int64
	_, err := db.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		tx := rtx.Transaction()
		if err := applyTags(tx, tags); err != nil {
			return nil, err
		}
		// The DST seam, not time.Now: these bytes are persisted.
		nanos = rtx.Env().Now().UnixNano()
		begin, end := target.FDBRangeKeys()
		tx.ClearRange(fdb.KeyRange{Begin: fdb.Key(begin.FDBKey()), End: fdb.Key(end.FDBKey())})
		tx.Set(target.Pack(statisticsHeaderKey), packStatistic(RecordTypeStatistic{
			Count:                int64(len(report.Collected)),
			CollectedAtVersion:   version,
			CollectedAtUnixNanos: nanos,
		}))
		for name, st := range report.Collected {
			// Readers require each entry's stamps to match the header, regardless
			// of the report's input stamps. This updates the stored copy only.
			st.CollectedAtVersion = version
			st.CollectedAtUnixNanos = nanos
			tx.Set(target.Pack(tuple.Tuple{name}), packStatistic(st))
		}
		return nil, nil
	})
	return nanos, err
}
