// Portions derived from FoundationDB Record Layer (OnSourceIndexGenerator.java,
// DdlVisitor.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	queryddl "fdb.dev/internal/relational/query/ddl"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// The ON-source index front end — the Go port of Java's
// OnSourceIndexGenerator (tag 4.12.11.0,
// fdb-relational-core/.../recordlayer/query/ddl/OnSourceIndexGenerator.java).
//
// `CREATE INDEX i ON t(k1 [ASC|DESC [NULLS FIRST|LAST]], …) INCLUDE (v1, …)`
// is NOT a second index-construction path: Java synthesizes the logical shape
// `SELECT k1…kn, v1…vm FROM t ORDER BY k1 [dir], …` (a projection of the key
// columns followed by the deduplicated INCLUDE columns over the source access,
// under a sort built from the key columns' order clauses,
// OnSourceIndexGenerator.java:172-229) and delegates to
// MaterializedViewIndexGenerator (:227-228). This file does exactly that: it
// builds the same Project-over-Sort-over-Scan plan the AS-SELECT twin would
// plan and hands it to the same generator (RFC-202 D2), so both DDL forms
// produce byte-identical index metadata for equivalent declarations.

// onSourceIndexedColumn is Java's OnSourceIndexGenerator.IndexedColumn: the
// normalized column identifier plus its ordering, defaults applied exactly as
// parseColSpec does (OnSourceIndexGenerator.java:280-301) — no order clause is
// ascending nulls-first; an order clause with no NULLS token defaults DESC to
// NULLS LAST and ASC to NULLS FIRST.
type onSourceIndexedColumn struct {
	name         string
	isDescending bool
	isNullsLast  bool
}

// parseOnSourceColSpec ports IndexedColumn.parseColSpec
// (OnSourceIndexGenerator.java:280-301). The grammar also admits a bare
// `NULLS FIRST|LAST` with no ASC/DESC (orderClause alternative 2); Java's
// orderContext.DESC() is null there, so it reads as ascending with the
// explicit NULLS choice.
func parseOnSourceColSpec(spec antlrgen.IIndexColumnSpecContext) (onSourceIndexedColumn, error) {
	sc, ok := spec.(*antlrgen.IndexColumnSpecContext)
	if !ok {
		return onSourceIndexedColumn{}, api.NewErrorf(api.ErrCodeInternalError,
			"unexpected index column spec node %T", spec)
	}
	col := onSourceIndexedColumn{
		name: functions.NormalizeIdentifier(sc.GetColumnName().GetText()),
	}
	oc := sc.OrderClause()
	if oc == nil {
		return col, nil
	}
	col.isDescending = oc.DESC() != nil
	if oc.NULLS() == nil {
		col.isNullsLast = col.isDescending
	} else {
		col.isNullsLast = oc.LAST() != nil
	}
	return col, nil
}

// parseOnSourceIndexDefinition handles
// `CREATE [UNIQUE] INDEX name ON table(columns…) [INCLUDE (columns…)] [OPTIONS(…)]`.
//
// Mirrors DdlVisitor.visitIndexOnSourceDefinition (DdlVisitor.java:223-257):
// build the metadata registered so far, parse key and INCLUDE columns, and
// run the OnSourceIndexGenerator port below.
func parseOnSourceIndexDefinition(def *antlrgen.IndexOnSourceDefinitionContext, b *metadata.Builder) error {
	decl, err := parseOnSourceIndexDecl(def)
	if err != nil {
		return err
	}

	// Plan against the metadata built so far — Java's metadataBuilder.build()
	// + replaceSchemaTemplate (DdlVisitor.java:223-224), identical to the
	// AS-SELECT front end.
	tmpl, err := b.Build()
	if err != nil {
		return err
	}
	md := tmpl.Underlying()
	if md == nil {
		return api.NewErrorf(api.ErrCodeInternalError,
			"index %q: schema template built without metadata", decl.indexName)
	}
	rt := lookupOnSourceRecordType(def, md, decl.tableName)
	if rt == nil || rt.Descriptor == nil {
		if view := findView(md, decl.tableName); view != nil {
			return onViewIndexDefinition(def, decl.indexName, decl.unique, decl.useLegacyExtremum, decl.keyCols, decl.valueCols, view, md, b)
		}
		return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"index %q references unknown table %q", decl.indexName, decl.tableName)
	}
	rowFields, rowQOV, err := buildOnSourceRowLayout(decl.indexName, decl.tableName, rt, md)
	if err != nil {
		return err
	}
	op, err := buildOnSourceProjectionAndSort(decl, rowFields, rowQOV)
	if err != nil {
		return err
	}
	gi, err := queryddl.Generate(op, md, queryddl.Options{UseLegacyExtremumEver: decl.useLegacyExtremum})
	if err != nil {
		return fmt.Errorf("index %q: %w", decl.indexName, err)
	}
	b.AddGeneratedIndex(gi.TableName, decl.indexName, gi.Root, gi.IndexType, decl.unique, gi.Options, gi.Predicate)
	return nil
}

type onSourceIndexDecl struct {
	indexName         string
	tableName         string
	unique            bool
	useLegacyExtremum bool
	keyCols           []onSourceIndexedColumn
	valueCols         []string
}

func parseOnSourceIndexDecl(def *antlrgen.IndexOnSourceDefinitionContext) (onSourceIndexDecl, error) {
	indexName := functions.NormalizeIdentifier(def.GetIndexName().GetText())
	tableName := functions.NormalizeIdentifier(def.GetSource().GetText())
	unique := def.UNIQUE() != nil
	// OPTIONS(LEGACY_EXTREMUM_EVER) — Java reads it as a presence flag
	// (DdlVisitor.java:233-234). It can only matter to an aggregate arm, which
	// the ON-source shape never reaches, but the flag is threaded exactly as
	// Java threads it.
	useLegacyExtremum := false
	if io, ok := def.IndexOptions().(*antlrgen.IndexOptionsContext); ok {
		for _, opt := range io.AllIndexOption() {
			if oc, ok := opt.(*antlrgen.IndexOptionContext); ok && oc.LEGACY_EXTREMUM_EVER() != nil {
				useLegacyExtremum = true
			}
		}
	}

	var keyCols []onSourceIndexedColumn
	if cl := def.IndexColumnList(); cl != nil {
		for _, spec := range cl.AllIndexColumnSpec() {
			col, err := parseOnSourceColSpec(spec)
			if err != nil {
				return onSourceIndexDecl{}, err
			}
			keyCols = append(keyCols, col)
		}
	}
	if len(keyCols) == 0 {
		return onSourceIndexDecl{}, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"index %q has no columns", indexName)
	}
	// INCLUDE columns duplicating a key column are filtered out before the
	// projection is formed (OnSourceIndexGenerator.java:173-176) — without the
	// filter `ON t(a) INCLUDE(a)` would build a duplicated column and a
	// shifted covering split point (RFC-202 D12).
	keySet := make(map[string]bool, len(keyCols))
	for _, k := range keyCols {
		keySet[k.name] = true
	}
	var valueCols []string
	if inc, ok := def.IncludeClause().(*antlrgen.IncludeClauseContext); ok {
		if ul := inc.UidList(); ul != nil {
			for _, uid := range ul.AllUid() {
				name := functions.NormalizeIdentifier(uid.GetText())
				if !keySet[name] {
					valueCols = append(valueCols, name)
				}
			}
		}
	}
	return onSourceIndexDecl{
		indexName:         indexName,
		tableName:         tableName,
		unique:            unique,
		useLegacyExtremum: useLegacyExtremum,
		keyCols:           keyCols,
		valueCols:         valueCols,
	}, nil
}

func lookupOnSourceRecordType(def *antlrgen.IndexOnSourceDefinitionContext, md *recordlayer.RecordMetaData, tableName string) *recordlayer.RecordType {
	// GetRecordType, not a raw map index. The map is keyed by the STORED
	// protobuf name; tableName is the SQL identifier off the parse tree, and for
	// a quoted name carrying '$', '.' or "__" the two differ. A raw lookup
	// therefore reported `CREATE INDEX ... ON "MY$TABLE"` as referencing an
	// unknown table -- an escaped table could not be given a secondary index at
	// all. GetRecordType applies the escaping on a miss, which is the one place
	// that translation lives.
	//
	// ONLY FOR A SINGLE SEGMENT, decided on the PARSE TREE and not by looking
	// for a dot in the text. tableName comes from GetText(), which concatenates
	// a multi-segment FullId into `S.T` -- indistinguishable from a table
	// declared as the quoted identifier `"S.T"`, whose storage name is S__2T.
	// Escaping the flattened form would then resolve a TEMPLATE-QUALIFIED
	// reference onto that unrelated table and attach the index, and any UNIQUE
	// constraint with it, to the wrong record type. A qualified source keeps the
	// raw lookup, which misses and reports the table as unknown -- the behaviour
	// it has always had.
	if fid, ok := def.GetSource().(*antlrgen.FullIdContext); ok && len(fid.AllUid()) > 1 {
		return md.RecordTypes()[tableName]
	}
	return md.GetRecordType(tableName)
}

func buildOnSourceRowLayout(
	indexName, tableName string,
	rt *recordlayer.RecordType,
	md *recordlayer.RecordMetaData,
) ([]values.Field, values.QuantifiedObjectValue, error) {
	fields := rt.Descriptor.Fields()
	rowFields := make([]values.Field, 0, fields.Len()+1)
	for i := 0; i < fields.Len(); i++ {
		field := fields.Get(i)
		rowFields = append(rowFields, values.Field{
			Name:      values.FieldNameForProtoField(field),
			Ordinal:   i,
			FieldType: query.TargetTypeForFD(field),
		})
	}
	if md.IsStoreRecordVersions() && fields.ByName(protoreflect.Name(values.PseudoFieldRowVersion)) == nil {
		rowFields = append(rowFields, values.Field{
			Name:      values.PseudoFieldRowVersion,
			Ordinal:   len(rowFields),
			FieldType: values.NullableVersion,
		})
	}
	rowQOV, err := values.NewQuantifiedObjectValue(
		values.NamedCorrelationIdentifier(tableName),
		&values.RecordType{RecordName: values.RecordNameForDescriptor(rt.Descriptor), Fields: rowFields},
	)
	if err != nil {
		return nil, nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"index %q cannot type table %q exactly: %v", indexName, tableName, err)
	}
	return rowFields, rowQOV, nil
}

func buildOnSourceProjectionAndSort(
	decl onSourceIndexDecl,
	rowFields []values.Field,
	rowQOV values.QuantifiedObjectValue,
) (*logical.LogicalProject, error) {
	// One resolved Column per identifier, reused by projection and sort —
	// Java's originalOutputMap yields ONE Column instance per name
	// (OnSourceIndexGenerator.java:183-194), and the generator's ordering
	// functions are identity-keyed (RFC-202 D12), so instance reuse is
	// load-bearing, not an optimisation.
	resolvedByName := make(map[string]values.FieldValue)

	// Projection = key columns ++ deduplicated INCLUDE columns, in order
	// (OnSourceIndexGenerator.java:196-204); ORDER BY = the key columns with
	// their parsed directions (:206-211).
	names := make([]string, 0, len(decl.keyCols)+len(decl.valueCols))
	vals := make([]values.Value, 0, len(decl.keyCols)+len(decl.valueCols))
	sortKeys := make([]logical.SortKey, 0, len(decl.keyCols))
	for _, k := range decl.keyCols {
		fv, rerr := resolveOnSourceColumn(decl.indexName, rowFields, rowQOV, resolvedByName, k.name)
		if rerr != nil {
			return nil, fmt.Errorf("index %q: %w", decl.indexName, rerr)
		}
		names = append(names, unicode15.ToUpperString(k.name))
		vals = append(vals, fv)
		dir := logical.SortAsc
		if k.isDescending {
			dir = logical.SortDesc
		}
		sortKeys = append(sortKeys, logical.SortKey{
			Expr:       unicode15.ToUpperString(k.name),
			Dir:        dir,
			NullsFirst: !k.isNullsLast,
			Value:      fv,
		})
	}
	for _, v := range decl.valueCols {
		fv, rerr := resolveOnSourceColumn(decl.indexName, rowFields, rowQOV, resolvedByName, v)
		if rerr != nil {
			return nil, fmt.Errorf("index %q: %w", decl.indexName, rerr)
		}
		names = append(names, unicode15.ToUpperString(v))
		vals = append(vals, fv)
	}

	// The same Project-over-Sort-over-Scan layering the AS-SELECT front end
	// plans (and index_ddl_order_by_shape_test.go pins) — Java's
	// LogicalOperator.generateSort over the reconstructed select
	// (OnSourceIndexGenerator.java:214-227).
	return &logical.LogicalProject{
		Input:           logical.NewSort(logical.NewScan(decl.tableName, ""), sortKeys),
		Projections:     names,
		Aliases:         make([]string, len(names)),
		ProjectedValues: vals,
	}, nil
}

func resolveOnSourceColumn(
	indexName string,
	rowFields []values.Field,
	rowQOV values.QuantifiedObjectValue,
	resolvedByName map[string]values.FieldValue,
	name string,
) (values.FieldValue, error) {
	if fv, ok := resolvedByName[name]; ok {
		return fv, nil
	}
	// The identifier is a SQL name, so it is looked up among the layout's
	// names -- the descriptor names DECODED (FieldNameForProtoField), as
	// Java's semantic analyzer resolves the column: "c$1" is the stored
	// field c__1. The layout appends the __ROW_VERSION pseudo-field one past
	// the descriptor's fields when the template stores row versions and no
	// REAL column shadows it (real-column-wins; Java:
	// RecordMetaData.getPlannerType → Type.Record.addPseudoFields,
	// RecordMetaData.java:732-739). Two stored names that decode alike are
	// ambiguous and resolve to neither.
	ordinal := -1
	for i := range rowFields {
		if rowFields[i].Name != name {
			continue
		}
		if ordinal >= 0 {
			ordinal = -1
			break
		}
		ordinal = i
	}
	if ordinal < 0 {
		// Java: Assert.notNullUnchecked(column, ErrorCode.UNDEFINED_COLUMN,
		// "could not find " + identifier) — OnSourceIndexGenerator.java:203,209.
		return nil, api.NewErrorf(api.ErrCodeUndefinedColumn, "could not find %s", name)
	}
	resolved, resolveErr := values.ResolveFieldOrdinals(rowQOV, []int{ordinal})
	if resolveErr != nil {
		return nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"index %q cannot resolve column %q: %v", indexName, name, resolveErr)
	}
	fv, ok := values.AsFieldValue(resolved)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeInternalError,
			"index %q resolved column %q to %T", indexName, name, resolved)
	}
	resolvedByName[name] = fv
	return fv, nil
}

func findView(md *recordlayer.RecordMetaData, name string) *metadatapb.PView {
	for _, v := range md.Views() {
		if unicode15.EqualFold(v.GetName(), name) {
			return v
		}
	}
	return nil
}

// onViewIndexDefinition is OnSourceIndexGenerator over a view source: the
// view's own select with its projection replaced by the key and INCLUDE
// columns, sorted by the keys, planned and generated as the AS-SELECT form is.
// Java pushes the columns down through the view's top select; a view whose
// select cannot be re-projected that way (a star, a set operation) is read
// as `SELECT cols FROM view ORDER BY keys` instead.
func onViewIndexDefinition(def *antlrgen.IndexOnSourceDefinitionContext, indexName string, unique, legacyExtremum bool,
	keyCols []onSourceIndexedColumn, valueCols []string, view *metadatapb.PView, md *recordlayer.RecordMetaData, b *metadata.Builder,
) error {
	specs := def.IndexColumnList().AllIndexColumnSpec()
	items := make([]string, 0, len(specs)+len(valueCols))
	names := make([]string, 0, cap(items))
	order := make([]string, 0, len(specs))
	for _, spec := range specs {
		sc := spec.(*antlrgen.IndexColumnSpecContext)
		items = append(items, ctxText(sc.GetColumnName()))
		names = append(names, functions.NormalizeIdentifier(sc.GetColumnName().GetText()))
		order = append(order, ctxText(sc))
	}
	if inc, ok := def.IncludeClause().(*antlrgen.IncludeClauseContext); ok && inc.UidList() != nil {
		keySet := map[string]bool{}
		for _, k := range keyCols {
			keySet[k.name] = true
		}
		for _, uid := range inc.UidList().AllUid() {
			if name := functions.NormalizeIdentifier(uid.GetText()); !keySet[name] {
				items = append(items, ctxText(uid))
				names = append(names, name)
			}
		}
	}
	sql, ok := reprojectView(view.GetDefinition(), names)
	if !ok {
		sql = "SELECT " + strings.Join(items, ", ") + " FROM " + ctxText(def.GetSource())
	}
	sql += " ORDER BY " + strings.Join(order, ", ")
	q, err := parser.ParseView(sql)
	if err != nil {
		return err
	}
	visitor := NewPlanVisitorWithTemplate(md, b.Name())
	op, err := visitor.VisitQuery(q)
	if err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	if err := runFromResolutionPostPasses(op, visitor.templateName, md, md); err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	gi, err := queryddl.Generate(op, md, queryddl.Options{UseLegacyExtremumEver: legacyExtremum})
	if err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	b.AddGeneratedIndex(gi.TableName, indexName, gi.Root, gi.IndexType, unique, gi.Options, gi.Predicate)
	return nil
}

func ctxText(t antlr.ParserRuleContext) string {
	return t.GetStart().GetInputStream().GetText(t.GetStart().GetStart(), t.GetStop().GetStop())
}

// reprojectView rewrites a view's `SELECT items rest` to select, in order, the
// items whose output names are names.
func reprojectView(definition string, names []string) (string, bool) {
	q, err := parser.ParseView(definition)
	if err != nil || q.Ctes() != nil {
		return "", false
	}
	term, ok := q.QueryExpressionBody().(*antlrgen.QueryTermDefaultContext)
	if !ok {
		return "", false
	}
	st, ok := term.QueryTerm().(*antlrgen.SimpleTableContext)
	if !ok || st.DISTINCT() != nil || st.OrderByClause() != nil || st.LimitClause() != nil {
		return "", false
	}
	byName := map[string]string{}
	for _, el := range st.SelectElements().AllSelectElement() {
		e, ok := el.(*antlrgen.SelectExpressionElementContext)
		if !ok {
			return "", false
		}
		name := selectOutputAlias(e)
		if name == "" {
			if p, ok := e.Expression().(*antlrgen.PredicatedExpressionContext); ok && p.Predicate() == nil {
				if a, ok := p.ExpressionAtom().(*antlrgen.FullColumnNameExpressionAtomContext); ok {
					uids := a.FullColumnName().FullId().AllUid()
					name = functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
				}
			}
		}
		if name != "" {
			byName[name] = ctxText(e)
		}
	}
	items := make([]string, len(names))
	for i, n := range names {
		if items[i], ok = byName[n]; !ok {
			return "", false
		}
	}
	stop := st.GetStop().GetStop()
	start := st.SelectElements().GetStop().GetStop() + 1
	rest := st.GetStart().GetInputStream().GetText(start, stop)
	return "SELECT " + strings.Join(items, ", ") + rest, true
}
