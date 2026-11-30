// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package relexec

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"reflect"
	"time"

	"fdb.dev/internal/recordlayer/query/executor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/resultset"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/recordlayer"
)

// countAll drains every remaining row, returning the total count. Used
// for DML where the plan emits one row per affected record and the
// caller wants the count rather than the rows. nextRow drives
// cross-page fetching; LIMIT/OFFSET never apply to DML so counting the
// raw row stream is correct.
func (r *PaginatingRows) countAll() (int64, error) {
	var n int64
	for {
		_, err := r.nextRow()
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return 0, err
		}
		n++
	}
}

// PaginatingRows implements driver.Rows with cross-transaction pagination.
// Each fetchPage creates a fresh cursor hierarchy from the plan +
// continuation. The continuation carries all intermediate state
// (aggregate accumulators, sort buffers) serialized as protobuf. No
// cursor persists across transactions — this matches Java's architecture.
type PaginatingRows struct {
	ctx    context.Context
	cancel context.CancelFunc // statement-timeout cancel; nil when no timeout
	hooks  *Hooks
	// opts is the connection's option set captured when the statement
	// executed; every page reads it, so a SetOption between two pages of one
	// result does not change the rest of it (RFC-257 WS-E 6.2).
	opts             *api.Options
	ss               subspace.Subspace
	plan             plans.RecordQueryPlan
	md               *recordlayer.RecordMetaData
	scalarSubqueries []PlannedScalarSubquery
	cols             []resultset.ColumnDef

	// Carried from CascadesPlan; revalidated at the top of every page's
	// transaction. Empty means the plan depends on no index.
	indexDependencies []predicates.UsedIndex

	// execLog accumulates this statement's execution record (RFC-211) and is
	// emitted from Close, the one funnel every completion path reaches. nil
	// when no execution-stats logger is installed, and every method on it is
	// nil-safe.
	execLog *execLogScope

	// statsErr is the error the statement ended with, staged for the
	// execLog.finish that Close performs. It exists because Close is the
	// emission point but takes no error: Next records its own failures here,
	// and Execute's two early-return paths set it before closing. io.EOF is
	// never recorded — exhaustion is how a successful result set ends.
	statsErr error

	// retryTimeLimit retains the reduced budget across successful pages. Zero
	// means the initial ceiling; explicit transactions never adapt or retry.
	retryTimeLimit time.Duration

	// emitted counts rows actually returned to the caller across all pages.
	// Shared by the MAX_ROWS cap and pageRowBudget. SQL LIMIT/OFFSET is NOT
	// here anymore — it is carried by the RecordQueryLimitPlan operator
	// inside the plan (RFC-128), applied at its correct pipeline position.
	emitted int64

	// maxRows is the statement-wide returned-row cap from
	// api.OptMaxRows (RFC-106a §3) — JDBC setMaxRows semantics: a TOTAL
	// cap across all pages, NOT a per-page size. math.MaxInt32 (the option
	// default) means effectively unlimited.
	maxRows int64

	// maxResultBytes is the statement-wide returned-row byte cap from the
	// connection's Go-local config (RFC-106a §5). 0 = off. resultBytes
	// accumulates the cheap tuple-encoded size of each emitted row; when it
	// would exceed maxResultBytes the next emit errors (54F01).
	maxResultBytes int64
	resultBytes    int64

	// dryRun is the statement's merged DRY RUN, propagated from the CascadesPlan
	// at construction and read in executeProps() into ExecuteProperties.DryRun.
	// A fresh PaginatingRows per statement keeps it to that statement.
	dryRun bool
	// snapshot is the statement-scoped OPTIONS (ISOLATION LEVEL SNAPSHOT) flag:
	// the statement's reads take no read-conflict ranges.
	snapshot bool

	constants map[string]any

	// statementTime is the statement-stable CURRENT_TIMESTAMP-family
	// instant, captured once in Execute while the statement's session-clock
	// stamp is live. Every fetchPage (including lazy pages fetched from
	// rows.Next after the driver call returned) builds its EvaluationContext
	// from THIS field so all pages of one statement observe one instant.
	statementTime time.Time

	// execState is the statement-wide RFC-130 ExecuteState (the memory byte
	// budget counter). Minted ONCE in Execute and shared across all pages —
	// each fetchPage rebuilds the cursor hierarchy but assigns this same
	// pointer into the page's ExecuteProperties.State, so the in-memory
	// buffering budget accumulates across the whole statement. Never nil.
	execState *recordlayer.ExecuteState

	// scratch is the statement-wide home for operator resume state too large
	// to ride every page's continuation (executor.ExecutionScratch). Minted
	// ONCE in Execute and stamped onto every page's EvaluationContext, exactly
	// as execState is stamped onto every page's ExecuteProperties. Never nil.
	scratch *executor.ExecutionScratch

	buf          [][]driver.Value
	bufPos       int
	continuation []byte
	exhausted    bool
	// finished records that the caller was handed io.EOF: the statement read
	// to its end.
	finished bool
	closed   bool
	fetchErr error

	// tx is either the explicit transaction that was open when Execute ran, the
	// statement-owned auto-commit DML transaction, or nil for auto-commit SELECT.
	// EVERY page of EVERY statement kind executes on it —
	// SELECT included, which is what gives an explicit transaction
	// read-your-writes and read conflict ranges (RFC-198 Decision 1; Java
	// reads through conn.getTransaction() at BackingRecordStore.java:235).
	// Captured HERE, at Execute time, rather than resolved per page: pages are
	// fetched after QueryContext returned, so resolving c.activeTx at fetch
	// time would let a result set whose transaction ended resume in a fresh
	// auto-commit transaction, silently (Decision 3). A dead captured
	// transaction is a loud 25F01 in runInCapturedTx.
	//
	// Routing through the transaction REMOVES automatic retry: DB.Run's retry
	// loop is not in this path, so a conflict reaches the application, which
	// re-runs the transaction — the driver cannot, because it does not hold
	// the statements the application has not issued yet.
	tx Tx

	// ownsTx marks a directly-created statement transaction. It commits once
	// after the complete DML drain; ambiguity is reported, never replayed.
	// Borrowed explicit transactions remain application-owned.
	ownsTx bool

	// isUpdate is the statement-kind fact that used to share a field with the
	// routing decision above (`respectActiveTx`), conflating two independent
	// questions. It answers exactly one: is this a DML plan whose page scan
	// must never be bounded by the returned-row cap (pageRowBudget)? Keying
	// that off the routing field would silently unbound the page scan of every
	// in-transaction SELECT that sets MAX_ROWS (RFC-198 Decision 4).
	isUpdate bool
}

func (r *PaginatingRows) Columns() []string {
	cols := make([]string, len(r.cols))
	for i, c := range r.cols {
		if c.Label != "" {
			cols[i] = c.Label
		} else {
			cols[i] = c.Name
		}
	}
	return cols
}

func (r *PaginatingRows) Close() (err error) {
	defer r.hooks.RecoverInto(&err)
	if r.closed {
		return nil
	}
	r.closed = true
	if r.tx != nil && !r.ownsTx && !r.finished && r.ctx.Err() != nil {
		// database/sql closes the rows of an ended context itself, so no later
		// page reaches runInCapturedTx; end the transaction here instead.
		r.tx.Abort(r.ctx)
	}
	if r.ownsTx {
		// Aborts it before commit; afterwards only releases it.
		if err := r.tx.Rollback(); err != nil {
			r.statsErr = errors.Join(r.statsErr, err)
		}
	}
	// Release the statement-timeout context (RFC-106a §4). The deadline
	// must live for the whole result-set lifetime, so cancel fires here on
	// Close — not when Execute returns. Idempotent: cancel is safe to call
	// repeatedly and Close may be invoked more than once.
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	// RFC-211: the statement is over, so its execution record goes out here.
	// Close is the single funnel — database/sql closes an exhausted or
	// abandoned result set, and Execute's error and DML paths close
	// explicitly — and execLogScope.finish is idempotent, so the repeated
	// Close database/sql may issue emits once. A DML statement recorded its
	// affected count in Execute; it never passes through Next, so r.emitted
	// would overwrite that with a zero.
	if !r.isUpdate {
		r.execLog.setRows(r.emitted, 0)
	}
	r.execLog.finish(r.statsErr)
	return nil
}

// MetaData is the result set's metadata (api.WithResultSetMetaDataObserver):
// the labelled columns with their full types.
func (r *PaginatingRows) MetaData() api.ResultSetMetaData {
	return resultset.NewResultSetMetaData(r.cols)
}

func (r *PaginatingRows) ColumnTypeDatabaseTypeName(index int) string {
	if index < 0 || index >= len(r.cols) {
		return ""
	}
	return r.cols[index].TypeName
}

func (r *PaginatingRows) ColumnTypeScanType(index int) reflect.Type {
	switch r.ColumnTypeDatabaseTypeName(index) {
	case "BIGINT":
		return reflect.TypeOf((*int64)(nil)).Elem()
	case "INTEGER":
		return reflect.TypeOf((*int32)(nil)).Elem()
	case "DOUBLE":
		return reflect.TypeOf((*float64)(nil)).Elem()
	case "FLOAT":
		return reflect.TypeOf((*float32)(nil)).Elem()
	case "STRING", "DATE", "TIMESTAMP":
		// A DATE or TIMESTAMP value is its canonical text.
		return reflect.TypeOf((*string)(nil)).Elem()
	case "BOOLEAN":
		return reflect.TypeOf((*bool)(nil)).Elem()
	case "BYTES", "BINARY":
		return reflect.TypeOf((*[]byte)(nil)).Elem()
	default:
		return reflect.TypeOf((*any)(nil)).Elem()
	}
}

func (r *PaginatingRows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if index < 0 || index >= len(r.cols) {
		return true, true
	}
	return r.cols[index].Nullable != api.ColumnNoNulls, true
}

func (r *PaginatingRows) ColumnTypeLength(index int) (length int64, ok bool) {
	switch r.ColumnTypeDatabaseTypeName(index) {
	case "STRING", "BYTES", "BINARY":
		return math.MaxInt64, true
	case "DATE":
		return 10, true
	case "TIMESTAMP":
		return 19, true
	}
	return 0, false
}

func (r *PaginatingRows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	return 0, 0, false
}

func (r *PaginatingRows) Next(dest []driver.Value) (err error) {
	// RFC-091 / P0.2: pages iterate AFTER QueryContext/ExecContext have returned, so
	// this sits OUTSIDE their boundary recover. A panic during later-page planning or
	// execution (an invariant trip, or any residual eval panic) must become an error
	// here, not crash the shared multi-tenant process.
	defer func() {
		// RFC-211: stage whatever ended this statement for the record Close
		// emits. io.EOF is exhaustion, not failure. It runs after recoverInto,
		// so a recovered panic is recorded as the statement's outcome too.
		if err != nil && err != io.EOF && r.statsErr == nil {
			r.statsErr = err
		}
	}()
	defer r.hooks.RecoverInto(&err)
	if r.closed {
		return io.EOF
	}
	// MAX_ROWS statement-wide cap (RFC-106a §3): a TOTAL returned-row
	// budget across ALL pages. math.MaxInt32 (the option default) is
	// effectively unlimited. A clean stop (io.EOF), not an error — JDBC
	// setMaxRows semantics. SQL LIMIT is no longer applied here; it is the
	// RecordQueryLimitPlan operator's job inside the plan (RFC-128).
	if r.maxRows > 0 && r.emitted >= r.maxRows {
		r.finished = true
		return io.EOF
	}

	row, err := r.nextRow()
	if err != nil {
		return err
	}
	// Result-size byte cap (RFC-106a §5): accumulate the cheap tuple-encoded
	// size of each row that is actually returned to the caller. Erroring
	// BEFORE the copy means the row that would breach the cap is not handed
	// back — a hard egress ceiling. (OFFSET is no longer applied here; the
	// RecordQueryLimitPlan operator drops skipped rows before they reach
	// nextRow, RFC-128 — so every row nextRow yields is a real result row.)
	if r.maxResultBytes > 0 {
		r.resultBytes += estimateRowBytes(row)
		if r.resultBytes > r.maxResultBytes {
			return api.NewErrorf(api.ErrCodeExecutionLimitReached,
				"result size limit exceeded: %d bytes returned exceeds cap %d",
				r.resultBytes, r.maxResultBytes)
		}
	}
	copy(dest, row)
	r.emitted++
	return nil
}

// estimateRowBytes returns a cheap encoded-length estimate of a result
// row for the RFC-106a §5 result-size cap. It is intentionally NOT exact
// heap size — a non-exact egress ceiling. Per-value cost:
//
//   - []byte / string: the byte length
//   - numbers / bool / time: a fixed 8-byte estimate
//   - nil: 1 byte (the encoded null marker)
//
// Fast and allocation-free; good enough to bound how many bytes a single
// statement streams back to the client.
func estimateRowBytes(row []driver.Value) int64 {
	var n int64
	for _, v := range row {
		switch x := v.(type) {
		case nil:
			n++
		case []byte:
			n += int64(len(x))
		case string:
			n += int64(len(x))
		default:
			n += 8
		}
	}
	return n
}

func (r *PaginatingRows) nextRow() ([]driver.Value, error) {
	if r.closed {
		return nil, io.EOF
	}

	// Serve from buffer if available.
	if r.bufPos < len(r.buf) {
		row := r.buf[r.bufPos]
		r.bufPos++
		return row, nil
	}

	// Buffer exhausted. If source is done, we're done.
	if r.exhausted {
		r.finished = true
		return nil, io.EOF
	}
	if r.fetchErr != nil {
		return nil, r.fetchErr
	}

	// Fetch pages until we have rows or the source is truly exhausted.
	// Blocking operators (aggregate, sort) may produce 0 result rows per
	// page while accumulating — they only emit after the inner scan is
	// fully drained. Keep fetching until rows appear or exhaustion.
	for {
		if err := r.fetchPage(); err != nil {
			r.fetchErr = err
			return nil, err
		}
		if len(r.buf) > 0 {
			break
		}
		if r.exhausted {
			r.finished = true
			return nil, io.EOF
		}
	}

	row := r.buf[r.bufPos]
	r.bufPos++
	return row, nil
}

// Scratch is the statement-wide scratch every page's EvaluationContext carries.
func (r *PaginatingRows) Scratch() *executor.ExecutionScratch { return r.scratch }

// ExecState is the statement-wide ExecuteState every page's properties carry.
func (r *PaginatingRows) ExecState() *recordlayer.ExecuteState { return r.execState }
