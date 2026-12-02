// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// joinType enumerates the join flavours; threaded through to the
// Cascades JOIN logical builder for LEFT/RIGHT/FULL null-padding.
type joinType int

const (
	joinTypeInner joinType = iota
	joinTypeLeft
	joinTypeRight
	joinTypeFull // FULL OUTER JOIN (Go-only extension)
)

// joinClause describes a single JOIN part in a SELECT query.
type joinClause struct {
	resolvedSource logical.ScanSource
	tableName      string
	joinType       joinType
	alias          string
	aliasExplicit  bool
	onExpr         antlrgen.IExpressionContext
	// usingUids is the parsed `USING (col, ...)` column list, set when the
	// JOIN used USING-syntax instead of ON. The equivalent ON predicate is
	// synthesized in extractFromSimpleTable (after the left source alias is
	// known) into onExpr; usingUids is cleared once synthesized.
	usingUids antlrgen.IUidListContext
	// usingHiddenCols retains the USING column names (UPPER-folded,
	// quote-stripped) after the ON synthesis clears usingUids. This
	// join's RIGHT side hides these columns: Java marks the right copy
	// hidden (QueryVisitor.resolveJoinUsingClause → Expression.asHidden)
	// so star expansion drops it and an unqualified reference resolves
	// the left copy.
	usingHiddenCols []string
	// usingColTexts retains the USING columns as WRITTEN (quotes intact), in
	// order, so retargetUsingJoins can re-synthesize the ON predicate against
	// the correct owner. usingHiddenCols cannot serve: it is UPPER-folded and
	// quote-stripped, and splicing that back into SQL text would re-normalize a
	// quoted-DDL column.
	usingColTexts []string
	// segments preserves the un-flattened uid segments of the source's
	// dotted name (`FullId().AllUid()`, quote-stripped). For a single-name
	// table source it is `[name]`; for a correlated array source
	// `outer.arr` it is `["OUTER", "ARR"]`. The translator classifies a
	// comma source as a LATERAL UNNEST (vs a table) by resolving segment 0
	// against the in-scope source aliases — it MUST NOT re-split tableName,
	// which is a lossy `strings.Join` of these segments — no
	// text-heuristic re-split. RFC-142 R5.
	segments []string
	// namePath is selectQuery.tableNamePath for a join leg.
	namePath []string
	// atAlias is the `AT atAlias` ordinal alias of a lateral array unnest
	// (`FROM t, t.arr AS x AT ord`), empty when absent. Its presence makes
	// the Explode produce 1-based ordinals (WITH ORDINALITY). Carried
	// through for the translator to bind; the parser no longer rejects AT.
	atAlias string
	// fromComma is true when this entry is a COMMA-separated FROM source
	// (`FROM t, x`), false when it is produced by extractJoinClause from an
	// explicit JOIN part (`... INNER/LEFT/RIGHT/FULL JOIN x ...`). A comma
	// source and an explicit INNER join's source may be a lateral array unnest
	// (unnestCandidateShape); an OUTER join's may not. RFC-142 R5.
	fromComma bool
	// derivedQuery is set when the join's right-hand source is a
	// subquery (`... , (SELECT ...) AS x` or `INNER JOIN (SELECT ...)
	// AS x ON ...`). The dispatcher materializes the subquery as a
	// CTE keyed by `alias` before the join executor runs, mirroring
	// the first-source derived-table handling.
	derivedQuery antlrgen.IQueryContext
	// inlineValues is the literal-table / table-function source for this leg.
	inlineValues antlrgen.ITableSourceItemContext
	// item is the parse-tree item the leg was parsed from; see selectQuery.tableItem.
	item antlrgen.ITableSourceItemContext
	// bindingID is the leg's binding correlation name when its alias
	// DUPLICATES an earlier FROM leg's at the same level; empty when the
	// alias itself binds (every non-duplicate leg — zero change for
	// non-duplicate queries). Java mints CorrelationIdentifier.uniqueId for
	// EVERY quantifier and keeps the SQL alias as a display qualifier only
	// (LogicalOperator.newNamedOperator); Go mints only
	// where collision forces it. Minted DETERMINISTICALLY from the leg's
	// FROM position (`Q$DUPN`, N = the leg's 1-based join ordinal; fold-stable upper form) so two
	// plannings of the same query produce identical correlation ids (the
	// stablePlanHash determinism lesson — never an atomic counter).
	// Assigned ONCE by assignFromLegBindingIDs (the single mint authority);
	// consumers READ it, never re-derive it from the alias. The logical
	// builders carry it (LogicalScan/LogicalCTE/LogicalUnnest.Binding); the
	// semantic-scope builders read it too.
	bindingID string
	// catalogAwareInnerPlan is set by the catalog-aware builder when
	// it pre-builds the derived table's inner plan with upgraded
	// predicates. When non-nil, buildLogicalPlanForSelect uses this
	// instead of calling buildLogicalPlanForSelect recursively.
	catalogAwareInnerPlan logical.LogicalOperator
}

// fromSource holds the parsed FROM-clause metadata: table name, alias,
// derived-query reference, JOIN clauses, and WHERE expression. Extracted
// from ANTLR by parseFromSource so both extractFromSimpleTable (which
// needs it for selectQuery assembly) and PlanVisitor.visitFrom (which
// builds the operator tree directly from ANTLR) share a single parsing
// path.
type fromSource struct {
	resolvedSource     logical.ScanSource
	bindings           *bindingAllocator
	enclosingScope     *semantic.Scope
	tableName          string
	tableAlias         string
	tableAliasExplicit bool
	tableAtAlias       string // selectQuery.tableAtAlias
	bindingID          string // carried unchanged into semantic scopes and logical sources
	sourceSegments     []string
	tableNamePath      []string // selectQuery.tableNamePath
	derivedQuery       antlrgen.IQueryContext
	inlineValues       antlrgen.ITableSourceItemContext
	tableItem          antlrgen.ITableSourceItemContext // selectQuery.tableItem
	joins              []joinClause
	whereExpr          antlrgen.IWhereExprContext
	// catalogAwareInnerPlan is the PRIMARY derived source's inner plan, built
	// through the catalog-aware path — the exact twin of
	// joinClause.catalogAwareInnerPlan, which has carried the same thing for
	// derived JOIN legs all along. Without it the text-only builder would take the
	// primary source's body alone, with resolved Values on none of its projections.
	catalogAwareInnerPlan logical.LogicalOperator
	// joinNodes are the joins of the built FROM operator, innermost first: the
	// handle of joins[i] is joinNodes[i].
	joinNodes []*logical.LogicalJoin
}

// inlineValuesCarrierAlias returns the authored inline-table alias, or a
// deterministic private correlation when the optional definition is absent.
// It is parser metadata only: output column names remain in the carried parse
// node and are interpreted by the semantic builder in a later chunk.
func inlineValuesCarrierAlias(item antlrgen.ITableSourceItemContext, position int) string {
	switch item := item.(type) {
	case *antlrgen.InlineTableItemContext:
		if definition := item.InlineTableDefinition(); definition != nil && definition.TableName() != nil {
			if alias := functions.FullIdToName(definition.TableName().FullId()); alias != "" {
				return alias
			}
		}
	case *antlrgen.TableValuedFunctionContext:
		if item.GetAlias() != nil {
			return functions.NormalizeIdentifier(item.GetAlias().GetText())
		}
	}
	return fmt.Sprintf("Q$INLINE_VALUES%d", position)
}

func isInlineSourceItem(item antlrgen.ITableSourceItemContext) bool {
	switch item.(type) {
	case *antlrgen.InlineTableItemContext, *antlrgen.TableValuedFunctionContext:
		return true
	}
	return false
}

// uidSegments returns the quote-stripped uid segments of a table name's
// FullId. `"OUTER"."ARR"` → ["OUTER","ARR"]. Preserved un-flattened on the
// carried FROM source so the translator can resolve a comma source
// segment-by-segment against the scope without re-splitting a joined string
// — no text-heuristic re-split. RFC-142.
func uidSegments(tableName antlrgen.ITableNameContext) []string {
	return fullIDSegments(tableName.FullId())
}

func fullIDSegments(id antlrgen.IFullIdContext) []string {
	uids := id.AllUid()
	parts := make([]string, len(uids))
	for i, u := range uids {
		parts[i] = functions.NormalizeIdentifier(u.GetText())
	}
	return parts
}

// assignFromLegBindingIDs mints the per-leg binding correlation ids for
// duplicate FROM-source aliases.
// The FIRST leg under an alias binds the alias itself; each LATER duplicate
// mints the deterministic position-keyed `Q$DUPN` (N = the leg's 1-based
// position in the joins slice — the primary source is position 0 and, being
// first, never a duplicate). Aliases fold upper-case, matching the FROM-walk
// dup check's seen map. Comma sources that later classify as lateral unnests
// participate like any other leg: a duplicate unnest AS/AT alias is REJECTED
// outright (RFC-142), so a minted id for one is inert.
//
// A mint candidate is collision-checked against the FULL leg-key namespace:
// a QUOTED user alias can spell a mint-shaped name (`AS "Q$DUP1"` — the
// lexer admits `$` in quoted identifiers), and an unchecked mint would make
// two legs' correlations indistinguishable, the exact class the mint
// dissolves. Java's quantifier ids are unforgeable from SQL; the
// deterministic mint bumps with `$` suffixes instead (still a pure function
// of the query's leg keys — no randomness, no counter).
//
// This assigns same-level duplicate identities during parsing. The visitor
// finalizes nested derived identities against the enclosing scope before any
// resolution. Logical and semantic builders then consume the carried identity;
// neither may re-derive it from the SQL alias.
func assignFromLegBindingIDs(fs *fromSource) {
	// A default qualified table alias and a default array element alias both
	// name the final identifier. Explicit aliases are literal, even when their
	// spelling equals the rendered source path. Capture, do not infer, that fact.
	effective := func(alias, table string, path []string, explicit bool) string {
		if !explicit && (alias == "" || alias == table) && len(path) > 0 {
			return unicode15.ToUpperString(path[len(path)-1])
		}
		if alias != "" {
			return unicode15.ToUpperString(alias)
		}
		return unicode15.ToUpperString(table)
	}
	keys := make([]string, 1+len(fs.joins))
	keys[0] = effective(fs.tableAlias, fs.tableName, fs.sourceSegments, fs.tableAliasExplicit)
	for i, j := range fs.joins {
		keys[i+1] = effective(j.alias, j.tableName, j.segments, j.aliasExplicit)
	}
	// Reserve the complete final namespace before minting, including later
	// implicit aliases and quoted names that resemble generated identifiers.
	taken := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		taken[key] = struct{}{}
	}
	seen := map[string]struct{}{keys[0]: {}}
	for i := range fs.joins {
		j := &fs.joins[i]
		k := keys[i+1]
		if _, dup := seen[k]; dup {
			id := fmt.Sprintf("Q$DUP%d", i+1)
			for {
				if _, forged := taken[id]; !forged {
					break
				}
				id += "$"
			}
			j.bindingID = id
			taken[id] = struct{}{}
			continue
		}
		seen[k] = struct{}{}
	}
}

// parseFromSource walks the FROM clause of a SimpleTableContext and
// returns the parsed source metadata. Returns an error for unsupported
// shapes (CROSS JOIN on extras, etc.). An absent FROM has an empty
// source, which the logical builder lowers as a singleton. This is the
// single source of truth for FROM parsing — both extractFromSimpleTable
// and PlanVisitor.visitFrom delegate here.
func parseFromSource(simpleTable *antlrgen.SimpleTableContext) (*fromSource, error) {
	fs, err := parseFromSourceItems(simpleTable)
	if err != nil {
		return nil, err
	}
	if from := simpleTable.FromClause(); from != nil {
		if base, ok := from.TableSources().AllTableSource()[0].(*antlrgen.TableSourceBaseContext); ok {
			fs.tableItem = base.TableSourceItem()
		}
	}
	return fs, nil
}

func parseFromSourceItems(simpleTable *antlrgen.SimpleTableContext) (*fromSource, error) {
	fromClause := simpleTable.FromClause()
	if fromClause == nil {
		return &fromSource{}, nil
	}

	sources := fromClause.TableSources()
	if sources == nil || len(sources.AllTableSource()) == 0 {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation,
			"FROM clause missing table source")
	}
	srcBase, ok := sources.AllTableSource()[0].(*antlrgen.TableSourceBaseContext)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported table source %T", sources.AllTableSource()[0])
	}
	// Additional comma-separated sources become implicit cross joins; the
	// WHERE clause supplies any join predicate.
	extraCrossJoins, err := parseExtraCrossJoins(sources.AllTableSource()[1:])
	if err != nil {
		return nil, err
	}
	// Resolve FROM source: derived table `FROM (SELECT ...) AS alias` or
	// a plain atom table.
	if subItem, isSub := srcBase.TableSourceItem().(*antlrgen.SubqueryTableItemContext); isSub {
		return parseDerivedFromSource(subItem, srcBase, fromClause, extraCrossJoins)
	}

	if inlineItem := srcBase.TableSourceItem(); isInlineSourceItem(inlineItem) {
		return parseInlineFromSource(inlineItem, srcBase, fromClause, extraCrossJoins)
	}

	return parseAtomFromSource(srcBase, fromClause, extraCrossJoins)
}

// parseExtraCrossJoins turns the comma-separated sources after the first into
// implicit cross joins, each followed by its own JOIN parts.
func parseExtraCrossJoins(extras []antlrgen.ITableSourceContext) ([]joinClause, error) {
	var extraCrossJoins []joinClause
	for _, extra := range extras {
		eb, isBase := extra.(*antlrgen.TableSourceBaseContext)
		if !isBase {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"unsupported extra table source %T", extra)
		}
		var err error
		extraCrossJoins, err = appendCommaSource(extraCrossJoins, eb)
		if err != nil {
			return nil, err
		}
	}
	return extraCrossJoins, nil
}

// appendCommaSource appends one comma source and its own JOIN parts.
func appendCommaSource(extraCrossJoins []joinClause, eb *antlrgen.TableSourceBaseContext) ([]joinClause, error) {
	// A comma source's own JOINs (`FROM a, b JOIN c ON …`) follow it, left
	// to right, each ON seeing every source before it, as Java's
	// fragment does: a × (b ⋈ c) is (a × b) ⋈ c for an INNER or LEFT
	// join. A RIGHT or FULL join there would preserve rows the flattened
	// order cannot, so it stays refused.
	groupStart := len(extraCrossJoins)
	switch item := eb.TableSourceItem().(type) {
	case *antlrgen.AtomTableItemContext:
		// A comma source may be a LATERAL ARRAY UNNEST (`FROM t, t.arr AS x
		// [AT ord]`) or a plain table cross-join. The parser carries the
		// un-flattened uid segments + the AT alias through; the translator
		// classifies (segment 0 = an in-scope source alias whose record type
		// has an array field named by the remaining segments → unnest, else
		// table). AT is NOT rejected here — the translator binds it for the
		// unnest case and rejects it (WRONG_OBJECT_TYPE) for the table case.
		// RFC-142.
		parts := uidSegments(item.TableName())
		tblName := strings.Join(parts, ".")
		alias := tblName
		// Use GetAlias() so implicit aliases (`FROM a, b alias`) parse.
		if item.GetAlias() != nil {
			alias = functions.NormalizeIdentifier(item.GetAlias().GetText())
		}
		extraCrossJoins = append(extraCrossJoins, joinClause{
			tableName:     tblName,
			joinType:      joinTypeInner,
			alias:         alias,
			aliasExplicit: item.GetAlias() != nil,
			onExpr:        nil,
			segments:      parts,
			atAlias:       atAliasOf(item),
			fromComma:     true,
			item:          item,
		})
	case *antlrgen.SubqueryTableItemContext:
		alias := ""
		if item.GetAlias() != nil {
			alias = functions.NormalizeIdentifier(item.GetAlias().GetText())
		}
		if alias == "" {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation,
				"derived table in FROM must have an alias")
		}
		extraCrossJoins = append(extraCrossJoins, joinClause{
			tableName:    alias,
			joinType:     joinTypeInner,
			alias:        alias,
			onExpr:       nil,
			derivedQuery: item.Query(),
			fromComma:    true,
			item:         item,
		})
	case *antlrgen.InlineTableItemContext, *antlrgen.TableValuedFunctionContext:
		alias := inlineValuesCarrierAlias(item, len(extraCrossJoins)+1)
		extraCrossJoins = append(extraCrossJoins, joinClause{
			tableName:    alias,
			joinType:     joinTypeInner,
			alias:        alias,
			inlineValues: item,
			fromComma:    true,
			item:         item,
		})
	default:
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"FROM: comma-separated sources must be plain table names, got %T",
			eb.TableSourceItem())
	}
	if len(eb.AllJoinPart()) > 0 {
		parts, err := parseJoinParts(eb, extraCrossJoins[groupStart].alias)
		if err != nil {
			return nil, err
		}
		for _, jc := range parts {
			if jc.joinType == joinTypeRight || jc.joinType == joinTypeFull {
				return nil, api.NewError(api.ErrCodeUnsupportedOperation,
					"a RIGHT or FULL JOIN on a comma-separated FROM source is not supported")
			}
		}
		extraCrossJoins = append(extraCrossJoins, parts...)
	}
	return extraCrossJoins, nil
}

// parseDerivedFromSource builds the fromSource of a derived-table primary.
func parseDerivedFromSource(subItem *antlrgen.SubqueryTableItemContext, srcBase *antlrgen.TableSourceBaseContext, fromClause antlrgen.IFromClauseContext, extraCrossJoins []joinClause) (*fromSource, error) {
	alias := ""
	if subItem.GetAlias() != nil {
		alias = functions.NormalizeIdentifier(subItem.GetAlias().GetText())
	}
	if alias == "" {
		return nil, api.NewError(api.ErrCodeUnsupportedOperation, "derived table in FROM must have an alias")
	}
	// A derived-table primary source can still be followed by explicit JOIN
	// clauses (`FROM (SELECT ...) x LEFT JOIN t ON ...`). Parse them here so
	// they are not silently dropped (no LEFT/RIGHT alias-promotion applies to
	// a derived primary).
	joins, jErr := parseJoinClauses(srcBase, alias, extraCrossJoins)
	if jErr != nil {
		return nil, jErr
	}
	fs := &fromSource{
		tableName:          alias,
		tableAlias:         alias,
		tableAliasExplicit: true,
		sourceSegments:     []string{alias},
		joins:              joins,
		whereExpr:          fromClause.WhereExpr(),
		derivedQuery:       subItem.Query(),
	}
	assignFromLegBindingIDs(fs)
	return fs, nil
}

// parseInlineFromSource builds the fromSource of an inline VALUES / table-valued
// function primary.
func parseInlineFromSource(inlineItem antlrgen.ITableSourceItemContext, srcBase *antlrgen.TableSourceBaseContext, fromClause antlrgen.IFromClauseContext, extraCrossJoins []joinClause) (*fromSource, error) {
	alias := inlineValuesCarrierAlias(inlineItem, 0)
	joins, jErr := parseJoinClauses(srcBase, alias, extraCrossJoins)
	if jErr != nil {
		return nil, jErr
	}
	fs := &fromSource{
		tableName:          alias,
		tableAlias:         alias,
		tableAliasExplicit: true,
		sourceSegments:     []string{alias},
		inlineValues:       inlineItem,
		joins:              joins,
		whereExpr:          fromClause.WhereExpr(),
	}
	assignFromLegBindingIDs(fs)
	return fs, nil
}

// parseAtomFromSource builds the fromSource of a plain table primary.
func parseAtomFromSource(srcBase *antlrgen.TableSourceBaseContext, fromClause antlrgen.IFromClauseContext, extraCrossJoins []joinClause) (*fromSource, error) {
	atomItem, ok := srcBase.TableSourceItem().(*antlrgen.AtomTableItemContext)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported table source item %T; only plain table names are supported",
			srcBase.TableSourceItem())
	}
	// Build table name from uid segments, stripping identifier quotes.
	// "INFORMATION_SCHEMA"."TABLES" → INFORMATION_SCHEMA.TABLES
	parts := uidSegments(atomItem.TableName())
	// Grammar is `tableName (AS? alias=uid)?` — AS optional, so an implicit
	// alias (`FROM Order o`) is read from GetAlias() rather than gated on AS.
	//
	// There used to be a repair here for a grammar ambiguity: LEFT and RIGHT
	// were alias-eligible, so `FROM a LEFT JOIN b` parsed as `FROM a AS LEFT
	// JOIN b` and the first InnerJoin had to be PROMOTED back to an outer join.
	// It was removed once the ambiguity was fixed at the source — the census
	//
	//	awk '/^keywordsCanBeId/,/^    ;/' RelationalParser.g4 |
	//	  grep -cowE 'LEFT|RIGHT|FULL'
	//
	// reports 0, so the parser cannot hand this code an alias spelling any of
	// them and the promotion could never fire. Repairing a misparse downstream
	// is the wrong layer anyway: it can only recover the FIRST join, and it
	// cannot tell `FROM a LEFT JOIN b` from a table genuinely aliased LEFT.
	//
	// If a clause keyword is ever readmitted to keywordsCanBeId, the fix is
	// there and not here. TestFDB_ClauseKeywordsAreNotSwallowedAsAliases holds
	// that line by ASSERTING each join type still parses as its CLAUSE, with
	// and without OUTER, so a readmission reddens rather than silently changing
	// answers. (It does not execute the census above — that is prose in the
	// test's header, and re-running it is a reader's job, not the test's.)
	leftAlias := ""
	if atomItem.GetAlias() != nil {
		leftAlias = functions.NormalizeIdentifier(atomItem.GetAlias().GetText())
	}
	if leftAlias == "" {
		leftAlias = strings.Join(parts, ".")
	}

	joins, jErr := parseJoinClauses(srcBase, leftAlias, extraCrossJoins)
	if jErr != nil {
		return nil, jErr
	}

	fs := &fromSource{
		tableName:          strings.Join(parts, "."),
		tableAlias:         leftAlias,
		tableAliasExplicit: atomItem.GetAlias() != nil,
		// A block's first FROM item may be a correlated array path, which
		// takes AT; whether it is one needs the catalog and the enclosing
		// scope, so the AT is carried and decided there (Java's generateAccess
		// refuses it only in its CTE/table/view/function branches).
		tableAtAlias:   atAliasOf(atomItem),
		sourceSegments: parts,
		joins:          joins,
		whereExpr:      fromClause.WhereExpr(),
	}
	assignFromLegBindingIDs(fs)
	return fs, nil
}
