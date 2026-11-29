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
	"fmt"
	"strings"

	"fdb.dev/internal/unicode15"

	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
	"fdb.dev/pkg/recordlayer"
)

// planExplain handles `EXPLAIN <query|delete|insert|update>`.
// For SELECT queries, runs the full Cascades pipeline and returns
// physPlan.Explain() as the PLAN column. For DML, uses the existing
// buildLogicalPlanFor*WithCatalog functions for the explain text.
func (g *cascadesGenerator) planExplain(ctx context.Context, full antlrgen.IFullDescribeStatementContext) (query.Plan, error) {
	objClause := full.DescribeObjectClause()
	if objClause == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"EXPLAIN requires an inner statement")
	}
	descStmts, ok := objClause.(*antlrgen.DescribeStatementsContext)
	if !ok {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"EXPLAIN form not supported (only EXPLAIN <query|insert|update|delete>)")
	}
	planText, explainErr := g.computeExplainText(ctx, descStmts)
	if explainErr != nil {
		return nil, explainErr
	}
	if planText == "" {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"EXPLAIN inner statement produced no plan text")
	}
	return &query.PlanFunc{
		ExecFn: func(_ context.Context) (query.Result, error) {
			return query.Result{Rows: &staticRows{
				cols: []string{"PLAN"},
				rows: [][]driver.Value{{planText}},
			}}, nil
		},
		UpdateFn:  func() bool { return false },
		ExplainFn: func() string { return "EXPLAIN: " + planText },
	}, nil
}

// explainLogicalQuery renders the logical-plan text for a query, preferring
// the catalog-aware builder when metadata is available. It is the EXPLAIN half
// of the ExplainFn that planSelect installs for the two query shapes that never
// reach Cascades, and reproduces all three of its steps — including the
// echo-the-statement last resort, which both logical builders can fall through
// to (buildLogicalPlanForQuery returns nil on an out-of-scope query body or CTE
// body). Returning "" there instead would make planExplain raise
// "produced no plan text" for a query whose own plan renders that echo, which
// is the same failure this file exists to remove, pointed the other way.
//
// planSelect echoes the SelectStatement node while EXPLAIN hands us the Query
// node; the grammar is `selectStatement : query`, a single child, so the two
// GetText() renderings are identical.
func (g *cascadesGenerator) explainLogicalQuery(ctx context.Context, q antlrgen.IQueryContext, md *recordlayer.RecordMetaData) (string, error) {
	if err := contextCancellationError(ctx); err != nil {
		return "", err
	}
	if md != nil {
		if op, err := buildLogicalPlanForQueryWithTemplate(q, md, g.sessionTemplate()); err == nil && op != nil {
			return explainWithContext(ctx, func() string { return op.Explain("") })
		}
	}
	if op := buildLogicalPlanForQuery(q); op != nil {
		return explainWithContext(ctx, func() string { return op.Explain("") })
	}
	return explainWithContext(ctx, func() string { return explainStatement("SELECT", q) })
}

// computeExplainText builds the plan-tree text for the inner
// statement of an EXPLAIN.
//
// The SELECT branch holds this invariant: EXPLAIN renders the plan the engine
// would actually run, or fails with the error running the query itself would
// raise — it never renders a plan the engine cannot execute. It mirrors
// planSelect's routing one-for-one, error returns included: once Cascades is
// attempted, its failure IS the answer. Java behaves the same way — an
// unplannable EXPLAIN lets UnableToPlanException propagate as 0AF00, and its
// relational layer has no logical-plan renderer on the EXPLAIN path at all.
// The logical-text arms that remain are the shapes where planSelect itself
// yields no physical plan, so EXPLAIN and the executed query still agree on
// what they describe; each is annotated at its branch.
//
// The DML branches do NOT hold it, and knowingly so. They render logical text
// while planDML builds a real Cascades plan, so EXPLAIN describes a different
// tree than the one that executes. That is a weaker defect than the SELECT one
// — the statement does run — but it is a divergence from Java, which renders
// the physical RecordQueryPlan for DML too. Tracked in TODO.md; see the note
// above the DML arms.
func (g *cascadesGenerator) computeExplainText(ctx context.Context, d *antlrgen.DescribeStatementsContext) (string, error) {
	if err := contextCancellationError(ctx); err != nil {
		return "", err
	}
	c := g.c
	md := c.cachedMetaData()

	if q := d.Query(); q != nil {
		// Explain-only mode (no FDB session): planSelect routes to
		// planSelectExplainOnly, whose plan renders this same logical text and
		// refuses to execute. There is no physical plan in this mode to hide,
		// so matching it is the accurate answer, not a degrade.
		if c.sess == nil || c.sess.DB == nil {
			return g.explainLogicalQuery(ctx, q, md)
		}
		// INFORMATION_SCHEMA is a Go-only extension served off the catalog by
		// execSystemTableQuery, never by Cascades. planSelect's PlanFunc runs
		// the same three-step rendering as its own Explain, so EXPLAIN reports
		// the plan that really runs.
		if referencesInformationSchema(q) {
			return g.explainLogicalQuery(ctx, q, md)
		}
		// From here the Cascades plan IS the plan. Every failure below is the
		// failure `SELECT ...` would raise, so it is surfaced verbatim.
		if err := c.ensureMetaData(ctx); err != nil {
			return "", err
		}
		freshMd := c.cachedMetaData()
		if freshMd == nil {
			return "", api.NewError(api.ErrCodeUnsupportedQuery,
				"no schema metadata available")
		}
		plan, planErr := g.planSelectCascades(ctx, q, freshMd, false, statementOptionsFor(d, g.c.Options()))
		if planErr != nil {
			return "", planErr
		}
		return explainWithContext(ctx, plan.Explain)
	}
	// DML renders logical text. Java's EXPLAIN of a DML statement produces the
	// physical RecordQueryPlan instead (the mutation is not executed); closing
	// that gap is tracked in TODO.md, not done here.
	if del := d.DeleteStatement(); del != nil {
		if md != nil {
			if op, _ := buildLogicalPlanForDeleteWithCatalog(del, md, g.sessionTemplate()); op != nil {
				return explainWithContext(ctx, func() string { return op.Explain("") })
			}
		}
		if op := buildLogicalPlanForDelete(del); op != nil {
			return explainWithContext(ctx, func() string { return op.Explain("") })
		}
	}
	if ins := d.InsertStatement(); ins != nil {
		if md != nil {
			if op, _ := buildLogicalPlanForInsertWithCatalog(ins, md, g.sessionTemplate()); op != nil {
				return explainWithContext(ctx, func() string { return op.Explain("") })
			}
		}
		if op := buildLogicalPlanForInsert(ins); op != nil {
			return explainWithContext(ctx, func() string { return op.Explain("") })
		}
	}
	if upd := d.UpdateStatement(); upd != nil {
		if md != nil {
			if op, _ := buildLogicalPlanForUpdateWithCatalog(upd, md, g.sessionTemplate()); op != nil {
				return explainWithContext(ctx, func() string { return op.Explain("") })
			}
		}
		if op := buildLogicalPlanForUpdate(upd); op != nil {
			return explainWithContext(ctx, func() string { return op.Explain("") })
		}
	}
	if err := contextCancellationError(ctx); err != nil {
		return "", err
	}
	return "", nil
}

// NewExplainOnlyGenerator constructs a Generator suitable for capturing
// Plan.Explain() output without executing. The returned Generator is
// backed by a zero-value EmbeddedConnection — Plan.Execute on the
// returned plans is unsupported (no FDB, no catalog, no session
// state). Used by the plan-equivalence harness (RFC-022 section 4.-1) to
// produce plan trees for diffing against Java's planner output.
//
// Catalog-aware predicate trees (buildLogicalPlanFor*WithCatalog
// paths) require non-nil RecordMetaData; this constructor always
// produces text-only logical plans. Use NewExplainOnlyGeneratorWithSchema
// to unlock the catalog-aware branch.
func NewExplainOnlyGenerator() query.Generator {
	return newCascadesGenerator(&EmbeddedConnection{})
}

// NewExplainOnlyGeneratorWithSchema is the catalog-aware companion to
// NewExplainOnlyGenerator. It parses the supplied CREATE SCHEMA
// TEMPLATE DDL into an in-memory RecordLayerSchemaTemplate (no FDB
// write), wraps it in an api.Schema bound to a synthetic database +
// schema, and seeds the connection's SchemaCache. Subsequent
// statements planned through the returned Generator route through the
// buildLogicalPlanFor*WithCatalog paths so WHERE clauses appear as
// real cascades.predicates.QueryPredicate trees in the Explain output.
//
// schemaDDL must contain exactly one CREATE SCHEMA TEMPLATE
// statement. Multiple-statement DDL or any non-CREATE-SCHEMA-TEMPLATE
// shape returns an error — callers should isolate the schema DDL from
// the SELECT/DML they intend to plan.
func NewExplainOnlyGeneratorWithSchema(schemaDDL string) (query.Generator, error) {
	tmpl, err := buildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		return nil, err
	}
	const dbPath = "/FRL/explain"
	const schemaName = "s"
	sess := &session.Session{
		DBPath: dbPath,
		Schema: schemaName,
		SchemaCache: map[string]api.Schema{
			session.SchemaCacheKey(dbPath, schemaName): tmpl.GenerateSchema(dbPath, schemaName),
		},
	}
	return newCascadesGenerator(&EmbeddedConnection{sess: sess}), nil
}

// startsWithCreateSchemaTemplate reports whether ddl begins (after
// leading whitespace) with the case-insensitive "CREATE SCHEMA
// TEMPLATE" header. Used to decide whether buildSchemaTemplateFromDDL
// must auto-wrap a bare body.
func startsWithCreateSchemaTemplate(ddl string) bool {
	t := strings.TrimSpace(ddl)
	if len(t) < len("CREATE SCHEMA TEMPLATE") {
		return false
	}
	return unicode15.EqualFold(t[:len("CREATE SCHEMA TEMPLATE")], "CREATE SCHEMA TEMPLATE")
}

// BuildSchemaTemplateFromDDL parses schemaDDL as a single CREATE SCHEMA
// TEMPLATE statement (auto-wrapping bare CREATE TABLE/INDEX clauses) and
// builds the RecordLayerSchemaTemplate without any catalog write. It is the
// programmatic entry to the exact metadata the DDL path produces — used by
// wire-level index tests that need the DDL-generated metadata against a real
// record store.
func BuildSchemaTemplateFromDDL(schemaDDL string) (*metadata.RecordLayerSchemaTemplate, error) {
	return buildSchemaTemplateFromDDL(schemaDDL)
}

// BuildSchemaTemplateFromDDLNamed is BuildSchemaTemplateFromDDL with an
// explicit template name for bare clause bodies. The name matters at the
// wire level: it is the descriptor FILE name inside the persisted
// RecordMetaData, so a cross-engine byte comparison must build under the
// same name Java persisted. Quoted to preserve case (Java's harness sets
// the name programmatically, case intact).
func BuildSchemaTemplateFromDDLNamed(schemaDDL, name string) (*metadata.RecordLayerSchemaTemplate, error) {
	if startsWithCreateSchemaTemplate(schemaDDL) {
		return buildSchemaTemplateFromDDL(schemaDDL)
	}
	return buildSchemaTemplateFromDDL(`CREATE SCHEMA TEMPLATE "` + name + `" ` + schemaDDL)
}

// buildSchemaTemplateFromDDL parses schemaDDL as a single
// CREATE SCHEMA TEMPLATE statement and builds a
// RecordLayerSchemaTemplate without performing any catalog write, through
// buildSchemaTemplate, the front end CREATE SCHEMA TEMPLATE executes.
func buildSchemaTemplateFromDDL(schemaDDL string) (*metadata.RecordLayerSchemaTemplate, error) {
	wrapped := schemaDDL
	if !startsWithCreateSchemaTemplate(schemaDDL) {
		wrapped = "CREATE SCHEMA TEMPLATE auto_template " + schemaDDL
	}
	root, err := parser.Parse(wrapped)
	if err != nil {
		return nil, fmt.Errorf("parse schema DDL: %w", err)
	}
	stmts := root.Statements()
	if stmts == nil {
		return nil, fmt.Errorf("schema DDL must contain exactly one statement, got 0")
	}
	if len(stmts.AllStatement()) != 1 {
		return nil, fmt.Errorf("schema DDL must contain exactly one statement, got %d",
			len(stmts.AllStatement()))
	}
	create := stmts.AllStatement()[0].DdlStatement()
	if create == nil {
		return nil, fmt.Errorf("schema DDL must be a CREATE SCHEMA TEMPLATE statement")
	}
	cs := create.CreateStatement()
	if cs == nil {
		return nil, fmt.Errorf("schema DDL must be a CREATE SCHEMA TEMPLATE statement")
	}
	stCtx, ok := cs.(*antlrgen.CreateSchemaTemplateStatementContext)
	if !ok {
		return nil, fmt.Errorf("schema DDL must be a CREATE SCHEMA TEMPLATE statement, got %T", cs)
	}
	// The production front end, the one CREATE SCHEMA TEMPLATE executes.
	return buildSchemaTemplate(stCtx)
}

// explainStatement returns a trivial textual description of a parsed
// statement: the kind (SELECT / INSERT / UPDATE / DELETE / DDL / SHOW)
// followed by its source text.
func explainStatement(kind string, node interface {
	GetText() string
},
) string {
	txt := ""
	if node != nil {
		txt = node.GetText()
	}
	if txt == "" {
		return kind
	}
	return fmt.Sprintf("%s: %s", kind, txt)
}

// statementKind returns a short human-readable tag for a parsed top-
// level statement.
func statementKind(stmt antlrgen.IStatementContext) string {
	if stmt == nil {
		return "STATEMENT"
	}
	if ddl := stmt.DdlStatement(); ddl != nil {
		return "DDL"
	}
	if dml := stmt.DmlStatement(); dml != nil {
		switch {
		case dml.InsertStatement() != nil:
			return "INSERT"
		case dml.DeleteStatement() != nil:
			return "DELETE"
		case dml.UpdateStatement() != nil:
			return "UPDATE"
		}
		return "DML"
	}
	if stmt.TransactionStatement() != nil {
		return "TX"
	}
	return "STATEMENT"
}
