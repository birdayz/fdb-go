// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"
	"strings"

	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// renameCarriedColumn re-labels a resolved source column as one output column
// of a derived table / CTE, carrying EVERYTHING ELSE across.
//
// The whole point is what it does NOT drop. A virtual column minted as
// `semantic.Column{Id, Type, Nullable}` loses StructFields and IsArray, and a
// STRUCT column then types UNKNOWN (structColumnType returns UNKNOWN on an
// empty field list) instead of RECORD. UNKNOWN is deliberately ADMITTED by the
// comparison operand gate — bound parameters need that carve-out — so a
// whole-struct comparison that rejects 0AF00 on the base table planned
// straight through a derived table and returned SILENT WRONG ROWS. Java never
// has this hole: a derived table's columns are the body's Values and carry
// their real Type, so the operand check (RelOpValue.isSupportedOperandType,
// RelOpValue.java:320-322) sees the record either way.
//
// Ephemeral is CLEARED rather than carried: an explicitly projected item is a
// visible output of the derived table, whatever its source column's star
// visibility was.
func renameCarriedColumn(src semantic.Column, outName string) semantic.Column {
	src.Id = semantic.FromNormalized(outName)
	src.Ephemeral = false
	return src
}

// lookupSourceColumn finds the column a derived-table projection item reads,
// trying the structured bare segment first and the full spelling second (a
// rebased or computed item has no bare segment).
func lookupSourceColumn(cols []semantic.Column, bare, full string) (semantic.Column, bool) {
	for _, name := range [2]string{bare, full} {
		if name == "" {
			continue
		}
		id := semantic.FromNormalized(name)
		for _, c := range cols {
			if c.Id.Name() == id.Name() {
				return c, true
			}
		}
	}
	return semantic.Column{}, false
}

// dmlTargetNamePath is the name an INSERT, UPDATE or DELETE statement's target
// is referenced by in its own clauses: the qualified identifier when the
// statement qualifies the target (`UPDATE T.W … WHERE T.W.id = 1`), as Java
// names the target's table operator by it (QueryVisitor.visitUpdateStatement,
// lookupTableAccess(tableId)), and nil for an unqualified target, which is
// named by its bare name. The qualifier has already been checked against the
// schema template (functions.ResolveTargetTablePath).
func dmlTargetNamePath(targetPath []string) []string {
	if len(targetPath) < 2 {
		return nil
	}
	return targetPath
}

// namePathIdentifiers is a source's NamePath from its normalized segments: nil
// unless the source is named by a qualified identifier (two segments or more).
func namePathIdentifiers(path []string) []semantic.Identifier {
	if len(path) < 2 {
		return nil
	}
	out := make([]semantic.Identifier, len(path))
	for i, part := range path {
		out[i] = semantic.FromNormalized(part)
	}
	return out
}

// buildSelectScope builds a semantic scope + resolver from the FROM
// clause of a selectQuery. This is the single point of scope
// construction — all identifier resolution (projection, ORDER BY,
// GROUP BY, WHERE, ON) goes through the returned resolver.
//
// Returns nil resolver when the scope can't be built (missing metadata,
// CTE-only sources without schema, etc.). Callers fall back to text.
func buildSelectScope(
	sq *selectQuery,
	md *recordlayer.RecordMetaData,
	templateName string,
	cteScopes map[string]semantic.ScopeSource,
) *expr.Resolver {
	resolver, _ := buildSelectScopeChecked(sq, md, templateName, cteScopes)
	return resolver
}

// buildSelectScopeChecked is the same scope construction with source errors
// preserved for binding a FROM collection before its virtual source is added.
func buildSelectScopeChecked(
	sq *selectQuery,
	md *recordlayer.RecordMetaData,
	templateName string,
	cteScopes map[string]semantic.ScopeSource,
) (*expr.Resolver, error) {
	if sq == nil || md == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "SELECT source has no exact semantic scope")
	}
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	scope := semantic.NewScope(sq.enclosingScope)
	if sq.tableName == "" {
		return expr.New(analyzer, scope), nil
	}
	b := &selectScopeBuilder{
		sq:          sq,
		md:          md,
		cteScopes:   cteScopes,
		analyzer:    analyzer,
		scope:       scope,
		schemaStrip: newUnnestTableResolver(md, templateName),
	}
	// One entry per FROM position (0 = the primary source): does an outer join
	// pad this leg with NULLs? A padded leg's columns are nullable in this query
	// block's row, so every reference resolved through this scope carries the type
	// the join actually produces. Same derivation the derived-table body uses,
	// from the same helper, because a query block and that block read as a derived
	// table must agree on their row.
	b.padded = nullSupplyingFromLegs(sq.joins)
	b.unnamed = unnamedFromLegs(sq.joins)

	if err := b.addPrimarySource(); err != nil {
		return nil, err
	}
	resolvesToTable := newUnnestTableResolver(md, templateName)
	for i, j := range sq.joins {
		if err := b.addJoinSource(i, j, resolvesToTable); err != nil {
			return nil, err
		}
	}
	return expr.New(analyzer, scope), nil
}

// selectScopeBuilder adds a query block's FROM sources to its semantic scope in
// FROM order.
type selectScopeBuilder struct {
	sq          *selectQuery
	md          *recordlayer.RecordMetaData
	cteScopes   map[string]semantic.ScopeSource
	analyzer    *semantic.Analyzer
	scope       *semantic.Scope
	schemaStrip tableResolver
	padded      []bool
	unnamed     int
}

func (b *selectScopeBuilder) additionalTableQualifiers(tableName, alias string) []semantic.Identifier {
	if b.sq.tableQualifierAliases == nil || !b.sq.tableQualifierAliases[unicode15.ToUpperString(alias)] ||
		tableName == "" || unicode15.EqualFold(tableName, alias) {
		return nil
	}
	return []semantic.Identifier{semantic.FromNormalized(tableName)}
}

func (b *selectScopeBuilder) at(src semantic.ScopeSource, position int) semantic.ScopeSource {
	src = nullSupplyingSource(src, paddedAt(b.padded, position))
	src.Unnamed = position < b.unnamed
	return src
}

func (b *selectScopeBuilder) addSource(tableName, alias, bindingID string, path, namePath []string, source logical.ScanSource, hidden []string, position int) error {
	cte, isCTE := selectSourceCTEScope(tableName, path, source, b.cteScopes)
	segments := selectSourceSegments(tableName, path)
	// TEMPLATE-QUALIFIED source (`"S"."LA"` over template S): on the visitor path
	// sq keeps the dotted spelling (normalizeQualifiedSelectSources
	// runs only on the catalog sub-build path), and a raw ResolveTable
	// miss here NIL'd the whole resolver — killing the 42702/42703 gates
	// (an ambiguous bare ref over `"s"."LA", LB` executed silently,
	// review-caught) and every WHERE/ORDER BY resolution over
	// template-qualified explicit joins. Strip the schema segment with a
	// defaulted alias in lockstep, mirroring the ON-upgrade scope build
	// and the normalizer.
	if len(segments) == 2 && b.schemaStrip(segments) {
		if alias == tableName {
			namePath = segments
			alias = segments[1]
		}
		tableName = segments[1]
		segments = segments[1:]
	}
	// CTE-FIRST: a declared CTE shadows a same-named catalog table
	// (execution's translateScan contract). The prior catalog-first order
	// analyzed the TABLE's
	// schema for reads that execute against the CTE — 42703 on the
	// CTE's own columns.
	if isCTE {
		src := cte
		// TOMBSTONE (nil Table): a DECLARED CTE whose schema is not
		// derivable in this context (underivable nested shadow). It
		// must NOT fall through to the catalog — a same-named base
		// table would bind ITS ordinals onto the CTE's rows (silent
		// wrong slots). Declining the scope add keeps resolution
		// loud downstream.
		if src.Table == nil {
			return api.NewErrorf(api.ErrCodeUnsupportedQuery, "CTE %q has no exact semantic schema", tableName)
		}
		aliasID := semantic.FromNormalized(alias)
		if alias == "" {
			aliasID = semantic.FromNormalized(tableName)
		}
		cteSrc := cteSourceAs(src, aliasID, bindingOrAlias(bindingID, aliasID))
		cteSrc.AdditionalQualifiers = b.additionalTableQualifiers(tableName, alias)
		cteSrc.HiddenColumns = hiddenColumnSet(hidden)
		return b.scope.AddSource(b.at(cteSrc, position))
	}
	tbl, err := b.analyzer.ResolveTable(semantic.FromSegments(segments, true))
	if err != nil {
		if mapped := mapPredicateWalkError(err); mapped != nil {
			return mapped
		}
		return err
	}
	aliasID := semantic.FromNormalized(alias)
	if alias == "" {
		aliasID = semantic.FromNormalized(tableName)
	}
	return b.scope.AddSource(b.at(semantic.ScopeSource{
		Table:                tbl,
		Alias:                aliasID,
		NamePath:             namePathIdentifiers(namePath),
		CorrelationName:      bindingOrAlias(bindingID, aliasID),
		AdditionalQualifiers: b.additionalTableQualifiers(tableName, alias),
		HiddenColumns:        hiddenColumnSet(hidden),
	}, position))
}

// addPrimarySource registers the block's first FROM item.
func (b *selectScopeBuilder) addPrimarySource() error {
	if b.sq.inlineValues != nil {
		src, ok, err := parsedInlineValuesScopeSourceChecked(b.sq.inlineValues, b.sq.tableAlias, b.sq.bindingID, b.md)
		if ie := internalWalkError(err); ie != nil {
			return ie
		}
		if !ok {
			return api.NewError(api.ErrCodeUnsupportedQuery, "inline VALUES has no exact semantic schema")
		}
		if err := b.scope.AddSource(b.at(src, 0)); err != nil {
			return err
		}
	} else if b.sq.derivedQuery != nil {
		src, err := boundDerivedSource(b.md, b.sq.tableName, b.sq.bindingID, b.sq.catalogAwareInnerPlan, b.cteScopes)
		if err != nil {
			return err
		}
		if err := b.scope.AddSource(b.at(src, 0)); err != nil {
			return err
		}
	} else if clause := primaryUnnestClause(b.sq.tableName, b.sq.tableAlias, b.sq.tableAliasExplicit, b.sq.tableAtAlias, b.sq.sourceSegments, b.sq.bindingID); primaryIsCorrelatedUnnest(b.sq.enclosingScope, clause, b.schemaStrip) {
		// A correlated array as the block's first FROM item: its element is
		// typed against the enclosing scopes (this level is still empty).
		element, typed := unnestElementColumn(b.scope, clause)
		var elementPtr *semantic.Column
		if typed {
			elementPtr = &element
		}
		src, ok := unnestVirtualScopeSourceWithElement(clause, elementPtr)
		if !ok {
			return api.NewError(api.ErrCodeUnsupportedQuery, "unnest source requires an element or ordinal alias")
		}
		src.Unnamed = 0 < b.unnamed
		if err := b.scope.AddSource(src); err != nil {
			return err
		}
	} else if err := b.addSource(b.sq.tableName, b.sq.tableAlias, b.sq.bindingID, b.sq.sourceSegments, b.sq.tableNamePath, b.sq.resolvedSource, nil, 0); err != nil {
		return err
	}
	return nil
}

// addJoinSource registers the i-th join leg (FROM position i+1).
func (b *selectScopeBuilder) addJoinSource(i int, j joinClause, resolvesToTable tableResolver) error {
	if j.inlineValues != nil {
		src, ok, err := parsedInlineValuesScopeSourceChecked(j.inlineValues, j.alias, j.bindingID, b.md)
		if ie := internalWalkError(err); ie != nil {
			return ie
		}
		if !ok {
			return api.NewError(api.ErrCodeUnsupportedQuery, "inline VALUES has no exact semantic schema")
		}
		src.HiddenColumns = hiddenColumnSet(j.usingHiddenCols)
		if err := b.scope.AddSource(b.at(src, i+1)); err != nil {
			return err
		}
		return nil
	}
	if j.derivedQuery != nil {
		src, err := boundDerivedSource(b.md, j.alias, j.bindingID, j.catalogAwareInnerPlan, b.cteScopes)
		if err != nil {
			return err
		}
		if j.bindingID != "" {
			src.CorrelationName = j.bindingID
		}
		src.HiddenColumns = hiddenColumnSet(j.usingHiddenCols)
		if err := b.scope.AddSource(b.at(src, i+1)); err != nil {
			return err
		}
		return nil
	}
	if isLateralUnnestJoin(j, resolvesToTable) {
		element, typed := unnestElementColumn(b.scope, j)
		var elementPtr *semantic.Column
		if typed {
			elementPtr = &element
		}
		src, ok := unnestVirtualScopeSourceWithElement(j, elementPtr)
		if !ok {
			return api.NewError(api.ErrCodeUnsupportedQuery, "unnest source requires an element or ordinal alias")
		}
		src.Unnamed = i+1 < b.unnamed
		if err := b.scope.AddSource(src); err != nil {
			return err
		}
		return nil
	}
	if err := b.addSource(j.tableName, j.alias, j.bindingID, j.segments, j.namePath, j.resolvedSource, j.usingHiddenCols, i+1); err != nil {
		return err
	}
	return nil
}

// hiddenColumnSet folds a USING-hidden column list into the ScopeSource
// set shape (UPPER keys). Nil in, nil out — most sources hide nothing.
func hiddenColumnSet(hidden []string) map[string]struct{} {
	if len(hidden) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(hidden))
	for _, h := range hidden {
		out[unicode15.ToUpperString(h)] = struct{}{}
	}
	return out
}

// colRefIdentifiers renders a captured column reference as the ordered
// Identifier list resolution consumes. The leading segments name SOURCES and
// STRUCT COLUMNS, which are registered folded; the LEAF keeps the verbatim
// spelling, matching what the two-part path has always passed.
//
// segs is authoritative when present. The (qualifier, bare) fallback exists
// for carriers that capture no segments, and it can only ever express two —
// which is exactly the flattening that made a three-segment reference look up
// a source literally named "A.N".
func colRefIdentifiers(bare, qualifier string, qualified bool, segs []string) []semantic.Identifier {
	if len(segs) > 0 {
		ids := make([]semantic.Identifier, len(segs))
		for i, s := range segs {
			if i == len(segs)-1 {
				ids[i] = semantic.New(s, true)
			} else {
				ids[i] = semantic.FromNormalized(s)
			}
		}
		return ids
	}
	if qualified && qualifier != "" {
		return []semantic.Identifier{semantic.FromNormalized(qualifier), semantic.FromNormalized(bare)}
	}
	return []semantic.Identifier{semantic.FromNormalized(bare)}
}

// resolveColumnRefStructural resolves a column reference from its
// parse-tree SEGMENTS — never a dotted re-split of a rendered string,
// so a derived column or alias whose NAME contains a dot ("A.ID")
// resolves as itself instead of being torn at the last dot into a
// phantom qualifier (WS-N Phase A slice 1; the segments arrive
// quote-stripped with quoted case preserved, so identifiers are built
// case-sensitively — no re-fold).
func resolveColumnRefStructural(resolver *expr.Resolver, bare, qualifier string, qualified bool, segs []string) error {
	if resolver == nil || bare == "" {
		return nil
	}
	// A reference of THREE OR MORE segments (`a.n.sk`) can only be resolved
	// from its segment list: the two-part (qualifier, name) form joins the
	// leading segments into "A.N", which names neither a source nor a column,
	// so the reference died as UNDEFINED_COLUMN while Java answered it.
	// Java's resolver has no arity cap on this path — Identifier carries the
	// segments as a list and lookupNestedField consumes a matched prefix and
	// walks whatever remains (SemanticAnalyzer.java:559-601).
	if len(segs) > 2 {
		ids := colRefIdentifiers(bare, qualifier, qualified, segs)
		_, err := resolver.ResolveIdentifierPath(ids)
		if err != nil {
			var notFound *semantic.ColumnNotFoundError
			if errors.As(err, &notFound) {
				// The same folded retry the two-segment arm performs below, for
				// the same reason: a derived or virtual schema registers its
				// columns folded, so a verbatim miss re-tries the folded leaf.
				ids[len(ids)-1] = semantic.NewUnquoted(segs[len(segs)-1])
				if _, retryErr := resolver.ResolveIdentifierPath(ids); retryErr == nil {
					return nil
				}
			}
		}
		// The reference renders AS WRITTEN — all of its segments. Rebuilding it
		// from (qualifier, bare) would report a two-part name the user did not
		// type, which is the same flattening that caused the refusal.
		return mapColumnResolveError(err, strings.Join(segs, "."))
	}
	var qual semantic.Identifier
	display := bare
	if qualified {
		// The qualifier FOLDS: source aliases are registered through the
		// folded namespace (a quoted lowercase alias "q" registers as
		// "Q"), so the lookup must fold identically. Alias-namespace
		// case fidelity is Phase B's scope; the COLUMN side below stays
		// verbatim — that is where dotted/quoted-case names live.
		qual = semantic.FromNormalized(qualifier)
		display = qualifier + "." + bare
	}
	_, err := resolver.ResolveIdentifier(qual, semantic.New(bare, true))
	if err != nil {
		var notFound *semantic.ColumnNotFoundError
		if errors.As(err, &notFound) {
			// Folded retry: derived/virtual schemas still REGISTER their
			// columns folded (an alias "id" registers as "ID"), so a
			// verbatim miss re-tries the folded spelling. This retry MUST
			// fold — NewUnquoted on purpose, the one deliberate
			// re-normalization: FromNormalized would re-issue the
			// identical verbatim spelling and the exact-case lookup would
			// miss again (a quoted-lowercase reference over a derived
			// table's folded registration → spurious 42703).
			// Verbatim-first keeps case-significant names ("A.ID", quoted
			// lowercase stored columns) winning; Phase D makes
			// registrations case-faithful and retires this retry.
			if _, retryErr := resolver.ResolveIdentifier(qual, semantic.NewUnquoted(bare)); retryErr == nil {
				return nil
			}
		}
	}
	return mapColumnResolveError(err, display)
}

// resolveColumnName is the RENDERED-STRING arm for call sites whose
// carrier predates structural segment capture: it re-splits at the last
// dot (parseColRef), which mis-tears dotted display names — every
// caller with parse-tree segments must use resolveColumnRefStructural.
func resolveColumnName(resolver *expr.Resolver, col string) error {
	if resolver == nil || col == "" {
		return nil
	}
	var qualifier semantic.Identifier
	ref := parseColRef(col)
	id := semantic.FromNormalized(ref.bare())
	if ref.isQualified() {
		qualifier = semantic.FromNormalized(ref.table)
	}
	_, err := resolver.ResolveIdentifier(qualifier, id)
	return mapColumnResolveError(err, col)
}

// unknownSourceError is Java's 42703 for a qualifier that names no source:
// a column reference reports the reference as written ("Attempting to query
// non existing column Q.ID"), a qualified star the qualifier alone ("Unknown
// reference Q", SemanticAnalyzer.expandStar).
func unknownSourceError(e *semantic.SourceNotFoundError) *api.Error {
	if len(e.Path) == 0 {
		return api.NewErrorf(api.ErrCodeUndefinedColumn, "Unknown reference %s", e.Alias.Name())
	}
	return api.NewErrorf(api.ErrCodeUndefinedColumn, "Attempting to query non existing column %s", e.Reference())
}

// mapColumnResolveError classifies a ResolveIdentifier failure into its
// SQLSTATE (42702 ambiguous / 42703 undefined), shared by the
// structural and rendered-string arms.
func mapColumnResolveError(err error, display string) error {
	if err != nil {
		var ambigErr *semantic.AmbiguousColumnError
		if errors.As(err, &ambigErr) {
			// Java's exact SemanticAnalyzer text, from the reference as
			// written — verified against both duplicate and distinct
			// aliases, bare and qualified.
			return api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous reference %s", ambigErr.Reference())
		}
		var notFoundErr *semantic.ColumnNotFoundError
		if errors.As(err, &notFoundErr) {
			return api.NewErrorf(api.ErrCodeUndefinedColumn,
				"Attempting to query non existing column %s", display)
		}
		var srcNotFound *semantic.SourceNotFoundError
		if errors.As(err, &srcNotFound) {
			return unknownSourceError(srcNotFound)
		}
	}
	return nil
}

// buildProjectionResolverWithCTEScopes is the resolver for the clauses after the
// WHERE: the select list, aggregate operands, HAVING and sort keys. An aggregate
// block resolves them through its unnamed view (aggregateClauseResolver).
func buildProjectionResolverWithCTEScopes(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) *expr.Resolver {
	return aggregateClauseResolver(buildSelectScope(sq, md, templateName, cteScopes), sq, md)
}

// buildOuterScopeSources returns the outer query's FROM-scope sources, which a subquery may correlate to.
func buildOuterScopeSources(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) []semantic.ScopeSource {
	resolver := buildSelectScope(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	// Sources preserves FROM order, duplicate aliases, hidden attributes,
	// nullability and each selected source's retained runtime binding.
	return resolver.Scope().Sources()
}

// resolverScope preserves the actual lexical parent rather than flattening its
// sources into a new root; identical aliases at different levels stay distinct.
func resolverScope(resolver *expr.Resolver) *semantic.Scope {
	if resolver == nil {
		return nil
	}
	return resolver.Scope()
}

// innerSourceAliases collects the UPPER source aliases a correlated scalar
// subquery's scan/join tree binds — the universe that discriminates an
// INNER-scope projected field from an OUTER-scope one (the latter is not an
// inner row key and must take the materialized path; see the review-finding
// comment at the caller).
//
// This collector must be BINDER-EXACT, not merely inclusive: an
// over-inclusion flips an outer field to inner-scoped and skips its
// materialization (a wrong-key read). Its query-package twin
// (outerSubtreeAliases) is deliberately MORE inclusive — there an extra entry
// only pushes toward a decline or a skipped classification, never wrong rows.
// The asymmetry is load-bearing; do not harmonize the two collectors.
func innerSourceAliases(op logical.LogicalOperator) map[string]struct{} {
	out := map[string]struct{}{}
	var walk func(logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		if op == nil {
			return
		}
		switch o := op.(type) {
		case *logical.LogicalScan:
			a := o.Binding
			if a == "" {
				a = o.Alias
			}
			if a == "" {
				a = o.Table
			}
			out[unicode15.ToUpperString(a)] = struct{}{}
		case *logical.LogicalCTE:
			if o.Binding != "" {
				out[unicode15.ToUpperString(o.Binding)] = struct{}{}
			} else if o.PreserveMainSource {
				walk(o.Main)
			} else {
				out[unicode15.ToUpperString(o.Name())] = struct{}{}
			}
			return
		case *logical.LogicalUnnest:
			// Use the binder's carried identity before any display alias.
			// With `AS v AT c`, c is a column through the source row, not an
			// additional correlation that could hide a same-named outer source.
			if binding := logical.UnnestBindingName(o.Binding, o.Alias, o.AtAlias); binding != "" {
				out[binding] = struct{}{}
			}
		}
		for _, c := range op.Children() {
			walk(c)
		}
	}
	walk(op)
	return out
}
