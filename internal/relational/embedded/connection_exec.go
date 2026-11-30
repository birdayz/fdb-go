// Portions derived from FoundationDB Record Layer (
// EmbeddedRelationalConnection.java, RecordLayerSchema.java,
// ExceptionUtil.java, ExecuteProperties.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"database/sql/driver"

	"fdb.dev/internal/relational/planner"

	relexec "fdb.dev/internal/relational/executor"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"

	"fdb.dev/internal/relational/relapi"
)

// ExecContext executes SQL (DDL/DML/transaction) and returns the row-
// count result. Routes through cascadesGenerator in exec mode, which
// dispatches DML/DDL/transaction through execStatement and returns a
// Plan whose Execute aggregates RowsAffected across a multi-statement
// batch.
func (c *EmbeddedConnection) ExecContext(ctx context.Context, sql string, args []driver.NamedValue) (_ driver.Result, err error) {
	defer c.recoverInto(&err)
	defer func() { c.endTxOnEndedContext(ctx, err) }()
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	defer c.beginStatement()()

	defer c.releaseStatementParams()
	gen := c.newGenerator()
	gen.SetArgs(args)
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return nil, relexec.TranslateFDBError(err)
	}
	// A result set belongs on Query: Java's executeUpdate refuses it with
	// EXECUTE_UPDATE_RETURNED_RESULT_SET (after running the statement; Go
	// refuses before, see DIVERGENCES.md "DML statement-layer routing").
	if !plan.IsUpdate() {
		return nil, api.NewErrorf(api.ErrCodeExecuteUpdateReturnedResultSet,
			"query '%s' returns a result set, use JDBC executeQuery method instead", sql)
	}
	result, err := plan.Execute(ctx)
	if err != nil {
		return nil, relexec.TranslateFDBError(err)
	}
	return driver.RowsAffected(result.RowsAffected), nil
}

// QueryContext handles read-only queries (SELECT / SHOW). Routes
// through the query.Generator seam. Rejects multi-statement batches
// and non-row-returning Plans — behaviour matches the pre-seam
// QueryContext.
func (c *EmbeddedConnection) QueryContext(ctx context.Context, sql string, args []driver.NamedValue) (rows driver.Rows, err error) {
	defer func() {
		// A panic after the rows were made (the metadata observer) returns
		// no rows: database/sql would never close them.
		if err != nil && rows != nil {
			_ = rows.Close()
			rows = nil
		}
	}()
	defer c.recoverInto(&err)
	defer func() { c.endTxOnEndedContext(ctx, err) }()
	if c.closed.Load() {
		return nil, driver.ErrBadConn
	}
	defer c.beginStatement()()
	defer c.releaseStatementParams()
	if cerr := c.ensureCatalogInit(ctx); cerr != nil {
		return nil, cerr
	}
	endRead := c.beginStatementRead()
	// The shared read commits only on the success path below (planning writes
	// and post-commit hooks a page did not commit); an error or a panic
	// cancels it.
	statementOK := false
	defer func() { endRead(statementOK) }()
	gen := c.newGenerator()
	gen.SetArgs(args)
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return nil, relexec.TranslateFDBError(err)
	}
	// QueryContext expects a Rows-returning plan. A multi-statement
	// batch (MultiPlan) is always an update plan under today's
	// semantics; reject with the same message the pre-seam code used.
	if _, isMulti := plan.(*query.MultiPlan); isMulti {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation, "multi-statement queries are not supported")
	}
	// QueryContext returns rows; a DML (update) plan returns an affected-row
	// count, so it belongs on Exec, not Query. This is statement-layer
	// method routing (the analog of JDBC executeQuery rejecting an update
	// plan), not a Cascades limitation — DML plans plan and execute fine via
	// ExecContext. We reject before executing (no surprise mutation), a
	// deliberate divergence from Java's execute-then-throw (see DIVERGENCES).
	if plan.IsUpdate() {
		return nil, api.NewErrorf(api.ErrCodeNoResultSet,
			"query '%s' does not return result set, use JDBC executeUpdate method instead", sql)
	}
	result, err := plan.Execute(ctx)
	if err != nil {
		return nil, relexec.TranslateFDBError(err)
	}
	rows = planner.RowsOrEmpty(result.Rows)
	if observe := api.ResultSetMetaDataObserver(ctx); observe != nil {
		if withMeta, ok := rows.(interface{ MetaData() api.ResultSetMetaData }); ok {
			observe(withMeta.MetaData())
		}
	}
	statementOK = true
	return rows, nil
}

// PlanExplain runs the SQL through the Cascades planner and returns
// the physical plan's Explain string without executing the query.
// Useful for testing plan structure (e.g. verifying sort elimination).
func (c *EmbeddedConnection) PlanExplain(ctx context.Context, sql string) (_ string, err error) {
	defer c.recoverInto(&err)
	if err := c.ensureCatalogInit(ctx); err != nil {
		return "", err
	}
	gen := c.newGenerator()
	plan, err := gen.Plan(ctx, sql)
	if err != nil {
		return "", err
	}
	return plan.Explain(), nil
}

// execStatement routes a single parsed statement to the right handler.
func (c *EmbeddedConnection) execStatement(ctx context.Context, stmt antlrgen.IStatementContext) (int64, error) {
	if ddl := stmt.DdlStatement(); ddl != nil {
		create := ddl.CreateStatement()
		drop := ddl.DropStatement()
		var n int64
		var err error
		switch {
		case create != nil:
			n, err = c.execCreate(ctx, create)
		case drop != nil:
			n, err = c.execDrop(ctx, drop)
		case ddl.CreateTempFunction() != nil:
			n, err = c.execCreateTempFunction(ctx, ddl.CreateTempFunction().(*antlrgen.CreateTempFunctionContext))
		case ddl.DropTempFunction() != nil:
			n, err = c.execDropTempFunction(ctx, ddl.DropTempFunction().(*antlrgen.DropTempFunctionContext))
		default:
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "unsupported DDL statement")
		}
		// DDL changes schema metadata — invalidate cached query plans so
		// subsequent queries are re-planned against the new schema. A
		// temporary function changes none: plans that read one are keyed by
		// the transaction's functions (planCacheComponent).
		if err == nil && ddl.CreateTempFunction() == nil && ddl.DropTempFunction() == nil {
			c.invalidatePlanCache()
		}
		return n, err
	}
	// DML (INSERT/UPDATE/DELETE) no longer routes here — it executes through
	// the Cascades path (planDML). execStatement now handles only DDL and
	// transaction statements.
	if txn := stmt.TransactionStatement(); txn != nil {
		return c.execTransactionStatement(txn)
	}
	return 0, api.NewError(api.ErrCodeUnsupportedOperation, "unsupported statement type; supported: DDL, INSERT, UPDATE, DELETE")
}

// execTransactionStatement handles SQL COMMIT, ROLLBACK, and START TRANSACTION.
// These mirror what database/sql sends when applications use explicit transactions
// via the driver rather than BeginTx directly.
func (c *EmbeddedConnection) execTransactionStatement(txn antlrgen.ITransactionStatementContext) (int64, error) {
	switch {
	case txn.CommitStatement() != nil:
		if c.activeTx == nil {
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "COMMIT: no active transaction")
		}
		if err := c.activeTx.Commit(); err != nil {
			return 0, err
		}
		return 0, nil
	case txn.RollbackStatement() != nil:
		if c.activeTx == nil {
			return 0, nil // ROLLBACK outside transaction is a no-op
		}
		return 0, c.activeTx.Rollback()
	case txn.StartTransaction() != nil:
		if c.activeTx != nil {
			return 0, api.NewError(api.ErrCodeUnsupportedOperation, "nested transactions are not supported")
		}
		// The transaction outlives this statement, so it takes no statement context.
		if _, err := c.beginTransaction(context.Background()); err != nil {
			return 0, err
		}
		return 0, nil
	default:
		return 0, api.NewErrorf(api.ErrCodeUnsupportedOperation, "unsupported transaction statement: %s", txn.GetText())
	}
}

// releaseStatementParams drops the statement's parameter bindings.
func (c *EmbeddedConnection) releaseStatementParams() {
	for _, release := range c.releaseParams {
		release()
	}
	c.releaseParams = nil
}
