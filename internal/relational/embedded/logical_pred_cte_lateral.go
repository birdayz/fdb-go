// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"slices"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// cteRegistryFromScopes lifts the enclosing WITH bindings out of the semantic
// scope into the CTE registry the exact logical derivation needs. A body
// reading one of those names builds to a bare LogicalScan whose "table" has
// no catalog descriptor, so without this the derivation reports `scan table
// "C" has no record descriptor` and the whole derived source declines.
func cteRegistryFromScopes(scopes ...map[string]semantic.ScopeSource) *logical.CTERegistry {
	registry := logical.CTERegistry{}
	for _, cteScopes := range scopes {
		for _, source := range cteScopes {
			if source.CTE != nil {
				registry = registry.With(source.CTE)
			}
		}
	}
	return &registry
}

// buildCTEColumnSource derives the ScopeSource a CTE body publishes to the
// enclosing query: the row the body really emits, name for name, ordinal for
// ordinal. Ordinary, joined and computed bodies are built and publish their
// exact result row separately from their semantic names, so the two spellings of one
// body resolve identically. A repeated output name is published as stated:
// the semantic scope counts every same-named column of one source as a
// separate candidate, so a reader that names it reports 42702 in every read
// path (measured across SELECT, WHERE, ON, ORDER BY, GROUP BY, HAVING, EXISTS
// and a scalar subquery, byte-identical to the derived-table form). Declining
// the registration instead never made the reader loud: the CTE fell to the
// ON-only class and a reference to the repeated name bound whichever
// duplicate that class happened to find first.
func buildCTEColumnSource(
	md *recordlayer.RecordMetaData,
	templateName string,
	cteName string,
	cteQuery antlrgen.IQueryContext,
	priorCTEs map[string]semantic.ScopeSource,
) (semantic.ScopeSource, bool, error) {
	if md == nil || cteName == "" || cteQuery == nil {
		return semantic.ScopeSource{}, false, nil
	}
	priorCTEs, err := withScopedNestedCTEs(md, templateName, cteQuery, priorCTEs)
	if err != nil {
		return semantic.ScopeSource{}, false, err
	}
	// The CTE body is either a simple QueryTermDefault (non-recursive) or a
	// SetQuery / UNION ALL (recursive). For recursive CTEs, derive the column
	// schema from the seed (left) branch of the UNION.
	body, ok := cteSeedQueryTerm(cteQuery)
	if !ok {
		return semantic.ScopeSource{}, false, nil
	}
	innerSQ, err := extractFromQueryTerm(body)
	if err != nil || innerSQ == nil {
		return semantic.ScopeSource{}, false, nil
	}
	// Join and UNNEST bodies publish their final projected row. Star expansion
	// has already separated SQL attributes from internal seed slots, so the
	// exact body schema also preserves ambiguous duplicate output labels.
	if innerSQ.derivedQuery != nil ||
		len(innerSQ.joins) > 0 ||
		innerSQ.tableName == "" {
		return exactRowCTESource(md, templateName, cteName, innerSQ, priorCTEs)
	}
	if len(innerSQ.aggCols) > 0 || innerSQ.countStar {
		return aggregateCTESource(md, templateName, cteName, innerSQ, priorCTEs)
	}
	// A simple SELECT owns a new output row too: repeated references,
	// renames, and stars over earlier CTEs need the same exact publication as
	// joined/computed bodies. Copying only the input's SQL columns loses the
	// physical field names and binds consumers to a row no plan emits.
	return buildExactScopeSourceOrBodyError(
		md, templateName, cteName, innerSQ, priorCTEs, projectionOutputNames(innerSQ),
	)
}

// withScopedNestedCTEs extends priorCTEs with the schemas of the body's own
// nested WITH, in declaration order.
func withScopedNestedCTEs(md *recordlayer.RecordMetaData, templateName string, cteQuery antlrgen.IQueryContext, priorCTEs map[string]semantic.ScopeSource) (map[string]semantic.ScopeSource, error) {
	// A NESTED WITH on the body (`c2 AS (WITH c3 … SELECT … FROM c3)`): the
	// body's FROM names resolve against the nested CTEs FIRST (lexical
	// scoping — the same shadowing the plan build applies via
	// buildCTEBodyQuery). Derive each nested CTE's schema recursively into a
	// SCOPED extension of priorCTEs (declaration order, so a later nested CTE
	// sees an earlier one) and resolve the body against that. Without this the
	// registration declined (body table `c3` unknown), the enclosing CTE fell
	// to the ON-only class, and every later NAMED read of it failed to plan.
	if ctes := cteQuery.Ctes(); ctes != nil {
		scoped := make(map[string]semantic.ScopeSource, len(priorCTEs)+2)
		for k, vv := range priorCTEs {
			scoped[k] = vv
		}
		for _, nq := range ctes.AllNamedQuery() {
			nname := functions.FullIdToName(nq.GetName())
			if src, ok, nestedErr := buildCTEColumnSource(md, templateName, nname, nq.Query(), scoped); nestedErr != nil {
				return nil, nestedErr
			} else if ok {
				scoped[unicode15.ToUpperString(nname)] = applyCTEColumnAliases(src, nq.GetColumnAliases())
			} else {
				// A DECLARED nested name SHADOWS an outer same-name CTE even
				// when its schema is not derivable (join-shaped body):
				// leaving the cloned outer entry in place validated the
				// enclosing body against the OUTER schema and baked its
				// ordinals over the inner's row — silent wrong slot. A
				// TOMBSTONE (nil Table), not deletion: absence falls back to
				// the CATALOG, and a same-named base table would bind its
				// ordinals onto the CTE's rows just as silently. The
				// tombstone hard-declines both resolution paths.
				scoped[unicode15.ToUpperString(nname)] = semantic.ScopeSource{}
			}
		}
		priorCTEs = scoped
	}
	return priorCTEs, nil
}

// cteSeedQueryTerm returns the query term a CTE body derives its schema from:
// the body itself, or the seed (left) branch of a UNION.
func cteSeedQueryTerm(cteQuery antlrgen.IQueryContext) (*antlrgen.QueryTermDefaultContext, bool) {
	var body *antlrgen.QueryTermDefaultContext
	switch b := cteQuery.QueryExpressionBody().(type) {
	case *antlrgen.QueryTermDefaultContext:
		body = b
	case *antlrgen.SetQueryContext:
		seed, ok := b.GetLeft().(*antlrgen.QueryTermDefaultContext)
		if !ok {
			return nil, false
		}
		body = seed
	default:
		return nil, false
	}
	return body, true
}

// exactRowCTESource publishes the exact row of a join/derived/unnest-legged body.
func exactRowCTESource(md *recordlayer.RecordMetaData, templateName, cteName string, innerSQ *selectQuery, priorCTEs map[string]semantic.ScopeSource) (semantic.ScopeSource, bool, error) {
	// A JOIN/derived/lateral-unnest-legged body has no schema a NAME-keyed
	// walk of its FROM legs can derive: such a walk advertises a PARTIAL
	// row, and a partial row turns an ambiguous reference into a silent
	// bind. Build the body instead and publish its EXACT result type — the
	// same row execution flows, so every admitted name binds the ordinal
	// the body really emits and there is no partial schema to mis-bind
	// against. Repeated output names included: a row with two columns
	// named G is published with both, and the reader's own ambiguity
	// check answers 42702 for either spelling of the body. The uniqueness
	// gate this arm once had was the silent bind it claimed to prevent:
	// the declined CTE fell to the ON-only class, and u.g then bound one
	// duplicate in SELECT and the other in ORDER BY. A body whose row has
	// a shape semantic.Column cannot carry losslessly declines: the
	// enclosing join's ON clause then reads the separate cteOnScopes marker
	// and goes LOUD on drop risk, never a silent
	// ON drop. A body that does not BUILD raises its OWN error instead —
	// the mistake is inside the CTE, and reporting it as the reader's
	// generic drop-risk names the wrong query.
	//
	// The parsed projection is the output-NAME authority, exactly as it is
	// for the derived-table spelling of the same body: the exact derivation
	// labels a qualified reference by its datum key (`ga.g` is GA.G there),
	// and under that label the row `SELECT ga.g, c.id AS g` carried GA.G and
	// G — two distinct names for what SQL calls G twice, so u.g bound the
	// second and never met the ambiguity check. A star body spells no
	// projection and keeps the derivation's labels.
	src, ok, bodyErr := buildExactScopeSourceOrBodyError(md, templateName, cteName, innerSQ, priorCTEs, projectionOutputNames(innerSQ))
	if bodyErr != nil {
		return semantic.ScopeSource{}, false, bodyErr
	}
	if !ok || exactStarRowCarriesAnEphemeral(innerSQ, src) {
		return semantic.ScopeSource{}, false, nil
	}
	return src, true, nil
}

// aggregateCTESource publishes the exact row of an aggregate body, falling back
// to the parse-tree derivation.
func aggregateCTESource(md *recordlayer.RecordMetaData, templateName, cteName string, innerSQ *selectQuery, priorCTEs map[string]semantic.ScopeSource) (semantic.ScopeSource, bool, error) {
	// Recursive CTE schema preparation first tries the body's exact row;
	// the aggregate-column derivation remains for an unresolved recursive body.
	// The parse-tree derivation types an aggregate from its argument's
	// CATALOG column, so an expression argument (`SUM(v * 2) AS s`) came out
	// UNKNOWN, and a reader binding `u.s` by plan-time ordinal then found a
	// source that could not state its row — a CTE that failed as a join leg
	// while the identical body worked as a derived table. A body that does
	// not build raises its own error, exactly as the join-bodied arm above.
	// aggOutputCols supplies SQL output names here, so a grouping key spelled
	// `ga.g` is published as G, independently of the physical row's names.
	aggColumns := aggOutputCols(innerSQ, md, templateName)
	aggNames := make([]string, len(aggColumns))
	for i, column := range aggColumns {
		aggNames[i] = column.name
	}
	src, ok, bodyErr := buildExactScopeSourceOrBodyError(md, templateName, cteName, innerSQ, priorCTEs, aggNames)
	if bodyErr != nil {
		return semantic.ScopeSource{}, false, bodyErr
	}
	if ok {
		// Published as the exact derivation states it, repeated output
		// names included: a reader that names a repeated column meets the
		// row's own ambiguity check and reports 42702, Java's
		// AMBIGUOUS_COLUMN — measured, and the same answer the derived-table
		// form of the body gives. A registration-time decline never made the
		// reader loud: measured on the join-bodied arm before it published
		// its row, the declined CTE bound one duplicate in SELECT and the
		// other in ORDER BY. The parse-tree fallback below is reached only for
		// a row the exact derivation could not carry, never for one it
		// published.
		return src, true, nil
	}
	src, ok = buildDerivedTableSourceFromAgg(cteName, innerSQ, md, templateName)
	if !ok {
		return semantic.ScopeSource{}, false, nil
	}
	return src, true, nil
}

// applyCTEColumnAliases renames the columns of a CTE ScopeSource
// according to the explicit column alias list: WITH c1(x, y) AS (...).
// Matches Java's QueryVisitor.visitNamedQuery column-alias handling.
func applyCTEColumnAliases(src semantic.ScopeSource, colAliases antlrgen.IFullIdListContext) semantic.ScopeSource {
	list, ok := colAliases.(*antlrgen.FullIdListContext)
	if !ok || list == nil {
		return src
	}
	aliases := list.AllFullId()
	if len(aliases) == 0 {
		return src
	}
	names := make([]string, len(aliases))
	for i, alias := range aliases {
		names[i] = functions.FullIdToName(alias)
	}
	return applyColumnNames(src, names)
}

// quantifierNamedSource names a recursive CTE's columns as Java's union
// quantifier flows them (query.QuantifierColumnNames).
func quantifierNamedSource(src semantic.ScopeSource) semantic.ScopeSource {
	if src.Table == nil {
		return src
	}
	columns := src.Table.Columns()
	labels := make([]string, len(columns))
	for i, column := range columns {
		labels[i] = column.Id.Name()
	}
	names := query.QuantifierColumnNames(labels)
	if slices.Equal(names, labels) {
		return src
	}
	return applyColumnNames(src, names)
}

// applyColumnNames renames a ScopeSource's columns, physical row included, in
// order: the column list's rename, or a recursive CTE's row read through its
// quantifier (query.QuantifierColumnNames).
func applyColumnNames(src semantic.ScopeSource, names []string) semantic.ScopeSource {
	tbl := src.Table
	if tbl == nil {
		return src
	}
	origCols := tbl.Columns()

	newCols := make([]semantic.Column, len(origCols))
	for i, col := range origCols {
		if i < len(names) {
			// The renamed column exposes the new name as its OUTPUT name —
			// references (a.node) resolve to it verbatim.
			newCols[i] = renameCarriedColumn(col, names[i])
			newCols[i].SQLAuthored = true
		} else {
			newCols[i] = col
		}
	}

	newTable := &semantic.StaticTable{
		TableName:    tbl.Name(),
		TableColumns: newCols,
	}
	// The column-list projection renames the physical row as well as its SQL
	// labels. Preserve each complete type; rebuilding scalar fields loses ARRAY
	// and nominal STRUCT metadata. Repeated labels remain ambiguous in Table,
	// while the record constructor's deduplicated keys name its physical slots.
	src.Table = newTable
	src.FlowedColumns = append([]semantic.Column(nil), newCols...)
	flowedNames := make([]string, len(newCols))
	for i, column := range newCols {
		flowedNames[i] = column.Id.Name()
	}
	for i, name := range values.DedupFieldNames(flowedNames) {
		src.FlowedColumns[i].Id = semantic.FromNormalized(name)
	}
	src.FlowedNullable = false
	return src
}

// isLateralUnnestJoin reports whether a joinClause should register a virtual
// unnest scope source in the WHERE/projection scope binding. It delegates to the
// SAME `unnestCandidateShape` predicate the logical lowering
// (lateralUnnestCandidate) uses, with ONE scope-only refinement: a
// template-qualified TABLE source is NOT registered as an unnest source — it is a
// table cross join (or, with an AT alias, a WRONG_OBJECT_TYPE the demotion pass
// rejects). unnestCandidateShape keeps an AT-on-a-table source as a LogicalUnnest
// so the AT survives to that rejection, but the scope must resolve its columns as
// a table, never an unnest binding. RFC-142.
func isLateralUnnestJoin(j joinClause, resolvesToTable tableResolver) bool {
	if j.derivedQuery != nil || j.catalogAwareInnerPlan != nil {
		return false
	}
	if templateQualifiedTableUnnest(j, resolvesToTable) {
		return false
	}
	return unnestCandidateShape(j, resolvesToTable)
}

// unnestElementColumn resolves the declared collection through the current SQL
// scope — with the lookup the collection binding resolves it with
// (ResolvePathAcrossLevels, Java's one list over every level), so the typing
// and the binding cannot read different columns — and returns its element
// column, preserving nested record/enum metadata.
// Nested accessors identify the leaf collection, not the root record. Repetition
// and container nullability are consumed here; stored array elements are non-null.
// A missing or non-array source declines without manufacturing an element type.
func unnestElementColumn(scope *semantic.Scope, j joinClause) (semantic.Column, bool) {
	if scope == nil || len(j.segments) < 2 {
		return semantic.Column{}, false
	}
	path, sourceQualified := unnestSemanticPath(scope, j)
	var (
		col       semantic.Column
		accessors []semantic.NestedAccessor
		err       error
	)
	if sourceQualified {
		col, _, accessors, err = scope.ResolveSourceQualifiedPath(path)
	} else {
		col, _, accessors, err = scope.ResolvePathAcrossLevels(path)
	}
	if err != nil {
		return semantic.Column{}, false
	}
	// A descent denotes its LEAF; the root is the struct it was reached through.
	if len(accessors) > 0 {
		col = accessors[len(accessors)-1].Col
	}
	if !col.IsArray {
		return semantic.Column{}, false
	}
	// semantic.Column.Type names the ARRAY ELEMENT when IsArray is true. The
	// unnest binding flows that element itself, so repetition and the array's
	// own nullability are consumed here; stored array elements are non-null.
	col.IsArray = false
	col.Nullable = false
	return col, true
}

// unnestVirtualScopeSourceWithElement publishes a lateral source from its bound
// element declaration. Non-ordinal record elements expose their fields; scalar
// elements expose one column, and WITH ORDINALITY adds a separate integer slot.
// Display names are independent of the parser-carried runtime binding identity.
func unnestVirtualScopeSourceWithElement(j joinClause, element *semantic.Column) (semantic.ScopeSource, bool) {
	// The (AS, AT) pair MUST come from the same normalization the logical
	// lowering uses (unnestAliases) — otherwise the WHERE/projection scope
	// binds the unnest column under the parser's DEFAULTED alias (the joined
	// segment name `T1.ARR1`) while the inner Explode quantifier is bound under
	// the real alias (the AT alias for the AT-only form), so a WHERE-on-ordinal
	// predicate never pushes into the inner Explode filter. RFC-142.
	asAlias, atAlias := unnestAliases(j)
	var cols []semantic.Column
	corr := asAlias
	if asAlias != "" {
		// The virtual column is the element itself. Carry both its exact scalar
		// type and its record fields from the array authority; UNKNOWN is only
		// the honest fallback for name-only callers which lack a scope.
		elemCol := semantic.Column{Id: semantic.FromNormalized(asAlias), Type: "UNKNOWN", Nullable: true}
		if element != nil {
			elemCol = renameCarriedColumn(*element, asAlias)
		}
		elemCol.SQLAuthored = true
		if atAlias == "" && elemCol.Type == "RECORD" && !elemCol.IsArray {
			elemCol.Ephemeral = true
			elemCol.UnqualifiedOutput = true
			cols = append(cols, elemCol)
			cols = append(cols, elemCol.StructFields...)
		} else {
			cols = append(cols, elemCol)
		}
	}
	if atAlias != "" {
		// The unnest WITH ORDINALITY ordinal is a 1-based, NON-NULL INT
		// (Java's Type.primitiveType(INT, false); the executor yields a 1-based
		// int per element). Register it with the recognized NON-NULL spelling so
		// sqlTypeToCascadesType resolves it to values.NotNullInt — matching the
		// translator's ordinal FieldValue type — and a PROJECT/COMPUTE over the AT
		// alias reports INT, not UNKNOWN. RFC-142.
		cols = append(cols, semantic.Column{Id: semantic.FromNormalized(atAlias), Type: "INT NOT NULL", Nullable: false, SQLAuthored: true})
		if corr == "" {
			corr = atAlias
		}
	}
	if corr == "" {
		return semantic.ScopeSource{}, false
	}
	corrID := semantic.FromNormalized(corr)
	virtual := &semantic.StaticTable{
		TableName:    semantic.FromSegments([]string{corr}, false),
		TableColumns: cols,
	}
	var flowedColumns []semantic.Column
	var flowedObject *semantic.Column
	var columnOrdinals []int
	if atAlias == "" && element != nil {
		flowedObject = element
		columnOrdinals = []int{-1}
		if element.Type == "RECORD" && !element.IsArray {
			flowedColumns = element.StructFields
			for i := range element.StructFields {
				columnOrdinals = append(columnOrdinals, i)
			}
		}
	}
	if atAlias != "" {
		// WITH ORDINALITY flows a genuine two-slot record even in the AT-only
		// form. Keep that physical row separate from the SQL-visible virtual
		// table: without AS, slot 0 is intentionally not a resolvable column,
		// while AT still owns physical ordinal 1.
		elementFlowed := semantic.Column{Id: semantic.FromNormalized(values.OrdinalFieldName(0)), Type: "UNKNOWN", Nullable: true}
		if asAlias != "" {
			elementFlowed.Id = semantic.FromNormalized(asAlias)
		}
		if element != nil {
			elementFlowed = renameCarriedColumn(*element, elementFlowed.Id.Name())
		}
		names := logical.UnnestOrdinalityNames(asAlias, atAlias)
		elementFlowed.Id = semantic.FromNormalized(names[0])
		flowedColumns = []semantic.Column{
			elementFlowed,
			{Id: semantic.FromNormalized(names[1]), Type: "INT NOT NULL", Nullable: false},
		}
		if asAlias != "" {
			columnOrdinals = append(columnOrdinals, 0)
		}
		columnOrdinals = append(columnOrdinals, 1)
	}
	return semantic.ScopeSource{
		Table:           virtual,
		Alias:           corrID,
		CorrelationName: logical.UnnestBindingName(j.bindingID, asAlias, atAlias),
		Shadowing:       true,
		FlowedColumns:   flowedColumns,
		FlowedObject:    flowedObject,
		ColumnOrdinals:  columnOrdinals,
		// An INNER JOIN's USING hides the right copy of each column
		// (QueryVisitor.resolveJoinUsingClause → asHidden), the element's
		// member here, so an unqualified reference reads the left one.
		HiddenColumns: hiddenColumnSet(j.usingHiddenCols),
	}, true
}

// unnestScopeSourceAdder returns a closure that registers the VIRTUAL scope
// source (unnestVirtualScopeSourceWithElement) for a lateral array unnest into the SELECT
// scope so a WHERE / projection / ORDER BY reference to the AS/AT column
// resolves (RFC-142).
func unnestScopeSourceAdder(scope *semantic.Scope) func(j joinClause) bool {
	return func(j joinClause) bool {
		element, typed := unnestElementColumn(scope, j)
		var elementPtr *semantic.Column
		if typed {
			elementPtr = &element
		}
		src, ok := unnestVirtualScopeSourceWithElement(j, elementPtr)
		if !ok {
			return false
		}
		return scope.AddSource(src) == nil
	}
}

// singleSourceQueryBlockCTEScopes admits a complete ON-only CTE schema to the
// semantic resolver for exactly one query block that reads that CTE as its sole
// FROM source. Join/unnest-bodied CTEs deliberately stay out of the global
// cteScopes map: making their lossy or incomplete schemas globally visible to
// comma joins once enabled the flatten-evasion wrong-row class. The ON-only
// registry is now complete-or-decline, however, and a non-marker entry is the
// exact output schema that execution exposes at the CTE boundary.
//
// A sole-source query has no sibling whose columns can be rebound by admitting
// that schema, so it is safe to use for WHERE, projection, GROUP/HAVING, and
// ORDER BY resolution in this block. The copy is intentionally block-local:
// callers must not mutate either registry, and a multi-leg or derived-source
// block receives the original global map unchanged. This is load-bearing for a
// nested CTE that shadows a same-named base table: falling through to the
// catalog types T.ID against the base T row instead of the CTE's projected row.
func singleSourceQueryBlockCTEScopes(
	sq *selectQuery,
	cteScopes map[string]semantic.ScopeSource,
	cteOnScopes map[string]semantic.ScopeSource,
) map[string]semantic.ScopeSource {
	if sq == nil || sq.tableName == "" || sq.derivedQuery != nil || len(sq.joins) != 0 {
		return cteScopes
	}
	key := unicode15.ToUpperString(sq.tableName)
	if _, globallyVisible := cteScopes[key]; globallyVisible {
		return cteScopes
	}
	source, ok := cteOnScopes[key]
	if !ok || source.Table == nil {
		// A nil table is the explicit underivable marker. It must keep the
		// resolver closed and, in particular, must not fall through to a
		// same-named catalog table.
		return cteScopes
	}
	local := make(map[string]semantic.ScopeSource, len(cteScopes)+1)
	for name, visible := range cteScopes {
		local[name] = visible
	}
	local[key] = source
	return local
}

// selectSourceSegments preserves parse-time identifier boundaries. Only legacy
// programmatic inputs without a captured path use the flattened spelling.
func selectSourceSegments(name string, path []string) []string {
	if path != nil {
		return path
	}
	return strings.Split(name, ".")
}

// selectSourceCTEScope reads schema metadata for the selected declaration. A
// retained physical source cannot be shadowed by a same-named CTE after schema
// normalization. Missing metadata for a retained producer remains a tombstone,
// never a catalog fallback.
func selectSourceCTEScope(name string, path []string, source logical.ScanSource, scopes ...map[string]semantic.ScopeSource) (semantic.ScopeSource, bool) {
	producer := source.Producer()
	if source.Resolved() {
		if producer == nil {
			return semantic.ScopeSource{}, false
		}
		name = producer.Name()
	}
	for _, registry := range scopes {
		src, found := registry[unicode15.ToUpperString(name)]
		if !found {
			continue
		}
		if source.Resolved() {
			if src.CTE != nil && src.CTE.Identity() == producer.Identity() {
				return src, true
			}
			continue
		}
		if path != nil {
			declaredPath := []string{name}
			if src.CTE != nil {
				declaredPath = src.CTE.NamePath()
			}
			if !slices.Equal(path, declaredPath) {
				continue
			}
		}
		return src, true
	}
	if producer != nil {
		return semantic.ScopeSource{CTE: producer}, true
	}
	return semantic.ScopeSource{}, false
}

// cteSourceAs re-aliases a registered CTE source for the query block that
// reads it, carrying the source WHOLE — its flowed layout, hidden columns and
// shadowing state included — under the block's alias and runtime binding.
// Rebuilding the source from its Table alone dropped the flowed layout, so the
// quantified object a read of the CTE minted stated the SQL labels rather than
// the row the body flows, and the read was refused at execution as `edge
// lookup U: read as RECORD(G,G,W), declared RECORD(GA.G,G,W)` for every body
// whose runtime names differ from its SQL names — a join projection that
// repeats a bare leaf, a projection that repeats an alias. Every site that
// installs a CTE source into a reading scope goes through here.
func cteSourceAs(src semantic.ScopeSource, alias semantic.Identifier, binding string) semantic.ScopeSource {
	src.Alias = alias
	src.CorrelationName = binding
	return src
}
