package embedded

import (
	"errors"
	"testing"
	"time"

	"fdb.dev/internal/dst"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/recordlayer"
)

// The executor reads the connection through its hooks at the moment it needs
// each value, so a later change of the connection is what the executor sees.
func TestExecHooksReadConnectionStateAtCallTime(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	h := c.execHooks()
	if h != c.execHooks() {
		t.Fatal("execHooks built a second Hooks for one connection")
	}

	c.SetOptions(api.NewOptionsBuilder().Set(api.OptMaxRows, 3).Build())
	if got := relexec.OptInt64(h.Options(), api.OptMaxRows, -1); got != 3 {
		t.Fatalf("Options().MaxRows = %d, want the connection's 3", got)
	}
	c.failOnScanLimitReached, c.statementTimeout, c.maxResultBytes, c.slowQueryThresholdMicros = true, time.Second, 99, 7
	if !h.FailOnScanLimitReached() || h.StatementTimeout() != time.Second || h.MaxResultBytes() != 99 || h.SlowQueryThresholdMicros() != 7 {
		t.Fatalf("limits = %v/%v/%v/%v, want the connection's values", h.FailOnScanLimitReached(), h.StatementTimeout(), h.MaxResultBytes(), h.SlowQueryThresholdMicros())
	}
	if h.ExecStatsLogger() != nil {
		t.Fatal("a connection without a logger reported one")
	}
	c.SetExecutionStatsLogger(nopStatsLogger{})
	if h.ExecStatsLogger() == nil {
		t.Fatal("the logger installed after the hooks were built is not visible")
	}
}

// No explicit transaction is a nil interface, not an interface holding a nil
// *embeddedTx, which the executor's `r.tx != nil` routing would read as one.
func TestExecHooksActiveTxIsNilInterfaceWithoutTransaction(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	if tx := c.execHooks().ActiveTx(); tx != nil {
		t.Fatalf("ActiveTx() = %#v, want a nil interface", tx)
	}
	c.activeTx = &embeddedTx{conn: c}
	if tx := c.execHooks().ActiveTx(); tx != relexec.Tx(c.activeTx) {
		t.Fatalf("ActiveTx() = %#v, want the connection's transaction", tx)
	}
}

// The page budget anchors on the database's environment clock, and a connection
// with no session or database has none (the wall clock).
func TestExecHooksEnvIsTheDatabaseEnv(t *testing.T) {
	t.Parallel()
	env := &recordlayer.Env{Clock: dst.NewSimClock(dst.Epoch)}
	c := &EmbeddedConnection{sess: &session.Session{DB: (&recordlayer.FDBDatabase{}).SetEnv(env)}}
	if got := c.execHooks().Env(); got != env {
		t.Fatalf("Env() = %v, want the database's env %v", got, env)
	}
	if got := (&EmbeddedConnection{}).execHooks().Env(); got != nil {
		t.Fatalf("Env() without a session = %v, want nil", got)
	}
	if got := (&EmbeddedConnection{sess: &session.Session{}}).execHooks().Env(); got != nil {
		t.Fatalf("Env() without a database = %v, want nil", got)
	}
}

// RecoverInto is the connection's panic boundary itself: deferred directly by
// the executor, it turns a panic into the internal error and closes the
// connection.
func TestExecHooksRecoverIntoIsThePanicBoundary(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{}
	recovered := func() (err error) {
		defer c.execHooks().RecoverInto(&err)
		panic("boom")
	}()
	var apiErr *api.Error
	if !errors.As(recovered, &apiErr) || apiErr.Code != api.ErrCodeInternalError {
		t.Fatalf("recovered = %v, want the internal error", recovered)
	}
	if !c.closed.Load() {
		t.Fatal("a recovered panic left the connection open")
	}
}
