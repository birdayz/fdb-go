// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"time"

	"fdb.dev/internal/relational/relapi"
)

// Options returns the connection's api.Options, or api.NoOptions() when
// none have been set. Used by the execution path to read the per-page
// scan-limit options and the statement-wide MAX_ROWS cap (RFC-106a).
func (c *EmbeddedConnection) Options() *api.Options {
	if c.options == nil {
		return api.NoOptions()
	}
	return c.options
}

// ActiveTransactionTags reports the FDB transaction tags carried by the
// connection's currently-open explicit transaction, or nil when there is none.
//
// Operational introspection: with OptTransactionTags driving per-tenant
// throttling, "which tag is this session actually running under" is a question
// an operator asks of a stuck connection, and the answer is otherwise invisible
// once the option has been translated into transaction state.
//
// Returns nil on the libfdb_c backend, whose options surface is write-only and
// so cannot report tags back.
func (c *EmbeddedConnection) ActiveTransactionTags() []string {
	if c.activeTx == nil || c.activeTx.rctx == nil {
		return nil
	}
	tagged, ok := c.activeTx.rctx.Transaction().Options().(interface{ Tags() []string })
	if !ok {
		return nil
	}
	return tagged.Tags()
}

// SetOptions REPLACES the connection's whole option set, and makes it the set
// ResetSession restores when a pooled connection is returned (the driver's
// connector installs the DSN's options this way). Passing nil resets to
// defaults. To change one option, use SetOption, which keeps the rest (the
// DSN's restrict_ddl_to_session_database among them) and lasts one borrow;
// what SetOptions installs reaches every later borrower. Not safe to call
// concurrently with query execution on the same connection (matches
// database/sql's per-Conn threading contract).
func (c *EmbeddedConnection) SetOptions(o *api.Options) {
	c.options = o
	c.baseOptions = o
}

// SetOption sets one connection option, keeping the others, after checking
// it against the option's contract (22023 otherwise), as Java's
// EmbeddedRelationalConnection.setOption merges into its Options
// (Options.java:378-379, 424-436). It lasts until ResetSession: a database/sql
// caller reaching it through Conn.Raw changes only its own borrow, so the
// next borrower of the pooled connection never inherits, say, DRY_RUN and
// silently writes nothing. A statement captures the options once, when it
// executes, so a change between two pages of one result does not change the
// rest of it.
func (c *EmbeddedConnection) SetOption(name api.OptionName, value any) error {
	if err := api.ValidateOption(name, value); err != nil {
		return err
	}
	c.options = c.Options().With(name, value)
	return nil
}

// SetFailOnScanLimitReached toggles the Java setFailOnScanLimitReached(true)
// behavior (RFC-106a): when true a leaf cursor hitting a scan/byte limit
// errors (54F01) instead of paginating. Default false. Like the other
// Go-local settings below, it lasts until ResetSession: one pool borrow.
func (c *EmbeddedConnection) SetFailOnScanLimitReached(v bool) {
	c.failOnScanLimitReached = v
}

// SetStatementTimeout sets the per-Execute wall-clock deadline (RFC-106a).
// A non-positive duration disables it. PER-REQUEST semantics: it bounds a
// single Execute (all its pages); a continuation resumed by a new request
// starts a fresh deadline. There is intentionally no `SET statement_timeout
// = …` SQL path — the parser grammar has no generic SET <var> = <val> rule
// (only SET TRANSACTION), so a grammar change would be required; this
// connection-field setter is the Go-local config instead (RFC-106a §3). It
// lasts until ResetSession.
func (c *EmbeddedConnection) SetStatementTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	c.statementTimeout = d
}

// SetMaxResultBytes sets the statement-wide returned-row byte cap
// (RFC-106a §5). A non-positive value disables it. The accounted size is
// the cheap tuple-encoded length of each returned row, not exact heap — a
// non-exact egress ceiling. It lasts until ResetSession.
func (c *EmbeddedConnection) SetMaxResultBytes(n int64) {
	if n < 0 {
		n = 0
	}
	c.maxResultBytes = n
}

// SetPlanLogger installs a planning-metrics logger (RFC-034). Passing nil
// disables planning logging. It lasts until ResetSession. Not safe to call
// concurrently with query planning on the same connection (matches
// database/sql's per-Conn threading contract).
func (c *EmbeddedConnection) SetPlanLogger(l PlanGenerationLogger) {
	c.planLogger = l
}

// SetExecutionStatsLogger installs a post-execution statistics logger
// (RFC-211). Passing nil disables execution logging. It lasts until
// ResetSession. Not safe to call concurrently with statement execution on the
// same connection (matches database/sql's per-Conn threading contract, same
// as SetPlanLogger).
func (c *EmbeddedConnection) SetExecutionStatsLogger(l ExecutionStatsLogger) {
	c.execStatsLogger = l
}

// SetSlowQueryThresholdMicros sets the slow-query threshold in microseconds.
// A non-positive value disables the slow-query flag. The threshold governs
// both dimensions independently: PlanGenerationInfo.SlowQuery reports that
// PLANNING exceeded it, ExecutionStats.SlowQuery that EXECUTION did. It lasts
// until ResetSession.
func (c *EmbeddedConnection) SetSlowQueryThresholdMicros(micros int64) {
	c.slowQueryThresholdMicros = micros
}

// SetDefaultFailOnScanLimitReached sets FailOnScanLimitReached for this
// connection and makes ResetSession restore it across pool checkouts.
func (c *EmbeddedConnection) SetDefaultFailOnScanLimitReached(v bool) {
	c.failOnScanLimitReached = v
	c.baseFailOnScanLimitReached = v
}

// SetDefaultStatementTimeout sets StatementTimeout for this connection and
// makes ResetSession restore it across pool checkouts.
func (c *EmbeddedConnection) SetDefaultStatementTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	c.statementTimeout = d
	c.baseStatementTimeout = d
}

// SetDefaultMaxResultBytes sets MaxResultBytes for this connection and makes
// ResetSession restore it across pool checkouts.
func (c *EmbeddedConnection) SetDefaultMaxResultBytes(n int64) {
	if n < 0 {
		n = 0
	}
	c.maxResultBytes = n
	c.baseMaxResultBytes = n
}

// SetDefaultPlanLogger installs a PlanGenerationLogger that survives
// ResetSession across pool checkouts.
func (c *EmbeddedConnection) SetDefaultPlanLogger(l PlanGenerationLogger) {
	c.planLogger = l
	c.basePlanLogger = l
}

// SetDefaultExecutionStatsLogger installs an ExecutionStatsLogger that survives
// ResetSession across pool checkouts.
func (c *EmbeddedConnection) SetDefaultExecutionStatsLogger(l ExecutionStatsLogger) {
	c.execStatsLogger = l
	c.baseExecStatsLogger = l
}

// SetDefaultSlowQueryThresholdMicros sets the slow-query threshold in
// microseconds and makes ResetSession restore it across pool checkouts.
func (c *EmbeddedConnection) SetDefaultSlowQueryThresholdMicros(micros int64) {
	c.slowQueryThresholdMicros = micros
	c.baseSlowQueryThresholdMicros = micros
}

// defaultSlowQueryThresholdMicros reads the canonical slow-query threshold
// default from the options package so there is a single source of truth for
// the value (api.OptLogSlowQueryThresholdMicros). Falls back to 0 (disabled)
// if the option is absent or not an int64.
func defaultSlowQueryThresholdMicros() int64 {
	if v, ok := api.DefaultOptionValues()[api.OptLogSlowQueryThresholdMicros].(int64); ok {
		return v
	}
	return 0
}
