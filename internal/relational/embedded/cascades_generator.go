// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"fdb.dev/internal/unicode15"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// cascadesGenerator is the single query generator for all SQL
// statements. SELECT and DML (INSERT/UPDATE/DELETE, VALUES and SELECT)
// route through the Cascades planner. EXPLAIN, SHOW, DDL, and
// transaction statements are handled directly via PlanFunc wrappers
// around the connection's exec* methods.
type cascadesGenerator struct {
	c     *EmbeddedConnection
	cache queryPlanCache
	// INSERT keeps concrete bindings; SELECT and cached DML extract runtime
	// constants and constrain only the assumptions used by their cached plan.
	args []driver.NamedValue
	// programs are the binding walks compiled over the statement's cached
	// parse tree (parse_cache.go).
	programs *statementPrograms
}

func newCascadesGenerator(c *EmbeddedConnection) *cascadesGenerator {
	if c.planCache == nil {
		c.planCache = NewPlanCache(256)
	}
	return &cascadesGenerator{
		c:     c,
		cache: c.planCache,
	}
}

func contextCancellationError(ctx context.Context) error {
	if ctx == nil {
		return errors.New("embedded planner: nil context")
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil || cause == err {
		return err
	}
	return fmt.Errorf("%w: %w", err, cause)
}

func isContextCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func explainWithContext(ctx context.Context, explain func() string) (string, error) {
	if err := contextCancellationError(ctx); err != nil {
		return "", err
	}
	text := explain()
	if err := contextCancellationError(ctx); err != nil {
		return "", err
	}
	return text, nil
}

func (g *cascadesGenerator) Plan(ctx context.Context, sql string) (query.Plan, error) {
	if err := contextCancellationError(ctx); err != nil {
		return nil, err
	}
	if cs, _ := g.c.Options().Get(api.OptCaseSensitiveIdentifiers).(bool); cs {
		sql = caseSensitiveIdentifiers(sql, func(name string) bool {
			if g.c.ensureMetaData(ctx) != nil {
				return false
			}
			md := g.c.cachedMetaData()
			if md == nil {
				return false
			}
			for _, function := range md.UserDefinedFunctions() {
				if macro := function.GetUserDefinedMacroFunction(); macro != nil && unicode15.EqualFold(macro.GetFunctionName(), name) {
					return true
				}
			}
			return false
		})
	}
	st, err := g.c.parseStatement(sql)
	if err != nil {
		return nil, err
	}
	root := st.root
	g.programs = &st.programs
	if err := checkDecimalConstants(root); err != nil {
		return nil, err
	}
	if mayCallSQLFunction(root) && g.c.ensureMetaData(ctx) == nil {
		expanded, changed, err := expandSQLFunctions(sql, root, metaDataFunctions(g.c.cachedMetaData()))
		if err != nil {
			return nil, err
		}
		if changed {
			if st, err = g.c.parseStatement(expanded); err != nil {
				return nil, err
			}
			root = st.root
			g.programs = &st.programs
		}
	}
	release, err := bindStatementParameters(root, g.args)
	if err != nil {
		return nil, err
	}
	g.c.releaseParams = append(g.c.releaseParams, release)

	stmts := root.Statements()
	if stmts == nil || len(stmts.AllStatement()) == 0 {
		return &query.PlanFunc{
			ExecFn: func(_ context.Context) (query.Result, error) {
				return query.Result{RowsAffected: 0}, nil
			},
			UpdateFn:  func() bool { return true },
			ExplainFn: func() string { return "empty" },
		}, nil
	}

	all := stmts.AllStatement()
	if len(all) == 1 {
		return g.planOne(ctx, all[0])
	}
	// A batch may hold only DDL and DML, none of which a read-only connection
	// runs.
	if g.c.readOnly {
		return nil, errReadOnlyStatement()
	}

	// Multi-statement batch: every child must be an update plan
	// (DDL/DML only). Refuse a mixed batch containing SELECT/SHOW.
	children := make([]query.Plan, 0, len(all))
	for _, s := range all {
		if err := contextCancellationError(ctx); err != nil {
			return nil, err
		}
		p, pErr := g.planOne(ctx, s)
		if pErr != nil {
			return nil, pErr
		}
		if !p.IsUpdate() {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation,
				"multi-statement batches must be DDL/DML only")
		}
		children = append(children, p)
	}
	return &query.MultiPlan{Plans: children}, nil
}

// planOne dispatches a single parsed statement to the appropriate
// planning path: EXPLAIN, SELECT (via Cascades), DML (via Cascades),
// SHOW, DDL, or transaction.
func (g *cascadesGenerator) planOne(ctx context.Context, stmt antlrgen.IStatementContext) (query.Plan, error) {
	c := g.c
	if c.readOnly && !readOnlyAdmits(stmt) {
		return nil, errReadOnlyStatement()
	}
	if statementOptionsFor(stmt, c.Options()).snapshot && !snapshotAdmits(stmt) {
		return nil, errSnapshotOnlySelect()
	}

	// EXPLAIN <inner> → driver.Rows plan with a single PLAN column.
	if util := stmt.UtilityStatement(); util != nil {
		if full := util.FullDescribeStatement(); full != nil {
			return g.planExplain(ctx, full)
		}
	}

	// DML: INSERT/UPDATE/DELETE (VALUES and SELECT) all execute through the
	// single Cascades path. ExecContext reads RowsAffected; QueryContext
	// rejects update plans (it returns rows, not counts).
	if dml := stmt.DmlStatement(); dml != nil {
		return g.planDML(ctx, dml)
	}

	// SELECT: route through Cascades pipeline.
	if sel := stmt.SelectStatement(); sel != nil {
		return g.planSelect(ctx, sel)
	}

	// SHOW → driver.Rows plan (via admin dispatch).
	if admin := stmt.AdministrationStatement(); admin != nil {
		if show := admin.ShowStatement(); show != nil {
			return &query.PlanFunc{
				ExecFn: func(execCtx context.Context) (query.Result, error) {
					rows, showErr := c.execShowStatement(execCtx, show)
					if showErr != nil {
						return query.Result{}, showErr
					}
					return query.Result{Rows: rows}, nil
				},
				UpdateFn:  func() bool { return false },
				ExplainFn: func() string { return explainStatement("SHOW", show) },
			}, nil
		}
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"only SHOW administration statements are supported")
	}

	// DDL → update plan through execStatement.
	if ddl := stmt.DdlStatement(); ddl != nil {
		return g.planDDL(ctx, stmt)
	}

	// Transaction statements (COMMIT / ROLLBACK / START TRANSACTION).
	if stmt.TransactionStatement() != nil {
		return g.planDDL(ctx, stmt)
	}

	return nil, api.NewError(api.ErrCodeUnsupportedOperation, "unsupported statement type; supported: DDL, INSERT, UPDATE, DELETE")
}

// planDDL wraps a DDL or transaction statement in a PlanFunc that
// delegates to connection.execStatement.
func (g *cascadesGenerator) planDDL(_ context.Context, stmt antlrgen.IStatementContext) (query.Plan, error) {
	c := g.c
	return &query.PlanFunc{
		ExecFn: func(execCtx context.Context) (query.Result, error) {
			n, execErr := c.execStatement(execCtx, stmt)
			if execErr != nil {
				return query.Result{}, execErr
			}
			return query.Result{RowsAffected: n}, nil
		},
		UpdateFn: func() bool { return true },
		ExplainFn: func() string {
			md := c.cachedMetaData()
			if dml := stmt.DmlStatement(); dml != nil {
				if del := dml.DeleteStatement(); del != nil {
					if md != nil {
						if op, _ := buildLogicalPlanForDeleteWithCatalog(del, md, g.sessionTemplate()); op != nil {
							return op.Explain("")
						}
					}
					if op := buildLogicalPlanForDelete(del); op != nil {
						return op.Explain("")
					}
				}
				if upd := dml.UpdateStatement(); upd != nil {
					if md != nil {
						if op, _ := buildLogicalPlanForUpdateWithCatalog(upd, md, g.sessionTemplate()); op != nil {
							return op.Explain("")
						}
					}
					if op := buildLogicalPlanForUpdate(upd); op != nil {
						return op.Explain("")
					}
				}
				if ins := dml.InsertStatement(); ins != nil {
					if md != nil {
						if op, _ := buildLogicalPlanForInsertWithCatalog(ins, md, g.sessionTemplate()); op != nil {
							return op.Explain("")
						}
					}
					if op := buildLogicalPlanForInsert(ins); op != nil {
						return op.Explain("")
					}
				}
			}
			return explainStatement(statementKind(stmt), stmt)
		},
	}, nil
}

// defaultEmbeddedTemplate is the table qualifier the embedded planner accepts
// when it plans with metadata and no schema template (the FDB test and
// planner harnesses): the name such a harness's tables are qualified by. A
// session plans with its schema's template name (sessionTemplate). RFC-142.
const defaultEmbeddedTemplate = "S"

// planCacheKey is a statement's plan-cache query key, Java's QueryCacheKey
// under the template's primary entry: the template version, the planner
// options (the readable-index view included, read from this store before the
// key is built), the transaction's temporary functions (Java's
// transaction-bound metadata) and the token-rendered text. Every schema of one
// template shares a plan, as in Java. A plan that ranked on this store's
// collected statistics (PLANNER_STATISTICS) is the exception and stays keyed
// to its database and schema. cacheable is false when the temporary functions
// cannot be keyed.
func (g *cascadesGenerator) planCacheKey(md *recordlayer.RecordMetaData, popts plannerOptions, text string) (cacheKey, bool) {
	temp, cacheable := g.c.activeTx.planCacheComponent()
	dbPath, schema := "", ""
	if popts.useCollectedStatistics {
		dbPath, schema = g.c.sess.DBPath, g.c.sess.Schema
	}
	var scope strings.Builder
	scope.WriteString(planCacheScope(dbPath, schema, md.Version(), popts.cacheKeyPart()))
	writeLengthPrefixed(&scope, temp)
	return cacheKey{scope: scope.String(), sql: text}, cacheable
}

// sessionTemplate returns the name a table's qualifier must carry: the name of
// the session schema's TEMPLATE (functions.ResolveTargetTablePath), read from
// the same cached schema the plan's metadata comes from (cachedMetaData). With
// no session schema, or none cached (an explain-only generator without
// metadata), it is defaultEmbeddedTemplate.
func (g *cascadesGenerator) sessionTemplate() string {
	if g.c != nil {
		if tmpl := g.c.cachedSchemaTemplate(); tmpl != nil {
			return tmpl.MetadataName()
		}
	}
	return defaultEmbeddedTemplate
}
