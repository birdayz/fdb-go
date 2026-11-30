// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"bytes"
	"math"
	"time"

	"fdb.dev/internal/recordlayer/query/executor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/resultset"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/recordlayer"
)

// optInt64 reads an option as an int64, accepting either an int or an
// int64 stored value (the option-default map uses both — MAX_ROWS /
// scanned-rows are int, scanned-bytes / time are int64). Returns fallback
// when the option is absent or of an unexpected type.
func optInt64(opts *api.Options, name api.OptionName, fallback int64) int64 {
	switch v := opts.Get(name).(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case int32:
		return int64(v)
	default:
		return fallback
	}
}

// pageRowBudget returns the maximum number of rows the MAIN plan's current page
// must produce given the active JDBC MAX_ROWS returned-row cap, or 0 when no cap
// is active (unbounded page). Bounding the page cursor's ReturnedRowLimit to
// this stops fetchPage from materializing the entire underlying result into
// r.buf when a returned-row cap is set without a per-page scan limit
// (RFC-106a §3). The budget is EXACT — remaining emit is precisely the rows this
// statement can still consume — so it never under-produces (no row loss). SQL
// LIMIT/OFFSET no longer participates here (RFC-128): scan-bounding for a plain
// LIMIT is carried by the RecordQueryLimitPlan operator's ReturnedRowLimit =
// offset+limit (executor.go executeLimit). DML plans report an affected-row
// count, not a result set, so the cap must NOT bound their scan.
func (r *paginatingRows) pageRowBudget() int {
	if r.isUpdate { // DML (INSERT/UPDATE/DELETE): never bound the scan
		return 0
	}
	rowCap := int64(math.MaxInt64)
	if r.maxRows > 0 && r.maxRows < math.MaxInt32 && r.maxRows < rowCap {
		rowCap = r.maxRows
	}
	if rowCap == math.MaxInt64 {
		return 0 // no active returned-row cap → leave the page unbounded
	}
	remainingEmit := rowCap - r.emitted
	if remainingEmit <= 0 {
		return 0 // cap already reached; Next() EOFs before this is used
	}
	if remainingEmit > math.MaxInt32 {
		return 0
	}
	return int(remainingEmit)
}

// options is the option set captured when the statement executed (the
// connection's, for a result set built without one).
func (r *paginatingRows) options() *api.Options {
	if r.opts != nil {
		return r.opts
	}
	return r.conn.Options()
}

func (r *paginatingRows) pageTimeLimit() time.Duration {
	limit := txPageTimeLimit
	if r.retryTimeLimit > 0 && r.retryTimeLimit < limit {
		limit = r.retryTimeLimit
	}
	if millis := optInt64(r.options(), api.OptExecutionTimeLimit, 0); millis > 0 && millis <= txPageTimeLimit.Milliseconds() {
		limit = min(limit, time.Duration(millis)*time.Millisecond)
	}
	return limit
}

// executeProps builds the per-page ExecuteProperties for one fetchPage
// from the connection's api.Options (RFC-106a). All of these are PER-PAGE
// (a fresh cursor + transaction per page), matching Java's
// ExecuteProperties.setScannedRecordsLimit / setScannedBytesLimit /
// setTimeLimit. The statement-wide MAX_ROWS cap and the result-size byte
// cap are NOT here — they are enforced across pages in paginatingRows.Next.
//
// Defaults are inert: with no options set, OptExecutionScannedRowsLimit
// defaults to MaxInt32 and OptExecutionScannedBytesLimit to MaxInt64 — both
// sentinels that mean "no limit", so the produced ScannedRecordsLimit /
// ScannedBytesLimit are left 0 (the recordlayer "unlimited" value). This
// keeps the no-option path identical to the pre-RFC behavior.
func (r *paginatingRows) executeProps() recordlayer.ExecuteProperties {
	// Anchor the scan/time budget on the database's env clock. This path ALWAYS arms a time
	// limit (txPageTimeLimit below), and that limit decides where a page ends and therefore
	// which continuation the caller gets — so a wall-clock anchor would make a simulated run
	// page differently depending on how fast the machine was. A nil env (production) is the
	// wall clock, unchanged.
	props := recordlayer.DefaultExecutePropertiesIn(r.env())

	// DRY RUN is the statement's merged flag (carried on paginatingRows from
	// the cascadesPlan), read from the field so a later change of the
	// connection's DRY_RUN cannot change a statement already executing.
	props = props.WithDryRun(r.dryRun)
	if r.snapshot {
		props.IsolationLevel = recordlayer.SnapshotIsolation
	}

	opts := r.options()

	// Per-page time limit. The connection option (if set) is intersected
	// with the per-transaction CAP (txPageTimeLimit, 4s) so the FDB 5s hard
	// wall is never exceeded: the 4s cap is the ceiling and a smaller user
	// limit only narrows it — a larger user value can never raise the page
	// budget past the cap.
	props = props.WithTimeLimit(r.pageTimeLimit())

	// Per-page scanned-records limit. MaxInt32 is the "no limit" sentinel
	// (api default) — only wire a real (smaller) limit through.
	if rows := optInt64(opts, api.OptExecutionScannedRowsLimit, math.MaxInt32); rows > 0 && rows < math.MaxInt32 {
		props = props.WithScannedRecordsLimit(int(rows))
	}

	// Per-page scanned-bytes limit. MaxInt64 is the "no limit" sentinel.
	if bytesLimit := optInt64(opts, api.OptExecutionScannedBytesLimit, math.MaxInt64); bytesLimit > 0 && bytesLimit < math.MaxInt64 {
		props = props.WithScannedBytesLimit(bytesLimit)
	}

	// FailOnScanLimitReached: when set, a leaf cursor that hits its scan /
	// byte limit errors (54F01) instead of paginating (Java's
	// setFailOnScanLimitReached(true)). Default off.
	props.FailOnScanLimitReached = r.conn.failOnScanLimitReached

	// Inside an explicit transaction the scan/time/byte counters are
	// TRANSACTION-scoped (RFC-198 Decision 5): every page of every statement
	// charges one shared ScanLimiterState held on the embeddedTx, so N pages
	// get one budget against FDB's 5-second wall instead of N fresh 4s
	// budgets — Java's transaction-scoped ExecuteState plus its
	// transactionCreateTime anchor, reproduced by one object. The state's
	// time anchor is corrected to the read-version instant by
	// preflightTxBudget before each page. Auto-commit keeps the fresh
	// per-page state DefaultExecutePropertiesIn minted above — a page IS a
	// transaction there. The armed record/byte limits are opt-in, so the
	// whole-transaction tightening reaches only callers who armed them
	// (Decision 5a).
	if r.tx != nil {
		props.ScanState = r.tx.scanStateIn(r.env())
	}

	// RFC-130: thread the statement-wide ExecuteState into this page's props so
	// the in-memory buffering operators charge the shared memory byte budget.
	// The SAME pointer is assigned every page, so the budget survives the
	// per-page cursor rebuild — exactly as Java's ExecuteState survives
	// clearSkipAndLimit by being held by reference.
	props.State = r.execState

	return props
}

// pageContinuationState decides, from a drained page's terminal continuation + NoNextReason, whether the
// paginatingRows internal drain is (a) exhausted, (b) has a resumable byte continuation, or (c) must
// surface ScanLimitReachedError (→ 54F01). It is the PAGINATING counterpart to errIfDrainTruncated
// (recordlayer/cursor_util.go): the value-only drains there discard the continuation so they need only
// the IsOutOfBand() check; paginatingRows additionally consumes the resumable bytes.
//
// Exhaustion is decided by IsEnd() (≡ NoNextReason.SourceExhausted) — NEVER by ToBytes()==nil (RFC-127).
// A non-end StartContinuation has ToBytes()==nil, byte-identical to an EndContinuation; treating its nil
// bytes as exhaustion (the old code) would silently truncate the result set. This aligns Go with Java's
// invariant (RecordLayerIterator.java:91 gates end-of-results on SOURCE_EXHAUSTED, never bytes). For a
// non-end continuation with no resumable bytes, the internal drain re-executes the plan from
// r.continuation and so cannot resume-from-BEGIN like Java's client-driven iterator (it would re-buffer →
// infinite loop), so:
//   - out-of-band (scan/time/byte limit before any resumable progress) → 54F01 (avoids data loss + loop);
//   - in-band ReturnLimitReached with zero rows ⟹ a row limit of 0 (LIMIT 0): clean exhaustion, no data
//     lost. (SourceExhausted+nil-bytes is impossible — it is isEnd()==true, the first branch.)
//
// Use IsEnd, not bytes, to keep resource stops distinct from exhaustion and LIMIT 0.
// RFC-127 documents replay START states and record-key initial-attempt exceptions.
func pageContinuationState(cont recordlayer.RecordCursorContinuation, reason recordlayer.NoNextReason) (exhausted bool, contBytes []byte, err error) {
	if cont == nil || cont.IsEnd() {
		return true, nil, nil // SourceExhausted
	}
	b, e := cont.ToBytes()
	if e != nil {
		return false, nil, e
	}
	if b != nil {
		return false, b, nil // resumable position → keep draining
	}
	if reason.IsOutOfBand() {
		return false, nil, &recordlayer.ScanLimitReachedError{Reason: reason}
	}
	return true, nil, nil // ReturnLimitReached (LIMIT 0) — clean done
}

// fetchPage runs one page in a live transaction (the explicit one, an
// auto-commit statement's shared first transaction for its first page, or a
// fresh DB.Run one: runPage), creates the cursor hierarchy (or recreates it
// from the continuation), drains the cursor until it stops, and buffers the
// results.
//
// This matches Java's architecture: each transaction creates a fresh
// cursor hierarchy from the plan + continuation. The continuation
// carries ALL intermediate state (aggregate accumulators, sort buffers)
// serialized as protobuf. No cursor persists across transactions.
func (r *paginatingRows) fetchPage() error {
	c := r.conn

	// RFC-211 page/retry accounting. attempts counts CLOSURE ENTRIES, which is
	// what DB.Run's retry loop re-executes; everything past the first is a
	// retry. runInCapturedTx calls the closure directly for an explicit
	// transaction (no retry loop), so that path always contributes 0 — and if
	// the closure never runs at all (a terminated transaction), attempts stays
	// 0 and the subtraction below cannot go negative.
	r.execLog.addPage()
	attempts := 0

	// The page's OUTCOME is staged in locals and published to r only after the
	// page's transaction has succeeded.
	//
	// In auto-commit the closure below may run more than once (the body of a
	// DB.Run retry loop, or a first page rerun in DB.Run after its shared
	// transaction failed), and it RESUMES FROM r.continuation while clearing
	// r.buf at its top. Any position it writes to r before its transaction
	// commits is therefore position a re-execution inherits — and a re-execution
	// that inherits an already-advanced continuation resumes PAST the rows the
	// failed attempt drained, whose buffer it has just discarded. Those rows are
	// silently gone: no error, no duplicate, a short result set.
	//
	// The invariant is the ordinary transactional one — a result set's position
	// advances with the transaction that produced it, or not at all — and it is
	// kept structurally, by the assignment site, rather than by argument about
	// which failures can reach it.
	//
	// It is REACHED, not merely defended against. A SELECT page is not
	// necessarily read-only: storeIn opens the record store per page and does
	// NOT SetSkipPossiblyRebuild, so every page runs checkPossiblyRebuild, which
	// WRITES the store header when it upgrades a below-current format version,
	// when the record-count key changed, or when the metadata version moved (that
	// arm rebuilds indexes inline). A store written by an older writer — Java at
	// a lower FormatVersion is the ordinary case — therefore makes the FIRST page
	// of a plain auto-commit SELECT a write-carrying transaction, whose commit
	// goes to the resolver and can come back not_committed. Before this staging,
	// that conflict cost the caller page 1's rows with no error raised.
	//
	// r.buf needs no staging on the SUCCESS path: the closure truncates it at the
	// top of every attempt, so a retry cannot see a previous attempt's rows. It
	// does need clearing on the FAILURE path — see the error branch below.
	var pageExhausted bool
	var pageCont []byte

	// The statement-wide ExecuteState carries one more piece of PAGE POSITION,
	// and it lives too deep in the executor to stage as an outcome: the
	// recursive-CTE level count. A resumed recursive cursor deliberately does not
	// reset it (newRecursiveUnionCursor resets only on a nil continuation, or a
	// cyclic CTE that pages mid-recursion would never trip its cap), so an
	// attempt that walks k levels and then fails leaves those k counted and the
	// re-execution walks the same k again. A finite CTE near the 1000-level cap
	// then fails 54F01 with a depth it never actually reached.
	//
	// So it is snapshotted here and rolled back at the top of every attempt —
	// the same treatment r.buf gets, and for the same reason. The rollback must
	// be INSIDE the closure: the retry loop re-enters the closure without ever
	// returning here, so an error-path rollback would never run.
	//
	// The state's other member, the memory budget, is deliberately NOT rolled
	// back: it gauges LIVE bytes with paired release on teardown, so a failed
	// attempt returns it to its entry value on its own. See
	// ExecuteState.SnapshotRecursionLevels for the full statement-cumulative vs
	// page-positional split and where a future member belongs.
	recursionAtPageStart := r.execState.SnapshotRecursionLevels()

	// Every statement kind joins the explicit transaction captured at Execute
	// time (r.tx) — SELECT included, which is what gives an explicit
	// transaction read-your-writes and read conflict ranges (RFC-198
	// Decision 1). With no explicit transaction (r.tx == nil) the first page
	// runs in the transaction its planning read in when that is still usable
	// (statement_read.go), and commits it before the page is published; every
	// other page runs in its own auto-commit transaction via DB.Run. A captured
	// transaction that has since ended is a loud 25F01, never a silent fresh
	// transaction (Decision 3).
	_, txErr := c.runPage(r.ctx, r.tx, r.options(), func(rctx *recordlayer.FDBRecordContext) (any, error) {
		if attempts > 0 {
			r.reduceRetryTimeLimit()
		}
		attempts++
		exhausted, contBytes, attemptErr := r.fetchPageAttempt(rctx, recursionAtPageStart)
		if attemptErr != nil {
			return nil, attemptErr
		}
		// Staged, NOT published: pageExhausted/pageCont are locals that the
		// caller copies onto r only after the transaction succeeded. See the
		// comment above the declarations.
		pageExhausted, pageCont = exhausted, contBytes
		return nil, nil
	})

	// RFC-211: every closure entry past the first was a retry.
	r.execLog.addRetries(attempts - 1)

	return r.publishPage(txErr, pageExhausted, pageCont)
}

// reduceRetryTimeLimit shrinks the per-page time budget for the next attempt of
// a page whose transaction closure is re-entered.
func (r *paginatingRows) reduceRetryTimeLimit() {
	// Java's ThrottledRetryingIterator decreases work on every failed
	// attempt. SQL pages use time rather than its scanned-row quota:
	// reduce by 10%, retaining a positive budget and cleanup margin.
	// A fast version clock can make FDB's MVCC window shorter than
	// four wall-clock seconds. Retrying the same budget then repeats
	// 1007 forever. Closure re-entry observes commit failures too,
	// which happen outside this callback; it also conservatively
	// reduces work for other retryable failures such as conflicts.
	r.retryTimeLimit = max(time.Millisecond, r.pageTimeLimit()*9/10)
}

// fetchPageAttempt is one execution of a page's transaction closure: it opens
// the store, binds scalar subqueries, runs the plan's cursor and drains it into
// r.buf. The page's outcome is returned for the caller to stage, never written
// to r here.
func (r *paginatingRows) fetchPageAttempt(rctx *recordlayer.FDBRecordContext, recursionAtPageStart map[any]int) (bool, []byte, error) {
	store, beginErr := r.beginPageAttempt(rctx, recursionAtPageStart)
	if beginErr != nil {
		return false, nil, beginErr
	}

	evalCtx := executor.EmptyEvaluationContext().
		WithStatementTime(r.statementTime).
		WithExecutionScratch(r.scratch)
	if len(r.constants) != 0 {
		evalCtx = evalCtx.WithConstants(queryConstantsAlias, r.constants)
	}
	// The statement-stable CURRENT_TIMESTAMP-family instant was stamped
	// ONCE in Execute, from the session clock (Session.BeginStatement /
	// StatementNow — the same authority the INSERT…VALUES fold reads),
	// and is carried on paginatingRows: every row of every PAGE of the
	// main plan AND of every subquery observes the same instant, per SQL.
	// Never read the session clock here — lazy pages run after the
	// driver call's deferred clock-restore.
	// Compute the statement's execution props BEFORE evaluating scalar
	// subqueries so the configured scan limits apply to them too
	// (RFC-106a): an uncorrelated subquery must not scan past the statement
	// cap while the outer plan would fail/paginate. (The statement timeout
	// already reaches them via r.ctx.)
	props := r.executeProps()
	// RFC-211: charge this ATTEMPT's scan consumption to the statement's
	// stats, as a DELTA rather than an absolute read.
	//
	// The delta is not defensive bookkeeping — the two lifetimes demand
	// it. In auto-commit executeProps mints a fresh ScanLimiterState per
	// call, so the entry counts are 0 and delta == absolute. Inside an
	// explicit transaction it assigns the TRANSACTION-scoped state
	// (RFC-198 Decision 5), which is cumulative across every page of every
	// statement — reading the absolute counter per page there would
	// re-charge all previous pages on each one.
	//
	// The defer is what makes the error path honest: it fires on EVERY
	// exit from this attempt, including the 54F01 a scan limit raises and
	// a retryable failure that discards the attempt. So a statement killed
	// by EXECUTION_SCANNED_ROWS_LIMIT still reports what it consumed, and
	// a retried page reports both attempts — the cluster served both. This
	// is Java's guarantee too: the limiter object lives on the caller's
	// ExecuteState and outlives ScanLimitReachedException, so
	// getRecordsScanned() still reads after the trip (ExecuteState.java:114).
	scanRecordsAtEntry := int64(props.ScanState.RecordsScanned())
	scanBytesAtEntry := props.ScanState.BytesScanned()
	defer func() {
		r.execLog.addScanned(
			int64(props.ScanState.RecordsScanned())-scanRecordsAtEntry,
			props.ScanState.BytesScanned()-scanBytesAtEntry,
		)
	}()
	evalCtx, ssqErr := r.bindScalarSubqueries(store, evalCtx, props)
	if ssqErr != nil {
		return false, nil, ssqErr
	}
	// Bound the MAIN plan's page to the remaining returned-row budget so a
	// MAX_ROWS / SQL-LIMIT statement without a per-page scan limit does not
	// materialize the entire underlying result into r.buf (RFC-106a).
	// Applied ONLY here, not to the shared props the scalar subqueries use —
	// a budget of 1 would otherwise cap a subquery at one row and defeat its
	// >1-row cardinality check.
	mainProps := props
	if budget := r.pageRowBudget(); budget > 0 {
		mainProps = props.WithReturnedRowLimit(budget)
	}
	return r.drainPage(store, evalCtx, mainProps)
}

// beginPageAttempt resets the per-attempt state, enforces the transaction
// budget, opens the store and validates the plan's index dependencies.
func (r *paginatingRows) beginPageAttempt(rctx *recordlayer.FDBRecordContext, recursionAtPageStart map[any]int) (*recordlayer.FDBRecordStore, error) {
	// The driver budget governs an application's multi-statement explicit
	// transaction. An internally owned auto-commit DML transaction may span
	// pages, but its statement clock and FDB's own MVCC limit govern it; treating
	// it as explicit makes a backend clock injection pre-empt setup/seed DML.
	if r.tx != nil && !r.ownsTx {
		if err := r.preflightTxBudget(rctx); err != nil {
			return nil, err
		}
	}
	r.buf = r.buf[:0]
	r.bufPos = 0
	r.execState.RestoreRecursionLevels(recursionAtPageStart)
	// Fresh per-page scratch bookkeeping, for the same reason the recursion
	// levels are restored above: this closure is the FDB retry loop's body
	// and runs again from the UNCHANGED r.continuation after a retryable
	// error, so a failed attempt's adoptions must not survive into its
	// retry.
	r.scratch.BeginPage()

	// One store per subspace per transaction, reused by every page
	// (RFC-198 Decision 10). In auto-commit a first page in the shared
	// transaction reuses the store planning opened there
	// (statement_read.go); any other page, its own transaction, builds a
	// fresh one.
	store, storeErr := r.conn.storeIn(rctx, r.tx, r.ss)
	if storeErr != nil {
		return nil, storeErr
	}
	// The plan's index-state dependency is checked HERE, inside the page's
	// own transaction and before any row is produced — Java's continuation
	// plan constraint position (QueryPlan.java:667,726-735). Doing it per
	// PAGE rather than once per statement is what makes a resumed page
	// safe: an auto-commit statement's pages are separate transactions, so
	// a transition between them would otherwise be invisible.
	//
	// Validated against the STORE's metadata, not the plan's: execution
	// opens the store with the connection's current metadata, so this is
	// where an index dropped or redefined since planning is observable.
	//
	// PeekIndexStates, the conflict-free read planning used: like Java's
	// plan-constraint check (DatabaseObjectDependenciesPredicate.java:98),
	// it adds no conflict. The scans this plan opens take a conflict key
	// for each index they scan; an index the statement never touches can
	// change state without aborting its transaction.
	if stateErr := validatePlanIndexDependencies(
		r.indexDependencies, store.GetRecordMetaData(), store.PeekIndexStates(),
	); stateErr != nil {
		return nil, stateErr
	}
	return store, nil
}

// bindScalarSubqueries evaluates the statement's scalar subqueries against the
// page's store and binds their results into evalCtx.
func (r *paginatingRows) bindScalarSubqueries(store *recordlayer.FDBRecordStore, evalCtx *executor.EvaluationContext, props recordlayer.ExecuteProperties) (*executor.EvaluationContext, error) {
	if len(r.scalarSubqueries) > 0 {
		scalarResults := make(map[values.CorrelationIdentifier]any, len(r.scalarSubqueries))
		for _, ssq := range r.scalarSubqueries {
			result, ssqErr := executor.EvaluateScalarSubquery(r.ctx, ssq.Plan, store, evalCtx, props)
			if ssqErr != nil {
				// Route the subquery error through the same translation as the
				// outer plan so a subquery scan-limit/deadline hit surfaces as
				// 54F01, not a raw *ScanLimitReachedError (RFC-106a).
				return nil, translateExecErrorCtx(r.ctx, ssqErr)
			}
			scalarResults[ssq.Alias] = result
		}
		evalCtx = evalCtx.WithScalarSubqueries(scalarResults)
	}
	return evalCtx, nil
}

// drainPage executes the main plan, drains its cursor into r.buf and classifies
// the page's terminal continuation.
func (r *paginatingRows) drainPage(store *recordlayer.FDBRecordStore, evalCtx *executor.EvaluationContext, mainProps recordlayer.ExecuteProperties) (bool, []byte, error) {
	cursor, execErr := executor.ExecutePlan(r.ctx, r.plan, store, evalCtx, r.continuation, mainProps)
	if execErr != nil {
		return false, nil, translateExecErrorCtx(r.ctx, execErr)
	}

	rs := resultset.NewRecordLayerResultSet(r.ctx, cursor, r.cols)
	defer rs.Close()

	for rs.Next() {
		row, materializeErr := materializePageRow(rs, r.cols, r.isUpdate)
		if materializeErr != nil {
			return false, nil, materializeErr
		}
		r.buf = append(r.buf, row)
	}
	if err := rs.Err(); err != nil {
		return false, nil, translateExecErrorCtx(r.ctx, err)
	}

	exhausted, contBytes, classifyErr := pageContinuationState(rs.GetContinuation(), rs.GetNoNextReason())
	if classifyErr != nil {
		return false, nil, classifyErr
	}
	// LIVENESS tripwire: a page that produced ZERO rows and did not
	// advance its continuation would repeat forever — the per-page
	// resume cost exceeded the page's own resource budget (e.g. a
	// recursive DFS whose re-descent depth outweighs a tiny
	// scanned-rows limit; the checkpoint stores pre-yield positions,
	// so such a page cannot make progress). Correct-or-loud: surface
	// the stall as the resource-limit error it is, never an infinite
	// internal retry loop.
	if len(r.buf) == 0 && !exhausted && contBytes != nil && bytes.Equal(contBytes, r.continuation) {
		return false, nil, api.NewError(api.ErrCodeExecutionLimitReached,
			"query cannot progress under the configured per-page resource limits (a page produced no rows and no continuation advance); raise the scan/row limits")
	}
	return exhausted, contBytes, nil
}

// publishPage settles a page after its transaction: on failure the buffered
// rows are dropped, on success the result set's position advances.
func (r *paginatingRows) publishPage(txErr error, pageExhausted bool, pageCont []byte) error {
	if txErr != nil {
		// The page did not happen, so its partial rows are not results. They are
		// still sitting in r.buf with bufPos at 0, and nextRow SERVES THE BUFFER
		// BEFORE it consults r.exhausted or r.fetchErr — so a caller that reaches
		// nextRow again would be handed rows from a transaction that never
		// committed, as though they were a page.
		//
		// Nothing reaches it today only because database/sql stops iterating at
		// the first error. That is a property of the CALLER, not of this loop,
		// and it is not something reordering the checks in nextRow would fix:
		// buffered rows must not outlive the transaction that produced them, and
		// dropping them here is what makes that true.
		r.buf = r.buf[:0]
		r.bufPos = 0
		return translateExecErrorCtx(r.ctx, txErr)
	}
	// The page's transaction committed. Only now does the result set's position
	// move — this is the assignment that must not happen anywhere else.
	r.exhausted = pageExhausted
	r.continuation = pageCont
	// Retiring scratch entries is statement-scoped state moving, so it belongs
	// HERE with the position and nowhere earlier. Inside the closure it would
	// run on an attempt whose transaction can still fail: the retry re-executes
	// from the UNCHANGED r.continuation, and entries this attempt judged
	// unreachable are exactly the ones that continuation may name. What makes
	// the judgement sound is that r.continuation has now advanced, so the
	// entries only the PREVIOUS one could name are genuinely unreachable.
	r.scratch.SweepAfterPage(pageExhausted)
	return nil
}

// preflightTxBudget enforces the whole-transaction time budget before a page
// runs (RFC-198 Decisions 5 and 6, interim state). The budget is anchored on
// the CLIENT'S READ-VERSION INSTANT — when FDB's 5-second MVCC window actually
// opened — never on statement start (a statement need not take a read version)
// and never on BeginTx (an idle transaction
// has no window yet).
//
// Three arms:
//   - the backend cannot report the instant (the cgo escape hatch has no such
//     accessor), or no read version has been taken yet: no window is open, the
//     page proceeds on the fresh statement-anchored budget;
//   - the window is open and the budget remains: re-anchor the shared
//     transaction ScanLimiterState on the instant so every leaf cursor's
//     elapsed measurement counts from the true window start (idempotent
//     between GRVs), and proceed;
//   - the budget is exhausted: fail 40001 NAMING THE 5-SECOND WINDOW. It is
//     40001 and not 54F01 because no limit the caller can raise makes an FDB
//     transaction live longer than five seconds, and it is the same code
//     exceptionutil.TranslateFDBError assigns to FDB's own transaction_too_old (1007), so
//     retry logic is uniform whether the driver pre-empts or FDB does.
//     Pre-empting here also keeps the zero-progress liveness tripwire honest:
//     without it an exhausted budget produces a rowless unadvanced page and a
//     54F01 telling the user to raise limits that are not the problem.
//
// The code being SHARED with a genuine conflict is what makes the retry logic
// uniform, and it is also what makes the code alone insufficient to identify this
// condition — a conflict is retried as-is and usually succeeds, an exhausted
// window is retried identically forever. So the error carries a typed cause,
// api.TransactionTimeLimitError, which is what code matches; the message is for
// the human. Because the driver pre-empts at four seconds, this — not FDB's own
// 1007 — is the carrier a caller inside an explicit transaction actually sees when
// the MVCC window is spent.
//
// INTERIM, by RFC-198 Decision 6: the end state is Java's clean stop — a
// transaction-bound continuation with reason TRANSACTION_LIMIT_REACHED and the
// transaction left open — which needs RFC-203's in-transaction continuation
// surface (OptContinuation is still rejected at this head). The stated
// retirement condition: when RFC-203's G12a/G12b land, this error becomes a
// boundary and the test written for it is rewritten, not deleted.
func (r *paginatingRows) preflightTxBudget(rctx *recordlayer.FDBRecordContext) error {
	rep, ok := rctx.Transaction().(fdb.ReadVersionInstantReporter)
	if !ok {
		return nil
	}
	instant, ok := rep.ReadVersionInstant()
	if !ok {
		return nil
	}
	env := r.env()
	r.tx.scanStateIn(env).AnchorAt(instant)
	if elapsed := env.Since(instant); elapsed >= txPageTimeLimit {
		return api.NewTransactionTimeLimitError(elapsed, txPageTimeLimit)
	}
	return nil
}

// env returns the simulation environment of the database this page reads from, or nil when the
// connection has no session/database (a construction the resource-limit unit tests use). nil is
// production: wall clock, unchanged behaviour.
func (r *paginatingRows) env() *recordlayer.Env {
	if r.conn == nil || r.conn.sess == nil || r.conn.sess.DB == nil {
		return nil
	}
	return r.conn.sess.DB.Env()
}
