// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"context"
	"database/sql/driver"
	"strings"

	"fdb.dev/internal/relational/exceptionutil"

	"google.golang.org/protobuf/proto"

	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer/metadatapb"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// Generator is the single query generator for all SQL
// statements. SELECT and DML (INSERT/UPDATE/DELETE, VALUES and SELECT)
// route through the Cascades planner. EXPLAIN, SHOW, DDL, and
// transaction statements are handled directly via PlanFunc wrappers
// around the connection's exec* methods.
type Generator struct {
	h     *Hooks
	cache QueryPlanCache
	// INSERT keeps concrete bindings; SELECT and cached DML extract runtime
	// constants and constrain only the assumptions used by their cached plan.
	args []driver.NamedValue
	// programs are the binding walks compiled over the statement's cached
	// parse tree (parse_cache.go).
	programs *statementPrograms
	// params are the statement's bound parameters by byte offset
	// (bindStatementTable); nil when it has none.
	params *expr.Bindings
}

// NewGenerator is the generator planning for the connection h describes.
func NewGenerator(h *Hooks) *Generator {
	return &Generator{
		h:     h,
		cache: h.PlanCache(),
	}
}

// SetArgs sets the statement's bind arguments, which the next Plan binds.
func (g *Generator) SetArgs(args []driver.NamedValue) { g.args = args }

// execLogSQL returns the canonical query text for an execution record, or ""
// when execution logging is disabled. Gating here is what keeps the disabled
// path free of the substring allocation canonicalTextOf performs.
func (g *Generator) execLogSQL(parseCtx any) string {
	if g.h.ExecHooks().ExecStatsLogger() == nil {
		return ""
	}
	return canonicalTextOf(parseCtx)
}

func explainWithContext(ctx context.Context, explain func() string) (string, error) {
	if err := exceptionutil.ContextCancellationError(ctx); err != nil {
		return "", err
	}
	text := explain()
	if err := exceptionutil.ContextCancellationError(ctx); err != nil {
		return "", err
	}
	return text, nil
}

func (g *Generator) Plan(ctx context.Context, sql string) (query.Plan, error) {
	if err := exceptionutil.ContextCancellationError(ctx); err != nil {
		return nil, err
	}
	if cs, _ := g.h.Options().Get(api.OptCaseSensitiveIdentifiers).(bool); cs {
		sql = caseSensitiveIdentifiers(sql, func(name string) bool {
			if g.h.EnsureMetaData(ctx) != nil {
				return false
			}
			md := g.h.CachedMetaData()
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
	st, err := g.h.ParseCache().parseStatement(sql)
	if err != nil {
		return nil, err
	}
	root := st.root
	g.programs = &st.programs
	if err := checkDecimalConstants(root); err != nil {
		return nil, err
	}
	if mayCallSQLFunction(root) && g.h.EnsureMetaData(ctx) == nil {
		expanded, changed, err := expandSQLFunctions(sql, root, metaDataFunctions(g.h.CachedMetaData()))
		if err != nil {
			return nil, err
		}
		if changed {
			if st, err = g.h.ParseCache().parseStatement(expanded); err != nil {
				return nil, err
			}
			root = st.root
			g.programs = &st.programs
		}
	}
	release, params, err := bindStatementTable(root, g.args)
	if err != nil {
		return nil, err
	}
	g.params = params
	g.h.AddReleaseParams(release)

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
	if g.h.ReadOnly() {
		return nil, errReadOnlyStatement()
	}

	// Multi-statement batch: every child must be an update plan
	// (DDL/DML only). Refuse a mixed batch containing SELECT/SHOW.
	children := make([]query.Plan, 0, len(all))
	for _, s := range all {
		if err := exceptionutil.ContextCancellationError(ctx); err != nil {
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
func (g *Generator) planOne(ctx context.Context, stmt antlrgen.IStatementContext) (query.Plan, error) {
	h := g.h
	if h.ReadOnly() && !readOnlyAdmits(stmt) {
		return nil, errReadOnlyStatement()
	}
	if statementOptionsFor(stmt, h.Options()).snapshot && !snapshotAdmits(stmt) {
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
					rows, showErr := g.execShowStatement(execCtx, show)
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
func (g *Generator) planDDL(_ context.Context, stmt antlrgen.IStatementContext) (query.Plan, error) {
	h := g.h
	return &query.PlanFunc{
		ExecFn: func(execCtx context.Context) (query.Result, error) {
			n, execErr := h.ExecStatement(execCtx, stmt)
			if execErr != nil {
				return query.Result{}, execErr
			}
			return query.Result{RowsAffected: n}, nil
		},
		UpdateFn: func() bool { return true },
		ExplainFn: func() string {
			md := h.CachedMetaData()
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
func (g *Generator) planCacheKey(md *recordlayer.RecordMetaData, popts plannerOptions, text string) (cacheKey, bool) {
	temp, cacheable := g.h.PlanCacheComponent()
	dbPath, schema := "", ""
	if popts.useCollectedStatistics {
		sess := g.h.Session()
		dbPath, schema = sess.DBPath, sess.Schema
	}
	var scope strings.Builder
	scope.WriteString(planCacheScope(dbPath, schema, md.Version(), popts.cacheKeyPart()))
	writeLengthPrefixed(&scope, temp)
	return cacheKey{scope: scope.String(), sql: text}, cacheable
}

// PlanCacheComponent is a transaction's temporary functions as a plan-cache key
// component, Java's getTransactionBoundMetadataAsString in QueryCacheKey: a plan
// reads the functions, so it is cached under their definitions. ok is false when
// a definition may hold a parameter marker, whose bound value the key would not
// carry; such a statement is not cached.
func PlanCacheComponent(tempFunctions []*metadatapb.PUserDefinedFunction) (component string, ok bool) {
	if len(tempFunctions) == 0 {
		return "", true
	}
	var b strings.Builder
	for _, f := range tempFunctions {
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(f)
		if err != nil {
			return "", false
		}
		if def := f.GetSqlFunction().GetDefinition(); strings.ContainsAny(def, "?$") {
			return "", false
		}
		writeLengthPrefixed(&b, string(raw))
	}
	return b.String(), true
}

// sessionTemplate returns the name a table's qualifier must carry: the name of
// the session schema's TEMPLATE (functions.ResolveTargetTablePath), read from
// the same cached schema the plan's metadata comes from (cachedMetaData). With
// no session schema, or none cached (an explain-only generator without
// metadata), it is defaultEmbeddedTemplate.
func (g *Generator) sessionTemplate() string {
	if g.h != nil {
		if tmpl := g.h.CachedSchemaTemplate(); tmpl != nil {
			return tmpl.MetadataName()
		}
	}
	return defaultEmbeddedTemplate
}
