// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// SemanticAnalyzer.java, RecordLayerTable.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"context"
	"database/sql/driver"
	"regexp"
	"strings"

	"fdb.dev/internal/relational/catalog"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// DDL execution: CREATE / DROP DATABASE / SCHEMA / SCHEMA TEMPLATE.
// Template (incl. view/function), table/column, and index DDL builders
// live in ddl_template.go, ddl_table.go, and ddl_index.go.
//
// Every DDL statement resolves to an api.ConstantAction obtained
// from c.sess.Factory and executed in its own auto-commit
// transaction via runDDL, which also gates on ensureCatalogInit to
// make sure the root catalog state is bootstrapped before the
// first DDL on a fresh cluster.

func (c *EmbeddedConnection) execCreate(ctx context.Context, cs antlrgen.ICreateStatementContext) (int64, error) {
	switch t := cs.(type) {
	case *antlrgen.CreateDatabaseStatementContext:
		return c.execCreateDatabase(ctx, t)
	case *antlrgen.CreateSchemaStatementContext:
		return c.execCreateSchema(ctx, t)
	case *antlrgen.CreateSchemaTemplateStatementContext:
		return c.execCreateSchemaTemplate(ctx, t)
	default:
		return 0, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported CREATE statement: %T", cs)
	}
}

func (c *EmbeddedConnection) execDrop(ctx context.Context, ds antlrgen.IDropStatementContext) (int64, error) {
	switch t := ds.(type) {
	case *antlrgen.DropDatabaseStatementContext:
		return c.execDropDatabase(ctx, t)
	case *antlrgen.DropSchemaStatementContext:
		return c.execDropSchema(ctx, t)
	case *antlrgen.DropSchemaTemplateStatementContext:
		return c.execDropSchemaTemplate(ctx, t)
	default:
		return 0, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported DROP statement: %T", ds)
	}
}

// databasePathOf is a DDL statement's database path as Java reads it: the
// path's uid normalized as an identifier (DdlVisitor's visitUid(ctx.path()
// .uid()), IdentifierVisitor.visitUid: normalizeString of the uid's text), so
// an unquoted path folds to upper case whole and a quoted one is kept as
// written (measured against the JVM: `create database /test/x` stores
// /TEST/X; conformance "the DSN's schema option reaches the schema Java's
// does"). Go stored the path verbatim, a database row Java cannot reach.
//
// Every statement that takes a path reads it this way in Java: CREATE/DROP
// DATABASE, CREATE/DROP SCHEMA, SHOW DATABASES WITH PREFIX
// (MetadataPlanVisitor.visitShowDatabasesStatement, whose prefix Java then
// ignores), DESCRIBE SCHEMA and COPY. The first five go through here; DESCRIBE
// SCHEMA (0A000 in Go, RFC-257 WS-E) and COPY (no Go route, WS-K) must when
// they are ported.
func databasePathOf(text string) string {
	return functions.NormalizeIdentifier(text)
}

// templateNameOf is a schema template's name as Java reads it: the uid
// normalized as an identifier, at every statement that names a template
// (DdlVisitor.visitUid at :495 CREATE SCHEMA TEMPLATE, :573 CREATE SCHEMA …
// WITH TEMPLATE, :607 DROP SCHEMA TEMPLATE). An unquoted name folds to upper
// case and a quoted one keeps its case without its quotes, so `create schema
// template t1` stores the row and the records file Java's DDL writes (T1).
func templateNameOf(text string) string {
	return functions.NormalizeIdentifier(text)
}

func (c *EmbeddedConnection) execCreateDatabase(ctx context.Context, s *antlrgen.CreateDatabaseStatementContext) (int64, error) {
	dbPath := databasePathOf(s.Path().GetText())
	if err := validateDatabasePath(dbPath); err != nil {
		return 0, err
	}
	if err := c.checkDDLDatabaseScope("CREATE DATABASE", dbPath); err != nil {
		return 0, err
	}
	action := c.sess.Factory.CreateDatabase(dbPath, *api.NoOptions())
	return 0, c.runDDL(ctx, action)
}

func (c *EmbeddedConnection) execDropDatabase(ctx context.Context, s *antlrgen.DropDatabaseStatementContext) (int64, error) {
	dbPath := databasePathOf(s.Path().GetText())
	if err := validateDatabasePath(dbPath); err != nil {
		return 0, err
	}
	if err := c.checkDDLDatabaseScope("DROP DATABASE", dbPath); err != nil {
		return 0, err
	}
	throwIfNotExist := s.IfExists() == nil
	action := c.sess.Factory.DropDatabase(dbPath, throwIfNotExist, *api.NoOptions())
	return 0, c.runDDL(ctx, action)
}

func (c *EmbeddedConnection) execCreateSchema(ctx context.Context, s *antlrgen.CreateSchemaStatementContext) (int64, error) {
	// Java normalizes the whole uid, a path or a bare name, then splits it
	// (visitUid, then SemanticAnalyzer.parseSchemaIdentifier): `create schema
	// /FRL/db/test` creates TEST in /FRL/DB, and a quoted path keeps both segments.
	schemaText := databasePathOf(s.SchemaId().GetText())
	dbPath, schemaName, err := parseSchemaIdentifier(schemaText, c.sess.DBPath)
	if err != nil {
		return 0, err
	}
	if err := c.checkDDLDatabaseScope("CREATE SCHEMA", dbPath); err != nil {
		return 0, err
	}
	templateID := templateNameOf(s.SchemaTemplateId().GetText())
	action := c.sess.Factory.CreateSchema(dbPath, schemaName, templateID, *api.NoOptions())
	return 0, c.runDDL(ctx, action)
}

func (c *EmbeddedConnection) execDropSchema(ctx context.Context, s *antlrgen.DropSchemaStatementContext) (int64, error) {
	// DROP SCHEMA deliberately does NOT honor IF EXISTS — this matches Java exactly.
	// Java's DdlVisitor.visitDropSchemaStatement (DdlVisitor.java:472) never reads
	// ctx.ifExists(): it builds getDropSchemaConstantAction(db, schema, Options.NONE),
	// so `DROP SCHEMA IF EXISTS <nonexistent>` errors (schema does not exist) just like
	// the bare form. Only DROP DATABASE (visitDropDatabaseStatement:466) and DROP SCHEMA
	// TEMPLATE (visitDropSchemaTemplateStatement:483) thread throwIfDoesNotExist from
	// ifExists(); DROP SCHEMA does not. Do NOT "fix" this to honor IF EXISTS — that would
	// DIVERGE from Java. Pinned by drop_schema_ifexists_conformance_probe_test.go.
	// Same normalization as execCreateSchema (DdlVisitor.visitDropSchemaStatement
	// reads visitUid(ctx.uid())): DROP SCHEMA /FRL/db/test drops TEST in /FRL/DB.
	//
	// Unlike CREATE SCHEMA, DROP SCHEMA takes a path: a bare uid names no
	// database, and Java refuses it whatever database the connection is on
	// (DdlVisitor.java:598-600, the raw uid text in single quotes). Resolving
	// it against the session's database dropped a schema Java keeps.
	rawUid := s.Uid().GetText()
	schemaText := databasePathOf(rawUid)
	if !strings.HasPrefix(schemaText, "/") {
		return 0, api.NewErrorf(api.ErrCodeUnknownDatabase,
			"invalid database identifier in '%s'", rawUid)
	}
	dbPath, schemaName, err := parseSchemaIdentifier(schemaText, c.sess.DBPath)
	if err != nil {
		return 0, err
	}
	if err := c.checkDDLDatabaseScope("DROP SCHEMA", dbPath); err != nil {
		return 0, err
	}
	action := c.sess.Factory.DropSchema(dbPath, schemaName, *api.NoOptions())
	if err := c.runDDL(ctx, action); err != nil {
		return 0, err
	}
	c.invalidateSchemaCache(dbPath, schemaName)
	return 0, nil
}

func (c *EmbeddedConnection) execDropSchemaTemplate(ctx context.Context, s *antlrgen.DropSchemaTemplateStatementContext) (int64, error) {
	if err := c.checkSchemaTemplateDDLAllowed("DROP SCHEMA TEMPLATE"); err != nil {
		return 0, err
	}
	templateID := templateNameOf(s.Uid().GetText())
	throwIfNotExist := s.IfExists() == nil
	action := c.sess.Factory.DropSchemaTemplate(templateID, throwIfNotExist, *api.NoOptions())
	return 0, c.runDDL(ctx, action)
}

func (c *EmbeddedConnection) execCreateSchemaTemplate(ctx context.Context, s *antlrgen.CreateSchemaTemplateStatementContext) (int64, error) {
	if err := c.checkSchemaTemplateDDLAllowed("CREATE SCHEMA TEMPLATE"); err != nil {
		return 0, err
	}
	tmpl, err := buildSchemaTemplate(s)
	if err != nil {
		return 0, err
	}
	action := c.sess.Factory.SaveSchemaTemplate(tmpl, *api.NoOptions())
	if err := c.runDDL(ctx, action); err != nil {
		return 0, err
	}
	// Template change may affect any schema using it — flush the whole cache.
	c.sess.ResetSchemaCache()
	c.schemaWitnesses = nil
	return 0, nil
}

// ensureCatalogInit bootstraps the catalog. Retries on transient failure
// (unlike sync.Once, a mutex+bool allows retry when the previous attempt failed).
func (c *EmbeddedConnection) ensureCatalogInit(ctx context.Context) error {
	c.sess.CatalogMu.Lock()
	defer c.sess.CatalogMu.Unlock()
	if c.sess.CatalogReady {
		return nil
	}
	// Unconfigured: this is the shared catalog's bootstrap, which Java runs at
	// engine start rather than in any connection's transaction. A read-only
	// connection bootstraps nothing: its transaction is cancelled.
	run := c.sess.DB.Run
	if c.readOnly {
		run = ReadOnlyRunner(c.sess.DB).Run
	}
	_, err := run(ctx, func(rctx *recordlayer.FDBRecordContext) (any, error) {
		txn := catalog.NewFDBTransaction(rctx)
		// Run commits; a commit in its body is refused (RecordContextNotActiveError).
		return nil, c.sess.Catalog.Initialize(txn)
	})
	if err != nil {
		return err
	}
	c.sess.CatalogReady = true
	return nil
}

// Ping implements driver.Pinger. Bootstraps the catalog on first call.
func (c *EmbeddedConnection) Ping(ctx context.Context) (err error) {
	defer c.recoverInto(&err)
	if c.closed.Load() {
		return driver.ErrBadConn
	}
	return c.ensureCatalogInit(ctx)
}

// runDDL bootstraps the catalog on first call, then executes action.
func (c *EmbeddedConnection) runDDL(ctx context.Context, action api.ConstantAction) error {
	if err := c.ensureCatalogInit(ctx); err != nil {
		return err
	}
	// One attempt, as the target's relational layer runs a statement in its one
	// transaction: a conflicting DDL surfaces 40001 and a maybe-committed one its
	// 1021, instead of being re-executed.
	_, err := c.sess.DB.RunWithMaxAttempts(ctx, 1, configured(c.Options(), func(rctx *recordlayer.FDBRecordContext) (any, error) {
		txn := catalog.NewFDBTransaction(rctx)
		// Run commits; a commit in its body is refused (RecordContextNotActiveError).
		return nil, action.Execute(txn)
	}))
	return err
}

// ApplyMetadataOperation runs op in one transaction against this connection's
// backing catalog and its metadata-operations factory, then commits: Java's
// yaml-tests Command.applyMetadataOperationEmbedded, which the `load schema
// template` and `set schema state` commands use to reach the catalog without
// SQL. The catalog is bootstrapped first, as any DDL on the connection is.
func (c *EmbeddedConnection) ApplyMetadataOperation(ctx context.Context, op func(factory api.MetadataOperationsFactory, txn api.Transaction) error) (err error) {
	defer c.recoverInto(&err)
	if c.readOnly {
		return errReadOnlyOperation("a metadata operation")
	}
	if err := c.ensureCatalogInit(ctx); err != nil {
		return err
	}
	_, err = c.sess.DB.RunWithMaxAttempts(ctx, 1, configured(c.Options(), func(rctx *recordlayer.FDBRecordContext) (any, error) {
		return nil, op(c.sess.Factory, catalog.NewFDBTransaction(rctx))
	}))
	return translateFDBError(err)
}

// checkDDLDatabaseScope rejects a DDL statement whose resolved database path
// lies outside the connection's own database, when the connection has
// RESTRICT_DDL_TO_SESSION_DATABASE set. With the option unset (the default) it
// is a no-op and behaviour is exactly Java's.
//
// This is the single chokepoint for the check, and it takes the ALREADY
// RESOLVED database path — the value the ConstantAction will act on — rather
// than the statement text. parseSchemaIdentifier is a lexical split on the last
// "/", so `CREATE SCHEMA /FRL/other/S` and `DROP SCHEMA /FRL/other/S` reach the catalog
// with a database the connection never opened; DROP/CREATE DATABASE take theirs
// straight off the parse tree. Checking the resolved path covers all four
// without any string matching on SQL.
//
// Java has no equivalent: SemanticAnalyzer.parseSchemaURI splits the identifier
// and returns it without ever comparing against the connection. The only
// reserved-path guard on the Java side is DropDatabaseConstantAction's exact
// "/__SYS" check; CreateDatabaseConstantAction has no such guard at all. Java
// assumes authorization happens above the SQL engine. This option is for
// deployments where the connection itself is the trust boundary, which is why
// it is opt-in rather than the default.
//
// Scope is containment, not equality: a connection on /tenant-a may operate on
// /tenant-a and anything nested under it, the same predicate SHOW DATABASES
// uses for its prefix. Comparison is at path-segment granularity, so /tenant-a
// gets no authority over /tenant-abc.
func (c *EmbeddedConnection) checkDDLDatabaseScope(operation, dbPath string) error {
	if !optBool(c.Options(), api.OptRestrictDDLToSessionDatabase, false) {
		return nil
	}
	// No separate check for an unscopable session path: databaseInPrefix
	// rejects "" and the bare root "/" outright, so a session that scopes
	// nothing confers authority over nothing — not, as a raw prefix test would
	// have it, authority over every database on the cluster.
	if databaseInPrefix(dbPath, c.sess.DBPath) {
		return nil
	}
	return api.NewCrossDatabaseDDLError(operation, c.sess.DBPath, dbPath)
}

// checkSchemaTemplateDDLAllowed refuses CREATE / DROP SCHEMA TEMPLATE outright
// on a connection with RESTRICT_DDL_TO_SESSION_DATABASE set. With the option
// unset (the default) it is a no-op and behaviour is exactly Java's.
//
// Refusal rather than scoping, because there is nothing to scope against. A
// schema template is cluster-global in the catalog wire format — the Templates
// record has no owning database — so checkDDLDatabaseScope has no database to
// compare and the template namespace is shared by every tenant. That sharing is
// what makes template DDL a cross-tenant operation even though it names no
// database:
//
//   - DROP SCHEMA TEMPLATE removes ALL versions of the template. A schema
//     resolves its stored template version when it is loaded, so dropping a
//     template another tenant's schema was created from leaves that schema
//     unloadable.
//   - CREATE SCHEMA TEMPLATE can re-mint a name at a version another tenant's
//     schemas already reference, changing the metadata those schemas resolve to.
//
// Neither is expressible as "inside or outside my database", so a restricted
// connection gets no template DDL at all. A deployment that needs per-tenant
// templates namespaces the template NAME and performs template DDL on an
// unrestricted administrative connection.
func (c *EmbeddedConnection) checkSchemaTemplateDDLAllowed(operation string) error {
	if !optBool(c.Options(), api.OptRestrictDDLToSessionDatabase, false) {
		return nil
	}
	return api.NewSchemaTemplateDDLRestrictedError(operation, c.sess.DBPath)
}

// parseSchemaIdentifier splits "/dbpath/schemaname" into its parts.
// If the identifier has no leading slash, the current dbPath is used.
// Mirrors Java's SemanticAnalyzer.parseSchemaIdentifier.
func parseSchemaIdentifier(id, currentDB string) (dbPath, schemaName string, err error) {
	if strings.HasPrefix(id, "/") {
		// SemanticAnalyzer.parseSchemaURI validates the whole identifier.
		if err := validateDatabasePath(id); err != nil {
			return "", "", err
		}
		idx := strings.LastIndex(id, "/")
		if idx == len(id)-1 {
			return "", "", api.NewErrorf(api.ErrCodeInvalidParameter,
				"schema identifier %q must not end with /", id)
		}
		if idx == 0 {
			return "", "", api.NewErrorf(api.ErrCodeInvalidParameter,
				"schema identifier %q must include both database and schema segments", id)
		}
		return id[:idx], id[idx+1:], nil
	}
	return currentDB, id, nil
}

// databaseURIPattern is SemanticAnalyzer.validateDatabaseUri's pattern
// (Java's \w is ASCII [A-Za-z0-9_]).
var databaseURIPattern = regexp.MustCompile(`^/[A-Za-z0-9_][-a-zA-Z0-9_/]*[A-Za-z0-9_]$`)

// validateDatabasePath is SemanticAnalyzer.validateDatabaseUri, which Java's
// DDL runs on every database path it parses (CREATE/DROP DATABASE, SHOW
// DATABASES WITH PREFIX, a schema identifier with a path). Whether the path
// names a database of a registered domain is decided later, where Java
// resolves it (keyspace.ToDatabasePath).
func validateDatabasePath(p string) error {
	if !databaseURIPattern.MatchString(p) {
		return api.NewErrorf(api.ErrCodeInvalidPath, "invalid database path '%s'", p)
	}
	return nil
}
