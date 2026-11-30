package relexec

import (
	"context"
	"time"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// stubHooks is a connection with no session over opts: no environment, no
// transaction, no limits. A test overrides the field it exercises.
func stubHooks(opts *api.Options) *Hooks {
	if opts == nil {
		opts = api.NoOptions()
	}
	return &Hooks{
		Options:                  func() *api.Options { return opts },
		FailOnScanLimitReached:   func() bool { return false },
		StatementTimeout:         func() time.Duration { return 0 },
		MaxResultBytes:           func() int64 { return 0 },
		StatementNow:             time.Now,
		Env:                      func() *recordlayer.Env { return nil },
		ExecStatsLogger:          func() ExecutionStatsLogger { return nil },
		SlowQueryThresholdMicros: func() int64 { return 0 },
		ActiveTx:                 func() Tx { return nil },
		RecoverInto:              func(*error) {},
	}
}

// stubTx is a transaction that does nothing.
type stubTx struct{}

func (stubTx) Commit() error                                              { return nil }
func (stubTx) Rollback() error                                            { return nil }
func (stubTx) Abort(context.Context)                                      {}
func (stubTx) ScanStateIn(*recordlayer.Env) *recordlayer.ScanLimiterState { return nil }
func (stubTx) BindContext(context.Context)                                {}
func (stubTx) DetachContext()                                             {}

var _ Tx = stubTx{}
