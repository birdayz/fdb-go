// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

func hasProjectionStar(sq *selectQuery) bool {
	if sq == nil {
		return false
	}
	for _, col := range sq.projCols {
		if col.star {
			return true
		}
	}
	return false
}

// expandProjectionStars replaces typed star projection slots (* or a.*)
// with explicit column names from the matching source table. Modifies
// sq.projCols, sq.projAliases, sq.projExprs, sq.projStarQualifiers in place.
//
// A `<qualifier>.*` over a lateral array unnest alias (`SELECT V.* FROM t,
// t.arr AS V`) is expanded to the unnest's element column(s) (and the ordinal
// under WITH ORDINALITY) via the SHARED unnest virtual source — NOT only real
// record types. Without this the star qualifier resolves to nothing and the
// query degrades to an UNQUALIFIED star → returns the ENTIRE FlatMap row (outer
// columns included) instead of just the unnest source's columns (silent-wrong).
// RFC-142.
func expandProjectionStars(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	if sq == nil || !hasProjectionStar(sq) {
		return nil
	}
	resolver, err := buildSelectScopeChecked(sq, md, templateName, cteScopes)
	if err != nil {
		return err
	}
	// A successful empty expansion is an explicit zero-column projection,
	// not the nil marker that elides SELECT *.
	newCols := make([]projCol, 0, len(sq.projCols))
	var newAliases, newQuals []string
	var newExprs []antlrgen.IExpressionContext
	for i, col := range sq.projCols {
		qual := ""
		if i < len(sq.projStarQualifiers) {
			qual = sq.projStarQualifiers[i]
		}
		if !col.star {
			newCols = append(newCols, col)
			alias := ""
			if i < len(sq.projAliases) {
				alias = sq.projAliases[i]
			}
			newAliases = append(newAliases, alias)
			var expression antlrgen.IExpressionContext
			if i < len(sq.projExprs) {
				expression = sq.projExprs[i]
			}
			newExprs = append(newExprs, expression)
			newQuals = append(newQuals, "")
			continue
		}
		columns, err := starColumnsFromScopeChecked(resolver, qual)
		if err != nil {
			return err
		}
		for _, column := range columns {
			newCols = append(newCols, column)
			newAliases = append(newAliases, column.bare)
			newExprs = append(newExprs, nil)
			newQuals = append(newQuals, "")
		}
	}
	// Keep the output-slot contract in lockstep with the projection expansion.
	// Parse-only shells retained star placeholders before the exact scope existed.
	var slots []selectOutputSlot
	for _, slot := range sq.selectSlots {
		qualifier, star := "", false
		switch element := slot.element.(type) {
		case *antlrgen.SelectStarElementContext:
			star = true
		case *antlrgen.SelectQualifierStarElementContext:
			qualifier, star = functions.NormalizeIdentifier(element.Uid().GetText()), true
		}
		if !star {
			slots = append(slots, slot)
			continue
		}
		columns, err := starColumnsFromScopeChecked(resolver, qualifier)
		if err != nil {
			return err
		}
		for _, column := range columns {
			slots = append(slots, selectOutputSlot{column: &column, name: column.name, alias: column.bare})
		}
	}
	sq.selectSlots = slots
	sq.projCols, sq.projAliases, sq.projExprs, sq.projStarQualifiers = newCols, newAliases, newExprs, newQuals
	return nil
}

// expandBareStarFromScope publishes the visible SQL attributes when they differ
// from the physical row. Projection elision requires the same names and ordinal
// mapping, not merely a SELECT *: a CTE can expose K,K over physical K,K_2.
func expandBareStarFromScope(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) (bool, error) {
	if sq == nil || md == nil || sq.projCols != nil || sq.projQualifier != "" || sq.countStar || len(sq.aggCols) > 0 {
		return false, nil
	}
	resolver, err := buildSelectScopeChecked(sq, md, templateName, cteScopes)
	if err != nil {
		return false, err
	}
	needsProjection := false
	for _, source := range resolver.Scope().Sources() {
		needed, err := starSourceNeedsProjection(source)
		if err != nil {
			return false, err
		}
		needsProjection = needsProjection || needed
	}
	if !needsProjection {
		return false, nil
	}
	columns, err := starColumnsFromScopeChecked(resolver, "")
	if err != nil {
		return false, err
	}
	sq.projCols = columns
	sq.projAliases = make([]string, len(columns))
	for i, column := range columns {
		sq.projAliases[i] = column.bare
	}
	sq.projExprs = make([]antlrgen.IExpressionContext, len(columns))
	sq.projStarQualifiers = make([]string, len(columns))
	return true, nil
}

// starSourceNeedsProjection is the source-level identity check for bare-star
// publication. Hidden attributes do not occupy output positions; SQL labels and
// declared attribute ordinals must match the complete flowed row to elide it.
func starSourceNeedsProjection(source semantic.ScopeSource) (bool, error) {
	if source.Table == nil {
		return false, api.NewError(api.ErrCodeUnsupportedQuery, "star source has no declared attributes")
	}
	columns := source.Table.Columns()
	if source.ColumnOrdinals != nil && len(source.ColumnOrdinals) != len(columns) {
		return false, api.NewError(api.ErrCodeUnsupportedQuery, "star source has an incomplete attribute layout")
	}
	if source.FlowedObject != nil || source.Shadowing {
		return true, nil
	}
	row := expr.SourceRowType(source)
	if row == nil {
		return false, api.NewError(api.ErrCodeUnsupportedQuery, "star source has no exact flowed row")
	}
	needed, visible := false, 0
	for position, column := range columns {
		_, hidden := source.HiddenColumns[unicode15.ToUpperString(column.Id.Name())]
		if column.Ephemeral || hidden {
			needed = true
			continue
		}
		ordinal := position
		if source.ColumnOrdinals != nil {
			ordinal = source.ColumnOrdinals[position]
		}
		if ordinal < 0 || ordinal >= len(row.Fields) {
			return false, api.NewError(api.ErrCodeUnsupportedQuery, "star attribute is outside its flowed row")
		}
		needed = needed || ordinal != visible || column.Id.Name() != row.Fields[ordinal].Name
		visible++
	}
	return needed || visible != len(row.Fields), nil
}

// starColumnsFromScope is Java's expandStar, Case 1 and Case 2
// (SemanticAnalyzer.java:321-368): the star expands to the FROM-side operators'
// output columns, in FROM order, filtered by nonEphemeralVisible
// (Expressions.java:163-166). Case 2 restricts that output to one qualifier.
//
// The semantic scope IS that output. Deriving the list from the scope rather
// than re-walking the FROM parse tree is the point: the scope already carries
// derived-table bodies, CTEs and lateral unnest bindings under a single rule, so
// the star cannot name a source differently from the resolver that binds a
// reference to it. HiddenColumns is Go's carrier for Java's isVisible() — the
// right-hand copy of a JOIN … USING column.
//
// A GROUP BY alias is deliberately NOT a candidate here. Java files an aliased
// grouping item as an EphemeralExpression (ExpressionVisitor.java:252-256) and
// splices it into the operator output for NAME RESOLUTION only
// (QueryVisitor.java:281-286); expandStar's nonEphemeralVisible filter drops it
// again. That is why `select * from (select col1 from T1) as X group by col1 AS Y`
// outputs COL1 and not Y.
//
// ok=false means the sources' columns are not knowable, which every caller must
// treat as "cannot expand" — never as "expands to nothing". An empty expansion
// and an unresolvable one are the same value in a naive encoding, and they have
// opposite correct handling.
func starColumnsFromScope(resolver *expr.Resolver, qualifier string) ([]projCol, bool) {
	columns, err := starColumnsFromScopeChecked(resolver, qualifier)
	return columns, err == nil
}

func starColumnsFromScopeChecked(resolver *expr.Resolver, qualifier string) ([]projCol, error) {
	if resolver == nil || resolver.Scope() == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "star has no exact semantic scope")
	}
	sources := resolver.Scope().Sources()
	if qualifier != "" {
		var selected []semantic.ScopeSource
		for _, source := range sources {
			if source.NamedBy(semantic.FromNormalized(qualifier)) {
				// Java's qualified star selects the first operator, unlike named
				// lookup, which counts all matching attributes.
				if expr.SourceRowType(source) == nil {
					return nil, api.NewErrorf(api.ErrCodeInvalidColumnReference, "attempt to expand non-struct column %s", qualifier)
				}
				selected = []semantic.ScopeSource{source}
				break
			}
		}
		if len(selected) == 0 {
			// An enclosing query's source: its columns are correlated
			// references, fixed per row of the subquery, so they read as
			// `qualifier.column` does (`SELECT a.*, outer.* … GROUP BY …`).
			for parent := resolver.Scope().Parent(); parent != nil; parent = parent.Parent() {
				for _, source := range parent.Sources() {
					if !source.NamedBy(semantic.FromNormalized(qualifier)) || source.Table == nil {
						continue
					}
					var columns []projCol
					for _, column := range source.Table.Columns() {
						name := column.Id.Name()
						if column.Ephemeral {
							continue
						}
						if _, hidden := source.HiddenColumns[unicode15.ToUpperString(name)]; hidden {
							continue
						}
						bound, err := resolver.ResolveIdentifierPath([]semantic.Identifier{source.Alias, column.Id})
						if err != nil {
							return nil, err
						}
						columns = append(columns, projCol{bound: bound, sqlUnqualified: source.UnqualifiedOutput || column.UnqualifiedOutput, sqlAuthored: column.SQLAuthored, name: source.Alias.Name() + "." + name, bare: name, qualifier: source.Alias.Name(), qualified: true, segs: []string{source.Alias.Name(), name}})
					}
					return columns, nil
				}
			}
			// No operator alias matched. The grammar supplies one identifier;
			// a dot inside a quoted identifier remains part of that identifier.
			value, err := resolver.ResolveIdentifierPath([]semantic.Identifier{semantic.FromNormalized(qualifier)})
			if err != nil {
				// Java's expandStar falls back to resolveIdentifier over the
				// operators, whose miss is "Unknown reference Q".
				var noColumn *semantic.ColumnNotFoundError
				var noSource *semantic.SourceNotFoundError
				if errors.As(err, &noColumn) || errors.As(err, &noSource) {
					return nil, api.NewErrorf(api.ErrCodeUndefinedColumn, "Unknown reference %s", qualifier)
				}
				if mapped := mapColumnResolveError(err, qualifier); mapped != nil {
					return nil, mapped
				}
				return nil, err
			}
			record, ok := value.Type().(*values.RecordType)
			if !ok {
				return nil, api.NewErrorf(api.ErrCodeInvalidColumnReference, "attempt to expand non-struct column %s", qualifier)
			}
			columns := make([]projCol, 0, len(record.Fields))
			for i, field := range record.Fields {
				// A pseudo-field is invisible to a star, as it is on a table.
				if values.IsRowVersionPseudoField(field.Name, field.FieldType) {
					continue
				}
				request, err := values.FieldByNameAndOrdinal(field.Name, i)
				if err != nil {
					return nil, err
				}
				bound, err := values.ResolveFieldAccess(value, []values.FieldRequest{request})
				if err != nil {
					return nil, err
				}
				columns = append(columns, projCol{bound: bound, name: qualifier + "." + field.Name, bare: field.Name, qualifier: qualifier, qualified: true})
			}
			return columns, nil
		}
		sources = selected
	}
	var columns []projCol
	for _, source := range sources {
		if source.Table == nil {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "star source has no declared attributes")
		}
		for position, column := range source.Table.Columns() {
			name := column.Id.Name()
			if column.Ephemeral {
				continue
			}
			if _, hidden := source.HiddenColumns[unicode15.ToUpperString(name)]; hidden {
				continue
			}
			bound, err := expr.SourceColumnValue(source, position)
			if err != nil {
				return nil, err
			}
			columns = append(columns, projCol{bound: bound, sqlUnqualified: source.UnqualifiedOutput || column.UnqualifiedOutput, sqlAuthored: column.SQLAuthored, name: source.Alias.Name() + "." + name, bare: name, qualifier: source.Alias.Name(), qualified: true, segs: []string{source.Alias.Name(), name}})
		}
	}
	return columns, nil
}

// starExpanderFor adapts a FROM clause into the expander
// classifySelectElements consumes, DEFERRING the scope construction to the
// first expansion that actually asks for it.
//
// The laziness is the point. visitSimpleTableBody runs for every SELECT, while
// the expander is consulted for stars with GROUP BY, positional ORDER BY,
// or mixed projection slots. Building the FROM-only scope
// eagerly put a second full scope construction on the hot path of every query
// to pay for a branch most never reach.
//
// NIL-NESS IS STILL DECIDED EAGERLY, and must be: a nil expander is the
// classifier's "no expansion available" signal, which keeps the asserted 42803
// refusal rather than silently dropping the GROUP BY. That decision cannot
// depend on whether anything happened to ask.
//
// The result is memoised INCLUDING a nil resolver — a scope that could not be
// built is a determination, not a retry. starColumnsFromScope answers
// (nil, false) for it, which is the same "cannot expand" the classifier needs.
// This closure is called from one goroutine per plan build; it is not shared.
func starExpanderFor(fs *fromSource, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, enclosing *semantic.Scope) starExpander {
	if fs == nil || md == nil {
		return nil
	}
	var (
		resolver *expr.Resolver
		built    bool
	)
	return func(qualifier string) ([]projCol, bool) {
		if !built {
			built = true
			resolver = buildFromOnlySelectScope(fs, md, templateName, cteScopes, enclosing)
		}
		return starColumnsFromScope(resolver, qualifier)
	}
}

// normalizeSoleQualifiedStar routes SELECT alias.* through the same expansion
// as a mixed projection. Both forms must use the visible source's carried row,
// including derived/CTE outputs, rather than interpreting its alias as a table.
func normalizeSoleQualifiedStar(sq *selectQuery) {
	sq.projCols = []projCol{{star: true, name: "*", bare: "*"}}
	sq.projAliases = []string{""}
	sq.projExprs = []antlrgen.IExpressionContext{nil}
	sq.projStarQualifiers = []string{sq.projQualifier}
	sq.projQualifier = ""
}

// exactStarRowCarriesAnEphemeral reports whether the exact row derived for a
// STAR body states the ephemeral __ROW_VERSION pseudo-column. A star hides it
// (Java's SemanticAnalyzer.expandStar → nonEphemeralVisible), so a row that
// carries it is not the row the star's reader sees: published, `WITH d AS
// (SELECT * FROM aa, bb) SELECT d.y FROM d ORDER BY d.y` over row-versioned
// tables minted a read over a six-column row with two hidden version slots
// that no runtime binding declares, and the derived spelling could not adopt
// its physical output names. A body that spells its projection names every
// column it emits and is never declined here.
//
// The pseudo-column is the one of VERSION type: a REAL column a table declares
// under that name (real-column-wins; `"__ROW_VERSION" STRING`) is star-visible
// and is not it, so the name alone does not decide.
func exactStarRowCarriesAnEphemeral(innerSQ *selectQuery, src semantic.ScopeSource) bool {
	if innerSQ == nil || projectionOutputNames(innerSQ) != nil || src.Table == nil {
		return false
	}
	isPseudo := func(c semantic.Column) bool {
		return c.Id.Name() == values.PseudoFieldRowVersion && c.Type == "VERSION"
	}
	for _, c := range src.Table.Columns() {
		if isPseudo(c) {
			return true
		}
	}
	for _, c := range src.FlowedColumns {
		if isPseudo(c) {
			return true
		}
	}
	return false
}
