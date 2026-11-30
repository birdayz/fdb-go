// Portions derived from FoundationDB Record Layer (PlanGenerator.java),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"github.com/antlr4-go/antlr/v4"
)

// statementOptions is a statement's `OPTIONS (...)` clause (Java's
// statementOptions).
type statementOptions struct {
	noCache   bool // bypass the plan cache: neither read nor populate it
	logQuery  bool // the planning record is one to log (PlanGenerationInfo.LogQuery)
	dryRun    bool // DML previews its mutation instead of committing it
	rightDeep bool // plan with join enumeration restricted to right-deep trees
	snapshot  bool // execute the statement's reads at snapshot isolation
}

// parseStatementOptions collects the OPTIONS clauses anywhere under tree. The
// grammar admits the clause only at statement level, so a walk finds exactly
// the statement's own options (for INSERT … SELECT, the insert's).
func parseStatementOptions(tree antlr.Tree) statementOptions {
	var so statementOptions
	var walk func(antlr.Tree)
	walk = func(n antlr.Tree) {
		if n == nil {
			return
		}
		if opt, ok := n.(*antlrgen.StatementOptionContext); ok {
			switch {
			case opt.NOCACHE() != nil:
				so.noCache = true
			case opt.LOG() != nil:
				so.logQuery = true
			case opt.DRY() != nil:
				so.dryRun = true
			case opt.PLAN() != nil:
				so.rightDeep = true
			case opt.SNAPSHOT() != nil:
				so.snapshot = true
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			walk(n.GetChild(i))
		}
	}
	walk(tree)
	return so
}

// statementOptionsFor merges a statement's OPTIONS clause with the
// connection's options, as Java's PlanGenerator merges them (:170): DRY_RUN,
// ISOLATION_LEVEL_SNAPSHOT and LOG_QUERY set on the connection apply to every
// statement.
// (PLAN_RIGHT_DEEP on the connection reaches the planner through
// plannerOptionsFrom.)
func statementOptionsFor(tree antlr.Tree, opts *api.Options) statementOptions {
	so := parseStatementOptions(tree)
	so.dryRun = so.dryRun || api.OptBool(opts, api.OptDryRun, false)
	so.snapshot = so.snapshot || api.OptBool(opts, api.OptIsolationLevelSnapshot, false)
	so.logQuery = so.logQuery || api.OptBool(opts, api.OptLogQuery, false)
	return so
}

// errSnapshotOnlySelect is Java's validateIsolationLevelSnapshotOption refusal
// (PlanGenerator.java:507-517): snapshot isolation is for reads only.
func errSnapshotOnlySelect() error {
	return api.NewError(api.ErrCodeUnsupportedOperation,
		"OPTIONS (ISOLATION LEVEL SNAPSHOT) is only supported on SELECT queries")
}

// snapshotAdmits is the statement classification of Java's
// validateIsolationLevelSnapshotOption: a SELECT, or EXPLAIN/DESCRIBE of one.
// Transaction statements are Go-only and stay admitted.
func snapshotAdmits(stmt antlrgen.IStatementContext) bool {
	if stmt.SelectStatement() != nil || stmt.TransactionStatement() != nil {
		return true
	}
	if util := stmt.UtilityStatement(); util != nil {
		if full := util.FullDescribeStatement(); full != nil {
			if describe, ok := full.DescribeObjectClause().(*antlrgen.DescribeStatementsContext); ok {
				return describe.Query() != nil
			}
		}
	}
	return false
}

// errReadOnlyStatement refuses a statement on a read-only connection
// (SetReadOnly): only a SELECT, or EXPLAIN/DESCRIBE of one, may run there.
func errReadOnlyStatement() error {
	return api.NewError(api.ErrCodeUnsupportedOperation,
		"read-only connection: only SELECT and EXPLAIN of a SELECT are allowed")
}

// readOnlyAdmits is the statement classification of a read-only connection:
// snapshotAdmits without the transaction statements, which a read-only
// connection refuses (an explicit transaction there is BeginTx's).
func readOnlyAdmits(stmt antlrgen.IStatementContext) bool {
	return stmt.TransactionStatement() == nil && snapshotAdmits(stmt)
}
