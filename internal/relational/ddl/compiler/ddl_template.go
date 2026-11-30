// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// SemanticAnalyzer.java, RecordLayerTable.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package compiler

import (
	"errors"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/metadata"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"github.com/antlr4-go/antlr/v4"
)

// TemplateNameOf is a schema template's name as Java reads it: the uid
// normalized as an identifier, at every statement that names a template
// (DdlVisitor.visitUid at :495 CREATE SCHEMA TEMPLATE, :573 CREATE SCHEMA …
// WITH TEMPLATE, :607 DROP SCHEMA TEMPLATE). An unquoted name folds to upper
// case and a quoted one keeps its case without its quotes, so `create schema
// template t1` stores the row and the records file Java's DDL writes (T1).
func TemplateNameOf(text string) string {
	return functions.NormalizeIdentifier(text)
}

// BuildSchemaTemplate is Go's one DDL front end, Java's
// DdlVisitor.visitCreateSchemaTemplateStatement (:493-566): it builds the
// schema template a CREATE SCHEMA TEMPLATE statement declares, and nothing
// else. The execution path (execCreateSchemaTemplate) saves what it returns;
// the tooling path (buildSchemaTemplateFromDDL, the planner harness and the
// conformance oracle) returns it, so both build the same metadata by
// construction (RFC-257 WS-J section 3.4; they were two copies that had
// already diverged once, over WITH OPTIONS). h supplies the query planner the
// view, function and index bodies are compiled against.
func BuildSchemaTemplate(s *antlrgen.CreateSchemaTemplateStatementContext, h Hooks) (*metadata.RecordLayerSchemaTemplate, error) {
	// Java's AstNormalizer walks the whole statement before DdlVisitor builds
	// any of it, so its faults win over every clause of the template.
	if err := rejectNormalizerFaults(s); err != nil {
		return nil, err
	}
	templateID := TemplateNameOf(s.SchemaTemplateId().GetText())
	b := metadata.NewSchemaTemplateBuilder().SetName(templateID)

	// WITH OPTIONS(...) — ENABLE_LONG_ROWS / INTERMINGLE_TABLES / STORE_ROW_VERSIONS.
	// Mirrors Java's DdlVisitor.visitCreateSchemaTemplateStatement: applied before
	// the table/index passes below, since intermingleTbls changes how AddTable's
	// primary keys are compiled at Build() time (buildPrimaryKeyExpression prepends
	// RecordTypeKey() unless intermingled), and store_row_versions decides whether
	// the __ROW_VERSION pseudo-column exists for index planning.
	if oc := s.OptionsClause(); oc != nil {
		if err := applySchemaTemplateOptions(oc, b); err != nil {
			return nil, err
		}
	}

	registerEnumDefinitions(s.AllTemplateClause(), b)
	if err := registerStructDefinitions(s.AllTemplateClause(), b); err != nil {
		return nil, err
	}

	// First pass: register tables (indexes reference them by name).
	if err := registerTemplateTables(s, b); err != nil {
		return nil, err
	}

	// Stored queries, with their DECLAREd functions rewritten to standalone
	// temporary functions (DdlVisitor.rewriteDeclaredFunctionToStandalone).
	registerStoredQueries(s, b)

	// SQL functions, then views, in clause order, each compiled against the
	// template so far (DdlVisitor.java:551-558).
	for _, clause := range s.AllTemplateClause() {
		if fd := clause.SqlInvokedFunction(); fd != nil {
			if err := registerFunction(fd, b, h); err != nil {
				return nil, err
			}
		}
	}

	// Views, in clause order, each compiled against the template so far.
	for _, clause := range s.AllTemplateClause() {
		if vd := clause.ViewDefinition(); vd != nil {
			if err := registerView(vd, b, h); err != nil {
				return nil, err
			}
		}
	}

	// Second pass: register indexes.
	if err := registerTemplateIndexes(s, b, h); err != nil {
		return nil, err
	}
	// Java generates every index first and then moves each index's table to the
	// end, in clause order (DdlVisitor.java:559-564), which decides the record
	// type keys, union field numbers and index versions the template stores.
	b.MoveIndexedTablesToEnd()

	return b.Build()
}

// applySchemaTemplateOptions applies the WITH OPTIONS clause to the builder.
func applySchemaTemplateOptions(oc antlrgen.IOptionsClauseContext, b *metadata.Builder) error {
	for _, opt := range oc.AllOption() {
		switch {
		case opt.ENABLE_LONG_ROWS() != nil:
			b.SetEnableLongRows(opt.BooleanLiteral().TRUE() != nil)
		case opt.INTERMINGLE_TABLES() != nil:
			b.SetIntermingleTables(opt.BooleanLiteral().TRUE() != nil)
		case opt.STORE_ROW_VERSIONS() != nil:
			b.SetStoreRowVersions(opt.BooleanLiteral().TRUE() != nil)
		default:
			// Unreachable through the grammar (option's three alternatives are
			// exhaustive) — defensive default matching Java's
			// Assert.failUnchecked(ErrorCode.SYNTAX_ERROR, ...).
			return api.NewErrorf(api.ErrCodeSyntaxError,
				"unknown option in schema template creation: %s", opt.GetText())
		}
	}
	return nil
}

// registerTemplateTables registers the template's tables (indexes reference
// them by name).
func registerTemplateTables(s *antlrgen.CreateSchemaTemplateStatementContext, b *metadata.Builder) error {
	for _, clause := range s.AllTemplateClause() {
		td := clause.TableDefinition()
		if td == nil {
			continue
		}
		tableName := functions.NormalizeIdentifier(td.Uid().GetText())
		cols, pkCols, err := parseTableDefinition(td, b)
		if err != nil {
			// Propagate a specific *api.Error (e.g. 42701 duplicate column, 42703 PK over an
			// unknown column) as its OWN SQLSTATE instead of masking it under 42F59
			// (ErrCodeInvalidSchemaTemplate) — 42F59 means "invalid schema template", the
			// wrong code for a duplicate column. Java's DdlVisitor does not wrap in-template
			// errors either; ExceptionUtil maps each exception to its specific ErrorCode. A
			// non-structured parse error still wraps (it carries no SQLSTATE to surface).
			var apiErr *api.Error
			if errors.As(err, &apiErr) {
				return err
			}
			return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"table %q: %v", tableName, err)
		}
		b.AddTablePrimaryKeyPaths(tableName, cols, pkCols)
	}
	return nil
}

// registerStoredQueries registers the stored queries of the template.
func registerStoredQueries(s *antlrgen.CreateSchemaTemplateStatementContext, b *metadata.Builder) {
	for _, clause := range s.AllTemplateClause() {
		sq := clause.StoredQueryDefinition()
		if sq == nil {
			continue
		}
		var temps []string
		if db := sq.DeclareBlock(); db != nil {
			for _, df := range db.AllDeclaredFunction() {
				temps = append(temps, "CREATE TEMPORARY FUNCTION "+functions.CtxText(df.GetFunctionName())+
					functions.CtxText(df.SqlParameterDeclarationList())+" ON COMMIT DROP FUNCTION AS "+functions.CtxText(df.GetFunctionBody()))
			}
		}
		b.AddStoredQuery(functions.NormalizeIdentifier(sq.GetQueryName().GetText()), functions.CtxText(sq.GetStoredQuery()), temps)
	}
}

// registerTemplateIndexes registers the template's indexes.
func registerTemplateIndexes(s *antlrgen.CreateSchemaTemplateStatementContext, b *metadata.Builder, h Hooks) error {
	for _, clause := range s.AllTemplateClause() {
		idxDef := clause.IndexDefinition()
		if idxDef == nil {
			continue
		}
		if err := parseIndexDefinition(idxDef, b, h); err != nil {
			// Propagate a specific *api.Error (e.g. 0A000 for an unsupported INCLUDE /
			// covering index) as its OWN SQLSTATE instead of masking it under 42F59. Java
			// does not wrap in-template index errors either. A non-structured error wraps.
			var apiErr *api.Error
			if errors.As(err, &apiErr) {
				return err
			}
			return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate, "index: %v", err)
		}
	}
	return nil
}

// registerView is Java's DdlVisitor.getViewMetadata: the query text as
// written, no prepared parameters, compiled against the template so far.
func registerView(vd antlrgen.IViewDefinitionContext, b *metadata.Builder, h Hooks) error {
	name := functions.FullIdToName(vd.GetViewName())
	q := vd.GetViewQuery()
	if containsPreparedParameter(q) {
		return api.NewError(api.ErrCodeSyntaxError, "found prepared parameter(s) in SQL statement")
	}
	definition := q.GetStart().GetInputStream().GetText(q.GetStart().GetStart(), q.GetStop().GetStop())
	tmpl, err := b.Build()
	if err != nil {
		return err
	}
	if md := tmpl.Underlying(); md != nil {
		parsed, err := h.ParseQuery(definition, md)
		if err != nil {
			return err
		}
		// A sliding-window QUALIFY is kept by the vector index over the view
		// (its RowNumberWindowPredicate), not evaluated; the rest compiles.
		if _, rest, ok := slidingWindowQualify(parsed, definition); ok {
			if parsed, err = h.ParseQuery(rest, md); err != nil {
				return err
			}
		}
		if _, _, err := h.PlanQuery(parsed, md, b.Name()); err != nil {
			return err
		}
	}
	return b.AddView(name, definition)
}

// registerFunction is Java's DdlVisitor.getInvokedRoutineMetadata: a
// table-valued function is stored as a RawSqlFunction, `CREATE ` plus the text
// as written, after its body compiles against the template so far; a macro
// (a RETURN or AS expression body) as its serialized body Value.
func registerFunction(fd antlrgen.ISqlInvokedFunctionContext, b *metadata.Builder, h Hooks) error {
	if containsPreparedParameter(fd) {
		return api.NewError(api.ErrCodeSyntaxError, "found prepared parameter(s) in SQL statement")
	}
	if err := CheckRoutineCharacteristics(fd.FunctionSpecification()); err != nil {
		return err
	}
	tmpl, err := b.Build()
	if err != nil {
		return err
	}
	md := tmpl.Underlying()
	if body, isMacro := fd.RoutineBody().(*antlrgen.UserDefinedMacroFunctionStatementBodyContext); isMacro {
		macro, err := h.BuildMacroFunction(fd.FunctionSpecification(), body, md, b.AuxiliaryStructDescriptor)
		if err != nil {
			return err
		}
		stored, err := macro.ToProto()
		if err != nil {
			return api.WrapErrorf(err, api.ErrCodeUnsupportedOperation, "function %s", macro.Name)
		}
		return b.AddFunction(macro.Name, stored)
	}
	if fd.FunctionSpecification().ReturnsClause() != nil {
		return api.NewError(api.ErrCodeUnsupportedOperation, "unsupported explicit return type for SQL table function")
	}
	name, err := h.CompileSQLFunction(fd.FunctionSpecification(), fd.RoutineBody(), md, b.Name())
	if err != nil {
		return err
	}
	definition := "CREATE " + functions.CtxText(fd)
	return b.AddFunction(name, &metadatapb.PUserDefinedFunction{SpecificFunction: &metadatapb.PUserDefinedFunction_SqlFunction{
		SqlFunction: &metadatapb.PRawSqlFunction{Name: &name, Definition: &definition},
	}})
}

// CheckRoutineCharacteristics is visitSqlInvokedFunction's validations.
func CheckRoutineCharacteristics(spec antlrgen.IFunctionSpecificationContext) error {
	props := spec.RoutineCharacteristics()
	if nc := props.NullCallClause(); nc != nil && nc.RETURNS() != nil {
		return api.NewError(api.ErrCodeUnsupportedOperation, "only CALLED ON NULL INPUT clause is supported")
	}
	if ps := props.ParameterStyle(); ps != nil && ps.SQL() == nil {
		return api.NewError(api.ErrCodeUnsupportedOperation, "only sql-style parameters are supported")
	}
	if lc := props.LanguageClause(); lc != nil && lc.LanguageName().JAVA() != nil {
		return api.NewError(api.ErrCodeUnsupportedOperation, "only sql-language functions are supported")
	}
	return nil
}

func containsPreparedParameter(n antlr.Tree) bool {
	if _, ok := n.(*antlrgen.PreparedStatementParameterContext); ok {
		return true
	}
	for i := 0; i < n.GetChildCount(); i++ {
		if containsPreparedParameter(n.GetChild(i)) {
			return true
		}
	}
	return false
}

// registerEnumDefinitions is the enum pass: CREATE TYPE AS ENUM registers an
// auxiliary type as Java's DdlVisitor.visitEnumDefinition does (:480-490):
// the name an identifier, the values the string literals as written
// (normalizeStringLiteral), numbered 0..n-1 in declaration order, the type
// not nullable (a column's nullability is the column's). Java registers it
// inside the clause loop that partitions the other clauses (:519-521), so
// before any struct or table is visited: it runs first here too, which is what
// makes a later struct or table of the same name the one refused. The builder
// emits the enum only where a table's closure reaches it
// (fileEmitter.enums).
func registerEnumDefinitions(clauses []antlrgen.ITemplateClauseContext, b *metadata.Builder) {
	for _, clause := range clauses {
		ed := clause.EnumDefinition()
		if ed == nil {
			continue
		}
		literals := ed.AllSTRING_LITERAL()
		enumValues := make([]api.EnumValue, len(literals))
		for i, l := range literals {
			enumValues[i] = api.NewEnumValue(functions.StripStringLiteralQuotes(l.GetText()), i)
		}
		b.AddAuxiliaryType(api.NewEnumType(functions.NormalizeIdentifier(ed.Uid().GetText()), enumValues, false))
	}
}

// registerStructDefinitions is the struct pass: CREATE TYPE AS STRUCT
// registers an auxiliary type (Java's DdlVisitor.visitStructDefinition
// builds a table-without-primary-key through the SAME column parser and
// keeps only its StructType, registered via addAuxiliaryType). A struct
// field may reference a type declared LATER — the unresolved placeholder is
// fixed up at Build() by the ported resolveTypes pass. Struct clauses run
// before the table pass so AddAuxiliaryType's collision check sees other
// structs; table-vs-type collisions are caught regardless of order
// (verifyNameIsNotUsed scans both sides). Shared by the production DDL
// executor and BuildSchemaTemplateFromDDL — one pipeline.
func registerStructDefinitions(clauses []antlrgen.ITemplateClauseContext, b *metadata.Builder) error {
	for _, clause := range clauses {
		sd := clause.StructDefinition()
		if sd == nil {
			continue
		}
		structName := functions.NormalizeIdentifier(sd.Uid().GetText())
		cols, err := parseColumnDefinitions(sd.AllColumnDefinition(), b)
		if err != nil {
			var apiErr *api.Error
			if errors.As(err, &apiErr) {
				return err
			}
			return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"struct type %q: %v", structName, err)
		}
		fields := make([]api.StructField, len(cols))
		for i, c := range cols {
			fields[i] = api.NewStructField(c.Name(), c.DataType(), i)
		}
		b.AddAuxiliaryType(api.NewStructType(structName, fields, true))
	}
	return nil
}
