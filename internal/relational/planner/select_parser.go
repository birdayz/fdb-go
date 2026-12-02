// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"database/sql/driver"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// Parse-tree → selectQuery extraction.
//
// extractFromSimpleTable is the main entrypoint: an ANTLR
// SimpleTableContext walks out into a selectQuery describing every
// piece the executor needs (projection columns + aliases + computed
// expressions, FROM table / derived query, JOIN clauses, WHERE /
// HAVING predicates, GROUP BY keys + expressions, ORDER BY clauses
// including expression ORDER BY, LIMIT / OFFSET, DISTINCT, the
// count-star fast path, and aggregate columns — both bare in the
// SELECT list and harvested out of HAVING / ORDER BY).
//
// Supporting types + helpers live here too:
//   selectQuery / joinClause / orderByClause / aggSelectCol
//   extractSelectParts / extractFromQueryTerm
//   checkCountStar / extractAggFunc / extractAwfFields
//   columnNameFromExpr / selectExprToColumnName
//   exprReferencesColumn / harvestAggregates
//   aggColFromAwf / extractJoinClause / orderByLess
//
// Destined for internal/relational/query/visitors/ per RFC 021
// Phase 1c. Phase 2 Cascades subsumes this into Logical* expression
// builders.

// groupKeyRef is one GROUP BY key as the parse tree stated it. A bare column
// carries bare/qualifier segments (qualification is FullId SEGMENT COUNT,
// never a dot scan of display); an expression key carries expr (evaluated per
// row) with display as its canonical rendering and empty bare.
type groupKeyRef struct {
	bound     values.Value // exact source attribute selected by positional star expansion
	display   string       // canonical rendering — output naming / diagnostics only
	bare      string       // last segment of a bare column ref; "" for expressions
	qualifier string       // leading segment(s) of a qualified bare ref; "" otherwise
	qualified bool         // parse-tree segment count > 1
	// segs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). It is what RESOLUTION consumes; qualifier is a rendering and
	// cannot express where one segment ends and the next begins.
	segs []string
	expr antlrgen.IExpressionContext
	// element is the SELECT element a positional key names (GROUP BY n); nil for
	// every other key. A star element is the one the position expanded from.
	element antlrgen.ISelectElementContext
}

// groupKeyRefDisplays renders the parser keys' display names for name-only
// consumers (the ORDER-BY visitor's key membership).
func groupKeyRefDisplays(keys []groupKeyRef) []string {
	if keys == nil {
		return nil
	}
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.display
	}
	return out
}

// logicalGroupKeys converts the parser's structured keys to the logical IR's
// — same segments, no re-parse anywhere in between.
func logicalGroupKeys(keys []groupKeyRef) []logical.GroupKey {
	if keys == nil {
		return nil
	}
	out := make([]logical.GroupKey, len(keys))
	for i, k := range keys {
		out[i] = logical.GroupKey{
			Display:   k.display,
			Value:     k.bound,
			Bare:      k.bare,
			Qualifier: k.qualifier,
			Qualified: k.qualified,
			Segs:      k.segs,
		}
	}
	return out
}

// stripGroupKeyLeadingSegments rebuilds a group key whose DISPLAY has had a
// single-source table/alias prefix baked away, keeping the reference structured.
//
// The naive rebuild — `GroupKey{Display: stripped, Bare: stripped}` — makes one
// "bare" segment out of everything that survived the strip. For a flat key
// (`A.ID` -> `ID`) that is exact. For a key that DESCENDS into a struct
// (`A.R.V.Z` -> `R.V.Z`) it is a dotted string in the field RFC-197 exists to
// keep single-segment: resolution then asks for a column literally named
// "R.V.Z", and key identity (groupKeysEquivalent) compares the whole dotted
// blob, so `GROUP BY r.v.z, s.v.z` under two aliases would present as one
// repeated key and take a duplicate-key 42702 that Java does not take.
//
// So the strip is performed on the SEGMENTS when the reference has them and its
// leading segments are what the prefix named: the alias segments are dropped
// (one for an alias, two for a table named by its template-qualified
// identifier, `T.W.ID` -> `ID`) and the remaining segments re-derive
// Bare/Qualifier/Qualified. A reference whose
// segments do NOT account for the strip had no such qualifier, whatever its text
// looks like, and is returned unchanged: the caller's prefix test reads the
// display TEXT, and a single quoted identifier that happens to begin with the
// table's name and a dot (`"foo.tableA.A2"` in `FROM "foo.tableA"`,
// valid-identifiers.yamsql) matches it while naming a column of its own. Only a
// key without segments (an expression) keeps the flat rebuild.
func stripGroupKeyLeadingSegments(k logical.GroupKey, stripped string) logical.GroupKey {
	for n := 1; n < len(k.Segs); n++ {
		if !unicode15.EqualFold(strings.Join(k.Segs[n:], "."), stripped) {
			continue
		}
		rest := k.Segs[n:]
		out := logical.GroupKey{
			Display:   stripped,
			Value:     k.Value,
			Bare:      rest[len(rest)-1],
			Qualified: len(rest) > 1,
			Segs:      rest,
		}
		if len(rest) > 1 {
			out.Qualifier = strings.Join(rest[:len(rest)-1], ".")
		}
		return out
	}
	if len(k.Segs) > 0 {
		return k
	}
	// No segments to consult: the single-source prefix was baked away from the
	// text, and the key is BARE from here on.
	return logical.GroupKey{Display: stripped, Bare: stripped, Value: k.Value}
}

// selectQuery holds the parsed components of a SELECT statement.
type selectQuery struct {
	resolvedSource logical.ScanSource
	bindings       *bindingAllocator
	// selectClassification holds all SELECT-list, GROUP BY, HAVING,
	// ORDER BY, and aggregate classification fields. Embedded so that
	// sq.projItems, sq.aggCols, etc. continue to work as before.
	selectClassification

	// enclosingScope is the lexical row environment of this query block.
	// FROM sources are added to a child, never merged into this parent.
	enclosingScope *semantic.Scope

	tableName          string
	tableAlias         string // alias or tableName if no alias given
	tableAliasExplicit bool
	// tableAtAlias is the primary FROM item's `AT` ordinal alias. It is valid
	// only when the item is a correlated array path (primaryIsCorrelatedUnnest);
	// on a table or CTE it is Java's WRONG_OBJECT_TYPE (rejectPrimaryAtOnTable).
	tableAtAlias string
	bindingID    string // runtime source identity, separate from the SQL alias
	// sourceSegments preserves the primary FROM source's identifier segments.
	// Most primary sources are catalog tables, but an EXISTS subquery may use a
	// correlated array field (`FROM R.TAGS AS E`). Keeping the parse-tree
	// segments lets the catalog-aware planner distinguish that field access
	// from a template-qualified table without re-splitting display text.
	sourceSegments []string
	// tableNamePath is the name SQL references the primary source by when it
	// is an unaliased table qualified by its schema template (`FROM T.W`),
	// recorded where the qualifier is stripped from tableName, alias and
	// sourceSegments: the whole identifier, as Java names the operator, so
	// `T.W.col` qualifies its columns and `W.col` does not
	// (semantic.ScopeSource.NamePath). Nil otherwise.
	tableNamePath []string
	// qualifiedSources is set when normalizeQualifiedSelectSources stripped the
	// schema template off a FROM source's table name.
	qualifiedSources bool
	whereExpr        antlrgen.IWhereExprContext
	// resolvesToTable is the catalog's table test (newUnnestTableResolver)
	// when a catalog-aware planner builds this block through the text builder
	// (buildLogicalPlanForSelect), so the builder classifies a dotted FROM item
	// exactly as the visitor did. Nil in the metadata-free builder.
	resolvesToTable tableResolver
	// catalogAwareInnerPlan carries the PRIMARY derived source's catalog-aware
	// inner plan across the fromSource bridge — see fromSource's field.
	catalogAwareInnerPlan logical.LogicalOperator
	// limit < 0 means no limit.
	limit int64
	// offset >= 0 means skip that many rows after sort/group (OFFSET n).
	offset int64
	// joins describes JOIN clauses (nil = no joins).
	joins []joinClause
	// joinNodes are the joins of the built FROM operator, innermost first: the
	// handle of joins[i] is joinNodes[i], recorded where the builder makes it.
	joinNodes []*logical.LogicalJoin
	// tableQualifierAliases is the exact, query-local exception to
	// alias-hides-table-name resolution. A key is a FROM correlation alias that
	// also spelled the qualifier (the schema template's name) of a later real table
	// (`FROM PA AS s, s.PB AS B`). Java resolves the later source table-first and
	// still lets `PA.ID` address the earlier PA source. The marker is captured
	// before schema normalization erases `s.PB`'s leading segment.
	tableQualifierAliases map[string]bool
	// derivedQuery is non-nil when the FROM clause is a subquery (derived table).
	// When set, tableName holds the alias; the query is materialized at execution time.
	derivedQuery antlrgen.IQueryContext
	// inlineValues carries the parse-tree leaf for a literal VALUES table or a
	// built-in table function (range).
	inlineValues antlrgen.ITableSourceItemContext
	// tableItem is the parse-tree item the primary FROM source was parsed from.
	// The planner rewrites the source's name fields after parsing (the template
	// qualifier, an enclosing alias), never the item, so the block pairing reads
	// the source from it.
	tableItem antlrgen.ITableSourceItemContext
}

type orderByClause struct {
	colName   string
	ascending bool
	// bare/qualifier/qualified: parse-tree segments of a plain column
	// reference item (splitColumnRef); zero values for positional and
	// expression items. Qualification is FullId SEGMENT COUNT, never a dot
	// scan of colName.
	bare      string
	qualifier string
	qualified bool
	// segs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). It is what RESOLUTION consumes; qualifier is a rendering and
	// cannot express where one segment ends and the next begins.
	segs []string
	// bareRef: the ORDER BY item is a plain ONE-segment column reference —
	// the only shape SQL binds to an output alias. False for qualified
	// references (`d.x`), aggregates, and computed expressions, whose
	// canonical renderings may collide with a delimited alias; alias-
	// binding passes require bareRef.
	bareRef bool
	// pos is the 1-indexed SELECT-list position for a POSITIONAL key
	// (`ORDER BY 1`); 0 = not positional. A positional key IS an output
	// ordinal by SQL definition — carrying it (instead of only the
	// name-resolved text) lets a UNION lift bind the key to the union
	// OUTPUT slot: the text resolves against the RIGHT leg's spelling and
	// then fails name-validation against the LEFT leg when the legs spell
	// that position differently (RFC-180, union_with_aggregate).
	pos int
	// nullsFirst overrides the Java-default NULL ordering when the user
	// specifies NULLS FIRST / NULLS LAST explicitly. nil = use the
	// direction-implied default (ASC → NULLS FIRST, DESC → NULLS LAST,
	// per ParseHelpers.isNullsLast). true = NULLS FIRST, false =
	// NULLS LAST.
	nullsFirst *bool
	// expr is non-nil for ORDER BY on a non-trivial expression (e.g.
	// `ORDER BY UPPER(name)`, `ORDER BY price * qty`). When set, colName is
	// empty and the expression is evaluated per row at sort time. Only the
	// CTE and JOIN paths (which retain map rows) honor this; the proto /
	// single-table scan path still requires a column/aggregate name.
	expr antlrgen.IExpressionContext
	// rawExpr always holds the original IExpressionContext for the ORDER BY
	// item, even when colName is populated. Used by post-parse passes that
	// need to inspect the expression (e.g. harvesting aggregates from
	// `ORDER BY SUM(v)` where colName resolved to "SUM(v)" and expr was
	// left nil because the expression was a bare aggregate).
	rawExpr antlrgen.IExpressionContext
}

// orderByLess returns true iff value `a` sorts before value `b` under the
// given ORDER BY clause, honouring explicit NULLS FIRST / NULLS LAST and
// falling back to the direction-implied default when unspecified. Returns
// false for equal values — the caller's outer loop advances to the next
// sort key.
func orderByLess(a, b driver.Value, ob orderByClause) (less, equal bool) {
	if a == nil && b == nil {
		return false, true
	}
	if a == nil || b == nil {
		nullsFirst := ob.ascending // Default: ASC → NULLS FIRST, DESC → NULLS LAST.
		if ob.nullsFirst != nil {
			nullsFirst = *ob.nullsFirst
		}
		if a == nil {
			return nullsFirst, false
		}
		return !nullsFirst, false
	}
	cmp := functions.CompareValues(a, b)
	if cmp == 0 {
		return false, true
	}
	if ob.ascending {
		return cmp < 0, false
	}
	return cmp > 0, false
}

// extractSelectParts navigates the parse tree of a SELECT statement.
// Supports SELECT [* | col, ...] FROM <table> [WHERE col = val]
//
//	[ORDER BY col [ASC|DESC], ...] [LIMIT n].
//
// Joins, subqueries, aliases, GROUP BY, HAVING, etc. are not supported.
func extractSelectParts(sel antlrgen.ISelectStatementContext) (*selectQuery, error) {
	query := sel.Query()
	if query == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation, "malformed SELECT statement")
	}
	body, ok := query.QueryExpressionBody().(*antlrgen.QueryTermDefaultContext)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported SELECT form %T; only simple SELECT FROM <table> is supported",
			query.QueryExpressionBody())
	}
	return extractFromQueryTerm(body)
}

func extractFromQueryTerm(body *antlrgen.QueryTermDefaultContext) (*selectQuery, error) {
	simpleTable, ok := body.QueryTerm().(*antlrgen.SimpleTableContext)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported query term %T; only simple SELECT FROM <table> is supported",
			body.QueryTerm())
	}
	return extractFromSimpleTable(simpleTable)
}

// projCol is one projected column: the name (the load-bearing OUTPUT label —
// every naming consumer reads it) plus the parse-tree reference segments for
// plain column items (zero values for computed/sentinel entries, and cleared
// by any rebase that rewrites the name to internal text — the group-key
// rule). RFC-180 F-3: consumers never re-parse the name.
type projCol struct {
	// sqlUnqualified preserves the source expression's SQL-name qualification
	// independently of the bound value's runtime correlation.
	sqlUnqualified bool
	// sqlAuthored carries a star-expanded column's semantic.Column.SQLAuthored:
	// its name was written by the statement, not read from a descriptor.
	sqlAuthored bool
	// bound is an attribute selected by star expansion, already tied to its
	// exact source and slot. Re-resolving its display label would wrongly
	// reject legal duplicate star outputs or bind a different source.
	bound     values.Value
	name      string
	bare      string
	qualifier string
	qualified bool
	// segs is the FULL ordered segment list of the reference (`a.n.sk` ->
	// [A N SK]). It is what RESOLUTION consumes; qualifier is a rendering and
	// cannot express where one segment ends and the next begins.
	segs []string
	// selectOrdinal is the immutable one-based SQL SELECT-list position. It
	// follows this item when it is reclassified into aggSelectCol.
	selectOrdinal int
}

// projColRef is the parse-tree segment triple for one projected column, stated
// against the name the builder actually emitted.
//
// The reconciliation is the point rather than a formality. The emitted name is
// not always projCol.name — the derived-table shell strips a `X.` qualifier
// prefix off the rendering — and a segment triple that describes a DIFFERENT
// string than the one downstream carries is worse than no triple at all: it
// would authorize a qualified reading of a name whose qualifier is gone. So the
// triple is only claimed Present when it demonstrably spells the emitted name;
// anything else reads as "not captured", which every consumer must already
// handle.
func projColRef(col projCol, rendered string) logical.ColumnRef {
	return logical.ColumnRefFor(col.bare, col.qualifier, col.qualified, rendered)
}

// selectClassification holds the classified SELECT-list elements,
// GROUP BY keys, HAVING expression, ORDER BY clauses, and all the
// reclassification/harvest results. It contains everything
// extractFromSimpleTable produces EXCEPT the FROM-derived fields
// (tableName, tableAlias, joins, derivedQuery, whereExpr) and the
// limit/offset fields.
//
// Embedded by selectQuery so the classification fields are promoted —
// code that reads sq.projItems, sq.aggCols, etc. works unchanged.
// PlanVisitor constructs a selectQuery directly from a
// selectClassification + fromSource without any bridge method.
type selectClassification struct {
	// block locates the block's AST when a build needs it, and bound is the
	// located block once its clauses are paired (ast_block.go).
	block *blockRef
	bound *boundBlock
	// aggBind is which column of aggCols each call of the block's aggregate was
	// built from, recorded where the aggregate is built and checked where its
	// operands are bound (agg_binding.go). Nil when no aggregate was built.
	aggBind     *aggBinding
	selectSlots []selectOutputSlot // identity and typed syntax of every expanded visible position, retained across aggregate reclassification
	// projItems is the explicit SELECT list, one item per output position.
	// nil = SELECT * or SELECT <qualifier>.* (and a list reclassified into
	// aggCols); an empty non-nil slice is an explicit zero-column list. Ignored
	// when countStar or aggCols non-empty.
	projItems []projItem
	// projQualifier is set when SELECT list is exactly `<qualifier>.*`.
	// Projection restricts to columns from the source whose alias (or
	// table name when no alias) equals projQualifier. Empty = SELECT *
	// (all sources) or explicit column list.
	projQualifier  string
	countStar      bool // true when SELECT list is exactly COUNT(*)
	countStarAlias string
	aggCols        []aggSelectCol
	distinct       bool // true when SELECT DISTINCT
	orderBy        []orderByClause
	// groupBy holds the GROUP BY keys (nil = no GROUP BY), each captured
	// STRUCTURALLY from the parse tree — the display text is a rendering,
	// never re-parsed (RFC-180 F-3).
	groupBy []groupKeyRef
	// groupByAliases maps UPPERCASE `GROUP BY col AS alias` alias names to
	// their index in groupBy. Used at parse time to resolve SELECT-list
	// references to a GROUP BY alias (`SELECT x FROM t GROUP BY col1 AS x`)
	// — the SELECT-list column gets rewritten to the underlying group-by
	// name with the alias preserved as the output column name. Nil = no
	// aliased GROUP BY entries.
	groupByAliases map[string]int
	// havingExpr is the HAVING clause expression (nil = no HAVING).
	havingExpr antlrgen.IExpressionContext
	// qualifyExpr is the QUALIFY clause expression (nil = no QUALIFY).
	// QUALIFY filters on window-function results — in this port it carries
	// the vector K-NN ROW_NUMBER() OVER (... ORDER BY <distance>) <= K
	// predicate, which lowers to a DistanceRank comparison.
	qualifyExpr antlrgen.IExpressionContext
	// qualifyAfterAggregate is the QUALIFY of an aggregated block that also
	// has a HAVING: Java conjoins QUALIFY with HAVING over the aggregate's
	// output (QueryVisitor.visitSimpleTable), so it is walked with havingExpr.
	// Without a HAVING it is havingExpr itself.
	qualifyAfterAggregate antlrgen.IExpressionContext
	// havingIsQualify: havingExpr is the block's QUALIFY (no HAVING was
	// written). Java checks HAVING alone against the grouping keys and
	// aggregates (generateGroupBy) and conjoins QUALIFY afterwards.
	havingIsQualify bool
	// postAggExprs is populated by the visitor's visitSelectGroupBy when
	// post-aggregation computed projections are emitted.
	postAggExprs []antlrgen.IExpressionContext
	// postSortStrip is populated by the visitor's visitSelectGroupBy when
	// non-visible aggregate columns need stripping after the Sort operator:
	// one slot per column of the aggregate-output Project deliberately emitted
	// after ORDER BY.
	postSortStrip []postSortStripSlot
	// postAggSlotCols is the aggregate output column each slot of the
	// post-aggregate projection was minted from, in slot order
	// (buildPostAggregateProjection skips hidden accumulators), for
	// recordProjectionNameAuthorship.
	postAggSlotCols []aggSelectCol
	// outputStrip is the qualifiers the block's build removed from the names of its
	// output slots and group keys, which an ORDER BY key is compared with.
	outputStrip sortStrip
}

// correlatedGroupColumnsToComputed moves each visible select-list column of a
// grouped block that reads an ENCLOSING block's source (isOuter over its
// parse-tree segments) from the grouping-key channel to the computed one. Such
// a column is a correlation, constant across the block's rows, so it is
// composable from the aggregate's output whatever the block groups by — the
// constantCorrelations arm of Java's SemanticAnalyzer.isComposableFrom, which
// generateGroupBy asks of every output expression (LogicalOperator.java:436-
// 439) — and it is evaluated above the aggregate as any correlated expression
// is. Read as a grouping key it has no native slot, and a bare reference that
// matches no key must not bind one. slots are the classifier's output slots
// (selectOutputSlots over the same expander), which selectOrdinal indexes.
func correlatedGroupColumnsToComputed(cls *selectClassification, slots []selectOutputSlot, isOuter func(segs []string) bool) {
	for i := range cls.aggCols {
		ac := &cls.aggCols[i]
		if !ac.visible || ac.groupCol == "" || ac.groupColValue != nil || ac.outExpr != nil || ac.aggFunc != "" ||
			ac.selectOrdinal < 1 || ac.selectOrdinal > len(slots) || !isOuter(ac.groupColSegs) {
			continue
		}
		e, ok := slots[ac.selectOrdinal-1].element.(*antlrgen.SelectExpressionElementContext)
		if !ok || slots[ac.selectOrdinal-1].column != nil {
			continue
		}
		ac.outExpr = e.Expression()
		ac.groupCol, ac.groupColBare, ac.groupColQualifier, ac.groupColQualified, ac.groupColSegs = "", "", "", false, nil
	}
}

// selectQueryFromClassification builds a selectQuery from the
// classification and the FROM-derived fields. The classification is
// embedded by value (slices share backing arrays).
func selectQueryFromClassification(cls *selectClassification, fs *fromSource) *selectQuery {
	sq := &selectQuery{
		selectClassification: *cls,
		limit:                -1,
	}
	if fs != nil {
		sq.enclosingScope = fs.enclosingScope
		sq.bindings = fs.bindings
		sq.tableName = fs.tableName
		sq.tableAlias = fs.tableAlias
		sq.tableAliasExplicit = fs.tableAliasExplicit
		sq.tableAtAlias = fs.tableAtAlias
		sq.bindingID = fs.bindingID
		sq.sourceSegments = fs.sourceSegments
		sq.tableNamePath = fs.tableNamePath
		sq.resolvedSource = fs.resolvedSource
		sq.joins = fs.joins
		sq.joinNodes = fs.joinNodes
		sq.derivedQuery = fs.derivedQuery
		sq.inlineValues = fs.inlineValues
		sq.tableItem = fs.tableItem
		sq.whereExpr = fs.whereExpr
		sq.catalogAwareInnerPlan = fs.catalogAwareInnerPlan
	}
	return sq
}

// starExpander returns the columns a SELECT-list star expands to, in FROM
// order, for one qualifier ("" = the bare `*`). ok=false means the sources'
// columns are not knowable here — deliberately distinct from an empty slice,
// because "expands to nothing" and "cannot be expanded" need opposite handling
// and collapse onto the same value otherwise.
type starExpander func(qualifier string) ([]projCol, bool)

// selectListHasStar asks the typed SELECT list whether any element is a star,
// `*` or `qualifier.*`.
func selectListHasStar(simpleTable *antlrgen.SimpleTableContext) bool {
	if simpleTable.SelectElements() == nil {
		return false
	}
	for _, element := range simpleTable.SelectElements().AllSelectElement() {
		switch element.(type) {
		case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
			return true
		}
	}
	return false
}

// hasMixedSelectStar asks the typed SELECT list whether classification may need
// visible star attributes alongside aggregate expressions.
func hasMixedSelectStar(simpleTable *antlrgen.SimpleTableContext) bool {
	if simpleTable.SelectElements() == nil {
		return false
	}
	elements := simpleTable.SelectElements().AllSelectElement()
	if len(elements) < 2 {
		return false
	}
	for _, element := range elements {
		switch element.(type) {
		case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
			return true
		}
	}
	return false
}

// selectOutputSlot is a visible SELECT position before aggregate classification.
// Expanded stars retain their bound source attribute; authored expressions retain
// their typed syntax. Ordinals address this list, never the unexpanded syntax.
type selectOutputSlot struct {
	element     antlrgen.ISelectElementContext
	column      *projCol
	name, alias string
	// source is the SELECT element the position came from: the element itself, or
	// the star an expanded column came from (element is nil for those).
	source antlrgen.ISelectElementContext
}

func selectOutputSlots(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) []selectOutputSlot {
	var slots []selectOutputSlot
	if simpleTable.SelectElements() == nil {
		return slots
	}
	for _, element := range simpleTable.SelectElements().AllSelectElement() {
		slot := selectOutputSlot{element: element, source: element}
		qualifier, star := "", false
		switch e := element.(type) {
		case *antlrgen.SelectStarElementContext:
			star = true
		case *antlrgen.SelectQualifierStarElementContext:
			if e.Uid() != nil {
				qualifier, star = functions.NormalizeIdentifier(e.Uid().GetText()), true
			}
		case *antlrgen.SelectExpressionElementContext:
			slot.alias = functions.SelectOutputAlias(e)
			name, err := columnNameFromExpr(e.Expression(), "SELECT expression")
			if err != nil {
				name = canonicalTextOf(e.Expression())
			}
			slot.name = name
		}
		if star && expandStar != nil {
			if columns, ok := expandStar(qualifier); ok {
				for _, col := range columns {
					slots = append(slots, selectOutputSlot{column: &col, name: col.name, alias: col.bare, source: element})
				}
				continue
			}
		}
		// Parse-only callers without exact source attributes retain their star
		// placeholder. They cannot validate its positional width.
		slots = append(slots, slot)
	}
	return slots
}

func extractFromSimpleTable(simpleTable *antlrgen.SimpleTableContext) (*selectQuery, error) {
	return extractFromSimpleTableWithStar(simpleTable, nil)
}

// extractFromSimpleTableWithStar is extractFromSimpleTable with a star
// expander. The parameterless form is the parse-only callers, which hold no
// metadata and therefore cannot expand a star under GROUP BY; they get the
// asserted refusal in classifySelectElements rather than a silent GROUP BY drop.
func extractFromSimpleTableWithStar(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectQuery, error) {
	// FROM is parsed FIRST because the star expander is derived from it: the
	// SELECT list cannot be classified until the star's columns are known.
	fs, err := parseFromSource(simpleTable)
	if err != nil {
		return nil, err
	}

	cls, err := classifySelectElements(simpleTable, expandStar)
	if err != nil {
		return nil, err
	}

	sq := selectQueryFromClassification(cls, fs)
	// Capture LIMIT/OFFSET. The selectQuery path (union branches, derived
	// tables) builds via buildLogicalPlanForSelect, which reads sq.limit/
	// sq.offset — unlike the live VisitSimpleTable path which reads the
	// clause directly. Without this a per-branch UNION LIMIT is silently
	// dropped (RFC-128 §4.7).
	var limitErr error
	if sq.limit, sq.offset, limitErr = parseLimitClause(simpleTable); limitErr != nil {
		return nil, limitErr
	}
	return sq, nil
}
