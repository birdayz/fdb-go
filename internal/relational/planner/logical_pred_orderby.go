// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// orderByOutputAliasBinding classifies an ORDER BY key for the
// output-alias-precedence rule: bareIdent is true only when the RAW key is
// exactly a single-segment column reference (typed walk — columnNameFromExpr
// canonicalizes aggregate calls too, so `ORDER BY SUM(K)` must NOT match a
// quoted "SUM(K)" alias and thereby suppress a genuine ambiguity inside the
// aggregate's argument, review-caught); matches counts how many projection
// output columns bind the name (a presence-only check let duplicate aliases
// K, K bypass 42702 and silently sort by whichever the alias map kept last,
// review-caught). The precedence applies only when bareIdent && matches==1.
func orderByOutputAliasBinding(rawExpr antlrgen.IExpressionContext, sq *selectQuery, resolver *expr.Resolver) (bareIdent bool, matches int) {
	_, _, _, segments := splitColumnRef(rawExpr)
	if len(segments) != 1 {
		return false, 0
	}
	_, matches = selectOutputAliasPosition(rawExpr, orderByOutputAliasNames(sq, resolver))
	return true, matches
}

// orderByOutputAliasBindingAST is orderByOutputAliasBinding for the key's AST
// expression.
func orderByOutputAliasBindingAST(key ast.Expr, sq *selectQuery, resolver *expr.Resolver) (bareIdent bool, matches int) {
	_, _, _, segments := splitColumnRefAST(key)
	if len(segments) != 1 {
		return false, 0
	}
	_, matches = selectOutputAliasPositionAST(key, orderByOutputAliasNames(sq, resolver))
	return true, matches
}

// orderByOutputAliasNames preserves SQL identifier qualification, not result
// labels. Named sources qualify inherited attributes; unnamed sources do not.
// Grouped pull-up clears qualifiers from its visible output expressions.
func orderByOutputAliasNames(sq *selectQuery, resolver *expr.Resolver) []string {
	if len(sq.postSortStrip) > 0 {
		return postSortStripSQLNames(sq.postSortStrip)
	}
	if sq.countStar || len(sq.aggCols) > 0 {
		var names []string
		for _, ac := range visibleAggregateOutputColumns(sq.aggCols, sq.countStar, sq.countStarAlias) {
			names = append(names, aggregateOutputSQLName(ac))
		}
		return names
	}
	names := make([]string, len(sq.selectSlots))
	for i, slot := range sq.selectSlots {
		if slot.column != nil {
			if slot.column.sqlUnqualified {
				names[i] = slot.column.bare
			}
			continue
		}
		selected, authored := slot.element.(*antlrgen.SelectExpressionElementContext)
		if !authored {
			continue
		}
		if slot.alias != "" {
			names[i] = slot.alias
			continue
		}
		name, qualifier, qualified, segments := splitColumnRef(selected.Expression())
		if len(segments) == 0 || resolver == nil || resolver.Scope() == nil {
			continue
		}
		column, source, nested, err := resolver.Scope().ResolvePathNested(colRefIdentifiers(name, qualifier, qualified, segments))
		if err == nil && len(nested) == 0 && (source.UnqualifiedOutput || column.UnqualifiedOutput) {
			names[i] = column.Id.Name()
		}
	}
	return names
}

// upgradeSortKeyValues walks the logical plan's LogicalSort and resolves
// sort key expressions through the expression walker. When an ORDER BY
// key is an aggregate expression (SUM(v)*2, COALESCE(SUM(v),0)), the
// walker produces a Value tree with AggregateValues rewritten to
// FieldValues referencing the aggregate output.
func upgradeSortKeyValues(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	sort := findSort(op)
	if sort == nil || len(sort.Keys) == 0 {
		return nil
	}
	// OWNERSHIP, not proximity. findSort descends the WHOLE subtree, so a
	// select with no ORDER BY of its own still reaches the sort a DERIVED
	// TABLE built for its own ORDER BY — and rebinds its keys against THIS
	// select's scope, where the derived table is registered under its outer
	// alias. On
	//
	//   SELECT a.id FROM (SELECT id FROM t ORDER BY g DESC, id ASC LIMIT 4) a
	//
	// that turned the inner key `id` from T.ID#0 into A.ID#0 — a read of the
	// derived table's OUTPUT row by a sort that runs BELOW the projection
	// producing it, so nothing binds A at runtime and the query fails with
	// `exact QOV "A" ... has no declared runtime binding`. The asymmetry is
	// what makes it easy to miss: `g` is not an output column of a, so it
	// stayed correctly on T, and only the key that COLLIDES with an output
	// name was captured.
	//
	// Every binding decision below reads sq.orderBy (directly, or through
	// findOrderByForKey), so an empty one means this select contributed no
	// ORDER BY and any sort in the tree belongs to a nested query that has
	// already bound its own keys. The union lift clears sq.orderBy after
	// moving the keys onto the enclosing lifted sort, which this pass does
	// not own either.
	if len(sq.orderBy) == 0 {
		return nil
	}

	// Resolve ORDER BY alias → underlying column or Value.
	// SQL standard (and Java): ORDER BY resolves to SELECT-list output
	// column names first, then table columns. Aliases take precedence.
	proj := findProjection(op)
	agg := findAggregate(op)
	groupKeyOrdinalByDisplay := groupKeyOrdinalsByDisplay(agg)
	colToIdx := sortKeyOutputIndex(sq, proj)

	if len(sort.Keys) != len(sq.orderBy) {
		return api.NewError(api.ErrCodeInternalError, "ORDER BY binding lost its parsed key positions")
	}
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	positionalKey, outputBound := bindSortKeyOutputSlots(sort, sq, proj, resolver)
	bindSortKeyOutputText(sort, proj, agg, colToIdx, groupKeyOrdinalByDisplay, outputBound)

	if resolver == nil {
		return nil
	}
	if err := resolveSortKeyExprValues(sort, sq, proj, agg, resolver, positionalKey); err != nil {
		return err
	}
	if err := validateNamedSortColumns(sq); err != nil {
		return err
	}
	return validatePositionalSortColumns(sort, sq, positionalKey)
}

// groupKeyOrdinalsByDisplay maps each group key's identity text (exprIdentityText) to its
// output ordinal; nil when the select has no keyed aggregate.
func groupKeyOrdinalsByDisplay(agg *logical.LogicalAggregate) map[string]int {
	// groupKeyOrdinalByDisplay carries the group key's OUTPUT ORDINAL — its index
	// in agg.GroupKeys, which IS its slot in the aggregate's [keys..., calls...]
	// output row. It used to carry the rendered output NAME, which is what the
	// consumer needs to spell the key, but the name is not what identifies the
	// key: aggregateGroupKeyOutputName renders a FieldValue as its bare leaf, so
	// two keys of `GROUP BY o.k, i.k` both render "K" and a map holding that name
	// cannot say which key it came from. The ordinal can, and the name is derived
	// back from it at the one place that needs to spell it.
	var groupKeyOrdinalByDisplay map[string]int
	if agg != nil && len(agg.GroupKeys) > 0 {
		groupKeyOrdinalByDisplay = make(map[string]int)
		for gkOrdinal, gk := range agg.GroupKeys {
			gkv := gk.Value
			if gkv == nil {
				continue
			}
			// The sort sits ABOVE the aggregate, so the group-key sort key must read
			// the AGGREGATE OUTPUT column name — what the executor (aggKeyName /
			// aggregateCursor.finalizeGroup) keys the group-key column by: a FieldValue
			// group key flows under its bare Field NAME (`V`), NOT its qualified explain
			// (`V.V`). A qualified group key value arises from a lateral-unnest SHADOWING
			// group key (`FROM t, t.arr AS V, u GROUP BY V`, resolved to FieldValue(QOV(V),
			// V) by bindAggregate) — using the raw explain `V.V` here would key
			// the sort by a column the aggregate output does not carry → a no-op sort
			// (ORDER BY DESC silently ignored, P2b). Mirror aggKeyName:
			// the field name for a FieldValue, the explain for a computed key (whose
			// output column IS its explain). RFC-142. That naming rule still
			// applies; it is applied at the READ below, to the key this
			// ordinal names.
			groupKeyOrdinalByDisplay[exprIdentityText(gk.Display)] = gkOrdinal
		}
	}
	return groupKeyOrdinalByDisplay
}

// sortKeyOutputIndex maps each select item's identity text (exprIdentityText) to its
// select-list position.
func sortKeyOutputIndex(sq *selectQuery, proj *logical.LogicalProject) map[string]int {
	// colToIdx maps a NON-aliased select item's canonical text to its select-list
	// position — the correspondence `ORDER BY <n>` (positional, whose key Expr is
	// the item's rendered name) and a text-form computed key (`ORDER BY col1 +
	// 10`) resolve through. Copying the EXACT projected Value (pointer) lets the
	// translator's pull-up bake the key to its OUTPUT ordinal: the key
	// must carry a plan-time ordinal, since a runtime name read silently
	// no-op-sorts when the rendered text and the output column spelling
	// diverge, e.g. a computed column named `(COL1 + 10)` vs the source text
	// `col1 + 10`. First-match on duplicate renderings — the duplicates are the
	// same expression, so the sort order is identical either way.
	colToIdx := make(map[string]int, len(sq.projItems))
	for i, item := range sq.projItems {
		key := exprIdentityText(item.col.name)
		if _, dup := colToIdx[key]; !dup {
			colToIdx[key] = i
		}
	}
	// GROUPED-select correspondence (Java LogicalOperator.generateSelect): for
	// an aggregate query the SELECT list lives in aggCols, not projItems, so the
	// maps above are empty — but the reshaping POST-AGGREGATE projection carries
	// the items' rendered texts, aliases, and resolved output Values. Map them
	// to their output slots so a computed ORDER BY key (`ORDER BY a + b` over
	// `SELECT a + b, MAX(c) … GROUP BY a, b`) copies the EXACT projected Value
	// pointer and the translator's pull-up (pullUpToOutputField) bakes the key
	// to the projection OUTPUT ordinal. Without this the key resolves against
	// the FROM scope (base-row ordinals) and the enforcer sort ABOVE the
	// projection reads a foreign slot — silent mis-sort when the ordinal lands
	// in range, an ordinal-model malformed-plan error when it doesn't.
	// First-match semantics mirror colToIdx; existing entries win.
	if proj != nil {
		for i, ptext := range proj.Projections {
			key := exprIdentityText(ptext)
			if _, dup := colToIdx[key]; !dup {
				colToIdx[key] = i
			}
		}
	}
	return colToIdx
}

// bindSortKeyOutputSlots binds the selected output slots to their sort keys
// by ordinal and reports which keys are positional or output-bound.
func bindSortKeyOutputSlots(sort *logical.LogicalSort, sq *selectQuery, proj *logical.LogicalProject, resolver *expr.Resolver) (positionalKey, outputBound []bool) {
	// Selected output slots first, by ORDINAL — never by text. Both a numeric
	// ORDER key and a resolved SELECT alias address THIS select's output list.
	// When the select's own
	// projection sits ABOVE the sort (the plain-select shape), the ordinal
	// resolves to that projection's item: the resolved item Value when the
	// catalog pass populated it (typed — immune to items whose rendered
	// texts or aliases collide), the item's underlying text otherwise. Pos
	// is CLEARED here so the translator can never bake the ordinal into
	// whatever projection roots the sort's INPUT (a derived source's
	// layout). When the projection is NOT an ancestor of the sort (the
	// aggregate reshaping strip below the sort, or a union), Pos survives
	// untouched — those inputs ARE select-list carriers and the
	// translator's Pos bake against them is the correct binding.
	aliasNames := orderByOutputAliasNames(sq, resolver)
	for i := range sort.Keys {
		if sq.orderBy[i].pos == 0 {
			if pos, matches := selectOutputAliasPosition(sq.orderBy[i].rawExpr, aliasNames); matches == 1 {
				sort.Keys[i].Pos = pos
			}
		}
	}
	positionalKey = make([]bool, len(sort.Keys))
	outputBound = make([]bool, len(sort.Keys))
	for i := range sort.Keys {
		// A selected slot is not evidence that the SQL used numeric syntax.
		// Named-only duplicate checking follows semantic resolution below.
		positionalKey[i] = sq.orderBy[i].pos > 0
	}
	if proj != nil && sortOwnedBySelect(proj, sort) {
		for i := range sort.Keys {
			pos := sort.Keys[i].Pos
			if pos < 1 || pos > len(proj.Projections) {
				continue
			}
			if proj.ProjectedValues != nil && pos-1 < len(proj.ProjectedValues) && proj.ProjectedValues[pos-1] != nil {
				sort.Keys[i].Value = proj.ProjectedValues[pos-1]
				outputBound[i] = true
				if len(proj.AggregateOutputOrdinals) == len(proj.Projections) {
					sort.Keys[i].AggregateOutputValueExact = true
				}
			} else {
				sort.Keys[i].Expr = proj.Projections[pos-1]
			}
			sort.Keys[i].Pos = 0
		}
	}
	return positionalKey, outputBound
}

// bindSortKeyOutputText binds the sort keys that name a select-list item or a
// group key by their text.
func bindSortKeyOutputText(sort *logical.LogicalSort, proj *logical.LogicalProject, agg *logical.LogicalAggregate, colToIdx map[string]int, groupKeyOrdinalByDisplay map[string]int, outputBound []bool) {
	for i := range sort.Keys {
		// A successfully resolved output slot is the SQL binding
		// authority. Its Expr is retained only for diagnostics; feeding that text
		// through the alias/column maps below can select another slot when a
		// computed SELECT item is omitted from sq.projItems (for example SELECT
		// score+0 AS id, id AS y ... ORDER BY 2). Never let a later text match
		// overwrite the exact projected Value copied by ordinal above.
		if outputBound[i] || sort.Keys[i].Pos > 0 {
			continue
		}
		if idx, ok := colToIdx[exprIdentityText(sort.Keys[i].Expr)]; ok && proj != nil {
			if idx < len(proj.ProjectedValues) && proj.ProjectedValues[idx] != nil {
				// ORDER BY resolves in the SELECT output namespace before the
				// input namespace. Keep the projection's exact Value INSTANCE as
				// that authority even when an earlier catalog pass already filled
				// an independently constructed, type-correct input Value. Aggregate
				// index DDL translates this pointer through OutputSlots; retaining
				// the input instance makes every ordered aggregate appear absent
				// from its own projection list.
				sort.Keys[i].Value = proj.ProjectedValues[idx]
				if len(proj.AggregateOutputOrdinals) == len(proj.Projections) {
					sort.Keys[i].AggregateOutputValueExact = true
				}
			}
		}
		if groupKeyOrdinalByDisplay != nil && !sort.Keys[i].AggregateOutputValueExact {
			if gkOrdinal, ok := groupKeyOrdinalByDisplay[exprIdentityText(sort.Keys[i].Expr)]; ok {
				// The name is spelled FROM the ordinal — the same authority
				// (aggregateGroupKeyOutputName over that slot's own key Value)
				// the map used to transport, now read off the key the ordinal
				// names instead of off whichever key wrote the map entry last.
				explain := aggregateNativeOutputName(agg, gkOrdinal)
				// The sort reads the row ABOVE the outermost operator. Directly
				// over the aggregate that is the AGGREGATE output name; with a
				// visible PROJECTION in between (mixed aliased/uneliased select
				// list) the sort key must read the PROJECTION's OUTPUT column
				// for the same underlying group key — the aggregate-output bare
				// name is not a column of the projected row (a lazy key naming
				// it is loud at runtime under the ordinal model; the retired
				// name read no-op-sorted silently).
				//
				// DEFERRED-strip inversion: when the reshaping projection sits
				// ABOVE the sort (a group key read only by ORDER BY defers the
				// strip), the sort reads the AGGREGATE row — redirecting the
				// key to the projection ALIAS would read a column that exists
				// only above (loud failure), or silently bind a same-named
				// hidden key. Redirect only when the sort is above the
				// projection.
				if proj != nil && !operatorContains(proj, sort) {
					for pi, ptext := range proj.Projections {
						if !sameExprText(ptext, sort.Keys[i].Expr) {
							continue
						}
						if pi < len(proj.Aliases) && proj.Aliases[pi] != "" {
							explain = unicode15.ToUpperString(proj.Aliases[pi])
						} else {
							explain = unicode15.ToUpperString(ptext)
						}
						break
					}
				}
				sort.Keys[i].Expr = explain
				sort.Keys[i].AggregateOutputOrdinal = gkOrdinal
				sort.Keys[i].HasAggregateOutputOrdinal = true
				sort.Keys[i].Value = nil
			}
		}
	}
}

// resolveSortKeyExprValues resolves the remaining sort keys through the resolver.
func resolveSortKeyExprValues(sort *logical.LogicalSort, sq *selectQuery, proj *logical.LogicalProject, agg *logical.LogicalAggregate, resolver *expr.Resolver, positionalKey []bool) error {
	exactAggregateBoundary := agg != nil && proj != nil &&
		len(proj.AggregateOutputOrdinals) == len(proj.Projections)
	for i := range sort.Keys {
		// Positional keys were already bound by ordinal above (or retain Pos
		// for the translator). Never walk their raw parse node: it is the
		// numeric literal itself and would overwrite ORDER BY 2 with constant
		// 2. Likewise, a prior alias/project/group-key mapping is already the
		// authoritative SQL output binding.
		if positionalKey[i] || sort.Keys[i].Pos > 0 || sort.Keys[i].HasAggregateOutputOrdinal ||
			sort.Keys[i].AggregateOutputValueExact ||
			(!exactAggregateBoundary && sort.Keys[i].Value != nil) {
			continue
		}
		ob := findOrderByForKey(sq, sort.Keys[i].Expr)
		// rawExpr is authoritative even when the parser could also render a
		// colName. Aggregate calls such as MAX(x.v) are name-classified, but
		// their qualified operand still has to resolve structurally and bind to
		// the producer-native aggregate slot. Skipping name-classified items
		// leaves a qualified spelling (MAX(X.V)) that cannot match the private
		// aggregate label (MAX(V)), causing either a malformed plan or a
		// name-based misbind. Plain column references are safe here too: in an
		// aggregate query the structural binder maps a group key to its native
		// key slot; outside one the normal resolver Value is retained.
		var (
			v   values.Value
			err error
		)
		switch {
		case ob != nil && ob.rawExpr != nil:
			v, err = walkExpression(resolver, ob.rawExpr)
		case sort.Keys[i].Bare != "":
			// A lifted/rebuilt key can legitimately outlive the raw ORDER BY
			// parse node. Its structured segments are still resolution-grade:
			// resolve those directly through the same semantic scope. Expr is a
			// diagnostic rendering only and is never parsed or split here.
			v, err = resolver.ResolveIdentifierPath(colRefIdentifiers(
				sort.Keys[i].Bare,
				sort.Keys[i].Qualifier,
				sort.Keys[i].Qualified,
				sort.Keys[i].Segs,
			))
		default:
			continue
		}
		if err != nil {
			if ie := internalWalkError(err); ie != nil {
				return ie
			}
			if exactAggregateBoundary {
				if mapped := mapPredicateWalkError(err); mapped != nil {
					return mapped
				}
				return api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"ORDER BY expression could not be resolved against the exact aggregate output: %v", err)
			}
			continue
		}
		if exactAggregateBoundary {
			if err = validatePostAggregateValueDraft(v, agg); err != nil {
				return err
			}
			sort.Keys[i].AggregateOutputValueExact = true
		} else if containsAggregate(v) {
			return api.NewError(api.ErrCodeUnsupportedQuery,
				"ORDER BY aggregate expression has no aggregate output owner")
		}
		// A bare unnest sort key (`ORDER BY v`) resolves through the unnest's
		// Shadowing scope source to a qualified FieldValue over the unnest
		// correlation, which the P2a path already qualifies via
		// qualifyShadowedSortKeys. A COMPUTED key (`v + 0`) wraps that FieldValue in
		// an arithmetic Value; the qualification is intrinsic to the resolved tree
		// (the FieldValue carries its Child correlation), so the executor's ValueExpr
		// evaluates the qualified reference per row and the sort sorts for real.
		sort.Keys[i].Value = v
	}
	return nil
}

// validateNamedSortColumns runs after semantic resolution, as Java's
// validateOrderByColumns does. An ambiguous or undefined alias must fail lookup
// before a repeated spelling can be diagnosed as a duplicate ORDER BY key.
func validateNamedSortColumns(sq *selectQuery) error {
	for i, current := range sq.orderBy {
		if current.pos != 0 || current.rawExpr == nil {
			continue
		}
		name, err := columnNameFromExpr(current.rawExpr, "ORDER BY expression")
		if err != nil {
			continue
		}
		_, _, _, segments := splitColumnRef(current.rawExpr)
		for _, previous := range sq.orderBy[:i] {
			if previous.pos != 0 || previous.rawExpr == nil {
				continue
			}
			previousName, err := columnNameFromExpr(previous.rawExpr, "ORDER BY expression")
			_, _, _, previousSegments := splitColumnRef(previous.rawExpr)
			if err == nil && previousName == name &&
				slices.Equal(previousSegments, segments) {
				return api.NewErrorf(api.ErrCodeColumnAlreadyExists,
					"duplicate column %q in ORDER BY", name)
			}
		}
	}
	return nil
}

// validatePositionalSortColumns compares direct column references only after
// their source/output bindings are known. A label cannot distinguish two source
// attributes, and an expression value is not a named-column duplicate in Java.
func validatePositionalSortColumns(sort *logical.LogicalSort, sq *selectQuery, positional []bool) error {
	if len(sort.Keys) != len(sq.orderBy) {
		return api.NewError(api.ErrCodeInternalError, "ORDER BY binding lost its parsed key positions")
	}
	isColumn := func(i int) bool {
		ob := sq.orderBy[i]
		if !positional[i] {
			return ob.bare != ""
		}
		if ob.pos < 1 || ob.pos > len(sq.selectSlots) {
			return false
		}
		slot := sq.selectSlots[ob.pos-1]
		if slot.column != nil {
			return true
		}
		if selected, ok := slot.element.(*antlrgen.SelectExpressionElementContext); ok {
			bare, _, _, _ := splitColumnRef(selected.Expression())
			return bare != ""
		}
		return false
	}
	for i := range sort.Keys {
		for j := 0; j < i; j++ {
			if !(positional[i] || positional[j]) || !isColumn(i) || !isColumn(j) {
				continue
			}
			a, b := sort.Keys[i].Value, sort.Keys[j].Value
			if a != nil && b != nil && groupKeysPullUpEqual(a, b) {
				return api.NewErrorf(api.ErrCodeColumnAlreadyExists,
					"duplicate column %q in ORDER BY", sq.orderBy[i].colName)
			}
		}
	}
	return nil
}

func findSort(op logical.LogicalOperator) *logical.LogicalSort {
	if op == nil {
		return nil
	}
	if s, ok := op.(*logical.LogicalSort); ok {
		return s
	}
	for _, ch := range op.Children() {
		if s := findSort(ch); s != nil {
			return s
		}
	}
	return nil
}

func findOrderByForKey(sq *selectQuery, keyExpr string) *orderByClause {
	if sq == nil {
		return nil
	}
	keyIdentity := exprIdentityText(keyExpr)
	same := func(text string) bool { return text == keyExpr || exprIdentityText(text) == keyIdentity }
	for i := range sq.orderBy {
		ob := &sq.orderBy[i]
		name := ob.colName
		if name == "" && ob.rawExpr != nil {
			name = canonicalTextOf(ob.rawExpr)
		}
		if same(name) {
			return ob
		}
	}
	// A SECOND (and later) ORDER BY AGGREGATE EXPRESSION carries a SYNTHESISED
	// colName. The aggregate harvester gives each such clause its own
	// non-visible aggCols entry, and from the second one on it names that entry
	// `__ob_agg_N__` so the entries cannot collide on the empty name — then
	// writes that synthetic name back over the CLAUSE's colName. The clause
	// therefore no longer answers to its own rendering, while the sort key built
	// from the same clause still spells the expression (`MIN(v) + 0`), so the
	// pass above cannot pair them and the key reached the translator with no
	// resolved Value at all.
	//
	// The clause's rawExpr is untouched by that rewrite, so it is the identity
	// that survives. Second pass rather than first: a clause whose colName was
	// deliberately REBASED (a positional key rebased to the projection's
	// underlying text, an output alias rebased to the stripped projection) must
	// still be found under the rebased name, and that name is not its raw text.
	for i := range sq.orderBy {
		ob := &sq.orderBy[i]
		if ob.colName == "" || ob.rawExpr == nil {
			continue
		}
		if same(canonicalTextOf(ob.rawExpr)) {
			return ob
		}
	}
	return nil
}
