package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
	"unsafe"

	"fdb.dev/internal/fdbgo/transport"
	"fdb.dev/internal/fdbwire"
	"fdb.dev/internal/fdbwire/types"
)

// commit sends a CommitTransactionRequest to a commit proxy.
// ALL connection errors → commit_unknown_result, matching C++ AtMostOnce::True.
// No distinction between dial/send/response failure — C++ makes zero distinction
// (all are broken_promise → request_maybe_delivered → commit_unknown_result).
//
// On commit_unknown_result, runs commitDummyTransaction as a synchronization
// barrier before returning the error. This matches C++ NativeAPI.actor.cpp
// tryCommit() which calls commitDummyTransaction to confirm the original
// request is no longer in-flight before allowing OnError to retry.
func (input *commitInput) commit(ctx context.Context) (commitOutcome, error) {
	// Only a normal native return supplies an outcome. A defer would publish
	// zero CommitID bytes during panic unwinding, before any reply existed.
	// Unknown-result failures return only after their uncertainty barrier.
	result, err := input.commitNative(ctx)
	input.versionstamp.finishNative(result, err)
	return result, err
}

func (input *commitInput) commitNative(ctx context.Context) (result commitOutcome, err error) {
	proxy, commitEpoch, err := selectCommitProxyForAttempt(ctx, input)
	if err != nil {
		return result, err
	}
	result.epoch = commitEpoch

	resp, err := sendCommitToProxy(ctx, input, proxy)
	if err != nil {
		return result, err
	}

	return finishCommitReply(ctx, input, proxy, commitEpoch, resp.Body)
}

func selectCommitProxyForAttempt(ctx context.Context, input *commitInput) (*ProxyInfo, int64, error) {
	// beforeCommitProxySelect is the seam for the one window this function's
	// design is about: between the caller entering Commit (where the cache token
	// is captured) and the proxy selection below (where the attempt binds to a
	// cluster). A coordinator handoff landing exactly there is what used to strand
	// a commit with a token describing a cluster it never talked to, and no
	// arrangement of goroutines can hit a window this narrow reliably. Nil in
	// production; a test installs it to fire the handoff at that exact instant.
	if h := input.db.hooks.Load(); h != nil {
		if hook := h.beforeCommitProxySelect.Load(); hook != nil {
			(*hook)()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	// The epoch comes out of the SAME atomic load as the proxy, so it is the
	// epoch of the cluster this attempt actually binds to — not an approximation
	// of it, and not a value a handoff can overtake. There is no window here to
	// close by ordering, because there is only one load.
	//
	// What that buys is specific to the COMMIT path. A commit whose token says
	// "previous cluster" fails sameEpoch, which costs not only the install (a
	// cache miss, harmless) but the DURABLE FLOOR — and the floor is what stops a
	// lower GRV from the new cluster repopulating the cache underneath a commit
	// the caller has already been told succeeded. On the GRV path a refusal is
	// merely conservative; here it costs read-your-committed-writes, the
	// invariant the floor exists to hold.
	// Captured BEFORE the proxy load, so a topology change that lands between
	// the load and the wait below is not missed.
	noProxyChanged := input.db.waitProxiesChanged()
	proxy, commitEpoch, err := input.db.getCommitProxy()
	if err != nil {
		// No commit proxy is known. C++ load-balances the commit over the
		// empty set, which is Never() (LoadBalance.actor.h:752-762, reached from
		// tryCommit through getCommitProxies, NativeAPI.actor.cpp:2768-2774,
		// :6637-6643), raced against onProxiesChanged() (:6646-6649); a change
		// throws request_maybe_delivered, which tryCommit turns into
		// commit_unknown_result after its self-conflicting fence (:6730-6772).
		// So the commit waits for the proxy set to change, bounded by its
		// context, and fails as maybe-delivered through the same fence. (Go used
		// to fail at once with a Go-internal 1200, which a bounded retry owner
		// counted as an attempt during a recovery libfdb_c waits through.)
		select {
		case <-noProxyChanged:
		case <-ctx.Done():
		}
		return nil, 0, input.unknownResult(ctx)
	}
	return proxy, commitEpoch, nil
}

func sendCommitToProxy(ctx context.Context, input *commitInput, proxy *ProxyInfo) (transport.Response, error) {
	conn, permit, err := input.db.getOrDialForSend(ctx, proxy.Address)
	if err != nil {
		input.db.handleDialError(ctx, proxy.Address)
		return transport.Response{}, input.unknownResult(ctx)
	}

	defer permit.Release()
	replyToken, replyCh, replyHandle := conn.PrepareReplyTo(proxy.Token)
	replyCleanup := replyGuard{handle: replyHandle}
	defer replyCleanup.close()
	body, poolBuf := buildCommitInputRequest(input, replyToken)

	// Capture the proxy-change channel BEFORE sending the commit frame.
	// C++ captures onProxiesChanged before dispatch. If we captured after
	// SendFrame, a topology change between send and capture would close
	// the old channel and replace it — we'd get the fresh (unclosed)
	// channel and miss the change.
	proxiesChanged := input.db.waitProxiesChanged()

	if err := ctx.Err(); err != nil {
		replyHandle.Cancel()
		marshalBufPool.Put(poolBuf)
		return transport.Response{}, err
	}
	// Native owner drop cancels only this wait; queued bytes own their storage
	// independently and may still reach the server after the actor is gone.
	_, sendErr := conn.SendFrameEagerContextOrdered(ctx, proxy.Token, body, permit)
	marshalBufPool.Put(poolBuf)
	if sendErr != nil {
		replyHandle.Cancel()
		if ctx.Err() != nil {
			return transport.Response{}, ctx.Err()
		}
		input.db.handleConnError(proxy.Address, conn)
		return transport.Response{}, input.unknownResult(ctx)
	}

	// Wait for reply or proxy-change (commit_unknown_result either way).
	resp, err := waitReplyOrProxiesChanged(replyCh, ctx, proxiesChanged)
	if err != nil {
		replyHandle.Cancel()
		return transport.Response{}, input.unknownResult(ctx)
	}
	replyCleanup.release()
	if resp.Err != nil {
		if !isEndpointNotFound(resp.Err) {
			input.db.handleConnError(proxy.Address, conn)
		}
		return transport.Response{}, input.unknownResult(ctx)
	}
	return resp, nil
}

func finishCommitReply(ctx context.Context, input *commitInput, proxy *ProxyInfo, epoch int64, body []byte) (commitOutcome, error) {
	result, commitErr := parseCommitOutcome(body)
	result.epoch = epoch
	if result.conflictReply && result.hasConflictIndices {
		// The indices name the read_conflict_ranges this request shipped (NativeAPI.actor.cpp:6711-6716).
		result.conflictingKeys = newConflictingKeyMap(result.conflictIndices, input.readConflicts)
	}
	if commitErr != nil {
		var fdbErr *wire.FDBError
		if !errors.As(commitErr, &fdbErr) {
			// An undecodable post-send reply cannot establish whether the commit applied.
			// Fence it like a lost reply before reporting commit_unknown_result.
			return result, input.unknownResult(ctx)
		}
	}
	// An IN-BAND maybeDelivered error means the commit proxy died while
	// answering, so whether the mutation landed is UNKNOWN. It arrives here and
	// not in the four transport arms above, which already map their failures to
	// commit_unknown_result.
	//
	// C++ commits through basicLoadBalance with AtMostOnce::True
	// (NativeAPI.actor.cpp:6638-6643), and that arm converts rather than
	// retries: `if (atMostOnce) throw request_maybe_delivered()`
	// (LoadBalance.actor.h:828-830). The single-proxy path does the same through
	// brokenPromiseToMaybeDelivered (NativeAPI.actor.cpp:6633). A commit is NEVER
	// re-sent on this class -- that would risk applying it twice -- which is why
	// this converts and the GRV path continues.
	//
	// Go normalises maybeDelivered to commit_unknown_result AT THIS BOUNDARY
	// rather than raising 1030 and mapping later; that is what the four
	// transport arms above already do, so this arm now agrees with its siblings.
	if dispositionForReplyError(commitErr, true) == replyConvertToMaybeDelivered {
		input.db.noteBrokenPromise(commitErr, proxy.Address, proxy.Token)
		// Convert ONLY. No handleConnError, deliberately,
		// and deliberately unlike the four transport arms above: those fire when
		// the connection genuinely died, whereas here a well-formed reply just
		// arrived on a healthy connection and it is the PROXY that is going
		// away. C++ agrees -- basicLoadBalance's AtMostOnce::True arm throws
		// and touches neither the address's failure state nor the connection
		// (only the endpoint, genericactors.actor.h:397-402). Closing
		// the pooled conn here would evict it for every user of that ADDRESS.
		//
		// This DOES newly route an in-band 1100 into commitDummyTransaction
		// below, which is correct -- C++ tryCommit does exactly that on
		// request_maybe_delivered before throwing commit_unknown_result.
		commitErr = &wire.FDBError{Code: ErrCommitUnknownResult}
	}
	if commitErr != nil && !input.isDummy {
		var fdbErr *wire.FDBError
		if errors.As(commitErr, &fdbErr) && (fdbErr.Code == ErrCommitUnknownResult || fdbErr.Code == ErrClusterVersionChanged) {
			if err := input.commitDummyTransaction(ctx); err != nil {
				return result, err
			}
		}
	}
	return result, commitErr
}

// C++ tryCommit lets a failed fence escape instead of reporting an unfenced 1021
// (NativeAPI.actor.cpp:6749-6750).
func (input *commitInput) unknownResult(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !input.isDummy {
		if err := input.commitDummyTransaction(ctx); err != nil {
			return err
		}
	}
	return &wire.FDBError{Code: ErrCommitUnknownResult}
}

// commitDummyTransaction prevents the uncertain original from committing later.
// Only a successful fence or tenant_not_found proves that (NativeAPI.actor.cpp:6306-6344).
func (input *commitInput) commitDummyTransaction(ctx context.Context) error {
	writeConflicts := input.writeConflicts
	readConflicts := input.readConflicts
	if len(writeConflicts) == 0 {
		return nil // no write conflicts → read-only, nothing to synchronize
	}

	// Captured ranges are unprefixed: the same-tenant dummy's marshal applies
	// the prefix once, matching C++ TenantPrefixPrepended::False (:6322).
	key := intersectConflictRanges(writeConflicts, readConflicts)

	// Reset clears conflict ranges, so every retried dummy must reinstall the fence key.
	backoff := defaultBackoff
	dummyRetries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err // cancelled: C++ cancels the fence actor; never an unfenced 1021
		}

		// A raw dummy on an unprefixed tenant key fences nothing. C++ retains
		// the original tenant and uses RAW_ACCESS only without one (:6309-6322).
		dummy := &Transaction{
			db:           input.db,
			txOptions:    txOptions{tenantId: input.tenantID},
			creationTime: time.Now(),
			isDummy:      true, // prevents recursive commitDummyTransaction
		}
		if input.tenantID == NoTenantID {
			dummy.writeSystemKeys = true // RAW_ACCESS equivalent
			dummy.readSystemKeys = true  // RAW_ACCESS equivalent
		}
		// C++ tryCommit requests a risky GRV when no read version exists (:6578).
		dummy.causalReadRisky = true
		dummy.lockAware = true

		// C++ commitDummyTransaction (NativeAPI.actor.cpp:6328-6330) adds ONLY a
		// read + write conflict range over the key and commits — it does NOT write
		// any value. The write conflict range alone makes the txn non-no-op
		// (Commit's read-only fast path returns early only when BOTH len(muts)==0
		// AND nWriteConflicts==0, transaction.go:1160), so no value mutation is
		// needed as a "force non-no-op".
		//
		// A dummy.Set(key, "") here is a divergence that CORRUPTS data: `key` is a
		// user conflict key from the original transaction (e.g. a record's unsplit
		// key). Committing SET(key, "") overwrites that record with an empty value,
		// which a later read sees as present-empty — the root cause of the
		// concurrent-ingest "union descriptor does not contain any known record
		// type" deserialize failures.
		dummy.addReadConflictForKey(key)
		dummy.addWriteConflictForKey(key)

		// Use uppercase Commit() which fetches a read version before
		// sending the request. Without a read version, ReadSnapshot=0
		// is sent to FDB which crashes the server.
		err := dummy.Commit(ctx)
		if err == nil {
			return nil // dummy committed — the original is no longer in flight
		}
		var fdbErr *wire.FDBError
		if !errors.As(err, &fdbErr) {
			return err
		}
		if fdbErr.Code == ErrTenantNotFound {
			return nil // the tenant is gone, so the original cannot commit either
		}
		if !onErrorRetryable(fdbErr.Code) {
			return err
		}
		// Count the dummy's retries like C++: its errors route
		// through tr.onError (NativeAPI.actor.cpp:6341), which ticks
		// the same per-code counters as any transaction. RFC-097.
		dummyRetries++
		input.db.countRetryAndLog(ctx, fdbErr.Code, dummyRetries)
		if err := backoffSleep(ctx, dummyRetryBackoff(backoff, rand.Float64())); err != nil {
			return err
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// dummyRetryBackoff returns d scaled by rand01 ∈ [0,1) — the C++ getBackoff law
// (NativeAPI.actor.cpp:6109, `returnedBackoff *= deterministicRandom()->random01()`).
// C++ commitDummyTransaction retries via `wait(tr.onError(e))` (NativeAPI.actor.cpp:6331),
// which calls getBackoff, so the dummy's sleep is uniform in [0, backoff) — NOT the ±10%
// [0.9,1.1) band Go used before. Matching C++ is both faithful AND a strictly wider spread
// than ±10%, so it breaks coordinated retry-storm thundering herds even better. The caller
// passes rand.Float64() (a fresh draw per retry); rand01 is a parameter so the law is unit-
// testable without a package-global seam.
func dummyRetryBackoff(d time.Duration, rand01 float64) time.Duration {
	if d <= 0 {
		return d
	}
	return time.Duration(float64(d) * rand01)
}

// onErrorRetryable reports whether OnError retries `code`. It is the SINGLE
// source of the Go client's onError-retryable set — called by both
// Transaction.OnError (as its retryability guard) and commitDummyTransaction's
// retry — so the two can never drift (RFC-105). It equals C++ Transaction::onError's
// retry set (NativeAPI.actor.cpp:7743-7768) PLUS documented Go extensions:
//   - cluster_version_changed (1039): C++ retries it in the MULTI-VERSION layer
//     (MultiVersionTransaction.actor.cpp:1740, updateTransaction+retry), NOT
//     NativeAPI::onError; Go has no MVC layer so OnError owns it — MAYBE_COMMITTED,
//     made idempotency-safe by the self-conflicting deep-copy. Do NOT "fix" this
//     to the literal NativeAPI behavior; it would break cluster-version-change retry.

// FDB 7.4+ throttled_hot_shard (1235) and range_locked (1242) are excluded:
// the pinned 7.3.77 client returns those input codes unchanged.
//
// fdb.IsRetryable is a DIFFERENT predicate (fdb_error_predicate, 12 codes — it
// EXCLUDES 1079/1235/1242 and includes only the C-API contract set); do not
// conflate the two.
func onErrorRetryable(code int) bool {
	switch code {
	case ErrTransactionTooOld, ErrFutureVersion,
		ErrNotCommitted, ErrDatabaseLocked, ErrProcessBehind,
		ErrBatchTransactionThrottled, ErrTagThrottled, ErrProxyTagThrottled,
		ErrBlobGranuleRequestFailed,
		ErrCommitUnknownResult, ErrClusterVersionChanged,
		ErrProxyMemoryLimitExceeded, ErrGrvProxyMemoryLimit:
		return true
	default:
		return false
	}
}

// intersectConflictRanges returns the begin key of the range present in both the
// write and read conflict sets — the dummy transaction's single-key conflict key.
// Mirrors C++ NativeAPI.actor.cpp:6745: commitDummyTransaction barriers on
// singleKeyRange(intersects(write_conflict_ranges, read_conflict_ranges).get().begin).
// Uses the shared O(n log n) sorted-merge (intersectRanges), so it picks the SAME
// overlap begin C++ would. Falls back to writes[0].Begin when the sets are disjoint:
// C++ relies on makeSelfConflicting having guaranteed a non-empty intersection, which
// Commit also guarantees; only a direct barrier call on hand-built ranges can reach it.
func intersectConflictRanges(writes, reads []KeyRange) []byte {
	if kr, ok := intersectRanges(writes, reads); ok {
		return kr.Begin
	}
	return writes[0].Begin
}

// metadataVersionKey is \xff/metadataVersion — the only key exempt from tenant prefix.
var metadataVersionKey = []byte("\xff/metadataVersion")

// buildCommitTransactionRequest constructs the full request with
// typed mutations and conflict ranges — no pre-serialization blobs.
//
// The zero-copy unsafe cast in buildCommitTransactionRequest depends on
// Mutation and MutationRef having BIT-IDENTICAL memory layouts. A size
// match alone is insufficient — a field reorder that preserves total
// size would break silently. Pin per-field offsets at compile time so
// any future field addition / reorder / type swap fails the build.
var (
	_ [unsafe.Sizeof(Mutation{})]byte         = [unsafe.Sizeof(types.MutationRef{})]byte{}
	_ [unsafe.Offsetof(Mutation{}.Type)]byte  = [unsafe.Offsetof(types.MutationRef{}.MutType)]byte{}
	_ [unsafe.Offsetof(Mutation{}.Key)]byte   = [unsafe.Offsetof(types.MutationRef{}.Param1)]byte{}
	_ [unsafe.Offsetof(Mutation{}.Value)]byte = [unsafe.Offsetof(types.MutationRef{}.Param2)]byte{}
	_ [unsafe.Sizeof(Mutation{}.Type)]byte    = [unsafe.Sizeof(types.MutationRef{}.MutType)]byte{}
	_ [unsafe.Sizeof(Mutation{}.Key)]byte     = [unsafe.Sizeof(types.MutationRef{}.Param1)]byte{}
	_ [unsafe.Sizeof(Mutation{}.Value)]byte   = [unsafe.Sizeof(types.MutationRef{}.Param2)]byte{}
)

// Pool for conflict range slices. Avoids per-commit alloc.
var crSlicePool = sync.Pool{New: func() any { s := make([]types.KeyRangeRef, 0, 8); return &s }}

// Pool for the scratch mutation slice, used when the request's mutations differ
// from the captured ones (a tenant prefix, a single-key clear's compact form).
// Otherwise the request reuses the captured mutations' backing array via the
// zero-copy cast.
var mutSlicePool = sync.Pool{New: func() any { s := make([]types.MutationRef, 0, 8); return &s }}

// clearAndReturn zeroes a pooled slice and returns it to pool. The clear is
// mandatory for slices whose elements hold []byte references: the mutation
// scratch keeps the (prefixed) key and — for non-ClearRange mutations — the
// original application value buffer (up to 100KB); the conflict-range slices
// keep begin/end key bytes. Without it, sync.Pool pins those buffers reachable
// from the global pool long after the transaction is reset. Clearing the FULL
// capacity (not just len) drops references in slots a larger earlier commit
// populated, so a later smaller commit can't leave stale ones behind.
func clearAndReturn[T any](pool *sync.Pool, s *[]T) {
	full := (*s)[:cap(*s)]
	clear(full)
	*s = full[:0]
	pool.Put(s)
}

// marshalBufPool pools the serialization buffer for CommitTransactionRequest.
// Avoids ~11% of total commit-path allocations. Uses *[]byte to avoid
// interface boxing allocation (same pattern as writeFramePool).
var marshalBufPool = sync.Pool{New: func() any {
	b := make([]byte, 0, 4096)
	return &b
}}

func buildCommitInputRequest(input *commitInput, replyToken transport.UID) (body []byte, poolBuf *[]byte) {
	muts := input.muts
	readSnap, writeSnap := input.readConflicts, input.writeConflicts
	readSnapshotVersion := input.readVersion

	// Zero-copy reinterpret: Mutation and MutationRef have identical memory layout
	// (uint8 + []byte + []byte). Avoid copying 200+ mutations per batch.
	mutations := *(*[]types.MutationRef)(unsafe.Pointer(&muts))

	readCRSlice, readCRs := copyConflictRangesPooled(readSnap)
	writeCRSlice, writeCRs := copyConflictRangesPooled(writeSnap)

	// C++ applyTenantPrefix: when a tenant is set, prepend 8-byte big-endian tenant ID
	// to all mutation keys, read/write conflict range keys. Skip metadataVersionKey.
	//
	// mutScratch is borrowed here, or below for a single-key clear. The zero-copy cast above
	// aliases input.muts' backing array, so prefixing m.Param1/Param2 in place
	// would corrupt the persistent buffer and double-prefix on any rebuild
	// (e.g. a re-Commit without an intervening reset). C++ avoids this by
	// building a fresh VectorRef<MutationRef> (applyTenantPrefix, NativeAPI.actor.cpp:6523:
	// `updatedMutations`, `withPrefix` allocating, then `req.transaction.mutations = updatedMutations`)
	// and by passing the request to tryCommit by value. We mirror that: copy the
	// mutation headers into a pooled scratch slice and prefix THAT. The conflict
	// ranges already build fresh KeyRangeRef copies above, so they are not aliased.
	var mutScratch *[]types.MutationRef
	if input.tenantID >= 0 {
		mutations, mutScratch = applyCommitTenantPrefix(input.tenantID, mutations, readCRs, writeCRs)
	}

	// MutationRef::serialize sends a ClearRange of exactly one key, [k, k\x00), as
	// (k\x00, empty), and the commit proxy expands it again
	// (CommitTransaction.h:318-334, 362). The rewrite happens after the tenant
	// prefix, as in C++, and on the scratch copy: the zero-copy cast aliases
	// the captured mutations.
	mutations, mutScratch = rewriteSingleKeyClears(mutations, mutScratch)

	// C++ CommitTransactionRequest flags (CommitProxyInterface.h):
	//   FLAG_IS_LOCK_AWARE = 0x1 — allows system key writes through resolver
	//   FLAG_FIRST_IN_BATCH = 0x2
	//   FLAG_BYPASS_STORAGE_QUOTA = 0x4
	var flags uint32
	if input.lockAware {
		flags |= 0x1 // FLAG_IS_LOCK_AWARE
	}
	req := types.CommitTransactionRequest{
		Transaction: types.CommitTransactionRef{
			ReadConflictRanges:  readCRs,
			WriteConflictRanges: writeCRs,
			Mutations:           mutations,
			ReadSnapshot:        readSnapshotVersion,
			// NativeAPI.actor.cpp:6887-6889.
			Report_conflicting_keys: input.reportConflictingKeys,
			// Lock_aware is intentionally NOT set: libfdb_c sets only the request FLAG
			// (FLAG_IS_LOCK_AWARE below; NativeAPI.actor.cpp:6878) and the commit proxy re-derives
			// transaction.lock_aware from the flag server-side (CommitProxyServer.actor.cpp:221).
			// Setting the CommitTransactionRef.lock_aware field made Go's commit bytes carry an extra
			// lock_aware=true flatbuffer scalar libfdb_c omits — a wire divergence on every lock-aware
			// commit (behaviorally benign, but the wire is the hard line).
		},
		Flags:       flags,
		Reply:       types.ReplyPromise{Token: wire.UIDFromParts(replyToken.First, replyToken.Second)},
		TenantInfo:  types.TenantInfo{TenantId: input.tenantID},
		SpanContext: input.span, // RFC-115 §4
	}
	// tagSet is Optional<TagSet>; C++ assigns it only when the set is non-empty
	// (NativeAPI.actor.cpp:6815-6816), leaving the field absent otherwise rather
	// than sending an empty one.
	if ts := encodeTagSet(input.tags); ts != nil {
		req.HasTagSet = true
		req.TagSet = ts
	}

	// Marshal with pooled buffer.
	bufp := marshalBufPool.Get().(*[]byte)
	result := req.MarshalFDBPooled(*bufp)
	*bufp = result // track capacity for pool reuse

	// Return pooled slices. Safe after marshal: MarshalFDBPooled copies bytes
	// into result, so the scratch/conflict slices are no longer referenced.
	if mutScratch != nil {
		*mutScratch = mutations
		clearAndReturn(&mutSlicePool, mutScratch)
	}
	*readCRSlice = readCRs
	clearAndReturn(&crSlicePool, readCRSlice)
	*writeCRSlice = writeCRs
	clearAndReturn(&crSlicePool, writeCRSlice)

	return result, bufp
}

func copyConflictRangesPooled(ranges []KeyRange) (*[]types.KeyRangeRef, []types.KeyRangeRef) {
	slicePtr := crSlicePool.Get().(*[]types.KeyRangeRef)
	crs := (*slicePtr)[:0]
	for _, kr := range ranges {
		crs = append(crs, types.KeyRangeRef{Begin: kr.Begin, End: kr.End})
	}
	return slicePtr, crs
}

func applyCommitTenantPrefix(tenantID int64, mutations []types.MutationRef, readCRs, writeCRs []types.KeyRangeRef) ([]types.MutationRef, *[]types.MutationRef) {
	mutScratch := mutSlicePool.Get().(*[]types.MutationRef)
	mutations = append((*mutScratch)[:0], mutations...)

	var prefix [8]byte
	binary.BigEndian.PutUint64(prefix[:], uint64(tenantID))
	for i := range mutations {
		m := &mutations[i]
		if !bytes.Equal(m.Param1, metadataVersionKey) {
			m.Param1 = append(prefix[:], m.Param1...)
			if m.MutType == uint8(MutClearRange) {
				m.Param2 = append(prefix[:], m.Param2...)
			} else if m.MutType == uint8(MutSetVersionstampedKey) {
				// The last 4 bytes of the key are a LE uint32 offset where the
				// versionstamp should be placed. After prepending the tenant
				// prefix, the offset must be adjusted by the prefix length.
				// Matches C++ applyTenantPrefix (NativeAPI.actor.cpp:6533-6536).
				if len(m.Param1) >= 4 {
					off := binary.LittleEndian.Uint32(m.Param1[len(m.Param1)-4:])
					off += 8 // tenant prefix is 8 bytes
					binary.LittleEndian.PutUint32(m.Param1[len(m.Param1)-4:], off)
				}
			}
		}
	}
	prefixConflictRanges(prefix[:], readCRs)
	prefixConflictRanges(prefix[:], writeCRs)
	return mutations, mutScratch
}

func prefixConflictRanges(prefix []byte, crs []types.KeyRangeRef) {
	for i := range crs {
		cr := &crs[i]
		if !bytes.Equal(cr.Begin, metadataVersionKey) {
			cr.Begin = append(prefix, cr.Begin...)
			cr.End = append(prefix, cr.End...)
		}
	}
}

func rewriteSingleKeyClears(mutations []types.MutationRef, mutScratch *[]types.MutationRef) ([]types.MutationRef, *[]types.MutationRef) {
	for i := range mutations {
		if !isSingleKeyClear(&mutations[i]) {
			continue
		}
		if mutScratch == nil {
			mutScratch = mutSlicePool.Get().(*[]types.MutationRef)
			mutations = append((*mutScratch)[:0], mutations...)
		}
		m := &mutations[i]
		m.Param1, m.Param2 = m.Param2, nil
	}
	return mutations, mutScratch
}

// isSingleKeyClear reports a ClearRange [k, k\x00): C++ equalsKeyAfter(param1, param2).
func isSingleKeyClear(m *types.MutationRef) bool {
	return m.MutType == uint8(MutClearRange) && len(m.Param2) == len(m.Param1)+1 &&
		m.Param2[len(m.Param1)] == 0 && bytes.Equal(m.Param2[:len(m.Param1)], m.Param1)
}

// parseCommitReply preserves the transaction-local decoder entry for callers
// that already own the transaction state. Detached commits use the pure decoder.
func (tx *Transaction) parseCommitReply(data []byte) error {
	outcome, err := parseCommitOutcome(data)
	if err == nil {
		tx.committedVersion, tx.txnBatchId = outcome.version, outcome.batchID
	}
	return err
}

func parseCommitOutcome(data []byte) (commitOutcome, error) {
	var r wire.Reader
	if err := wire.ReadErrorOrInto(data, &r); err != nil {
		return commitOutcome{}, fmt.Errorf("commit: %w", err)
	}
	var reply types.CommitID
	if err := reply.UnmarshalFromReader(&r); err != nil {
		return commitOutcome{}, fmt.Errorf("commit: %w", err)
	}
	// A conflict can arrive IN-BAND: with report_conflicting_keys set, the
	// proxy replies CommitID{version: invalidVersion, conflictingKRIndices}
	// instead of an ErrorOr not_committed (CommitProxyServer.actor.cpp:
	// 2448-2466). C++ maps that shape to not_committed (NativeAPI.actor.cpp:
	// 6653 success-gate, :6726 throw). Without this check a conflict-shaped
	// CommitID would read as a SUCCESSFUL commit at version -1.
	if reply.Version == InvalidVersion {
		return commitOutcome{
			conflictReply:      true,
			conflictIndices:    reply.ConflictingKRIndices,
			hasConflictIndices: reply.HasConflictingKRIndices,
		}, &wire.FDBError{Code: ErrNotCommitted}
	}
	return commitOutcome{version: reply.Version, batchID: reply.TxnBatchId}, nil
}
