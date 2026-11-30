package fdb

import (
	"context"

	"fdb.dev/internal/fdbgo/client"
)

// CreateWritableTransaction satisfies fdb.BackendDatabase: the standalone-
// transaction creator returning the WritableTransaction interface. On the pure-Go
// client it is exactly CreateTransaction (the concrete Transaction already
// implements WritableTransaction); it exists so the record layer can create a
// standalone transaction on ANY backend (the libfdb_c backend implements the same
// method over cgofdb).
func (db Database) CreateWritableTransaction() (WritableTransaction, error) {
	return db.CreateTransaction()
}

// Transact retries using context.Background() for ordinarily opened databases, or WrapDatabaseContext's ctx.
// Retries default to unbounded; use timeout/retry-limit options or TransactCtx to supply explicit bounds.
func (db Database) Transact(f func(WritableTransaction) (any, error)) (any, error) {
	return db.TransactCtx(db.d.ctx, f)
}

// TransactCtx uses ctx to bound the retry loop, backoff, and reads (RFC-090).
// A dispatched commit and its uncertainty barrier outlive ctx, which, unlike
// fdb_future_cancel in libfdb_c, does not end the wait; a transaction timeout or
// Cancel does, as in libfdb_c (RFC-280).
func (db Database) TransactCtx(ctx context.Context, f func(WritableTransaction) (any, error)) (any, error) {
	var body bodyRun
	var defaults retryTxDefaults
	result, err := db.d.inner.Transact(ctx, func(tx *client.Transaction) (any, error) {
		return body.run(func() (any, error) {
			t := &transaction{
				inner:         tx,
				db:            db,
				ctx:           ctx,
				versionstamps: true,
				defaults:      &defaults,
			}
			if err := defaults.apply(db, t); err != nil {
				return nil, err
			}
			return f(Transaction{t: t})
		})
	})
	if err != nil {
		return nil, body.keepBodyError(err)
	}
	return result, nil
}

// ReadTransact retries read-only work using context.Background() for ordinarily opened databases,
// or WrapDatabaseContext's inherited ctx. Like Transact, timeout/retry-limit options can bound retries.
func (db Database) ReadTransact(f func(ReadTransaction) (any, error)) (any, error) {
	return db.ReadTransactCtx(db.d.ctx, f)
}

// ReadTransactCtx is ReadTransact bounded by ctx (RFC-090 / fdb.CtxReadTransactor):
// ctx bounds the read-retry loop and backoff.
func (db Database) ReadTransactCtx(ctx context.Context, f func(ReadTransaction) (any, error)) (any, error) {
	// Use a reusable transaction wrapper to avoid per-call allocation.
	// The transaction struct is stack-allocated (doesn't escape because
	// the closure doesn't store it — it only stores the Transaction value
	// which embeds a pointer to t).
	var body bodyRun
	var defaults retryTxDefaults
	result, err := db.d.inner.ReadTransact(ctx, func(tx *client.Transaction) (any, error) {
		return body.run(func() (any, error) {
			t := transaction{
				inner:    tx,
				db:       db,
				ctx:      ctx,
				defaults: &defaults,
			}
			if err := defaults.apply(db, &t); err != nil {
				return nil, err
			}
			return f(Transaction{t: &t})
		})
	})
	if err != nil {
		return nil, body.keepBodyError(err)
	}
	return result, nil
}

// retryTxDefaults retains failed or skipped inherited timeouts, as C++ reapplies its option list.
// Explicit Reset refreshes both states; database updates alone do not change the captured value.
type retryTxDefaults struct {
	applied        bool
	err            error
	pendingTimeout int64
}

func (d *retryTxDefaults) apply(db Database, t *transaction) error {
	if d.err != nil {
		return convertError(d.err)
	}
	if !d.applied {
		d.err, d.pendingTimeout = db.applyTxDefaults(t, true)
		d.applied = true
		// Initial option failures remain deferred; reject reentry if OnError cleared them.
		return nil
	}
	if d.pendingTimeout > 0 {
		d.err, d.pendingTimeout = applyTimeoutDefault(t, d.pendingTimeout)
		if d.err != nil {
			return convertError(d.err)
		}
	}
	db.applyTxDefaults(t, false)
	return nil
}

// applyTxDefaults captures only facade fields; its results distinguish failed and skipped timeouts.
// Retry callbacks retain installed overrides and reattempt only the skipped timeout value.
func (db Database) applyTxDefaults(t *transaction, persistent bool) (error, int64) {
	return db.d.defaults().apply(t, persistent)
}

// applyTimeoutDefault distinguishes a failed timeout from an option skipped on an already-poisoned handle.
// Both verdict queries read only local counters; pending values retain their original snapshot.
func applyTimeoutDefault(t *transaction, timeout int64) (error, int64) {
	if _, err := t.inner.GetApproximateSize(); err != nil {
		return nil, timeout
	}
	t.inner.SetTimeout(timeout)
	_, err := t.inner.GetApproximateSize()
	return err, 0
}

func (d txDefaults) apply(t *transaction, persistent bool) (error, int64) {
	var persistentErr error
	var pendingTimeout int64
	if persistent {
		if d.timeout > 0 {
			persistentErr, pendingTimeout = applyTimeoutDefault(t, d.timeout)
		}
		if d.hasRetryLimit {
			t.inner.SetRetryLimit(d.retryLimit)
		}
		if d.maxRetryDelay > 0 {
			t.inner.SetMaxRetryDelay(d.maxRetryDelay)
		}
	}
	if d.sizeLimit > 0 {
		t.inner.SetSizeLimit(d.sizeLimit)
	}
	if d.readSystemKeys {
		t.inner.SetReadSystemKeys()
	}
	// Assign the DB's net counter, not another enable/disable increment on each retry.
	// C++ likewise seeds snapshotRywEnabled from the DB (ReadYourWrites.actor.cpp:2082).
	t.inner.SetSnapshotRYWDisableCount(d.snapshotRywDisableNet)
	if d.bypassUnreadable {
		t.inner.SetBypassUnreadable(true)
	}
	if d.causalReadRisky {
		t.inner.SetCausalReadRisky(true)
	}
	return persistentErr, pendingTimeout
}
